package controller

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/attest"
	"github.com/sozercan/copacabana/internal/registry"
)

// registryTimeout limits one lookup, so that a registry that stops answering doesn't hold up every other image.
const registryTimeout = time.Minute

// Catalog finds verified patches in the patched repository.
type Catalog struct {
	Registry *registry.Client
	Config   *Config
}

// patchTag splits a patched tag into the source's name and the revision.
var patchTag = regexp.MustCompile(`^(.+)-(\d+)$`)

// Latest returns the highest-revision patch built from sourceDigest whose attestation verifies
// and covers every required platform. It returns nil when there is none. A non-nil error with a non-nil
// patch means newer revisions failed verification.
func (c *Catalog) Latest(ctx context.Context, sourceRepo, sourceDigest, reference string, sourcePlatforms []v1alpha1.PlatformDigest) (*v1alpha1.PatchRef, error) {
	ctx, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	repo := c.Config.PatchedRepository(sourceRepo)
	tags, err := c.Registry.ListTags(ctx, repo)
	if err != nil {
		return nil, err
	}
	// Tags are named after the reference the patch was built for. The same source can be named another way here, by
	// digest instead of tag, so patches under other names count too, but only when there's none under this one:
	// revision numbers of different names can't be compared.
	own := TagBase(reference)
	type cand struct {
		tag string
		own bool
		rev int
	}
	var cands []cand
	for _, t := range tags {
		if m := patchTag.FindStringSubmatch(t); m != nil {
			n, _ := strconv.Atoi(m[2])
			cands = append(cands, cand{t, m[1] == own, n})
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.own != b.own {
			return a.own
		}
		if a.rev != b.rev {
			return a.rev > b.rev
		}
		return a.tag < b.tag
	})

	// A bad revision mustn't hide an older good one, so verification continues past failures. When an older
	// revision verifies, it's returned along with an error naming the newer revisions that didn't: something
	// pushed unverifiable content to the patched repository, which is worth an alert.
	var rejected []error
	for _, cd := range cands {
		ref, err := c.verify(ctx, repo, cd.tag, sourceDigest, sourcePlatforms)
		if err != nil {
			rejected = append(rejected, err)
			continue
		}
		if ref != nil {
			if len(rejected) > 0 {
				return ref, fmt.Errorf("using %s; ignored newer revisions: %w", cd.tag, errors.Join(rejected...))
			}
			return ref, nil
		}
	}
	return nil, errors.Join(rejected...)
}

// errRejected means a patch was read and can't be used: it isn't signed with the key trusted now, its attestation
// doesn't match it, or it doesn't cover a platform that's required now. Reading it again won't change that.
var errRejected = errors.New("patch rejected")

// Recheck verifies a patch that was found earlier. The trusted key can have changed since. The error is errRejected
// if it definitely can't be used, and something else if that couldn't be determined.
func (c *Catalog) Recheck(ctx context.Context, patch v1alpha1.PatchRef, sourceDigest string, sourcePlatforms []v1alpha1.PlatformDigest) error {
	ctx, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	repo := attest.SubjectName(patch.Ref)
	ref, err := c.verifyAt(ctx, repo, repo+"@"+patch.Digest, patch.Tag, sourceDigest, sourcePlatforms)
	if registry.IsNotFound(err) || err == nil && ref == nil {
		return fmt.Errorf("%w: %s is gone or was built from another source", errRejected, patch.Ref)
	}
	return err
}

// verify checks one patched tag. It returns nil, nil if the tag was built from a different source digest.
func (c *Catalog) verify(ctx context.Context, repo, tag, sourceDigest string, sourcePlatforms []v1alpha1.PlatformDigest) (*v1alpha1.PatchRef, error) {
	return c.verifyAt(ctx, repo, repo+":"+tag, tag, sourceDigest, sourcePlatforms)
}

