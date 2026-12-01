package main

import (
	"flag"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
	"github.com/fwissem/dra-gpu-portal/internal/controller"
	"github.com/fwissem/dra-gpu-portal/internal/metricsauth"
	"github.com/fwissem/dra-gpu-portal/internal/version"
)

// defaultAllocationPodImage is the UBI micro image the Deployment passes.
const defaultAllocationPodImage = "registry.access.redhat.com/ubi9/ubi-micro@sha256:dbd325b96bcd432dd42816d31412bdf1dc0fb973b79ed310344bc23c76c068db"

func main() {
	var (
		metricsAddr    string
		metricsSecure  bool
		metricsCertDir string
		probeAddr      string
		leaderElect    bool
		leaderElectNS  string
		pools          string
		tolerations    string
		policyParams   string
		expiryGrace    time.Duration
		cfg            controller.Config
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8443", "Address the metrics endpoint binds to; \"0\" turns it off.")
	flag.BoolVar(&metricsSecure, "metrics-secure", true, "Serve /metrics over HTTPS and require a bearer token allowed to get the non-resource URL /metrics (TokenReview and SubjectAccessReview). false serves plain HTTP without authentication and is allowed only on a loopback --metrics-bind-address.")
	flag.StringVar(&metricsCertDir, "metrics-cert-dir", "", "Directory holding tls.crt and tls.key of the metrics endpoint (the service-serving certificate), reloaded when they change. Empty: a self-signed certificate (local runs only; no scraper trusts it).")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Address the health probe endpoint binds to.")
	flag.BoolVar(&leaderElect, "leader-elect", false, "Enable leader election so only one controller replica is active.")
	flag.StringVar(&leaderElectNS, "leader-election-namespace", "", "Namespace of the leader election lease. Defaults to the in-cluster namespace.")
	flag.StringVar(&pools, "pools", "", "Comma-separated DeviceClass names an assignment may name in spec.pool (required).")
	flag.StringVar(&cfg.ProductAttribute, "product-attribute", controller.DefaultProductAttribute, "Device attribute holding the product name, recorded in status.model.")
	flag.StringVar(&cfg.CardAttribute, "card-attribute", controller.DefaultCardAttribute, "Device attribute identifying the parent card, recorded in status.card.")
	flag.StringVar(&cfg.AllocationPodImage, "allocation-pod-image", defaultAllocationPodImage, "Image of the short-lived pod that makes the scheduler allocate a claim.")
	flag.StringVar(&tolerations, "allocation-pod-tolerations", "",
		"Comma-separated taint keys the allocation pod tolerates (operator Exists, every effect), for GPU nodes that are tainted, such as nvidia.com/gpu. The policy controller-restrictions-pods must list the same keys (variable allocationPodTolerationKeys). Empty: no toleration.")
	flag.StringVar(&cfg.OptInLabel, "opt-in-label", "gaas/enabled", `Namespace label that must be "true" for assignments in the namespace to be reconciled.`)
	flag.DurationVar(&cfg.MaxDuration, "max-duration", 168*time.Hour, "Longest duration an assignment may request.")
	flag.StringVar(&policyParams, "policy-params", controller.DefaultPolicyParams,
		"ConfigMap (namespace/name) of the gpuassignment-policy parameters, into which the controller publishes each pool's sizes (keys sizes.<pool>) and from which it reads the cards reserved for whole-card use (keys fullCardOnly.<pool>, comma-separated card attribute values). Empty: publish nothing, reserve no card.")
	flag.StringVar(&cfg.Packing, "packing", controller.PackingLeastRemaining,
		"How a claim steers the scheduler to a card: least-remaining (prefer the card with the least remaining capacity that can take the request, then any card) or none (any card).")
	flag.BoolVar(&cfg.SerializePerPool, "serialize-per-pool", true,
		"Place the requests of a pool one at a time, in creation order, so each placement sees the previous one; requests for different pools stay independent.")
	flag.DurationVar(&cfg.SerializeTimeout, "serialize-timeout", controller.DefaultSerializeTimeout,
		"Longest time one request may hold its pool while its claim waits for a reservation; after it, the next requests of the pool go ahead.")
	flag.StringVar(&cfg.PositionAttribute, "position-attribute", "",
		"Device attribute giving a device's position on its card (the simulated driver publishes partition). Empty: no position preference.")
	flag.Var(optionalBool{&cfg.PositionPreference}, "position-preference",
		"Make a packed claim prefer first, on its preferred card, the free device that leaves the most larger shapes available, then the lowest position (needs --position-attribute). Default: on when --position-attribute is set, off otherwise.")
	flag.BoolVar(&cfg.MoveUnusedReservations, "move-unused-reservations", false,
		"Move a reservation that no pod uses to a fuller card when that frees a card or leaves fewer partly used cards: the claim is released, deleted and made again under the same name. Off by default; the policy parameter key moveUnusedReservations (\"true\" or \"false\"), when set, overrides this flag.")
	flag.DurationVar(&cfg.MoveInterval, "move-interval", controller.DefaultMoveInterval,
		"Shortest time between two reservation moves of a pool, and how often moves are evaluated. The policy parameter key moveInterval, when set to a valid duration, overrides this flag.")
	flag.DurationVar(&expiryGrace, "expiry-grace", controller.DefaultExpiryGrace,
		"How long after its expiry an assignment is deleted, from 0 (at expiry) to 720h. At that time the controller stops the pods that still use its claim, releases the claim and deletes the assignment; until then it can be renewed.")
	flag.Parse()
	cfg.Pools = controller.ParsePools(pools)
	cfg.AllocationPodTolerationKeys = controller.ParseTolerationKeys(tolerations)
	cfg.ExpiryGrace = &expiryGrace

	handler := slog.NewJSONHandler(os.Stderr, nil)
	logger := slog.New(handler)
	logrLogger := logr.FromSlogHandler(handler)
	ctrl.SetLogger(logrLogger)
	// client-go (leader election among others) logs through klog; send it to the
	// same handler so every line stays JSON.
	klog.SetLogger(logrLogger)

	var err error
	if cfg.PolicyParams, err = controller.ParsePolicyParams(policyParams); err != nil {
		logger.Error("invalid --policy-params", "error", err)
		os.Exit(1)
	}

	logger.Info("starting controller", "version", version.String(),
		"pools", cfg.Pools, "policyParams", cfg.PolicyParams.String(), "productAttribute", cfg.ProductAttribute, "cardAttribute", cfg.CardAttribute,
		"allocationPodImage", cfg.AllocationPodImage, "allocationPodTolerationKeys", cfg.AllocationPodTolerationKeys, "packing", cfg.Packing, "serializePerPool", cfg.SerializePerPool, "serializeTimeout", cfg.SerializeTimeout.String(),
		"positionAttribute", cfg.PositionAttribute, "positionPreference", cfg.PositionPreferenceOn(),
		"moveUnusedReservations", cfg.MoveUnusedReservations, "moveInterval", cfg.MoveInterval.String(),
		"optInLabel", cfg.OptInLabel, "maxDuration", cfg.MaxDuration.String(), "expiryGrace", expiryGrace.String(),
		"metricsBindAddress", metricsAddr, "metricsSecure", metricsSecure, "metricsCertDir", metricsCertDir)

	metricsOpts, err := metricsOptions(metricsAddr, metricsSecure, metricsCertDir,
		metricsauth.FilterProvider(metricsauth.Options{Logger: logger}))
	if err != nil {
		logger.Error("invalid metrics settings", "error", err)
		os.Exit(1)
	}
	if metricsSecure && metricsCertDir == "" && metricsAddr != "0" {
		logger.Warn("--metrics-cert-dir is not set: the metrics endpoint uses a self-signed certificate")
	}

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, resourcev1.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			logger.Error("unable to build scheme", "error", err)
			os.Exit(1)
		}
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                        scheme,
		Cache:                         controller.CacheOptions(),
		Metrics:                       metricsOpts,
		HealthProbeBindAddress:        probeAddr,
		LeaderElection:                leaderElect,
		LeaderElectionID:              "dra-gpu-portal-controller-leader",
		LeaderElectionNamespace:       leaderElectNS,
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		logger.Error("unable to create manager", "error", err)
		os.Exit(1)
	}

	reconciler, err := controller.NewGPUAssignmentReconciler(mgr, cfg)
	if err != nil {
		logger.Error("unable to create reconciler", "error", err)
		os.Exit(1)
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		logger.Error("unable to set up reconciler", "error", err)
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		logger.Error("unable to add healthz check", "error", err)
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		logger.Error("unable to add readyz check", "error", err)
		os.Exit(1)
	}

	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		logger.Error("manager exited with error", "error", err)
		os.Exit(1)
	}
}

// optionalBool is a boolean flag that tells whether it was set: unset, the
// pointer stays nil and the controller applies its default.
type optionalBool struct{ p **bool }

func (o optionalBool) String() string {
	if o.p == nil || *o.p == nil {
		return ""
	}
	return strconv.FormatBool(**o.p)
}

func (o optionalBool) Set(s string) error {
	v, err := strconv.ParseBool(s)
	if err != nil {
		return err
	}
	*o.p = &v
	return nil
}

// IsBoolFlag lets the flag be given without a value, as -position-preference.
func (o optionalBool) IsBoolFlag() bool { return true }
