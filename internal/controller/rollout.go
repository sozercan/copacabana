package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/imageref"
)

// RolloutReconciler rolls one candidate patch out to one namespace: approval, swap-list update,
// bounded rolling restarts, image and health checks, soak, and recovery.
type RolloutReconciler struct {
	client.Client
	Config   *Config
	Recorder events.EventRecorder

	mu       sync.Mutex
	reserved map[string]reservation // restart slots taken but maybe not yet visible in the cache, by workload UID
}

// reservation is a restart slot handed to a rollout (namespace/name).
type reservation struct {
	rollout string
	at      time.Time
}

// SetupWithManager registers the reconciler.
func (r *RolloutReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.PatchRollout{}).
		Watches(&v1alpha1.PatchApproval{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
			a, ok := o.(*v1alpha1.PatchApproval)
			if !ok {
				return nil
			}
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: a.Namespace, Name: a.Spec.Rollout}}}
		})).
		Watches(&appsv1.Deployment{}, handler.EnqueueRequestsFromMapFunc(r.rolloutsForDeployment)).
		WithOptions(controllerOptions(2)).
		Complete(r)
}

func (r *RolloutReconciler) rolloutsForDeployment(ctx context.Context, o client.Object) []reconcile.Request {
	var ros v1alpha1.PatchRolloutList
	if err := r.List(ctx, &ros, client.InNamespace(o.GetNamespace())); err != nil {
		return nil
	}
	var out []reconcile.Request
	for _, ro := range ros.Items {
		if !ro.Status.Phase.Terminal() || ro.Status.Phase == v1alpha1.RolloutSucceeded {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&ro)})
		}
	}
	return out
}

// Reconcile advances one PatchRollout.
func (r *RolloutReconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	var ro v1alpha1.PatchRollout
	if err := r.Get(ctx, req.NamespacedName, &ro); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if ro.Status.Phase.Terminal() && ro.Status.Phase != v1alpha1.RolloutSucceeded {
		return ctrl.Result{}, nil
	}
	orig := ro.DeepCopy()
	res, err := r.step(ctx, &ro)
	if err != nil {
		return ctrl.Result{}, err
	}
	if ro.Status.Phase != orig.Status.Phase {
		now := metav1.Now()
		ro.Status.PhaseSince = &now
		logf.FromContext(ctx).Info("rollout phase", "rollout", req.String(), "phase", ro.Status.Phase, "message", ro.Status.Message)
		evType := corev1.EventTypeNormal
		if ro.Status.Phase == v1alpha1.RolloutRollingBack || ro.Status.Phase == v1alpha1.RolloutRecoveryFailed {
			evType = corev1.EventTypeWarning
		}
		r.Recorder.Eventf(&ro, nil, evType, string(ro.Status.Phase), "Rollout", "%s", ro.Status.Message)
		if ro.Status.Phase.Terminal() {
			rolloutsTotal.WithLabelValues(string(ro.Status.Phase)).Inc()
			if ro.Status.Phase == v1alpha1.RolloutSucceeded {
				rolloutDuration.Observe(time.Since(ro.CreationTimestamp.Time).Seconds())
			}
		}
	}
	if err := r.Status().Patch(ctx, &ro, client.MergeFrom(orig)); err != nil {
		return ctrl.Result{}, err
	}
	return res, nil
}

