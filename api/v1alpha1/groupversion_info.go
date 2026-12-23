// Package v1alpha1 contains the rollout.copa.sh API types.
// +kubebuilder:object:generate=true
// +groupName=rollout.copa.sh
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupVersion is the group and version of these types.
var GroupVersion = schema.GroupVersion{Group: "rollout.copa.sh", Version: "v1alpha1"}

// AddToScheme adds the types to a scheme.
func AddToScheme(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion,
		&PatchApprovalList{}, &PatchApproval{},
		&PatchBuildList{}, &PatchBuild{},
		&PatchRolloutList{}, &PatchRollout{},
		&SourceImageList{}, &SourceImage{},
		&SwapListList{}, &SwapList{},
	)
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
