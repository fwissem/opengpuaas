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
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	authenticationv1client "k8s.io/client-go/kubernetes/typed/authentication/v1"
	authorizationv1client "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
	"github.com/fwissem/dra-gpu-portal/internal/auth"
	"github.com/fwissem/dra-gpu-portal/internal/controller"
	"github.com/fwissem/dra-gpu-portal/internal/portal"
	"github.com/fwissem/dra-gpu-portal/internal/version"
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

	if cfg.Namespace == "" {
		cfg.Namespace = ownNamespace()
	}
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
	fs.StringVar(&cfg.MetricsAddr, "metrics-bind-address", cfg.MetricsAddr, "Address of the metrics listener (/metrics only); never the user listener.")
	fs.StringVar(&cfg.OptInLabel, "opt-in-label", cfg.OptInLabel, `Namespace label that must be "true" for a namespace to be offered.`)
	fs.StringVar(&cfg.TokenHeader, "token-header", cfg.TokenHeader, "Header in which the proxy passes the user's access token (oauth-proxy --pass-access-token); a TokenReview turns it into the identity.")
	scopes := fs.String("required-token-scopes", auth.DefaultRequiredScopes, "Comma-separated scopes a scoped OpenShift token must carry, exactly (in any order); a token with other scopes is refused, an unscoped token is accepted.")
	fs.BoolVar(&cfg.AcceptBearer, "accept-bearer", false, "Also accept the token as \"Authorization: Bearer\" when the token header is absent.")
	fs.StringVar(&cfg.OAuthClient, "oauth-client", cfg.OAuthClient, "OAuth client whose tokens alone are accepted: the token's OAuthAccessToken object must name this client and the reviewed user (needs get on oauthaccesstokens). Empty disables the check, allowed only with --accept-bearer (tests).")
	fs.StringVar(&cfg.UserHeader, "user-header", cfg.UserHeader, "Header in which the proxy passes the user name. When present it must match the token's user; it is never the source of the identity. Empty: not compared.")
	fs.DurationVar(&cfg.IdentityCacheTTL, "identity-cache-ttl", cfg.IdentityCacheTTL, "How long a token's identity is reused (at most 5m).")
	fs.StringVar(&cfg.AdminClusterRole, "admin-cluster-role", cfg.AdminClusterRole, "ClusterRole that grants portal administration (verb "+auth.AdminVerb+" on "+auth.AdminResource+" in group "+auth.APIGroup+").")
	fs.DurationVar(&cfg.SARCacheTTL, "sar-cache-ttl", cfg.SARCacheTTL, "How long an access review's answer and a user's namespace list are reused (at most 5m).")
	fs.IntVar(&cfg.NamespaceConcurrency, "namespace-concurrency", cfg.NamespaceConcurrency, "Access reviews run at once when listing a user's namespaces.")
	fs.DurationVar(&cfg.RequestTimeout, "request-timeout", cfg.RequestTimeout, "Time limit of the API calls made for one request.")
	pools := fs.String("pools", "", "Comma-separated DeviceClass names of the GPU pools to show, the same as the controller's --pools. Required.")
	fs.StringVar(&cfg.ProductAttribute, "product-attribute", cfg.ProductAttribute, "Device attribute holding the product name, as the controller's --product-attribute.")
	fs.StringVar(&cfg.CardAttribute, "card-attribute", cfg.CardAttribute, "Device attribute identifying the parent card, as the controller's --card-attribute.")
	policyParams := fs.String("policy-params", controller.DefaultPolicyParams, "Namespace/name of the policy parameter ConfigMap, read (never written) for the cards reserved for whole-card use (fullCardOnly.<pool> keys). Empty: not read. If the portal may not read it, the page says so.")
	fs.DurationVar(&cfg.DefaultDuration, "default-duration", cfg.DefaultDuration, "Duration the Assign form proposes (capped at the namespace's maximum).")
	fs.StringVar(&cfg.Namespace, "namespace", "", "The portal's own namespace, where the quota fence check makes its dry run. Empty: read from the mounted ServiceAccount; when unknown, the Admin view's quota writes stay disabled.")
	fs.StringVar(&cfg.PublicURL, "public-url", "", "External URL of the portal, its Route's (https://host[:port], no path). Writes are accepted only from this origin. Empty: the environment variable "+portal.PublicURLEnv+"; missing or invalid, writes are disabled (503) and reads keep working.")
	fs.StringVar(&cfg.OAuthLogoutURL, "oauth-logout-url", "", "Logout endpoint of the OpenShift OAuth server (https://<OAuth server host>/logout). The sign-out page posts to it from the browser, so that the OAuth server's login session ends with the portal's and the proxy's. Empty: discovered at start from the API server's OAuth metadata (the issuer); when that fails, sign-out ends the portal's and the proxy's sessions only.")
	fs.DurationVar(&cfg.MaxDuration, "max-duration", cfg.MaxDuration, "Longest duration the portal asks for: the controller's --max-duration. A shorter maximum of the namespace (annotation gaas.dra-gpu-portal.io/max-duration, else maxDuration of the policy parameters) applies instead.")
	err := fs.Parse(args)
	cfg.RequiredScopes = auth.ParseScopes(*scopes)
	cfg.Pools = controller.ParsePools(*pools)
	if err == nil {
		cfg.PolicyParams, err = controller.ParsePolicyParams(*policyParams)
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
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, resourcev1.AddToScheme, v1alpha1.AddToScheme} {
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
		TokenHeader:    cfg.TokenHeader,
		UserHeader:     cfg.UserHeader,
		AcceptBearer:   cfg.AcceptBearer,
		RequiredScopes: cfg.RequiredScopes,
		CacheTTL:       cfg.IdentityCacheTTL,
		OAuthClient:    cfg.OAuthClient,
		Tokens:         reader,
		Timeout:        cfg.RequestTimeout,
	})
	checker := auth.NewChecker(authz.SubjectAccessReviews(), cfg.SARCacheTTL, cfg.RequestTimeout, nil)
	namespaces := portal.NewNamespaces(reader, checker, cfg.OptInLabel, cfg.NamespaceConcurrency, cfg.SARCacheTTL, cfg.RequestTimeout, nil)
	csrf, err := auth.NewCSRF()
	if err != nil {
		return fmt.Errorf("csrf key: %w", err)
	}
	srv, err := portal.NewServer(cfg, authenticator, checker, namespaces, csrf, portal.NewInventory(reader, cfg, logger, nil), reader, logger)
	if err != nil {
		return fmt.Errorf("pages: %w", err)
	}
	// The quota fence check, at once and every 10 minutes.
	go srv.RunQuotaFence(ctx)
	// The OAuth server's logout URL, unless given: looked for until found.
	if cfg.OAuthLogoutURL == "" {
		get, err := oauthMetadataGetter(restCfg, cfg.RequestTimeout)
		if err != nil {
			return fmt.Errorf("discovery client: %w", err)
		}
		go findOAuthLogout(ctx, oauthLogoutRetry, get, srv.SetOAuthLogoutURL, logger)
	}

	var certs *certwatcher.CertWatcher
	if cfg.TLSCertFile != "" {
		if certs, err = certwatcher.New(cfg.TLSCertFile, cfg.TLSKeyFile); err != nil {
			return fmt.Errorf("TLS certificate: %w", err)
		}
	}

	servers := []*http.Server{
		portal.NewHTTPServer(cfg.Listen, srv.Handler()),
		portal.NewHTTPServer(cfg.ProbeAddr, portal.ProbeHandler()),
		portal.NewHTTPServer(cfg.MetricsAddr, portal.MetricsHandler(prometheus.DefaultGatherer)),
	}
	listeners := make([]net.Listener, 0, len(servers))
	for _, s := range servers {
		l, err := net.Listen("tcp", s.Addr)
		if err != nil {
			for _, open := range listeners {
				_ = open.Close()
			}
			return fmt.Errorf("listen %s: %w", s.Addr, err)
		}
		listeners = append(listeners, l)
	}
	if cfg.TLSCertFile != "" {
		// The first listener is the user listener.
		listeners[0] = portal.TLSListener(listeners[0], portal.TLSConfig(certs.GetCertificate))
		go func() {
			if err := certs.Start(ctx); err != nil {
				logger.Error("watching the TLS certificate failed; the loaded certificate stays in use", "error", err)
			}
		}()
	}

	logger.Info("starting portal", "version", version.String(),
		"listen", cfg.Listen, "tls", cfg.TLSCertFile != "", "allowNonLoopback", cfg.AllowNonLoopback, "healthProbeBindAddress", cfg.ProbeAddr,
		"metricsBindAddress", cfg.MetricsAddr, "optInLabel", cfg.OptInLabel, "userHeader", cfg.UserHeader,
		"tokenHeader", cfg.TokenHeader, "requiredTokenScopes", cfg.RequiredScopes, "acceptBearer", cfg.AcceptBearer, "oauthClient", cfg.OAuthClient, "identityCacheTTL", cfg.IdentityCacheTTL.String(), "adminClusterRole", cfg.AdminClusterRole, "sarCacheTTL", cfg.SARCacheTTL.String(),
		"namespaceConcurrency", cfg.NamespaceConcurrency, "requestTimeout", cfg.RequestTimeout.String(),
		"pools", cfg.Pools, "productAttribute", cfg.ProductAttribute, "cardAttribute", cfg.CardAttribute, "policyParams", cfg.PolicyParams.String(),
		"defaultDuration", cfg.DefaultDuration.String(), "maxDuration", cfg.MaxDuration.String(), "publicURL", cfg.PublicURL, "oauthLogoutURL", cfg.OAuthLogoutURL)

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

