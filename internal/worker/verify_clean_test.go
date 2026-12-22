package worker

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"

	"github.com/sozercan/copacabana/internal/registry"
	"github.com/sozercan/copacabana/internal/trivy"
)

// fakeTrivy is a trivy binary that writes report to the --output file.
func fakeTrivy(t *testing.T, report string) trivy.Scanner {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "trivy")
	script := "#!/bin/sh\nwhile [ $# -gt 0 ]; do [ \"$1\" = --output ] && out=$2; shift; done\ncat > \"$out\" <<'E'\n" + report + "\nE\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return trivy.Scanner{Binary: bin}
}

// A platform nobody patched goes into the index as its source image, if a fresh scan finds nothing to fix.
func TestVerifyPlatformWithNothingToFix(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(ggcrregistry.New())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	reg := registry.New([]string{host})
	img, err := random.Image(64, 2)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := img.Digest()
	if err := reg.WriteImage(ctx, host+"/src@"+digest.String(), img); err != nil {
		t.Fatal(err)
	}
	spec := VerifySpec{SourceRepository: host + "/src"}
	p := VerifyPlatform{Platform: "linux/arm64", SourceDigest: digest.String()}
	for name, tc := range map[string]struct{ report, err string }{
		"clean":   {`{"Metadata":{"OS":{"Family":"alpine"}}}`, ""},
		"no OS":   {`{}`, "no OS packages"},
		"fixable": {`{"Metadata":{"OS":{"Family":"alpine"}},"Results":[{"Class":"os-pkgs","Vulnerabilities":[{"VulnerabilityID":"CVE-1","PkgName":"zlib","FixedVersion":"2"}]}]}`, "wasn't patched"},
	} {
		rec, got, err := verifyPlatform(ctx, reg, fakeTrivy(t, tc.report), spec, p)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: err = %v, want %q", name, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if d, _ := got.Digest(); d != digest || rec.PatchedDigest != digest.String() {
			t.Errorf("%s: record %+v, image %s", name, rec, d)
		}
	}
}
