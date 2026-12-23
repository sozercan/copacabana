package controller

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/imageref"
	"github.com/sozercan/copacabana/internal/worker"
)

// podCacheGrace is how long a finished Job's pod may take to show up as finished too. Jobs and pods are cached
// separately, and a Job past its deadline has no pod at all.
const podCacheGrace = 30 * time.Second

// jobState is where a Job is: jobRunning, jobSucceeded or jobFailed.
//
//sumtype:decl
type jobState interface{ isJobState() }

type (
	// jobRunning is a Job that isn't finished. waiting explains why it isn't making progress, if that's known.
	jobRunning struct{ waiting string }
	// jobSucceeded is a finished Job and its worker's result.
	jobSucceeded struct{ result string }
	// jobFailed is a finished Job and why it failed.
	jobFailed struct{ reason string }
)

func (jobRunning) isJobState()   {}
func (jobSucceeded) isJobState() {}
func (jobFailed) isJobState()    {}

// task is a Job a build needs now, and what to do with its result.
type task struct {
	job  *batchv1.Job
	save func(result string) error
}

// errUnreadable means that a worker's result can't be decoded or lacks the reference it's about.
var errUnreadable = errors.New("unreadable result")

// saveAs decodes a worker's result before saving it.
func saveAs[R any](save func(R) error) func(string) error {
	return func(result string) error {
		var r R
		if json.Unmarshal([]byte(result), &r) != nil {
			return errUnreadable
		}
		return save(r)
	}
}

// checkPinned refuses a reference from a worker that isn't pinned by digest in the repository its Job was told to use.
// Build Jobs run untrusted code: what they name must not change after it's checked, or send the verify Job elsewhere.
func checkPinned(ref, repository string) error {
	if ref == "" {
		return errUnreadable
	}
	got, err := imageref.Parse(ref)
	if err != nil || got.Digest == "" || imageref.Canonical(repository+"@"+got.Digest) != got.Canonical() {
		return fmt.Errorf("the worker reported %q, which isn't pinned by digest in %s", ref, repository)
	}
	return nil
}

// checkBuild checks what a build Job reports. It has no VEX document if the source had nothing to fix.
func checkBuild(r worker.BuildResult, staging string) error {
	if err := checkPinned(r.StagedRef, staging); err != nil || r.VEXRef == "" {
		return err
	}
	return checkPinned(r.VEXRef, staging)
}

func setBuildPhase(pb *v1alpha1.PatchBuild, phase v1alpha1.BuildPhase, format string, args ...any) {
	pb.Status.Phase, pb.Status.Message = phase, fmt.Sprintf(format, args...)
}

// stepBuild drives a PatchBuild through its scan, build and verify Jobs.
func (p *pass) stepBuild(pb *v1alpha1.PatchBuild) time.Duration {
	phase := pb.Status.Phase
	if phase.Terminal() {
		return 0
	}
	if !p.stoppedForReportOnly(pb) {
		p.advanceBuild(pb)
	}
	if pb.Status.Phase == phase {
		return 15 * time.Second
	}
	if !pb.Status.Phase.Terminal() { // no event for each step
		p.log("entered phase", "name", pb.Name, "phase", pb.Status.Phase, "message", pb.Status.Message)
		return time.Second
	}
	pb.Status.CompletionTime = new(metav1.Now())
	announce(p, pb, "Build", pb.Status.Phase, pb.Status.Message, buildsTotal)
	return 0
}