func (r *RolloutReconciler) step(ctx context.Context, ro *v1alpha1.PatchRollout) (ctrl.Result, error) {
	poll := ctrl.Result{RequeueAfter: 5 * time.Second}

	var ns corev1.Namespace
	if err := r.Get(ctx, client.ObjectKey{Name: ro.Namespace}, &ns); err != nil {
		return ctrl.Result{}, err
	}
	if ns.Labels[v1alpha1.LabelNamespaceOptIn] != v1alpha1.OptInValue && ro.Status.Phase != "" {
		pause(ro)
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}

	// A team can fail the rollout for its group during an incident. This also works after success,
	// as long as this rollout's candidate is still the selected patch.
	if ro.Status.Phase != v1alpha1.RolloutRollingBack && ro.Status.Phase != "" {
		if who, named, err := r.failRequested(ctx, ro); err != nil {
			return ctrl.Result{}, err
		} else if who != "" {
			if ro.Status.Phase == v1alpha1.RolloutSucceeded {
				selected, err := r.candidateSelected(ctx, ro)
				if err != nil || !selected {
					return ctrl.Result{}, err
				}
			}
			if ro.Status.Phase == v1alpha1.RolloutPending || ro.Status.Phase == v1alpha1.RolloutAwaitingApproval {
				// "true" doesn't say which patch it's about, and here it's usually left over from backing out an
				// earlier one. Cancelling is final, so hold the rollout until the team removes it or names this one.
				if !named {
					ro.Status.Message = fmt.Sprintf("on hold: %s still has %s=true; remove it to continue, or set it to %s to skip this patch",
						who, v1alpha1.AnnotationFailRollout, ro.Name)
					return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
				}
				ro.Status.Phase = v1alpha1.RolloutRolledBack
				ro.Status.Message = "cancelled before selection by " + who
				return ctrl.Result{}, nil
			}
			return r.startRecovery(ctx, ro, "failed by team request on "+who)
		}
	}

	switch ro.Status.Phase {
	case "", v1alpha1.RolloutPending:
		if err := r.discover(ctx, ro); err != nil {
			return ctrl.Result{}, err
		}
		ro.Status.Phase = v1alpha1.RolloutAwaitingApproval
		ro.Status.Message = "waiting for approval of " + ro.Spec.Candidate.Tag
		return ctrl.Result{Requeue: true}, nil

	case v1alpha1.RolloutAwaitingApproval:
		if err := r.discover(ctx, ro); err != nil {
			return ctrl.Result{}, err
		}
		if ns.Labels[v1alpha1.LabelApproval] == "automatic" {
			ro.Status.ApprovedBy = "policy:automatic"
		} else {
			var approvals v1alpha1.PatchApprovalList
			if err := r.List(ctx, &approvals, client.InNamespace(ro.Namespace)); err != nil {
				return ctrl.Result{}, err
			}
			for _, a := range approvals.Items {
				if a.Spec.Rollout == ro.Name && a.Spec.CandidateDigest == ro.Spec.Candidate.Digest {
					ro.Status.ApprovedBy = "patchapproval/" + a.Name
				}
			}
		}
		if ro.Status.ApprovedBy == "" {
			ro.Status.Message = "waiting for approval of " + ro.Spec.Candidate.Tag
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		ro.Status.Phase = v1alpha1.RolloutSelecting
		ro.Status.Message = "approved by " + ro.Status.ApprovedBy
		return ctrl.Result{Requeue: true}, nil

	case v1alpha1.RolloutSelecting:
		if blocker, err := r.selectCandidate(ctx, ro); err != nil {
			return ctrl.Result{}, err
		} else if blocker != "" {
			ro.Status.PhaseSince = ptr.To(metav1.Now()) // the dry run's deadline starts once this one is selected
			ro.Status.Message = "waiting for rollout " + blocker + ", which is changing the same Deployment"
			return poll, nil
		}
		ok, got, err := r.dryRun(ctx, ro, ro.Spec.Candidate.Ref)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !ok {
			if ro.Status.PhaseSince != nil && time.Since(ro.Status.PhaseSince.Time) > admissionGrace {
				return r.startRecovery(ctx, ro, "admission didn't apply the new mapping in a dry run; got "+got)
			}
			ro.Status.Message = "waiting for admission to apply the new mapping; got " + got
			return poll, nil
		}
		ro.Status.Phase = v1alpha1.RolloutRestarting
		ro.Status.Message = "admission dry run returned the patched image; restarting workloads"
		return ctrl.Result{Requeue: true}, nil

	case v1alpha1.RolloutRestarting:
		if err := r.discover(ctx, ro); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.refreshAliases(ctx, ro); err != nil {
			return ctrl.Result{}, err
		}
		// Workloads that are done keep being checked while the others wait for a restart slot, so a patch that
		// breaks an early one doesn't reach the rest.
		if failed, err := r.soakCheck(ctx, ro); err != nil {
			return ctrl.Result{}, err
		} else if failed != "" {
			return r.startRecovery(ctx, ro, failed)
		}
		done, failed, err := r.progress(ctx, ro, r.candidateTarget(ro))
		if err != nil {
			return ctrl.Result{}, err
		}
		if failed != "" {
			return r.startRecovery(ctx, ro, failed)
		}
		if !done {
			return poll, nil
		}
		ro.Status.Phase = v1alpha1.RolloutSoaking
		ro.Status.Message = fmt.Sprintf("all workloads healthy; soaking for %s", r.Config.Soak)
		return poll, nil

	case v1alpha1.RolloutSoaking:
		if failed, err := r.soakCheck(ctx, ro); err != nil {
			return ctrl.Result{}, err
		} else if failed != "" {
			return r.startRecovery(ctx, ro, failed)
		}
		if ro.Status.PhaseSince != nil && time.Since(ro.Status.PhaseSince.Time) < r.Config.Soak {
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		for _, w := range ro.Status.Workloads {
			if w.UnavailableSince != nil { // not known-good until it recovers; soakCheck fails it if it doesn't
				ro.Status.Message = "soak elapsed; waiting for " + w.Name + " to be fully available"
				return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
			}
		}
		if err := r.clearEntryRollout(ctx, ro); err != nil {
			return ctrl.Result{}, err
		}
		ro.Status.Phase = v1alpha1.RolloutSucceeded
		ro.Status.Message = ro.Spec.Candidate.Tag + " is the new known-good patch"
		return ctrl.Result{RequeueAfter: time.Minute}, nil

	case v1alpha1.RolloutSucceeded:
		// Workloads created later can spell the source in a way admission doesn't know yet.
		if err := r.refreshAliases(ctx, ro); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Minute}, nil

	case v1alpha1.RolloutRollingBack:
		want := r.restoredTarget(ctx, ro)
		if ready, err := r.recoveryReady(ctx, ro, want); err != nil {
			return ctrl.Result{}, err
		} else if !ready {
			return poll, nil
		}
		done, failed, err := r.progress(ctx, ro, want)
		if err != nil {
			return ctrl.Result{}, err
		}
		if failed != "" {
			ro.Status.Phase = v1alpha1.RolloutRecoveryFailed
			ro.Status.Message = "recovery failed, operator action needed: " + failed
			return ctrl.Result{}, r.clearEntryRollout(ctx, ro)
		}
		if !done {
			return poll, nil
		}
		ro.Status.Phase = v1alpha1.RolloutRolledBack
		ro.Status.Message = "restored " + ro.Status.Restored + " and workloads recovered; " + ro.Status.Message
		return ctrl.Result{}, r.clearEntryRollout(ctx, ro)
	}
	return ctrl.Result{}, nil
}

// admissionGrace is how long admission may take to apply a changed SwapList.
const admissionGrace = time.Minute

// pause holds a rollout whose namespace isn't opted in. The controller may not write there, and admission doesn't
// swap, so nothing can progress. Restart slots are given up. After opting in again, the rollout restarts and checks
// its workloads from the start, because their pods may have been replaced without a swap.
func pause(ro *v1alpha1.PatchRollout) {
	switch ro.Status.Phase {
	case v1alpha1.RolloutSucceeded:
		return
	case v1alpha1.RolloutRestarting, v1alpha1.RolloutSoaking:
		ro.Status.Phase = v1alpha1.RolloutSelecting
	}
	for i := range ro.Status.Workloads {
		w := &ro.Status.Workloads[i]
		if w.Phase == v1alpha1.WorkloadRestarting || w.Phase == v1alpha1.WorkloadHealthy {
			w.Phase, w.Message = v1alpha1.WorkloadPending, "paused"
			w.ReadySince, w.RestartBaseline, w.UnavailableSince = nil, nil, nil
		}
	}
	ro.Status.PhaseSince = ptr.To(metav1.Now())
	if ro.Status.Phase == v1alpha1.RolloutRollingBack {
		return // keep the message: it says why the patch failed
	}
	ro.Status.Message = fmt.Sprintf("paused: the namespace isn't labelled %s=%s", v1alpha1.LabelNamespaceOptIn, v1alpha1.OptInValue)
}

// recoveryReady reports whether admission applies the restored mapping, so that recovery doesn't recreate pods with
// the failed candidate. It stops waiting after admissionGrace: recovery then goes ahead and checks what pods run.
func (r *RolloutReconciler) recoveryReady(ctx context.Context, ro *v1alpha1.PatchRollout, want target) (bool, error) {
	pending := slices.ContainsFunc(ro.Status.Workloads, func(w v1alpha1.RolloutWorkload) bool { return w.Phase == v1alpha1.WorkloadPending })
	if !pending || want.ref == "" || ro.Status.PhaseSince == nil || time.Since(ro.Status.PhaseSince.Time) > admissionGrace {
		return true, nil
	}
	if want.ref == ro.Spec.Candidate.Ref {
		return false, nil // the cache doesn't show the restored SwapList yet
	}
	ok, _, err := r.dryRun(ctx, ro, want.ref)
	return ok, err
}

// discover adds opted-in Deployments in the namespace that ask for the source and aren't tracked yet.
// It runs again on every pass until the workloads are restarted, so Deployments created while the rollout
// waits for approval are restarted too, and again when recovery starts.
func (r *RolloutReconciler) discover(ctx context.Context, ro *v1alpha1.PatchRollout) error {
	var deps appsv1.DeploymentList
	if err := r.List(ctx, &deps, client.InNamespace(ro.Namespace)); err != nil {
		return err
	}
	tracked := map[string]bool{}
	for _, w := range ro.Status.Workloads {
		tracked[w.UID] = true
	}
	// Other kinds are listed so the rollout says what it didn't restart. Admission swaps their pods when they next
	// restart, and the missed-swap detector covers pods that slip through.
	templates, err := optedInTemplates(ctx, r.Client, ro.Namespace)
	if err != nil {
		return err
	}
	for _, t := range templates {
		if t.kind == "Deployment" || t.kind == "CronJob" || tracked[string(t.obj.GetUID())] || !usesSource(t.spec, ro.Spec.Source) {
			continue
		}
		ro.Status.Workloads = append(ro.Status.Workloads, v1alpha1.RolloutWorkload{
			Kind: t.kind, Name: t.obj.GetName(), UID: string(t.obj.GetUID()), Phase: v1alpha1.WorkloadIneligible,
			Message: t.kind + "s aren't restarted; admission applies the patch when its pods are next recreated",
		})
	}
	for i := range deps.Items {
		d := &deps.Items[i]
		if tracked[string(d.UID)] || d.DeletionTimestamp != nil {
			continue
		}
		if d.Spec.Template.Labels[v1alpha1.LabelWorkloadOptIn] != v1alpha1.OptInValue || !usesSource(&d.Spec.Template.Spec, ro.Spec.Source) {
			continue
		}
		w := v1alpha1.RolloutWorkload{Name: d.Name, UID: string(d.UID), Phase: v1alpha1.WorkloadPending}
		if reason := eligibility(d, ro.Spec.Source); reason != "" && r.Config.RequireSafeStrategy {
			w.Phase = v1alpha1.WorkloadIneligible
			w.Message = reason + "; admission still applies the patch when this Deployment next creates pods"
		}
		ro.Status.Workloads = append(ro.Status.Workloads, w)
	}
	return nil
}

func usesSource(spec *corev1.PodSpec, source string) bool {
	for _, img := range templateImages(spec) {
		if p, err := imageref.Parse(img); err == nil && p.Canonical() == source {
			return true
		}
	}
	return false
}

// eligibility returns why a Deployment can't be restarted safely, or "".
func eligibility(d *appsv1.Deployment, source string) string {
	if d.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType {
		return "uses the Recreate strategy"
	}
	replicas := int(ptr.Deref(d.Spec.Replicas, 1))
	ru := d.Spec.Strategy.RollingUpdate
	maxUnavailable := intstr.FromString("25%")
	maxSurge := intstr.FromString("25%")
	if ru != nil {
		if ru.MaxUnavailable != nil {
			maxUnavailable = *ru.MaxUnavailable
		}
		if ru.MaxSurge != nil {
			maxSurge = *ru.MaxSurge
		}
	}
	if v, _ := intstr.GetScaledValueFromIntOrPercent(&maxUnavailable, replicas, false); v != 0 {
		return "maxUnavailable isn't 0"
	}
	if v, _ := intstr.GetScaledValueFromIntOrPercent(&maxSurge, replicas, true); v == 0 {
		return "maxSurge is 0"
	}
	for _, c := range d.Spec.Template.Spec.Containers {
		if p, err := imageref.Parse(c.Image); err == nil && p.Canonical() == source && c.ReadinessProbe == nil {
			return "container " + c.Name + " has no readiness probe"
		}
	}
	return ""
}

func (r *RolloutReconciler) getSwapList(ctx context.Context, ns string) (*v1alpha1.SwapList, bool, error) {
	sw := &v1alpha1.SwapList{}
	err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: v1alpha1.SwapListName}, sw)
	if apierrors.IsNotFound(err) {
		return &v1alpha1.SwapList{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: v1alpha1.SwapListName}}, false, nil
	}
	return sw, err == nil, err
}

