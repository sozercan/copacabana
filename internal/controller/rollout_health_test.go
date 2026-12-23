package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/sozercan/copacabana/api/v1alpha1"
)

const (
	restartT    = "2026-01-01T00:00:00Z"
	wantRef     = "reg/patched/nginx@" + candidateDigest
	otherDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	otherRef    = "reg/patched/redis@" + otherDigest
	pinnedSrc   = "index.docker.io/library/nginx@sha256:3333333333333333333333333333333333333333333333333333333333333333"
)

// webPod is a running pod of Deployment web, created by the restart at restartedAt.
func webPod(name, restartedAt, swapped string, cs ...corev1.Container) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team", Labels: map[string]string{"app": "web"}, Annotations: map[string]string{
			v1alpha1.AnnotationRestartedAt: restartedAt, v1alpha1.AnnotationSwapped: swapped,
		}},
		Spec: corev1.PodSpec{Containers: cs},
	}
	for _, c := range cs {
		p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{Name: c.Name, ImageID: c.Image})
	}
	return p
}

func TestCheckPodsLooksOnlyAtItsSource(t *testing.T) {
	web := corev1.Container{Name: "web", Image: wantRef}
	cache := corev1.Container{Name: "cache", Image: otherRef}
	candidate := target{ref: wantRef, digests: []string{candidateDigest}}
	pinned := target{ref: pinnedSrc, digests: []string{strings.SplitN(pinnedSrc, "@", 2)[1]}}
	for _, tc := range []struct {
		name    string
		pod     *corev1.Pod
		source  string
		want    target
		asks    []corev1.Container // the Deployment's template; one container named web asking for src if empty
		problem string             // substring, or "" for none
	}{
		{name: "one patched container", pod: webPod("p", restartT, "web="+src, web)},
		{name: "second patched image", pod: webPod("p", restartT, "web="+src+",cache=redis:7.2.3", web, cache)},
		{name: "unpatched container whose name ends the patched one's",
			pod:  webPod("p", restartT, "my-web="+src, corev1.Container{Name: "my-web", Image: wantRef}, corev1.Container{Name: "web", Image: "example.com/sidecar:1.0.0"}),
			asks: []corev1.Container{{Name: "my-web", Image: "nginx:1.25.3"}, {Name: "web", Image: "example.com/sidecar:1.0.0"}}},
		{name: "rewritten by another webhook before the swap", pod: webPod("p", restartT, "", corev1.Container{Name: "web", Image: pinnedSrc}), problem: "want " + wantRef},
		{name: "another patch of the same source", pod: webPod("p", restartT, "web="+src, corev1.Container{Name: "web", Image: "reg/patched/nginx@" + otherDigest}), problem: "want " + wantRef},
		{name: "unswapped", pod: webPod("p", restartT, "", corev1.Container{Name: "web", Image: "nginx:1.25.3"}), problem: "missed swap"},
		{name: "unswapped with a stale annotation", pod: webPod("p", restartT, "web=redis:7.2.3", corev1.Container{Name: "web", Image: "nginx:1.25.3"}), problem: "missed swap"},
		{name: "digest reference recovered to itself", source: pinnedSrc, want: pinned,
			pod: webPod("p", restartT, "web="+pinnedSrc, corev1.Container{Name: "web", Image: pinnedSrc}), asks: []corev1.Container{{Name: "web", Image: pinnedSrc}}},
		{name: "tag recovered to the digest another container has a patch for", source: pinnedSrc,
			asks: []corev1.Container{{Name: "init", Image: pinnedSrc}, {Name: "web", Image: "nginx:1.25.3"}},
			pod:  webPod("p", restartT, "init="+pinnedSrc+",web=nginx:1.25.3", corev1.Container{Name: "init", Image: wantRef}, corev1.Container{Name: "web", Image: pinnedSrc})},
		{name: "pod from a later restart", pod: webPod("p", "2026-01-01T00:05:00Z", "web="+src, web)},
		{name: "only pods from before the restart", pod: webPod("p", "2025-12-31T00:00:00Z", "web="+src, web), problem: "no pods"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := optedIn("web", "u1")
			d.Status.AvailableReplicas = 2
			if tc.asks != nil {
				d.Spec.Template.Spec.Containers = tc.asks
			}
			r := newRolloutReconciler(t, d, tc.pod)
			if tc.source == "" {
				tc.source = src
			}
			if tc.want.ref == "" {
				tc.want = candidate
			}
			_, problem, err := r.checkPods(context.Background(), d, restartT, tc.source, tc.want)
			if err != nil {
				t.Fatal(err)
			}
			if tc.problem == "" && problem != "" || !strings.Contains(problem, tc.problem) {
				t.Fatalf("problem = %q, want %q", problem, tc.problem)
			}
		})
	}
}

func TestCheckPodsRuntimeImage(t *testing.T) {
	d := optedIn("web", "u1")
	pod := webPod("p", restartT, "web="+src, corev1.Container{Name: "web", Image: wantRef})
	pod.Status.ContainerStatuses[0].ImageID = "reg/patched/nginx@" + otherDigest
	want := target{ref: wantRef, digests: []string{candidateDigest}}
	if _, problem, _ := newRolloutReconciler(t, d, pod).checkPods(context.Background(), d, restartT, src, want); !strings.Contains(problem, "isn't the target") {
		t.Fatalf("wrong runtime image not reported: %q", problem)
	}
	pod.Status.ContainerStatuses[0].ImageID = ""
	if _, problem, _ := newRolloutReconciler(t, d, pod).checkPods(context.Background(), d, restartT, src, want); problem != "" {
		t.Fatalf("container that hasn't started: %q", problem)
	}
}

