package controller

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/imageref"
)

const (
	// annotationRebuild on a SourceImage asks for an immediate rescan and rebuild. The value "force" builds a new
	// revision even when the current patch has no new fixes (after a Copa upgrade or a signing-key rotation, say).
	annotationRebuild = "copa.sh/rebuild"
	// labelSource holds a hash of the canonical source reference on PatchRollouts.
	labelSource = "copa.sh/source"
	// promotedVerifyGrace is how long scheduling waits for the catalog to verify a newly promoted patch.
	promotedVerifyGrace = 10 * time.Minute
	// firstRetry is how long after a failed build the next one starts. The wait doubles with each failure in a row.
	firstRetry = 10 * time.Minute
)

// stepSource finds the verified patch of a source, schedules scans and builds, and creates a PatchRollout in each
// namespace that uses the source when a newer patch exists.
func (p *pass) stepSource(si *v1alpha1.SourceImage) time.Duration {
	if len(si.Status.UsedBy) == 0 {
		return 0
	}
	ready := metav1.Condition{Type: "Ready", ObservedGeneration: si.Generation}
	ready.Status, ready.Reason, ready.Message = p.assess(si)
	meta.SetStatusCondition(&si.Status.Conditions, ready)
	return time.Minute
}

// assess does what a source needs next, and returns its Ready condition.
func (p *pass) assess(si *v1alpha1.SourceImage) (_ metav1.ConditionStatus, reason, message string) {
	if strings.HasPrefix(si.Status.Gap, gapNoPlatforms) || len(si.Spec.Platforms) == 0 {
		return metav1.ConditionFalse, "Gap", cmp.Or(si.Status.Gap, gapNoPlatforms)
	}
	if len(si.Status.References) == 0 {
		return metav1.ConditionFalse, "NotEligible", "only floating tags reference this digest: " + strings.Join(si.Status.FloatingReferences, ", ")
	}
	patch, unverified := p.currentPatch(si)
	building := p.config.Mode != ModeConsumer && p.schedule(si, patch)
	// There won't be a patch for a source with nothing to fix, so nothing would replace one of older content.
	settled := patch != nil || unverified == nil && !building && isClean(p.buildsOf(p.Client, si.Name))
	if settled && p.config.Mode != ModeReportOnly {
		p.offer(si, patch)
	}
	return p.readiness(si, patch != nil, unverified, building)
}

// readiness says how far patching a source is, after a pass that did or didn't verify a patch.
func (p *pass) readiness(si *v1alpha1.SourceImage, verified bool, unverified error, building bool) (_ metav1.ConditionStatus, reason, message string) {
	current := si.Status.Current
	switch {
	case si.Status.Gap != "":
		return metav1.ConditionFalse, "Gap", si.Status.Gap
	case current != nil && !verified && unverified != nil:
		return metav1.ConditionFalse, "Unverified", trimMessage(fmt.Sprintf("%s no longer verifies; not offered to new namespaces: %v", current.Tag, unverified))
	case current != nil && !verified && len(p.config.PublicKey) > 0:
		return metav1.ConditionFalse, "Unverified", current.Tag + " isn't in the patched repository anymore; not offered to new namespaces"
	case current != nil && building:
		return metav1.ConditionTrue, "Patched", current.Tag + "; rescanning"
	case current != nil:
		return metav1.ConditionTrue, "Patched", current.Tag
	case building:
		return metav1.ConditionFalse, "Building", "scan or build in progress"
	case si.Status.Fixable != nil && *si.Status.Fixable == 0:
		return metav1.ConditionTrue, "NoFixes", "no fixable OS vulnerabilities"
	}
	return metav1.ConditionFalse, "Unpatched", "no verified patch yet"
}