func (r *RolloutReconciler) saveSwapList(ctx context.Context, sw *v1alpha1.SwapList, exists bool) error {
	sw.RebuildImages()
	if exists {
		return r.Update(ctx, sw)
	}
	return r.Create(ctx, sw)
}

// selectCandidate points the swap-list entry at the candidate, keeping the old selection as Previous. It returns the
// name of the rollout to wait for, if there is one, and selects nothing then.
func (r *RolloutReconciler) selectCandidate(ctx context.Context, ro *v1alpha1.PatchRollout) (blocker string, err error) {
	sw, exists, err := r.getSwapList(ctx, ro.Namespace)
	if err != nil {
		return "", err
	}
	p, err := imageref.Parse(ro.Spec.Source)
	if err != nil {
		return "", err
	}
	e := sw.Entry(ro.Spec.Source)
	if e != nil && e.Selected != nil && e.Selected.Digest == ro.Spec.Candidate.Digest && e.Rollout == ro.Name {
		return "", nil // already selected by this rollout
	}
	if blocker, err := r.blockedBy(ctx, ro, sw); err != nil || blocker != "" {
		return blocker, err
	}
	if e == nil {
		sw.Spec.Entries = append(sw.Spec.Entries, v1alpha1.SwapEntry{Source: ro.Spec.Source})
		e = &sw.Spec.Entries[len(sw.Spec.Entries)-1]
	}
	if e.Selected != nil && e.Selected.Digest != ro.Spec.Candidate.Digest {
		e.Previous = e.Selected.DeepCopy()
	}
	cand := ro.Spec.Candidate
	e.Selected = &cand
	if e.Aliases, err = r.aliases(ctx, ro.Namespace, p); err != nil {
		return "", err
	}
	e.SourceDigest = ro.Spec.SourceDigest
	e.Fallback = p.Repository + "@" + ro.Spec.SourceDigest
	e.Rollout = ro.Name
	return "", r.saveSwapList(ctx, sw, exists)
}