// soaking returns a rollout that is soaking on Deployment web, and its reconciler.
func soaking(t *testing.T, replicas, available, restarts int32) (*RolloutReconciler, *v1alpha1.PatchRollout) {
	t.Helper()
	d := optedIn("web", "u1")
	hash := templateHash(d)
	d.Spec.Replicas, d.Status.AvailableReplicas = ptr.To(replicas), available
	pod := webPod("p", restartT, "web="+src, corev1.Container{Name: "web", Image: wantRef})
	pod.Status.ContainerStatuses[0].RestartCount = restarts
	r := newRolloutReconciler(t, d, pod)
	if replicas == 0 {
		r = newRolloutReconciler(t, d)
	}
	r.Config.Soak, r.Config.RolloutDeadline = time.Minute, 5*time.Minute
	ro := rollout()
	ro.Spec.Candidate.Ref = wantRef
	ro.Status.Phase = v1alpha1.RolloutSoaking
	ro.Status.PhaseSince = ptr.To(metav1.NewTime(time.Now().Add(-time.Hour))) // soak time is over
	ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadHealthy,
		RestartedAt: restartT, TemplateHash: hash, RestartBaseline: ptr.To[int32](0)}}
	return r, ro
}

// Scaling up leaves a Deployment short of replicas for a while. That holds the soak open but doesn't fail it.
func TestSoakToleratesScaling(t *testing.T) {
	ctx := context.Background()
	r, ro := soaking(t, 3, 2, 0)
	if _, err := r.step(ctx, ro); err != nil {
		t.Fatal(err)
	}
	w := &ro.Status.Workloads[0]
	if ro.Status.Phase != v1alpha1.RolloutSoaking || w.UnavailableSince == nil {
		t.Fatalf("short of a replica: phase %s, unavailableSince %v", ro.Status.Phase, w.UnavailableSince)
	}

	w.UnavailableSince = ptr.To(metav1.NewTime(time.Now().Add(-6 * time.Minute)))
	if failed, err := r.soakCheck(ctx, ro); err != nil || !strings.Contains(failed, "2/3 available") {
		t.Fatalf("unavailable past the deadline: %q, %v", failed, err)
	}

	for _, replicas := range []int32{3, 0} { // recovered, or scaled to zero
		r, ro = soaking(t, replicas, replicas, 0)
		ro.Status.Workloads[0].UnavailableSince = ptr.To(metav1.Now())
		if _, err := r.step(ctx, ro); err != nil {
			t.Fatal(err)
		}
		if ro.Status.Phase != v1alpha1.RolloutSucceeded {
			t.Fatalf("%d replicas, all available: phase %s (%s)", replicas, ro.Status.Phase, ro.Status.Message)
		}
	}
}

func TestSoakFailsOnContainerRestarts(t *testing.T) {
	r, ro := soaking(t, 3, 2, 1)
	if failed, err := r.soakCheck(context.Background(), ro); err != nil || !strings.Contains(failed, "restarted after the patch") {
		t.Fatalf("got %q, %v", failed, err)
	}
}

// "true" left over from an earlier back-out holds a new rollout. Naming the rollout cancels it.
func TestLeftoverBackOutHoldsNewRollout(t *testing.T) {
	ctx := context.Background()
	d := optedIn("web", "u1")
	r := newRolloutReconciler(t, d)
	ro := rollout()
	step := func(value string) {
		t.Helper()
		d.Annotations = map[string]string{v1alpha1.AnnotationFailRollout: value}
		if err := r.Update(ctx, d); err != nil {
			t.Fatal(err)
		}
		ro.Status.Phase = v1alpha1.RolloutAwaitingApproval
		if _, err := r.step(ctx, ro); err != nil {
			t.Fatal(err)
		}
	}
	step("true")
	if ro.Status.Phase != v1alpha1.RolloutAwaitingApproval || !strings.Contains(ro.Status.Message, "on hold: deployment/web") {
		t.Fatalf("leftover: %s (%s)", ro.Status.Phase, ro.Status.Message)
	}
	step("")
	if ro.Status.Phase != v1alpha1.RolloutSelecting {
		t.Fatalf("removed: %s (%s)", ro.Status.Phase, ro.Status.Message)
	}
	step(ro.Name)
	if ro.Status.Phase != v1alpha1.RolloutRolledBack {
		t.Fatalf("named: %s (%s)", ro.Status.Phase, ro.Status.Message)
	}
}

