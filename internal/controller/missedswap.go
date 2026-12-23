package controller

import (
	"context"
	"strings"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/imageref"
)

// newOptedInPods passes each opted-in pod once, when it's created.
var newOptedInPods = predicate.Funcs{
	CreateFunc: func(e event.CreateEvent) bool {
		return e.Object.GetLabels()[v1alpha1.LabelWorkloadOptIn] == v1alpha1.OptInValue
	},
	UpdateFunc:  func(event.UpdateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

// reconcilePod flags a new opted-in pod that asks for a swappable image but wasn't swapped. Admission fails open, so
// this is how missed swaps become visible.
func (c *Controller) reconcilePod(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	p := &pass{Controller: c, ctx: ctx}
	var pod corev1.Pod
	var ns corev1.Namespace
	var swaps v1alpha1.SwapList
	// The admission policy is bound only to opted-in namespaces. The SwapList of another one is left from before.
	if !p.get(&pod, req.Namespace, req.Name) || !p.get(&ns, "", req.Namespace) || ns.Labels[v1alpha1.LabelNamespaceOptIn] != v1alpha1.OptInValue ||
		!p.get(&swaps, req.Namespace, v1alpha1.SwapListName) {
		return ctrl.Result{}, p.err
	}
	swapped := "," + pod.Annotations[v1alpha1.AnnotationSwapped] // name=original,...
	for _, container := range containers(&pod.Spec) {
		_, after, _ := strings.Cut(swapped, ","+container.Name+"=")
		original, _, _ := strings.Cut(after, ",")
		if swapMissed(&swaps, container.Image, original) {
			missedSwaps.WithLabelValues(pod.Namespace).Inc()
			p.warn(&pod, "MissedSwap", "Admission", "container %s runs %s, which has an approved patch, but admission didn't swap it", container.Name, container.Image)
		}
	}
	return ctrl.Result{}, nil
}

// swapMissed reports whether a container runs an image that admission should have swapped. original is what the pod's
// annotation says it asked for, if admission swapped it.
func swapMissed(swaps *v1alpha1.SwapList, image, original string) bool {
	// Admission swapped this container to what the SwapList maps its original image to. That target can
	// itself be a key with a patch selected (a tag recovered to its pinned source digest, which another
	// workload has a patch for), and admission rightly doesn't swap twice. An annotation copied from a stale
	// template doesn't pass this check: its recorded original doesn't map to the container's image.
	if original != image && swaps.Spec.Images[original] == image {
		return false
	}
	// A source that has a selected patch counts under any spelling (tag@digest, short names), whatever the pod's
	// annotations claim. Containers running a fallback don't count: their entry has no selected patch, or the fallback
	// pins a digest that isn't the entry's source reference.
	e := swaps.Entry(imageref.Canonical(image))
	target, isKey := swaps.Spec.Images[image]
	return e != nil && e.Selected != nil || isKey && target != image
}
