package worker

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/attest"
	"github.com/sozercan/copacabana/internal/imageref"
	"github.com/sozercan/copacabana/internal/registry"
)

// Version is the worker version recorded in attestations.
var Version = "dev"

// labelsCopaMayChange are config labels Copa sets on patched images. They're listed one by one so that a label
// this package doesn't know about fails verification. The names after BaseImage are in Copa's pkg/types.
var labelsCopaMayChange = []string{
	"BaseImage",
	"sh.copa.patch.origin.kind",
	"sh.copa.patch.origin.name",
	"sh.copa.patch.origin.digest",
	"sh.copa.patch.original.chainid",
}

// verified is a platform image that passed verification.
type verified struct {
	record attest.PlatformRecord
	image  v1.Image
	// vexRef is the VEX document in the staging repository, if there is one.
	vexRef string
}

// Verify checks every staged platform image against its source, assembles an index of the patched
// platforms, pushes it to the patched repository with a signed attestation, and returns the result.
// It never runs the images it checks.
func (w Worker) Verify(ctx context.Context, task VerifyTask) (*v1alpha1.PatchRef, error) {
	if len(task.Platforms) == 0 {
		return nil, errors.New("nothing to verify")
	}
	key, err := attest.ReadPrivateKey(filepath.Join(w.Keys, "signing.key"))
	if err != nil {
		return nil, err
	}
	var platforms []verified
	for _, p := range task.Platforms {
		v, err := w.verifyPlatform(ctx, task, p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.Platform, err)
		}
		platforms = append(platforms, *v)
	}
	// Not earlier: scanning takes a while, and the next free revision is what's free now.
	tags, err := w.Registry.ListTags(ctx, task.PatchedRepository)
	if err != nil {
		return nil, err
	}
	return w.publish(ctx, task, platforms, MaxRevision(tags, task.TagBase)+1, key)
}

// publish writes verified platforms to the patched repository as one index. The catalog only looks at tags, so nothing
// sees this revision until the attestation and signatures are attached and the tag is written last.
func (w Worker) publish(ctx context.Context, task VerifyTask, platforms []verified, revision int, key ed25519.PrivateKey) (*v1alpha1.PatchRef, error) {
	patch := &v1alpha1.PatchRef{Tag: imageref.RevisionTag(task.TagBase, revision), Revision: revision}
	predicate := attest.Predicate{
		Source:       attest.Source{Name: task.SourceReference, Digest: task.SourceDigest},
		Revision:     revision,
		Tag:          patch.Tag,
		Builder:      attest.Builder{PatchBuild: task.PatchBuild, Worker: Version},
		Verification: attest.VerificationRecord{LayerCheck: "passed", ConfigCheck: "passed", PostPatchScan: "passed"},
	}
	var manifests []mutate.IndexAddendum
	for _, p := range platforms {
		if err := w.promote(ctx, task.PatchedRepository, &p); err != nil {
			return nil, fmt.Errorf("promoting %s: %w", p.record.Platform, err)
		}
		platform, err := registry.ParsePlatform(p.record.Platform)
		if err != nil {
			return nil, err
		}
		manifests = append(manifests, mutate.IndexAddendum{Add: p.image, Platform: platform})
		predicate.Platforms = append(predicate.Platforms, p.record)
		patch.Platforms = append(patch.Platforms, p.record.PlatformPatch)
	}
	index, ok := mutate.Annotations(mutate.AppendManifests(mutate.IndexMediaType(empty.Index, types.OCIImageIndex), manifests...), map[string]string{
		v1alpha1.IndexAnnotationSourceDigest: task.SourceDigest,
		v1alpha1.IndexAnnotationSourceRef:    task.SourceReference,
		v1alpha1.IndexAnnotationRevision:     strconv.Itoa(revision),
	}).(v1.ImageIndex)
	if !ok {
		return nil, errors.New("annotating the index didn't return an index")
	}
	subject, err := describe(index)
	if err != nil {
		return nil, err
	}
	patch.Digest = subject.Digest.String()
	patch.Ref = task.PatchedRepository + "@" + patch.Digest
	if err := w.Registry.Push(ctx, patch.Ref, index); err != nil {
		return nil, fmt.Errorf("writing patched index: %w", err)
	}
	attestation, err := attest.Sign(task.PatchedRepository, subject.Digest.Hex, predicate, key)
	if err != nil {
		return nil, err
	}
	if _, err := w.Registry.PushArtifact(ctx, task.PatchedRepository, registry.Attestation, attestation, subject, nil); err != nil {
		return nil, fmt.Errorf("attaching attestation: %w", err)
	}
	if err := w.notationSign(ctx, patch.Ref); err != nil {
		return nil, fmt.Errorf("signing %s: %w", patch.Ref, err)
	}
	if err := w.Registry.Push(ctx, task.PatchedRepository+":"+patch.Tag, index); err != nil {
		return nil, fmt.Errorf("tagging patched index: %w", err)
	}
	return patch, nil
}