// Rollouts for two images in one Deployment restart it one at a time, except that recovery doesn't wait.
func TestReserveRestartSharedDeployment(t *testing.T) {
	ctx := context.Background()
	other := rollout()
	other.Name = "other"
	other.Status.Phase = v1alpha1.RolloutRestarting
	other.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadRestarting}}
	ro := rollout()
	reserve := func(phase, otherPhase v1alpha1.RolloutPhase) bool {
		t.Helper()
		ro.Status.Phase, other.Status.Phase = phase, otherPhase
		r := newRolloutReconciler(t, other.DeepCopy())
		r.Config.MaxConcurrentRestarts = 1
		ok, err := r.reserveRestart(ctx, ro, "u1")
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if reserve(v1alpha1.RolloutRestarting, v1alpha1.RolloutRestarting) {
		t.Error("restarted a Deployment another rollout is restarting")
	}
	if !reserve(v1alpha1.RolloutRollingBack, v1alpha1.RolloutRestarting) {
		t.Error("recovery waited for another rollout")
	}
	if !reserve(v1alpha1.RolloutRestarting, v1alpha1.RolloutRecoveryFailed) {
		t.Error("a finished rollout kept its restart slot")
	}

	// Slots not yet visible in the cache: another rollout can't take one, the same rollout can retry.
	r := newRolloutReconciler(t)
	r.Config.MaxConcurrentRestarts = 2
	ro.Status.Phase = v1alpha1.RolloutRestarting
	for _, tc := range []struct {
		ro   *v1alpha1.PatchRollout
		want bool
	}{{ro, true}, {other, false}, {ro, true}} {
		if ok, err := r.reserveRestart(ctx, tc.ro, "u1"); err != nil || ok != tc.want {
			t.Errorf("reserve for %s = %v, %v; want %v", tc.ro.Name, ok, err, tc.want)
		}
	}
}

// admit makes dry-run pod creates return image, or err.
func admit(r *RolloutReconciler, image string, err error) {
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, o client.Object, _ ...client.CreateOption) error {
			if pod, ok := o.(*corev1.Pod); ok {
				pod.Spec.Containers[0].Image = image
			}
			return err
		},
	})
}

func swapList(entries ...v1alpha1.SwapEntry) *v1alpha1.SwapList {
	return &v1alpha1.SwapList{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.SwapListName, Namespace: "team"}, Spec: v1alpha1.SwapListSpec{Entries: entries}}
}

// A namespace that opts out mid-rollout pauses it and frees its restart slots; opting in again starts it over.
func TestOptedOutNamespacePausesRollout(t *testing.T) {
	ctx := context.Background()
	r, ro := soaking(t, 2, 2, 0)
	ns := team()
	delete(ns.Labels, v1alpha1.LabelNamespaceOptIn)
	if err := r.Update(ctx, ns); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []v1alpha1.RolloutPhase{v1alpha1.RolloutRestarting, v1alpha1.RolloutRollingBack} {
		ro.Status.Phase, ro.Status.Workloads[0].Phase = phase, v1alpha1.WorkloadRestarting
		if _, err := r.step(ctx, ro); err != nil {
			t.Fatal(err)
		}
		want := v1alpha1.RolloutSelecting
		if phase == v1alpha1.RolloutRollingBack {
			want = phase
		}
		if ro.Status.Phase != want || ro.Status.Workloads[0].Phase != v1alpha1.WorkloadPending {
			t.Errorf("from %s: phase %s, workload %s", phase, ro.Status.Phase, ro.Status.Workloads[0].Phase)
		}
	}
}

// A policy that keeps rejecting the candidate ends in recovery, not an endless retry.
func TestSelectingRecoversWhenAdmissionRejects(t *testing.T) {
	ctx := context.Background()
	r := newRolloutReconciler(t, swapList(v1alpha1.SwapEntry{Source: src, Fallback: pinnedSrc, Rollout: "ro", Selected: &v1alpha1.PatchRef{Digest: candidateDigest}}))
	admit(r, "", apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "probe", nil))
	ro := rollout()
	for _, tc := range []struct {
		since time.Duration
		want  v1alpha1.RolloutPhase
	}{{0, v1alpha1.RolloutSelecting}, {2 * time.Minute, v1alpha1.RolloutRollingBack}} {
		ro.Status.Phase, ro.Status.PhaseSince = v1alpha1.RolloutSelecting, ptr.To(metav1.NewTime(time.Now().Add(-tc.since)))
		if _, err := r.step(ctx, ro); err != nil {
			t.Fatal(err)
		}
		if ro.Status.Phase != tc.want || !strings.Contains(ro.Status.Message, "rejected") {
			t.Errorf("after %s: %s (%s)", tc.since, ro.Status.Phase, ro.Status.Message)
		}
	}
}

// Rollouts that share a Deployment select one at a time; a soaking one doesn't hold others up.
func TestSelectWaitsForSharedDeployment(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		phase v1alpha1.RolloutPhase
		uid   string
		want  string
	}{
		{v1alpha1.RolloutRestarting, "u1", "other"},
		{v1alpha1.RolloutRollingBack, "u1", "other"},
		{v1alpha1.RolloutSoaking, "u1", ""},
		{v1alpha1.RolloutRestarting, "u2", ""},
	} {
		other := rollout()
		other.Name, other.Status.Phase = "other", tc.phase
		other.Status.Workloads = []v1alpha1.RolloutWorkload{{UID: tc.uid, Phase: v1alpha1.WorkloadRestarting}}
		r := newRolloutReconciler(t, other, swapList(v1alpha1.SwapEntry{Source: "index.docker.io/library/redis:7.2.3", Rollout: "other"}))
		ro := rollout()
		ro.Status.Workloads = []v1alpha1.RolloutWorkload{{UID: "u1", Phase: v1alpha1.WorkloadPending}}
		blocker, err := r.selectCandidate(ctx, ro)
		if err != nil || blocker != tc.want {
			t.Errorf("%s on %s: blocker %q, %v; want %q", tc.phase, tc.uid, blocker, err, tc.want)
		}
		if selected, _ := r.candidateSelected(ctx, ro); selected != (tc.want == "") {
			t.Errorf("%s on %s: selected = %v", tc.phase, tc.uid, selected)
		}
	}
}

