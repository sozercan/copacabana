package controller

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/worker"
)

// A Job can show up as complete before its pod does. That isn't an unreadable result.
func TestRunJobWaitsForPod(t *testing.T) {
	job := func(age time.Duration) *batchv1.Job {
		return &batchv1.Job{Name: "scan", Namespace: "copa-builder", Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Now().Add(-age)),
		}}}}
	}
	pod := &corev1.Pod{Name: "scan-1", Namespace: "copa-builder", Labels: map[string]string{"batch.kubernetes.io/job-name": "scan"}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "worker", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: "{}"}}}}

	if got := newPass(newController(t, job(0))).runJob(job(0)); got != (jobRunning{"reading the result of Job scan"}) {
		t.Errorf("without its pod: %#v", got)
	}
	if got := newPass(newController(t, job(0), pod)).runJob(job(0)); got != (jobSucceeded{"{}"}) {
		t.Errorf("with its pod: %#v", got)
	}
	if got := newPass(newController(t, job(time.Hour))).runJob(job(time.Hour)); got != (jobSucceeded{}) {
		t.Errorf("pod gone for good: %#v", got)
	}
}

// Report-only mode deletes unfinished build and verify Jobs, and waits for them before calling the build stopped.
func TestReportOnlyStopsUnfinishedBuilds(t *testing.T) {
	for _, tc := range []struct {
		phase    v1alpha1.BuildPhase
		finished bool
	}{{v1alpha1.BuildBuilding, false}, {v1alpha1.BuildVerifying, false}, {v1alpha1.BuildVerifying, true}} {
		pb := &v1alpha1.PatchBuild{Name: "b", Namespace: "copa-builder"}
		pb.Status.Phase, pb.Status.Platforms = tc.phase, []v1alpha1.PlatformBuild{{Platform: "linux/amd64"}}
		stage, ns := "build", "copa-builder"
		if tc.phase == v1alpha1.BuildVerifying {
			stage, ns = "verify", "copa-verifier"
		}
		job := &batchv1.Job{Name: jobName(pb, stage, ""), Namespace: ns,
			Labels: map[string]string{v1alpha1.LabelPatchBuild: pb.Name, labelStage: stage}}
		if tc.finished {
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		}
		c := newController(t, job)
		c.config.Mode = ModeReportOnly
		p := newPass(c)
		if stopped := p.stoppedForReportOnly(pb); p.err != nil || stopped == tc.finished || pb.Status.Phase != tc.phase {
			t.Errorf("%+v: stopped %v in %s, %v", tc, stopped, pb.Status.Phase, p.err)
		}
		if tc.finished {
			continue
		}
		if p.stepBuild(pb); p.err != nil || pb.Status.Phase != v1alpha1.BuildScanned {
			t.Errorf("%+v: %s after the Job is gone, %v", tc, pb.Status.Phase, p.err)
		}
	}
}

// Two builds that publish under the same tag base run their verify Jobs one after the other.
func TestVerifyJobsOfOneTagDontOverlap(t *testing.T) {
	build := func(name, reference string) *v1alpha1.PatchBuild {
		pb := &v1alpha1.PatchBuild{Name: name, Namespace: "copa-builder"}
		pb.Spec.Repository, pb.Spec.Reference = "index.docker.io/library/nginx", reference
		pb.Status.Phase = v1alpha1.BuildVerifying
		return pb
	}
	first, second, other := build("first", src), build("second", src), build("other", "index.docker.io/library/nginx:1.27.0")
	c := newController(t, first, second, other)
	for _, tc := range []struct {
		pb   *v1alpha1.PatchBuild
		jobs int
	}{{first, 1}, {second, 1}, {first, 1}, {other, 2}, {second, 2}} {
		p := newPass(c)
		p.advanceBuild(tc.pb)
		p.release()
		jobs := list[batchv1.JobList](p, c.live, client.InNamespace("copa-verifier")).Items
		if p.err != nil || len(jobs) != tc.jobs {
			t.Errorf("after %s: %d verify Jobs, want %d, %v", tc.pb.Name, len(jobs), tc.jobs, p.err)
		}
	}
	p := newPass(c)
	for _, job := range list[batchv1.JobList](p, c.live, client.InNamespace("copa-verifier")).Items {
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		if err := c.Status().Update(p.ctx, &job); err != nil {
			t.Fatal(err)
		}
	}
	p.advanceBuild(second)
	if jobs := list[batchv1.JobList](p, c.live).Items; p.err != nil || len(jobs) != 3 {
		t.Errorf("%d verify Jobs once the first has finished, %v", len(jobs), p.err)
	}
	if p.anotherPublishes(first) {
		t.Error("a build whose own Job has finished waits for another one")
	}
}

// Build Jobs run untrusted code. What they report must be pinned in the staging repository.
func TestBuildResultMustBePinnedInStaging(t *testing.T) {
	const staging, repo = "reg:5000/staging/docker.io/library/nginx", "index.docker.io/library/nginx"
	pinned := staging + "@" + candidateDigest
	c := newController(t)
	c.config.StagingPrefix = "reg:5000/staging"
	for name, tc := range map[string]struct {
		staged, vex string
		ok          bool
	}{
		"pinned":             {pinned, staging + "@" + otherDigest, true},
		"pinned, no VEX":     {pinned, "", true},
		"tag":                {staging + ":moving", "", false},
		"another repository": {"reg:5000/patched/docker.io/library/nginx@" + candidateDigest, "", false},
		"another host":       {"169.254.169.254/staging/docker.io/library/nginx@" + candidateDigest, "", false},
		"longer name":        {staging + "-evil@" + candidateDigest, "", false},
		"VEX by tag":         {pinned, staging + ":moving", false},
		"VEX elsewhere":      {pinned, "evil:5000/x@" + otherDigest, false},
		"nothing":            {"", "", false},
	} {
		pb := &v1alpha1.PatchBuild{Name: "b", Namespace: "copa-builder"}
		pb.Spec.Repository = repo
		pb.Status.Phase, pb.Status.Platforms = v1alpha1.BuildBuilding, []v1alpha1.PlatformBuild{{Platform: "linux/amd64"}}
		p := newPass(c)
		result, err := json.Marshal(worker.BuildResult{StagedRef: tc.staged, VEXRef: tc.vex})
		if err != nil {
			t.Fatal(err)
		}
		if err := p.tasks(pb)[0].save(string(result)); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A build without platforms has nothing to fix.
func TestBuildWithoutPlatforms(t *testing.T) {
	pb := &v1alpha1.PatchBuild{}
	p := newPass(newController(t))
	for range 3 {
		p.stepBuild(pb)
	}
	if p.err != nil || pb.Status.Phase != v1alpha1.BuildNothingToFix {
		t.Errorf("%s, %v", pb.Status.Phase, p.err)
	}
}

func TestTrimMessageKeepsTheEnd(t *testing.T) {
	got := trimMessage("copa patch failed: " + strings.Repeat("progress ", 200) + "detected Oracle image")
	if len(got) > 620 || !strings.HasPrefix(got, "copa patch failed") || !strings.HasSuffix(got, "detected Oracle image") {
		t.Errorf("%d bytes: %q", len(got), got)
	}
}