// promote copies a verified image into the patched repository, and its VEX document, since referrers don't cross
// repositories.
func (w Worker) promote(ctx context.Context, repo string, p *verified) error {
	vex, vexErr := w.vex(ctx, p.vexRef)
	subject, subjectErr := describe(p.image)
	err := errors.Join(vexErr, subjectErr, w.Registry.Push(ctx, repo+"@"+p.record.PatchedDigest, p.image))
	if err == nil && vex != nil {
		p.record.VEXRef, err = w.Registry.PushArtifact(ctx, repo, registry.VEX, vex, subject, nil)
	}
	return err
}

// vex fetches a VEX document. Without one, there's nothing.
func (w Worker) vex(ctx context.Context, ref string) ([]byte, error) {
	if ref == "" {
		return nil, nil
	}
	return w.Registry.FetchArtifact(ctx, ref, registry.VEX)
}

// manifest is an image or an index.
type manifest interface {
	MediaType() (types.MediaType, error)
	Digest() (v1.Hash, error)
	Size() (int64, error)
}

// describe returns the descriptor that referrers name their subject with.
func describe(m manifest) (*v1.Descriptor, error) {
	mt, mtErr := m.MediaType()
	digest, digestErr := m.Digest()
	size, sizeErr := m.Size()
	return &v1.Descriptor{MediaType: mt, Digest: digest, Size: size}, errors.Join(mtErr, digestErr, sizeErr)
}

func (w Worker) verifyPlatform(ctx context.Context, task VerifyTask, p v1alpha1.PlatformBuild) (*verified, error) {
	src, err := w.Registry.Image(ctx, task.SourceRepository+"@"+p.SourceDigest)
	if err != nil {
		return nil, fmt.Errorf("reading source: %w", err)
	}
	out := &verified{image: src, vexRef: p.VEXRef, record: attest.PlatformRecord{
		PlatformPatch: v1alpha1.PlatformPatch{Platform: p.Platform, SourceDigest: p.SourceDigest, PatchedDigest: p.SourceDigest},
		ReportRef:     p.ReportRef, Fixed: []string{},
	}}
	if p.StagedRef == "" {
		return out, w.verifyClean(ctx, task.SourceRepository+"@"+p.SourceDigest)
	}
	if out.image, err = w.Registry.Image(ctx, p.StagedRef); err != nil {
		return nil, fmt.Errorf("reading staged image: %w", err)
	}
	digest, err := out.image.Digest()
	if err != nil {
		return nil, err
	}
	out.record.PatchedDigest = digest.String()
	// From here on, exactly the image that was just read: a tag could move, and Trivy could pick another one from an index.
	staged, err := imageref.Parse(p.StagedRef)
	if err != nil {
		return nil, err
	}
	p.StagedRef = staged.Repository + "@" + digest.String()
	if err := errors.Join(CheckLayers(src, out.image), CheckConfig(src, out.image)); err != nil {
		return nil, err
	}
	return out, w.verifyFixes(ctx, p, &out.record, task.AllowNewVulnerabilities)
}

// verifyClean checks that a platform nobody patched has nothing to fix, so the index can hold its source image. It
// scans the source again rather than trust the scan Job's report.
func (w Worker) verifyClean(ctx context.Context, source string) error {
	_, report, err := w.scan(ctx, source)
	switch {
	case err != nil:
		return fmt.Errorf("source scan: %w", err)
	case report.OSFamily() == "":
		return errors.New("source scan: no OS packages detected")
	case report.Fixable() > 0:
		return fmt.Errorf("source scan: %d fixable vulnerabilities, but the platform wasn't patched", report.Fixable())
	}
	return nil
}

// verifyFixes scans a patched image and records which of the fixes its build claimed are confirmed.
func (w Worker) verifyFixes(ctx context.Context, p v1alpha1.PlatformBuild, record *attest.PlatformRecord, allowNew bool) error {
	_, before, reportErr := w.report(ctx, p.ReportRef)
	vex, vexErr := w.vex(ctx, p.VEXRef)
	_, after, scanErr := w.scan(ctx, p.StagedRef)
	if err := errors.Join(reportErr, vexErr, scanErr); err != nil {
		return err
	}
	claimed, err := VEXFixed(vex)
	if err != nil {
		return err
	}
	record.RemainingFixable = after.Fixable()
	if record.Fixed, err = CheckScan(before, after, claimed, allowNew); err != nil {
		return err
	}
	if n := before.Fixable(); n > 0 && len(record.Fixed) == 0 {
		return fmt.Errorf("post-patch scan: none of the source's %d fixable vulnerabilities was confirmed fixed", n)
	}
	return nil
}

