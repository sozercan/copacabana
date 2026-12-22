package controller

import (
	"context"
	"testing"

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