// advanceBuild runs the Jobs of the current phase, and moves on when they have finished.
func (p *pass) advanceBuild(pb *v1alpha1.PatchBuild) {
	if pb.Status.Phase == v1alpha1.BuildVerifying && p.anotherPublishes(pb) {
		pb.Status.Message = "waiting for another build of " + tagBase(pb.Spec.Reference) + " to publish"
		return
	}
	running := false
	for _, t := range p.tasks(pb) {
		stage, reason := strings.TrimPrefix(t.job.Labels[labelStage], "re"), "" // a rescan is a scan
		switch state := p.runJob(t.job).(type) {
		case jobRunning:
			running = true
			pb.Status.Message = cmp.Or(state.waiting, pb.Status.Message)
			continue
		case jobFailed:
			reason = state.reason
		case jobSucceeded:
			err := t.save(state.result)
			if errors.Is(err, errUnreadable) {
				reason = fmt.Sprintf("unreadable %s result: %s", stage, state.result)
			} else if err != nil {
				reason = err.Error()
			}
		}
		if reason != "" {
			pb.Status.FailedStage = stage
			setBuildPhase(pb, v1alpha1.BuildFailed, "%s", trimMessage(reason))
			return
		}
	}
	if !running && p.err == nil {
		p.nextPhase(pb)
	}
}

// tasks returns the Jobs that the current phase still needs.
func (p *pass) tasks(pb *v1alpha1.PatchBuild) (out []task) {
	if pb.Status.Phase == v1alpha1.BuildVerifying {
		return []task{{p.verifyJob(pb), saveAs(func(r v1alpha1.PatchRef) error {
			pb.Status.Promoted = &r
			return checkPinned(r.Ref, p.config.patchedRepository(pb.Spec.Repository))
		})}}
	}
	for i := range pb.Status.Platforms {
		b := &pb.Status.Platforms[i]
		current := pb.Spec.Baseline.Platform(b.Platform)
		switch {
		case pb.Status.Phase == v1alpha1.BuildScanningBaseline && current != nil && b.BaselineFixable == nil:
			scan := worker.ScanTask{Image: p.config.patchedRepository(pb.Spec.Repository) + "@" + current.PatchedDigest}
			out = append(out, task{p.scanJob(pb, "rescan", b.Platform, scan), saveAs(func(r worker.ScanResult) error {
				b.BaselineFixable = &r.Fixable
				return nil
			})})
		case pb.Status.Phase == v1alpha1.BuildScanningSource && b.ReportRef == "":
			scan := worker.ScanTask{Image: pb.Spec.Repository + "@" + b.SourceDigest, ReportRepo: p.config.reportRepository(pb.Spec.Repository)}
			out = append(out, task{p.scanJob(pb, "scan", b.Platform, scan), saveAs(func(r worker.ScanResult) error {
				if r.ReportRef != "" && r.OSFamily == "" { // zero findings only means "nothing to fix" when there was an OS to assess
					return errors.New(b.Platform + ": no OS packages detected; Copa can only patch OS packages")
				}
				b.ReportRef, b.Fixable = r.ReportRef, &r.Fixable
				return checkPinned(r.ReportRef, scan.ReportRepo)
			})})
		// Copa publishes nothing when there's nothing to update. The verify Job checks that for itself and puts
		// the source image in the index.
		case pb.Status.Phase == v1alpha1.BuildBuilding && b.StagedRef == "" && (b.Fixable == nil || *b.Fixable > 0):
			out = append(out, task{p.buildJob(pb, b), saveAs(func(r worker.BuildResult) error {
				b.StagedRef, b.VEXRef = r.StagedRef, r.VEXRef
				return checkBuild(r, p.config.stagingRepository(pb.Spec.Repository))
			})})
		}
	}
	return out
}

