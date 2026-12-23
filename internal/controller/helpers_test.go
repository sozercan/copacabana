package controller

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/registry"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

// newController returns a controller for a cluster with these objects and the namespace that test rollouts are in. It
// accepts every patch, and its cache is always current.
func newController(t *testing.T, objs ...client.Object) *Controller {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(append(objs, team())...).
		WithStatusSubresource(&v1alpha1.SourceImage{}, &v1alpha1.PatchBuild{}, &v1alpha1.PatchRollout{}).Build()
	out := New(c, c, &Config{RequireSafeStrategy: true, BuilderNamespace: "copa-builder", VerifierNamespace: "copa-verifier"},
		registry.New(""), events.NewFakeRecorder(1000))
	out.recheck = func(context.Context, v1alpha1.PatchRef, string, []v1alpha1.PlatformDigest) error { return nil }
	return out
}

func newPass(c *Controller) *pass { return &pass{Controller: c, ctx: context.Background()} }

// look returns one look at a rollout, with its status as given rather than as saved.
func look(t *testing.T, c *Controller, ro *v1alpha1.PatchRollout) *rolloutPass {
	t.Helper()
	r := newPass(c).lookAt(ro)
	if r.err != nil {
		t.Fatal(r.err)
	}
	return r
}

// step advances a rollout in memory.
func step(c *Controller, ro *v1alpha1.PatchRollout) error {
	p := newPass(c)
	defer p.release()
	p.advanceRollout(ro)
	return p.err
}

// tend checks a rollout's workloads in some phases once, and returns what failed.
func tend(t *testing.T, c *Controller, ro *v1alpha1.PatchRollout, want target, phases ...v1alpha1.WorkloadPhase) string {
	t.Helper()
	r := look(t, c, ro)
	defer r.release()
	failed := r.tend(want, phases...)
	if r.err != nil {
		t.Fatal(r.err)
	}
	return failed
}

func soakCheck(t *testing.T, c *Controller, ro *v1alpha1.PatchRollout) string {
	t.Helper()
	return tend(t, c, ro, targetOf(ro.Spec.Candidate), v1alpha1.WorkloadHealthy)
}

func progress(t *testing.T, c *Controller, ro *v1alpha1.PatchRollout, want target) string {
	t.Helper()
	return tend(t, c, ro, want, v1alpha1.WorkloadRestarting, v1alpha1.WorkloadPending)
}

func request(namespace, name string) reconcile.Request {
	return reconcile.Request{Namespace: namespace, Name: name}
}

func ago(d time.Duration) time.Time { return time.Now().Add(-d) }
