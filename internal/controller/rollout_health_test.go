package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
		Name: name, Namespace: "team", Labels: map[string]string{"app": "web", v1alpha1.LabelWorkloadOptIn: v1alpha1.OptInValue}, Annotations: map[string]string{
			v1alpha1.AnnotationRestartedAt: restartedAt, v1alpha1.AnnotationSwapped: swapped,
		},
		OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "web-1", Controller: new(true)}},
		Spec:            corev1.PodSpec{Containers: cs},
	}
	for _, c := range cs {
		p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{Name: c.Name, ImageID: c.Image})
	}
	return p
}

// checkPods checks the pods a Deployment got from the restart at restartT, and returns what's wrong with them.
func checkPods(t *testing.T, c *Controller, d *appsv1.Deployment, source string, want target) string {
	t.Helper()
	ro := rollout()
	ro.Spec.Source = source
	r := look(t, c, ro)
	w := &v1alpha1.RolloutWorkload{RestartedAt: restartT}
	if !r.checkPods(d, w, want) {
		return noPodsSeen
	}
	return w.Message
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
			d := optedInWeb("web", "u1")
			d.Status.AvailableReplicas = 2
			if tc.asks != nil {
				d.Spec.Template.Spec.Containers = tc.asks
			}
			r := newController(t, d, tc.pod)
			if tc.source == "" {
				tc.source = src
			}
			if tc.want.ref == "" {
				tc.want = candidate
			}
			problem := checkPods(t, r, d, tc.source, tc.want)
			if tc.problem == "" && problem != "" || !strings.Contains(problem, tc.problem) {
				t.Fatalf("problem = %q, want %q", problem, tc.problem)
			}
		})
	}
}

func TestCheckPodsRuntimeImage(t *testing.T) {
	d := optedInWeb("web", "u1")
	pod := webPod("p", restartT, "web="+src, corev1.Container{Name: "web", Image: wantRef})
	pod.Status.ContainerStatuses[0].ImageID = "reg/patched/nginx@" + otherDigest
	want := target{ref: wantRef, digests: []string{candidateDigest}}
	if problem := checkPods(t, newController(t, d, pod), d, src, want); !strings.Contains(problem, "isn't the target") {
		t.Fatalf("wrong runtime image not reported: %q", problem)
	}
	pod.Status.ContainerStatuses[0].ImageID = ""
	if problem := checkPods(t, newController(t, d, pod), d, src, want); problem != "" {
		t.Fatalf("container that hasn't started: %q", problem)
	}
}

// soaking returns a rollout that is soaking on Deployment web, and its reconciler.
func soaking(t *testing.T, replicas, available, restarts int32) (*Controller, *v1alpha1.PatchRollout) {
	t.Helper()
	d := optedInWeb("web", "u1")
	hash := templateHash(d)
	d.Spec.Replicas, d.Status.AvailableReplicas = &replicas, available
	pod := webPod("p", restartT, "web="+src, corev1.Container{Name: "web", Image: wantRef})
	pod.Status.ContainerStatuses[0].RestartCount = restarts
	r := newController(t, d, pod)
	if replicas == 0 {
		r = newController(t, d)
	}
	r.config.Soak, r.config.RolloutDeadline = time.Minute, 5*time.Minute
	ro := rollout()
	ro.Spec.Candidate.Ref = wantRef
	ro.Status.Phase = v1alpha1.RolloutSoaking
	ro.Status.PhaseSince = new(metav1.NewTime(ago(time.Hour))) // soak time is over
	ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadHealthy,
		RestartedAt: restartT, TemplateHash: hash, RestartBaseline: new(int32(0))}}
	return r, ro
}

// Scaling up leaves a Deployment short of replicas for a while. That holds the soak open but doesn't fail it.
func TestSoakToleratesScaling(t *testing.T) {
	r, ro := soaking(t, 3, 2, 0)
	if err := step(r, ro); err != nil {
		t.Fatal(err)
	}
	w := &ro.Status.Workloads[0]
	if ro.Status.Phase != v1alpha1.RolloutSoaking || w.UnavailableSince == nil {
		t.Fatalf("short of a replica: phase %s, unavailableSince %v", ro.Status.Phase, w.UnavailableSince)
	}

	w.UnavailableSince = new(metav1.NewTime(ago(6 * time.Minute)))
	if failed := soakCheck(t, r, ro); !strings.Contains(failed, "2/3 available") {
		t.Fatalf("unavailable past the deadline: %q", failed)
	}

	for _, replicas := range []int32{3, 0} { // recovered, or scaled to zero
		r, ro = soaking(t, replicas, replicas, 0)
		ro.Status.Workloads[0].UnavailableSince = new(metav1.Now())
		if err := step(r, ro); err != nil {
			t.Fatal(err)
		}
		if ro.Status.Phase != v1alpha1.RolloutSucceeded {
			t.Fatalf("%d replicas, all available: phase %s (%s)", replicas, ro.Status.Phase, ro.Status.Message)
		}
	}
}

func TestSoakFailsOnContainerRestarts(t *testing.T) {
	r, ro := soaking(t, 3, 2, 1)
	if failed := soakCheck(t, r, ro); !strings.Contains(failed, "restarted after the patch") {
		t.Fatalf("got %q", failed)
	}
}

