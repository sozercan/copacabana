package controller

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/imageref"
	"github.com/sozercan/copacabana/internal/registry"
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
		old.Labels = map[string]string{labelSource: imageref.ObjectName(src)}
		old.Status.Phase = tc.phase
		r := newController(t, old, swapList(v1alpha1.SwapEntry{Source: src, SourceDigest: tc.sourceDigest, Selected: &v1alpha1.PatchRef{Digest: otherDigest}}))
		si := &v1alpha1.SourceImage{Spec: v1alpha1.SourceImageSpec{Repository: "index.docker.io/library/nginx", Digest: catalogSourceDigest}}
		si.Status.References = []string{src}
		si.Status.UsedBy = []v1alpha1.WorkloadRef{{Namespace: "team", Name: "web", Reference: "nginx:1.25.3"}}
		si.Status.Current = &v1alpha1.PatchRef{Digest: candidateDigest}
		for range 2 { // the second pass must not add another
			p := newPass(r)
			if p.offer(si, si.Status.Current); p.err != nil {
				t.Fatal(p.err)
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
		if got := olderThan(&tc.cur, &selected); got != tc.want {
			t.Errorf("%s vs %s: %v", tc.cur.Tag, selected.Tag, got)
		}
	}
	if olderThan(&selected, nil) {
		t.Error("nothing selected")
	}
}

// Every write to a SourceImage has its patches verified again, and any Deployment in the cluster triggers an inventory
// pass. So a pass that finds nothing new must not write.
func TestInventoryWritesOnlyChanges(t *testing.T) {
	ctx := context.Background()
	f := newCatalogFixture(t)
	host, _, _ := strings.Cut(f.repo, "/")
	image, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	web := optedInWeb("web", "u1")
	for i, tag := range []string{":1.25.3", ":1.25.4"} { // two references with the same content
		if err := f.reg.Push(ctx, host+"/nginx"+tag, image); err != nil {
			t.Fatal(err)
		}
		web.Spec.Template.Spec.Containers = append(web.Spec.Template.Spec.Containers[:i], corev1.Container{Name: "c" + tag[1:], Image: host + "/nginx" + tag})
	}
	c := newController(t, web)
	c.registry, c.config.ResolveInterval = f.reg, time.Hour
	c.resolved.ttl, c.public.ttl = time.Hour, time.Hour
	inventory := func() v1alpha1.SourceImage {
		t.Helper()
		if _, err := c.reconcileInventory(ctx, reconcile.Request{}); err != nil {
			t.Fatal(err)
		}
		found := list[v1alpha1.SourceImageList](newPass(c), c).Items
		if len(found) != 1 {
			t.Fatalf("%d SourceImages, want 1", len(found))
		}
		return found[0]
	}
	first := inventory()
	if first.Status.LastResolved == nil || len(first.Status.References) != 2 {
		t.Fatalf("status %+v", first.Status)
	}
	for key, r := range c.resolved.entries { // as if it was a while ago
		r.value.At = r.value.At.Add(-time.Minute)
		c.resolved.entries[key] = r
	}
	first = inventory()
	for range 5 { // map order must not matter
		if again := inventory(); again.ResourceVersion != first.ResourceVersion {
			t.Fatalf("written again without a change: %+v, was %+v", again.Status, first.Status)
		}
	}
	clear(c.resolved.entries)
	if again := inventory(); !first.Status.LastResolved.Before(again.Status.LastResolved) {
		t.Errorf("resolved again, but lastResolved is still %v", again.Status.LastResolved)
	}
}