// An early workload that starts crashing fails the rollout while later ones still wait to be restarted.
func TestRestartingRechecksHealthyWorkloads(t *testing.T) {
	r, ro := soaking(t, 2, 2, 1)
	ro.Status.Phase = v1alpha1.RolloutRestarting
	if _, err := r.step(context.Background(), ro); err != nil {
		t.Fatal(err)
	}
	if ro.Status.Phase != v1alpha1.RolloutRollingBack {
		t.Fatalf("phase %s (%s)", ro.Status.Phase, ro.Status.Message)
	}
}

// Recovery doesn't restart anything until admission applies the restored mapping, for a limited time.
func TestRecoveryWaitsForAdmission(t *testing.T) {
	ctx := context.Background()
	r := newRolloutReconciler(t)
	ro := rollout()
	ro.Spec.Candidate.Ref = wantRef
	ro.Status.Workloads = []v1alpha1.RolloutWorkload{{UID: "u1", Phase: v1alpha1.WorkloadPending}}
	want := target{ref: pinnedSrc}
	for _, tc := range []struct {
		admitted string
		since    time.Duration
		ready    bool
	}{{wantRef, 0, false}, {pinnedSrc, 0, true}, {wantRef, 2 * time.Minute, true}} {
		admit(r, tc.admitted, nil)
		ro.Status.PhaseSince = ptr.To(metav1.NewTime(time.Now().Add(-tc.since)))
		if ready, err := r.recoveryReady(ctx, ro, want); err != nil || ready != tc.ready {
			t.Errorf("admitted %s after %s: ready %v, %v", tc.admitted, tc.since, ready, err)
		}
	}
}

// Losing readiness restarts the healthy period, and keeps the container restart count from before.
func TestHealthyPeriodStartsOver(t *testing.T) {
	ctx := context.Background()
	r, ro := soaking(t, 2, 1, 0)
	want := target{ref: wantRef, digests: []string{candidateDigest}}
	w := &ro.Status.Workloads[0]
	w.Phase, w.RestartedAt = v1alpha1.WorkloadRestarting, time.Now().UTC().Format(time.RFC3339)
	w.ReadySince = ptr.To(metav1.NewTime(time.Now().Add(-time.Hour)))
	var d appsv1.Deployment
	if err := r.Get(ctx, client.ObjectKey{Namespace: "team", Name: "web"}, &d); err != nil {
		t.Fatal(err)
	}
	d.Spec.Template.Annotations = map[string]string{v1alpha1.AnnotationRestartedAt: w.RestartedAt}
	if err := r.Update(ctx, &d); err != nil {
		t.Fatal(err)
	}
	if _, failed, err := r.progress(ctx, ro, want); err != nil || failed != "" {
		t.Fatal(failed, err)
	}
	if w.ReadySince != nil || w.RestartBaseline == nil || w.Phase != v1alpha1.WorkloadRestarting {
		t.Fatalf("not ready: %+v", w)
	}
}

// Workloads of every kind, created at any time, get the spelling they use into the SwapList of a finished rollout.
func TestSucceededRolloutKeepsAliasesCurrent(t *testing.T) {
	ctx := context.Background()
	raw := "nginx:1.25.3@" + candidateDigest
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "team"}}
	sts.Spec.Template.Labels = map[string]string{v1alpha1.LabelWorkloadOptIn: v1alpha1.OptInValue}
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: "db", Image: raw}}
	ro := rollout()
	ro.Spec.Source = "index.docker.io/library/nginx@" + candidateDigest
	ro.Status.Phase = v1alpha1.RolloutSucceeded
	cand := ro.Spec.Candidate
	r := newRolloutReconciler(t, sts, swapList(v1alpha1.SwapEntry{Source: ro.Spec.Source, Selected: &cand}))
	if _, err := r.step(ctx, ro); err != nil {
		t.Fatal(err)
	}
	sw, _, err := r.getSwapList(ctx, "team")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := sw.Spec.Images[raw]; !ok {
		t.Fatalf("%q isn't in %v", raw, sw.Spec.Images)
	}
}

// One copa.sh/fail-rollout=true backs out one patch, not also the older one that recovery restores.
func TestBackOutRequestAppliesOnce(t *testing.T) {
	ctx := context.Background()
	d := optedIn("web", "u1")
	d.Annotations = map[string]string{v1alpha1.AnnotationFailRollout: "true"}
	p1 := rollout()
	p1.Name, p1.Status.Phase = "p1", v1alpha1.RolloutSucceeded
	p2 := rollout()
	p2.Name, p2.Status.Phase = "p2", v1alpha1.RolloutSucceeded
	p2.Spec.Candidate.Digest = otherDigest
	newer, older := p2.Spec.Candidate, p1.Spec.Candidate
	r := newRolloutReconciler(t, d, p1, p2, swapList(v1alpha1.SwapEntry{Source: src, Fallback: pinnedSrc, Selected: &newer, Previous: &older}))
	step := func(ro *v1alpha1.PatchRollout) {
		t.Helper()
		if _, err := r.step(ctx, ro); err != nil {
			t.Fatal(err)
		}
		if err := r.Update(ctx, ro); err != nil {
			t.Fatal(err)
		}
	}
	step(p2)
	if selected, _ := r.candidateSelected(ctx, p2); p2.Status.Phase != v1alpha1.RolloutRollingBack || p2.Status.BackOutBy == "" || !selected {
		t.Fatalf("the request must be recorded before anything is restored: %+v", p2.Status)
	}
	step(p2)
	if selected, _ := r.candidateSelected(ctx, p1); !selected {
		t.Fatal("p2 didn't restore p1")
	}
	step(p1)
	if p1.Status.Phase != v1alpha1.RolloutSucceeded {
		t.Fatalf("p1 is %s while p2 recovers", p1.Status.Phase)
	}
	p2.Status.Phase = v1alpha1.RolloutRolledBack
	if err := r.clearEntryRollout(ctx, p2); err != nil {
		t.Fatal(err)
	}
	step(p2)
	step(p1)
	if p1.Status.Phase != v1alpha1.RolloutSucceeded || p1.Status.BackOutBy != "" {
		t.Fatalf("the same request backed out p1 too: %+v", p1.Status)
	}

	for _, v := range []string{"", "true"} { // removed, then asked again
		d.Annotations[v1alpha1.AnnotationFailRollout] = v
		if err := r.Update(ctx, d); err != nil {
			t.Fatal(err)
		}
		step(p2)
	}
	step(p1)
	if p1.Status.Phase != v1alpha1.RolloutRollingBack {
		t.Fatalf("a new request must back out p1: %+v", p1.Status)
	}
}

