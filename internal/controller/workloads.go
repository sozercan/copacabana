package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/imageref"
)

const (
	// noPodsSeen is the message when a Deployment says it has pods and none are listed. Pods and Deployments are cached
	// separately, and after an eviction only terminating pods can be left for a moment, so it isn't a failure.
	noPodsSeen = "no pods from the restart found"
	// restartRejected starts the message of a workload whose restart the API server didn't accept.
	restartRejected = "restart rejected: "
	// onCandidate is the message of a workload that recovery restarts although the rollout didn't.
	onCandidate = "recovery: pods were admitted with the candidate"
)

// target is what pods must run: the image reference and every digest that counts as that image.
type target struct {
	ref     string
	digests []string
}

func targetOf(patch v1alpha1.PatchRef) target {
	t := target{ref: patch.Ref, digests: []string{patch.Digest}}
	for _, p := range patch.Platforms {
		t.digests = append(t.digests, p.PatchedDigest)
	}
	return t
}

// String returns the image's name and the start of its digest.
func (t target) String() string {
	short := path.Base(t.ref)
	return short[:min(len(short), strings.Index(short+"@", "@")+len("@sha256:")+12)]
}

// startOver makes a workload wait for a restart, and forgets what was seen of its pods.
func startOver(w *v1alpha1.RolloutWorkload, message string) {
	w.Phase, w.Message = v1alpha1.WorkloadPending, message
	w.ReadySince, w.RestartBaseline, w.UnavailableSince = nil, nil, nil
}

func set(w *v1alpha1.RolloutWorkload, phase v1alpha1.WorkloadPhase, format string, args ...any) {
	w.Phase, w.Message = phase, fmt.Sprintf(format, args...)
}

func (r *rolloutPass) recovering() bool { return r.status.Phase == v1alpha1.RolloutRollingBack }

func (r *rolloutPass) tracks(uid string) bool {
	return slices.ContainsFunc(r.status.Workloads, func(w v1alpha1.RolloutWorkload) bool { return w.UID == uid })
}

// has reports whether a workload is in one of the phases.
func (r *rolloutPass) has(phases ...v1alpha1.WorkloadPhase) bool {
	return slices.ContainsFunc(r.status.Workloads, func(w v1alpha1.RolloutWorkload) bool { return slices.Contains(phases, w.Phase) })
}

// deployment returns the Deployment a workload is about, or nil if it's gone. One that was deleted and created again
// is another one. It's read again each time: compared with an older copy, the pods of a new version that a team just
// deployed would look like a failed patch.
func (r *rolloutPass) deployment(w *v1alpha1.RolloutWorkload) *appsv1.Deployment {
	var d appsv1.Deployment
	if r.get(&d, r.ro.Namespace, w.Name) && string(d.UID) == w.UID {
		return &d
	}
	return nil
}

// discover adds opted-in workloads that ask for the source and aren't tracked yet. It runs again on every pass until
// the workloads are restarted, so Deployments created while the rollout waits for approval are restarted too, and
// again when recovery starts.
func (r *rolloutPass) discover() {
	for _, found := range r.optedInWorkloads(r.ro.Namespace) {
		uid := string(found.object.GetUID())
		d, isDeployment := found.object.(*appsv1.Deployment)
		if r.tracks(uid) || found.kind == "CronJob" || !uses(&found.template.Spec, r.source) || isDeployment && d.DeletionTimestamp != nil {
			continue
		}
		w := v1alpha1.RolloutWorkload{Kind: found.kind, Name: found.object.GetName(), UID: uid, Phase: v1alpha1.WorkloadPending}
		if isDeployment {
			r.excludeUnsafe(d, &w)
		} else {
			// Listed so the rollout says what it didn't restart. Admission swaps their pods when they next restart, and
			// the missed-swap detector covers pods that slip through.
			set(&w, v1alpha1.WorkloadIneligible, "%ss aren't restarted; admission applies the patch when its pods are next recreated", w.Kind)
		}
		r.status.Workloads = append(r.status.Workloads, w)
	}
}

// excludeUnsafe marks a workload that can't be restarted safely now as Ineligible, and reports whether it did.
func (r *rolloutPass) excludeUnsafe(d *appsv1.Deployment, w *v1alpha1.RolloutWorkload) bool {
	reason := ""
	if d.Spec.Paused {
		reason = "is paused, so a restart wouldn't replace its pods"
	} else if r.config.RequireSafeStrategy {
		reason = unsafeStrategy(d, r.source)
	}
	if reason != "" {
		set(w, v1alpha1.WorkloadIneligible, "%s; admission still applies the patch when this Deployment next creates pods", reason)
	}
	return reason != ""
}