// currentPatch returns the newest patch that verifies with the trusted key on this pass, and records it as
// Status.Current. That is only the last one that did: after a signing-key rotation it no longer verifies, and mustn't
// be offered or rescanned. The error says what didn't verify.
func (p *pass) currentPatch(si *v1alpha1.SourceImage) (patch *v1alpha1.PatchRef, err error) {
	last := si.Status.Current
	if len(p.config.PublicKey) > 0 { // report-only mode may run without a key, and then has nothing to verify
		patch, err = p.latestPatch(p.ctx, si.Spec, si.Status.References[0])
	}
	uncovered := func(want v1alpha1.PlatformDigest) bool { return last.Platform(want.Platform) == nil }
	if err != nil {
		p.log("patched revisions don't verify", "source", si.Name, "error", err.Error())
	}
	if patch != nil && err != nil {
		p.warn(si, "UnverifiedPatch", "Catalog", "%v", err)
	}
	if patch != nil && (last == nil || last.Digest != patch.Digest) {
		p.note(si, "PatchVerified", "Catalog", "verified %s (%s)", patch.Tag, patch.Digest)
	}
	if patch != nil {
		si.Status.Current = patch
	} else if last != nil && slices.ContainsFunc(si.Spec.Platforms, uncovered) {
		// Its index has no manifest for a platform the cluster runs now, so pods there couldn't pull it.
		p.warn(si, "PatchIncomplete", "Catalog", "%s doesn't cover %v; rebuilding", last.Tag, platformNames(si.Spec.Platforms))
		si.Status.Current = nil
	}
	return patch, err
}

// buildsOf returns a source's builds, newest first, or everyone's if source is empty.
func (p *pass) buildsOf(from client.Reader, source string) []v1alpha1.PatchBuild {
	opts := []client.ListOption{client.InNamespace(p.config.BuilderNamespace)}
	if source != "" {
		opts = append(opts, client.MatchingLabels{v1alpha1.LabelSourceImage: source})
	}
	builds := list[v1alpha1.PatchBuildList](p, from, opts...).Items
	slices.SortStableFunc(builds, func(a, b v1alpha1.PatchBuild) int { return b.CreationTimestamp.Compare(a.CreationTimestamp.Time) })
	return builds
}

