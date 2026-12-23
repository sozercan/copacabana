package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/imageref"
)

const (
	// poll is how soon to look again at something that is about to change.
	poll = 5 * time.Second
	// admissionGrace is how long admission may take to apply a changed SwapList.
	admissionGrace = time.Minute
)

// outcome is what one pass decides about a rollout: stay or enter.
//
//sumtype:decl
type outcome interface{ isOutcome() }

type (
	// stay keeps the phase and looks again after a while. An empty message keeps the last one.
	stay struct {
		after   time.Duration
		message string
	}
	// enter moves to another phase.
	enter struct {
		phase   v1alpha1.RolloutPhase
		message string
	}
)

func (stay) isOutcome()  {}
func (enter) isOutcome() {}

// rolloutPass is one look at a rollout: the rollout, and what in its namespace decides how it goes on.
type rolloutPass struct {
	*pass
	ro          *v1alpha1.PatchRollout
	status      *v1alpha1.PatchRolloutStatus
	source      string
	candidate   v1alpha1.PatchRef
	namespace   corev1.Namespace
	swaps       v1alpha1.SwapList // without a resource version if it doesn't exist yet
	deployments []appsv1.Deployment
	by          string // the Deployment that asks to fail this rollout, if any
	named       bool   // and whether it names this rollout, see backOutRequest
}

func (c *Controller) rolloutsForDeployment(ctx context.Context, o client.Object) (out []reconcile.Request) {
	p := &pass{Controller: c, ctx: ctx}
	for _, ro := range list[v1alpha1.PatchRolloutList](p, p.Client, client.InNamespace(o.GetNamespace())).Items {
		if !settled(&ro) {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&ro)})
		}
	}
	return out
}

// settled reports whether nothing can change a rollout anymore. A succeeded one can still be backed out, and a
// backed-out one watches for the team to remove the request it handled.
func settled(ro *v1alpha1.PatchRollout) bool {
	return ro.Status.Phase.Terminal() && ro.Status.Phase != v1alpha1.RolloutSucceeded && ro.Status.BackOutBy == ""
}

// stepRollout rolls one candidate patch out to one namespace: approval, swap-list update, bounded rolling restarts,
// image and health checks, soak, and recovery.
func (p *pass) stepRollout(ro *v1alpha1.PatchRollout) time.Duration {
	if settled(ro) {
		return 0
	}
	before := ro.Status.Phase
	after := p.advanceRollout(ro)
	// Messages quote images, errors and what teams write, and all of them together have to fit in one object.
	ro.Status.Message = trimMessage(ro.Status.Message)
	for i := range ro.Status.Workloads {
		ro.Status.Workloads[i].Message = trimMessage(ro.Status.Workloads[i].Message)
	}
	if ro.Status.Phase != before {
		announce(p, ro, "Rollout", ro.Status.Phase, ro.Status.Message, rolloutsTotal)
	}
	if ro.Status.Phase != before && ro.Status.Phase == v1alpha1.RolloutSucceeded && p.err == nil {
		rolloutDuration.Observe(age(&ro.CreationTimestamp).Seconds())
	}
	return after
}

func (p *pass) advanceRollout(ro *v1alpha1.PatchRollout) time.Duration {
	r := p.lookAt(ro)
	if p.err != nil {
		return 0
	}
	switch next := r.decide().(type) {
	case enter:
		ro.Status.Phase, ro.Status.Message, ro.Status.PhaseSince = next.phase, next.message, new(metav1.Now())
		return time.Second
	case stay:
		if next.message != "" {
			ro.Status.Message = next.message
		}
		return next.after
	}
	return 0
}

// lookAt reads what every phase needs. Each succeeded rollout keeps looking for back-out requests, so what only some
// phases need, such as every SourceImage in the cluster, is read there.
func (p *pass) lookAt(ro *v1alpha1.PatchRollout) *rolloutPass {
	r := &rolloutPass{pass: p, ro: ro, status: &ro.Status, source: ro.Spec.Source, candidate: ro.Spec.Candidate}
	// The SwapList comes first: rollouts save what they're doing before they change it.
	p.get(&r.swaps, ro.Namespace, v1alpha1.SwapListName)
	r.swaps.Namespace, r.swaps.Name = ro.Namespace, v1alpha1.SwapListName
	p.get(&r.namespace, "", ro.Namespace)
	r.deployments = list[appsv1.DeploymentList](p, p.Client, client.InNamespace(ro.Namespace)).Items
	return r
}

