// Package worker implements the scan, build and verify steps that run inside Jobs.
// Each step takes one JSON argument and prints a small JSON result, which the Job writes to its termination message for
// the controller: Scan makes a ScanResult, Build a BuildResult, and Verify the promoted v1alpha1.PatchRef.
package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/registry"
)

const (
	// TerminationLog is where Kubernetes reads a container's termination message.
	TerminationLog = "/dev/termination-log"
	// BuildKitSocket is where build Jobs run BuildKit.
	BuildKitSocket = "unix:///run/buildkit/buildkitd.sock"
)

// Failure is what a step that failed reports instead of a result.
type Failure struct {
	Error string `json:"error"`
}

// ScanTask is the input to the scan step. Without a ReportRepo, the report isn't kept.
type ScanTask struct {
	Image      string `json:"image"`
	ReportRepo string `json:"reportRepo,omitempty"`
}

// ScanResult is the output of the scan step.
type ScanResult struct {
	// ReportRef is the pinned report artifact, empty when the report wasn't pushed.
	ReportRef string `json:"reportRef,omitempty"`
	Fixable   int    `json:"fixable"`
	Total     int    `json:"total"`
	// OSFamily is the OS Trivy detected, empty when the image has no OS packages Copa could patch.
	OSFamily string `json:"osFamily"`
}

// BuildTask is the input to the build step: a pinned platform image to patch, its report, and the staging tag to push
// the result to.
type BuildTask struct {
	Source    string          `json:"source"`
	ReportRef string          `json:"reportRef"`
	Target    string          `json:"target"`
	Timeout   metav1.Duration `json:"timeout"`
}

// BuildResult is the output of the build step.
type BuildResult struct {
	StagedRef string `json:"stagedRef"`
	VEXRef    string `json:"vexRef,omitempty"`
	Fixed     int    `json:"fixed"`
}

// VerifyTask is the input to the verify step. A platform without a staged image had nothing to fix.
type VerifyTask struct {
	PatchBuild        string                   `json:"patchBuild"`
	SourceRepository  string                   `json:"sourceRepository"`
	SourceDigest      string                   `json:"sourceDigest"`
	SourceReference   string                   `json:"sourceReference"`
	TagBase           string                   `json:"tagBase"`
	PatchedRepository string                   `json:"patchedRepository"`
	Platforms         []v1alpha1.PlatformBuild `json:"platforms"`
	// AllowNewVulnerabilities accepts vulnerabilities that appear only after patching.
	AllowNewVulnerabilities bool `json:"allowNewVulnerabilities,omitempty"`
}

// Worker runs the steps.
type Worker struct {
	Registry    *registry.Client
	TrivyServer string
	TrivyBin    string
	BuildKit    string // address
	WorkDir     string
	Keys        string // directory with signing.key, and notation.key and notation.crt to also sign with Notation
}

// Scan scans an image, and pushes the report as an artifact.
func (w Worker) Scan(ctx context.Context, t ScanTask) (*ScanResult, error) {
	raw, report, err := w.scan(ctx, t.Image)
	if err != nil {
		return nil, err
	}
	res := &ScanResult{Fixable: report.Fixable(), Total: len(report.OS()), OSFamily: report.OSFamily()}
	if t.ReportRepo != "" {
		res.ReportRef, err = w.Registry.PushArtifact(ctx, t.ReportRepo, registry.Report, raw, nil, map[string]string{"copa.sh/scanned-image": t.Image})
	}
	return res, err
}

// Build runs Copa against one platform image and pushes the result to the staging target.
func (w Worker) Build(ctx context.Context, t BuildTask) (*BuildResult, error) {
	raw, report, err := w.report(ctx, t.ReportRef)
	if err != nil {
		return nil, err
	}
	reportPath, vexPath := filepath.Join(w.WorkDir, "report.json"), filepath.Join(w.WorkDir, "vex.json")
	if err := os.WriteFile(reportPath, raw, 0o600); err != nil {
		return nil, err
	}
	if err := waitForSocket(ctx, w.BuildKit, 2*time.Minute); err != nil {
		return nil, err
	}
	if err := run(ctx, "copa", "patch", "-i", t.Source, "-r", reportPath, "-t", t.Target,
		"-a", w.BuildKit, "--push", "-f", "openvex", "-o", vexPath, "--timeout", t.Timeout.Duration.String()); err != nil {
		return nil, err
	}

	desc, err := w.Registry.Get(ctx, t.Target)
	if err != nil {
		return nil, fmt.Errorf("resolving staged image: %w", err)
	}
	stagedRepo := t.Target[:strings.LastIndex(t.Target, ":")]
	res := &BuildResult{StagedRef: stagedRepo + "@" + desc.Digest.String()}

	// Copa writes the VEX document only when it updated at least one package. A platform with fixable
	// findings and no VEX was not patched, whatever image Copa pushed.
	vex, err := os.ReadFile(vexPath) //nolint:gosec // in the work directory
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("reading VEX output: %w", err)
	}
	fixed, err := VEXFixed(vex)
	if err != nil {
		return nil, err
	}
	res.Fixed = len(fixed)
	if n := report.Fixable(); len(fixed) == 0 && n > 0 {
		return nil, fmt.Errorf("copa updated no packages: its VEX output marks none of %d fixable vulnerabilities fixed", n)
	}
	if len(vex) == 0 {
		return res, nil
	}
	desc.Platform = nil
	res.VEXRef, err = w.Registry.PushArtifact(ctx, stagedRepo, registry.VEX, vex, &desc.Descriptor, nil)
	return res, err
}

// report fetches a scan report.
func (w Worker) report(ctx context.Context, ref string) ([]byte, *Report, error) {
	raw, err := w.Registry.FetchArtifact(ctx, ref, registry.Report)
	if err != nil {
		return nil, nil, err
	}
	report, err := parseReport(raw)
	return raw, report, err
}

// run runs a command, showing its output as it goes. The error includes the end of the output.
func run(ctx context.Context, bin string, args ...string) error {
	_, _ = fmt.Fprintf(os.Stderr, "running: %s %s\n", bin, strings.Join(args, " "))
	var end tail
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // no shell, and only tools in the worker image
	// The same writer for both, so that os/exec doesn't write to it concurrently.
	cmd.Stdout = io.MultiWriter(os.Stderr, &end)
	cmd.Stderr = cmd.Stdout
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s failed: %w: %s", bin, args[0], err, end)
	}
	return nil
}

// tail keeps the last bytes written to it.
type tail []byte

func (t *tail) Write(p []byte) (int, error) {
	all := append(*t, p...)
	*t = all[max(0, len(all)-1500):]
	return len(p), nil
}

func waitForSocket(ctx context.Context, addr string, timeout time.Duration) error {
	path, ok := strings.CutPrefix(addr, "unix://")
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, errors.New("timed out"))
	defer cancel()
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("buildkit socket %s isn't ready: %w", path, context.Cause(ctx))
		case <-time.After(time.Second):
		}
	}
}
