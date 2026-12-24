package controller

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/attest"
	"github.com/sozercan/copacabana/internal/imageref"
	"github.com/sozercan/copacabana/internal/registry"
)

// registryTimeout limits one lookup, so that a registry that stops answering doesn't hold up every other image.
const registryTimeout = time.Minute

// builtFromInterval is how long it's remembered which source a patch under another name was built from.
const builtFromInterval = time.Hour

// errRejected means a patch was read and can't be used: it isn't signed with the key trusted now, its attestation
// doesn't match it, or it doesn't cover a platform that's required now. Reading it again won't change that.
var errRejected = errors.New("patch rejected")

// errOtherSource means a patch was built from another source digest.
var errOtherSource = errors.New("built from another source")

// latestPatch returns the highest-revision patch of a source whose attestation verifies and covers every required
// platform. It returns nil when there is none. A non-nil error with a non-nil patch means newer revisions failed
// verification: something pushed unverifiable content to the patched repository, which is worth an alert.
func (c *Controller) latestPatch(ctx context.Context, src v1alpha1.SourceImageSpec, reference string) (*v1alpha1.PatchRef, error) {
	ctx, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	repo := c.config.patchedRepository(src.Repository)
	tags, err := c.registry.ListTags(ctx, repo)
	if err != nil {
		return nil, err
	}
	// Tags are named after the reference the patch was built for. The same source can be named another way here, by
	// digest instead of tag, so patches under other names count too, but only when there's none under this one:
	// revision numbers of different names can't be compared.
	own := tagBase(reference)
	type revision struct {
		tag    string
		name   int // 0 for this name, 1 for another one
		number int
	}
	var revisions []revision
	for _, tag := range tags {
		base, number, ok := imageref.SplitRevision(tag)
		switch {
		case ok && base == own:
			revisions = append(revisions, revision{tag, 0, number})
		case ok:
			revisions = append(revisions, revision{tag, 1, number})
		}
	}
	slices.SortFunc(revisions, func(a, b revision) int {
		return cmp.Or(a.name-b.name, cmp.Compare(b.number, a.number), strings.Compare(a.tag, b.tag))
	})
	// A bad revision mustn't hide an older good one, so verification continues past failures.
	var rejected []error
	for _, r := range revisions {
		if r.name != 0 && c.isForAnother(ctx, repo+":"+r.tag, src.Digest) {
			continue
		}
		patch, err := c.verifyPatch(ctx, repo+":"+r.tag, r.tag, src.Digest, src.Platforms)
		switch {
		case err == nil && rejected != nil:
			return patch, fmt.Errorf("using %s; ignored newer revisions: %w", r.tag, errors.Join(rejected...))
		case err == nil:
			return patch, nil
		case !errors.Is(err, errOtherSource):
			rejected = append(rejected, err)
		}
	}
	return nil, errors.Join(rejected...)
}

// isForAnother reports whether a tag is known to be a patch of another source. That's remembered: revisions pile up, and
// a source that has no patch, such as one with nothing to fix, goes through those of every tag of its repository each
// time. Don't ask about tags under the source's own name, which is where its next patch appears.
func (c *Controller) isForAnother(ctx context.Context, ref, sourceDigest string) bool {
	builtFrom, err := c.builtFrom.get(ctx, ref, func(ctx context.Context) (string, error) {
		desc, err := c.registry.Get(ctx, ref)
		if err != nil || !desc.MediaType.IsIndex() {
			return "", err
		}
		index, err := v1.ParseIndexManifest(bytes.NewReader(desc.Manifest))
		if err != nil {
			return "", err
		}
		return index.Annotations[v1alpha1.IndexAnnotationSourceDigest], nil
	})
	return err == nil && builtFrom != "" && builtFrom != sourceDigest
}

