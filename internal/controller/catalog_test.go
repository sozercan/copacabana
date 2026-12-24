package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/types"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/attest"
	"github.com/sozercan/copacabana/internal/registry"
)

const (
	catalogSourceRepo   = "kind-registry:5000/library/nginx"
	catalogSourceDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	catalogPlatformSrc  = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	catalogReference    = catalogSourceRepo + ":1.25.3-alpine"
)

type catalogFixture struct {
	t    *testing.T
	ctx  context.Context
	reg  *registry.Client
	cat  *Controller
	repo string
	key  ed25519.PrivateKey

	count func(*http.Request) // sees every request, if set
}

func newCatalogFixture(t *testing.T) *catalogFixture {
	t.Helper()
	f := &catalogFixture{}
	store := referrersArtifactType(ggcrregistry.New(ggcrregistry.WithReferrersSupport(true), ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.count != nil {
			f.count(r)
		}
		store.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{PatchedPrefix: host + "/patched", Platforms: []string{"linux/amd64"}, PublicKey: pub}
	reg := registry.New(host)
	*f = catalogFixture{
		t: t, ctx: context.Background(), reg: reg, key: priv,
		cat:  New(nil, nil, cfg, reg, events.NewFakeRecorder(100)),
		repo: cfg.patchedRepository(catalogSourceRepo),
	}
	return f
}

// referrersArtifactType works around go-containerregistry's test registry, which reports a referrer's config
// media type as its artifactType instead of the manifest's artifactType (OCI 1.1; Zot gets this right). Every
// referrer in these tests is an attestation.
func referrersArtifactType(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/referrers/") {
			h.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		body := strings.ReplaceAll(rec.Body.String(), `"artifactType":"`+registry.EmptyConfigMediaType+`"`,
			`"artifactType":"`+registry.Attestation.ArtifactType+`"`)
		maps.Copy(w.Header(), rec.Header())
		w.Header().Del("Content-Length")
		w.WriteHeader(rec.Code)
		_, _ = w.Write([]byte(body))
	})
}

// publish pushes a signed patch the way the verify Job does and returns its index digest.
func (f *catalogFixture) publish(rev int) string {
	f.t.Helper()
	img, err := random.Image(64, 2)
	if err != nil {
		f.t.Fatal(err)
	}
	imgDigest, _ := img.Digest()
	if err := f.reg.Push(f.ctx, f.repo+"@"+imgDigest.String(), img); err != nil {
		f.t.Fatal(err)
	}
	idx := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, types.OCIImageIndex), mutate.IndexAddendum{
		Add: img, MediaType: types.OCIManifestSchema1, Platform: &v1.Platform{OS: "linux", Architecture: "amd64"},
	})
	idx = mutate.Annotations(idx, map[string]string{
		v1alpha1.IndexAnnotationSourceDigest: catalogSourceDigest,
		v1alpha1.IndexAnnotationRevision:     strconv.Itoa(rev),
	}).(v1.ImageIndex)
	digest, _ := idx.Digest()
	size, _ := idx.Size()
	if err := f.reg.Push(f.ctx, f.repo+"@"+digest.String(), idx); err != nil {
		f.t.Fatal(err)
	}
	tag := fmt.Sprintf("1.25.3-alpine-%d", rev)
	record := attest.PlatformRecord{Platform: "linux/amd64", SourceDigest: catalogPlatformSrc, PatchedDigest: imgDigest.String()}
	env, err := attest.Sign(f.repo, digest.Hex, attest.Predicate{
		Source:   attest.Source{Name: catalogReference, Digest: catalogSourceDigest},
		Revision: rev, Tag: tag, Platforms: []attest.PlatformRecord{record},
	}, f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.reg.PushArtifact(f.ctx, f.repo, registry.Attestation, env,
		&v1.Descriptor{MediaType: types.OCIImageIndex, Digest: digest, Size: size}, nil); err != nil {
		f.t.Fatal(err)
	}
	f.tag(tag, digest.String())
	return digest.String()
}

func (f *catalogFixture) tag(tag, digest string) {
	f.t.Helper()
	desc, err := f.reg.Get(f.ctx, f.repo+"@"+digest)
	if err != nil {
		f.t.Fatal(err)
	}
	idx, err := desc.ImageIndex()
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.reg.Push(f.ctx, f.repo+":"+tag, idx); err != nil {
		f.t.Fatal(err)
	}
}

func (f *catalogFixture) latest() (*v1alpha1.PatchRef, error) {
	return f.latestOf(catalogSourceDigest, catalogReference)
}