// blockedBy returns a rollout that is restarting or recovering a Deployment this rollout would also restart. If both
// patches were selected at once, the first restart would apply both, and one could be blamed for the other. The
// SwapList decides who goes first: two rollouts selecting at the same time conflict on writing it. It doesn't wait
// for soaking rollouts, since a day of soak for each image would leave Deployments with several of them unpatched.
func (r *RolloutReconciler) blockedBy(ctx context.Context, ro *v1alpha1.PatchRollout, sw *v1alpha1.SwapList) (string, error) {
	mine := map[string]bool{}
	for _, w := range ro.Status.Workloads {
		mine[w.UID] = w.Phase != v1alpha1.WorkloadIneligible
	}
	for _, e := range sw.Spec.Entries {
		if e.Rollout == "" || e.Rollout == ro.Name {
			continue
		}
		var other v1alpha1.PatchRollout
		if err := r.Get(ctx, client.ObjectKey{Namespace: ro.Namespace, Name: e.Rollout}, &other); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return "", err
		}
		if other.Status.Phase.Terminal() || other.Status.Phase == v1alpha1.RolloutSoaking {
			continue
		}
		for _, w := range other.Status.Workloads {
			if mine[w.UID] && w.Phase != v1alpha1.WorkloadIneligible {
				return other.Name, nil
			}
		}
	}
	return "", nil
}