// verifyAt checks the patch at a reference, which must have been signed as tag.
func (c *Catalog) verifyAt(ctx context.Context, repo, at, tag, sourceDigest string, sourcePlatforms []v1alpha1.PlatformDigest) (*v1alpha1.PatchRef, error) {
	desc, err := c.Registry.Get(ctx, at)
	if err != nil {
		return nil, err
	}
	if !desc.MediaType.IsIndex() {
		return nil, fmt.Errorf("%w: %s:%s is not an index", errRejected, repo, tag)
	}
	idx, err := desc.ImageIndex()
	if err != nil {
		return nil, err
	}
	im, err := idx.IndexManifest()
	if err != nil {
		return nil, err
	}
	if im.Annotations[v1alpha1.IndexAnnotationSourceDigest] != sourceDigest {
		return nil, nil
	}
	pinned := repo + "@" + desc.Digest.String()

	refs, err := c.Registry.Referrers(ctx, pinned, registry.ArtifactTypeAttestation)
	if err != nil {
		return nil, err
	}
	var unread error
	for _, r := range refs {
		env, err := c.Registry.FetchArtifact(ctx, repo+"@"+r.Digest.String(), registry.MaxAttestation)
		if err != nil {
			unread = err
			continue
		}
		st, err := attest.Verify(env, c.Config.PublicKey)
		if err != nil {
			continue
		}
		if d, err := st.SubjectDigest(); err != nil || d != desc.Digest.String() {
			continue
		}
		if st.Predicate.Source.Digest != sourceDigest {
			continue
		}
		// Candidates are ordered by tag, which anyone with push access can move. The signed tag must be this
		// one, or an older signed index re-tagged with a higher revision would be taken as the newest patch.
		if st.Predicate.Tag != tag {
			continue
		}
		ref, err := patchRefFromStatement(st, pinned, desc.Digest.String(), im.Manifests, sourcePlatforms, c.Config.Platforms)
		if err != nil {
			return nil, err
		}
		return ref, nil
	}
	if unread != nil {
		return nil, fmt.Errorf("%s:%s: reading an attestation: %w", repo, tag, unread)
	}
	return nil, fmt.Errorf("%w: %s:%s has no valid attestation from the trusted key", errRejected, repo, tag)
}

func patchRefFromStatement(st *attest.Statement, pinned, digest string, manifests []v1.Descriptor, sourcePlatforms []v1alpha1.PlatformDigest, required []string) (*v1alpha1.PatchRef, error) {
	inIndex := map[string]bool{}
	for _, m := range manifests {
		inIndex[m.Digest.String()] = true
	}
	srcByPlatform := map[string]string{}
	for _, p := range sourcePlatforms {
		srcByPlatform[p.Platform] = p.Digest
	}
	ref := &v1alpha1.PatchRef{Ref: pinned, Tag: st.Predicate.Tag, Digest: digest, Revision: st.Predicate.Revision}
	covered := map[string]bool{}
	for _, p := range st.Predicate.Platforms {
		if !inIndex[p.PatchedDigest] {
			return nil, fmt.Errorf("%w: attestation names %s, which isn't in the index", errRejected, p.PatchedDigest)
		}
		if want, ok := srcByPlatform[p.Platform]; ok && want != p.SourceDigest {
			return nil, fmt.Errorf("%w: attestation says %s was built from %s, source has %s", errRejected, p.Platform, p.SourceDigest, want)
		}
		covered[p.Platform] = true
		ref.Platforms = append(ref.Platforms, v1alpha1.PlatformPatch{
			Platform: p.Platform, SourceDigest: p.SourceDigest, PatchedDigest: p.PatchedDigest,
			RemainingFixable: p.RemainingFixable,
		})
	}
	if len(inIndex) != len(st.Predicate.Platforms) {
		return nil, fmt.Errorf("%w: index has %d manifests but the attestation covers %d", errRejected, len(inIndex), len(st.Predicate.Platforms))
	}
	for _, p := range required {
		if _, inSource := srcByPlatform[p]; inSource && !covered[p] {
			return nil, fmt.Errorf("%w: patch doesn't cover required platform %s", errRejected, p)
		}
	}
	slices.SortFunc(ref.Platforms, func(a, b v1alpha1.PlatformPatch) int {
		if a.Platform < b.Platform {
			return -1
		}
		return 1
	})
	return ref, nil
}
