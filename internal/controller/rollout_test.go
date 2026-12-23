package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/imageref"
)

const candidateDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

// team is the namespace every test rollout is in: opted in, with automatic approval.
func team() *corev1.Namespace {
	return &corev1.Namespace{Name: "team", Labels: map[string]string{
		v1alpha1.LabelNamespaceOptIn: v1alpha1.OptInValue, v1alpha1.LabelApproval: "automatic",
	}}
}

func optedInWeb(name, uid string) *appsv1.Deployment {
	zero, one := intstr.FromInt32(0), intstr.FromInt32(1)
	d := deployment(zero, one, true)
	d.Name, d.Namespace, d.UID = name, "team", types.UID(uid)
	d.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}}
	d.Spec.Template.Labels = map[string]string{"app": name, v1alpha1.LabelWorkloadOptIn: v1alpha1.OptInValue}
	return d
}

func rollout() *v1alpha1.PatchRollout {
	return &v1alpha1.PatchRollout{
		Name: "ro", Namespace: "team",
		Spec: v1alpha1.PatchRolloutSpec{Source: src, Candidate: v1alpha1.PatchRef{Digest: candidateDigest}},
	}
}

// Deployments created after the rollout started are added on later passes; tracked ones keep their state.
func TestDiscoverMergesNewDeployments(t *testing.T) {
	ctx := context.Background()
	first := optedInWeb("first", "u1")
	r := newController(t, first)
	ro := rollout()
	look(t, r, ro).discover()
	if len(ro.Status.Workloads) != 1 {
		t.Fatalf("want 1 workload, got %+v", ro.Status.Workloads)
	}
	ro.Status.Workloads[0].Phase = v1alpha1.WorkloadHealthy

	notOptedIn := optedInWeb("other", "u3")
	delete(notOptedIn.Spec.Template.Labels, v1alpha1.LabelWorkloadOptIn)
	for _, d := range []*appsv1.Deployment{optedInWeb("late", "u2"), notOptedIn} {
		if err := r.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	look(t, r, ro).discover()
	got := map[string]v1alpha1.WorkloadPhase{}
	for _, w := range ro.Status.Workloads {
		got[w.Name] = w.Phase
	}
	want := map[string]v1alpha1.WorkloadPhase{"first": v1alpha1.WorkloadHealthy, "late": v1alpha1.WorkloadPending}
	if len(got) != len(want) || got["first"] != want["first"] || got["late"] != want["late"] {
		t.Fatalf("workloads = %v, want %v", got, want)
	}
}

// An opted-in Deployment the rollout never tracked can still back the patch out.
func TestFailRequestedByUntrackedDeployment(t *testing.T) {
	ctx := context.Background()
	tracked, late := optedInWeb("tracked", "u1"), optedInWeb("late", "u2")
	r := newController(t, tracked, late)
	ro := rollout()
	ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "tracked", UID: "u1", Phase: v1alpha1.WorkloadHealthy}}

	if who, _ := look(t, r, ro).backOutRequest(); who != "" {
		t.Fatalf("no annotation: got %q", who)
	}
	late.Annotations = map[string]string{v1alpha1.AnnotationFailRollout: "some-other-rollout"}
	if err := r.Update(ctx, late); err != nil {
		t.Fatal(err)
	}
	if who, _ := look(t, r, ro).backOutRequest(); who != "" {
		t.Fatalf("annotation for another rollout should be ignored, got %q", who)
	}
	late.Annotations[v1alpha1.AnnotationFailRollout] = "true"
	if err := r.Update(ctx, late); err != nil {
		t.Fatal(err)
	}
	if who, named := look(t, r, ro).backOutRequest(); who != "deployment/late" || named {
		t.Fatalf("got %q, named %v; want deployment/late, not named", who, named)
	}
}

// Recovery restarts a Deployment that was never restarted only if admission gave its pods the candidate.
func TestRanCandidate(t *testing.T) {
	pod := &corev1.Pod{
		Name: "web-1", Namespace: "team", Labels: map[string]string{"app": "web"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "reg/patched/nginx@" + candidateDigest}}},
	}
	r := newController(t, optedInWeb("web", "u1"), pod)
	other := rollout()
	other.Spec.Candidate.Digest = "sha256:2222"
	for _, tc := range []struct {
		ro   *v1alpha1.PatchRollout
		uid  string
		want bool
	}{{rollout(), "u1", true}, {other, "u1", false}, {rollout(), "missing", false}} {
		p := look(t, r, tc.ro)
		if got := p.ranCandidate(&v1alpha1.RolloutWorkload{Name: "web", UID: tc.uid}); p.err != nil || got != tc.want {
			t.Errorf("%s in %s: %v, %v", tc.ro.Spec.Candidate.Digest, tc.uid, got, p.err)
		}
	}
}

