package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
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
	Catalog  *Catalog // re-verifies a candidate before it's selected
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
		if !finished(&ro) {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&ro)})
		}
	}
	return out
}

// finished reports whether nothing can change a rollout anymore. A succeeded one can still be backed out, and a
// backed-out one watches for the team to remove the request it handled.
func finished(ro *v1alpha1.PatchRollout) bool {
	return ro.Status.Phase.Terminal() && ro.Status.Phase != v1alpha1.RolloutSucceeded && ro.Status.BackOutBy == ""
}

// Reconcile advances one PatchRollout.
func (r *RolloutReconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	var ro v1alpha1.PatchRollout
	if err := r.Get(ctx, req.NamespacedName, &ro); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if finished(&ro) {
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
	r.releaseRestarts(&ro)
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

	if ro.Status.Phase.Terminal() && ro.Status.Phase != v1alpha1.RolloutSucceeded {
		if who, named, err := r.failRequested(ctx, ro); err != nil {
			return ctrl.Result{}, err
		} else if who == "" || named {
			ro.Status.BackOutBy = "" // no "true" is left, so the next one is a new request
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}

	if ro.Status.Phase == v1alpha1.RolloutAwaitingApproval {
		if err := r.sourceMoved(ctx, ro); errors.Is(err, errRejected) {
			ro.Status.Phase = v1alpha1.RolloutSuperseded
			ro.Status.Message = "not selected: " + err.Error()
			return ctrl.Result{}, nil
		} else if err != nil {
			return ctrl.Result{}, err
		}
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
					return ctrl.Result{RequeueAfter: time.Minute}, err
				}
				// The same "true" may already have backed out a newer patch, which put this one back.
				if handled, err := r.backOutHandled(ctx, ro); err != nil || handled && !named {
					return ctrl.Result{RequeueAfter: time.Minute}, err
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
			if !named {
				ro.Status.BackOutBy = who
			}
			return startRecovery(ro, "failed by team request on "+who), nil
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
		if blocker, err := r.selectCandidate(ctx, ro); errors.Is(err, errRejected) {
			ro.Status.Phase = v1alpha1.RolloutSuperseded
			ro.Status.Message = "not selected: " + err.Error()
			return ctrl.Result{}, nil
		} else if err != nil {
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
				return startRecovery(ro, "admission didn't apply the new mapping in a dry run; got "+got), nil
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
			return startRecovery(ro, failed), nil
		}
		done, failed, err := r.progress(ctx, ro, r.candidateTarget(ro))
		if err != nil {
			return ctrl.Result{}, err
		}
		if failed != "" {
			return startRecovery(ro, failed), nil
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
			return startRecovery(ro, failed), nil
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
		if ro.Status.Restored == "" {
			return r.restoreMapping(ctx, ro)
		}
		want := r.restoredTarget(ctx, ro)
		if ready, err := r.recoveryReady(ctx, ro, want); err != nil {
			return ctrl.Result{}, err
		} else if !ready {
			return poll, nil
		}
		if err := r.discoverOnCandidate(ctx, ro); err != nil {
			return ctrl.Result{}, err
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
	if ro.Status.Phase.Terminal() {
		return
	}
	if ro.Status.Phase == v1alpha1.RolloutRestarting || ro.Status.Phase == v1alpha1.RolloutSoaking {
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

// discoverOnCandidate adds Deployments created during recovery whose pods still got the candidate, because admission
// hadn't applied the restored mapping yet. Others aren't recorded, and are looked at again on the next pass.
func (r *RolloutReconciler) discoverOnCandidate(ctx context.Context, ro *v1alpha1.PatchRollout) error {
	known := len(ro.Status.Workloads)
	if err := r.discover(ctx, ro); err != nil {
		return err
	}
	found := slices.Clone(ro.Status.Workloads[known:])
	ro.Status.Workloads = ro.Status.Workloads[:known]
	for _, w := range found {
		if w.Phase != v1alpha1.WorkloadPending {
			continue
		}
		runs, err := r.runsDigest(ctx, ro.Namespace, w.Name, ro.Spec.Candidate.Digest)
		if err != nil {
			return err
		}
		if runs {
			w.Message = "recovery: pods were admitted with the candidate"
			ro.Status.Workloads = append(ro.Status.Workloads, w)
		}
	}
	return nil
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
		r.markIneligible(d, &w, ro.Spec.Source)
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

// markIneligible marks a workload that can't be restarted safely now, and reports whether it did.
func (r *RolloutReconciler) markIneligible(d *appsv1.Deployment, w *v1alpha1.RolloutWorkload, source string) bool {
	reason := ""
	if d.Spec.Paused {
		reason = "is paused, so a restart wouldn't replace its pods"
	} else if r.Config.RequireSafeStrategy {
		reason = eligibility(d, source)
	}
	if reason == "" {
		return false
	}
	w.Phase = v1alpha1.WorkloadIneligible
	w.Message = reason + "; admission still applies the patch when this Deployment next creates pods"
	return true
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
	// It verified when it was proposed, but it can have waited for approval since, and the key can have changed.
	if err := r.recheckCandidate(ctx, ro); err != nil {
		return "", err
	}
	if e == nil {
		sw.Spec.Entries = append(sw.Spec.Entries, v1alpha1.SwapEntry{Source: ro.Spec.Source})
		e = &sw.Spec.Entries[len(sw.Spec.Entries)-1]
	}
	if e.SourceDigest != "" && (e.Selected == nil || e.Selected.Digest != ro.Spec.Candidate.Digest) {
		// Keep the source with the selection: if the tag has moved, recovery must go back to the old content.
		if e.PreviousSourceDigest != "" {
			e.Older = append([]v1alpha1.SwapTarget{{Patch: e.Previous, SourceDigest: e.PreviousSourceDigest}}, e.Older...)
			e.Older = e.Older[:min(len(e.Older), maxOlder)]
		}
		e.Previous, e.PreviousSourceDigest = e.Selected.DeepCopy(), e.SourceDigest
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

// maxOlder limits how many selections before Previous an entry keeps.
const maxOlder = 3

func (r *RolloutReconciler) recheckCandidate(ctx context.Context, ro *v1alpha1.PatchRollout) error {
	if err := r.sourceMoved(ctx, ro); err != nil {
		return err
	}
	if r.Catalog == nil {
		return nil
	}
	var si v1alpha1.SourceImage
	if err := r.Get(ctx, client.ObjectKey{Name: ro.Spec.SourceImage}, &si); client.IgnoreNotFound(err) != nil {
		return err
	}
	return r.Catalog.Recheck(ctx, ro.Spec.Candidate, ro.Spec.SourceDigest, si.Spec.Platforms)
}

// sourceMoved returns errRejected if the reference now points to other content than the candidate was built from. It
// takes another SourceImage that has the reference: one that merely can't be resolved right now isn't listed anywhere.
func (r *RolloutReconciler) sourceMoved(ctx context.Context, ro *v1alpha1.PatchRollout) error {
	var sources v1alpha1.SourceImageList
	if err := r.List(ctx, &sources); err != nil {
		return err
	}
	moved := ""
	for _, si := range sources.Items {
		if !slices.Contains(si.Status.References, ro.Spec.Source) {
			continue
		}
		if si.Spec.Digest == ro.Spec.SourceDigest {
			return nil
		}
		moved = si.Spec.Digest
	}
	if moved != "" {
		return fmt.Errorf("%w: %s now points to %s", errRejected, ro.Spec.Source, moved)
	}
	return nil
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
		other, err := r.activeRollout(ctx, ro.Namespace, e.Rollout)
		if err != nil {
			return "", err
		}
		if other == nil {
			continue
		}
		if e.Source == ro.Spec.Source {
			return other.Name, nil
		}
		if other.Status.Phase == v1alpha1.RolloutSoaking {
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

// startRecovery records that the candidate failed. Nothing else changes until that is saved, so a controller that
// stops at any point during recovery carries on with it.
func startRecovery(ro *v1alpha1.PatchRollout, reason string) ctrl.Result {
	ro.Status.Phase = v1alpha1.RolloutRollingBack
	ro.Status.Message = reason
	return ctrl.Result{Requeue: true}
}

// restoreMapping puts back what was selected before the candidate, or the pinned source for a first patch, and
// lists the workloads whose pods must be replaced. It can run again if its result wasn't saved: an entry that this
// rollout owns and that no longer selects the candidate is one it already restored.
func (r *RolloutReconciler) restoreMapping(ctx context.Context, ro *v1alpha1.PatchRollout) (ctrl.Result, error) {
	sw, exists, err := r.getSwapList(ctx, ro.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	e := sw.Entry(ro.Spec.Source)
	selected := e != nil && e.Selected != nil && e.Selected.Digest == ro.Spec.Candidate.Digest
	if e == nil || !selected && e.Rollout != ro.Name {
		ro.Status.Phase = v1alpha1.RolloutRolledBack
		ro.Status.Message = "nothing to restore, the candidate isn't selected; " + ro.Status.Message
		return ctrl.Result{}, nil
	}
	if selected {
		if e.Rollout != "" && e.Rollout != ro.Name {
			other, err := r.activeRollout(ctx, ro.Namespace, e.Rollout)
			if err != nil {
				return ctrl.Result{}, err
			}
			if other != nil { // it is restoring this candidate; let it finish
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			}
		}
		e.Selected, e.Previous = e.Previous, nil
		if e.PreviousSourceDigest != "" {
			p, err := imageref.Parse(ro.Spec.Source)
			if err != nil {
				return ctrl.Result{}, err
			}
			e.SourceDigest, e.Fallback = e.PreviousSourceDigest, p.Repository+"@"+e.PreviousSourceDigest
			e.PreviousSourceDigest = ""
		}
		if len(e.Older) > 0 { // so this selection can be backed out as well
			e.Previous, e.PreviousSourceDigest = e.Older[0].Patch, e.Older[0].SourceDigest
			e.Older = e.Older[1:]
		}
		e.Rollout = ro.Name
		if err := r.saveSwapList(ctx, sw, exists); err != nil {
			return ctrl.Result{}, err
		}
	}
	ro.Status.Restored = e.Fallback + " (unpatched source, pinned)"
	if e.Selected != nil {
		ro.Status.Restored = e.Selected.Tag
	}
	ro.Status.PhaseSince = ptr.To(metav1.Now()) // admission has admissionGrace from here to apply it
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
		case v1alpha1.WorkloadPending, v1alpha1.WorkloadSuperseded:
			runs, err := r.runsDigest(ctx, ro.Namespace, w.Name, ro.Spec.Candidate.Digest)
			if err != nil {
				return ctrl.Result{}, err
			}
			if runs {
				w.Phase = v1alpha1.WorkloadPending
				w.ReadySince, w.RestartBaseline, w.UnavailableSince = nil, nil, nil
				w.Message = "recovery: pods were admitted with the candidate"
			} else if w.Phase == v1alpha1.WorkloadPending {
				w.Phase = v1alpha1.WorkloadSuperseded
				w.Message = "never restarted onto the candidate"
			}
		}
	}
	return ctrl.Result{Requeue: true}, nil
}

// activeRollout returns a rollout that hasn't reached a final phase, or nil.
func (r *RolloutReconciler) activeRollout(ctx context.Context, ns, name string) (*v1alpha1.PatchRollout, error) {
	var ro v1alpha1.PatchRollout
	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &ro); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if ro.Status.Phase.Terminal() {
		return nil, nil
	}
	return &ro, nil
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
// Any opted-in Deployment that asks for the source can request it, including ones created after the restarts, whose
// pods admission gave the candidate. One that was tracked but has moved to another image must name the rollout.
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
		if tracked[string(d.UID)] && v == ro.Name ||
			d.Spec.Template.Labels[v1alpha1.LabelWorkloadOptIn] == v1alpha1.OptInValue && usesSource(&d.Spec.Template.Spec, ro.Spec.Source) {
			who = "deployment/" + d.Name
			if v == ro.Name {
				return who, true, nil
			}
		}
	}
	return who, false, nil
}

// backOutHandled reports whether another rollout of the same source already handled a copa.sh/fail-rollout=true that
// the team hasn't removed, or is changing the SwapList entry right now, in which case it's too early to tell.
func (r *RolloutReconciler) backOutHandled(ctx context.Context, ro *v1alpha1.PatchRollout) (bool, error) {
	sw, _, err := r.getSwapList(ctx, ro.Namespace)
	if err != nil {
		return false, err
	}
	if e := sw.Entry(ro.Spec.Source); e != nil && e.Rollout != "" && e.Rollout != ro.Name {
		return true, nil
	}
	var all v1alpha1.PatchRolloutList
	if err := r.List(ctx, &all, client.InNamespace(ro.Namespace)); err != nil {
		return false, err
	}
	return slices.ContainsFunc(all.Items, func(o v1alpha1.PatchRollout) bool {
		return o.Name != ro.Name && o.Spec.Source == ro.Spec.Source && o.Status.BackOutBy != ""
	}), nil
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
	// The fallback can be older than this rollout's source, if the tag moved in between.
	var sources v1alpha1.SourceImageList
	if err := r.List(ctx, &sources); err == nil {
		for _, si := range sources.Items {
			if si.Spec.Repository+"@"+si.Spec.Digest != e.Fallback {
				continue
			}
			for _, p := range si.Spec.Platforms {
				t.digests = append(t.digests, p.Digest)
			}
		}
	}
	return t
}

// dryRun asks the API server to admit a probe pod and reports whether admission swapped in want, and what it did
// instead. A policy that rejects the pod, such as signature enforcement, counts as not swapping.
func (r *RolloutReconciler) dryRun(ctx context.Context, ro *v1alpha1.PatchRollout, want string) (bool, string, error) {
	pod, probes, err := r.probePod(ctx, ro)
	if err != nil {
		return false, "", err
	}
	if err := r.Create(ctx, pod, client.DryRunAll); apierrors.IsForbidden(err) || apierrors.IsInvalid(err) {
		return false, trimMessage("rejected: " + err.Error()), nil
	} else if err != nil {
		return false, "", fmt.Errorf("dry-run pod create: %w", err)
	}
	for _, c := range append(slices.Clone(pod.Spec.InitContainers), pod.Spec.Containers...) {
		if probes[c.Name] && c.Image != want {
			return false, c.Image, nil
		}
	}
	return true, want, nil
}

// probePod returns a pod to dry-run and the names of its containers that ask for the source. It's a copy of a
// workload's own pod, so quotas and policies that the workload satisfies don't reject it. Without a workload it's a
// minimal pod that every Pod Security level allows.
func (r *RolloutReconciler) probePod(ctx context.Context, ro *v1alpha1.PatchRollout) (*corev1.Pod, map[string]bool, error) {
	meta := metav1.ObjectMeta{GenerateName: "copa-dryrun-", Namespace: ro.Namespace}
	templates, err := optedInTemplates(ctx, r.Client, ro.Namespace)
	if err != nil {
		return nil, nil, err
	}
	for _, t := range templates {
		if !usesSource(t.spec, ro.Spec.Source) {
			continue
		}
		meta.Labels, meta.Annotations = maps.Clone(t.labels), maps.Clone(t.annotations)
		delete(meta.Annotations, v1alpha1.AnnotationSwapped) // admission would skip the containers it names
		probes := map[string]bool{}
		for _, c := range append(slices.Clone(t.spec.InitContainers), t.spec.Containers...) {
			probes[c.Name] = isSource(c.Image, ro.Spec.Source)
		}
		spec := t.spec.DeepCopy()
		addMissingVolumes(spec)
		return &corev1.Pod{ObjectMeta: meta, Spec: *spec}, probes, nil
	}
	p, err := imageref.Parse(ro.Spec.Source)
	if err != nil {
		return nil, nil, err
	}
	meta.Labels = map[string]string{v1alpha1.LabelWorkloadOptIn: v1alpha1.OptInValue}
	return &corev1.Pod{ObjectMeta: meta, Spec: corev1.PodSpec{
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
	}}, map[string]bool{"probe": true}, nil
}

// addMissingVolumes makes a StatefulSet's pod template valid by itself: its controller adds the volumes for
// volumeClaimTemplates to each pod. The probe never runs, so empty ones will do.
func addMissingVolumes(spec *corev1.PodSpec) {
	have := map[string]bool{}
	for _, v := range spec.Volumes {
		have[v.Name] = true
	}
	for _, cs := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for i := range cs {
			for _, m := range cs[i].VolumeMounts {
				if !have[m.Name] {
					have[m.Name] = true
					spec.Volumes = append(spec.Volumes, corev1.Volume{Name: m.Name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
				}
			}
			// A raw block device needs a real claim.
			cs[i].VolumeDevices = slices.DeleteFunc(cs[i].VolumeDevices, func(d corev1.VolumeDevice) bool { return !have[d.Name] })
		}
	}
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
			// The Deployment can have changed while it waited. Recovery restarts it regardless, to get off a bad patch.
			if ro.Status.Phase != v1alpha1.RolloutRollingBack && r.markIneligible(&d, w, ro.Spec.Source) {
				continue
			}
			ok, err := r.reserveRestart(ctx, ro, w.UID)
			if err != nil {
				return false, "", err
			}
			if !ok {
				done = false
				w.Message = "waiting for a restart slot"
				continue
			}
			// Only the intent is recorded here. The next pass writes the restart, so losing either write doesn't
			// restart the Deployment twice or lose track of it.
			w.Phase, w.RestartedAt, w.Message = v1alpha1.WorkloadRestarting, nextRestart(&d, w), "restarting"
			w.Generation, w.TemplateHash = d.Generation, templateHash(&d)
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
		// The deadline is for becoming ready. A workload that is ready gets to finish its healthy period.
		expired := w.ReadySince == nil && time.Since(started) > r.Config.RolloutDeadline
		if !expired && !restartedSince(d.Spec.Template.Annotations, w.RestartedAt) {
			if ro.Status.Phase != v1alpha1.RolloutRollingBack && r.markIneligible(&d, w, ro.Spec.Source) {
				continue
			}
			// The lock makes this fail if the team changed the Deployment since it was read; the next pass looks
			// again. One Deployment that can't be written must not keep the others' progress from being saved.
			before := d.DeepCopy()
			if d.Spec.Template.Annotations == nil {
				d.Spec.Template.Annotations = map[string]string{}
			}
			d.Spec.Template.Annotations[v1alpha1.AnnotationRestartedAt] = w.RestartedAt
			if err := r.Patch(ctx, &d, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil && !apierrors.IsConflict(err) {
				w.Message = trimMessage("restart rejected: " + err.Error())
				logf.FromContext(ctx).Info("restart rejected", "deployment", w.Name, "error", err.Error())
			}
			continue
		}
		if expired || deadlineExceeded(&d) {
			reason := "rollout deadline exceeded"
			if strings.HasPrefix(w.Message, "restart rejected") {
				reason += "; " + w.Message
			}
			w.Phase, w.Message = v1alpha1.WorkloadFailed, reason
			return false, w.Name + ": " + reason, nil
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
		if problem == noPodsSeen { // not healthy yet; the deadline limits how long this can last
			w.ReadySince, w.Message = nil, problem
			continue
		}
		if problem != "" {
			w.Phase, w.Message = v1alpha1.WorkloadFailed, problem
			return false, w.Name + ": " + problem, nil
		}
		if newRestarts(w, restarts) {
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

// nextRestart returns a restart time later than the Deployment's last one, so pods from before it can be told apart.
func nextRestart(d *appsv1.Deployment, w *v1alpha1.RolloutWorkload) string {
	next := time.Now().UTC().Truncate(time.Second)
	for _, v := range []string{d.Spec.Template.Annotations[v1alpha1.AnnotationRestartedAt], w.RestartedAt} {
		if last, err := time.Parse(time.RFC3339, v); err == nil && !next.After(last) {
			next = last.UTC().Truncate(time.Second).Add(time.Second)
		}
	}
	return next.Format(time.RFC3339)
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

// releaseRestarts gives back slots held in memory for workloads whose saved status says they aren't restarting.
func (r *RolloutReconciler) releaseRestarts(ro *v1alpha1.PatchRollout) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range ro.Status.Workloads {
		if w.Phase != v1alpha1.WorkloadRestarting && r.reserved[w.UID].rollout == client.ObjectKeyFromObject(ro).String() {
			delete(r.reserved, w.UID)
		}
	}
}

func deadlineExceeded(d *appsv1.Deployment) bool {
	if d.Status.ObservedGeneration < d.Generation {
		return false // the conditions are still about the pods before the restart
	}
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

// noPodsSeen is what checkPods reports when the Deployment says it has pods and none are listed. Pods and Deployments
// are cached separately, and after an eviction only terminating pods can be left for a moment, so it isn't a failure.
const noPodsSeen = "no pods from the restart found"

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
	// The template says which containers ask for the source. The pod can't: another webhook may have rewritten the
	// image before admission looked for it, and then nothing in the pod shows that it should have been swapped.
	names := map[string]bool{}
	for _, c := range append(slices.Clone(d.Spec.Template.Spec.InitContainers), d.Spec.Template.Spec.Containers...) {
		names[c.Name] = isSource(c.Image, source)
	}
	var restarts int32
	checked := 0
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil || !restartedSince(pod.Annotations, restartedAt) {
			continue
		}
		checked++
		for _, c := range append(slices.Clone(pod.Spec.InitContainers), pod.Spec.Containers...) {
			switch {
			case !names[c.Name] || sameImage(c.Image, want.ref):
			case isSource(c.Image, source):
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
	// None are expected when scaled to zero, whatever the status still says.
	if checked == 0 && ptr.Deref(d.Spec.Replicas, 1) > 0 && d.Status.AvailableReplicas > 0 {
		return 0, noPodsSeen, nil
	}
	return restarts, "", nil
}

// isSource reports whether an image string means the canonical source reference.
func isSource(image, source string) bool {
	p, err := imageref.Parse(image)
	return err == nil && p.Canonical() == source
}

// sameImage reports whether two image strings mean the same reference.
func sameImage(a, b string) bool {
	p, err := imageref.Parse(b)
	return a == b || err == nil && isSource(a, p.Canonical())
}

// newRestarts reports whether containers restarted since the last check. The count goes down when pods go away, and
// the baseline follows it, so that the next restart of a remaining pod still shows.
func newRestarts(w *v1alpha1.RolloutWorkload, restarts int32) bool {
	if w.RestartBaseline != nil && restarts > *w.RestartBaseline {
		return true
	}
	w.RestartBaseline = ptr.To(restarts)
	return false
}

// restartedSince reports whether a pod or pod template has the restart at restartedAt or a later one. Another rollout
// can restart the same Deployment while this one soaks, and admission gives those pods this rollout's image too.
func restartedSince(annotations map[string]string, restartedAt string) bool {
	v := annotations[v1alpha1.AnnotationRestartedAt]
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
		if string(d.UID) != w.UID || teamDeployed(&d, w) {
			w.UnavailableSince = nil
			continue // team deployed; their new pods are checked by admission and the next rollout
		}
		restarts, problem, err := r.checkPods(ctx, &d, w.RestartedAt, ro.Spec.Source, want)
		if err != nil {
			return "", err
		}
		unseen := problem == noPodsSeen // counts as unavailable
		if problem != "" && !unseen {
			return w.Name + ": " + problem, nil
		}
		if !unseen && newRestarts(w, restarts) {
			return w.Name + ": containers restarted after the patch", nil
		}
		desired := ptr.Deref(d.Spec.Replicas, 1)
		switch {
		case d.Status.AvailableReplicas >= desired && !unseen:
			w.UnavailableSince = nil
		case w.UnavailableSince == nil:
			w.UnavailableSince = ptr.To(metav1.Now())
		case time.Since(w.UnavailableSince.Time) > r.Config.RolloutDeadline:
			return fmt.Sprintf("%s: %d/%d available for over %s after the patch", w.Name, d.Status.AvailableReplicas, desired, r.Config.RolloutDeadline), nil
		}
	}
	return "", nil
}