// "true" left over from an earlier back-out holds a new rollout. Naming the rollout cancels it.
func TestLeftoverBackOutHoldsNewRollout(t *testing.T) {
	ctx := context.Background()
	d := optedInWeb("web", "u1")
	r := newController(t, d)
	ro := rollout()
	ask := func(value string) {
		t.Helper()
		d.Annotations = map[string]string{v1alpha1.AnnotationFailRollout: value}
		if err := r.Update(ctx, d); err != nil {
			t.Fatal(err)
		}
		ro.Status.Phase = v1alpha1.RolloutAwaitingApproval
		if err := step(r, ro); err != nil {
			t.Fatal(err)
		}
	}
	ask("true")
	if ro.Status.Phase != v1alpha1.RolloutAwaitingApproval || !strings.Contains(ro.Status.Message, "on hold: deployment/web") {
		t.Fatalf("leftover: %s (%s)", ro.Status.Phase, ro.Status.Message)
	}
	ask("")
	if ro.Status.Phase != v1alpha1.RolloutSelecting {
		t.Fatalf("removed: %s (%s)", ro.Status.Phase, ro.Status.Message)
	}
	ask(ro.Name)
	if ro.Status.Phase != v1alpha1.RolloutRolledBack {
		t.Fatalf("named: %s (%s)", ro.Status.Phase, ro.Status.Message)
	}
}

// Rollouts for two images in one Deployment restart it one at a time, except that recovery doesn't wait.
func TestRestartAllowedForSharedDeployment(t *testing.T) {
	other := rollout()
	other.Name = "other"
	other.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadRestarting}}
	for _, tc := range []struct {
		name              string
		phase, otherPhase v1alpha1.RolloutPhase
		uid               string
		want              bool
	}{
		{"another rollout is restarting it", v1alpha1.RolloutRestarting, v1alpha1.RolloutRestarting, "u1", false},
		{"recovery doesn't wait", v1alpha1.RolloutRollingBack, v1alpha1.RolloutRestarting, "u1", true},
		{"a finished rollout has no slot", v1alpha1.RolloutRestarting, v1alpha1.RolloutRecoveryFailed, "u1", true},
		{"the only slot is taken", v1alpha1.RolloutRestarting, v1alpha1.RolloutRestarting, "u2", false},
	} {
		ro := rollout()
		ro.Status.Phase, other.Status.Phase = tc.phase, tc.otherPhase
		r := newController(t, other.DeepCopy())
		r.config.MaxConcurrentRestarts = 1
		p := look(t, r, ro)
		if got := p.restartAllowed(tc.uid); p.err != nil || got != tc.want {
			t.Errorf("%s: %v, %v", tc.name, got, p.err)
		}
		p.release()
	}
}

// A workload that is only being watched has no restart slot, but a patch has to prove itself before it goes further.
func TestRestartSlotIsFreedWhenReady(t *testing.T) {
	ready := new(metav1.Now())
	one := func(name, patch string, phase v1alpha1.RolloutPhase, w v1alpha1.WorkloadPhase, since *metav1.Time) *v1alpha1.PatchRollout {
		ro := rollout()
		ro.Name, ro.Spec.Candidate.Digest, ro.Status.Phase = name, patch, phase
		ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: name, UID: name, Phase: w, ReadySince: since}}
		return ro
	}
	watched := one("watched", candidateDigest, v1alpha1.RolloutRestarting, v1alpha1.WorkloadRestarting, ready)
	healthy := one("healthy", candidateDigest, v1alpha1.RolloutSoaking, v1alpha1.WorkloadHealthy, ready)
	recovering := one("b", candidateDigest, v1alpha1.RolloutRollingBack, v1alpha1.WorkloadPending, nil)
	recovering.Status.Restored = pinnedSrc
	paused := recovering.DeepCopy()
	paused.Namespace = "opted-out"
	for _, tc := range []struct {
		name   string
		phase  v1alpha1.RolloutPhase
		others []client.Object
		want   bool
	}{
		{"another patch is watched", v1alpha1.RolloutRestarting,
			[]client.Object{one("a", otherDigest, v1alpha1.RolloutRestarting, v1alpha1.WorkloadRestarting, ready)}, true},
		{"another patch isn't ready", v1alpha1.RolloutRestarting,
			[]client.Object{one("a", otherDigest, v1alpha1.RolloutRestarting, v1alpha1.WorkloadRestarting, nil)}, false},
		{"this patch is unproven", v1alpha1.RolloutRestarting, []client.Object{watched}, false},
		{"this patch was healthy", v1alpha1.RolloutRestarting, []client.Object{watched, healthy}, true},
		{"this patch is being backed out", v1alpha1.RolloutRestarting,
			[]client.Object{watched, healthy, one("b", candidateDigest, v1alpha1.RolloutRollingBack, v1alpha1.WorkloadPending, nil)}, false},
		{"this patch was backed out", v1alpha1.RolloutRestarting,
			[]client.Object{watched, healthy, one("b", candidateDigest, v1alpha1.RolloutRolledBack, v1alpha1.WorkloadHealthy, ready)}, false},
		{"a workload recovers from this patch", v1alpha1.RolloutRestarting,
			[]client.Object{one("b", candidateDigest, v1alpha1.RolloutRollingBack, v1alpha1.WorkloadRestarting, ready)}, false},
		{"a workload just failed on this patch", v1alpha1.RolloutRestarting,
			[]client.Object{one("b", candidateDigest, v1alpha1.RolloutRollingBack, v1alpha1.WorkloadFailed, ready)}, false},
		{"one that never got this patch", v1alpha1.RolloutRestarting,
			[]client.Object{one("b", candidateDigest, v1alpha1.RolloutRollingBack, v1alpha1.WorkloadPending, nil)}, true},
		{"a workload waits to recover from this patch", v1alpha1.RolloutRestarting, []client.Object{recovering}, false},
		{"recovery is paused, maybe for good", v1alpha1.RolloutRestarting, []client.Object{paused, &corev1.Namespace{Name: "opted-out"}}, true},
		{"healthy again after going back proves nothing", v1alpha1.RolloutRestarting,
			[]client.Object{watched, one("b", candidateDigest, v1alpha1.RolloutRolledBack, v1alpha1.WorkloadHealthy, ready)}, false},
		{"recovery leaves the patch", v1alpha1.RolloutRollingBack, []client.Object{watched}, true},
		{"recovery needs a slot too", v1alpha1.RolloutRollingBack,
			[]client.Object{one("a", otherDigest, v1alpha1.RolloutRestarting, v1alpha1.WorkloadRestarting, nil)}, false},
	} {
		r := newController(t, tc.others...)
		r.config.MaxConcurrentRestarts = 1
		ro := rollout()
		ro.Status.Phase = tc.phase
		p := look(t, r, ro)
		if got := p.restartAllowed("web"); p.err != nil || got != tc.want {
			t.Errorf("%s: %v, %v", tc.name, got, p.err)
		}
		p.release()
	}
}