// startRecovery restores the previous patch, or the pinned source for a first patch, and replaces affected pods.
func (r *RolloutReconciler) startRecovery(ctx context.Context, ro *v1alpha1.PatchRollout, reason string) (ctrl.Result, error) {
	sw, exists, err := r.getSwapList(ctx, ro.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if e := sw.Entry(ro.Spec.Source); e != nil && e.Selected != nil && e.Selected.Digest == ro.Spec.Candidate.Digest {
		e.Selected = e.Previous
		e.Previous = nil
		e.Rollout = ro.Name
		if err := r.saveSwapList(ctx, sw, exists); err != nil {
			return ctrl.Result{}, err
		}
		ro.Status.Restored = e.Fallback + " (unpatched source, pinned)"
		if e.Selected != nil {
			ro.Status.Restored = e.Selected.Tag
		}
	}
	// Replace every pod that may run the candidate. Workloads whose image the team changed or that opted out stay
	// alone. A team deploy that keeps the image doesn't exempt a workload: admission gave its new pods the
	// candidate too, and restarting keeps the team's template.
	// Deployments created since the last pass are picked up first: admission may have given them the candidate.
	if err := r.discover(ctx, ro); err != nil {
		return ctrl.Result{}, err
	}
	for i := range ro.Status.Workloads {
		w := &ro.Status.Workloads[i]
		switch w.Phase {
		case v1alpha1.WorkloadRestarting, v1alpha1.WorkloadHealthy, v1alpha1.WorkloadFailed:
			w.Phase = v1alpha1.WorkloadPending
			w.ReadySince, w.RestartBaseline, w.UnavailableSince, w.Message = nil, nil, nil, "recovery"
		case v1alpha1.WorkloadPending:
			runs, err := r.runsDigest(ctx, ro.Namespace, w.Name, ro.Spec.Candidate.Digest)
			if err != nil {
				return ctrl.Result{}, err
			}
			if runs {
				w.Message = "recovery: pods were admitted with the candidate"
			} else {
				w.Phase = v1alpha1.WorkloadSuperseded
				w.Message = "never restarted onto the candidate"
			}
		}
	}
	ro.Status.Phase = v1alpha1.RolloutRollingBack
	ro.Status.Message = reason
	return ctrl.Result{Requeue: true}, nil
}

// aliases returns every spelling admission must match for a source: the standard forms (Docker Hub short
// names and so on) plus the exact strings the namespace's opted-in workloads use, such as tag@digest.
func (r *RolloutReconciler) aliases(ctx context.Context, ns string, source imageref.Parsed) ([]string, error) {
	out := imageref.Aliases(source)
	standard := len(out)
	templates, err := optedInTemplates(ctx, r.Client, ns)
	if err != nil {
		return nil, err
	}
	for _, t := range templates {
		for _, img := range templateImages(t.spec) {
			if isSource(img, source.Canonical()) && !slices.Contains(out, img) {
				out = append(out, img)
			}
		}
	}
	slices.Sort(out[standard:]) // listing order varies, and must not look like a change
	return out, nil
}

// refreshAliases adds spellings that workloads created since selection use, while this rollout's candidate is
// selected and no other rollout is changing the entry.
func (r *RolloutReconciler) refreshAliases(ctx context.Context, ro *v1alpha1.PatchRollout) error {
	sw, exists, err := r.getSwapList(ctx, ro.Namespace)
	if err != nil || !exists {
		return err
	}
	e := sw.Entry(ro.Spec.Source)
	if e == nil || e.Rollout != "" && e.Rollout != ro.Name || e.Selected == nil || e.Selected.Digest != ro.Spec.Candidate.Digest {
		return nil
	}
	p, err := imageref.Parse(ro.Spec.Source)
	if err != nil {
		return err
	}
	want, err := r.aliases(ctx, ro.Namespace, p)
	if err != nil {
		return err
	}
	if slices.Equal(want, e.Aliases) {
		return nil
	}
	e.Aliases = want
	return r.saveSwapList(ctx, sw, exists)
}

// teamDeployed reports whether a Deployment's pod template changed since the controller restarted it. Another
// restart, such as another image's rollout or kubectl rollout restart, doesn't count.
func teamDeployed(d *appsv1.Deployment, w *v1alpha1.RolloutWorkload) bool {
	if w.TemplateHash == "" {
		return d.Generation != w.Generation // recorded before template hashes existed
	}
	return templateHash(d) != w.TemplateHash
}

// runsDigest reports whether any pod of a Deployment was admitted with an image pinned to digest.
func (r *RolloutReconciler) runsDigest(ctx context.Context, ns, name, digest string) (bool, error) {
	var d appsv1.Deployment
	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &d); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	sel, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
	if err != nil {
		return false, err
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return false, err
	}
	for _, p := range pods.Items {
		for _, c := range append(slices.Clone(p.Spec.InitContainers), p.Spec.Containers...) {
			if strings.HasSuffix(c.Image, "@"+digest) {
				return true, nil
			}
		}
	}
	return false, nil
}

func (r *RolloutReconciler) clearEntryRollout(ctx context.Context, ro *v1alpha1.PatchRollout) error {
	sw, exists, err := r.getSwapList(ctx, ro.Namespace)
	if err != nil || !exists {
		return err
	}
	if e := sw.Entry(ro.Spec.Source); e != nil && e.Rollout == ro.Name {
		e.Rollout = ""
		return r.saveSwapList(ctx, sw, true)
	}
	return nil
}

func (r *RolloutReconciler) candidateSelected(ctx context.Context, ro *v1alpha1.PatchRollout) (bool, error) {
	sw, exists, err := r.getSwapList(ctx, ro.Namespace)
	if err != nil || !exists {
		return false, err
	}
	e := sw.Entry(ro.Spec.Source)
	return e != nil && e.Selected != nil && e.Selected.Digest == ro.Spec.Candidate.Digest, nil
}

