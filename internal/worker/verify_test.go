package worker

import (
	"context"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/attest"
	"github.com/sozercan/copacabana/internal/registry"
)

const vulnerable = `{"Metadata":{"OS":{"Family":"alpine"}},"Results":[{"Class":"os-pkgs","Vulnerabilities":[{"VulnerabilityID":"CVE-1","PkgName":"zlib","FixedVersion":"2"}]}]}`

// Verify publishes a good patch as the next revision with an attestation that names it, and nothing for a bad one.
func TestVerifyPublishes(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.WithReferrersSupport(true), ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	reg := registry.New(host)
	push := func(ref string, img v1.Image) string {
		t.Helper()
		if err := reg.Push(ctx, ref, img); err != nil {
			t.Fatal(err)
		}
		d, err := img.Digest()
		if err != nil {
			t.Fatal(err)
		}
		return d.String()
	}
	src, err := random.Image(64, 2)
	if err != nil {
		t.Fatal(err)
	}
	extra, err := random.Layer(64, types.DockerLayer)
	if err != nil {
		t.Fatal(err)
	}
	patched, err := mutate.AppendLayers(src, extra)
	if err != nil {
		t.Fatal(err)
	}
	other, err := random.Image(64, 3)
	if err != nil {
		t.Fatal(err)
	}
	source := push(host+"/src:1.0.0", src)
	good, bad := push(host+"/staging:good", patched), push(host+"/staging:bad", other)
	push(host+"/patched:1.0.0-6", src) // an earlier revision

	keys := t.TempDir()
	if err := attest.GenerateKey(keys); err != nil {
		t.Fatal(err)
	}
	w := Worker{Registry: reg, Keys: keys, TrivyBin: fakeTrivy(t, vulnerable)}
	scan, err := w.Scan(ctx, ScanTask{Image: host + "/src@" + source, ReportRepo: host + "/reports"})
	if err != nil || scan.Fixable != 1 || scan.OSFamily != "alpine" {
		t.Fatalf("scan: %+v, %v", scan, err)
	}
	vex, err := reg.PushArtifact(ctx, host+"/staging", registry.VEX,
		[]byte(`{"statements":[{"vulnerability":{"name":"CVE-1"},"status":"fixed","products":[{"subcomponents":[{"@id":"pkg:apk/alpine/zlib@1"}]}]}]}`), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	verify := func(staged, report string) (*v1alpha1.PatchRef, error) {
		w.TrivyBin = fakeTrivy(t, report)
		return w.Verify(ctx, VerifyTask{
			SourceRepository: host + "/src", SourceDigest: source, SourceReference: host + "/src:1.0.0", TagBase: "1.0.0", PatchedRepository: host + "/patched",
			Platforms: []v1alpha1.PlatformBuild{{Platform: "linux/amd64", SourceDigest: source, StagedRef: host + "/staging@" + staged, ReportRef: scan.ReportRef, VEXRef: vex}},
		})
	}
	const clean = `{"Metadata":{"OS":{"Family":"alpine"}}}`
	for name, tc := range map[string]struct{ staged, report, err string }{
		"replaced layers": {bad, clean, "layer check"},
		"nothing fixed":   {good, vulnerable, "still present"},
		"no OS":           {good, `{}`, "scans as"},
	} {
		if _, err := verify(tc.staged, tc.report); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if tags, err := reg.ListTags(ctx, host+"/patched"); err != nil || len(tags) != 1 {
		t.Fatalf("a patch that fails verification was tagged: %v, %v", tags, err)
	}

	// Trivy gets the image that was checked by digest, even if the build named it by a tag that can move.
	w.TrivyBin = filepath.Join(t.TempDir(), "trivy")
	script := "#!/bin/sh\nfor image; do :; done\ncase $image in */staging@" + good + ") exit 3 ;; *) exit 4 ;; esac\n"
	if err := os.WriteFile(w.TrivyBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	byTag := v1alpha1.PlatformBuild{Platform: "linux/amd64", SourceDigest: source, StagedRef: host + "/staging:good", ReportRef: scan.ReportRef, VEXRef: vex}
	if _, err := w.verifyPlatform(ctx, VerifyTask{SourceRepository: host + "/src"}, byTag); err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("Trivy didn't get the pinned image: %v", err)
	}

	patch, err := verify(good, clean)
	if err != nil {
		t.Fatal(err)
	}
	if patch.Tag != "1.0.0-7" || patch.Revision != 7 || patch.Ref != host+"/patched@"+patch.Digest || patch.Platform("linux/amd64").PatchedDigest != good {
		t.Errorf("patch = %+v", patch)
	}
	if tagged, err := reg.Get(ctx, host+"/patched:1.0.0-7"); err != nil || tagged.Digest.String() != patch.Digest {
		t.Errorf("tag points to %v, %v", tagged, err)
	}
	public, err := attest.ReadPublicKey(filepath.Join(keys, "signing.pub"))
	if err != nil {
		t.Fatal(err)
	}
	// The test registry reports a referrer's config type as its artifact type, unlike real ones.
	referrers, err := reg.Referrers(ctx, patch.Ref, registry.Kind{ArtifactType: registry.EmptyConfigMediaType})
	if err != nil || len(referrers) != 1 {
		t.Fatalf("referrers %v, %v", referrers, err)
	}
	envelope, err := reg.FetchArtifact(ctx, referrers[0], registry.Attestation)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := attest.Verify(envelope, public, patch.Digest)
	if err != nil || claim.Tag != patch.Tag || claim.Source.Digest != source || claim.Platforms[0].Fixed[0] != "CVE-1/zlib" {
		t.Errorf("attestation %+v, %v", claim, err)
	}
}
