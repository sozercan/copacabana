package controller

import (
	"context"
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

// Report-only mode doesn't build or publish, whatever mode the build was started in.
func TestReportOnlyStopsUnfinishedBuilds(t *testing.T) {
	r := &PatchBuildReconciler{Config: &Config{Mode: ModeReportOnly}}
	for _, phase := range []v1alpha1.BuildPhase{v1alpha1.BuildBuilding, v1alpha1.BuildVerifying} {
		pb := &v1alpha1.PatchBuild{Status: v1alpha1.PatchBuildStatus{Phase: phase}}
		if _, err := r.step(context.Background(), pb); err != nil || pb.Status.Phase != v1alpha1.BuildScanned {
			t.Errorf("from %s: %s, %v", phase, pb.Status.Phase, err)
		}
	}
}