// A workload the team redeployed mid-rollout still has to get off a failed candidate.
func TestRecoveryIncludesSupersededWorkloadsOnCandidate(t *testing.T) {
	for _, tc := range []struct {
		image string
		want  v1alpha1.WorkloadPhase
	}{{wantRef, v1alpha1.WorkloadPending}, {"nginx:1.27.0", v1alpha1.WorkloadSuperseded}} {
		r := newRolloutReconciler(t, optedIn("web", "u1"), webPod("p", "", "", corev1.Container{Name: "web", Image: tc.image}),
			swapList(v1alpha1.SwapEntry{Source: src, Fallback: pinnedSrc, Selected: &v1alpha1.PatchRef{Digest: candidateDigest}}))
		ro := rollout()
		ro.Status.Phase = v1alpha1.RolloutRollingBack
		ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadSuperseded}}
		if _, err := r.restoreMapping(context.Background(), ro); err != nil {
			t.Fatal(err)
		}
		if got := ro.Status.Workloads[0].Phase; got != tc.want {
			t.Errorf("pods on %s: %s, want %s", tc.image, got, tc.want)
		}
	}
}

// A Deployment that became unsafe to restart while it waited isn't restarted, except to recover.
func TestEligibilityCheckedAtRestart(t *testing.T) {
	ctx := context.Background()
	for name, change := range map[string]func(*appsv1.Deployment){
		"recreate": func(d *appsv1.Deployment) { d.Spec.Strategy.Type = appsv1.RecreateDeploymentStrategyType },
		"paused":   func(d *appsv1.Deployment) { d.Spec.Paused = true },
	} {
		for phase, want := range map[v1alpha1.RolloutPhase]v1alpha1.WorkloadPhase{
			v1alpha1.RolloutRestarting: v1alpha1.WorkloadIneligible, v1alpha1.RolloutRollingBack: v1alpha1.WorkloadRestarting,
		} {
			d := optedIn("web", "u1")
			change(d)
			r := newRolloutReconciler(t, d)
			r.Config.MaxConcurrentRestarts = 1
			ro := rollout()
			ro.Status.Phase = phase
			ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadPending}}
			if _, _, err := r.progress(ctx, ro, target{ref: wantRef}); err != nil {
				t.Fatal(err)
			}
			if got := ro.Status.Workloads[0].Phase; got != want {
				t.Errorf("%s while %s: %s, want %s", name, phase, got, want)
			}
		}
	}
}

// A deadline condition from before the restart doesn't fail the restart.
func TestDeadlineConditionOfOlderGeneration(t *testing.T) {
	d := optedIn("web", "u1")
	d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded"}}
	d.Generation, d.Status.ObservedGeneration = 3, 2
	if deadlineExceeded(d) {
		t.Error("stale condition counted")
	}
	d.Status.ObservedGeneration = 3
	if !deadlineExceeded(d) {
		t.Error("current condition ignored")
	}
}

func getWeb(t *testing.T, r *RolloutReconciler, name string) *appsv1.Deployment {
	t.Helper()
	var d appsv1.Deployment
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: "team", Name: name}, &d); err != nil {
		t.Fatal(err)
	}
	return &d
}

// A controller that stops right after restoring the mapping, before saving its status, resumes the recovery.
func TestRecoveryResumesAfterLostStatus(t *testing.T) {
	ctx := context.Background()
	r := newRolloutReconciler(t, optedIn("web", "u1"), swapList(v1alpha1.SwapEntry{Source: src, Fallback: pinnedSrc, Selected: &v1alpha1.PatchRef{Digest: candidateDigest}}))
	saved := rollout()
	saved.Status.Phase = v1alpha1.RolloutRollingBack
	saved.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadHealthy}}
	for attempt := range 2 { // the first result is thrown away
		ro := saved.DeepCopy()
		if _, err := r.step(ctx, ro); err != nil {
			t.Fatal(err)
		}
		if ro.Status.Phase != v1alpha1.RolloutRollingBack || ro.Status.Restored == "" || ro.Status.Workloads[0].Phase != v1alpha1.WorkloadPending {
			t.Fatalf("attempt %d: %+v", attempt, ro.Status)
		}
	}
}

