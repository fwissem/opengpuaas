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
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	authorizationv1client "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/internal/auth"
	"github.com/fwissem/dra-gpu-portal/internal/portal"
	"github.com/fwissem/dra-gpu-portal/internal/version"
)

const shutdownTimeout = 10 * time.Second

func main() {
	cfg, err := parseFlags(flag.CommandLine, os.Args[1:])
	if err != nil {
		os.Exit(2)
	}

	handler := slog.NewJSONHandler(os.Stderr, nil)
	logger := slog.New(handler)
	// client-go logs through klog; send it to the same handler so every line
	// stays JSON.
	klog.SetLogger(logr.FromSlogHandler(handler))

	if err := cfg.Validate(); err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(1)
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
	fs.StringVar(&cfg.Listen, "listen", cfg.Listen, "Address of the user listener, which only the oauth-proxy sidecar should reach. Must be a loopback IP address unless --allow-non-loopback is set.")
	fs.BoolVar(&cfg.AllowNonLoopback, "allow-non-loopback", false, "Allow a --listen address that is not loopback. The identity headers are then trusted from anyone who can reach it.")
	fs.StringVar(&cfg.ProbeAddr, "health-probe-bind-address", cfg.ProbeAddr, "Address of the health probe listener (/healthz, /readyz only).")
	fs.StringVar(&cfg.MetricsAddr, "metrics-bind-address", cfg.MetricsAddr, "Address of the metrics listener (/metrics only); never the user listener.")
	fs.StringVar(&cfg.OptInLabel, "opt-in-label", cfg.OptInLabel, `Namespace label that must be "true" for a namespace to be offered.`)
	fs.StringVar(&cfg.UserHeader, "user-header", cfg.UserHeader, "Header in which the proxy passes the user name.")
	fs.StringVar(&cfg.GroupsHeader, "groups-header", cfg.GroupsHeader, "Header in which the proxy passes the user's groups, comma-separated.")
	fs.StringVar(&cfg.AdminClusterRole, "admin-cluster-role", cfg.AdminClusterRole, "ClusterRole that grants portal administration (get on "+auth.AdminResource+" in group "+auth.APIGroup+").")
	fs.DurationVar(&cfg.SARCacheTTL, "sar-cache-ttl", cfg.SARCacheTTL, "How long an access review's answer and a user's namespace list are reused.")
	fs.IntVar(&cfg.NamespaceConcurrency, "namespace-concurrency", cfg.NamespaceConcurrency, "Access reviews run at once when listing a user's namespaces.")
	fs.DurationVar(&cfg.RequestTimeout, "request-timeout", cfg.RequestTimeout, "Time limit of the API calls made for one request.")
	err := fs.Parse(args)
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
	if err := corev1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("scheme: %w", err)
	}
	reader, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("kubernetes client: %w", err)
	}
	authz, err := authorizationv1client.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("authorization client: %w", err)
	}
	if err := portal.RegisterMetrics(prometheus.DefaultRegisterer); err != nil {
		return fmt.Errorf("metrics: %w", err)
	}

	checker := auth.NewChecker(authz.SubjectAccessReviews(), cfg.SARCacheTTL, nil)
	namespaces := portal.NewNamespaces(reader, checker, cfg.OptInLabel, cfg.NamespaceConcurrency, cfg.SARCacheTTL, nil)
	srv := portal.NewServer(cfg, checker, namespaces, logger)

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

	logger.Info("starting portal", "version", version.String(),
		"listen", cfg.Listen, "allowNonLoopback", cfg.AllowNonLoopback, "healthProbeBindAddress", cfg.ProbeAddr,
		"metricsBindAddress", cfg.MetricsAddr, "optInLabel", cfg.OptInLabel, "userHeader", cfg.UserHeader,
		"groupsHeader", cfg.GroupsHeader, "adminClusterRole", cfg.AdminClusterRole, "sarCacheTTL", cfg.SARCacheTTL.String(),
		"namespaceConcurrency", cfg.NamespaceConcurrency, "requestTimeout", cfg.RequestTimeout.String())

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
