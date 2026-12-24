package controller

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/imageref"
	"github.com/sozercan/copacabana/internal/registry"
)

const gapNoPlatforms = "source has none of the required platforms"

// exactTagInterval is how long a decision that a short tag is exact, or isn't, is kept.
const exactTagInterval = time.Hour

// maxLookups is how many images are looked up in registries at once. Most of the time goes to waiting for answers.
const maxLookups = 16

// workload is a workload of any kind the inventory understands, and its pod template.
type workload struct {
	kind     string // empty for a Deployment, as in v1alpha1.WorkloadRef
	object   client.Object
	template *corev1.PodTemplateSpec
}

func workloadOf(o runtime.Object) workload {
	switch o := o.(type) {
	case *appsv1.Deployment:
		return workload{"", o, &o.Spec.Template}
	case *appsv1.StatefulSet:
		return workload{"StatefulSet", o, &o.Spec.Template}
	case *appsv1.DaemonSet:
		return workload{"DaemonSet", o, &o.Spec.Template}
	case *batchv1.CronJob:
		return workload{"CronJob", o, &o.Spec.JobTemplate.Spec.Template}
	default:
		return workload{template: &corev1.PodTemplateSpec{}}
	}
}

// optedInWorkloads lists the workloads in a namespace whose pod template carries the opt-in label, Deployments first.
// Bare pods aren't included: admission already swapped their images, so their specs don't show the source.
func (p *pass) optedInWorkloads(ns string) (out []workload) {
	for _, l := range []client.ObjectList{&appsv1.DeploymentList{}, &appsv1.StatefulSetList{}, &appsv1.DaemonSetList{}, &batchv1.CronJobList{}} {
		p.do(func() error { return p.List(p.ctx, l, client.InNamespace(ns)) })
		p.do(func() error {
			return meta.EachListItem(l, func(o runtime.Object) error {
				if w := workloadOf(o); optedIn(w.template) {
					out = append(out, w)
				}
				return nil
			})
		})
	}
	return out
}

func optedIn(t *corev1.PodTemplateSpec) bool {
	return t.Labels[v1alpha1.LabelWorkloadOptIn] == v1alpha1.OptInValue
}

// containers returns a pod's init containers and containers.
func containers(spec *corev1.PodSpec) []corev1.Container {
	return slices.Concat(spec.InitContainers, spec.Containers)
}

// uses reports whether a pod asks for a canonical source reference, in any spelling.
func uses(spec *corev1.PodSpec, source string) bool {
	return slices.ContainsFunc(containers(spec), func(c corev1.Container) bool { return imageref.Canonical(c.Image) == source })
}

// reference is a canonical reference in use, and who uses it.
type reference struct {
	image     imageref.Parsed
	workloads []v1alpha1.WorkloadRef
	objects   []client.Object
}

// source is a digest in use, and every reference that resolves to it.
type source struct {
	repository           string
	resolved             registry.Resolved
	references, floating []string
	workloads            []v1alpha1.WorkloadRef
}

// reconcileInventory finds the images opted-in workloads ask for, resolves them to digests, and keeps one SourceImage
// per digest.
func (c *Controller) reconcileInventory(ctx context.Context, _ reconcile.Request) (ctrl.Result, error) {
	p := &pass{Controller: c, ctx: ctx}
	sources := p.sourcesInUse()
	recorded := map[string]v1alpha1.SourceImage{}
	for _, si := range list[v1alpha1.SourceImageList](p, p.Client).Items {
		recorded[si.Name] = si
		if sources[si.Name] == nil && len(si.Status.UsedBy)+len(si.Status.References) > 0 {
			sources[si.Name] = &source{} // nothing uses it anymore
		}
	}
	if p.err != nil {
		return ctrl.Result{}, p.err
	}
	// One bad source must not stop the others from being recorded, so each gets its own pass.
	var errs []error
	for name, s := range sources {
		one := &pass{Controller: c, ctx: ctx}
		si := recorded[name]
		if one.recordSource(&si, name, s); one.err != nil {
			errs = append(errs, fmt.Errorf("recording SourceImage %s: %w", name, one.err))
		}
	}
	if len(errs) > 0 {
		return ctrl.Result{}, errors.Join(errs...)
	}
	return ctrl.Result{RequeueAfter: c.config.ResolveInterval}, nil
}