// A rollout backed out before its candidate was selected has nothing to restore, and ends.
func TestBackOutBeforeSelection(t *testing.T) {
	for name, objs := range map[string][]client.Object{
		"no SwapList":   nil,
		"other patch":   {swapList(v1alpha1.SwapEntry{Source: src, Fallback: pinnedSrc, Selected: &v1alpha1.PatchRef{Digest: otherDigest}})},
		"other sources": {swapList(v1alpha1.SwapEntry{Source: "index.docker.io/library/redis:7.2.3", Rollout: "other"})},
	} {
		d := optedIn("web", "u1")
		ro := rollout()
		d.Annotations = map[string]string{v1alpha1.AnnotationFailRollout: ro.Name}
		r := newRolloutReconciler(t, append(objs, d)...)
		ro.Status.Phase = v1alpha1.RolloutSelecting
		for range 2 {
			if _, err := r.step(context.Background(), ro); err != nil {
				t.Fatal(err)
			}
		}
		if ro.Status.Phase != v1alpha1.RolloutRolledBack {
			t.Errorf("%s: %s (%s)", name, ro.Status.Phase, ro.Status.Message)
		}
	}
}

// A Deployment that rejects its restart doesn't cause others to be restarted again, and fails at the deadline.
func TestRejectedRestartDoesNotRepeatOthers(t *testing.T) {
	ctx := context.Background()
	r := newRolloutReconciler(t, optedIn("a", "u1"), optedIn("b", "u2"))
	r.Config.MaxConcurrentRestarts, r.Config.RolloutDeadline = 2, time.Minute
	writes := 0
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
			if o.GetName() == "b" {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "deployments"}, "b", nil)
			}
			writes++
			return c.Patch(ctx, o, p, opts...)
		},
	})
	ro := rollout()
	ro.Status.Phase = v1alpha1.RolloutRestarting
	ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "a", UID: "u1", Phase: v1alpha1.WorkloadPending}, {Name: "b", UID: "u2", Phase: v1alpha1.WorkloadPending}}
	for range 4 {
		if _, failed, err := r.progress(ctx, ro, target{ref: wantRef}); err != nil || failed != "" {
			t.Fatal(failed, err)
		}
	}
	if writes != 1 {
		t.Errorf("a was restarted %d times, want once", writes)
	}
	ro.Status.Workloads[1].RestartedAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	if _, failed, _ := r.progress(ctx, ro, target{ref: wantRef}); !strings.Contains(failed, "restart rejected") {
		t.Errorf("failed = %q", failed)
	}
}

// A restart decided on an old read doesn't touch a Deployment the team has changed since.
func TestRestartNeedsCurrentDeployment(t *testing.T) {
	ctx := context.Background()
	r := newRolloutReconciler(t, optedIn("web", "u1"))
	r.Config.MaxConcurrentRestarts, r.Config.RolloutDeadline = 1, time.Minute
	stale := getWeb(t, r, "web")
	changed := stale.DeepCopy()
	changed.Spec.Template.Spec.Containers[0].Image = "nginx:1.27.0"
	if err := r.Update(ctx, changed); err != nil {
		t.Fatal(err)
	}
	live := r.Client
	r.Client = interceptor.NewClient(live.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if d, ok := o.(*appsv1.Deployment); ok {
				stale.DeepCopyInto(d)
				return nil
			}
			return c.Get(ctx, k, o, opts...)
		},
	})
	ro := rollout()
	ro.Status.Phase = v1alpha1.RolloutRestarting
	ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadPending}}
	for range 2 {
		if _, failed, err := r.progress(ctx, ro, target{ref: wantRef}); err != nil || failed != "" {
			t.Fatal(failed, err)
		}
	}
	r.Client = live
	if v := getWeb(t, r, "web").Spec.Template.Annotations[v1alpha1.AnnotationRestartedAt]; v != "" {
		t.Fatalf("restarted the team's new version at %s", v)
	}
}

// When the tag moved between two patches, recovery goes back to the content that ran before, not the new content.
func TestRecoveryAfterTagMoved(t *testing.T) {
	ctx := context.Background()
	oldDigest := strings.SplitN(pinnedSrc, "@", 2)[1]
	r := newRolloutReconciler(t, swapList(v1alpha1.SwapEntry{Source: src, SourceDigest: oldDigest, Fallback: pinnedSrc}))
	ro := rollout()
	ro.Spec.SourceDigest = otherDigest
	if _, err := r.selectCandidate(ctx, ro); err != nil {
		t.Fatal(err)
	}
	ro.Status.Phase = v1alpha1.RolloutRollingBack
	if _, err := r.restoreMapping(ctx, ro); err != nil {
		t.Fatal(err)
	}
	sw, _, _ := r.getSwapList(ctx, "team")
	if e := sw.Entry(src); e.Fallback != pinnedSrc || e.SourceDigest != oldDigest || e.Selected != nil {
		t.Fatalf("restored %+v, want %s", e, pinnedSrc)
	}
}

// "true" on a Deployment that moved to another image isn't about the image it used to run.
func TestBackOutNeedsCurrentUse(t *testing.T) {
	ctx := context.Background()
	d := optedIn("web", "u1")
	d.Spec.Template.Spec.Containers[0].Image = "nginx:1.27.0"
	r := newRolloutReconciler(t, d)
	ro := rollout()
	ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadSuperseded}}
	for value, want := range map[string]bool{"true": false, ro.Name: true} {
		d.Annotations = map[string]string{v1alpha1.AnnotationFailRollout: value}
		if err := r.Update(ctx, d); err != nil {
			t.Fatal(err)
		}
		if who, _, err := r.failRequested(ctx, ro); err != nil || (who != "") != want {
			t.Errorf("%q: %q, %v", value, who, err)
		}
	}
}