// serviceAccountNamespace is where Kubernetes mounts the pod's namespace.
const serviceAccountNamespace = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// ownNamespace returns the pod's namespace from the mounted ServiceAccount,
// or "" when it is not mounted (outside a cluster).
func ownNamespace() string {
	b, err := os.ReadFile(serviceAccountNamespace)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// publicURL is the public URL to use: fromFlag (--public-url), else the
// value of the environment variable portal.PublicURLEnv read with getenv.
func publicURL(fromFlag string, getenv func(string) string) string {
	if v := strings.TrimSpace(fromFlag); v != "" {
		return v
	}
	return strings.TrimSpace(getenv(portal.PublicURLEnv))
}

// oauthLogoutRetry is how often the OAuth server's logout URL is looked for
// again while it is unknown.
const oauthLogoutRetry = 5 * time.Minute

// oauthMetadataGetter returns a function that reads the OAuth metadata the
// API server publishes (readable by any authenticated user), each read
// bounded by timeout.
func oauthMetadataGetter(restCfg *rest.Config, timeout time.Duration) (func(context.Context) ([]byte, error), error) {
	dc, err := discovery.NewDiscoveryClientForConfig(restCfg)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return dc.RESTClient().Get().AbsPath(portal.OAuthMetadataPath).DoRaw(ctx)
	}, nil
}

