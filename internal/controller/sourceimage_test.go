package controller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/imageref"
)

// A patch that already succeeded is rolled out again only when its reference moved to other content and came back.
func TestEnsureRolloutsWhenTagReturns(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		phase        v1alpha1.RolloutPhase
		sourceDigest string // of the entry now
		want         int
	}{
		"tag came back":             {v1alpha1.RolloutSucceeded, otherDigest, 2},
		"never selected before":     {v1alpha1.RolloutSuperseded, otherDigest, 2},
		"failed here before":        {v1alpha1.RolloutRolledBack, otherDigest, 1},
		"newer patch of the source": {v1alpha1.RolloutSucceeded, catalogSourceDigest, 1},
	} {
		old := rollout()
		old.Labels = map[string]string{LabelSource: imageref.ObjectName(src)}
		old.Status.Phase = tc.phase
		rr := newRolloutReconciler(t, old, swapList(v1alpha1.SwapEntry{Source: src, SourceDigest: tc.sourceDigest, Selected: &v1alpha1.PatchRef{Digest: otherDigest}}))
		r := &SourceImageReconciler{Client: rr.Client, Config: &Config{}, Recorder: events.NewFakeRecorder(10)}
		si := &v1alpha1.SourceImage{Spec: v1alpha1.SourceImageSpec{Repository: "index.docker.io/library/nginx", Digest: catalogSourceDigest}}
		si.Status.References = []string{src}
		si.Status.UsedBy = []v1alpha1.WorkloadRef{{Namespace: "team", Name: "web", Reference: "nginx:1.25.3"}}
		si.Status.Current = &v1alpha1.PatchRef{Digest: candidateDigest}
		for range 2 { // the second pass must not add another
			if err := r.ensureRollouts(ctx, si); err != nil {
				t.Fatal(err)
			}
		}
		var ros v1alpha1.PatchRolloutList
		if err := r.List(ctx, &ros, client.InNamespace("team")); err != nil {
			t.Fatal(err)
		}
		if len(ros.Items) != tc.want {
			t.Errorf("%s: %d rollouts, want %d", name, len(ros.Items), tc.want)
		}
	}
}

func TestOlderThan(t *testing.T) {
	ref := func(tag string, rev int) v1alpha1.PatchRef { return v1alpha1.PatchRef{Tag: tag, Revision: rev} }
	selected := ref("1.25.3-alpine-2", 2)
	for _, tc := range []struct {
		cur  v1alpha1.PatchRef
		want bool
	}{{ref("1.25.3-alpine-1", 1), true}, {ref("1.25.3-alpine-3", 3), false}, {ref("sha256-abc-1", 1), false}} {
		if got := olderThan(tc.cur, &selected); got != tc.want {
			t.Errorf("%s vs %s: %v", tc.cur.Tag, selected.Tag, got)
		}
	}
	if olderThan(selected, nil) {
		t.Error("nothing selected")
	}
}

// Clearing the rebuild annotation must not undo status changes that aren't saved yet.
func TestRebuildKeepsUnsavedStatus(t *testing.T) {
	si := &v1alpha1.SourceImage{ObjectMeta: metav1.ObjectMeta{Name: "nginx", Annotations: map[string]string{AnnotationRebuild: "force"}}}
	r := &SourceImageReconciler{Client: newRolloutReconciler(t, si.DeepCopy()).Client, Config: &Config{MaxConcurrentBuilds: 1}, Recorder: events.NewFakeRecorder(10)}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(si), si); err != nil {
		t.Fatal(err)
	}
	si.Status.References = []string{src}
	si.Status.Current = &v1alpha1.PatchRef{Digest: candidateDigest}
	if _, err := r.schedule(context.Background(), si, si.Status.Current); err != nil {
		t.Fatal(err)
	}
	if si.Status.Current == nil || si.Annotations[AnnotationRebuild] != "" {
		t.Fatalf("current %v, annotations %v", si.Status.Current, si.Annotations)
	}
	var saved v1alpha1.SourceImage
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(si), &saved); err != nil || saved.Annotations[AnnotationRebuild] != "" {
		t.Fatalf("saved annotations %v, %v", saved.Annotations, err)
	}
}

