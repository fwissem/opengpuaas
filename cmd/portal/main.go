package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	authenticationv1client "k8s.io/client-go/kubernetes/typed/authentication/v1"
	authorizationv1client "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/metricsauth"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/portal"
	"github.com/fwissem/opengpuaas/internal/version"
)

const shutdownTimeout = 10 * time.Second

func main() {
	cfg, err := parseFlags(flag.CommandLine, os.Args[1:])
	if err != nil {
		os.Exit(2)
	}
	cfg.PublicURL = publicURL(cfg.PublicURL, os.Getenv)

	handler := slog.NewJSONHandler(os.Stderr, nil)
	logger := slog.New(handler)
	// client-go logs through klog; send it to the same handler so every line
	// stays JSON.
	klog.SetLogger(logr.FromSlogHandler(handler))
	// The certificate watcher logs through controller-runtime.
	ctrl.SetLogger(logr.FromSlogHandler(handler))

	if err := cfg.Validate(); err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	if cfg.AllowNonLoopback {
		logger.Warn("--allow-non-loopback is set: the user listener may be reached from outside the pod; users' tokens travel there over TLS, and only a NetworkPolicy keeps other clients away", "listen", cfg.Listen)
	}
	if _, err := portal.ParsePublicURL(cfg.PublicURL); err != nil {
		logger.Warn("writes are disabled: the portal does not know its public address; set --public-url or "+portal.PublicURLEnv+" (the install step sets it from the Route host); reads keep working", "error", err)
	}
	if cfg.AcceptBearer {
		logger.Warn("--accept-bearer is set: bearer tokens in the Authorization header are accepted as identities")
	}
	pools.WarnWithoutPools(logger, cfg.Pools)
	if err := run(cfg, logger); err != nil {
		logger.Error("portal failed", "error", err)
		os.Exit(1)
	}
}