// The cache leaves out pods without the opt-in label. One that lost it is still checked, and only then is the API server asked.
func TestPodThatLostItsLabelIsChecked(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lost  bool
		job   bool // whether a Job's pod matches the Deployment's selector
		asked int
		want  string
	}{{"labelled", false, false, 0, ""}, {"lost its label", true, false, 1, "containers restarted"},
		{"a Job's pod in its place", true, true, 1, "containers restarted"}} {
		c, ro := soaking(t, 2, 2, 0)
		ro.Status.Workloads[0].RestartBaseline = new(int32(0))
		var d appsv1.Deployment
		if err := c.Get(t.Context(), client.ObjectKey{Namespace: "team", Name: "web"}, &d); err != nil {
			t.Fatal(err)
		}
		d.Status.Replicas = 2
		if err := c.Status().Update(t.Context(), &d); err != nil {
			t.Fatal(err)
		}
		second := webPod("second", restartT, "web="+src, corev1.Container{Name: "web", Image: wantRef})
		if tc.lost {
			delete(second.Labels, v1alpha1.LabelWorkloadOptIn)
			second.Status.ContainerStatuses[0].RestartCount = 1
		}
		if err := c.Create(t.Context(), second); err != nil {
			t.Fatal(err)
		}
		if tc.job {
			job := webPod("job", "", "", corev1.Container{Name: "job", Image: "example.com/job:1"})
			job.OwnerReferences[0].Kind = "Job"
			if err := c.Create(t.Context(), job); err != nil {
				t.Fatal(err)
			}
		}
		api, asked := c.Client.(client.WithWatch), 0
		c.live = interceptor.NewClient(api, interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
				if _, ok := l.(*corev1.PodList); ok {
					asked++
				}
				return c.List(ctx, l, opts...)
			},
		})
		c.Client = interceptor.NewClient(api, interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
				err := c.List(ctx, l, opts...)
				if pods, ok := l.(*corev1.PodList); ok {
					pods.Items = slices.DeleteFunc(pods.Items, func(p corev1.Pod) bool { return p.Labels[v1alpha1.LabelWorkloadOptIn] == "" })
				}
				return err
			},
		})
		if failed := soakCheck(t, c, ro); tc.want == "" && failed != "" || !strings.Contains(failed, tc.want) || asked != tc.asked {
			t.Errorf("%s: %q after asking %d times, want %q and %d", tc.name, failed, asked, tc.want, tc.asked)
		}
	}
}

// A Deployment that had no pods for part of the healthy period is done, but doesn't show that the patch works.
func TestScaledToZeroProvesNothing(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after int32 // replicas early in the healthy period and at its end
		want          bool  // whether the patch may go further
	}{{"has pods", 1, 1, true}, {"scaled to zero", 0, 0, false}, {"scaled down", 1, 0, false}, {"scaled up", 0, 1, false}} {
		c, ro := soaking(t, 1, 1, 0)
		c.config.HealthyFor, c.config.MaxConcurrentRestarts = time.Minute, 1
		ro.Status.Phase, ro.Status.Workloads[0].Phase = v1alpha1.RolloutRestarting, v1alpha1.WorkloadRestarting
		scale := func(replicas int32) {
			t.Helper()
			var d appsv1.Deployment
			if err := c.Get(t.Context(), client.ObjectKey{Namespace: "team", Name: "web"}, &d); err != nil {
				t.Fatal(err)
			}
			metav1.SetMetaDataAnnotation(&d.Spec.Template.ObjectMeta, v1alpha1.AnnotationRestartedAt, restartT)
			d.Spec.Replicas = &replicas
			if err := c.Update(t.Context(), &d); err != nil {
				t.Fatal(err)
			}
			d.Status = appsv1.DeploymentStatus{Replicas: replicas, UpdatedReplicas: replicas, AvailableReplicas: replicas, ObservedGeneration: d.Generation}
			if err := c.Status().Update(t.Context(), &d); err != nil {
				t.Fatal(err)
			}
		}
		w := &ro.Status.Workloads[0]
		w.RestartedAt, w.ReadySince = restartT, new(metav1.Now())
		scale(tc.before)
		progress(t, c, ro, targetOf(ro.Spec.Candidate))
		w.ReadySince = new(metav1.NewTime(ago(time.Hour)))
		scale(tc.after)
		if failed := progress(t, c, ro, targetOf(ro.Spec.Candidate)); failed != "" || w.Phase != v1alpha1.WorkloadHealthy {
			t.Fatalf("%s: %s, %s (%s)", tc.name, failed, w.Phase, w.Message)
		}
		watched := rollout()
		watched.Name, watched.Status.Phase = "watched", v1alpha1.RolloutRestarting
		watched.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "w", UID: "w", Phase: v1alpha1.WorkloadRestarting, ReadySince: new(metav1.Now())}}
		p := look(t, c, ro)
		if got := p.trying([]*v1alpha1.PatchRollout{ro, watched}) == 0; got != tc.want {
			t.Errorf("%s: proven %v, want %v", tc.name, got, tc.want)
		}
	}
}

