// Package controller implements the copa-rollout-controller. One Controller reconciles every resource: the inventory
// finds SourceImages, each SourceImage gets PatchBuilds and PatchRollouts, and pods are checked for missed swaps.
package controller

import (
	"context"
	"crypto/ed25519"
	"errors"
	"flag"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/imageref"
	"github.com/sozercan/copacabana/internal/registry"
)

// Mode is what the controller does in a cluster.
type Mode string

// Modes the controller runs in.
const (
	ModeReportOnly Mode = "report-only" // scans, no patches
	ModeBuilder    Mode = "builder"     // builds patches and rolls them out
	ModeConsumer   Mode = "consumer"    // rolls out patches another cluster built
)

// Config is the controller configuration. In a later version this would come from a PatchPolicy resource.
type Config struct {
	Mode                                Mode
	Platforms                           []string
	InsecureRegistries                  string
	PatchedPrefix, StagingPrefix        string
	BuilderNamespace, VerifierNamespace string
	WorkerImage, BuildKitImage          string
	TrivyServer                         string
	PublicKey                           ed25519.PublicKey // verifies attestations from the verify Job
	ResolveInterval, RescanInterval     time.Duration
	MaxConcurrentBuilds                 int
	BuildTimeout                        time.Duration
	RolloutDeadline, HealthyFor, Soak   time.Duration
	MaxConcurrentRestarts               int
	RequireSafeStrategy                 bool
	AllowEmulation                      bool
	AllowNewVulnerabilities             bool
}

// BindFlags adds a flag for each setting that is a plain value.
func (c *Config) BindFlags(fs *flag.FlagSet) {
	fs.StringVar((*string)(&c.Mode), "mode", string(ModeBuilder), "report-only, builder, or consumer")
	fs.StringVar(&c.InsecureRegistries, "insecure-registries", "", "comma-separated plain-HTTP registry hosts")
	fs.StringVar(&c.PatchedPrefix, "patched-prefix", "", "registry prefix for verified patches, e.g. myacr.azurecr.io/patched")
	fs.StringVar(&c.StagingPrefix, "staging-prefix", "", "registry prefix build Jobs push to, e.g. myacr.azurecr.io/staging")
	fs.StringVar(&c.BuilderNamespace, "builder-namespace", "copa-builder", "namespace for PatchBuilds and scan and build Jobs")
	fs.StringVar(&c.VerifierNamespace, "verifier-namespace", "copa-verifier", "namespace for verify Jobs")
	fs.StringVar(&c.WorkerImage, "worker-image", "", "copa-worker image")
	fs.StringVar(&c.BuildKitImage, "buildkit-image", "moby/buildkit:v0.33.0-rootless", "rootless BuildKit image for build Jobs")
	fs.StringVar(&c.TrivyServer, "trivy-server", "http://trivy-server.copa-builder:4954", "Trivy server URL")
	fs.DurationVar(&c.ResolveInterval, "resolve-interval", 2*time.Minute, "how often to re-resolve tags, which is how tag drift is noticed")
	fs.DurationVar(&c.RescanInterval, "rescan-interval", 24*time.Hour, "how often to rescan each source for new fixes")
	fs.IntVar(&c.MaxConcurrentBuilds, "max-concurrent-builds", 4, "PatchBuilds in flight at once")
	fs.DurationVar(&c.BuildTimeout, "build-timeout", 30*time.Minute, "deadline for each scan, build or verify Job")
	fs.DurationVar(&c.RolloutDeadline, "rollout-deadline", 10*time.Minute, "how long a restarted Deployment has to become ready")
	fs.DurationVar(&c.HealthyFor, "healthy-for", 2*time.Minute, "how long new pods must stay healthy before a workload counts as done")
	fs.DurationVar(&c.Soak, "soak", 24*time.Hour, "how long patched workloads must run healthy before the patch is known-good")
	fs.IntVar(&c.MaxConcurrentRestarts, "max-concurrent-restarts", 3, "Deployments restarting at once across the cluster, and Deployments that try a patch before it has stayed healthy anywhere")
	fs.BoolVar(&c.RequireSafeStrategy, "require-safe-strategy", true, "skip Deployments without maxUnavailable 0, surge, and readiness probes")
	fs.BoolVar(&c.AllowEmulation, "allow-emulation", false, "build platforms without matching nodes under qemu on the builder pool")
	fs.BoolVar(&c.AllowNewVulnerabilities, "allow-new-vulnerabilities", false, "let verification pass when patching adds vulnerabilities")
}