// parseFlags reads the configuration from args into a configuration with
// the defaults.
func parseFlags(fs *flag.FlagSet, args []string) (portal.Config, error) {
	cfg := portal.DefaultConfig()
	fs.StringVar(&cfg.Listen, "listen", cfg.Listen, "Address of the user listener, which only the oauth-proxy should reach. Must be a loopback IP address unless --allow-non-loopback is set and --tls-cert-file and --tls-key-file are given.")
	fs.BoolVar(&cfg.AllowNonLoopback, "allow-non-loopback", false, "Allow a --listen address that is not loopback (requires --tls-cert-file and --tls-key-file). Users' tokens then travel beyond the pod: TLS to the portal and a NetworkPolicy that admits only the proxy keep them private, and the binding to --oauth-client makes a token replayed from another application useless. The token is verified with a TokenReview, so no header is trusted.")
	fs.StringVar(&cfg.TLSCertFile, "tls-cert-file", "", "PEM certificate of the user listener, which then serves TLS 1.2 or later; reloaded when the file changes. Requires --tls-key-file.")
	fs.StringVar(&cfg.TLSKeyFile, "tls-key-file", "", "PEM private key of --tls-cert-file.")
	fs.StringVar(&cfg.ProbeAddr, "health-probe-bind-address", cfg.ProbeAddr, "Address of the health probe listener (/healthz, /readyz only).")
	fs.StringVar(&cfg.MetricsAddr, "metrics-bind-address", cfg.MetricsAddr, "Address of the metrics listener (/metrics only); never the user listener. Must be a loopback IP address unless --metrics-tls-cert-file and --metrics-tls-key-file are given.")
	fs.StringVar(&cfg.MetricsTLSCertFile, "metrics-tls-cert-file", "", "PEM certificate of the metrics listener, which then serves TLS 1.2 or later (reloaded when the file changes) and requires a bearer token allowed to get the non-resource URL /metrics (TokenReview and SubjectAccessReview). Requires --metrics-tls-key-file. Without it the listener serves plain HTTP without authentication, on loopback only.")
	fs.StringVar(&cfg.MetricsTLSKeyFile, "metrics-tls-key-file", "", "PEM private key of --metrics-tls-cert-file.")
	fs.StringVar(&cfg.TokenHeader, "token-header", cfg.TokenHeader, "Header in which the proxy passes the user's access token (oauth-proxy --pass-access-token); a TokenReview turns it into the identity.")
	scopes := fs.String("required-token-scopes", auth.DefaultRequiredScopes, "Comma-separated scopes a scoped OpenShift token must carry, exactly (in any order); a token with other scopes is refused, an unscoped token is accepted.")
	alsoScopes := fs.String("also-accepted-token-scopes", "", "A second set of scopes, comma-separated, that a scoped OpenShift token may carry instead, exactly (in any order). The operator sets it, so that nobody is refused when the proxy starts or stops asking for the right to change pools. Empty: only --required-token-scopes.")
	fs.BoolVar(&cfg.AcceptBearer, "accept-bearer", false, "Also accept the token as \"Authorization: Bearer\" when the token header is absent.")
	fs.StringVar(&cfg.OAuthClient, "oauth-client", cfg.OAuthClient, "OAuth client whose tokens alone are accepted: the token's OAuthAccessToken object must name this client and the reviewed user (needs get on oauthaccesstokens). Empty disables the check, allowed only with --accept-bearer (tests).")
	fs.StringVar(&cfg.UserHeader, "user-header", cfg.UserHeader, "Header in which the proxy passes the user name. When present it must match the token's user; it is never the source of the identity. Empty: not compared.")
	fs.DurationVar(&cfg.IdentityCacheTTL, "identity-cache-ttl", cfg.IdentityCacheTTL, "How long a token's identity is reused (at most 5m).")
	fs.StringVar(&cfg.AdminClusterRole, "admin-cluster-role", cfg.AdminClusterRole, "ClusterRole that grants portal administration (verb "+auth.AdminVerb+" on "+auth.AdminResource+" in group "+auth.APIGroup+").")
	fs.DurationVar(&cfg.SARCacheTTL, "sar-cache-ttl", cfg.SARCacheTTL, "How long an access review's answer and a user's namespace list are reused (at most 5m).")
	fs.IntVar(&cfg.NamespaceConcurrency, "namespace-concurrency", cfg.NamespaceConcurrency, "Access reviews run at once when listing a user's namespaces.")
	fs.DurationVar(&cfg.RequestTimeout, "request-timeout", cfg.RequestTimeout, "Time limit of the API calls made for one request.")
	fs.DurationVar(&cfg.ExpiryGrace, "expiry-grace", cfg.ExpiryGrace, "The controller's --expiry-grace. Set it to the controller's value.")
	fs.DurationVar(&cfg.ReleaseStopDelay, "release-stop-delay", cfg.ReleaseStopDelay, "The controller's --release-stop-delay, so that the Release page says when the controller stops the pods that still use a released reservation. Set it to the controller's value.")
	pools := fs.String("pools", "", "Comma-separated DeviceClass names of the GPU pools to show, the same as the controller's --pools. Empty: there is no pool.")
	managedPools := fs.String("managed-pools", "", "Comma-separated <name>=<driver>/<model> of the pools, among --pools, that have a GPUPoolClass, the same as the controller's --managed-pools: their cards are those of the nodes accepted for the pool (needs get on gpupoolclasses). Empty: there is none yet, and administrators see the pages of the managed pools. Without it, this installation has no managed pools.")
	fs.StringVar(&cfg.ProductAttribute, "product-attribute", cfg.ProductAttribute, "Device attribute holding the product name, as the controller's --product-attribute.")
	fs.StringVar(&cfg.CardAttribute, "card-attribute", cfg.CardAttribute, "Device attribute identifying the parent card, as the controller's --card-attribute.")
	fs.StringVar(&cfg.TypeAttribute, "type-attribute", cfg.TypeAttribute, "Device attribute holding a device's type (gpu or mig), as the controller's --type-attribute. Empty: type.")
	fs.StringVar(&cfg.ParentAttribute, "parent-attribute", cfg.ParentAttribute, "Device attribute naming the card of a MIG device, as the controller's --parent-attribute. Empty: parentUUID.")
	fs.StringVar(&cfg.DriverVersionAttribute, "driver-version-attribute", cfg.DriverVersionAttribute, "Device attribute holding the driver version shown per pool, as the controller's --driver-version-attribute. Empty: driverVersion.")
	fs.StringVar(&cfg.CUDAVersionAttribute, "cuda-version-attribute", cfg.CUDAVersionAttribute, "Device attribute holding the CUDA version shown per pool, as the controller's --cuda-version-attribute. Empty: cudaDriverVersion.")
	policyParams := fs.String("policy-params", controller.DefaultPolicyParams, "Namespace/name of the policy parameter ConfigMap, read (never written) for the new-pools default and the Timed default and maximum of each service level. "+
		"Empty: not read. "+
		"If the portal may not read it, the page says so.")
	fs.StringVar(&cfg.PublicURL, "public-url", "", "External URL of the portal, its Route's (https://host[:port], no path). Writes are accepted only from this origin. Empty: the environment variable "+portal.PublicURLEnv+"; missing or invalid, writes are disabled (503) and reads keep working.")
	fs.StringVar(&cfg.DocsURL, "docs-url", "", "https URL where the same user guide is published, linked from the Help page (no user information). Empty: no link; the Help page shows the guide embedded in the portal (docs/user-guide.md).")
	err := fs.Parse(args)
	cfg.RequiredScopes = auth.ParseScopes(*scopes)
	cfg.AlsoAcceptedScopes = auth.ParseScopes(*alsoScopes)
	cfg.Pools = controller.ParsePools(*pools)
	fs.Visit(func(f *flag.Flag) { cfg.ManagedPoolsSet = cfg.ManagedPoolsSet || f.Name == "managed-pools" })
	if err == nil {
		// The portal makes no claim: it needs the names only.
		if cfg.ManagedPools, _, err = controller.ParseManagedPools(*managedPools); err != nil {
			err = fmt.Errorf("invalid value %q for flag -managed-pools: %w", *managedPools, err)
			fmt.Fprintln(fs.Output(), err)
			fs.Usage()
		}
	}
	if err == nil {
		cfg.PolicyParams, err = controller.ParsePolicyParams(*policyParams)
		if err != nil {
			// Shown as flag.Parse shows its own errors: this one would
			// otherwise exit silently.
			err = fmt.Errorf("invalid value %q for flag -policy-params: %w", *policyParams, err)
			fmt.Fprintln(fs.Output(), err)
			fs.Usage()
		}
	}
	return cfg, err
}

