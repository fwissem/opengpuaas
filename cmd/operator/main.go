// Command operator installs and keeps in step the OpenGPUaaS from the
// cluster-scoped OpenGPUaaS resource named cluster. It runs from the same
// image as the controller and the portal, deployed by OLM from the bundle.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/operator"
	"github.com/fwissem/opengpuaas/internal/version"
)

// Environment of the operator Deployment, set by the ClusterServiceVersion.
const (
	envApplicationImage  = "RELATED_IMAGE_APPLICATION"
	envOAuthProxyImage   = "RELATED_IMAGE_OAUTH_PROXY"
	envOperatorNamespace = "OPERATOR_NAMESPACE"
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
		Application: os.Getenv(envApplicationImage),
		OAuthProxy:  os.Getenv(envOAuthProxyImage),
	}
	ns := os.Getenv(envOperatorNamespace)
	logger.Info("starting operator", "version", version.String(), "namespace", ns,
		"applicationImage", images.Application, "oauthProxyImage", images.OAuthProxy)
	if ns == "" {
		// The write protection of the OpenGPUaaS admits the operator by
		// the user name and UID of its ServiceAccount, in this namespace.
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

	mgr, err := ctrl.NewManager(operator.SendWriteLimit(ctrl.GetConfigOrDie()), ctrl.Options{
		Scheme: scheme,
		// Of ConfigMaps, only the parameter ConfigMap, whose deletion the
		// reconciler watches (decision 67).
		Cache: operator.CacheOptions(),
		// No metrics endpoint: the operator's state is in the OpenGPUaaS
		// status, and an endpoint would need its own certificate and auth.
		Metrics:                       metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:        probeAddr,
		LeaderElection:                leaderElect,
		LeaderElectionID:              "opengpuaas-operator-leader",
		LeaderElectionNamespace:       ns,
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		logger.Error("unable to create manager", "error", err)
		os.Exit(1)
	}
	kube := operator.NewKube(mgr.GetClient(), mgr.GetAPIReader())
	ctx := ctrl.SetupSignalHandler()
	// The write protection admits the operator's ServiceAccount by user
	// name and UID: a ServiceAccount created later under the same name has
	// another UID.
	var sa corev1.ServiceAccount
	if err := mgr.GetAPIReader().Get(ctx, client.ObjectKey{Namespace: ns, Name: operator.OperatorServiceAccountName}, &sa); err != nil || sa.UID == "" {
		logger.Error("unable to read the operator's ServiceAccount, whose UID the write protection of the OpenGPUaaS admits", "serviceAccount", operator.OperatorServiceAccountName, "error", err)
		os.Exit(1)
	}
	kinds, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		logger.Error("unable to create the discovery client", "error", err)
		os.Exit(1)
	}
	r := &operator.Reconciler{
		Client:            mgr.GetClient(),
		Kube:              kube,
		Discovery:         kinds,
		Images:            images,
		OperatorNamespace: ns,
		OperatorUID:       string(sa.UID),
	}
	// Before any reconcile: the policy that lets only cluster
	// administrators and the operator write the OpenGPUaaS. The
	// reconciler checks it again each time and does nothing while it is
	// not in place, so a failure here is not fatal. When it creates or
	// repairs the policy, the OpenGPUaaS that exists is untrusted until a
	// cluster administrator changes it.
	if record, err := r.Protect(ctx); err != nil {
		logger.Error("unable to apply the write protection of the OpenGPUaaS; reconciles wait for it", "error", err)
	} else {
		logger.Info("write protection of the OpenGPUaaS in place", "policy", operator.WriteProtectionPolicy, "record", record)
	}
	// The kind GPUPoolClass is served as soon as the operator is installed, so
	// its policy does not wait for an OpenGPUaaS. Every reconcile, and every
	// look at the classes, applies it again before it acts on one.
	if err := r.ProtectPoolClasses(ctx); err != nil {
		logger.Error("unable to apply the write protection of the GPUPoolClasses; the next reconcile tries again", "error", err)
	}
	// Before the first login that asks for the right to change pools.
	if err := r.KeepPoolEditorGuard(ctx); err != nil {
		logger.Error("unable to apply the guard of the pool editor role; the next reconcile tries again", "error", err)
	}
	if err := r.SetupWithManager(mgr); err != nil {
		logger.Error("unable to set up reconciler", "error", err)
		os.Exit(1)
	}
	// Settles a record made at start, when no OpenGPUaaS exists to be
	// reconciled; leader elected, like the reconciler.
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error { return r.SettleFence(ctx) })); err != nil {
		logger.Error("unable to add the write protection settler", "error", err)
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