// unsafeStrategy returns why a Deployment can't be restarted without losing capacity, or "".
func unsafeStrategy(d *appsv1.Deployment, source string) string {
	rolling := appsv1.RollingUpdateDeployment{}
	if d.Spec.Strategy.RollingUpdate != nil {
		rolling = *d.Spec.Strategy.RollingUpdate
	}
	quarter := intstr.FromString("25%")
	unavailable, _ := intstr.GetScaledValueFromIntOrPercent(intstr.ValueOrDefault(rolling.MaxUnavailable, quarter), int(replicas(d)), false)
	surge, _ := intstr.GetScaledValueFromIntOrPercent(intstr.ValueOrDefault(rolling.MaxSurge, quarter), int(replicas(d)), true)
	switch {
	case d.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType:
		return "uses the Recreate strategy"
	case unavailable != 0:
		return "maxUnavailable isn't 0"
	case surge == 0:
		return "maxSurge is 0"
	}
	for _, c := range d.Spec.Template.Spec.Containers {
		if c.ReadinessProbe == nil && imageref.Canonical(c.Image) == source {
			return "container " + c.Name + " has no readiness probe"
		}
	}
	return ""
}

func replicas(d *appsv1.Deployment) int32 {
	if d.Spec.Replicas == nil {
		return 1
	}
	return *d.Spec.Replicas
}

// podsOf lists a Deployment's pods. The cache only has those with the opt-in label, see CacheOptions. A pod can lose it and
// go on running the patch, so if the Deployment has more pods than the cache shows, this asks the API server.
func (r *rolloutPass) podsOf(d *appsv1.Deployment) []corev1.Pod {
	var selector labels.Selector
	r.do(func() (err error) {
		selector, err = metav1.LabelSelectorAsSelector(d.Spec.Selector)
		return err
	})
	pods := list[corev1.PodList](r.pass, r.Client, client.InNamespace(d.Namespace), client.MatchingLabelsSelector{Selector: selector}).Items
	running := 0
	for _, pod := range pods {
		owner := metav1.GetControllerOf(&pod) // other pods can match the selector too, such as a Job's
		if owner != nil && owner.Kind == "ReplicaSet" && pod.DeletionTimestamp == nil && pod.Status.Phase != corev1.PodFailed && pod.Status.Phase != corev1.PodSucceeded {
			running++
		}
	}
	if running >= int(d.Status.Replicas) {
		return pods
	}
	return list[corev1.PodList](r.pass, r.live, client.InNamespace(d.Namespace), client.MatchingLabelsSelector{Selector: selector}).Items
}

// ranCandidate reports whether any pod of a workload was admitted with the candidate.
func (r *rolloutPass) ranCandidate(w *v1alpha1.RolloutWorkload) bool {
	d := r.deployment(w)
	return d != nil && slices.ContainsFunc(r.podsOf(d), func(pod corev1.Pod) bool {
		return slices.ContainsFunc(containers(&pod.Spec), func(c corev1.Container) bool {
			return strings.HasSuffix(c.Image, "@"+r.candidate.Digest)
		})
	})
}

// listForRecovery marks every workload whose pods may run the candidate. Workloads whose image the team changed or that
// opted out stay alone. A team deploy that keeps the image doesn't exempt a workload: admission gave its new pods the
// candidate too, and restarting keeps the team's template.
func (r *rolloutPass) listForRecovery() {
	r.discover() // Deployments created since the last pass can have the candidate too
	for i := range r.status.Workloads {
		w := &r.status.Workloads[i]
		switch w.Phase {
		case v1alpha1.WorkloadRestarting, v1alpha1.WorkloadHealthy, v1alpha1.WorkloadFailed:
			startOver(w, "recovery")
		case v1alpha1.WorkloadPending, v1alpha1.WorkloadSuperseded:
			if r.ranCandidate(w) {
				startOver(w, onCandidate)
			} else if w.Phase == v1alpha1.WorkloadPending {
				set(w, v1alpha1.WorkloadSuperseded, "never restarted onto the candidate")
			}
		case v1alpha1.WorkloadIneligible, v1alpha1.WorkloadOptedOut:
		}
	}
}

