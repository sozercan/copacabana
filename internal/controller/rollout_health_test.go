package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
		images  map[string]string
		problem string // substring, or "" for none
	}{
		{name: "one patched container", pod: webPod("p", restartT, "web="+src, web)},
		{name: "second patched image", pod: webPod("p", restartT, "web="+src+",cache=redis:7.2.3", web, cache)},
		{name: "unpatched container whose name ends the patched one's",
			pod: webPod("p", restartT, "my-web="+src, corev1.Container{Name: "my-web", Image: wantRef}, corev1.Container{Name: "web", Image: "example.com/sidecar:1.0.0"})},
		{name: "another patch of the same source", pod: webPod("p", restartT, "web="+src, corev1.Container{Name: "web", Image: "reg/patched/nginx@" + otherDigest}), problem: "want " + wantRef},
		{name: "unswapped", pod: webPod("p", restartT, "", corev1.Container{Name: "web", Image: "nginx:1.25.3"}), problem: "missed swap"},
		{name: "unswapped with a stale annotation", pod: webPod("p", restartT, "web=redis:7.2.3", corev1.Container{Name: "web", Image: "nginx:1.25.3"}), problem: "missed swap"},
		{name: "digest reference recovered to itself", source: pinnedSrc, want: pinned,
			pod: webPod("p", restartT, "web="+pinnedSrc, corev1.Container{Name: "web", Image: pinnedSrc})},
		{name: "tag recovered to the digest another container has a patch for", source: pinnedSrc, images: map[string]string{"nginx:1.25.3": pinnedSrc},
			pod: webPod("p", restartT, "init="+pinnedSrc+",web=nginx:1.25.3", corev1.Container{Name: "init", Image: wantRef}, corev1.Container{Name: "web", Image: pinnedSrc})},
		{name: "pod from a later restart", pod: webPod("p", "2026-01-01T00:05:00Z", "web="+src, web)},
		{name: "only pods from before the restart", pod: webPod("p", "2025-12-31T00:00:00Z", "web="+src, web), problem: "no pods"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := optedIn("web", "u1")
			d.Status.AvailableReplicas = 2
			sw := &v1alpha1.SwapList{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.SwapListName, Namespace: "team"}, Spec: v1alpha1.SwapListSpec{Images: tc.images}}
			r := newRolloutReconciler(t, d, tc.pod, sw)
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
