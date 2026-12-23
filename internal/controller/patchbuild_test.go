package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/sozercan/copacabana/api/v1alpha1"
)

// A Job can show up as complete before its pod does. That isn't an unreadable result.
func TestRunJobWaitsForPod(t *testing.T) {
	ctx := context.Background()
	job := func(age time.Duration) *batchv1.Job {
		return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "scan", Namespace: "copa-builder"}, Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Now().Add(-age)),
		}}}}
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "scan-1", Namespace: "copa-builder", Labels: map[string]string{"batch.kubernetes.io/job-name": "scan"}}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "worker", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: "{}"}}}}

	r := &PatchBuildReconciler{Client: newRolloutReconciler(t, job(0)).Client}
	if out, err := r.runJob(ctx, job(0)); err != nil || out.done || out.waiting == "" {
		t.Errorf("without its pod: %+v, %v", out, err)
	}
	r.Client = newRolloutReconciler(t, job(0), pod).Client
	if out, err := r.runJob(ctx, job(0)); err != nil || !out.done || out.message != "{}" {
		t.Errorf("with its pod: %+v, %v", out, err)
	}
	r.Client = newRolloutReconciler(t, job(time.Hour)).Client
	if out, err := r.runJob(ctx, job(time.Hour)); err != nil || !out.done {
		t.Errorf("pod gone for good: %+v, %v", out, err)
	}
}

// Report-only mode deletes unfinished build and verify Jobs, and waits for them before calling the build stopped.
func TestReportOnlyStopsUnfinishedBuilds(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		phase    v1alpha1.BuildPhase
		finished bool
	}{{v1alpha1.BuildBuilding, false}, {v1alpha1.BuildVerifying, false}, {v1alpha1.BuildVerifying, true}} {
		cfg := &Config{Mode: ModeReportOnly, BuilderNamespace: "copa-builder", VerifierNamespace: "copa-verifier"}
		pb := &v1alpha1.PatchBuild{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "copa-builder"}}
		pb.Status.Phase, pb.Status.Platforms = tc.phase, []v1alpha1.PlatformBuild{{Platform: "linux/amd64"}}
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobName(pb, "build", "linux/amd64"), Namespace: "copa-builder"}}
		if tc.phase == v1alpha1.BuildVerifying {
			job = &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobName(pb, "verify", ""), Namespace: "copa-verifier"}}
		}
		if tc.finished {
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		}
		r := &PatchBuildReconciler{Client: newRolloutReconciler(t, job).Client, Config: cfg}
		running, verified, err := r.stopJobs(ctx, pb)
		if err != nil || running == tc.finished || verified != tc.finished {
			t.Errorf("%+v: running %v, verified %v, %v", tc, running, verified, err)
		}
		if tc.finished {
			continue
		}
		if _, err := r.step(ctx, pb); err != nil || pb.Status.Phase != v1alpha1.BuildScanned {
			t.Errorf("%+v: %s after the Job is gone, %v", tc, pb.Status.Phase, err)
		}
	}
}

func TestTrimMessageKeepsTheEnd(t *testing.T) {
	got := trimMessage("copa patch failed: " + strings.Repeat("progress ", 200) + "detected Oracle image")
	if len(got) > 620 || !strings.HasPrefix(got, "copa patch failed") || !strings.HasSuffix(got, "detected Oracle image") {
		t.Errorf("%d bytes: %q", len(got), got)
	}
}