// discoverOnCandidate adds Deployments created during recovery whose pods still got the candidate, because admission
// hadn't applied the restored mapping yet. Others aren't recorded, and are looked at again on the next pass.
func (r *rolloutPass) discoverOnCandidate() {
	known := len(r.status.Workloads)
	r.discover()
	found := slices.DeleteFunc(slices.Clone(r.status.Workloads[known:]), func(w v1alpha1.RolloutWorkload) bool {
		return w.Phase != v1alpha1.WorkloadPending || !r.ranCandidate(&w)
	})
	for i := range found {
		found[i].Message = onCandidate
	}
	r.status.Workloads = append(r.status.Workloads[:known], found...)
}

// tend advances the workloads that are in the given phases, one phase after the other, until a workload fails. It returns
// what's wrong with that one.
func (r *rolloutPass) tend(want target, phases ...v1alpha1.WorkloadPhase) (failed string) {
	for _, phase := range phases {
		for i := range r.status.Workloads {
			w := &r.status.Workloads[i]
			if w.Phase != phase {
				continue
			}
			if r.advance(w, want); w.Phase == v1alpha1.WorkloadFailed {
				return w.Name + ": " + w.Message
			}
		}
	}
	return ""
}

func (r *rolloutPass) advance(w *v1alpha1.RolloutWorkload, want target) {
	d := r.deployment(w)
	switch {
	case w.Phase == v1alpha1.WorkloadHealthy:
		r.checkHealthy(d, w, want)
	case d == nil:
		set(w, v1alpha1.WorkloadSuperseded, "deleted, or replaced by a new Deployment")
	case !optedIn(&d.Spec.Template):
		set(w, v1alpha1.WorkloadOptedOut, "opt-in label removed; runs the source image from Git")
	case !uses(&d.Spec.Template.Spec, r.source):
		set(w, v1alpha1.WorkloadSuperseded, "team changed the image during the rollout")
	case w.Phase == v1alpha1.WorkloadPending:
		r.decideRestart(d, w)
	case teamDeployed(d, w): // don't fight it
		set(w, v1alpha1.WorkloadSuperseded, "team deployed during the rollout")
	default:
		w.WithoutPods = withoutPods(d, w)
		r.followRestart(d, w, want)
	}
}

// decideRestart takes a restart slot for a pending workload. Only the intent is recorded here. The next pass writes the
// restart, so losing either write doesn't restart the Deployment twice or lose track of it.
func (r *rolloutPass) decideRestart(d *appsv1.Deployment, w *v1alpha1.RolloutWorkload) {
	// The Deployment can have changed while it waited. Recovery restarts it regardless, to get off a bad patch.
	if !r.recovering() && r.excludeUnsafe(d, w) {
		return
	}
	if !r.restartAllowed(w.UID) {
		w.Message = "waiting for a restart slot"
		return
	}
	set(w, v1alpha1.WorkloadRestarting, "restarting")
	w.RestartedAt = nextRestart(d.Spec.Template.Annotations[v1alpha1.AnnotationRestartedAt], w.RestartedAt)
	w.Generation, w.TemplateHash = d.Generation, templateHash(d)
}

// restartAllowed reports whether a workload can have one of the cluster-wide restart slots. A slot is held until the new
// pods are ready, not while they're watched for HealthyFor, or each restart would hold up the whole cluster that long.
//
// Until a patch has stayed healthy somewhere, those that are watched count toward the limit for that patch, so that one
// that crashes after a minute doesn't reach more workloads than that. Recovery leaves the patch and doesn't wait for it.
//
// A Deployment with several patched images belongs to several rollouts. They restart it one at a time, so a bad
// patch fails its own rollout and not the others. Recovery doesn't wait: it's what fixes the Deployment.
func (r *rolloutPass) restartAllowed(uid string) bool {
	r.hold()
	for _, from := range []client.Reader{r.Client, r.live} {
		rollouts := r.everyRollout(from)
		restarting, byAnother := map[string]bool{}, false
		for _, ro := range rollouts {
			another := ro.Namespace != r.ro.Namespace || ro.Name != r.ro.Name
			for _, w := range restartingWorkloads(ro) {
				if w.ReadySince == nil {
					restarting[w.UID] = true
				}
				byAnother = byAnother || another && w.UID == uid
			}
		}
		if !restarting[uid] && len(restarting) >= r.config.MaxConcurrentRestarts {
			return false
		}
		if !r.recovering() && (byAnother || r.trying(rollouts) >= r.config.MaxConcurrentRestarts) {
			return false
		}
	}
	return true
}