// admit makes dry-run pod creates return image, or err.
func admit(r *Controller, image string, err error) {
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			pod, ok := o.(*corev1.Pod)
			if !ok {
				return c.Create(ctx, o, opts...)
			}
			pod.Spec.Containers[0].Image = image
			return err
		},
	})
}

func swapList(entries ...v1alpha1.SwapEntry) *v1alpha1.SwapList {
	return &v1alpha1.SwapList{Name: v1alpha1.SwapListName, Namespace: "team", Spec: v1alpha1.SwapListSpec{Entries: entries}}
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
		if err := step(r, ro); err != nil {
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
	r := newController(t, swapList(v1alpha1.SwapEntry{Source: src, Fallback: pinnedSrc, Rollout: "ro", Selected: &v1alpha1.PatchRef{Digest: candidateDigest}}))
	admit(r, "", apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "probe", nil))
	ro := rollout()
	for _, tc := range []struct {
		since time.Duration
		want  v1alpha1.RolloutPhase
	}{{0, v1alpha1.RolloutSelecting}, {2 * time.Minute, v1alpha1.RolloutRollingBack}} {
		ro.Status.Phase, ro.Status.PhaseSince = v1alpha1.RolloutSelecting, new(metav1.NewTime(ago(tc.since)))
		if err := step(r, ro); err != nil {
			t.Fatal(err)
		}
		if ro.Status.Phase != tc.want || !strings.Contains(ro.Status.Message, "rejected") {
			t.Errorf("after %s: %s (%s)", tc.since, ro.Status.Phase, ro.Status.Message)
		}
	}
}

// A rollout that waited for another one gets the whole deadline from when it's selected, even after an outage.
func TestAdmissionDeadlineStartsAtSelection(t *testing.T) {
	r := newController(t)
	admit(r, "not swapped yet", nil)
	ro := rollout()
	ro.Spec.Candidate.Ref = wantRef
	ro.Status.Phase, ro.Status.PhaseSince = v1alpha1.RolloutSelecting, new(metav1.NewTime(ago(time.Hour)))
	if err := step(r, ro); err != nil || ro.Status.Phase != v1alpha1.RolloutSelecting || !selected(t, r, ro) {
		t.Fatalf("%s (%s), %v", ro.Status.Phase, ro.Status.Message, err)
	}
}

// Rollouts that share a Deployment select one at a time; a soaking one doesn't hold others up.
func TestSelectWaitsForSharedDeployment(t *testing.T) {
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
		r := newController(t, other, swapList(v1alpha1.SwapEntry{Source: "index.docker.io/library/redis:7.2.3", Rollout: "other"}))
		ro := rollout()
		ro.Status.Workloads = []v1alpha1.RolloutWorkload{{UID: "u1", Phase: v1alpha1.WorkloadPending}}
		ro.Status.Phase = v1alpha1.RolloutSelecting
		admit(r, "", nil)
		if err := step(r, ro); err != nil {
			t.Fatal(err)
		}
		if blocked := strings.Contains(ro.Status.Message, "waiting for rollout other"); blocked != (tc.want != "") || selected(t, r, ro) == blocked {
			t.Errorf("%s on %s: %q, selected %v", tc.phase, tc.uid, ro.Status.Message, selected(t, r, ro))
		}
	}
}

// A rollout that just started to recover blocks others, even if the cache still says it's soaking.
func TestSelectSeesRecoveryTheCacheDoesnt(t *testing.T) {
	other := rollout()
	other.Name, other.Status.Phase = "other", v1alpha1.RolloutRollingBack
	other.Status.Workloads = []v1alpha1.RolloutWorkload{{UID: "u1", Phase: v1alpha1.WorkloadPending}}
	r := newController(t, other, swapList(v1alpha1.SwapEntry{Source: "index.docker.io/library/redis:7.2.3", Rollout: "other"}))
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			err := c.List(ctx, l, opts...)
			if ros, ok := l.(*v1alpha1.PatchRolloutList); ok {
				for i := range ros.Items {
					ros.Items[i].Status.Phase = v1alpha1.RolloutSoaking
				}
			}
			return err
		},
	})
	ro := rollout()
	ro.Status.Phase = v1alpha1.RolloutSelecting
	ro.Status.Workloads = []v1alpha1.RolloutWorkload{{UID: "u1", Phase: v1alpha1.WorkloadPending}}
	if err := step(r, ro); err != nil || !strings.Contains(ro.Status.Message, "waiting for rollout other") || selected(t, r, ro) {
		t.Fatalf("%s (%s), %v", ro.Status.Phase, ro.Status.Message, err)
	}
}

// selected reports whether a rollout's candidate is the selected patch.
func selected(t *testing.T, c *Controller, ro *v1alpha1.PatchRollout) bool {
	t.Helper()
	return look(t, c, ro).entry().Selects(ro.Spec.Candidate.Digest)
}

// An early workload that starts crashing fails the rollout while later ones still wait to be restarted.
func TestRestartingRechecksHealthyWorkloads(t *testing.T) {
	r, ro := soaking(t, 2, 2, 1)
	ro.Status.Phase = v1alpha1.RolloutRestarting
	if err := step(r, ro); err != nil {
		t.Fatal(err)
	}
	if ro.Status.Phase != v1alpha1.RolloutRollingBack {
		t.Fatalf("phase %s (%s)", ro.Status.Phase, ro.Status.Message)
	}
}

