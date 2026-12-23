package controller

import (
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/imageref"
)

// entry returns the SwapList entry for the rollout's source, or nil.
func (r *rolloutPass) entry() *v1alpha1.SwapEntry { return r.swaps.Entry(r.source) }

// active returns the other rollout that owns a SwapList entry, or nil if it has reached a final phase. A rollout saves
// that it's recovering before it changes the SwapList. So this has to read it after the SwapList was read, and from the
// API server: an older copy can say it's still soaking.
func (r *rolloutPass) active(owner string) *v1alpha1.PatchRollout {
	if owner == "" || owner == r.ro.Name {
		return nil
	}
	var o v1alpha1.PatchRollout
	r.do(func() error {
		return client.IgnoreNotFound(r.live.Get(r.ctx, client.ObjectKey{Namespace: r.ro.Namespace, Name: owner}, &o))
	})
	if o.Name == "" || o.Status.Phase.Terminal() {
		return nil
	}
	return &o
}

// blockedBy returns a rollout that is restarting or recovering a Deployment this rollout would also restart. If both
// patches were selected at once, the first restart would apply both, and one could be blamed for the other. The
// SwapList decides who goes first: two rollouts selecting at the same time conflict on writing it. It doesn't wait
// for soaking rollouts, since a day of soak for each image would leave Deployments with several of them unpatched.
func (r *rolloutPass) blockedBy() string {
	mine := map[string]bool{}
	for _, w := range r.status.Workloads {
		mine[w.UID] = w.Phase != v1alpha1.WorkloadIneligible
	}
	for _, e := range r.swaps.Spec.Entries {
		other := r.active(e.Rollout)
		if other != nil && (e.Source == r.source || other.Status.Phase != v1alpha1.RolloutSoaking &&
			slices.ContainsFunc(other.Status.Workloads, func(w v1alpha1.RolloutWorkload) bool {
				return mine[w.UID] && w.Phase != v1alpha1.WorkloadIneligible
			})) {
			return other.Name
		}
	}
	return ""
}

// releaseEntry lets other rollouts change the SwapList entry.
func (r *rolloutPass) releaseEntry() {
	if e := r.entry(); e != nil && e.Rollout == r.ro.Name {
		e.Rollout = ""
		r.saveSwaps(&r.swaps)
	}
}

// aliases returns every spelling admission must match for the source: the standard forms (Docker Hub short
// names and so on) plus the exact strings the namespace's opted-in workloads use, such as tag@digest.
func (r *rolloutPass) aliases() []string {
	source, _ := imageref.Parse(r.source)
	standard := imageref.Aliases(source)
	var used []string
	for _, w := range r.optedInWorkloads(r.ro.Namespace) {
		for _, c := range containers(&w.template.Spec) {
			if imageref.Canonical(c.Image) == r.source && !slices.Contains(standard, c.Image) {
				used = append(used, c.Image)
			}
		}
	}
	slices.Sort(used) // listing order varies, and must not look like a change
	return append(standard, slices.Compact(used)...)
}

// refreshAliases adds spellings that workloads created since selection use, while this rollout's candidate is
// selected and no other rollout is changing the entry.
func (r *rolloutPass) refreshAliases() {
	e := r.entry()
	if !e.Selects(r.candidate.Digest) || e.Rollout != "" && e.Rollout != r.ro.Name {
		return
	}
	if aliases := r.aliases(); !slices.Equal(aliases, e.Aliases) {
		e.Aliases = aliases
		r.saveSwaps(&r.swaps)
	}
}

// dryRun asks the API server to admit a probe pod and returns what admission made of the source's image: want, or the
// first thing that isn't. A policy that rejects the pod, such as signature enforcement, counts as not swapping.
func (r *rolloutPass) dryRun(want string) (got string) {
	pod := r.probePod()
	asking := askingFor(&pod.Spec, r.source)
	r.do(func() error {
		err := r.Create(r.ctx, pod, client.DryRunAll)
		if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) {
			got = trimMessage("rejected: " + err.Error())
			return nil
		}
		if err != nil {
			return fmt.Errorf("dry-run pod create: %w", err)
		}
		return nil
	})
	if got != "" {
		return got
	}
	for _, c := range containers(&pod.Spec) {
		if asking[c.Name] && c.Image != want {
			return c.Image
		}
	}
	return want
}

// askingFor returns the names of the containers that ask for a canonical source reference.
func askingFor(spec *corev1.PodSpec, source string) map[string]bool {
	names := map[string]bool{}
	for _, c := range containers(spec) {
		names[c.Name] = imageref.Canonical(c.Image) == source
	}
	return names
}

// probePod returns a pod to dry-run. It's a copy of a workload's own pod, so quotas and policies that the workload
// satisfies don't reject it. Without a workload it's a minimal pod that every Pod Security level allows.
func (r *rolloutPass) probePod() *corev1.Pod {
	pod := &corev1.Pod{
		Labels: map[string]string{v1alpha1.LabelWorkloadOptIn: v1alpha1.OptInValue},
		Spec: corev1.PodSpec{
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   new(true),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:  "probe",
				Image: r.source,
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: new(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
		},
	}
	for _, w := range r.optedInWorkloads(r.ro.Namespace) {
		if uses(&w.template.Spec, r.source) {
			template := w.template.DeepCopy()
			delete(template.Annotations, v1alpha1.AnnotationSwapped) // admission would skip the containers it names
			pod.Labels, pod.Annotations, pod.Spec = template.Labels, template.Annotations, template.Spec
			addMissingVolumes(&pod.Spec)
			break
		}
	}
	pod.GenerateName, pod.Namespace = "copa-dryrun-", r.ro.Namespace
	return pod
}

// addMissingVolumes makes a StatefulSet's pod template valid by itself: its controller adds the volumes for
// volumeClaimTemplates to each pod. The probe never runs, so empty ones will do.
func addMissingVolumes(spec *corev1.PodSpec) {
	have := map[string]bool{}
	for _, v := range spec.Volumes {
		have[v.Name] = true
	}
	for _, c := range containers(spec) {
		for _, m := range c.VolumeMounts {
			if !have[m.Name] {
				have[m.Name] = true
				spec.Volumes = append(spec.Volumes, corev1.Volume{Name: m.Name, VolumeSource: emptyDir()})
			}
		}
	}
	for _, cs := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for i := range cs { // a raw block device needs a real claim
			cs[i].VolumeDevices = slices.DeleteFunc(cs[i].VolumeDevices, func(d corev1.VolumeDevice) bool { return !have[d.Name] })
		}
	}
}