// sourcesInUse resolves the images that opted-in workloads ask for, and groups them by digest. The keys are the names of
// the SourceImages.
func (p *pass) sourcesInUse() map[string]*source {
	sources := map[string]*source{}
	used := p.referencesInUse()
	found := p.lookUp(used)
	for name, r := range used {
		resolved, err := found[name].resolved, found[name].err
		if err != nil {
			// Tell the team: an image the controller can't read (private registry without credentials, rate limit,
			// typo) is never patched, and nothing else would say so.
			p.log("skipping image", "reference", name, "reason", err.Error())
			for _, o := range r.objects {
				p.warn(o, found[name].problem, "Inventory", "%s won't be patched: %v", name, err)
			}
			continue
		}
		key := imageref.ObjectName(r.image.Repository+"@"+resolved.Digest, path.Base(r.image.Repository))
		if sources[key] == nil {
			sources[key] = &source{repository: r.image.Repository, resolved: *resolved}
		}
		s := sources[key]
		if resolved.At.After(s.resolved.At) {
			s.resolved.At = resolved.At
		}
		s.workloads = append(s.workloads, r.workloads...)
		if found[name].floating {
			s.floating = append(s.floating, name)
		} else {
			s.references = append(s.references, name)
		}
	}
	return sources
}

// lookup is what registries say about a reference, or an event reason and an error if it can't be patched.
type lookup struct {
	resolved *registry.Resolved
	floating bool
	problem  string
	err      error
}

// lookUp looks references up, several at once.
func (p *pass) lookUp(used map[string]*reference) map[string]*lookup {
	found := map[string]*lookup{}
	var running sync.WaitGroup
	slots := make(chan struct{}, maxLookups)
	for name, r := range used {
		l := &lookup{}
		found[name] = l
		slots <- struct{}{}
		running.Go(func() {
			defer func() { <-slots }()
			l.resolved, l.problem, l.err = p.resolvePublic(name, r.image.Repository)
			l.floating = l.err == nil && imageref.FloatingTag(r.image) && !p.isExact(r.image)
		})
	}
	running.Wait()
	return found
}

// referencesInUse returns the images that opted-in workloads in opted-in namespaces ask for, by canonical reference.
func (p *pass) referencesInUse() map[string]*reference {
	used := map[string]*reference{}
	for _, ns := range list[corev1.NamespaceList](p, p.Client, client.MatchingLabels{v1alpha1.LabelNamespaceOptIn: v1alpha1.OptInValue}).Items {
		for _, w := range p.optedInWorkloads(ns.Name) {
			seen := map[string]bool{}
			for _, c := range containers(&w.template.Spec) {
				if seen[c.Image] {
					continue
				}
				seen[c.Image] = true
				image, err := imageref.Parse(c.Image)
				if err != nil {
					p.warn(w.object, "InvalidImage", "Inventory", "%v", err)
					continue
				}
				if used[image.Canonical()] == nil {
					used[image.Canonical()] = &reference{image: image}
				}
				r := used[image.Canonical()]
				r.objects = append(r.objects, w.object)
				r.workloads = append(r.workloads, v1alpha1.WorkloadRef{Kind: w.kind, Namespace: ns.Name, Name: w.object.GetName(), Reference: c.Image})
			}
		}
	}
	return used
}