// decide does what the rollout's phase asks for. It changes the status in memory, except for the phase.
func (r *rolloutPass) decide() outcome {
	phase := r.status.Phase
	if r.namespace.Labels[v1alpha1.LabelNamespaceOptIn] != v1alpha1.OptInValue && phase != "" {
		return r.pause()
	}
	r.by, r.named = r.backOutRequest()
	switch phase {
	case "", v1alpha1.RolloutPending:
		r.discover()
		return enter{v1alpha1.RolloutAwaitingApproval, "waiting for approval of " + r.candidate.Tag}
	case v1alpha1.RolloutAwaitingApproval:
		return r.awaitApproval()
	case v1alpha1.RolloutSelecting:
		return r.unlessBackedOut(r.selectCandidate)
	case v1alpha1.RolloutRestarting, v1alpha1.RolloutSoaking:
		return r.unlessBackedOut(r.watch)
	case v1alpha1.RolloutRollingBack:
		return r.rollBack()
	case v1alpha1.RolloutSucceeded:
		return r.keep()
	case v1alpha1.RolloutRolledBack, v1alpha1.RolloutRecoveryFailed, v1alpha1.RolloutSuperseded:
		if r.by == "" || r.named {
			r.status.BackOutBy = "" // no "true" is left, so the next one is a new request
		}
	}
	return stay{after: time.Minute}
}

// unlessBackedOut goes on with a rollout, unless a team asks to fail it during an incident.
func (r *rolloutPass) unlessBackedOut(next func() outcome) outcome {
	if r.by == "" {
		return next()
	}
	return r.backOut()
}

func (r *rolloutPass) backOut() outcome {
	if !r.named {
		r.status.BackOutBy = r.by
	}
	return enter{v1alpha1.RolloutRollingBack, "failed by team request on " + r.by}
}

// keep looks after a rollout that succeeded. It can still be backed out while its candidate is the selected patch, unless
// the same "true" already backed out a newer one, which put this one back.
func (r *rolloutPass) keep() outcome {
	if r.by != "" && r.entry().Selects(r.candidate.Digest) && (r.named || !r.requestHandled()) {
		return r.backOut()
	}
	r.refreshAliases() // workloads created later can spell the source in a way admission doesn't know yet
	return stay{after: time.Minute}
}

// pause holds a rollout whose namespace isn't opted in. The controller may not write there, and admission doesn't
// swap, so nothing can progress. Restart slots are given up. After opting in again, the rollout restarts and checks
// its workloads from the start, because their pods may have been replaced without a swap.
func (r *rolloutPass) pause() outcome {
	if r.status.Phase.Terminal() {
		return stay{after: time.Minute}
	}
	for i := range r.status.Workloads {
		if w := &r.status.Workloads[i]; w.Phase == v1alpha1.WorkloadRestarting || w.Phase == v1alpha1.WorkloadHealthy {
			startOver(w, "paused")
		}
	}
	r.status.PhaseSince = new(metav1.Now())
	if r.status.Phase == v1alpha1.RolloutRollingBack {
		return stay{after: time.Minute} // keep the message: it says why the patch failed
	}
	if r.status.Phase != v1alpha1.RolloutAwaitingApproval {
		r.status.Phase = v1alpha1.RolloutSelecting
	}
	return stay{time.Minute, fmt.Sprintf("paused: the namespace isn't labelled %s=%s", v1alpha1.LabelNamespaceOptIn, v1alpha1.OptInValue)}
}

// backOutRequest returns the Deployment that asks to fail this rollout, if any, and whether it names this rollout rather
// than saying "true", which can be about any patch. Any opted-in Deployment that asks for the source can request it,
// including ones created after the restarts, whose pods admission gave the candidate. One that was tracked but has
// moved to another image must name the rollout.
func (r *rolloutPass) backOutRequest() (by string, named bool) {
	for _, d := range r.deployments {
		value := d.Annotations[v1alpha1.AnnotationFailRollout]
		current := optedIn(&d.Spec.Template) && uses(&d.Spec.Template.Spec, r.source)
		if value == r.ro.Name && (current || r.tracks(string(d.UID))) {
			return "deployment/" + d.Name, true
		}
		if value == "true" && current {
			by = "deployment/" + d.Name
		}
	}
	return by, false
}

// requestHandled reports whether another rollout of the same source already handled a copa.sh/fail-rollout=true that
// the team hasn't removed, or is changing the SwapList entry right now, in which case it's too early to tell.
func (r *rolloutPass) requestHandled() bool {
	if owner := r.entry().Rollout; owner != "" && owner != r.ro.Name {
		return true
	}
	all := list[v1alpha1.PatchRolloutList](r.pass, r.Client, client.InNamespace(r.ro.Namespace)).Items
	return slices.ContainsFunc(all, func(o v1alpha1.PatchRollout) bool {
		return o.Name != r.ro.Name && o.Spec.Source == r.source && o.Status.BackOutBy != ""
	})
}