func (f *catalogFixture) latestOf(sourceDigest, reference string) (*v1alpha1.PatchRef, error) {
	return f.cat.latestPatch(f.ctx, v1alpha1.SourceImageSpec{Repository: catalogSourceRepo, Digest: sourceDigest,
		Platforms: []v1alpha1.PlatformDigest{{Platform: "linux/amd64", Digest: catalogPlatformSrc}}}, reference)
}

// An older signed patch re-tagged with a higher revision must not replace the newest signed one.
func TestCatalogIgnoresRetaggedOlderPatch(t *testing.T) {
	f := newCatalogFixture(t)
	first := f.publish(1)
	second := f.publish(2)
	if ref, err := f.latest(); err != nil || ref == nil || ref.Digest != second {
		t.Fatalf("latest = %+v, %v; want revision 2 (%s)", ref, err, second)
	}

	f.tag("1.25.3-alpine-3", first)
	ref, err := f.latest()
	if ref == nil || ref.Digest != second || ref.Revision != 2 {
		t.Fatalf("latest after re-tag = %+v; want revision 2 (%s)", ref, second)
	}
	if err == nil || !strings.Contains(err.Error(), "1.25.3-alpine-3") {
		t.Fatalf("want an error naming the re-tagged revision, got %v", err)
	}
}

// A tag with a revision nobody could have published is reported, not ignored.
func TestCatalogReportsImpossibleRevision(t *testing.T) {
	f := newCatalogFixture(t)
	good := f.publish(1)
	f.tag("1.25.3-alpine-99999999999999999999", good)
	if ref, err := f.latest(); ref == nil || ref.Digest != good || err == nil || !strings.Contains(err.Error(), "99999999999999999999") {
		t.Fatalf("latest = %+v, %v", ref, err)
	}
}

// A patch built for a tag also serves workloads that name the same source by digest, unless one exists for that name.
func TestCatalogFindsPatchUnderAnotherName(t *testing.T) {
	f := newCatalogFixture(t)
	byDigest := func(digest string) (*v1alpha1.PatchRef, error) {
		return f.latestOf(digest, catalogSourceRepo+"@"+digest)
	}
	f.publish(1)
	want := f.publish(2)
	if ref, err := byDigest(catalogSourceDigest); err != nil || ref == nil || ref.Digest != want {
		t.Fatalf("by digest = %+v, %v; want %s", ref, err, want)
	}
	if ref, err := byDigest(catalogPlatformSrc); err != nil || ref != nil {
		t.Fatalf("another source got %+v, %v", ref, err)
	}
}

// A source without a patch doesn't read every other source's patches again each time, but sees its own as soon as it's there.
func TestCatalogRemembersOtherSources(t *testing.T) {
	f := newCatalogFixture(t)
	for i := range 5 {
		f.publish(i + 1)
	}
	var reads atomic.Int32
	f.count = func(r *http.Request) {
		if strings.Contains(r.URL.Path, "/manifests/") {
			reads.Add(1)
		}
	}
	other := catalogSourceRepo + ":1.26.0"
	for i, want := range []int32{10, 0} { // asked what it's for, and then checked, the first time
		reads.Store(0)
		if ref, err := f.latestOf(catalogPlatformSrc, other); ref != nil || err != nil || reads.Load() > want {
			t.Errorf("pass %d: %+v, %v after %d reads, want at most %d", i, ref, err, reads.Load(), want)
		}
	}
	if ref, err := f.latestOf(catalogSourceDigest, other); err != nil || ref == nil || ref.Revision != 5 {
		t.Errorf("the source they are for: %+v, %v", ref, err)
	}
	digest := f.publish(6)
	if ref, err := f.latest(); err != nil || ref == nil || ref.Digest != digest {
		t.Errorf("new patch: %+v, %v", ref, err)
	}
}

// A candidate that waited for approval while the signing key was replaced isn't selected.
func TestCandidateRecheckedBeforeSelection(t *testing.T) {
	f := newCatalogFixture(t)
	f.publish(1)
	cand, err := f.latest()
	if err != nil {
		t.Fatal(err)
	}
	rotated, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	trusted := f.cat.config.PublicKey
	// Not covering a platform that became required is just as final.
	f.cat.config.Platforms = []string{"linux/amd64", "linux/arm64"}
	more := []v1alpha1.PlatformDigest{{Platform: "linux/amd64", Digest: catalogPlatformSrc}, {Platform: "linux/arm64", Digest: catalogSourceDigest}}
	if err := f.cat.recheckPatch(f.ctx, *cand, catalogSourceDigest, more); !errors.Is(err, errRejected) {
		t.Errorf("missing platform: %v", err)
	}
	for _, tc := range []struct {
		name string
		key  ed25519.PublicKey
		want v1alpha1.RolloutPhase
	}{{"rotated", rotated, v1alpha1.RolloutSuperseded}, {"trusted", trusted, v1alpha1.RolloutSelecting}} {
		f.cat.config.PublicKey = tc.key
		r := newController(t)
		admit(r, "", apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "probe", nil))
		r.recheck = f.cat.recheckPatch
		ro := rollout()
		ro.Spec = v1alpha1.PatchRolloutSpec{Source: catalogReference, SourceDigest: catalogSourceDigest, Candidate: *cand}
		ro.Status.Phase = v1alpha1.RolloutSelecting
		if err := step(r, ro); err != nil || ro.Status.Phase != tc.want {
			t.Errorf("%s: %s, %v", tc.name, ro.Status.Phase, err)
		}
	}
}