// schedule starts a PatchBuild when one is due and there's room for it. It returns whether one is in progress.
// verified is the current patch if it verified on this pass, and is the baseline a rescan compares against.
func (p *pass) schedule(si *v1alpha1.SourceImage, verified *v1alpha1.PatchRef) bool {
	var reason v1alpha1.BuildReason
	for _, from := range []client.Reader{p.Client, p.live} {
		mine := p.buildsOf(from, si.Name)
		if len(mine) > 0 && !mine[0].Status.Phase.Terminal() {
			return true
		}
		if reason = p.buildDue(si, mine, verified); reason == "" {
			return false
		}
		p.hold()
		active := slices.DeleteFunc(p.buildsOf(from, ""), func(b v1alpha1.PatchBuild) bool { return b.Status.Phase.Terminal() })
		if len(active) >= p.config.MaxConcurrentBuilds {
			return false
		}
	}
	if reason == v1alpha1.ReasonForced {
		verified = nil
	}
	pb := &v1alpha1.PatchBuild{
		GenerateName: si.Name + "-", Namespace: p.config.BuilderNamespace,
		Labels: map[string]string{v1alpha1.LabelSourceImage: si.Name},
		Spec: v1alpha1.PatchBuildSpec{
			SourceImage: si.Name, Repository: si.Spec.Repository, SourceDigest: si.Spec.Digest, Reference: si.Status.References[0],
			Platforms: si.Spec.Platforms, Baseline: verified, Reason: reason, ScanOnly: p.config.Mode == ModeReportOnly,
		},
	}
	p.create(pb)
	p.note(si, "BuildStarted", "Schedule", "%s: %s", reason, pb.Name)
	if si.Annotations[annotationRebuild] != "" {
		// Not si itself: the response replaces the whole object, and si has status changes that aren't saved yet.
		p.patch(&v1alpha1.SourceImage{Name: si.Name},
			client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"`+annotationRebuild+`":null}}}`)))
		delete(si.Annotations, annotationRebuild)
	}
	return true
}

// buildDue returns why a source needs a build now, or "". It also records what its last build found, which must be
// finished. builds are newest first.
func (p *pass) buildDue(si *v1alpha1.SourceImage, builds []v1alpha1.PatchBuild, verified *v1alpha1.PatchRef) (reason v1alpha1.BuildReason) {
	switch si.Annotations[annotationRebuild] {
	case "":
	case "force":
		reason = v1alpha1.ReasonForced
	default:
		reason = v1alpha1.ReasonManual
	}
	if len(builds) == 0 {
		return cmp.Or(reason, v1alpha1.ReasonNewSource)
	}
	last := &builds[0]
	wait := retryAfter(builds, p.config.RescanInterval)
	si.Status.Fixable, si.Status.Gap = fixable(last), ""
	if last.Status.Phase == v1alpha1.BuildFailed {
		retry := last.CreationTimestamp.Add(wait).UTC().Format(time.RFC3339)
		si.Status.Gap = fmt.Sprintf("%s failed: %s (next try after %s)", last.Status.FailedStage, last.Status.Message, retry)
	}
	// The source's platforms changed since the last build (the cluster now requires another platform, say):
	// build now rather than waiting for the rescan interval.
	if !slices.Equal(platformNames(last.Spec.Platforms), platformNames(si.Spec.Platforms)) {
		return cmp.Or(reason, v1alpha1.ReasonPlatformsChanged)
	}
	if promoted := last.Status.Promoted; promoted != nil && (verified == nil || verified.Digest != promoted.Digest) {
		// Wait for the catalog to verify the promoted patch before deciding anything else, but not forever:
		// a promoted patch that never verifies (its tag overwritten, or signed with a key no longer trusted)
		// would otherwise block every later build.
		if age(last.Status.CompletionTime) < promotedVerifyGrace {
			return ""
		}
		si.Status.Gap = fmt.Sprintf("promoted %s doesn't verify", promoted.Tag)
	}
	if reason == "" && age(&last.CreationTimestamp) >= wait {
		return v1alpha1.ReasonRescan
	}
	return reason
}

// retryAfter returns how long after a source's newest build the next one is due. A failure can be a rate limit or a
// mirror that's briefly out of step, so it's retried sooner than the rescan interval. An image Copa can't patch soon
// settles at that interval. builds are newest first.
func retryAfter(builds []v1alpha1.PatchBuild, rescan time.Duration) time.Duration {
	wait := time.Duration(0)
	for _, b := range builds {
		if b.Status.Phase != v1alpha1.BuildFailed {
			break
		}
		wait = min(max(firstRetry, 2*wait), rescan)
	}
	return cmp.Or(wait, rescan)
}

// fixable adds up what a build's scans found, or returns nil if it didn't scan anything.
func fixable(b *v1alpha1.PatchBuild) *int {
	var total *int
	for _, platform := range b.Status.Platforms {
		if n := cmp.Or(platform.Fixable, platform.BaselineFixable); n != nil {
			total = new(*cmp.Or(total, new(int)) + *n)
		}
	}
	return total
}

// isClean reports whether the newest build scanned the source itself and found nothing to fix. A rescan of a
// patch says nothing about the source it was built from.
func isClean(builds []v1alpha1.PatchBuild) bool {
	dirty := func(b v1alpha1.PlatformBuild) bool { return b.Fixable == nil || *b.Fixable != 0 }
	return len(builds) > 0 && builds[0].Status.Phase == v1alpha1.BuildNothingToFix &&
		len(builds[0].Status.Platforms) > 0 && !slices.ContainsFunc(builds[0].Status.Platforms, dirty)
}

// offer brings each namespace that uses the source to a verified patch of it. Without a patch (nil), it takes back
// patches of what the references pointed to before.
func (p *pass) offer(si *v1alpha1.SourceImage, patch *v1alpha1.PatchRef) {
	swaps := map[string]*v1alpha1.SwapList{} // by namespace
	done := map[string]bool{}
	for _, w := range si.Status.UsedBy {
		if swaps[w.Namespace] == nil {
			swaps[w.Namespace] = &v1alpha1.SwapList{}
			if p.get(swaps[w.Namespace], w.Namespace, v1alpha1.SwapListName) && patch == nil {
				p.releaseMoved(si, swaps[w.Namespace])
			}
		}
		reference := imageref.Canonical(w.Reference)
		if key := w.Namespace + "/" + reference; patch != nil && !done[key] && slices.Contains(si.Status.References, reference) {
			done[key] = true
			p.ensureRollout(si, patch, w.Namespace, reference, swaps[w.Namespace].Entry(reference))
		}
	}
}

// ensureRollout creates a PatchRollout if a namespace doesn't have a reference on the current patch yet. entry is what
// the namespace has for the reference, or nil.
func (p *pass) ensureRollout(si *v1alpha1.SourceImage, patch *v1alpha1.PatchRef, ns, reference string, entry *v1alpha1.SwapEntry) {
	moved := entry != nil && entry.SourceDigest != si.Spec.Digest
	if entry.Selects(patch.Digest) || entry != nil && !moved && olderThan(patch, entry.Selected) {
		return // up to date, or the selected patch is gone or no longer verifies; going back would undo its fixes
	}
	key, attempts := ns+"/"+reference+"@"+patch.Digest, 0
	for _, ro := range list[v1alpha1.PatchRolloutList](p, p.Client, client.InNamespace(ns), client.MatchingLabels{labelSource: imageref.ObjectName(reference)}).Items {
		// Never retry a candidate that failed here. Deleting a failed PatchRollout allows a retry. A superseded one was
		// never selected, so it didn't fail. One that succeeded runs again only if the reference moved to other content
		// and back. Otherwise this is an older patch whose successor stopped verifying, and going back would be a
		// downgrade.
		same := ro.Spec.Candidate.Digest == patch.Digest
		again := ro.Status.Phase == v1alpha1.RolloutSuperseded || ro.Status.Phase == v1alpha1.RolloutSucceeded && moved
		if !ro.Status.Phase.Terminal() || same && !again {
			return // one rollout at a time per source
		}
		if same {
			attempts++
		}
	}
	if attempts > 0 {
		key += fmt.Sprintf("#%d", attempts) // its own name, so approvals of the earlier rollout don't count
	}
	ro := &v1alpha1.PatchRollout{
		Name:      imageref.ObjectName(key, path.Base(si.Spec.Repository), fmt.Sprintf("r%d", patch.Revision)),
		Namespace: ns,
		Labels:    map[string]string{labelSource: imageref.ObjectName(reference), v1alpha1.LabelSourceImage: si.Name},
		Spec:      v1alpha1.PatchRolloutSpec{Source: reference, SourceImage: si.Name, SourceDigest: si.Spec.Digest, Candidate: *patch},
	}
	p.do(func() error { return client.IgnoreAlreadyExists(p.Create(p.ctx, ro)) })
	p.note(si, "RolloutCreated", "Candidate", "%s/%s for %s", ns, ro.Name, patch.Tag)
}

// releaseMoved removes SwapList entries that still map this source's references to a patch of what they pointed to
// before. New pods then get the image the reference names now, as they would without copa. Nothing is restarted.
func (p *pass) releaseMoved(si *v1alpha1.SourceImage, swaps *v1alpha1.SwapList) {
	entries := len(swaps.Spec.Entries)
	swaps.Spec.Entries = slices.DeleteFunc(swaps.Spec.Entries, func(e v1alpha1.SwapEntry) bool {
		// A rollout that is changing the entry finishes first.
		return e.Rollout == "" && e.SourceDigest != si.Spec.Digest && slices.Contains(si.Status.References, e.Source)
	})
	if len(swaps.Spec.Entries) < entries {
		p.saveSwaps(swaps)
		p.note(si, "MappingReleased", "Release", "%s: the reference moved to %s, which has nothing to fix; new pods run it as is", swaps.Namespace, si.Spec.Digest)
	}
}

func (p *pass) saveSwaps(swaps *v1alpha1.SwapList) {
	swaps.RebuildImages()
	p.do(func() error {
		if swaps.ResourceVersion == "" {
			return p.Create(p.ctx, swaps)
		}
		return p.Update(p.ctx, swaps)
	})
}

// olderThan reports whether a is an earlier revision of b, under the same name.
func olderThan(a, b *v1alpha1.PatchRef) bool {
	if b == nil {
		return false
	}
	aBase, _, _ := imageref.SplitRevision(a.Tag)
	bBase, _, _ := imageref.SplitRevision(b.Tag)
	return aBase == bBase && a.Revision < b.Revision
}

func platformNames(platforms []v1alpha1.PlatformDigest) []string {
	out := make([]string, 0, len(platforms))
	for _, p := range platforms {
		out = append(out, p.Platform)
	}
	slices.Sort(out)
	return out
}