func (r *rolloutPass) awaitApproval() outcome {
	if moved := r.sourceMoved(); moved != nil {
		return superseded(moved)
	}
	if r.named {
		return enter{v1alpha1.RolloutRolledBack, "cancelled before selection by " + r.by}
	}
	if r.by != "" {
		// "true" doesn't say which patch it's about, and here it's usually left over from backing out an earlier one.
		// Cancelling is final, so hold the rollout until the team removes it or names this one.
		return stay{30 * time.Second, fmt.Sprintf("on hold: %s still has %s=true; remove it to continue, or set it to %s to skip this patch",
			r.by, v1alpha1.AnnotationFailRollout, r.ro.Name)}
	}
	r.discover()
	if r.namespace.Labels[v1alpha1.LabelApproval] == "automatic" {
		r.status.ApprovedBy = "policy:automatic"
	}
	for _, a := range list[v1alpha1.PatchApprovalList](r.pass, r.Client, client.InNamespace(r.ro.Namespace)).Items {
		if a.Spec.Rollout == r.ro.Name && a.Spec.CandidateDigest == r.candidate.Digest && r.status.ApprovedBy == "" {
			r.status.ApprovedBy = "patchapproval/" + a.Name
		}
	}
	if r.status.ApprovedBy == "" {
		return stay{30 * time.Second, "waiting for approval of " + r.candidate.Tag}
	}
	return enter{v1alpha1.RolloutSelecting, "approved by " + r.status.ApprovedBy}
}

func superseded(reason error) outcome {
	return enter{v1alpha1.RolloutSuperseded, "not selected: " + reason.Error()}
}

// sourceMoved returns errRejected if the reference now points to other content than the candidate was built from. It
// takes another SourceImage that has the reference: one that merely can't be resolved right now isn't listed anywhere.
func (r *rolloutPass) sourceMoved() (moved error) {
	for _, si := range list[v1alpha1.SourceImageList](r.pass, r.Client).Items {
		if !slices.Contains(si.Status.References, r.source) {
			continue
		}
		if si.Spec.Digest == r.ro.Spec.SourceDigest {
			return nil
		}
		moved = fmt.Errorf("%w: %s now points to %s", errRejected, r.source, si.Spec.Digest)
	}
	return moved
}

// selectCandidate points the swap-list entry at the candidate, unless another rollout has to finish first, and waits
// for admission to apply it.
func (r *rolloutPass) selectCandidate() outcome {
	e := r.entry()
	if !e.Selects(r.candidate.Digest) || e.Rollout != r.ro.Name {
		r.status.PhaseSince = new(metav1.Now()) // admission has admissionGrace from the selection to apply it
		if blocker := r.blockedBy(); blocker != "" {
			return stay{poll, "waiting for rollout " + blocker + ", which is changing the same Deployment"}
		}
		// It verified when it was proposed, but it can have waited for approval since, and the key can have changed.
		err := r.sourceMoved()
		if err == nil {
			var si v1alpha1.SourceImage
			r.get(&si, "", r.ro.Spec.SourceImage)
			err = r.recheck(r.ctx, r.candidate, r.ro.Spec.SourceDigest, si.Spec.Platforms)
		}
		if errors.Is(err, errRejected) {
			return superseded(err)
		}
		r.do(func() error { return err })
		if e == nil {
			r.swaps.Spec.Entries = append(r.swaps.Spec.Entries, v1alpha1.SwapEntry{Source: r.source})
			e = r.entry()
		}
		source, _ := imageref.Parse(r.source)
		e.Select(r.candidate, source.Repository, r.ro.Spec.SourceDigest)
		e.Aliases, e.Rollout = r.aliases(), r.ro.Name
		r.saveSwaps(&r.swaps)
	}
	got := r.dryRun(r.candidate.Ref)
	switch {
	case got == r.candidate.Ref:
		return enter{v1alpha1.RolloutRestarting, "admission dry run returned the patched image; restarting workloads"}
	case age(r.status.PhaseSince) > admissionGrace:
		return enter{v1alpha1.RolloutRollingBack, "admission didn't apply the new mapping in a dry run; got " + got}
	}
	return stay{poll, "waiting for admission to apply the new mapping; got " + got}
}