// Recovery doesn't restart anything until admission applies the restored mapping, for a limited time.
func TestRecoveryWaitsForAdmission(t *testing.T) {
	r := newController(t, optedInWeb("web", "u1"), swapList(v1alpha1.SwapEntry{Source: src, Fallback: pinnedSrc}))
	r.config.MaxConcurrentRestarts = 1
	for _, tc := range []struct {
		admitted string
		since    time.Duration
		want     v1alpha1.WorkloadPhase
	}{{wantRef, 0, v1alpha1.WorkloadPending}, {pinnedSrc, 0, v1alpha1.WorkloadRestarting}, {wantRef, 2 * time.Minute, v1alpha1.WorkloadRestarting}} {
		admit(r, tc.admitted, nil)
		ro := rollout()
		ro.Spec.Candidate.Ref = wantRef
		ro.Status.Phase, ro.Status.Restored = v1alpha1.RolloutRollingBack, pinnedSrc
		ro.Status.PhaseSince = new(metav1.NewTime(ago(tc.since)))
		ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadPending}}
		if err := step(r, ro); err != nil || ro.Status.Workloads[0].Phase != tc.want {
			t.Errorf("admitted %s after %s: %s, %v", tc.admitted, tc.since, ro.Status.Workloads[0].Phase, err)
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
	w.ReadySince = new(metav1.NewTime(ago(time.Hour)))
	var d appsv1.Deployment
	if err := r.Get(ctx, client.ObjectKey{Namespace: "team", Name: "web"}, &d); err != nil {
		t.Fatal(err)
	}
	d.Spec.Template.Annotations = map[string]string{v1alpha1.AnnotationRestartedAt: w.RestartedAt}
	if err := r.Update(ctx, &d); err != nil {
		t.Fatal(err)
	}
	if failed := progress(t, r, ro, want); failed != "" {
		t.Fatal(failed)
	}
	if w.ReadySince != nil || w.RestartBaseline == nil || w.Phase != v1alpha1.WorkloadRestarting {
		t.Fatalf("not ready: %+v", w)
	}
}

// Workloads of every kind, created at any time, get the spelling they use into the SwapList of a finished rollout.
func TestSucceededRolloutKeepsAliasesCurrent(t *testing.T) {
	raw := "nginx:1.25.3@" + candidateDigest
	sts := &appsv1.StatefulSet{Name: "db", Namespace: "team"}
	sts.Spec.Template.Labels = map[string]string{v1alpha1.LabelWorkloadOptIn: v1alpha1.OptInValue}
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: "db", Image: raw}}
	ro := rollout()
	ro.Spec.Source = "index.docker.io/library/nginx@" + candidateDigest
	ro.Status.Phase = v1alpha1.RolloutSucceeded
	cand := ro.Spec.Candidate
	r := newController(t, sts, swapList(v1alpha1.SwapEntry{Source: ro.Spec.Source, Selected: &cand}))
	if err := step(r, ro); err != nil {
		t.Fatal(err)
	}
	sw := look(t, r, ro).swaps
	if _, ok := sw.Spec.Images[raw]; !ok {
		t.Fatalf("%q isn't in %v", raw, sw.Spec.Images)
	}
}

// Succeeded rollouts of replaced patches pile up and keep looking for back-out requests, so a look has to be cheap.
func TestReplacedRolloutReadsLittle(t *testing.T) {
	ro := rollout()
	ro.Status.Phase = v1alpha1.RolloutSucceeded
	r := newController(t, optedInWeb("web", "u1"), swapList(v1alpha1.SwapEntry{Source: src, Selected: &v1alpha1.PatchRef{Digest: otherDigest}}))
	var lists []string
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			lists = append(lists, fmt.Sprintf("%T", l))
			return c.List(ctx, l, opts...)
		},
	})
	if err := step(r, ro); err != nil || !slices.Equal(lists, []string{"*v1.DeploymentList"}) {
		t.Errorf("listed %v, %v", lists, err)
	}
}

// One copa.sh/fail-rollout=true backs out one patch, not also the older one that recovery restores.
func TestBackOutRequestAppliesOnce(t *testing.T) {
	ctx := context.Background()
	d := optedInWeb("web", "u1")
	d.Annotations = map[string]string{v1alpha1.AnnotationFailRollout: "true"}
	p1 := rollout()
	p1.Name, p1.Status.Phase = "p1", v1alpha1.RolloutSucceeded
	p2 := rollout()
	p2.Name, p2.Status.Phase = "p2", v1alpha1.RolloutSucceeded
	p2.Spec.Candidate.Digest = otherDigest
	newer, older := p2.Spec.Candidate, p1.Spec.Candidate
	r := newController(t, d, p1, p2, swapList(v1alpha1.SwapEntry{Source: src, Fallback: pinnedSrc, Selected: &newer, Previous: &older}))
	pass := func(ro *v1alpha1.PatchRollout) {
		t.Helper()
		if err := step(r, ro); err != nil {
			t.Fatal(err)
		}
		if err := r.Status().Update(ctx, ro); err != nil {
			t.Fatal(err)
		}
	}
	pass(p2)
	if p2.Status.Phase != v1alpha1.RolloutRollingBack || p2.Status.BackOutBy == "" || !selected(t, r, p2) {
		t.Fatalf("the request must be recorded before anything is restored: %+v", p2.Status)
	}
	pass(p2)
	if !selected(t, r, p1) {
		t.Fatal("p2 didn't restore p1")
	}
	pass(p1)
	if p1.Status.Phase != v1alpha1.RolloutSucceeded {
		t.Fatalf("p1 is %s while p2 recovers", p1.Status.Phase)
	}
	p2.Status.Phase = v1alpha1.RolloutRolledBack
	if look(t, r, p2).releaseEntry(); selected(t, r, p2) {
		t.Fatal("p2 is still selected")
	}
	pass(p2)
	pass(p1)
	if p1.Status.Phase != v1alpha1.RolloutSucceeded || p1.Status.BackOutBy != "" {
		t.Fatalf("the same request backed out p1 too: %+v", p1.Status)
	}

	for _, v := range []string{"", "true"} { // removed, then asked again
		d.Annotations[v1alpha1.AnnotationFailRollout] = v
		if err := r.Update(ctx, d); err != nil {
			t.Fatal(err)
		}
		pass(p2)
	}
	pass(p1)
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
		r := newController(t, optedInWeb("web", "u1"), webPod("p", "", "", corev1.Container{Name: "web", Image: tc.image}),
			swapList(v1alpha1.SwapEntry{Source: src, Fallback: pinnedSrc, Selected: &v1alpha1.PatchRef{Digest: candidateDigest}}))
		ro := rollout()
		ro.Status.Phase = v1alpha1.RolloutRollingBack
		ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadSuperseded}}
		look(t, r, ro).restore()
		if got := ro.Status.Workloads[0].Phase; got != tc.want {
			t.Errorf("pods on %s: %s, want %s", tc.image, got, tc.want)
		}
	}
}

