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

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/metricsauth"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/usage"
	"github.com/fwissem/opengpuaas/internal/version"
)

func main() {
	var (
		metricsAddr    string
		metricsSecure  bool
		metricsCertDir string
		probeAddr      string
		leaderElect    bool
		leaderElectNS  string
		poolNames      string
		managedPools   string
		tolerations    string
		policyParams   string
		expiryGrace    time.Duration
		releaseStop    time.Duration
		expiryStop     time.Duration
		activityUUID   string
		cfg            controller.Config
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8443", "Address the metrics endpoint binds to; \"0\" turns it off.")
	flag.BoolVar(&metricsSecure, "metrics-secure", true, "Serve /metrics over HTTPS and require a bearer token allowed to get the non-resource URL /metrics (TokenReview and SubjectAccessReview). false serves plain HTTP without authentication and is allowed only on a loopback --metrics-bind-address.")
	flag.StringVar(&metricsCertDir, "metrics-cert-dir", "", "Directory holding tls.crt and tls.key of the metrics endpoint (the service-serving certificate), reloaded when they change. Empty: a self-signed certificate (local runs only; no scraper trusts it).")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Address the health probe endpoint binds to.")
	flag.BoolVar(&leaderElect, "leader-elect", false, "Enable leader election so only one controller replica is active.")
	flag.StringVar(&leaderElectNS, "leader-election-namespace", "", "Namespace of the leader election lease. Defaults to the in-cluster namespace.")
	flag.StringVar(&poolNames, "pools", "", "Comma-separated DeviceClass names an assignment may name in spec.pool. Empty: no pool is offered, and what is held is still released.")
	flag.StringVar(&managedPools, "managed-pools", "", "Comma-separated <name>=<driver>/<model> of the pools, among --pools, that have a GPUPoolClass: a claim is made in one only while its class is accepted, and names the driver and the model of its cards. A name alone: no claim is made. Empty: none.")
	flag.StringVar(&cfg.ProductAttribute, "product-attribute", controller.DefaultProductAttribute, "Device attribute holding the product name, recorded in status.model.")
	flag.StringVar(&cfg.CardAttribute, "card-attribute", controller.DefaultCardAttribute, "Device attribute identifying the parent card, recorded in status.card.")
	flag.StringVar(&cfg.TypeAttribute, "type-attribute", inventory.DefaultTypeAttribute, "Device attribute holding a device's type: gpu for a whole card, mig for a pre-cut MIG slice (static MIG).")
	flag.StringVar(&cfg.ParentAttribute, "parent-attribute", inventory.DefaultParentAttribute, "Device attribute naming the card of a MIG device (static MIG).")
	flag.StringVar(&cfg.DriverVersionAttribute, "driver-version-attribute", inventory.DefaultDriverVersionAttribute, "Device attribute holding the driver version, recorded per pool in the GPUPool's status.driverVersion (informational).")
	flag.StringVar(&cfg.CUDAVersionAttribute, "cuda-version-attribute", inventory.DefaultCUDAVersionAttribute, "Device attribute holding the CUDA version, recorded per pool in the GPUPool's status.cudaVersion (informational).")
	flag.StringVar(&cfg.AllocationPodImage, "allocation-pod-image", "", "Image of the short-lived pod that makes the scheduler allocate a claim, which runs /usr/local/bin/hold: the project image, the controller's own (required; the manifests pass the controller's image).")
	flag.StringVar(&tolerations, "allocation-pod-tolerations", "",
		"Comma-separated taint keys the allocation pod tolerates (operator Exists, every effect), for GPU nodes that are tainted, such as nvidia.com/gpu. The policy controller-restrictions-pods must list the same keys (variable allocationPodTolerationKeys). Empty: no toleration.")
	flag.StringVar(&policyParams, "policy-params", controller.DefaultPolicyParams,
		"ConfigMap (namespace/name) of the gpureservation-policy parameters, from which the controller reads the team label keys (teamLabel, organisationLabel; an assignment is admitted only in a namespace whose team label is set) and the service levels and their Timed durations (levelLabel, levels, timedMaximum.<level>: the longest duration of a reservation at that level). Empty: the default team label key opengpuaas.io/team.")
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
	flag.DurationVar(&expiryGrace, "expiry-grace", controller.DefaultExpiryGrace,
		"How long after its expiry an assignment is deleted, from 0 (at expiry) to 720h. At that time the controller stops the pods that still use its claim, releases the claim and deletes the assignment; until then it can be renewed.")
	flag.DurationVar(&releaseStop, "release-stop-delay", controller.DefaultReleaseStopDelay,
		"How long after a release (the reservation deleted) the controller stops the pods that still use its claim, from 0 (at once) to 720h; the slice stays counted in the team's quota until they stop. The portal takes the same value.")
	flag.DurationVar(&expiryStop, "expiry-stop-delay", controller.DefaultExpiryStopDelay,
		"How long after its expiry the controller stops the pods that still use an assignment's claim, from 0 to 720h, at the latest at the deletion (--expiry-grace); the assignment itself stays, renewable and counted in the team's quota, until its deletion.")
	flag.StringVar(&cfg.Activity.Source, "activity-source", controller.ActivityNone,
		"Where the controller reads GPU usage (status.usage, the Idle condition): none (nothing is measured), prometheus (the NVIDIA DCGM exporter's series through --activity-url, with the controller's ServiceAccount token) or simulated (the ConfigMap opengpuaas-sim-activity of the namespace of --policy-params, for development clusters only).")
	flag.StringVar(&cfg.Activity.URL, "activity-url", usage.DefaultPrometheusURL,
		"The Prometheus querier of --activity-source=prometheus: https (http only on a loopback host). The default is the Thanos querier's tenancy port, which answers for the one namespace of --activity-namespace.")
	flag.StringVar(&cfg.Activity.Namespace, "activity-namespace", usage.DefaultPrometheusNamespace,
		"Namespace of the DCGM exporter, a DNS label: every query of --activity-source=prometheus filters on it.")
	flag.StringVar(&cfg.Activity.CAFile, "activity-ca-file", "",
		"PEM file of the CA that signs the querier's certificate (--activity-source=prometheus), read once at start: restart the controller after the CA rotates. Empty: the service CA of the ServiceAccount volume ("+usage.ServiceCAFile+").")
	flag.DurationVar(&cfg.Activity.Interval, "activity-interval", controller.DefaultActivityInterval,
		"Time between two reads of the activity source, from 10s to 10m.")
	flag.StringVar(&activityUUID, "activity-uuid-attributes", controller.DefaultActivityUUIDAttributes,
		"Comma-separated device attributes giving the UUID of a device's card as the monitoring names it, the first one present wins; any but the last names the card of a slice, whose instance must then be known.")
	flag.StringVar(&cfg.Activity.InstanceAttribute, "activity-instance-attribute", "",
		"Device attribute giving the GPU instance id of a slice (the simulated driver's partition). Empty, or absent on a device (NVIDIA's DRA driver publishes none): a MIG slice is matched to the exporter's GPU instance by its profile when that profile is the only one of its kind on the card, else its usage is unknown.")
	flag.DurationVar(&cfg.HistoryStep, "usage-history-step", v1alpha1.HistoryFineStep,
		"Fine step of the usage histories (24 hours of 288 slots at the default), from 30s to 5m, dividing an hour; a pool's history steps by 12 of them. Shorter than 5m only on development clusters (the e2e suites).")
	flag.StringVar(&cfg.MaintenanceWebhookDir, "maintenance-webhook-dir", "",
		"Directory where the maintenance webhook Secret is mounted (keys url, hmac_key, bearer_token, ca.crt), read at each send. Empty: no webhook (the default).")
	flag.Parse()
	cfg.Pools = controller.ParsePools(poolNames)
	cfg.AllocationPodTolerationKeys = controller.ParseTolerationKeys(tolerations)
	cfg.ExpiryGrace = &expiryGrace
	cfg.ReleaseStopDelay, cfg.ExpiryStopDelay = &releaseStop, &expiryStop
	cfg.Activity.UUIDAttributes = controller.SplitList(activityUUID)

	handler := slog.NewJSONHandler(os.Stderr, nil)
	logger := slog.New(handler)
	logrLogger := logr.FromSlogHandler(handler)
	ctrl.SetLogger(logrLogger)
	// client-go (leader election among others) logs through klog; send it to the
	// same handler so every line stays JSON.
	klog.SetLogger(logrLogger)

	var err error
	if cfg.ManagedPools, cfg.PoolCards, err = controller.ParseManagedPools(managedPools); err != nil {
		logger.Error("invalid --managed-pools", "error", err)
		os.Exit(1)
	}
	if cfg.PolicyParams, err = controller.ParsePolicyParams(policyParams); err != nil {
		logger.Error("invalid --policy-params", "error", err)
		os.Exit(1)
	}

	logger.Info("starting controller", "version", version.String(),
		"pools", cfg.Pools, "managedPools", managedPools, "policyParams", cfg.PolicyParams.String(), "productAttribute", cfg.ProductAttribute, "cardAttribute", cfg.CardAttribute,
		"typeAttribute", cfg.TypeAttribute, "parentAttribute", cfg.ParentAttribute,
		"driverVersionAttribute", cfg.DriverVersionAttribute, "cudaVersionAttribute", cfg.CUDAVersionAttribute,
		"allocationPodImage", cfg.AllocationPodImage, "allocationPodTolerationKeys", cfg.AllocationPodTolerationKeys, "packing", cfg.Packing, "serializePerPool", cfg.SerializePerPool, "serializeTimeout", cfg.SerializeTimeout.String(),
		"positionAttribute", cfg.PositionAttribute, "positionPreference", cfg.PositionPreferenceOn(),
		"expiryGrace", expiryGrace.String(), "releaseStopDelay", releaseStop.String(), "expiryStopDelay", expiryStop.String(),
		"activitySource", cfg.Activity.Source, "activityInterval", cfg.Activity.Interval.String(),
		"activityUUIDAttributes", cfg.Activity.UUIDAttributes, "activityInstanceAttribute", cfg.Activity.InstanceAttribute,
		"activityURL", usage.RedactURL(cfg.Activity.URL), "activityNamespace", cfg.Activity.Namespace, "activityCAFile", cfg.Activity.CAFile,
		"metricsBindAddress", metricsAddr, "metricsSecure", metricsSecure, "metricsCertDir", metricsCertDir,
		"maintenanceWebhookDir", cfg.MaintenanceWebhookDir)
	pools.WarnWithoutPools(logger, cfg.Pools)
	if cfg.Activity.Source == controller.ActivitySimulated {
		logger.Warn("--activity-source=simulated: GPU usage is read from a ConfigMap that anyone who may edit the application namespace can write, " +
			"so they can mark every reservation idle and have it released for inactivity; for development clusters only")
	}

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

	mgr, err := ctrl.NewManager(controller.SendClaimLimit(ctrl.GetConfigOrDie()), ctrl.Options{
		Scheme:                        scheme,
		Cache:                         controller.CacheOptions(cfg.PolicyParams, cfg.Pools),
		Client:                        controller.ClientOptions(),
		Metrics:                       metricsOpts,
		HealthProbeBindAddress:        probeAddr,
		LeaderElection:                leaderElect,
		LeaderElectionID:              "opengpuaas-controller-leader",
		LeaderElectionNamespace:       leaderElectNS,
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		logger.Error("unable to create manager", "error", err)
		os.Exit(1)
	}

	reconciler, err := controller.NewGPUReservationReconciler(mgr, cfg)
	if err != nil {
		logger.Error("unable to create reconciler", "error", err)
		os.Exit(1)
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		logger.Error("unable to set up reconciler", "error", err)
		os.Exit(1)
	}

	if err := controller.SetupNodeLayoutWithManager(mgr, cfg); err != nil {
		logger.Error("unable to set up node layout observer", "error", err)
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