// failRequested returns the Deployment that asked to fail this rollout, if any, and whether it named this rollout
// rather than saying "true".
// Any Deployment the rollout tracks, or any opted-in Deployment that asks for the source (including ones
// created after the restarts, whose pods admission gave the candidate), can request it.
func (r *RolloutReconciler) failRequested(ctx context.Context, ro *v1alpha1.PatchRollout) (who string, named bool, err error) {
	var deps appsv1.DeploymentList
	if err := r.List(ctx, &deps, client.InNamespace(ro.Namespace)); err != nil {
		return "", false, err
	}
	tracked := map[string]bool{}
	for _, w := range ro.Status.Workloads {
		tracked[w.UID] = true
	}
	for i := range deps.Items {
		d := &deps.Items[i]
		v := d.Annotations[v1alpha1.AnnotationFailRollout]
		if v != ro.Name && v != "true" {
			continue
		}
		if tracked[string(d.UID)] ||
			d.Spec.Template.Labels[v1alpha1.LabelWorkloadOptIn] == v1alpha1.OptInValue && usesSource(&d.Spec.Template.Spec, ro.Spec.Source) {
			who = "deployment/" + d.Name
			if v == ro.Name {
				return who, true, nil
			}
		}
	}
	return who, false, nil
}

// target is what pods must run: the image reference and every digest that counts as that image.
type target struct {
	ref     string
	digests []string
}

func (r *RolloutReconciler) candidateTarget(ro *v1alpha1.PatchRollout) target {
	t := target{ref: ro.Spec.Candidate.Ref, digests: []string{ro.Spec.Candidate.Digest}}
	for _, p := range ro.Spec.Candidate.Platforms {
		t.digests = append(t.digests, p.PatchedDigest)
	}
	return t
}

func (r *RolloutReconciler) restoredTarget(ctx context.Context, ro *v1alpha1.PatchRollout) target {
	sw, _, err := r.getSwapList(ctx, ro.Namespace)
	if err != nil {
		return target{}
	}
	e := sw.Entry(ro.Spec.Source)
	if e == nil {
		return target{}
	}
	if e.Selected != nil {
		t := target{ref: e.Selected.Ref, digests: []string{e.Selected.Digest}}
		for _, p := range e.Selected.Platforms {
			t.digests = append(t.digests, p.PatchedDigest)
		}
		return t
	}
	t := target{ref: e.Fallback, digests: []string{e.SourceDigest}}
	var si v1alpha1.SourceImage
	if err := r.Get(ctx, client.ObjectKey{Name: ro.Spec.SourceImage}, &si); err == nil {
		for _, p := range si.Spec.Platforms {
			t.digests = append(t.digests, p.Digest)
		}
	}
	return t
}

// dryRun asks the API server to admit a probe pod and reports whether admission swapped in want, and what it did
// instead. A policy that rejects the pod, such as signature enforcement, counts as not swapping.
func (r *RolloutReconciler) dryRun(ctx context.Context, ro *v1alpha1.PatchRollout, want string) (bool, string, error) {
	p, err := imageref.Parse(ro.Spec.Source)
	if err != nil {
		return false, "", err
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "copa-dryrun-",
			Namespace:    ro.Namespace,
			Labels:       map[string]string{v1alpha1.LabelWorkloadOptIn: v1alpha1.OptInValue},
		},
		Spec: corev1.PodSpec{
			// Allowed under every Pod Security level. The pod never runs.
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   ptr.To(true),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:  "probe",
				Image: imageref.Aliases(p)[0],
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
		},
	}
	if err := r.Create(ctx, pod, client.DryRunAll); apierrors.IsForbidden(err) || apierrors.IsInvalid(err) {
		return false, trimMessage("rejected: " + err.Error()), nil
	} else if err != nil {
		return false, "", fmt.Errorf("dry-run pod create: %w", err)
	}
	got := pod.Spec.Containers[0].Image
	return got == want, got, nil
}