// Desired replicas drop to zero before the status follows.
func TestScalingToZeroWithOldStatus(t *testing.T) {
	r, ro := soaking(t, 0, 2, 0)
	if failed, err := r.soakCheck(context.Background(), ro); err != nil || failed != "" {
		t.Fatalf("%q, %v", failed, err)
	}
}

// A slot is free as soon as the workload's saved status says it isn't restarting.
func TestReleaseRestarts(t *testing.T) {
	ctx := context.Background()
	r := newRolloutReconciler(t)
	r.Config.MaxConcurrentRestarts = 1
	ro := rollout()
	ro.Status.Workloads = []v1alpha1.RolloutWorkload{{UID: "u1", Phase: v1alpha1.WorkloadRestarting}}
	if ok, err := r.reserveRestart(ctx, ro, "u1"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	for phase, want := range map[v1alpha1.WorkloadPhase]bool{v1alpha1.WorkloadRestarting: false, v1alpha1.WorkloadHealthy: true} {
		ro.Status.Workloads[0].Phase = phase
		r.reserved = map[string]reservation{"u1": {rollout: "team/ro", at: time.Now()}}
		r.releaseRestarts(ro)
		if ok, _ := r.reserveRestart(ctx, rollout(), "u2"); ok != want {
			t.Errorf("%s: slot free = %v, want %v", phase, ok, want)
		}
	}
}

// Backing out one patch after another goes back one at a time, down to the source.
func TestBackOutOneAtATime(t *testing.T) {
	ctx := context.Background()
	r := newRolloutReconciler(t)
	digest := func(i int) string { return "sha256:" + strings.Repeat(string(rune('4'+i)), 64) }
	var ros []*v1alpha1.PatchRollout
	for i := range 3 {
		ro := rollout()
		ro.Name, ro.Spec.Candidate.Digest, ro.Spec.SourceDigest = "p"+string(rune('1'+i)), digest(i), otherDigest
		if _, err := r.selectCandidate(ctx, ro); err != nil {
			t.Fatal(err)
		}
		if err := r.clearEntryRollout(ctx, ro); err != nil {
			t.Fatal(err)
		}
		ros = append(ros, ro)
	}
	for i := 2; i >= 0; i-- {
		ros[i].Status.Phase = v1alpha1.RolloutRollingBack
		if _, err := r.restoreMapping(ctx, ros[i]); err != nil {
			t.Fatal(err)
		}
		if err := r.clearEntryRollout(ctx, ros[i]); err != nil {
			t.Fatal(err)
		}
		sw, _, _ := r.getSwapList(ctx, "team")
		e := sw.Entry(src)
		if i == 0 && e.Selected != nil || i > 0 && (e.Selected == nil || e.Selected.Digest != digest(i-1)) {
			t.Fatalf("after backing out p%d: %+v", i+1, e.Selected)
		}
	}
}

// A Deployment that was deleted and created again isn't the one that soaks.
func TestSoakIgnoresRecreatedDeployment(t *testing.T) {
	r, ro := soaking(t, 2, 2, 0)
	ro.Status.Workloads[0].UID = "old"
	ro.Status.Workloads[0].RestartedAt = "2026-06-01T00:00:00Z" // later than the pods
	if failed, err := r.soakCheck(context.Background(), ro); err != nil || failed != "" {
		t.Fatalf("%q, %v", failed, err)
	}
}

// The dry run uses a workload's own pod, and looks only at the containers that ask for the source.
func TestProbePodCopiesWorkload(t *testing.T) {
	d := optedIn("web", "u1")
	d.Spec.Template.Annotations = map[string]string{v1alpha1.AnnotationSwapped: "web=" + src, "team": "x"}
	d.Spec.Template.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
	d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "cache", Image: "redis:7.2.3"})
	pod, probes, err := newRolloutReconciler(t, d).probePod(context.Background(), rollout())
	if err != nil {
		t.Fatal(err)
	}
	if pod.Spec.Containers[0].Resources.Limits.Cpu().String() != "1" || pod.Annotations["team"] != "x" || pod.Annotations[v1alpha1.AnnotationSwapped] != "" {
		t.Errorf("pod = %+v", pod)
	}
	if !probes["web"] || probes["cache"] {
		t.Errorf("probes = %v", probes)
	}
}

// A StatefulSet's template mounts volumes that only its controller adds to the pods.
func TestProbePodOfStatefulSet(t *testing.T) {
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "team"}}
	sts.Spec.Template.Labels = map[string]string{v1alpha1.LabelWorkloadOptIn: v1alpha1.OptInValue}
	sts.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "conf"}}
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: "db", Image: "nginx:1.25.3",
		VolumeMounts: []corev1.VolumeMount{{Name: "conf"}, {Name: "data"}}, VolumeDevices: []corev1.VolumeDevice{{Name: "raw"}}}}
	pod, _, err := newRolloutReconciler(t, sts).probePod(context.Background(), rollout())
	if err != nil {
		t.Fatal(err)
	}
	if v := pod.Spec.Volumes; len(v) != 2 || v[1].Name != "data" || v[1].EmptyDir == nil || len(pod.Spec.Containers[0].VolumeDevices) != 0 {
		t.Errorf("volumes = %+v, devices = %+v", v, pod.Spec.Containers[0].VolumeDevices)
	}
}