// everyRollout returns the cluster's rollouts, and this one as well, because the listed one doesn't have what this pass
// decided so far. Every waiting rollout looks at them every few seconds, so they aren't copies: don't change them.
func (r *rolloutPass) everyRollout(from client.Reader) []*v1alpha1.PatchRollout {
	listed := list[v1alpha1.PatchRolloutList](r.pass, from, client.UnsafeDisableDeepCopy).Items
	out := []*v1alpha1.PatchRollout{r.ro}
	for i := range listed {
		out = append(out, &listed[i])
	}
	return out
}

// restartingWorkloads returns the workloads that a rollout is restarting. A failed recovery can end with workloads still
// marked Restarting.
func restartingWorkloads(ro *v1alpha1.PatchRollout) []v1alpha1.RolloutWorkload {
	if ro.Status.Phase.Terminal() {
		return nil
	}
	return inPhase(ro, v1alpha1.WorkloadRestarting)
}

func inPhase(ro *v1alpha1.PatchRollout, phases ...v1alpha1.WorkloadPhase) (out []v1alpha1.RolloutWorkload) {
	for i := range ro.Status.Workloads {
		if slices.Contains(phases, ro.Status.Workloads[i].Phase) {
			out = append(out, ro.Status.Workloads[i])
		}
	}
	return out
}

// exposed returns the workloads that may run a rollout's candidate and haven't stayed healthy on it. Until they have
// recovered, those it broke count as well, or each of them would make room for the next.
func (r *rolloutPass) exposed(ro *v1alpha1.PatchRollout) []v1alpha1.RolloutWorkload {
	if ro.Status.Phase != v1alpha1.RolloutRollingBack {
		return restartingWorkloads(ro)
	}
	var ns corev1.Namespace
	if !r.get(&ns, "", ro.Namespace) || ns.Labels[v1alpha1.LabelNamespaceOptIn] != v1alpha1.OptInValue {
		return nil // recovery is paused, maybe for good, and mustn't hold up the patch everywhere else
	}
	if ro.Status.Restored != "" { // see listForRecovery
		return inPhase(ro, v1alpha1.WorkloadRestarting, v1alpha1.WorkloadPending)
	}
	return inPhase(ro, v1alpha1.WorkloadRestarting, v1alpha1.WorkloadHealthy, v1alpha1.WorkloadFailed)
}

// trying returns how many workloads are exposed to this rollout's patch if it isn't known to work: none has stayed
// healthy on it yet, or it was backed out somewhere. It returns 0 for a patch that is.
func (r *rolloutPass) trying(rollouts []*v1alpha1.PatchRollout) int {
	workloads, healthy, backedOut := map[string]bool{}, false, false
	for _, ro := range rollouts {
		if ro.Spec.Candidate.Digest != r.candidate.Digest {
			continue
		}
		backedOut = backedOut || slices.Contains([]v1alpha1.RolloutPhase{
			v1alpha1.RolloutRollingBack, v1alpha1.RolloutRolledBack, v1alpha1.RolloutRecoveryFailed}, ro.Status.Phase)
		for _, w := range r.exposed(ro) {
			workloads[w.UID] = true
		}
		healthy = healthy || slices.ContainsFunc(ro.Status.Workloads, func(w v1alpha1.RolloutWorkload) bool { return w.Phase == v1alpha1.WorkloadHealthy && !w.WithoutPods })
	}
	if healthy && !backedOut {
		return 0
	}
	return len(workloads)
}

// withoutPods reports whether a Deployment is scaled to zero, or was since its workload became ready.
func withoutPods(d *appsv1.Deployment, w *v1alpha1.RolloutWorkload) bool {
	return replicas(d) == 0 || w.WithoutPods && w.ReadySince != nil
}

