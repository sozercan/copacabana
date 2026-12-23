package controller

import (
	"testing"
	"time"

	"github.com/sozercan/copacabana/api/v1alpha1"
)

// Failed builds are retried soon, then less and less often, and never less often than successful ones.
func TestRetryAfter(t *testing.T) {
	builds := func(phases ...v1alpha1.BuildPhase) (out []v1alpha1.PatchBuild) {
		for _, p := range phases {
			out = append(out, v1alpha1.PatchBuild{Status: v1alpha1.PatchBuildStatus{Phase: p}})
		}
		return out
	}
	f, ok := v1alpha1.BuildFailed, v1alpha1.BuildPromoted
	for _, tc := range []struct {
		builds []v1alpha1.PatchBuild
		want   time.Duration
	}{
		{builds(ok, f), 24 * time.Hour},
		{builds(f), 10 * time.Minute},
		{builds(f, f, f), 40 * time.Minute},
		{builds(f, f, ok, f, f), 20 * time.Minute},
		{builds(f, f, f, f, f, f, f, f, f, f, f, f), 24 * time.Hour},
	} {
		if got := retryAfter(tc.builds, 24*time.Hour); got != tc.want {
			t.Errorf("%d builds: %s, want %s", len(tc.builds), got, tc.want)
		}
	}
}