// progress restarts Pending workloads within the concurrency limit and checks the ones restarting.
// It returns done when no workload is pending or restarting, and a failure reason if one failed.
func (r *RolloutReconciler) progress(ctx context.Context, ro *v1alpha1.PatchRollout, want target) (bool, string, error) {
	if want.ref == "" {
		return false, "", fmt.Errorf("no target image for %s", ro.Spec.Source)
	}
	done := true
	for i := range ro.Status.Workloads {
		w := &ro.Status.Workloads[i]
		if w.Phase != v1alpha1.WorkloadPending && w.Phase != v1alpha1.WorkloadRestarting {
			continue
		}
		var d appsv1.Deployment
		err := r.Get(ctx, client.ObjectKey{Namespace: ro.Namespace, Name: w.Name}, &d)
		switch {
		case apierrors.IsNotFound(err):
			w.Phase, w.Message = v1alpha1.WorkloadSuperseded, "deleted"
			continue
		case err != nil:
			return false, "", err
		case string(d.UID) != w.UID:
			w.Phase, w.Message = v1alpha1.WorkloadSuperseded, "replaced by a new Deployment"
			continue
		case d.Spec.Template.Labels[v1alpha1.LabelWorkloadOptIn] != v1alpha1.OptInValue:
			w.Phase, w.Message = v1alpha1.WorkloadOptedOut, "opt-in label removed; runs the source image from Git"
			continue
		case !usesSource(&d.Spec.Template.Spec, ro.Spec.Source):
			w.Phase, w.Message = v1alpha1.WorkloadSuperseded, "team changed the image during the rollout"
			continue
		}

		if w.Phase == v1alpha1.WorkloadPending {
			ok, err := r.reserveRestart(ctx, ro, w.UID)
			if err != nil {
				return false, "", err
			}
			if !ok {
				done = false
				w.Message = "waiting for a restart slot"
				continue
			}
			restartedAt := time.Now().UTC().Format(time.RFC3339)
			p := client.MergeFrom(d.DeepCopy())
			if d.Spec.Template.Annotations == nil {
				d.Spec.Template.Annotations = map[string]string{}
			}
			d.Spec.Template.Annotations[v1alpha1.AnnotationRestartedAt] = restartedAt
			if err := r.Patch(ctx, &d, p); err != nil {
				return false, "", err
			}
			w.Phase, w.RestartedAt, w.Generation, w.Message = v1alpha1.WorkloadRestarting, restartedAt, d.Generation, "restarting"
			w.TemplateHash = templateHash(&d)
			done = false
			continue
		}

		// Restarting: a different pod template than ours means a team deployed. Don't fight it. Scaling (an HPA
		// changing replicas) bumps the generation but keeps the template, so it doesn't count.
		if teamDeployed(&d, w) {
			w.Phase, w.Message = v1alpha1.WorkloadSuperseded, "team deployed during the rollout"
			continue
		}
		done = false
		started, _ := time.Parse(time.RFC3339, w.RestartedAt)
		if deadlineExceeded(&d) || time.Since(started) > r.Config.RolloutDeadline {
			w.Phase, w.Message = v1alpha1.WorkloadFailed, "rollout deadline exceeded"
			return false, fmt.Sprintf("%s: rollout deadline exceeded", w.Name), nil
		}
		if !rolledOut(&d) {
			w.ReadySince = nil // it must stay ready for HealthyFor without a gap
			w.Message = fmt.Sprintf("%d/%d updated, %d available", d.Status.UpdatedReplicas, ptr.Deref(d.Spec.Replicas, 1), d.Status.AvailableReplicas)
			continue
		}
		restarts, problem, err := r.checkPods(ctx, &d, w.RestartedAt, ro.Spec.Source, want)
		if err != nil {
			return false, "", err
		}
		if problem != "" {
			w.Phase, w.Message = v1alpha1.WorkloadFailed, problem
			return false, w.Name + ": " + problem, nil
		}
		if w.RestartBaseline == nil {
			w.RestartBaseline = ptr.To(restarts)
		}
		if restarts > *w.RestartBaseline {
			w.Phase, w.Message = v1alpha1.WorkloadFailed, "containers restarted after the patch"
			return false, w.Name + ": containers restarted after the patch", nil
		}
		if w.ReadySince == nil {
			w.ReadySince = ptr.To(metav1.Now())
			w.Message = "running " + shortRef(want.ref) + "; checking it stays healthy"
			continue
		}
		if time.Since(w.ReadySince.Time) >= r.Config.HealthyFor {
			w.Phase, w.Message = v1alpha1.WorkloadHealthy, "healthy on "+shortRef(want.ref)
		}
	}
	return done, "", nil
}

func shortRef(ref string) string {
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		ref = ref[i+1:]
	}
	if i := strings.Index(ref, "@sha256:"); i >= 0 && len(ref) > i+20 {
		ref = ref[:i+20]
	}
	return ref
}

// reserveRestart takes one of the cluster-wide restart slots for a workload. Rollouts reconcile in parallel and
// the cache shows another rollout's restart only after its status is written, so slots handed out but not yet
// visible are held in memory until the cache catches up (or for two minutes, if the status write failed).
//
// A Deployment with several patched images belongs to several rollouts. They restart it one at a time, so a bad
// patch fails its own rollout and not the others. Recovery doesn't wait: it's what fixes the Deployment.
func (r *RolloutReconciler) reserveRestart(ctx context.Context, ro *v1alpha1.PatchRollout, uid string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var all v1alpha1.PatchRolloutList
	if err := r.List(ctx, &all); err != nil {
		return false, err
	}
	self := client.ObjectKeyFromObject(ro).String()
	busy, takenByOther := map[string]bool{}, false
	for i := range all.Items {
		other := &all.Items[i]
		if other.Status.Phase.Terminal() {
			continue // a failed recovery can end with workloads still marked Restarting
		}
		for _, w := range other.Status.Workloads {
			if w.Phase == v1alpha1.WorkloadRestarting {
				busy[w.UID] = true
				takenByOther = takenByOther || w.UID == uid && client.ObjectKeyFromObject(other).String() != self
			}
		}
	}
	if r.reserved == nil {
		r.reserved = map[string]reservation{}
	}
	for u, res := range r.reserved {
		if busy[u] || time.Since(res.at) > 2*time.Minute {
			delete(r.reserved, u)
			continue
		}
		busy[u] = true
		takenByOther = takenByOther || u == uid && res.rollout != self
	}
	if takenByOther && ro.Status.Phase != v1alpha1.RolloutRollingBack {
		return false, nil
	}
	if !busy[uid] && len(busy) >= r.Config.MaxConcurrentRestarts {
		return false, nil
	}
	r.reserved[uid] = reservation{rollout: self, at: time.Now()}
	return true, nil
}

func deadlineExceeded(d *appsv1.Deployment) bool {
	for _, c := range d.Status.Conditions {
		if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse && c.Reason == "ProgressDeadlineExceeded" {
			return true
		}
	}
	return false
}

func rolledOut(d *appsv1.Deployment) bool {
	want := ptr.Deref(d.Spec.Replicas, 1)
	return d.Status.ObservedGeneration >= d.Generation &&
		d.Status.UpdatedReplicas == want &&
		d.Status.Replicas == want &&
		d.Status.AvailableReplicas == want
}