// followRestart writes a decided restart to the Deployment, and then watches its new pods become and stay healthy.
func (r *rolloutPass) followRestart(d *appsv1.Deployment, w *v1alpha1.RolloutWorkload, want target) {
	written := restartedSince(d.Spec.Template.Annotations, w.RestartedAt)
	switch {
	// The deadline is for becoming ready. A workload that is ready gets to finish its healthy period.
	case w.ReadySince == nil && time.Since(parseTime(w.RestartedAt)) > r.config.RolloutDeadline || written && deadlineExceeded(d):
		reason := "rollout deadline exceeded"
		if strings.HasPrefix(w.Message, restartRejected) {
			reason += "; " + w.Message
		}
		set(w, v1alpha1.WorkloadFailed, "%s", reason)
	case !written:
		if r.recovering() || !r.excludeUnsafe(d, w) {
			r.writeRestart(d, w)
		}
	case !rolledOut(d):
		w.ReadySince = nil // it must stay ready for HealthyFor without a gap
		w.Message = fmt.Sprintf("%d/%d updated, %d available", d.Status.UpdatedReplicas, replicas(d), d.Status.AvailableReplicas)
	case !r.checkPods(d, w, want): // not healthy yet; the deadline limits how long this can last
		w.ReadySince, w.Message = nil, noPodsSeen
	case w.Phase == v1alpha1.WorkloadFailed:
	case w.ReadySince == nil:
		w.ReadySince = new(metav1.Now())
		w.Message = fmt.Sprintf("running %s; checking it stays healthy", want)
	case age(w.ReadySince) >= r.config.HealthyFor:
		set(w, v1alpha1.WorkloadHealthy, "healthy on %s", want)
	}
}

// writeRestart sets the restart annotation. The lock makes this fail if the team changed the Deployment since it was
// read; the next pass looks again. One Deployment that can't be written must not keep the others' progress from being
// saved.
func (r *rolloutPass) writeRestart(d *appsv1.Deployment, w *v1alpha1.RolloutWorkload) {
	before := client.MergeFromWithOptions(d.DeepCopy(), client.MergeFromWithOptimisticLock{})
	metav1.SetMetaDataAnnotation(&d.Spec.Template.ObjectMeta, v1alpha1.AnnotationRestartedAt, w.RestartedAt)
	r.do(func() error {
		if err := r.Patch(r.ctx, d, before); err != nil && !apierrors.IsConflict(err) {
			w.Message = trimMessage(restartRejected + err.Error())
			r.log("restart rejected", "deployment", w.Name, "error", err.Error())
		}
		return nil
	})
}

// checkHealthy re-checks a healthy workload while others restart and while the patch soaks. Being short of available
// replicas is normal for a while when a Deployment scales up or its pods move to another node, so that only fails the
// patch when it lasts as long as a restart may take. Restarting containers and wrong images fail it right away.
func (r *rolloutPass) checkHealthy(d *appsv1.Deployment, w *v1alpha1.RolloutWorkload, want target) {
	switch {
	// If the team deployed, their new pods are checked by admission and the next rollout.
	case d == nil || teamDeployed(d, w) || r.checkPods(d, w, want) && d.Status.AvailableReplicas >= replicas(d):
		w.UnavailableSince = nil
	case w.Phase == v1alpha1.WorkloadFailed:
	case w.UnavailableSince == nil:
		w.UnavailableSince = new(metav1.Now())
	case age(w.UnavailableSince) > r.config.RolloutDeadline:
		set(w, v1alpha1.WorkloadFailed, "%d/%d available for over %s after the patch", d.Status.AvailableReplicas, replicas(d), r.config.RolloutDeadline)
	}
}

// checkPods fails a workload if containers asking for the source don't run the target image in the Deployment's new
// pods, both in the admitted spec and at runtime, or if they restart. Containers with other images belong to other
// rollouts, or to none. It returns whether the pods it expects were there to check.
func (r *rolloutPass) checkPods(d *appsv1.Deployment, w *v1alpha1.RolloutWorkload, want target) (seen bool) {
	// The template says which containers ask for the source. The pod can't: another webhook may have rewritten the
	// image before admission looked for it, and then nothing in the pod shows that it should have been swapped.
	asking := askingFor(&d.Spec.Template.Spec, r.source)
	// None are expected when scaled to zero, whatever the status still says.
	seen = replicas(d) == 0 || d.Status.AvailableReplicas == 0
	restarts := int32(0)
	for _, pod := range r.podsOf(d) {
		if pod.DeletionTimestamp != nil || !restartedSince(pod.Annotations, w.RestartedAt) {
			continue
		}
		seen = true
		if problem := r.wrongImage(&pod, asking, want); problem != "" {
			set(w, v1alpha1.WorkloadFailed, "pod %s container %s", pod.Name, problem)
			return true
		}
		for _, cs := range containerStatuses(&pod) {
			if asking[cs.Name] {
				restarts += cs.RestartCount
			}
		}
	}
	// The count goes down when pods go away, and the baseline follows it, so that the next restart of a remaining pod
	// still shows.
	if seen && w.RestartBaseline != nil && restarts > *w.RestartBaseline {
		set(w, v1alpha1.WorkloadFailed, "containers restarted after the patch")
	} else if seen {
		w.RestartBaseline = &restarts
	}
	return seen
}