// A reference that moved to content with nothing to fix isn't kept on a patch of its old content.
func TestReleaseMoved(t *testing.T) {
	ctx := context.Background()
	other := "index.docker.io/library/redis:7.2.3"
	for name, tc := range map[string]struct {
		digest, rollout string
		want            int
	}{"moved": {otherDigest, "", 1}, "same content": {catalogSourceDigest, "", 2}, "being changed": {otherDigest, "ro", 2}} {
		sw := swapList(
			v1alpha1.SwapEntry{Source: src, Aliases: []string{"nginx:1.25.3"}, SourceDigest: tc.digest, Rollout: tc.rollout, Selected: &v1alpha1.PatchRef{Ref: wantRef}},
			v1alpha1.SwapEntry{Source: other, Aliases: []string{"redis:7.2.3"}, SourceDigest: otherDigest, Selected: &v1alpha1.PatchRef{Ref: otherRef}})
		sw.RebuildImages()
		r := &SourceImageReconciler{Client: newRolloutReconciler(t, sw).Client, Config: &Config{}, Recorder: events.NewFakeRecorder(10)}
		si := &v1alpha1.SourceImage{Spec: v1alpha1.SourceImageSpec{Digest: catalogSourceDigest}}
		si.Status.References = []string{src}
		si.Status.UsedBy = []v1alpha1.WorkloadRef{{Namespace: "team"}, {Namespace: "team"}, {Namespace: "no-swaplist"}}
		if err := r.releaseMoved(ctx, si); err != nil {
			t.Fatal(err)
		}
		var got v1alpha1.SwapList
		if err := r.Get(ctx, client.ObjectKeyFromObject(sw), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Spec.Entries) != tc.want || len(got.Spec.Images) != tc.want || got.Spec.Images["redis:7.2.3"] != otherRef {
			t.Errorf("%s: entries %d, images %v", name, len(got.Spec.Entries), got.Spec.Images)
		}
	}
}

// Only a scan of the source itself shows that it's clean, not one of a patch, or an older one.
func TestSourceIsClean(t *testing.T) {
	zero, some := 0, 3
	build := func(name string, minute int, phase v1alpha1.BuildPhase, p v1alpha1.PlatformBuild) *v1alpha1.PatchBuild {
		return &v1alpha1.PatchBuild{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "copa-builder", Labels: map[string]string{v1alpha1.LabelSourceImage: "nginx"},
				CreationTimestamp: metav1.Date(2026, 1, 1, 0, minute, 0, 0, time.UTC)},
			Status: v1alpha1.PatchBuildStatus{Phase: phase, Platforms: []v1alpha1.PlatformBuild{p}},
		}
	}
	clean := build("a", 1, v1alpha1.BuildNothingToFix, v1alpha1.PlatformBuild{Fixable: &zero})
	for name, tc := range map[string]struct {
		builds []client.Object
		want   bool
	}{
		"none":              {nil, false},
		"source scanned":    {[]client.Object{clean}, true},
		"patch rescanned":   {[]client.Object{clean, build("b", 2, v1alpha1.BuildNothingToFix, v1alpha1.PlatformBuild{BaselineFixable: &zero})}, false},
		"newer has fixes":   {[]client.Object{clean, build("b", 2, v1alpha1.BuildFailed, v1alpha1.PlatformBuild{Fixable: &some})}, false},
		"clean one is last": {[]client.Object{clean, build("b", 0, v1alpha1.BuildFailed, v1alpha1.PlatformBuild{Fixable: &some})}, true},
	} {
		r := &SourceImageReconciler{Client: newRolloutReconciler(t, tc.builds...).Client, Config: &Config{BuilderNamespace: "copa-builder"}}
		si := &v1alpha1.SourceImage{ObjectMeta: metav1.ObjectMeta{Name: "nginx"}}
		if got, err := r.sourceIsClean(context.Background(), si); err != nil || got != tc.want {
			t.Errorf("%s: %v, %v; want %v", name, got, err, tc.want)
		}
	}
}
