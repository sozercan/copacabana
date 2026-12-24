package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/sozercan/copacabana/api/v1alpha1"
)

const src = "index.docker.io/library/nginx:1.25.3"

func deployment(mu, ms intstr.IntOrString, probe bool) *appsv1.Deployment {
	c := corev1.Container{Name: "web", Image: "nginx:1.25.3"}
	if probe {
		c.ReadinessProbe = &corev1.Probe{}
	}
	return &appsv1.Deployment{Spec: appsv1.DeploymentSpec{
		Replicas: ptr.To[int32](2),
		Strategy: appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDeployment{MaxUnavailable: &mu, MaxSurge: &ms}},
		Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{c}}},
	}}
}

// What isn't looked up anymore is forgotten, but not the last value of something that can't be looked up right now.
func TestMemoForgets(t *testing.T) {
	m := newMemo[int](time.Hour, time.Minute)
	expired := func(d time.Duration) remembered[int] { return remembered[int]{value: 7, expires: ago(d)} }
	m.entries = map[string]remembered[int]{"gone": expired(2 * time.Hour), "failing": expired(time.Minute)}
	down := errors.New("registry is down")
	if v, err := m.get(t.Context(), "failing", func(context.Context) (int, error) { return 0, down }); v != 7 || !errors.Is(err, down) {
		t.Errorf("failing: %d, %v", v, err)
	}
	if _, kept := m.entries["gone"]; kept || len(m.entries) != 1 {
		t.Errorf("entries %v", m.entries)
	}
}

func TestEligibility(t *testing.T) {
	zero, one := intstr.FromInt32(0), intstr.FromInt32(1)
	if r := unsafeStrategy(deployment(zero, one, true), src); r != "" {
		t.Errorf("safe deployment rejected: %s", r)
	}
	if r := unsafeStrategy(deployment(one, one, true), src); r == "" {
		t.Error("maxUnavailable 1 accepted")
	}
	if r := unsafeStrategy(deployment(zero, zero, true), src); r == "" {
		t.Error("maxSurge 0 accepted")
	}
	if r := unsafeStrategy(deployment(zero, one, false), src); r == "" {
		t.Error("missing readiness probe accepted")
	}
	d := deployment(zero, one, true)
	d.Spec.Strategy = appsv1.DeploymentStrategy{} // defaults: 25%/25% of 2 -> maxUnavailable rounds down to 0, surge up to 1
	if r := unsafeStrategy(d, src); r != "" {
		t.Errorf("default strategy with 2 replicas rejected: %s", r)
	}
}

func TestUses(t *testing.T) {
	spec := &corev1.PodSpec{Containers: []corev1.Container{{Image: "docker.io/library/nginx:1.25.3"}}}
	if !uses(spec, src) {
		t.Error("alias not matched")
	}
	if uses(spec, "index.docker.io/library/nginx:1.25.4") {
		t.Error("different tag matched")
	}
}

func TestSwapListRebuild(t *testing.T) {
	sw := &v1alpha1.SwapList{Spec: v1alpha1.SwapListSpec{Entries: []v1alpha1.SwapEntry{
		{Source: src, Aliases: []string{"nginx:1.25.3", src}, Fallback: "index.docker.io/library/nginx@sha256:aa",
			Selected: &v1alpha1.PatchRef{Ref: "reg/patched/nginx@sha256:bb"}},
		{Source: "x", Aliases: []string{"x:1"}, Fallback: "x@sha256:cc"},
	}}}
	sw.RebuildImages()
	if sw.Spec.Images["nginx:1.25.3"] != "reg/patched/nginx@sha256:bb" || sw.Spec.Images[src] != "reg/patched/nginx@sha256:bb" {
		t.Errorf("selected not applied: %v", sw.Spec.Images)
	}
	if sw.Spec.Images["x:1"] != "x@sha256:cc" {
		t.Errorf("fallback not applied: %v", sw.Spec.Images)
	}
}

func TestRepoKeyAndBaseline(t *testing.T) {
	if got := repoKey("index.docker.io/library/nginx"); got != "docker.io/library/nginx" {
		t.Errorf("RepoKey = %s", got)
	}
	if got := repoKey("kind-registry:5000/library/nginx"); got != "kind-registry-5000/library/nginx" {
		t.Errorf("RepoKey = %s", got)
	}
	for found, want := range map[int]v1alpha1.BuildPhase{2: v1alpha1.BuildNothingToFix, 3: v1alpha1.BuildScanningSource} {
		pb := &v1alpha1.PatchBuild{
			Spec: v1alpha1.PatchBuildSpec{Baseline: &v1alpha1.PatchRef{Platforms: []v1alpha1.PlatformPatch{{Platform: "linux/amd64", RemainingFixable: 2}}}},
			Status: v1alpha1.PatchBuildStatus{Phase: v1alpha1.BuildScanningBaseline,
				Platforms: []v1alpha1.PlatformBuild{{Platform: "linux/amd64", BaselineFixable: &found}}},
		}
		if newPass(newController(t)).nextPhase(pb); pb.Status.Phase != want {
			t.Errorf("%d fixable, 2 when verified: %s, want %s", found, pb.Status.Phase, want)
		}
	}
	// A platform the current patch doesn't cover needs a build.
	pb := &v1alpha1.PatchBuild{Spec: v1alpha1.PatchBuildSpec{Baseline: &v1alpha1.PatchRef{}}}
	pb.Status.Phase, pb.Status.Platforms = v1alpha1.BuildScanningBaseline, []v1alpha1.PlatformBuild{{Platform: "linux/arm64"}}
	if newPass(newController(t)).nextPhase(pb); pb.Status.Phase != v1alpha1.BuildScanningSource {
		t.Errorf("uncovered platform: %s", pb.Status.Phase)
	}
}