// recheckPatch verifies a patch that was found earlier. The trusted key can have changed since. The error is errRejected
// if it definitely can't be used, and something else if that couldn't be determined.
func (c *Controller) recheckPatch(ctx context.Context, patch v1alpha1.PatchRef, sourceDigest string, platforms []v1alpha1.PlatformDigest) error {
	ctx, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	_, err := c.verifyPatch(ctx, patch.Ref, patch.Tag, sourceDigest, platforms)
	if registry.IsNotFound(err) || errors.Is(err, errOtherSource) {
		return fmt.Errorf("%w: %s is gone or was built from another source", errRejected, patch.Ref)
	}
	return err
}

// verifyPatch checks the patch at ref, which must have been signed as tag.
func (c *Controller) verifyPatch(ctx context.Context, ref, tag, sourceDigest string, platforms []v1alpha1.PlatformDigest) (*v1alpha1.PatchRef, error) {
	desc, err := c.registry.Get(ctx, ref)
	if err != nil {
		return nil, err
	}
	if !desc.MediaType.IsIndex() {
		return nil, fmt.Errorf("%w: %s is not an index", errRejected, ref)
	}
	index, err := v1.ParseIndexManifest(bytes.NewReader(desc.Manifest))
	if err != nil {
		return nil, err
	}
	if index.Annotations[v1alpha1.IndexAnnotationSourceDigest] != sourceDigest {
		return nil, errOtherSource
	}
	repo, _, _ := strings.Cut(strings.TrimSuffix(ref, ":"+tag), "@")
	digest := desc.Digest.String()
	referrers, err := c.registry.Referrers(ctx, repo+"@"+digest, registry.Attestation)
	if err != nil {
		return nil, err
	}
	var unread error
	for _, r := range referrers {
		envelope, err := c.registry.FetchArtifact(ctx, r, registry.Attestation)
		if err != nil {
			unread = fmt.Errorf("%s: reading an attestation: %w", ref, err)
			continue
		}
		// Candidates are ordered by tag, which anyone with push access can move. The signed tag must be this
		// one, or an older signed index re-tagged with a higher revision would be taken as the newest patch.
		claim, err := attest.Verify(envelope, c.config.PublicKey, digest)
		if err != nil || claim.Source.Digest != sourceDigest || claim.Tag != tag {
			continue
		}
		patch := &v1alpha1.PatchRef{Ref: repo + "@" + digest, Tag: tag, Digest: digest, Revision: claim.Revision}
		for _, p := range claim.Platforms {
			patch.Platforms = append(patch.Platforms, p.PlatformPatch)
		}
		slices.SortFunc(patch.Platforms, func(a, b v1alpha1.PlatformPatch) int { return strings.Compare(a.Platform, b.Platform) })
		return patch, c.checkContents(patch, index, platforms)
	}
	return nil, cmp.Or(unread, fmt.Errorf("%w: %s has no valid attestation from the trusted key", errRejected, ref))
}

// checkContents compares what a patch's attestation says with the index it's about and with the source's platforms.
func (c *Controller) checkContents(patch *v1alpha1.PatchRef, index *v1.IndexManifest, platforms []v1alpha1.PlatformDigest) error {
	for _, p := range patch.Platforms {
		if !slices.ContainsFunc(index.Manifests, func(m v1.Descriptor) bool { return m.Digest.String() == p.PatchedDigest }) {
			return fmt.Errorf("%w: attestation names %s, which isn't in the index", errRejected, p.PatchedDigest)
		}
	}
	if len(index.Manifests) != len(patch.Platforms) {
		return fmt.Errorf("%w: index has %d manifests but the attestation covers %d", errRejected, len(index.Manifests), len(patch.Platforms))
	}
	for _, want := range platforms {
		p := patch.Platform(want.Platform)
		if p == nil && slices.Contains(c.config.Platforms, want.Platform) {
			return fmt.Errorf("%w: patch doesn't cover required platform %s", errRejected, want.Platform)
		}
		if p != nil && p.SourceDigest != want.Digest {
			return fmt.Errorf("%w: attestation says %s was built from %s, source has %s", errRejected, p.Platform, p.SourceDigest, want.Digest)
		}
	}
	return nil
}