// resolvePublic resolves a canonical reference. Results are remembered for ResolveInterval, so tag drift and access
// changes are noticed. If the image can't be patched, it returns an event reason with the error.
func (p *pass) resolvePublic(name, repository string) (_ *registry.Resolved, problem string, _ error) {
	resolved, err := p.resolved.get(p.ctx, name, func(ctx context.Context) (*registry.Resolved, error) {
		return p.registry.Resolve(ctx, name, p.config.Platforms)
	})
	if err != nil {
		return nil, "ImageNotResolved", fmt.Errorf("it can't be resolved: %w", err)
	}
	// Anyone who can pull from the patched registry can read a patch, including the source layers it
	// copies. Only patch sources that are already readable without credentials.
	pinned := repository + "@" + resolved.Digest
	public, err := p.public.get(p.ctx, pinned, func(ctx context.Context) (bool, error) { return p.registry.Public(ctx, pinned) })
	if err == nil && !public {
		err = errors.New("it isn't readable without credentials, and patched copies would be")
	}
	return resolved, "PrivateSource", err
}

// isExact reports whether a tag that looks floating names one release after all. If the tags can't be listed, the
// last decision stands, and a tag without one counts as floating.
func (p *pass) isExact(image imageref.Parsed) bool {
	exact, err := p.exact.get(p.ctx, image.Canonical(), func(ctx context.Context) (bool, error) {
		tags, err := p.registry.ListTags(ctx, image.Repository)
		return imageref.ExactTag(image.Tag, tags), err
	})
	if err != nil {
		p.log("can't list tags", "repository", image.Repository, "error", err.Error())
	}
	return exact
}

// recordSource creates or updates a SourceImage. One that nothing uses anymore keeps its record but loses its users.
func (p *pass) recordSource(si *v1alpha1.SourceImage, name string, s *source) {
	unused := s.resolved.Digest == ""
	if si.Name == "" {
		si.Name = name
		si.Spec = v1alpha1.SourceImageSpec{Repository: s.repository, Digest: s.resolved.Digest, Platforms: s.resolved.Platforms}
		p.create(si)
		p.log("new source image", "name", name, "repository", s.repository, "digest", s.resolved.Digest)
	}
	if !unused && !equality.Semantic.DeepEqual(si.Spec.Platforms, s.resolved.Platforms) {
		// The configured platforms changed (or the source gained or lost one): builds and the catalog's
		// coverage check both follow spec.platforms, so keep it current.
		before := client.MergeFrom(si.DeepCopy())
		si.Spec.Platforms = s.resolved.Platforms
		p.patch(si, before)
	}
	before := si.DeepCopy()
	slices.Sort(s.references)
	slices.Sort(s.floating)
	slices.SortFunc(s.workloads, func(a, b v1alpha1.WorkloadRef) int {
		return strings.Compare(a.Namespace+"/"+a.Name+a.Reference+a.Kind, b.Namespace+"/"+b.Name+b.Reference+b.Kind)
	})
	si.Status.References, si.Status.FloatingReferences = s.references, s.floating
	si.Status.UsedBy, si.Status.UsedByCount = s.workloads, len(s.workloads)
	switch {
	case unused:
		meta.SetStatusCondition(&si.Status.Conditions, metav1.Condition{
			Type: "Ready", Status: metav1.ConditionFalse, Reason: "Unused",
			Message: "no opted-in workload asks for this digest; swap-list entries are kept until removed",
		})
	case len(s.resolved.Platforms) == 0:
		si.Status.Gap = fmt.Sprintf("%s %v (it has %v)", gapNoPlatforms, p.config.Platforms, s.resolved.Available)
	case strings.HasPrefix(si.Status.Gap, gapNoPlatforms):
		si.Status.Gap = ""
	}
	if !unused {
		si.Status.LastResolved = new(metav1.NewTime(s.resolved.At).Rfc3339Copy()) // as precise as it's saved
	}
	// Any Deployment in the cluster triggers this, and each write has the source's patches verified again.
	if !equality.Semantic.DeepEqual(before.Status, si.Status) {
		p.do(func() error { return p.Status().Patch(p.ctx, si, client.MergeFrom(before)) })
	}
}