// checkPods verifies that containers asking for source run the target image in the Deployment's new pods, both in
// the admitted spec and at runtime. Containers with other images belong to other rollouts, or to none.
// It returns the total restart count of the containers it checked.
func (r *RolloutReconciler) checkPods(ctx context.Context, d *appsv1.Deployment, restartedAt, source string, want target) (int32, string, error) {
	sel, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
	if err != nil {
		return 0, "", err
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(d.Namespace), client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return 0, "", err
	}
	sw, _, err := r.getSwapList(ctx, d.Namespace)
	if err != nil {
		return 0, "", err
	}
	var restarts int32
	checked := 0
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil || !fromRestart(pod, restartedAt) {
			continue
		}
		checked++
		swapped := swappedImages(pod.Annotations[v1alpha1.AnnotationSwapped])
		names := map[string]bool{}
		for _, c := range append(slices.Clone(pod.Spec.InitContainers), pod.Spec.Containers...) {
			orig, isSwapped := swapped[c.Name]
			asked := isSwapped && isSource(orig, source)
			// Running the source itself counts too, unless admission put it there for another reference: a tag
			// recovered to its pinned digest, which can be the source of this rollout.
			byAdmission := isSwapped && orig != c.Image && sw.Spec.Images[orig] == c.Image
			unswapped := isSource(c.Image, source) && !byAdmission
			switch {
			case !asked && !unswapped:
			case c.Image == want.ref:
				names[c.Name] = true
			case unswapped:
				return 0, fmt.Sprintf("pod %s container %s runs the unswapped source %s (missed swap)", pod.Name, c.Name, c.Image), nil
			default:
				return 0, fmt.Sprintf("pod %s container %s runs %s, want %s", pod.Name, c.Name, c.Image, want.ref), nil
			}
		}
		statuses := append(slices.Clone(pod.Status.InitContainerStatuses), pod.Status.ContainerStatuses...)
		for _, cs := range statuses {
			if !names[cs.Name] {
				continue
			}
			restarts += cs.RestartCount
			if cs.ImageID == "" {
				continue // not started yet, such as a pod added by scaling up; it isn't available until it has one
			}
			if !slices.ContainsFunc(want.digests, func(dg string) bool { return strings.HasSuffix(cs.ImageID, "@"+dg) }) {
				return 0, fmt.Sprintf("pod %s container %s runtime image %s isn't the target", pod.Name, cs.Name, cs.ImageID), nil
			}
		}
	}
	if checked == 0 && d.Status.AvailableReplicas > 0 { // none are expected when scaled to zero
		return 0, "no pods from the restart found", nil
	}
	return restarts, "", nil
}

// isSource reports whether an image string means the canonical source reference.
func isSource(image, source string) bool {
	p, err := imageref.Parse(image)
	return err == nil && p.Canonical() == source
}

// fromRestart reports whether a pod was created by the restart at restartedAt or a later one. Another rollout can
// restart the same Deployment while this one soaks, and admission gives those pods this rollout's image too.
func fromRestart(pod *corev1.Pod, restartedAt string) bool {
	v := pod.Annotations[v1alpha1.AnnotationRestartedAt]
	if v == restartedAt {
		return true
	}
	at, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return false
	}
	ours, err := time.Parse(time.RFC3339, restartedAt)
	return err == nil && at.After(ours)
}

// soakCheck re-checks healthy workloads while others restart and while the patch soaks. Being short of available replicas is normal for a
// while when a Deployment scales up or its pods move to another node, so that only fails the patch when it lasts
// as long as a restart may take. Restarting containers and wrong images fail it right away.
func (r *RolloutReconciler) soakCheck(ctx context.Context, ro *v1alpha1.PatchRollout) (string, error) {
	want := r.candidateTarget(ro)
	for i := range ro.Status.Workloads {
		w := &ro.Status.Workloads[i]
		if w.Phase != v1alpha1.WorkloadHealthy {
			continue
		}
		var d appsv1.Deployment
		if err := r.Get(ctx, client.ObjectKey{Namespace: ro.Namespace, Name: w.Name}, &d); err != nil {
			if apierrors.IsNotFound(err) {
				w.UnavailableSince = nil
				continue
			}
			return "", err
		}
		if teamDeployed(&d, w) {
			w.UnavailableSince = nil
			continue // team deployed; their new pods are checked by admission and the next rollout
		}
		restarts, problem, err := r.checkPods(ctx, &d, w.RestartedAt, ro.Spec.Source, want)
		if err != nil {
			return "", err
		}
		if problem != "" {
			return w.Name + ": " + problem, nil
		}
		if w.RestartBaseline != nil && restarts > *w.RestartBaseline {
			return w.Name + ": containers restarted after the patch", nil
		}
		desired := ptr.Deref(d.Spec.Replicas, 1)
		switch {
		case d.Status.AvailableReplicas >= desired:
			w.UnavailableSince = nil
		case w.UnavailableSince == nil:
			w.UnavailableSince = ptr.To(metav1.Now())
		case time.Since(w.UnavailableSince.Time) > r.Config.RolloutDeadline:
			return fmt.Sprintf("%s: %d/%d available for over %s after the patch", w.Name, d.Status.AvailableReplicas, desired, r.Config.RolloutDeadline), nil
		}
	}
	return "", nil
}
