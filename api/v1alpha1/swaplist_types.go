package v1alpha1

import (
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SwapTarget is a selection that recovery can go back to.
type SwapTarget struct {
	// Patch that was selected. Nil means the source itself.
	// +optional
	Patch *PatchRef `json:"patch,omitempty"`
	// SourceDigest the patch was built from.
	SourceDigest string `json:"sourceDigest"`
}

// SwapEntry records the patch selection for one source reference in a namespace.
type SwapEntry struct {
	// Source is the canonical source reference, such as index.docker.io/library/nginx:1.25.3.
	Source string `json:"source"`
	// Aliases are every image string that means Source. Each one is a key in spec.images.
	Aliases []string `json:"aliases"`
	// SourceDigest is the source digest the selected patch was built from.
	SourceDigest string `json:"sourceDigest"`
	// Fallback is the source pinned by digest. Recovery from a first patch restores this.
	Fallback string `json:"fallback"`
	// Selected is the patch admission applies now. Nil means the fallback is selected.
	// +optional
	Selected *PatchRef `json:"selected,omitempty"`
	// Previous is the patch that was selected before Selected.
	// +optional
	Previous *PatchRef `json:"previous,omitempty"`
	// PreviousSourceDigest is the SourceDigest that went with Previous, or with the fallback if Previous is nil. It
	// differs from SourceDigest when the tag moved before Selected was built.
	// +optional
	PreviousSourceDigest string `json:"previousSourceDigest,omitempty"`
	// Older holds the selections before Previous, newest first, so that patches can be backed out one at a time.
	// +optional
	// +kubebuilder:validation:MaxItems=3
	Older []SwapTarget `json:"older,omitempty"`
	// Rollout is the PatchRollout currently changing this entry.
	// +optional
	Rollout string `json:"rollout,omitempty"`
}

// SwapListSpec is read by admission. Only the controller writes it.
type SwapListSpec struct {
	// Images maps each requested image string to the image to run. Admission reads only this field.
	// +optional
	Images map[string]string `json:"images,omitempty"`
	// Entries explain Images and keep rollback state.
	// +optional
	Entries []SwapEntry `json:"entries,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=swap
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// SwapList records which patched image admission applies for each source image in a namespace.
type SwapList struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec SwapListSpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// SwapListList contains a list of SwapList.
type SwapListList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SwapList `json:"items"`
}

// maxOlder limits how many selections before Previous an entry keeps.
const maxOlder = 3

// Entry returns the entry for a canonical source, or nil.
func (s *SwapList) Entry(source string) *SwapEntry {
	if i := slices.IndexFunc(s.Spec.Entries, func(e SwapEntry) bool { return e.Source == source }); i >= 0 {
		return &s.Spec.Entries[i]
	}
	return nil
}

// RebuildImages recomputes spec.images from the entries.
func (s *SwapList) RebuildImages() {
	s.Spec.Images = map[string]string{}
	for _, e := range s.Spec.Entries {
		for _, a := range e.Aliases {
			s.Spec.Images[a] = e.Target()
		}
	}
}

// Target is the image that admission applies for the entry.
func (e *SwapEntry) Target() string {
	if e.Selected != nil {
		return e.Selected.Ref
	}
	return e.Fallback
}

// Selects reports whether the entry selects the patch with this digest.
func (e *SwapEntry) Selects(digest string) bool {
	return e != nil && e.Selected != nil && e.Selected.Digest == digest
}

// Select selects a patch of the source at repository@sourceDigest, and remembers the selection it replaces. The
// source is kept with it: if the tag has moved since, going back must go back to the old content.
func (e *SwapEntry) Select(patch PatchRef, repository, sourceDigest string) {
	if e.SourceDigest != "" && !e.Selects(patch.Digest) {
		if e.PreviousSourceDigest != "" {
			e.Older = append([]SwapTarget{{Patch: e.Previous, SourceDigest: e.PreviousSourceDigest}}, e.Older...)
			e.Older = e.Older[:min(len(e.Older), maxOlder)]
		}
		e.Previous, e.PreviousSourceDigest = e.Selected, e.SourceDigest
	}
	e.Selected, e.SourceDigest, e.Fallback = &patch, sourceDigest, repository+"@"+sourceDigest
}

// GoBack undoes the last Select. The oldest selection goes back to the source itself.
func (e *SwapEntry) GoBack() {
	if e.PreviousSourceDigest != "" {
		repository, _, _ := strings.Cut(e.Fallback, "@")
		e.SourceDigest, e.Fallback = e.PreviousSourceDigest, repository+"@"+e.PreviousSourceDigest
	}
	e.Selected, e.Previous, e.PreviousSourceDigest = e.Previous, nil, ""
	if len(e.Older) > 0 { // so this selection can be undone as well
		e.Previous, e.PreviousSourceDigest = e.Older[0].Patch, e.Older[0].SourceDigest
		e.Older = e.Older[1:]
	}
}
