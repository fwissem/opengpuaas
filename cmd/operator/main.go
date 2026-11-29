// Command operator installs and keeps in step the DRA GPU Portal from the
// cluster-scoped DRAGPUPortal resource named cluster. It runs from the same
// image as the controller and the portal, deployed by OLM from the bundle.
package main

import (
	"flag"
	"log/slog"
	"os"

	"github.com/go-logr/logr"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
	"github.com/fwissem/dra-gpu-portal/internal/operator"
	"github.com/fwissem/dra-gpu-portal/internal/version"
)

// Environment of the operator Deployment, set by the ClusterServiceVersion.
const (
	envApplicationImage   = "RELATED_IMAGE_APPLICATION"
	envOAuthProxyImage    = "RELATED_IMAGE_OAUTH_PROXY"
	envAllocationPodImage = "RELATED_IMAGE_ALLOCATION_POD"
	envOperatorNamespace  = "OPERATOR_NAMESPACE"
)

func main() {
	var (
		probeAddr   string
		leaderElect bool
	)
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Address the health probe endpoint binds to.")
	flag.BoolVar(&leaderElect, "leader-elect", false, "Enable leader election so only one operator replica is active.")
	flag.Parse()

	handler := slog.NewJSONHandler(os.Stderr, nil)
	logger := slog.New(handler)
	logrLogger := logr.FromSlogHandler(handler)
	ctrl.SetLogger(logrLogger)
	klog.SetLogger(logrLogger)

	images := operator.Images{
		Application:   os.Getenv(envApplicationImage),
		OAuthProxy:    os.Getenv(envOAuthProxyImage),
		AllocationPod: os.Getenv(envAllocationPodImage),
	}
	ns := os.Getenv(envOperatorNamespace)
	logger.Info("starting operator", "version", version.String(), "namespace", ns,
		"applicationImage", images.Application, "oauthProxyImage", images.OAuthProxy, "allocationPodImage", images.AllocationPod)
	if ns == "" {
		// The write protection of the DRAGPUPortal admits the operator by
		// the user name of its ServiceAccount, in this namespace.
		logger.Error(envOperatorNamespace + " is required")
		os.Exit(1)
	}

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, resourcev1.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			logger.Error("unable to build scheme", "error", err)
			os.Exit(1)
		}
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		// No metrics endpoint: the operator's state is in the DRAGPUPortal
		// status, and an endpoint would need its own certificate and auth.
		Metrics:                       metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:        probeAddr,
		LeaderElection:                leaderElect,
		LeaderElectionID:              "dra-gpu-portal-operator-leader",
		LeaderElectionNamespace:       ns,
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		logger.Error("unable to create manager", "error", err)
		os.Exit(1)
	}
	kube := operator.NewKube(mgr.GetClient(), mgr.GetAPIReader())
	// Before any reconcile: the policy that lets only cluster
	// administrators and the operator write the DRAGPUPortal. The
	// reconciler checks it again each time and does nothing while it is
	// not in place, so a failure here is not fatal.
	ctx := ctrl.SetupSignalHandler()
	if err := operator.EnsureWriteProtection(ctx, kube, operator.OperatorUser(ns)); err != nil {
		logger.Error("unable to apply the write protection of the DRAGPUPortal; reconciles wait for it", "error", err)
	} else {
		logger.Info("write protection of the DRAGPUPortal in place", "policy", operator.WriteProtectionPolicy)
	}
	r := &operator.Reconciler{
		Client:            mgr.GetClient(),
		Kube:              kube,
		Images:            images,
		OperatorNamespace: ns,
	}
	if err := r.SetupWithManager(mgr); err != nil {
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
	if err := mgr.Start(ctx); err != nil {
		logger.Error("manager exited with error", "error", err)
		os.Exit(1)
	}
}