// nextPhase moves a build whose Jobs have all succeeded to the phase that follows.
func (p *pass) nextPhase(pb *v1alpha1.PatchBuild) {
	switch pb.Status.Phase {
	case "", v1alpha1.BuildPending:
		pb.Status.Platforms = nil
		for _, source := range pb.Spec.Platforms {
			pb.Status.Platforms = append(pb.Status.Platforms, v1alpha1.PlatformBuild{Platform: source.Platform, SourceDigest: source.Digest})
		}
		setBuildPhase(pb, v1alpha1.BuildScanningSource, "scanning source")
		if pb.Spec.Baseline != nil {
			setBuildPhase(pb, v1alpha1.BuildScanningBaseline, "rescanning current patch %s", pb.Spec.Baseline.Tag)
		}
	case v1alpha1.BuildScanningBaseline:
		setBuildPhase(pb, v1alpha1.BuildNothingToFix, "current patch %s has no new fixes", pb.Spec.Baseline.Tag)
		if slices.ContainsFunc(pb.Status.Platforms, func(b v1alpha1.PlatformBuild) bool { return hasNewFixes(pb.Spec.Baseline, b) }) {
			setBuildPhase(pb, v1alpha1.BuildScanningSource, "new fixes available; scanning source")
		}
	case v1alpha1.BuildScanningSource:
		total := *cmp.Or(fixable(pb), new(int))
		if total == 0 {
			setBuildPhase(pb, v1alpha1.BuildNothingToFix, "no fixable OS vulnerabilities")
		} else if pb.Spec.ScanOnly || p.config.Mode == ModeReportOnly {
			setBuildPhase(pb, v1alpha1.BuildScanned, "%d fixable OS vulnerabilities (report-only)", total)
		} else {
			setBuildPhase(pb, v1alpha1.BuildBuilding, "patching %d fixable OS vulnerabilities", total)
		}
	case v1alpha1.BuildBuilding:
		setBuildPhase(pb, v1alpha1.BuildVerifying, "verifying staged images")
	case v1alpha1.BuildVerifying:
		setBuildPhase(pb, v1alpha1.BuildPromoted, "promoted %s", pb.Status.Promoted.Tag)
	case v1alpha1.BuildPromoted, v1alpha1.BuildNothingToFix, v1alpha1.BuildScanned, v1alpha1.BuildFailed: // finished
	}
}

// hasNewFixes reports whether the current patch has more fixable vulnerabilities than when it was verified, which means
// new fixes were published since, or doesn't cover the platform. A patch that couldn't fix everything isn't rebuilt every
// interval. This compares counts: a new fix that appears just as another finding goes away isn't noticed.
func hasNewFixes(baseline *v1alpha1.PatchRef, b v1alpha1.PlatformBuild) bool {
	current := baseline.Platform(b.Platform)
	return current == nil || *b.BaselineFixable > current.RemainingFixable
}

// anotherPublishes reports whether the verify Job of another build that publishes under the same tag base is running.
// That Job picks the next free revision tag, so two at once (a tag moved while its old digest was still building) could
// pick the same revision and overwrite each other's tag. Once this build's own Job exists, it was its turn.
func (p *pass) anotherPublishes(pb *v1alpha1.PatchBuild) bool {
	p.hold()
	target := func(b *v1alpha1.PatchBuild) string {
		return p.config.patchedRepository(b.Spec.Repository) + ":" + tagBase(b.Spec.Reference)
	}
	rivals := map[string]bool{}
	for _, b := range p.buildsOf(p.Client, "") {
		rivals[b.Name] = b.Name != pb.Name && target(&b) == target(pb)
	}
	jobs := list[batchv1.JobList](p, p.live, client.InNamespace(p.config.VerifierNamespace), client.MatchingLabels{labelStage: "verify"})
	running := false
	for _, j := range jobs.Items {
		if j.Labels[v1alpha1.LabelPatchBuild] == pb.Name {
			return false
		}
		running = running || rivals[j.Labels[v1alpha1.LabelPatchBuild]] && ending(&j) == nil
	}
	return running
}

