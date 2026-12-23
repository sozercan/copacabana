package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Report is the subset of the Trivy JSON report this project reads.
type Report struct {
	Metadata Metadata `json:"Metadata"`
	Results  []Result `json:"Results"`
}

// Metadata is the part of the report metadata the project uses.
type Metadata struct {
	// OS is the detected OS. Trivy leaves it out when the image has no OS package database.
	OS OSInfo `json:"OS"`
}

// OSInfo is the detected OS.
type OSInfo struct {
	Family string `json:"Family"`
}

// Result is one scan target in a report.
type Result struct {
	Class           string          `json:"Class"`
	Vulnerabilities []Vulnerability `json:"Vulnerabilities"`
}

// Vulnerability is one finding.
type Vulnerability struct {
	VulnerabilityID string `json:"VulnerabilityID"`
	PkgName         string `json:"PkgName"`
	FixedVersion    string `json:"FixedVersion"`
}

// OSFamily returns the detected OS family, or "" when Trivy found no OS packages to assess.
func (r *Report) OSFamily() string { return r.Metadata.OS.Family }

// OS returns OS-package vulnerabilities.
func (r *Report) OS() []Vulnerability {
	var out []Vulnerability
	for _, res := range r.Results {
		if res.Class == "" || res.Class == "os-pkgs" {
			out = append(out, res.Vulnerabilities...)
		}
	}
	return out
}

// Fixable counts the OS vulnerabilities that have a fixed version.
func (r *Report) Fixable() int {
	n := 0
	for _, v := range r.OS() {
		if v.FixedVersion != "" {
			n++
		}
	}
	return n
}

// Keys returns the set of vulnerability/package keys for OS vulnerabilities.
func (r *Report) Keys() map[string]bool {
	m := map[string]bool{}
	for _, v := range r.OS() {
		m[v.VulnerabilityID+"/"+v.PkgName] = true
	}
	return m
}

func parseReport(raw []byte) (*Report, error) {
	var r Report
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("parsing trivy report: %w", err)
	}
	return &r, nil
}

// scan has Trivy scan image for OS vulnerabilities and returns the report, raw and parsed.
func (w Worker) scan(ctx context.Context, image string) ([]byte, *Report, error) {
	dir, err := os.MkdirTemp("", "trivy")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "report.json")
	if err := run(ctx, w.TrivyBin, "image", "--quiet", "--scanners", "vuln", "--pkg-types", "os", "--image-src", "remote",
		"--format", "json", "--output", path, "--server", w.TrivyServer,
		// This also turns off certificate verification, so it's set only for plain-HTTP registries.
		fmt.Sprintf("--insecure=%t", w.Registry.Insecure(image)), image); err != nil {
		return nil, nil, err
	}
	raw, err := os.ReadFile(path) //nolint:gosec // in a directory made above
	if err != nil {
		return nil, nil, err
	}
	report, err := parseReport(raw)
	return raw, report, err
}