// A Deployment that became unsafe to restart while it waited isn't restarted, except to recover.
func TestEligibilityCheckedAtRestart(t *testing.T) {
	for name, change := range map[string]func(*appsv1.Deployment){
		"recreate": func(d *appsv1.Deployment) { d.Spec.Strategy.Type = appsv1.RecreateDeploymentStrategyType },
		"paused":   func(d *appsv1.Deployment) { d.Spec.Paused = true },
	} {
		for phase, want := range map[v1alpha1.RolloutPhase]v1alpha1.WorkloadPhase{
			v1alpha1.RolloutRestarting: v1alpha1.WorkloadIneligible, v1alpha1.RolloutRollingBack: v1alpha1.WorkloadRestarting,
		} {
			d := optedInWeb("web", "u1")
			change(d)
			r := newController(t, d)
			r.config.MaxConcurrentRestarts = 1
			ro := rollout()
			ro.Status.Phase = phase
			ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadPending}}
			progress(t, r, ro, target{ref: wantRef})
			if got := ro.Status.Workloads[0].Phase; got != want {
				t.Errorf("%s while %s: %s, want %s", name, phase, got, want)
			}
		}
	}
}

// A deadline condition from before the restart doesn't fail the restart.
func TestDeadlineConditionOfOlderGeneration(t *testing.T) {
	d := optedInWeb("web", "u1")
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

func getWeb(t *testing.T, r *Controller, name string) *appsv1.Deployment {
	t.Helper()
	var d appsv1.Deployment
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: "team", Name: name}, &d); err != nil {
		t.Fatal(err)
	}
	return &d
}

// A controller that stops right after restoring the mapping, before saving its status, resumes the recovery.
func TestRecoveryResumesAfterLostStatus(t *testing.T) {
	r := newController(t, optedInWeb("web", "u1"), swapList(v1alpha1.SwapEntry{Source: src, Fallback: pinnedSrc, Selected: &v1alpha1.PatchRef{Digest: candidateDigest}}))
	saved := rollout()
	saved.Status.Phase = v1alpha1.RolloutRollingBack
	saved.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadHealthy}}
	for attempt := range 2 { // the first result is thrown away
		ro := saved.DeepCopy()
		if err := step(r, ro); err != nil {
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
		d := optedInWeb("web", "u1")
		ro := rollout()
		d.Annotations = map[string]string{v1alpha1.AnnotationFailRollout: ro.Name}
		r := newController(t, append(objs, d)...)
		ro.Status.Phase = v1alpha1.RolloutSelecting
		for range 2 {
			if err := step(r, ro); err != nil {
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
	r := newController(t, optedInWeb("a", "u1"), optedInWeb("b", "u2"))
	r.config.MaxConcurrentRestarts, r.config.RolloutDeadline = 2, time.Minute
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
		if failed := progress(t, r, ro, target{ref: wantRef}); failed != "" {
			t.Fatal(failed)
		}
	}
	if writes != 1 {
		t.Errorf("a was restarted %d times, want once", writes)
	}
	ro.Status.Workloads[1].RestartedAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	if failed := progress(t, r, ro, target{ref: wantRef}); !strings.Contains(failed, "restart rejected") {
		t.Errorf("failed = %q", failed)
	}
}

// A team that deploys while a pass is under way isn't mistaken for a failed patch: its new pods carry the restart too.
func TestTeamDeploysDuringPass(t *testing.T) {
	ctx := context.Background()
	c, ro := soaking(t, 2, 2, 0)
	r := look(t, c, ro)
	d := getWeb(t, c, "web")
	d.Spec.Template.Spec.Containers[0].Image = "nginx:1.27.0"
	if err := c.Update(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, webPod("new", restartT, "", corev1.Container{Name: "web", Image: "nginx:1.27.0"})); err != nil {
		t.Fatal(err)
	}
	if failed := r.tend(targetOf(ro.Spec.Candidate), v1alpha1.WorkloadHealthy); failed != "" || r.err != nil {
		t.Fatalf("%q, %v", failed, r.err)
	}
}

// A restart decided on an old read doesn't touch a Deployment the team has changed since.
func TestRestartNeedsCurrentDeployment(t *testing.T) {
	ctx := context.Background()
	r := newController(t, optedInWeb("web", "u1"))
	r.config.MaxConcurrentRestarts, r.config.RolloutDeadline = 1, time.Minute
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
		if failed := progress(t, r, ro, target{ref: wantRef}); failed != "" {
			t.Fatal(failed)
		}
	}
	r.Client = live
	if v := getWeb(t, r, "web").Spec.Template.Annotations[v1alpha1.AnnotationRestartedAt]; v != "" {
		t.Fatalf("restarted the team's new version at %s", v)
	}
}

// When the tag moved between two patches, recovery goes back to the content that ran before, not the new content.
func TestRecoveryAfterTagMoved(t *testing.T) {
	oldDigest := strings.SplitN(pinnedSrc, "@", 2)[1]
	e := &v1alpha1.SwapEntry{Source: src, SourceDigest: oldDigest, Fallback: pinnedSrc}
	e.Select(v1alpha1.PatchRef{Digest: candidateDigest}, "index.docker.io/library/nginx", otherDigest)
	if e.Target() == pinnedSrc || e.SourceDigest != otherDigest {
		t.Fatalf("selected %+v", e)
	}
	if e.GoBack(); e.Fallback != pinnedSrc || e.SourceDigest != oldDigest || e.Selected != nil {
		t.Fatalf("restored %+v, want %s", e, pinnedSrc)
	}
}

// "true" on a Deployment that moved to another image isn't about the image it used to run.
func TestBackOutNeedsCurrentUse(t *testing.T) {
	ctx := context.Background()
	d := optedInWeb("web", "u1")
	d.Spec.Template.Spec.Containers[0].Image = "nginx:1.27.0"
	r := newController(t, d)
	ro := rollout()
	ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadSuperseded}}
	for value, want := range map[string]bool{"true": false, ro.Name: true} {
		d.Annotations = map[string]string{v1alpha1.AnnotationFailRollout: value}
		if err := r.Update(ctx, d); err != nil {
			t.Fatal(err)
		}
		if who, _ := look(t, r, ro).backOutRequest(); (who != "") != want {
			t.Errorf("%q: %q", value, who)
		}
	}
}

