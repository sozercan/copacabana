// Package registry wraps go-containerregistry for the operations the controller and worker need:
// resolving tags, listing patched revisions, and pushing and reading OCI artifacts with subjects.
package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/sozercan/copacabana/api/v1alpha1"
)

// EmptyConfigMediaType is the config of the artifacts this project writes.
const EmptyConfigMediaType = "application/vnd.oci.empty.v1+json"

// Kind is a kind of artifact this project writes: its artifact type and the media type of its one blob.
type Kind struct {
	ArtifactType string
	MediaType    types.MediaType
	// limit is the largest blob FetchArtifact reads. The controller reads attestations, with little memory and before
	// anything about them is trusted. Jobs read reports and VEX documents, which can list thousands of findings.
	limit int64
}

// The kinds of artifacts.
var (
	Report      = Kind{"application/vnd.copa.trivy-report.v1+json", "application/vnd.aquasec.trivy.report.v1+json", 512 << 20}
	VEX         = Kind{"application/vnd.openvex.v1+json", "application/vnd.openvex.v1+json", 512 << 20}
	Attestation = Kind{"application/vnd.copa.patch-attestation.v1+dsse", "application/vnd.dsse.envelope.v1+json", 8 << 20}
)

// Client talks to registries. Hosts listed as insecure are reached over plain HTTP.
type Client struct {
	insecure []string
}

// New returns a client. insecure lists registry hosts (host:port) to reach over plain HTTP, separated by commas.
func New(insecure string) *Client {
	return &Client{insecure: strings.FieldsFunc(insecure, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })}
}

// Insecure reports whether a reference is on a registry that's configured for plain HTTP.
func (c *Client) Insecure(ref string) bool {
	host, _, ok := strings.Cut(ref, "/")
	return ok && slices.Contains(c.insecure, host)
}

func (c *Client) nameOptions(ref string) []name.Option {
	if c.Insecure(ref) {
		return []name.Option{name.Insecure}
	}
	return nil
}

func options(ctx context.Context) []remote.Option {
	return []remote.Option{remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain)}
}

func hasStatus(err error, codes ...int) bool {
	terr, ok := errors.AsType[*transport.Error](err)
	return ok && slices.Contains(codes, terr.StatusCode)
}

// IsNotFound reports whether err is a registry 404.
func IsNotFound(err error) bool { return hasStatus(err, http.StatusNotFound) }

// Get fetches a descriptor.
func (c *Client) Get(ctx context.Context, ref string) (*remote.Descriptor, error) {
	r, err := name.ParseReference(ref, c.nameOptions(ref)...)
	if err != nil {
		return nil, err
	}
	return remote.Get(r, options(ctx)...)
}

// Image fetches an image.
func (c *Client) Image(ctx context.Context, ref string) (v1.Image, error) {
	desc, err := c.Get(ctx, ref)
	if err != nil {
		return nil, err
	}
	return desc.Image()
}

// Push writes an image or index to ref, with everything it refers to.
func (c *Client) Push(ctx context.Context, ref string, content remote.Taggable) error {
	r, err := name.ParseReference(ref, c.nameOptions(ref)...)
	if err != nil {
		return err
	}
	return remote.Push(r, content, options(ctx)...)
}