// A pod that goes away takes its restarts with it. That must not hide the next restart of another pod.
func TestNewRestarts(t *testing.T) {
	w := &v1alpha1.RolloutWorkload{}
	for i, tc := range []struct {
		count int32
		want  bool
	}{{2, false}, {1, false}, {2, true}} {
		if got := newRestarts(w, tc.count); got != tc.want {
			t.Errorf("check %d with %d restarts: %v, want %v", i, tc.count, got, tc.want)
		}
	}
}

// Becoming ready shortly before the deadline leaves time for the healthy period.
func TestDeadlineIsForBecomingReady(t *testing.T) {
	ctx := context.Background()
	for ready, want := range map[bool]string{true: "", false: "deadline exceeded"} {
		r, ro := soaking(t, 2, 2, 0)
		r.Config.HealthyFor = time.Hour
		w := &ro.Status.Workloads[0]
		w.Phase, w.RestartedAt = v1alpha1.WorkloadRestarting, restartT // long ago
		d := getWeb(t, r, "web")
		d.Spec.Template.Annotations = map[string]string{v1alpha1.AnnotationRestartedAt: restartT}
		d.Status.UpdatedReplicas, d.Status.Replicas = 2, 2
		if err := r.Update(ctx, d); err != nil {
			t.Fatal(err)
		}
		if ready {
			w.ReadySince = ptr.To(metav1.Now())
		}
		_, failed, err := r.progress(ctx, ro, target{ref: wantRef, digests: []string{candidateDigest}})
		if err != nil || want == "" && failed != "" || !strings.Contains(failed, want) {
			t.Errorf("ready %v: %q, %v", ready, failed, err)
		}
	}
}

// Pods that aren't listed for a moment are neither a failure nor healthy, and don't reset the restart count.
func TestNoPodsSeenIsNotAFailure(t *testing.T) {
	ctx := context.Background()
	r, ro := soaking(t, 2, 2, 0)
	w := &ro.Status.Workloads[0]
	w.RestartBaseline = ptr.To[int32](3)
	if err := r.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "team"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.step(ctx, ro); err != nil {
		t.Fatal(err)
	}
	if ro.Status.Phase != v1alpha1.RolloutSoaking || w.UnavailableSince == nil || *w.RestartBaseline != 3 {
		t.Fatalf("soak: %s, unavailable since %v, baseline %d", ro.Status.Phase, w.UnavailableSince, *w.RestartBaseline)
	}
	w.UnavailableSince = ptr.To(metav1.NewTime(time.Now().Add(-time.Hour)))
	if failed, err := r.soakCheck(ctx, ro); err != nil || failed == "" {
		t.Fatalf("never seen: %q, %v", failed, err)
	}
}

// A rollout that waits for approval ends when its tag moves, but not when the tag can't be resolved for a while.
func TestWaitingRolloutEndsWhenTagMoves(t *testing.T) {
	ctx := context.Background()
	source := func(name, digest string, refs ...string) *v1alpha1.SourceImage {
		return &v1alpha1.SourceImage{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.SourceImageSpec{Digest: digest},
			Status: v1alpha1.SourceImageStatus{References: refs}}
	}
	for name, tc := range map[string]struct {
		sources []client.Object
		want    v1alpha1.RolloutPhase
	}{
		"same":       {[]client.Object{source("a", candidateDigest, src)}, v1alpha1.RolloutSelecting},
		"moved":      {[]client.Object{source("a", candidateDigest), source("b", otherDigest, src)}, v1alpha1.RolloutSuperseded},
		"unresolved": {[]client.Object{source("a", candidateDigest)}, v1alpha1.RolloutSelecting},
	} {
		r := newRolloutReconciler(t, tc.sources...)
		ro := rollout()
		ro.Spec.SourceDigest = candidateDigest
		ro.Status.Phase = v1alpha1.RolloutAwaitingApproval // the test namespace approves automatically
		if _, err := r.step(ctx, ro); err != nil || ro.Status.Phase != tc.want {
			t.Errorf("%s: %s (%s), %v", name, ro.Status.Phase, ro.Status.Message, err)
		}
		if err := r.recheckCandidate(ctx, ro); errors.Is(err, errRejected) != (tc.want == v1alpha1.RolloutSuperseded) {
			t.Errorf("%s: before selection: %v", name, err)
		}
	}
}

// A Deployment created while admission still handed out the failed candidate is recovered too.
func TestRecoveryFindsNewDeployments(t *testing.T) {
	onCandidate := webPod("late-1", "", "", corev1.Container{Name: "web", Image: wantRef})
	onCandidate.Labels = map[string]string{"app": "late"}
	restored := webPod("fine-1", "", "", corev1.Container{Name: "web", Image: pinnedSrc})
	restored.Labels = map[string]string{"app": "fine"}
	r := newRolloutReconciler(t, optedIn("web", "u1"), optedIn("late", "u2"), optedIn("fine", "u3"), onCandidate, restored)
	ro := rollout()
	ro.Status.Phase = v1alpha1.RolloutRollingBack
	ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadHealthy}}
	if err := r.discoverOnCandidate(context.Background(), ro); err != nil {
		t.Fatal(err)
	}
	if ws := ro.Status.Workloads; len(ws) != 2 || ws[1].Name != "late" || ws[1].Phase != v1alpha1.WorkloadPending {
		t.Fatalf("workloads = %+v", ws)
	}
}