// Desired replicas drop to zero before the status follows.
func TestScalingToZeroWithOldStatus(t *testing.T) {
	r, ro := soaking(t, 0, 2, 0)
	if failed := soakCheck(t, r, ro); failed != "" {
		t.Fatalf("%q", failed)
	}
}

// Backing out one patch after another goes back one at a time, down to the source.
func TestBackOutOneAtATime(t *testing.T) {
	ctx := context.Background()
	r := newController(t)
	admit(r, "", nil)
	digest := func(i int) string { return "sha256:" + strings.Repeat(string(rune('4'+i)), 64) }
	var ros []*v1alpha1.PatchRollout
	run := func(ro *v1alpha1.PatchRollout, phase v1alpha1.RolloutPhase) {
		t.Helper()
		ro.Status.Phase = phase
		if err := step(r, ro); err != nil {
			t.Fatal(err)
		}
		look(t, r, ro).releaseEntry()
	}
	for i := range 3 {
		ro := rollout()
		ro.Name, ro.Spec.Candidate.Digest, ro.Spec.SourceDigest = "p"+string(rune('1'+i)), digest(i), otherDigest
		run(ro, v1alpha1.RolloutSelecting)
		ros = append(ros, ro)
	}
	for i := 2; i >= 0; i-- {
		run(ros[i], v1alpha1.RolloutRollingBack)
		var sw v1alpha1.SwapList
		if err := r.Get(ctx, client.ObjectKey{Namespace: "team", Name: v1alpha1.SwapListName}, &sw); err != nil {
			t.Fatal(err)
		}
		if e := sw.Entry(src); i == 0 && e.Selected != nil || i > 0 && !e.Selects(digest(i-1)) {
			t.Fatalf("after backing out p%d: %+v", i+1, e.Selected)
		}
	}
}

// A Deployment that was deleted and created again isn't the one that soaks.
func TestSoakIgnoresRecreatedDeployment(t *testing.T) {
	r, ro := soaking(t, 2, 2, 0)
	ro.Status.Workloads[0].UID = "old"
	ro.Status.Workloads[0].RestartedAt = "2026-06-01T00:00:00Z" // later than the pods
	if failed := soakCheck(t, r, ro); failed != "" {
		t.Fatalf("%q", failed)
	}
}

// The dry run uses a workload's own pod, and looks only at the containers that ask for the source.
func TestProbePodCopiesWorkload(t *testing.T) {
	d := optedInWeb("web", "u1")
	d.Spec.Template.Annotations = map[string]string{v1alpha1.AnnotationSwapped: "web=" + src, "team": "x"}
	d.Spec.Template.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
	d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "cache", Image: "redis:7.2.3"})
	pod := look(t, newController(t, d), rollout()).probePod()
	probes := askingFor(&pod.Spec, src)
	if pod.Spec.Containers[0].Resources.Limits.Cpu().String() != "1" || pod.Annotations["team"] != "x" || pod.Annotations[v1alpha1.AnnotationSwapped] != "" {
		t.Errorf("pod = %+v", pod)
	}
	if !probes["web"] || probes["cache"] {
		t.Errorf("probes = %v", probes)
	}
}

// A StatefulSet's template mounts volumes that only its controller adds to the pods.
func TestProbePodOfStatefulSet(t *testing.T) {
	sts := &appsv1.StatefulSet{Name: "db", Namespace: "team"}
	sts.Spec.Template.Labels = map[string]string{v1alpha1.LabelWorkloadOptIn: v1alpha1.OptInValue}
	sts.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "conf"}}
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: "db", Image: "nginx:1.25.3",
		VolumeMounts: []corev1.VolumeMount{{Name: "conf"}, {Name: "data"}}, VolumeDevices: []corev1.VolumeDevice{{Name: "raw"}}}}
	pod := look(t, newController(t, sts), rollout()).probePod()
	if v := pod.Spec.Volumes; len(v) != 2 || v[1].Name != "data" || v[1].EmptyDir == nil || len(pod.Spec.Containers[0].VolumeDevices) != 0 {
		t.Errorf("volumes = %+v, devices = %+v", v, pod.Spec.Containers[0].VolumeDevices)
	}
}

