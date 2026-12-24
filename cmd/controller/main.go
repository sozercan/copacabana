// Command copa-rollout-controller finds the images opted-in workloads run, builds verified Copa patches for them
// in isolated Jobs, and rolls approved patches out through admission.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/sozercan/copacabana/api/v1alpha1"
	"github.com/sozercan/copacabana/internal/attest"
	"github.com/sozercan/copacabana/internal/controller"
	"github.com/sozercan/copacabana/internal/registry"
)

func main() {
	if err := run(); err != nil {
		ctrl.Log.WithName("setup").Error(err, "controller stopped")
		os.Exit(1)
	}
}

func run() error {
	var cfg controller.Config
	cfg.BindFlags(flag.CommandLine)
	platforms := flag.String("platforms", "linux/amd64", "comma-separated platforms to patch; a patch must cover every one of them that its source has")
	publicKey := flag.String("attestation-public-key", "/keys/signing.pub", "public key that verifies patch attestations")
	flag.String("system-namespace", "copa-system", "ignored; the controller works in the namespace it runs in")
	metrics := flag.String("metrics-bind-address", ":8080", "metrics address")
	probes := flag.String("health-probe-bind-address", ":8081", "health probe address")
	leader := flag.Bool("leader-elect", true, "elect a leader so only one replica reconciles at a time")
	var logging zap.Options
	logging.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&logging)))

	for s := range strings.FieldsFuncSeq(*platforms, func(r rune) bool { return r == ',' || r == ' ' }) {
		p, err := registry.ParsePlatform(s)
		if err != nil {
			return fmt.Errorf("invalid --platforms: %w", err)
		}
		cfg.Platforms = append(cfg.Platforms, registry.PlatformString(p)) // linux/arm64/v8 is linux/arm64
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	if cfg.Mode != controller.ModeReportOnly || *publicKey != "" {
		key, err := attest.ReadPublicKey(*publicKey)
		if err != nil {
			return err
		}
		cfg.PublicKey = key
	}

	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
		return err
	}
	kubeconfig, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(kubeconfig, ctrl.Options{
		Scheme:                 scheme,
		Cache:                  cfg.CacheOptions(),
		Metrics:                metricsserver.Options{BindAddress: *metrics},
		HealthProbeBindAddress: *probes,
		LeaderElection:         *leader,
		LeaderElectionID:       "copa-rollout-controller.copa.sh",
		// A crashed leader's lease is released on shutdown so a standby takes over within seconds.
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		return err
	}
	c := controller.New(mgr.GetClient(), mgr.GetAPIReader(), &cfg, registry.New(cfg.InsecureRegistries), mgr.GetEventRecorder("copa-rollout-controller"))
	if err := errors.Join(mgr.AddHealthzCheck("ping", healthz.Ping), mgr.AddReadyzCheck("ping", healthz.Ping), c.SetupWithManager(mgr)); err != nil {
		return err
	}
	ctrl.Log.WithName("setup").Info("starting", "mode", cfg.Mode, "platforms", cfg.Platforms, "patched", cfg.PatchedPrefix)
	return mgr.Start(ctrl.SetupSignalHandler())
}