// Admission matches exact strings, so the spelling a Deployment uses (here tag@digest) must be an alias.
func TestAliasesIncludeWorkloadSpellings(t *testing.T) {
	d := optedInWeb("web", "u1")
	raw := "nginx:1.25.4-alpine@" + candidateDigest
	d.Spec.Template.Spec.Containers[0].Image = raw
	ro := rollout()
	ro.Spec.Source = imageref.Canonical(raw)
	got := look(t, newController(t, d), ro).aliases()
	if !slices.Contains(got, raw) || !slices.Contains(got, "nginx@"+candidateDigest) {
		t.Fatalf("aliases %v must include %q and the short digest form", got, raw)
	}
}

// Scaling changes the generation but not the template, so it isn't a team deploy. A template change is.
func TestTeamDeployedIgnoresScaling(t *testing.T) {
	d := optedInWeb("web", "u1")
	d.Generation = 3
	w := &v1alpha1.RolloutWorkload{Generation: 3, TemplateHash: templateHash(d)}
	d.Generation, d.Spec.Replicas = 4, ptr.To[int32](5)
	if teamDeployed(d, w) {
		t.Fatal("scaling counted as a team deploy")
	}
	d.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "X", Value: "1"}}
	if !teamDeployed(d, w) {
		t.Fatal("template change not detected")
	}
}

// Another rollout restarting the Deployment, or kubectl rollout restart, doesn't change what the pods run.
func TestTeamDeployedIgnoresRestarts(t *testing.T) {
	d := optedInWeb("web", "u1")
	w := &v1alpha1.RolloutWorkload{TemplateHash: templateHash(d)}
	d.Spec.Template.Annotations = map[string]string{v1alpha1.AnnotationRestartedAt: "2026-01-01T00:00:00Z"}
	if teamDeployed(d, w) {
		t.Fatal("restart counted as a team deploy")
	}
	d.Spec.Template.Annotations["team"] = "x"
	if !teamDeployed(d, w) {
		t.Fatal("other annotation change not detected")
	}
}

// Parallel reconciles must not start more restarts than the limit, even if the cache doesn't show any of them yet.
func TestRestartLimit(t *testing.T) {
	ctx := context.Background()
	var objs []client.Object
	for i := range 10 {
		name := fmt.Sprintf("web%d", i)
		ro := rollout()
		ro.Name, ro.Spec.Source = name, "index.docker.io/library/"+name+":1.0.0"
		ro.Status.Phase = v1alpha1.RolloutRestarting
		d := optedInWeb(name, name)
		d.Spec.Template.Spec.Containers[0].Image = ro.Spec.Source
		objs = append(objs, ro, d)
	}
	c := newController(t, objs...)
	c.config.MaxConcurrentRestarts = 2
	c.Client = interceptor.NewClient(c.Client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			if _, ok := l.(*v1alpha1.PatchRolloutList); ok {
				return nil
			}
			return c.List(ctx, l, opts...)
		},
	})
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			if _, err := reconcileStatus(c, (*pass).stepRollout)(ctx, request("team", fmt.Sprintf("web%d", i))); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	restarting := 0
	for _, ro := range list[v1alpha1.PatchRolloutList](newPass(c), c.live).Items {
		if slices.ContainsFunc(ro.Status.Workloads, func(w v1alpha1.RolloutWorkload) bool { return w.Phase == v1alpha1.WorkloadRestarting }) {
			restarting++
		}
	}
	if restarting != 2 {
		t.Fatalf("%d workloads restarting, want 2", restarting)
	}
}

// Whatever a status message quotes, it can't make the PatchRollout too large to save.
func TestStatusMessagesAreBounded(t *testing.T) {
	d := optedInWeb("web", "u1")
	d.Name = "web-" + strings.Repeat("x", 5000)
	d.Annotations = map[string]string{v1alpha1.AnnotationFailRollout: "true"}
	c := newController(t, d)
	ro := rollout()
	ro.Status.Phase = v1alpha1.RolloutAwaitingApproval
	ro.Status.Workloads = []v1alpha1.RolloutWorkload{{Name: "other", UID: "u2", Phase: v1alpha1.WorkloadFailed, Message: strings.Repeat("y", 5000)}}
	p := newPass(c)
	if p.stepRollout(ro); p.err != nil || !strings.HasPrefix(ro.Status.Message, "on hold") {
		t.Fatalf("%s, %v", ro.Status.Message, p.err)
	}
	if len(ro.Status.Message) > 700 || len(ro.Status.Workloads[0].Message) > 700 {
		t.Errorf("messages of %d and %d bytes", len(ro.Status.Message), len(ro.Status.Workloads[0].Message))
	}
}
