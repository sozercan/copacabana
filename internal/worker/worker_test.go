package worker

import (
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
)

func report(vulns ...Vulnerability) *Report {
	return &Report{Results: []Result{{Class: "os-pkgs", Vulnerabilities: vulns}}}
}

func vuln(id, pkg, fixed string) Vulnerability {
	return Vulnerability{VulnerabilityID: id, PkgName: pkg, FixedVersion: fixed}
}

func TestCheckScan(t *testing.T) {
	src := report(vuln("CVE-1", "busybox", "1.2"), vuln("CVE-2", "libssl3", "3.1"), vuln("CVE-3", "zlib", ""))

	t.Run("claimed fixes gone", func(t *testing.T) {
		patched := report(vuln("CVE-3", "zlib", ""))
		fixed, err := CheckScan(src, patched, map[string]bool{"CVE-1/busybox": true, "CVE-2/libssl3": true}, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(fixed) != 2 {
			t.Errorf("fixed = %v", fixed)
		}
	})
	t.Run("claimed fix still present", func(t *testing.T) {
		patched := report(vuln("CVE-1", "busybox", "1.2"))
		_, err := CheckScan(src, patched, map[string]bool{"CVE-1/busybox": true}, false)
		if err == nil || !strings.Contains(err.Error(), "still present") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("patched image has no OS to assess", func(t *testing.T) {
		alpine := OSInfo{Family: "alpine"}
		withOS := report(vuln("CVE-1", "busybox", "1.2"))
		withOS.Metadata.OS = alpine
		noDB := report()
		if _, err := CheckScan(withOS, noDB, map[string]bool{"CVE-1/busybox": true}, false); err == nil || !strings.Contains(err.Error(), "scans as") {
			t.Fatalf("err = %v", err)
		}
		fixedOK := report()
		fixedOK.Metadata.OS = alpine
		if _, err := CheckScan(withOS, fixedOK, map[string]bool{"CVE-1/busybox": true}, false); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("new vulnerability", func(t *testing.T) {
		patched := report(vuln("CVE-9", "newpkg", ""))
		if _, err := CheckScan(src, patched, nil, false); err == nil {
			t.Fatal("expected failure for introduced vulnerability")
		}
		if _, err := CheckScan(src, patched, nil, true); err != nil {
			t.Fatalf("allowNew: %v", err)
		}
	})
}

func TestVEXFixed(t *testing.T) {
	doc := `{"statements":[
	  {"vulnerability":{"name":"CVE-2023-42363"},"status":"fixed",
	   "products":[{"@id":"pkg:oci/nginx","subcomponents":[{"@id":"pkg:apk/alpine/busybox@1.36.1-r5?arch=x86_64"},{"@id":"pkg:apk/alpine/ssl_client@1.36.1-r5"}]}]},
	  {"vulnerability":{"name":"CVE-2000-1"},"status":"not_affected","products":[{"subcomponents":[{"@id":"pkg:apk/alpine/zlib@1"}]}]}
	]}`
	got, err := VEXFixed([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if !got["CVE-2023-42363/busybox"] || !got["CVE-2023-42363/ssl_client"] || len(got) != 2 {
		t.Errorf("VEXFixed = %v", got)
	}
}

func TestPurlName(t *testing.T) {
	cases := map[string]string{
		"pkg:apk/alpine/busybox@1.36.1-r5?arch=x86_64": "busybox",
		"pkg:deb/debian/libssl3@3.0.11-1?arch=amd64":   "libssl3",
		"pkg:rpm/redhat/openssl-libs":                  "openssl-libs",
	}
	for in, want := range cases {
		if got := PurlName(in); got != want {
			t.Errorf("PurlName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMaxRevision(t *testing.T) {
	tags := []string{"1.25.3-alpine-1", "1.25.3-alpine-3", "1.25.3-alpine", "1.25.3-1", "1.25.3-alpine-x", "sha256-abc"}
	if got := MaxRevision(tags, "1.25.3-alpine"); got != 3 {
		t.Errorf("MaxRevision = %d, want 3", got)
	}
	if got := MaxRevision(tags, "1.25.3"); got != 1 {
		t.Errorf("MaxRevision(1.25.3) = %d, want 1", got)
	}
	if got := MaxRevision([]string{"1.0-2", "1.0-9223372036854775807", "1.0-99999999999999999999"}, "1.0"); got != 2 {
		t.Errorf("MaxRevision with revisions that have no successor = %d, want 2", got)
	}
	if got := MaxRevision(nil, "x"); got != 0 {
		t.Errorf("MaxRevision(nil) = %d", got)
	}
}

func TestCheckLayers(t *testing.T) {
	src, err := random.Image(64, 3)
	if err != nil {
		t.Fatal(err)
	}
	extra, _ := random.Layer(64, "application/vnd.oci.image.layer.v1.tar+gzip")
	patched, err := mutate.AppendLayers(src, extra)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckLayers(src, patched); err != nil {
		t.Errorf("appended layer rejected: %v", err)
	}
	if err := CheckLayers(src, src); err == nil {
		t.Error("image with no appended layer accepted")
	}
	other, _ := random.Image(64, 4)
	if err := CheckLayers(src, other); err == nil {
		t.Error("image with different base layers accepted")
	}
}

func TestCheckConfig(t *testing.T) {
	src, _ := random.Image(64, 1)
	cf, _ := src.ConfigFile()
	cf = cf.DeepCopy()
	cf.Config.Labels = map[string]string{"a": "b"}
	cf.Config.Cmd = []string{"nginx"}
	base, _ := mutate.ConfigFile(src, cf)

	withLabel := setConfig(t, base, func(c *v1.Config) { c.Labels["BaseImage"] = "x" })
	if err := CheckConfig(base, withLabel); err != nil {
		t.Errorf("BaseImage label change rejected: %v", err)
	}
	onlyCopaLabel := setConfig(t, base, func(c *v1.Config) { c.Labels = map[string]string{"a": "b", "BaseImage": "x"} })
	if err := CheckConfig(base, onlyCopaLabel); err != nil {
		t.Errorf("BaseImage label rejected: %v", err)
	}
	originLabels := setConfig(t, base, func(c *v1.Config) {
		for _, k := range []string{"kind", "name", "digest"} {
			c.Labels["sh.copa.patch.origin."+k] = "x"
		}
		c.Labels["sh.copa.patch.original.chainid"] = "x"
	})
	if err := CheckConfig(base, originLabels); err != nil {
		t.Errorf("Copa's origin labels rejected: %v", err)
	}
	empty, err := mutate.ConfigFile(base, func() *v1.ConfigFile {
		c, _ := base.ConfigFile()
		c = c.DeepCopy()
		c.OSFeatures = []string{}
		return c
	}())
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckConfig(empty, base); err != nil {
		t.Errorf("empty OS features differ from none: %v", err)
	}
	for name, change := range map[string]func(*v1.Config){
		"cmd":         func(c *v1.Config) { c.Cmd = []string{"sh"} },
		"healthcheck": func(c *v1.Config) { c.Healthcheck = &v1.HealthConfig{Test: []string{"CMD", "true"}} },
		"shell":       func(c *v1.Config) { c.Shell = []string{"/bin/bash", "-c"} },
		"onbuild":     func(c *v1.Config) { c.OnBuild = []string{"RUN id"} },
		"argsEscaped": func(c *v1.Config) { c.ArgsEscaped = true },
		"label":       func(c *v1.Config) { c.Labels["a"] = "c" },
		"new label":   func(c *v1.Config) { c.Labels["sh.copa.other"] = "x" },
	} {
		if err := CheckConfig(base, setConfig(t, base, change)); err == nil {
			t.Errorf("%s change accepted", name)
		}
	}
}

func TestTailKeepsTheEnd(t *testing.T) {
	var end tail
	for range 1000 {
		_, _ = end.Write([]byte("0123456789"))
	}
	_, _ = end.Write([]byte("the reason"))
	if len(end) != 1500 || !strings.HasSuffix(string(end), "the reason") {
		t.Fatalf("kept %d bytes: %s", len(end), end[max(0, len(end)-20):])
	}
}

func setConfig(t *testing.T, img v1.Image, f func(*v1.Config)) v1.Image {
	t.Helper()
	cf, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cf = cf.DeepCopy()
	if cf.Config.Labels == nil {
		cf.Config.Labels = map[string]string{}
	}
	f(&cf.Config)
	out, err := mutate.ConfigFile(img, cf)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