// watch restarts the workloads, and then keeps checking them while the patch soaks.
func (r *rolloutPass) watch() outcome {
	restarting := r.status.Phase == v1alpha1.RolloutRestarting
	if restarting {
		r.discover()
		r.refreshAliases()
	}
	// Workloads that are done keep being checked while the others wait for a restart slot, so a patch that breaks an
	// early one doesn't reach the rest.
	failed := r.tend(targetOf(r.candidate), v1alpha1.WorkloadHealthy, v1alpha1.WorkloadRestarting, v1alpha1.WorkloadPending)
	switch {
	case failed != "":
		// Nothing else changes until this is saved, so a controller that stops at any point during recovery carries on
		// with it.
		return enter{v1alpha1.RolloutRollingBack, failed}
	case r.has(v1alpha1.WorkloadPending, v1alpha1.WorkloadRestarting):
		return stay{after: poll}
	case restarting:
		return enter{v1alpha1.RolloutSoaking, fmt.Sprintf("all workloads healthy; soaking for %s", r.config.Soak)}
	case age(r.status.PhaseSince) < r.config.Soak:
		return stay{after: 2 * poll}
	}
	for _, w := range r.status.Workloads {
		if w.UnavailableSince != nil { // not known-good until it recovers; the check fails it if it doesn't
			return stay{2 * poll, "soak elapsed; waiting for " + w.Name + " to be fully available"}
		}
	}
	r.releaseEntry()
	return enter{v1alpha1.RolloutSucceeded, r.candidate.Tag + " is the new known-good patch"}
}

// rollBack puts back what was selected before the candidate, and restarts the workloads that ran the candidate.
func (r *rolloutPass) rollBack() outcome {
	if r.status.Restored == "" {
		return r.restore()
	}
	e := r.entry()
	if e == nil {
		r.do(func() error { return fmt.Errorf("no SwapList entry to restore for %s", r.source) })
		return stay{}
	}
	want := target{ref: e.Fallback, digests: []string{e.SourceDigest}}
	if e.Selected != nil {
		want = targetOf(*e.Selected)
	}
	for _, si := range list[v1alpha1.SourceImageList](r.pass, r.Client).Items {
		if si.Spec.Repository+"@"+si.Spec.Digest != want.ref {
			continue // the fallback can be older than this rollout's source, if the tag moved in between
		}
		for _, platform := range si.Spec.Platforms {
			want.digests = append(want.digests, platform.Digest)
		}
	}
	// Don't recreate pods with the failed candidate: wait until admission applies the restored mapping, and until the
	// cache shows it. After admissionGrace, recovery goes ahead and checks what pods run.
	if r.has(v1alpha1.WorkloadPending) && age(r.status.PhaseSince) <= admissionGrace && (want.ref == r.candidate.Ref || r.dryRun(want.ref) != want.ref) {
		return stay{after: poll}
	}
	r.discoverOnCandidate()
	failed := r.tend(want, v1alpha1.WorkloadRestarting, v1alpha1.WorkloadPending)
	if failed == "" && r.has(v1alpha1.WorkloadPending, v1alpha1.WorkloadRestarting) {
		return stay{after: poll}
	}
	r.releaseEntry()
	if failed != "" {
		return enter{v1alpha1.RolloutRecoveryFailed, "recovery failed, operator action needed: " + failed}
	}
	return enter{v1alpha1.RolloutRolledBack, "restored " + r.status.Restored + " and workloads recovered; " + r.status.Message}
}

// restore changes the SwapList back and lists the workloads whose pods must be replaced. It can run again if its result
// wasn't saved: an entry that this rollout owns and that no longer selects the candidate is one it already restored.
func (r *rolloutPass) restore() outcome {
	e := r.entry()
	selected := e.Selects(r.candidate.Digest)
	if !selected && (e == nil || e.Rollout != r.ro.Name) {
		return enter{v1alpha1.RolloutRolledBack, "nothing to restore, the candidate isn't selected; " + r.status.Message}
	}
	if selected && r.active(e.Rollout) != nil { // it is restoring this candidate; let it finish
		return stay{after: poll}
	}
	if selected {
		e.GoBack()
		e.Rollout = r.ro.Name
		r.saveSwaps(&r.swaps)
	}
	r.status.Restored = e.Fallback + " (unpatched source, pinned)"
	if e.Selected != nil {
		r.status.Restored = e.Selected.Tag
	}
	r.status.PhaseSince = new(metav1.Now()) // admission has admissionGrace from here to apply it
	r.listForRecovery()
	return stay{after: time.Second}
}