// Validate reports settings that are missing or wrong.
func (c *Config) Validate() error {
	builds := c.Mode == ModeReportOnly || c.Mode == ModeBuilder
	switch {
	case !builds && c.Mode != ModeConsumer:
		return fmt.Errorf("unknown --mode %q", c.Mode)
	case c.PatchedPrefix == "" || len(c.Platforms) == 0:
		return errors.New("--patched-prefix and --platforms are required")
	case builds && (c.StagingPrefix == "" || c.WorkerImage == ""):
		return fmt.Errorf("--staging-prefix and --worker-image are required in %s mode", c.Mode)
	}
	return nil
}

// repoKey turns a canonical repository into a path that keeps registries apart,
// such as index.docker.io/library/nginx -> docker.io/library/nginx.
func repoKey(repository string) string {
	host, path, _ := strings.Cut(repository, "/")
	if host == "index.docker.io" {
		host = "docker.io"
	}
	return strings.ReplaceAll(host, ":", "-") + "/" + path
}

// patchedRepository returns where verified patches of a source repository live.
func (c *Config) patchedRepository(source string) string {
	return c.PatchedPrefix + "/" + repoKey(source)
}

// stagingRepository returns where build Jobs push patched images of a source repository.
func (c *Config) stagingRepository(source string) string {
	return c.StagingPrefix + "/" + repoKey(source)
}

// reportRepository returns where scan Jobs push reports for a source repository.
func (c *Config) reportRepository(source string) string {
	return c.StagingPrefix + "/reports/" + repoKey(source)
}

// tagBase returns the base for patched tags of a canonical reference.
func tagBase(reference string) string {
	p, err := imageref.Parse(reference)
	if err != nil {
		return "unknown"
	}
	return imageref.TagBase(p)
}

// Controller reconciles every resource. One instance runs at a time (leader election).
type Controller struct {
	client.Client
	live     client.Reader // reads from the API server, not from the cache
	config   *Config
	registry *registry.Client
	recorder events.EventRecorder
	recheck  func(ctx context.Context, patch v1alpha1.PatchRef, sourceDigest string, platforms []v1alpha1.PlatformDigest) error
	starting sync.Mutex // see pass.hold

	resolved  *memo[*registry.Resolved]
	public    *memo[bool]
	exact     *memo[bool]
	builtFrom *memo[string] // see isForAnother
}

// New returns a controller.
func New(c client.Client, live client.Reader, cfg *Config, reg *registry.Client, recorder events.EventRecorder) *Controller {
	out := &Controller{
		Client: c, live: live, config: cfg, registry: reg, recorder: recorder,
		resolved: newMemo[*registry.Resolved](cfg.ResolveInterval, cfg.ResolveInterval),
		public:   newMemo[bool](cfg.ResolveInterval, cfg.ResolveInterval),
		exact:    newMemo[bool](exactTagInterval, cfg.ResolveInterval),
		// A failure isn't kept, so that a lookup that ran out of time goes on where it stopped.
		builtFrom: newMemo[string](builtFromInterval, 0),
	}
	out.recheck = out.recheckPatch
	return out
}

// CacheOptions returns what the controller keeps in memory. That's every object of the kinds it watches, but of pods,
// which are by far the most, only those it looks at: opted-in ones, and those of its own Jobs.
func (c *Config) CacheOptions() cache.Options {
	optedIn := labels.SelectorFromSet(labels.Set{v1alpha1.LabelWorkloadOptIn: v1alpha1.OptInValue})
	return cache.Options{
		DefaultTransform: cache.TransformStripManagedFields(),
		ByObject: map[client.Object]cache.ByObject{&corev1.Pod{}: {Namespaces: map[string]cache.Config{
			cache.AllNamespaces: {LabelSelector: optedIn},
			c.BuilderNamespace:  {},
			c.VerifierNamespace: {},
		}}},
	}
}