// Clearing the rebuild annotation must not undo status changes that aren't saved yet.
func TestRebuildKeepsUnsavedStatus(t *testing.T) {
	si := &v1alpha1.SourceImage{Name: "nginx", Annotations: map[string]string{annotationRebuild: "force"}}
	r := newController(t, si.DeepCopy())
	r.config.MaxConcurrentBuilds = 1
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(si), si); err != nil {
		t.Fatal(err)
	}
	si.Status.References = []string{src}
	si.Status.Current = &v1alpha1.PatchRef{Digest: candidateDigest}
	p := newPass(r)
	if p.schedule(si, si.Status.Current); p.err != nil {
		t.Fatal(p.err)
	}
	if si.Status.Current == nil || si.Annotations[annotationRebuild] != "" {
		t.Fatalf("current %v, annotations %v", si.Status.Current, si.Annotations)
	}
	var saved v1alpha1.SourceImage
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(si), &saved); err != nil || saved.Annotations[annotationRebuild] != "" {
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
		r := newController(t, sw)
		si := &v1alpha1.SourceImage{Spec: v1alpha1.SourceImageSpec{Digest: catalogSourceDigest}}
		si.Status.References = []string{src}
		si.Status.UsedBy = []v1alpha1.WorkloadRef{{Namespace: "team"}, {Namespace: "team"}, {Namespace: "no-swaplist"}}
		p := newPass(r)
		if p.offer(si, nil); p.err != nil {
			t.Fatal(p.err)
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
			Name: name, Namespace: "copa-builder", Labels: map[string]string{v1alpha1.LabelSourceImage: "nginx"},
			CreationTimestamp: metav1.Date(2026, 1, 1, 0, minute, 0, 0, time.UTC),
			Status:            v1alpha1.PatchBuildStatus{Phase: phase, Platforms: []v1alpha1.PlatformBuild{p}},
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
		p := newPass(newController(t, tc.builds...))
		if got := isClean(p.buildsOf(p.Client, "nginx")); p.err != nil || got != tc.want {
			t.Errorf("%s: %v, %v; want %v", name, got, p.err, tc.want)
		}
	}
}

// A patch without an image for a platform the cluster now needs isn't offered anymore, with or without a trusted key.
func TestIncompletePatchIsDropped(t *testing.T) {
	c := newController(t)
	c.config.PublicKey = nil
	si := &v1alpha1.SourceImage{Spec: v1alpha1.SourceImageSpec{Platforms: []v1alpha1.PlatformDigest{{Platform: "linux/amd64"}, {Platform: "linux/arm64"}}}}
	si.Status.References = []string{src}
	for _, tc := range []struct {
		covers []v1alpha1.PlatformPatch
		kept   bool
	}{{[]v1alpha1.PlatformPatch{{Platform: "linux/amd64"}, {Platform: "linux/arm64"}}, true}, {[]v1alpha1.PlatformPatch{{Platform: "linux/amd64"}}, false}} {
		si.Status.Current = &v1alpha1.PatchRef{Digest: candidateDigest, Platforms: tc.covers}
		if patch, err := newPass(c).currentPatch(si); patch != nil || err != nil || (si.Status.Current != nil) != tc.kept {
			t.Errorf("covers %v: current %v, %v", tc.covers, si.Status.Current, err)
		}
	}
}

// Images are looked up at the same time, and one that can't be read doesn't affect the others.
func TestInventoryLooksUpInParallel(t *testing.T) {
	const images = maxLookups
	var waiting atomic.Int32
	all := make(chan struct{})
	store := ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0)))
	var measuring atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if measuring.Load() && strings.HasSuffix(r.URL.Path, "/manifests/1.0.0") {
			if waiting.Add(1) == images {
				close(all)
			}
			select {
			case <-all:
			case <-time.After(10 * time.Second):
				t.Error("lookups wait for each other")
			}
		}
		store.ServeHTTP(w, r)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	reg := registry.New(host)
	var objs []client.Object
	for i := range images {
		image := fmt.Sprintf("%s/app%d:1.0.0", host, i)
		if i > 0 { // the first one doesn't exist
			content, err := random.Image(64, 1)
			if err != nil {
				t.Fatal(err)
			}
			if err := reg.Push(t.Context(), image, content); err != nil {
				t.Fatal(err)
			}
		}
		d := optedInWeb(fmt.Sprintf("web%d", i), fmt.Sprintf("u%d", i))
		d.Spec.Template.Spec.Containers[0].Image = image
		objs = append(objs, d)
	}
	c := newController(t, objs...)
	c.registry = reg
	measuring.Store(true)
	if _, err := c.reconcileInventory(t.Context(), reconcile.Request{}); err != nil {
		t.Fatal(err)
	}
	if got := len(list[v1alpha1.SourceImageList](newPass(c), c).Items); got != images-1 {
		t.Errorf("%d SourceImages, want %d", got, images-1)
	}
}