// A pod that goes away takes its restarts with it. That must not hide the next restart of another pod.
func TestNewRestarts(t *testing.T) {
	r, ro := soaking(t, 2, 2, 0)
	var pod corev1.Pod
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: "team", Name: "p"}, &pod); err != nil {
		t.Fatal(err)
	}
	ro.Status.Workloads[0].RestartBaseline = nil
	for i, tc := range []struct {
		count int32
		fails bool
	}{{2, false}, {1, false}, {2, true}} {
		pod.Status.ContainerStatuses[0].RestartCount = tc.count
		if err := r.Status().Update(context.Background(), &pod); err != nil {
			t.Fatal(err)
		}
		if failed := soakCheck(t, r, ro); (failed != "") != tc.fails {
			t.Errorf("check %d with %d restarts: %q", i, tc.count, failed)
		}
	}
}

// Becoming ready shortly before the deadline leaves time for the healthy period.
func TestDeadlineIsForBecomingReady(t *testing.T) {
	ctx := context.Background()
	for ready, want := range map[bool]string{true: "", false: "deadline exceeded"} {
		r, ro := soaking(t, 2, 2, 0)
		r.config.HealthyFor = time.Hour
		w := &ro.Status.Workloads[0]
		w.Phase, w.RestartedAt = v1alpha1.WorkloadRestarting, restartT // long ago
		d := getWeb(t, r, "web")
		d.Spec.Template.Annotations = map[string]string{v1alpha1.AnnotationRestartedAt: restartT}
		d.Status.UpdatedReplicas, d.Status.Replicas = 2, 2
		status := d.Status
		if err := r.Update(ctx, d); err != nil {
			t.Fatal(err)
		}
		d.Status = status
		if err := r.Status().Update(ctx, d); err != nil {
			t.Fatal(err)
		}
		if ready {
			w.ReadySince = new(metav1.Now())
		}
		failed := progress(t, r, ro, target{ref: wantRef, digests: []string{candidateDigest}})
		if want == "" && failed != "" || !strings.Contains(failed, want) {
			t.Errorf("ready %v: %q", ready, failed)
		}
	}
}

// Pods that aren't listed for a moment are neither a failure nor healthy, and don't reset the restart count.
func TestNoPodsSeenIsNotAFailure(t *testing.T) {
	ctx := context.Background()
	r, ro := soaking(t, 2, 2, 0)
	w := &ro.Status.Workloads[0]
	w.RestartBaseline = new(int32(3))
	if err := r.Delete(ctx, &corev1.Pod{Name: "p", Namespace: "team"}); err != nil {
		t.Fatal(err)
	}
	if err := step(r, ro); err != nil {
		t.Fatal(err)
	}
	if ro.Status.Phase != v1alpha1.RolloutSoaking || w.UnavailableSince == nil || *w.RestartBaseline != 3 {
		t.Fatalf("soak: %s, unavailable since %v, baseline %d", ro.Status.Phase, w.UnavailableSince, *w.RestartBaseline)
	}
	w.UnavailableSince = new(metav1.NewTime(ago(time.Hour)))
	if failed := soakCheck(t, r, ro); failed == "" {
		t.Fatalf("never seen: %q", failed)
	}
}

// A rollout that waits for approval ends when its tag moves, but not when the tag can't be resolved for a while.
func TestWaitingRolloutEndsWhenTagMoves(t *testing.T) {
	source := func(name, digest string, refs ...string) *v1alpha1.SourceImage {
		return &v1alpha1.SourceImage{Name: name, Spec: v1alpha1.SourceImageSpec{Digest: digest},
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
		r := newController(t, tc.sources...)
		ro := rollout()
		ro.Spec.SourceDigest = candidateDigest
		ro.Status.Phase = v1alpha1.RolloutAwaitingApproval // the test namespace approves automatically
		if err := step(r, ro); err != nil || ro.Status.Phase != tc.want {
			t.Errorf("%s: %s (%s), %v", name, ro.Status.Phase, ro.Status.Message, err)
		}
		ro.Status.Phase = v1alpha1.RolloutSelecting
		admit(r, "", nil)
		if err := step(r, ro); err != nil || (ro.Status.Phase == v1alpha1.RolloutSuperseded) != (tc.want == v1alpha1.RolloutSuperseded) {
			t.Errorf("%s: before selection: %s, %v", name, ro.Status.Phase, err)
		}
	}
}

// A Deployment created while admission still handed out the failed candidate is recovered too.
func TestRecoveryFindsNewDeployments(t *testing.T) {
	onCandidate := webPod("late-1", "", "", corev1.Container{Name: "web", Image: wantRef})
	onCandidate.Labels = map[string]string{"app": "late"}
	restored := webPod("fine-1", "", "", corev1.Container{Name: "web", Image: pinnedSrc})
	restored.Labels = map[string]string{"app": "fine"}
	r := newController(t, optedInWeb("web", "u1"), optedInWeb("late", "u2"), optedInWeb("fine", "u3"), onCandidate, restored)
	ro := rollout()
	ro.Status.Phase = v1alpha1.RolloutRollingBack
	ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "web", UID: "u1", Phase: v1alpha1.WorkloadHealthy}}
	look(t, r, ro).discoverOnCandidate()
	if ws := ro.Status.Workloads; len(ws) != 2 || ws[1].Name != "late" || ws[1].Phase != v1alpha1.WorkloadPending {
		t.Fatalf("workloads = %+v", ws)
	}
}