// Builds the cache doesn't show yet count toward the limit, and a source doesn't get a second one.
func TestBuildLimitWithStaleCache(t *testing.T) {
	api := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	stale := interceptor.NewClient(api, interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return nil },
	})
	r := New(stale, api, &Config{MaxConcurrentBuilds: 2, BuilderNamespace: "copa-builder"}, nil, events.NewFakeRecorder(100))
	for i, want := range []bool{true, true, true, false} { // a, a again, b, then c over the limit
		si := &v1alpha1.SourceImage{Name: []string{"a", "a", "b", "c"}[i]}
		si.Status.References = []string{catalogReference}
		p := newPass(r)
		if building := p.schedule(si, nil); p.err != nil || building != want {
			t.Errorf("%s: building %v, %v; want %v", si.Name, building, p.err, want)
		}
		p.release()
	}
	if created := len(list[v1alpha1.PatchBuildList](newPass(r), api).Items); created != 2 {
		t.Errorf("created %d builds, want 2", created)
	}
}

// Without a trusted key (report-only mode), patches don't verify; they don't panic.
func TestCatalogWithoutKey(t *testing.T) {
	f := newCatalogFixture(t)
	f.publish(1)
	f.cat.config.PublicKey = nil
	if ref, err := f.latest(); ref != nil || err == nil {
		t.Fatalf("latest = %+v, %v; want nothing verified", ref, err)
	}
}

// After a signing-key rotation, the persisted current patch no longer verifies. It must not be offered to a
// newly opted-in namespace or used as the baseline of the next build.
func TestRotatedKeyCurrentNotOffered(t *testing.T) {
	f := newCatalogFixture(t)
	digest := f.publish(1)
	old, err := f.latest()
	if err != nil || old == nil || old.Digest != digest {
		t.Fatalf("setup: %+v, %v", old, err)
	}
	rotated, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f.cat.config.PublicKey = rotated
	f.cat.config.Mode = ModeBuilder
	f.cat.config.BuilderNamespace = "copa-builder"
	f.cat.config.MaxConcurrentBuilds = 1
	f.cat.config.RescanInterval = time.Hour

	si := &v1alpha1.SourceImage{
		Name: "nginx-src",
		Spec: v1alpha1.SourceImageSpec{
			Repository: catalogSourceRepo, Digest: catalogSourceDigest,
			Platforms: []v1alpha1.PlatformDigest{{Platform: "linux/amd64", Digest: catalogPlatformSrc}},
		},
		Status: v1alpha1.SourceImageStatus{
			References: []string{catalogReference},
			UsedBy:     []v1alpha1.WorkloadRef{{Namespace: "new-team", Name: "web", Reference: catalogReference}},
			Current:    old,
		},
	}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(si).WithStatusSubresource(si).Build()
	r := New(c, c, f.cat.config, f.reg, events.NewFakeRecorder(100))
	if _, err := reconcileStatus(r, (*pass).stepSource)(f.ctx, request("", si.Name)); err != nil {
		t.Fatal(err)
	}

	var ros v1alpha1.PatchRolloutList
	if err := c.List(f.ctx, &ros); err != nil {
		t.Fatal(err)
	}
	if len(ros.Items) != 0 {
		t.Fatalf("rollout created for a patch that no longer verifies: %+v", ros.Items[0].Spec.Candidate)
	}
	var builds v1alpha1.PatchBuildList
	if err := c.List(f.ctx, &builds); err != nil {
		t.Fatal(err)
	}
	if len(builds.Items) != 1 || builds.Items[0].Spec.Baseline != nil {
		t.Fatalf("want one build without a baseline, got %+v", builds.Items)
	}
	var got v1alpha1.SourceImage
	if err := c.Get(f.ctx, k8stypes.NamespacedName{Name: si.Name}, &got); err != nil {
		t.Fatal(err)
	}
	if cond := meta.FindStatusCondition(got.Status.Conditions, "Ready"); cond == nil || cond.Reason != "Unverified" {
		t.Fatalf("Ready condition = %+v, want Unverified", cond)
	}
}
