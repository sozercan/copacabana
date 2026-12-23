package controller

import (
	"context"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// pass is one reconcile. Its first error ends it: later reads find nothing, and nothing more is written or announced.
// So a pass can read what it needs, decide, and write without checking for errors in between, and is then retried.
type pass struct {
	*Controller
	ctx     context.Context
	err     error
	holding bool
}

// reconcileStatus returns a reconciler for a resource. step changes the object's status in memory, which is then saved,
// and returns when to look again. Nothing is saved after an error.
func reconcileStatus[T any, O interface {
	*T
	client.Object
}](c *Controller, step func(*pass, O) time.Duration) reconcile.Func {
	return func(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
		p := &pass{Controller: c, ctx: ctx}
		defer p.release()
		o := O(new(T))
		if !p.get(o, req.Namespace, req.Name) {
			return ctrl.Result{}, p.err
		}
		before, _ := o.DeepCopyObject().(O)
		after := step(p, o)
		if p.err == nil && !equality.Semantic.DeepEqual(before, o) {
			p.err = c.Status().Patch(ctx, o, client.MergeFrom(before))
		}
		if p.err != nil {
			return ctrl.Result{}, p.err
		}
		return ctrl.Result{RequeueAfter: after}, nil
	}
}

// do makes a call unless the pass has ended.
func (p *pass) do(call func() error) {
	if p.err == nil {
		p.err = call()
	}
}

// get reads an object, and reports whether it exists.
func (p *pass) get(o client.Object, namespace, name string) (found bool) {
	p.do(func() error {
		err := p.Get(p.ctx, client.ObjectKey{Namespace: namespace, Name: name}, o)
		found = err == nil
		return client.IgnoreNotFound(err)
	})
	return found
}

// list reads a list from the cache, or from the API server if from is p.live.
func list[L any, P interface {
	*L
	client.ObjectList
}](p *pass, from client.Reader, opts ...client.ListOption) (out L) {
	p.do(func() error { return from.List(p.ctx, P(&out), opts...) })
	return out
}

func (p *pass) create(o client.Object) {
	p.do(func() error { return p.Create(p.ctx, o) })
}

func (p *pass) patch(o client.Object, change client.Patch) {
	p.do(func() error { return p.Patch(p.ctx, o, change) })
}

// hold keeps other passes from starting anything that's limited in number until this one has saved what it decided.
// The cache can be behind, so a limit is checked twice while holding: against the cache, which is cheap, and then
// against the API server, which has the last word.
func (p *pass) hold() {
	if !p.holding {
		p.starting.Lock()
		p.holding = true
	}
}

func (p *pass) release() {
	if p.holding {
		p.starting.Unlock()
	}
}

func (p *pass) note(o client.Object, reason, action, format string, args ...any) {
	p.event(corev1.EventTypeNormal, o, reason, action, format, args...)
}

func (p *pass) warn(o client.Object, reason, action, format string, args ...any) {
	p.event(corev1.EventTypeWarning, o, reason, action, format, args...)
}

func (p *pass) event(severity string, o client.Object, reason, action, format string, args ...any) {
	if p.err == nil {
		p.recorder.Eventf(o, nil, severity, reason, action, format, args...)
	}
}

// announce logs, publishes and counts that a build or rollout entered a phase.
func announce[P interface {
	~string
	Terminal() bool
}](p *pass, o client.Object, action string, phase P, message string, total *prometheus.CounterVec) {
	if p.err != nil {
		return
	}
	severity := corev1.EventTypeNormal
	if slices.Contains([]string{"Failed", "RollingBack", "RecoveryFailed"}, string(phase)) {
		severity = corev1.EventTypeWarning
	}
	p.log("entered phase", "namespace", o.GetNamespace(), "name", o.GetName(), "phase", phase, "message", message)
	p.event(severity, o, string(phase), action, "%s", message)
	if phase.Terminal() {
		total.WithLabelValues(string(phase)).Inc()
	}
}

func (p *pass) log(message string, keysAndValues ...any) {
	logf.FromContext(p.ctx).Info(message, keysAndValues...)
}