// oauthLogoutFrom reads the OAuth metadata with get and returns the logout
// URL it gives.
func oauthLogoutFrom(ctx context.Context, get func(context.Context) ([]byte, error)) (string, error) {
	raw, err := get(ctx)
	if err != nil {
		return "", err
	}
	u, err := portal.OAuthLogoutFromMetadata(raw)
	if err != nil {
		return "", err
	}
	if _, _, err := portal.ParseOAuthLogoutURL(u); err != nil {
		return "", err
	}
	return u, nil
}

// findOAuthLogout looks for the OAuth server's logout URL now and then every
// interval until it is found or ctx ends, and gives it to set. It logs the
// first failure and the success, once each, not every retry. Until then the
// sign-out page warns that the OpenShift login may sign the user back in.
func findOAuthLogout(ctx context.Context, interval time.Duration, get func(context.Context) ([]byte, error), set func(string) error, logger *slog.Logger) {
	logged := false
	for {
		u, err := oauthLogoutFrom(ctx, get)
		if err == nil {
			err = set(u)
		}
		if err == nil {
			logger.Info("sign-out ends the OAuth server's login session", "oauthLogoutURL", u)
			return
		}
		if !logged {
			logged = true
			logger.Warn("sign-out does not end the OAuth server's login session yet: its logout URL is unknown; retrying every "+interval.String()+", or set --oauth-logout-url", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