// SetupWithManager registers what the configured mode needs.
func (c *Controller) SetupWithManager(mgr ctrl.Manager) error {
	inventory := enqueue(func(client.Object) client.ObjectKey { return client.ObjectKey{Name: "inventory"} })
	errs := []error{
		// Every workload or Namespace change triggers one inventory pass.
		ctrl.NewControllerManagedBy(mgr).Named("inventory").
			Watches(&appsv1.Deployment{}, inventory).
			Watches(&appsv1.StatefulSet{}, inventory).
			Watches(&appsv1.DaemonSet{}, inventory).
			Watches(&batchv1.CronJob{}, inventory).
			Watches(&corev1.Namespace{}, inventory).
			WithOptions(workers(1)).
			Complete(reconcile.Func(c.reconcileInventory)),
		ctrl.NewControllerManagedBy(mgr).For(&v1alpha1.SourceImage{}).
			Watches(&v1alpha1.PatchBuild{}, enqueue(func(b *v1alpha1.PatchBuild) client.ObjectKey {
				return client.ObjectKey{Name: b.Labels[v1alpha1.LabelSourceImage]}
			})).
			Watches(&v1alpha1.PatchRollout{}, enqueue(func(ro *v1alpha1.PatchRollout) client.ObjectKey {
				if !ro.Status.Phase.Terminal() {
					return client.ObjectKey{}
				}
				return client.ObjectKey{Name: ro.Spec.SourceImage}
			})).
			WithOptions(workers(maxLookups)).
			Complete(reconcileStatus(c, (*pass).stepSource)),
	}
	if c.config.Mode != ModeConsumer {
		errs = append(errs, ctrl.NewControllerManagedBy(mgr).For(&v1alpha1.PatchBuild{}).
			// Jobs live in two namespaces, so they're linked by label, not owner.
			Watches(&batchv1.Job{}, enqueue(func(j *batchv1.Job) client.ObjectKey {
				return client.ObjectKey{Namespace: c.config.BuilderNamespace, Name: j.Labels[v1alpha1.LabelPatchBuild]}
			})).
			WithOptions(workers(4)).
			Complete(reconcileStatus(c, (*pass).stepBuild)))
	}
	if c.config.Mode != ModeReportOnly {
		errs = append(errs,
			ctrl.NewControllerManagedBy(mgr).For(&v1alpha1.PatchRollout{}).
				Watches(&v1alpha1.PatchApproval{}, enqueue(func(a *v1alpha1.PatchApproval) client.ObjectKey {
					return client.ObjectKey{Namespace: a.Namespace, Name: a.Spec.Rollout}
				})).
				Watches(&appsv1.Deployment{}, handler.EnqueueRequestsFromMapFunc(c.rolloutsForDeployment)).
				WithOptions(workers(2)).
				Complete(reconcileStatus(c, (*pass).stepRollout)),
			ctrl.NewControllerManagedBy(mgr).Named("missedswap").
				For(&corev1.Pod{}, builder.WithPredicates(newOptedInPods)).
				WithOptions(workers(2)).
				Complete(reconcile.Func(c.reconcilePod)))
	}
	return errors.Join(errs...)
}

// enqueue reconciles what key returns for an object, unless that has no name.
func enqueue[T client.Object](key func(T) client.ObjectKey) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		if t, ok := o.(T); ok && key(t).Name != "" {
			return []reconcile.Request{{NamespacedName: key(t)}}
		}
		return nil
	})
}

func workers(n int) controller.Options {
	return controller.Options{
		MaxConcurrentReconciles: n,
		RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Second, time.Minute),
	}
}

// memo remembers the results of slow lookups by key.
type memo[V any] struct {
	ttl, retry time.Duration // how long a result and a failure are kept

	mu      sync.Mutex // for what follows; not held during a lookup
	entries map[string]remembered[V]
	swept   time.Time
}

type remembered[V any] struct {
	value   V
	err     error
	expires time.Time
}

func newMemo[V any](ttl, retry time.Duration) *memo[V] {
	return &memo[V]{ttl: ttl, retry: retry, entries: map[string]remembered[V]{}, swept: time.Now().Add(-ttl)}
}

// get looks key up again if what's remembered has expired. When that fails, it returns the last value with the error.
func (m *memo[V]) get(ctx context.Context, key string, lookUp func(context.Context) (V, error)) (V, error) {
	m.mu.Lock()
	last := m.entries[key]
	m.mu.Unlock()
	if time.Now().Before(last.expires) {
		return last.value, last.err
	}
	ctx, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	value, err := lookUp(ctx)
	next := remembered[V]{value: value, expires: time.Now().Add(m.ttl)}
	if err != nil {
		next = remembered[V]{value: last.value, err: err, expires: time.Now().Add(m.retry)}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[key] = next
	// What's still in use was looked up again soon after it expired, even if that failed.
	if unused := time.Now().Add(-m.ttl); !m.swept.After(unused) {
		maps.DeleteFunc(m.entries, func(_ string, e remembered[V]) bool { return e.expires.Before(unused) })
		m.swept = time.Now()
	}
	return next.value, next.err
}

var (
	buildsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "copa_builds_total",
		Help: "PatchBuilds by final phase.",
	}, []string{"phase"})
	rolloutsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "copa_rollouts_total",
		Help: "PatchRollouts by final phase.",
	}, []string{"phase"})
	rolloutDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "copa_rollout_to_running_seconds",
		Help:    "Time from a PatchRollout being created to the candidate being known-good.",
		Buckets: prometheus.ExponentialBuckets(30, 2, 12),
	})
	missedSwaps = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "copa_missed_swaps_total",
		Help: "Opted-in pods created with a swappable image that admission didn't swap.",
	}, []string{"namespace"})
)

func init() {
	metrics.Registry.MustRegister(buildsTotal, rolloutsTotal, rolloutDuration, missedSwaps)
}