// wrongImage returns the first of the containers in asking that doesn't run the target, and what's wrong with it.
func (r *rolloutPass) wrongImage(pod *corev1.Pod, asking map[string]bool, want target) string {
	for _, c := range containers(&pod.Spec) {
		got := imageref.Canonical(c.Image)
		if !asking[c.Name] || got == imageref.Canonical(want.ref) {
			continue
		}
		if got == r.source {
			return fmt.Sprintf("%s runs the unswapped source %s (missed swap)", c.Name, c.Image)
		}
		return fmt.Sprintf("%s runs %s, want %s", c.Name, c.Image, want.ref)
	}
	for _, cs := range containerStatuses(pod) {
		// One without an ID hasn't started yet, such as in a pod added by scaling up. It isn't available until it has.
		isTarget := func(digest string) bool { return strings.HasSuffix(cs.ImageID, "@"+digest) }
		if asking[cs.Name] && cs.ImageID != "" && !slices.ContainsFunc(want.digests, isTarget) {
			return fmt.Sprintf("%s runtime image %s isn't the target", cs.Name, cs.ImageID)
		}
	}
	return ""
}

func containerStatuses(pod *corev1.Pod) []corev1.ContainerStatus {
	return slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses)
}

// teamDeployed reports whether a Deployment's pod template changed since the controller restarted it. Another
// restart, such as another image's rollout or kubectl rollout restart, doesn't count, and neither does scaling (an HPA
// changing replicas).
func teamDeployed(d *appsv1.Deployment, w *v1alpha1.RolloutWorkload) bool {
	if w.TemplateHash == "" {
		return d.Generation != w.Generation // recorded before template hashes existed
	}
	return templateHash(d) != w.TemplateHash
}

// templateHash identifies a Deployment's pod template, without the restart annotation: a restart doesn't change what
// the pods run.
func templateHash(d *appsv1.Deployment) string {
	t := d.Spec.Template.DeepCopy()
	delete(t.Annotations, v1alpha1.AnnotationRestartedAt)
	raw, _ := json.Marshal(t)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// parseTime reads a restart annotation. One that isn't a time is the zero time.
func parseTime(v string) time.Time {
	t, _ := time.Parse(time.RFC3339, v)
	return t
}

// nextRestart returns a restart time later than the last ones, so pods from before it can be told apart.
func nextRestart(last ...string) string {
	next := time.Now().UTC().Truncate(time.Second)
	for _, v := range last {
		if after := parseTime(v).UTC().Truncate(time.Second).Add(time.Second); after.After(next) {
			next = after
		}
	}
	return next.Format(time.RFC3339)
}

// restartedSince reports whether a pod or pod template has the restart at restartedAt or a later one. Another rollout
// can restart the same Deployment while this one soaks, and admission gives those pods this rollout's image too.
func restartedSince(annotations map[string]string, restartedAt string) bool {
	v := annotations[v1alpha1.AnnotationRestartedAt]
	return v == restartedAt || !parseTime(restartedAt).IsZero() && parseTime(v).After(parseTime(restartedAt))
}

func deadlineExceeded(d *appsv1.Deployment) bool {
	// Before the generation is observed, the conditions are still about the pods before the restart.
	return d.Status.ObservedGeneration >= d.Generation && slices.ContainsFunc(d.Status.Conditions, func(c appsv1.DeploymentCondition) bool {
		return c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse && c.Reason == "ProgressDeadlineExceeded"
	})
}

func rolledOut(d *appsv1.Deployment) bool {
	want := replicas(d)
	return d.Status.ObservedGeneration >= d.Generation &&
		d.Status.UpdatedReplicas == want && d.Status.Replicas == want && d.Status.AvailableReplicas == want
}