// Public reports whether ref can be read without credentials. Call it after the reference resolved with
// credentials: a 401, 403 or 404 then means the content is private (some registries hide private repositories
// behind a 404). Other failures, such as rate limits, are returned as errors.
func (c *Client) Public(ctx context.Context, ref string) (bool, error) {
	r, err := name.ParseReference(ref, c.nameOptions(ref)...)
	if err != nil {
		return false, err
	}
	_, err = remote.Head(r, remote.WithContext(ctx), remote.WithAuth(authn.Anonymous))
	if hasStatus(err, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Resolved is a reference resolved to content.
type Resolved struct {
	Digest string
	// At is when the registry said so.
	At time.Time
	// Platforms are the platform manifests that match the wanted platforms.
	Platforms []v1alpha1.PlatformDigest
	// Available lists every real platform in the source, wanted or not.
	Available []string
}

// Resolve resolves a reference to its digest and the manifest digests of the wanted platforms.
func (c *Client) Resolve(ctx context.Context, ref string, want []string) (*Resolved, error) {
	desc, err := c.Get(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("resolving %s: %w", ref, err)
	}
	manifests, err := platformManifests(desc)
	if err != nil {
		return nil, err
	}
	out := &Resolved{Digest: desc.Digest.String(), At: time.Now()}
	for _, m := range manifests {
		if m.Platform == nil || m.Platform.OS == "unknown" {
			continue // attestation manifests and similar
		}
		p := PlatformString(m.Platform)
		out.Available = append(out.Available, p)
		if slices.Contains(want, p) {
			out.Platforms = append(out.Platforms, v1alpha1.PlatformDigest{Platform: p, Digest: m.Digest.String()})
		}
	}
	return out, nil
}

// platformManifests lists an index's manifests, or an image as if it were in an index.
func platformManifests(desc *remote.Descriptor) ([]v1.Descriptor, error) {
	if desc.MediaType.IsIndex() {
		im, err := v1.ParseIndexManifest(bytes.NewReader(desc.Manifest))
		if err != nil {
			return nil, err
		}
		return im.Manifests, nil
	}
	img, err := desc.Image()
	if err != nil {
		return nil, err
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	return []v1.Descriptor{{Digest: desc.Digest, Platform: &v1.Platform{OS: cfg.OS, Architecture: cfg.Architecture, Variant: cfg.Variant}}}, nil
}

// PlatformString formats a platform as os/arch[/variant]. Default variants are dropped the way containerd
// normalizes them, so an index entry for arm64/v8 matches a configured linux/arm64.
func PlatformString(p *v1.Platform) string {
	s := strings.TrimSuffix(p.OS+"/"+p.Architecture+"/"+p.Variant, "/")
	if p.Architecture == "arm64" {
		return strings.TrimSuffix(s, "/v8")
	}
	return s
}

// ParsePlatform parses os/arch[/variant].
func ParsePlatform(s string) (*v1.Platform, error) {
	parts := strings.Split(s, "/")
	if len(parts) < 2 || len(parts) > 3 {
		return nil, fmt.Errorf("invalid platform %q", s)
	}
	return &v1.Platform{OS: parts[0], Architecture: parts[1], Variant: strings.Join(parts[2:], "")}, nil
}

// ListTags lists the tags in a repository. A missing repository has no tags.
func (c *Client) ListTags(ctx context.Context, repo string) ([]string, error) {
	r, err := name.NewRepository(repo, c.nameOptions(repo)...)
	if err != nil {
		return nil, err
	}
	tags, err := remote.List(r, options(ctx)...)
	unknown := func(d transport.Diagnostic) bool { return d.Code == transport.NameUnknownErrorCode }
	if terr, ok := errors.AsType[*transport.Error](err); ok && (IsNotFound(err) || slices.ContainsFunc(terr.Errors, unknown)) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("listing tags of %s: %w", repo, err)
	}
	return tags, nil
}

type rawManifest []byte

func (r rawManifest) RawManifest() ([]byte, error)        { return r, nil }
func (r rawManifest) MediaType() (types.MediaType, error) { return types.OCIManifestSchema1, nil }

// PushArtifact pushes a single-blob OCI artifact to repo and returns its pinned reference.
// If subject is set, the artifact is a referrer of that manifest.
func (c *Client) PushArtifact(ctx context.Context, repo string, kind Kind, data []byte, subject *v1.Descriptor, annotations map[string]string) (string, error) {
	r, err := name.NewRepository(repo, c.nameOptions(repo)...)
	if err != nil {
		return "", err
	}
	m := v1.Manifest{SchemaVersion: 2, MediaType: types.OCIManifestSchema1, ArtifactType: kind.ArtifactType, Subject: subject, Annotations: annotations}
	if m.Config, err = upload(ctx, r, []byte("{}"), EmptyConfigMediaType); err != nil {
		return "", err
	}
	blob, err := upload(ctx, r, data, kind.MediaType)
	if err != nil {
		return "", err
	}
	m.Layers = []v1.Descriptor{blob}
	raw, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	digest, _, err := v1.SHA256(bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	target := r.Digest(digest.String())
	if err := remote.Put(target, rawManifest(raw), options(ctx)...); err != nil {
		return "", fmt.Errorf("pushing artifact to %s: %w", repo, err)
	}
	return target.Name(), nil
}

func upload(ctx context.Context, repo name.Repository, data []byte, mt types.MediaType) (v1.Descriptor, error) {
	blob := static.NewLayer(data, mt)
	if err := remote.WriteLayer(repo, blob, options(ctx)...); err != nil {
		return v1.Descriptor{}, fmt.Errorf("uploading blob to %s: %w", repo, err)
	}
	digest, err := blob.Digest()
	return v1.Descriptor{MediaType: mt, Digest: digest, Size: int64(len(data))}, err
}

// FetchArtifact returns the blob of an artifact, which must be named by digest. It fails if the blob is larger than its kind allows.
func (c *Client) FetchArtifact(ctx context.Context, ref string, kind Kind) ([]byte, error) {
	pinned, err := name.NewDigest(ref, c.nameOptions(ref)...)
	if err != nil {
		return nil, err
	}
	desc, err := c.Get(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("fetching artifact %s: %w", ref, err)
	}
	m, err := v1.ParseManifest(bytes.NewReader(desc.Manifest))
	if err != nil {
		return nil, err
	}
	if len(m.Layers) == 0 {
		return nil, fmt.Errorf("artifact %s has no blobs", ref)
	}
	// Not through desc.Image(), whose layers also follow URLs in the manifest, which can't be trusted yet.
	layer, err := remote.Layer(pinned.Context().Digest(m.Layers[0].Digest.String()), options(ctx)...)
	if err != nil {
		return nil, err
	}
	blob, err := layer.Compressed()
	if err != nil {
		return nil, err
	}
	defer func() { _ = blob.Close() }()
	data, err := io.ReadAll(io.LimitReader(blob, kind.limit+1))
	if err == nil && int64(len(data)) > kind.limit {
		return nil, fmt.Errorf("artifact %s is larger than %d bytes", ref, kind.limit)
	}
	return data, err
}

// Referrers returns the pinned references of the artifacts of a kind that refer to a pinned manifest.
func (c *Client) Referrers(ctx context.Context, pinned string, kind Kind) ([]string, error) {
	d, err := name.NewDigest(pinned, c.nameOptions(pinned)...)
	if err != nil {
		return nil, err
	}
	idx, err := remote.Referrers(d, options(ctx)...)
	if err != nil {
		return nil, fmt.Errorf("listing referrers of %s: %w", pinned, err)
	}
	im, err := idx.IndexManifest()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range im.Manifests {
		if m.ArtifactType == kind.ArtifactType {
			out = append(out, d.Context().Digest(m.Digest.String()).Name())
		}
	}
	return out, nil
}
