// Package imageref normalizes image references, computes the aliases admission must match,
// and derives names for patched images.
package imageref

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
)

const dockerHubRegistry = "index.docker.io"

// Parsed is a normalized image reference.
type Parsed struct {
	// Repository is the canonical repository, such as index.docker.io/library/nginx.
	Repository string
	// Tag, if the reference has one.
	Tag string
	// Digest, if the reference is pinned.
	Digest string
}

// Canonical returns the canonical form: repo:tag, or repo@digest when there's no tag.
// A reference with both tag and digest is canonicalized to repo@digest, since the digest is what runs.
func (p Parsed) Canonical() string { return p.Repository + p.suffix() }

func (p Parsed) suffix() string {
	if p.Digest != "" {
		return "@" + p.Digest
	}
	return ":" + p.Tag
}

// Parse normalizes an image string.
func Parse(s string) (Parsed, error) {
	ref, err := name.ParseReference(s, name.WithDefaultRegistry(dockerHubRegistry))
	if err != nil {
		return Parsed{}, fmt.Errorf("parsing image reference %q: %w", s, err)
	}
	p := Parsed{Repository: ref.Context().Name(), Tag: ref.Identifier()}
	if before, digest, pinned := strings.Cut(s, "@"); pinned {
		// name.Digest drops the tag; recover it for naming patched images.
		p.Digest, p.Tag = digest, ""
		if i := strings.LastIndex(before, ":"); i > strings.LastIndex(before, "/") {
			p.Tag = before[i+1:]
		}
	}
	return p, nil
}

// Canonical returns the canonical form of an image string, or the string itself if it isn't a valid reference.
// Two strings mean the same image if their canonical forms are equal.
func Canonical(image string) string {
	p, err := Parse(image)
	if err != nil {
		return image
	}
	return p.Canonical()
}

// Aliases returns every image string a pod spec might use to mean the same reference, the canonical one first.
// For Docker Hub that covers the short forms; other registries only have one spelling.
func Aliases(p Parsed) []string {
	out := []string{p.Canonical()}
	path, onDockerHub := strings.CutPrefix(p.Canonical(), dockerHubRegistry+"/")
	if !onDockerHub {
		return out
	}
	out = append(out, "docker.io/"+path)
	if short, official := strings.CutPrefix(path, "library/"); official {
		return append(out, short, "docker.io/"+short, dockerHubRegistry+"/"+short)
	}
	return append(out, path)
}

var (
	// Tags with fewer than three numeric components (1, 1.25, v2) usually float to newer releases, whatever
	// variant follows them (1.25-alpine3.18, 3.12-slim-bookworm).
	shortVersion = regexp.MustCompile(`^v?\d+(\.\d+)?(-[A-Za-z0-9._-]+)?$`)
	floatingName = map[string]bool{
		"latest": true, "stable": true, "mainline": true, "edge": true, "lts": true,
		"alpine": true, "slim": true, "bookworm": true, "bullseye": true, "jammy": true, "noble": true,
	}
)

// FloatingTag reports whether a reference uses a tag that upstream is expected to move to new releases.
// Swapping those would pin a team to old content, so they aren't eligible.
func FloatingTag(p Parsed) bool {
	if p.Digest != "" {
		return false
	}
	return floatingName[p.Tag] || shortVersion.MatchString(p.Tag)
}

// A tag with a parent version: 16.1, v2.4-alpine, or a release number after a dash, 1-45.
var twoPartVersion = regexp.MustCompile(`^(v?\d+)([.-]\d+)(-[A-Za-z][A-Za-z0-9._-]*)?$`)

// ExactTag reports whether tag names one release, judging by the repository's other tags. Not every project uses
// three numbers: postgres:16.1 is a release, while nginx:1.25 moves to each new 1.25.x. A two-part version is exact
// if the repository also has its shorter form, which is the one that moves, and nothing more specific. Without the
// shorter form there's no evidence either way, as in a mirror that holds a few tags, and it isn't treated as exact.
func ExactTag(tag string, tags []string) bool {
	m := twoPartVersion.FindStringSubmatch(tag)
	if m == nil {
		return false
	}
	parent, version, variant := m[1], m[1]+m[2], m[3]
	moreSpecific := func(t string) bool {
		rest, ok := strings.CutPrefix(t, version+".")
		return ok && rest != "" && rest[0] >= '0' && rest[0] <= '9'
	}
	return (slices.Contains(tags, parent) || slices.Contains(tags, parent+variant)) && !slices.ContainsFunc(tags, moreSpecific)
}

// maxTagBase leaves room for a revision suffix in a tag, which can have 128 characters.
const maxTagBase = 110

// TagBase returns the base used for patched tags: the source tag, or a digest-derived name. A tag too long to take a
// revision suffix is shortened, with a hash that keeps different tags apart.
func TagBase(p Parsed) string {
	if len(p.Tag) > maxTagBase {
		sum := sha256.Sum256([]byte(p.Tag))
		suffix := "-" + hex.EncodeToString(sum[:])[:16]
		return p.Tag[:maxTagBase-len(suffix)] + suffix
	}
	if p.Tag != "" {
		return p.Tag
	}
	return "sha256-" + strings.TrimPrefix(p.Digest, "sha256:")[:12]
}

var revisionTag = regexp.MustCompile(`^(.+)-(\d+)$`)

// RevisionTag names a revision of a patch: the tag base, a dash and the revision number.
func RevisionTag(base string, revision int) string { return base + "-" + strconv.Itoa(revision) }

// SplitRevision undoes RevisionTag. ok is false for a tag that doesn't name a revision. One that's too large is
// math.MaxInt.
func SplitRevision(tag string) (base string, revision int, ok bool) {
	m := revisionTag.FindStringSubmatch(tag)
	if m == nil {
		return "", 0, false
	}
	revision, _ = strconv.Atoi(m[2])
	return m[1], revision, true
}

var dnsUnsafe = regexp.MustCompile(`[^a-z0-9-]+`)

// ObjectName returns a stable, DNS-safe Kubernetes object name built from parts and a hashed key.
func ObjectName(key string, parts ...string) string {
	sum := sha256.Sum256([]byte(key))
	suffix := hex.EncodeToString(sum[:])[:10]
	base := strings.Trim(dnsUnsafe.ReplaceAllString(strings.ToLower(strings.Join(parts, "-")), "-"), "-")
	return strings.TrimLeft(strings.Trim(base[:min(len(base), 40)], "-")+"-"+suffix, "-")
}