func run(cfg portal.Config, logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	restCfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("kubernetes config: %w", err)
	}
	scheme := runtime.NewScheme()
	// admissionregistration: the Namespaces page reads namespace-label-fence.
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, resourcev1.AddToScheme, admissionregistrationv1.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			return fmt.Errorf("scheme: %w", err)
		}
	}
	reader, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("kubernetes client: %w", err)
	}
	authz, err := authorizationv1client.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("authorization client: %w", err)
	}
	authn, err := authenticationv1client.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("authentication client: %w", err)
	}
	if err := portal.RegisterMetrics(prometheus.DefaultRegisterer); err != nil {
		return fmt.Errorf("metrics: %w", err)
	}

	authenticator := auth.NewAuthenticator(authn.TokenReviews(), auth.AuthenticatorOptions{
		TokenHeader:        cfg.TokenHeader,
		UserHeader:         cfg.UserHeader,
		AcceptBearer:       cfg.AcceptBearer,
		RequiredScopes:     cfg.RequiredScopes,
		AlsoAcceptedScopes: cfg.AlsoAcceptedScopes,
		CacheTTL:           cfg.IdentityCacheTTL,
		OAuthClient:        cfg.OAuthClient,
		Tokens:             reader,
		Timeout:            cfg.RequestTimeout,
	})
	checker := auth.NewChecker(authz.SubjectAccessReviews(), cfg.SARCacheTTL, cfg.RequestTimeout, nil)
	namespaces := portal.NewNamespaces(reader, checker, nil, cfg.NamespaceConcurrency, cfg.SARCacheTTL, cfg.RequestTimeout, nil)
	csrf, err := auth.NewCSRF()
	if err != nil {
		return fmt.Errorf("csrf key: %w", err)
	}
	srv, err := portal.NewServer(cfg, authenticator, checker, namespaces, csrf, portal.NewInventory(reader, cfg, logger, nil), reader, logger)
	if err != nil {
		return fmt.Errorf("pages: %w", err)
	}
	// The Namespaces page writes with the administrator's own token, through
	// a client that carries none of the ServiceAccount's credentials.
	srv.SetNamespacePatcher(portal.UserNamespacePatcher(restCfg))
	// So does the MIG switch of the Settings page (decision 35); the
	// cluster's version is read from /version with the portal's identity,
	// which needs no right.
	srv.SetInstallObjectClient(portal.UserInstallObjectClient(restCfg))
	srv.SetClusterVersion(portal.DiscoveryClusterVersion(restCfg))
	// And the node switch of Pools and cards (decision 91): the node label,
	// and the reads of a node's whole GPUs and of the pods that use them.
	srv.SetNodeClient(portal.UserNodeClient(restCfg))
	// And the managed pools: only an administrator may list or write them. The
	// reader is no cache: the check before a write and the look after it need
	// what the cluster has now.
	classes := portal.UserPoolClassLister(restCfg)
	srv.SetPoolClasses(classes,
		portal.NewPoolProposer(classes, portal.UserInstallObjectClient(restCfg), reader, portal.InventoryOptions(cfg)),
		portal.NewPoolClassWriter(portal.UserPoolClassClient(restCfg), reader, time.Now))

	var certs, metricsCerts *certwatcher.CertWatcher
	if cfg.TLSCertFile != "" {
		if certs, err = certwatcher.New(cfg.TLSCertFile, cfg.TLSKeyFile); err != nil {
			return fmt.Errorf("TLS certificate: %w", err)
		}
	}
	// The metrics listener: with its own certificate, TLS and a token
	// allowed to get /metrics on every request; without, plain and on
	// loopback (Validate).
	metricsHandler := portal.MetricsHandler(prometheus.DefaultGatherer)
	if cfg.MetricsTLSCertFile != "" {
		if metricsCerts, err = certwatcher.New(cfg.MetricsTLSCertFile, cfg.MetricsTLSKeyFile); err != nil {
			return fmt.Errorf("metrics TLS certificate: %w", err)
		}
		guard := metricsauth.New(authn.TokenReviews(), authz.SubjectAccessReviews(), metricsauth.Options{
			Timeout: cfg.RequestTimeout,
			Logger:  logger,
		})
		metricsHandler = portal.GuardedMetricsHandler(prometheus.DefaultGatherer, guard)
	}

	servers := []*http.Server{
		portal.NewHTTPServer(cfg.Listen, srv.Handler()),
		portal.NewHTTPServer(cfg.ProbeAddr, portal.ProbeHandler()),
		portal.NewHTTPServer(cfg.MetricsAddr, metricsHandler),
	}
	listeners := make([]net.Listener, 0, len(servers))
	for _, s := range servers {
		l, err := net.Listen("tcp", s.Addr) //nolint:noctx // the signal context must not abort the bind; Shutdown handles termination
		if err != nil {
			for _, open := range listeners {
				_ = open.Close()
			}
			return fmt.Errorf("listen %s: %w", s.Addr, err)
		}
		listeners = append(listeners, l)
	}
	// A certificate watcher that stops would leave its listener on the
	// loaded certificate until it expires; the portal exits instead, and the
	// restart loads the current one.
	watchErrs := make(chan error, 2)
	if cfg.TLSCertFile != "" {
		// The first listener is the user listener.
		listeners[0] = portal.TLSListener(listeners[0], portal.TLSConfig(certs.GetCertificate))
		go watchCertificate(ctx, "TLS", certs.Start, watchErrs)
	}
	if metricsCerts != nil {
		// The third listener is the metrics listener.
		listeners[2] = portal.TLSListener(listeners[2], portal.TLSConfig(metricsCerts.GetCertificate))
		go watchCertificate(ctx, "metrics TLS", metricsCerts.Start, watchErrs)
	}

	logger.Info("starting portal", "version", version.String(),
		"listen", cfg.Listen, "tls", cfg.TLSCertFile != "", "allowNonLoopback", cfg.AllowNonLoopback, "healthProbeBindAddress", cfg.ProbeAddr,
		"metricsBindAddress", cfg.MetricsAddr, "metricsTLS", cfg.MetricsTLSCertFile != "", "userHeader", cfg.UserHeader,
		"tokenHeader", cfg.TokenHeader, "requiredTokenScopes", cfg.RequiredScopes, "alsoAcceptedTokenScopes", cfg.AlsoAcceptedScopes, "acceptBearer", cfg.AcceptBearer, "oauthClient", cfg.OAuthClient, "identityCacheTTL", cfg.IdentityCacheTTL.String(), "adminClusterRole", cfg.AdminClusterRole, "sarCacheTTL", cfg.SARCacheTTL.String(),
		"namespaceConcurrency", cfg.NamespaceConcurrency, "requestTimeout", cfg.RequestTimeout.String(),
		"pools", cfg.Pools, "productAttribute", cfg.ProductAttribute, "cardAttribute", cfg.CardAttribute,
		"typeAttribute", cfg.TypeAttribute, "parentAttribute", cfg.ParentAttribute, "policyParams", cfg.PolicyParams.String(),
		"driverVersionAttribute", cfg.DriverVersionAttribute, "cudaVersionAttribute", cfg.CUDAVersionAttribute,
		"publicURL", cfg.PublicURL)

	// The fence gauge is read at start and every minute, not only when an
	// administrator opens the Namespaces page.
	go srv.WatchFence(ctx, time.Minute)

	errCh := make(chan error, len(servers))
	for i, s := range servers {
		go func() { errCh <- s.Serve(listeners[i]) }()
	}

	var serveErr error
	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			serveErr = fmt.Errorf("serve: %w", err)
		}
	case err := <-watchErrs:
		logger.Error("a certificate watcher failed; exiting so that the restart reloads the certificate", "error", err)
		serveErr = err
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	var errs []error
	for _, s := range servers {
		if err := s.Shutdown(shutdownCtx); err != nil {
			errs = append(errs, fmt.Errorf("shutdown %s: %w", s.Addr, err))
		}
	}
	return errors.Join(append([]error{serveErr}, errs...)...)
}

// watchCertificate runs start (a certwatcher's Start) until ctx ends. If it
// fails while ctx is still live, the certificate would no longer be
// reloaded: the error goes to errs, and run shuts the portal down.
func watchCertificate(ctx context.Context, name string, start func(context.Context) error, errs chan<- error) {
	if err := start(ctx); err != nil && ctx.Err() == nil {
		errs <- fmt.Errorf("watching the %s certificate: %w", name, err)
	}
}

// publicURL is the public URL to use: fromFlag (--public-url), else the
// value of the environment variable portal.PublicURLEnv read with getenv.
func publicURL(fromFlag string, getenv func(string) string) string {
	if v := strings.TrimSpace(fromFlag); v != "" {
		return v
	}
	return strings.TrimSpace(getenv(portal.PublicURLEnv))
}