// CheckLayers requires the patched image to keep every source layer unchanged and only append layers.
func CheckLayers(src, patched v1.Image) error {
	s, srcErr := src.Manifest()
	p, patchedErr := patched.Manifest()
	if err := errors.Join(srcErr, patchedErr); err != nil {
		return err
	}
	if len(p.Layers) <= len(s.Layers) {
		return fmt.Errorf("layer check: patched image has %d layers, source has %d; expected appended layers", len(p.Layers), len(s.Layers))
	}
	for i := range s.Layers {
		if want, got := s.Layers[i].Digest, p.Layers[i].Digest; want != got {
			return fmt.Errorf("layer check: layer %d differs from source (%s != %s)", i, got, want)
		}
	}
	return nil
}

// CheckConfig requires the image config to match the source except for labels Copa sets. The whole runtime
// config is compared (entrypoint, env, user, healthcheck, shell, onbuild and the rest), not a list of fields.
func CheckConfig(src, patched v1.Image) error {
	s, srcErr := src.ConfigFile()
	p, patchedErr := patched.ConfigFile()
	if err := errors.Join(srcErr, patchedErr); err != nil {
		return err
	}
	before, after := cmp.Or(s.Platform(), &v1.Platform{}), cmp.Or(p.Platform(), &v1.Platform{})
	if !before.Equals(*after) {
		return fmt.Errorf("config check: platform changed from %s to %s", before, after)
	}
	if changed := configDiff(runtimeConfig(s.Config), runtimeConfig(p.Config)); len(changed) > 0 {
		return fmt.Errorf("config check: patched image changed %s", strings.Join(changed, ", "))
	}
	return nil
}

// runtimeConfig returns c without the labels Copa may change.
func runtimeConfig(c v1.Config) v1.Config {
	c.Labels = maps.Clone(c.Labels)
	for _, k := range labelsCopaMayChange {
		delete(c.Labels, k)
	}
	return c
}

// configDiff names the top-level config fields that differ. An empty map is the same as none.
func configDiff(a, b v1.Config) []string {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	var out []string
	for i := range va.NumField() {
		x, y := va.Field(i), vb.Field(i)
		if x.Kind() == reflect.Map && x.Len()+y.Len() == 0 {
			continue
		}
		if !reflect.DeepEqual(x.Interface(), y.Interface()) {
			out = append(out, va.Type().Field(i).Name)
		}
	}
	return out
}

// CheckScan compares the source and patched scans. Every vulnerability the build claimed fixed must be gone,
// and, unless allowed, no vulnerability may appear that the source didn't have. It returns the confirmed fixes.
func CheckScan(src, patched *Report, claimedFixed map[string]bool, allowNew bool) ([]string, error) {
	// A missing finding only means "fixed" if the patched image could be assessed. An appended layer that removes
	// or replaces the package database would otherwise make every vulnerability look fixed.
	if src.OSFamily() != "" && patched.OSFamily() != src.OSFamily() {
		return nil, fmt.Errorf("post-patch scan: source OS is %q but the patched image scans as %q", src.OSFamily(), patched.OSFamily())
	}
	before, after := src.Keys(), patched.Keys()
	if still := filter(claimedFixed, func(k string) bool { return after[k] }); len(still) > 0 {
		return nil, fmt.Errorf("post-patch scan: %d vulnerabilities claimed fixed are still present: %s",
			len(still), strings.Join(still[:min(len(still), 5)], ", "))
	}
	if added := filter(after, func(k string) bool { return !before[k] }); len(added) > 0 && !allowNew {
		return nil, fmt.Errorf("post-patch scan: %d vulnerabilities not in the source appeared: %s",
			len(added), strings.Join(added[:min(len(added), 5)], ", "))
	}
	return filter(claimedFixed, func(k string) bool { return before[k] }), nil
}

// filter returns the members of a set that match, sorted.
func filter(set map[string]bool, match func(string) bool) []string {
	return slices.DeleteFunc(slices.Sorted(maps.Keys(set)), func(k string) bool { return !match(k) })
}

// MaxRevision returns the highest N among tags of the form tagBase-N, or 0. It skips an N that has no successor, which
// this package didn't write.
func MaxRevision(tags []string, tagBase string) int {
	highest := 0
	for _, t := range tags {
		if base, revision, ok := imageref.SplitRevision(t); ok && base == tagBase && revision < math.MaxInt {
			highest = max(highest, revision)
		}
	}
	return highest
}