// stoppedForReportOnly stops a build that would publish something, if the controller now runs in report-only mode. It
// deletes the unfinished Jobs. Foreground deletion keeps a Job until its pods are gone, so once none is left, nothing
// can publish anymore. A verify Job that had already finished isn't stopped, so that what it did gets recorded.
func (p *pass) stoppedForReportOnly(pb *v1alpha1.PatchBuild) bool {
	if p.config.Mode != ModeReportOnly || pb.Status.Phase != v1alpha1.BuildBuilding && pb.Status.Phase != v1alpha1.BuildVerifying {
		return false
	}
	running, verified := false, false
	for _, ns := range []string{p.config.BuilderNamespace, p.config.VerifierNamespace} {
		for _, job := range list[batchv1.JobList](p, p.Client, client.InNamespace(ns), client.MatchingLabels{v1alpha1.LabelPatchBuild: pb.Name}).Items {
			if ending(&job) != nil && job.DeletionTimestamp == nil {
				verified = verified || job.Labels[labelStage] == "verify"
				continue
			}
			running = true
			p.do(func() error {
				return client.IgnoreNotFound(p.Delete(p.ctx, &job, client.PropagationPolicy(metav1.DeletePropagationForeground)))
			})
		}
	}
	if running {
		pb.Status.Message = "stopping: the controller now runs in report-only mode"
	} else if !verified {
		setBuildPhase(pb, v1alpha1.BuildScanned, "stopped before publishing: the controller now runs in report-only mode")
	}
	return running || !verified
}

// runJob creates the Job if it doesn't exist and reports how it's doing.
func (p *pass) runJob(want *batchv1.Job) jobState {
	var job batchv1.Job
	if !p.get(&job, want.Namespace, want.Name) {
		p.do(func() error { return client.IgnoreAlreadyExists(p.Create(p.ctx, want)) })
		return jobRunning{}
	}
	pods := list[corev1.PodList](p, p.Client, client.InNamespace(job.Namespace), client.MatchingLabels{batchv1.JobNameLabel: job.Name}).Items
	end := ending(&job)
	if end == nil {
		return jobRunning{unschedulable(&job, pods)}
	}
	message, found := workerMessage(pods)
	switch {
	case p.err != nil:
		return jobRunning{}
	case !found && age(&end.LastTransitionTime) < podCacheGrace:
		return jobRunning{"reading the result of Job " + job.Name}
	case end.Type == batchv1.JobComplete:
		return jobSucceeded{message}
	}
	var reported worker.Failure
	if json.Unmarshal([]byte(message), &reported) == nil {
		message = cmp.Or(reported.Error, message)
	}
	return jobFailed{cmp.Or(message, end.Reason+": "+end.Message)}
}

// ending returns the condition that says how a Job ended, or nil if it's unfinished.
func ending(job *batchv1.Job) *batchv1.JobCondition {
	for _, c := range job.Status.Conditions {
		if c.Status == corev1.ConditionTrue && (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) {
			return &c
		}
	}
	return nil
}

// workerMessage returns what a Job's worker reported, and whether its finished container was found.
func workerMessage(pods []corev1.Pod) (string, bool) {
	for _, pod := range pods {
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name == workerContainerName && cs.State.Terminated != nil {
				return strings.TrimSpace(cs.State.Terminated.Message), true
			}
		}
	}
	return "", false
}

// unschedulable reports a Job pod the scheduler can't place, so a missing builder node shows up in the status
// instead of looking like a slow scan until the Job deadline.
func unschedulable(job *batchv1.Job, pods []corev1.Pod) string {
	for _, pod := range pods {
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable {
				return fmt.Sprintf("waiting: %s pod can't be scheduled: %s", job.Labels[labelStage], c.Message)
			}
		}
	}
	return ""
}

// age returns how long ago t was, or zero if it isn't set.
func age(t *metav1.Time) time.Duration {
	if t == nil {
		return 0
	}
	return time.Since(t.Time)
}

// trimMessage shortens a message for a status. A tool's output usually ends with the reason.
func trimMessage(msg string) string {
	msg = strings.TrimSpace(msg)
	if len(msg) > 600 {
		return msg[:100] + " … " + msg[len(msg)-500:]
	}
	return msg
}
