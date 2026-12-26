// Command attach is the helper of the OpenShift AI option: the admission
// webhook that adds a reservation's claim to a workbench or a model server
// (internal/attach). It is a program of its own, with a ServiceAccount that
// reads reservations and nothing else, so that the controller keeps no port
// open to the cluster and the helper none of the controller's rights.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/attach"
	"github.com/fwissem/opengpuaas/internal/metricsauth"
	"github.com/fwissem/opengpuaas/internal/version"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	err := run(ctx, os.Args[1:], os.Stderr, ctrl.GetConfig)
	stop()
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "attach:", err)
		os.Exit(1)
	}
}

// drain leaves the cluster time to stop sending requests to a pod that ends;
// with the requests' own end it fits helper.yaml's grace period.
const drain = 5 * time.Second

// run serves until ctx ends.
func run(ctx context.Context, args []string, logs io.Writer, config func() (*rest.Config, error)) error {
	flags := flag.NewFlagSet("attach", flag.ContinueOnError)
	flags.SetOutput(logs)
	webhookAddr := flags.String("webhook-bind-address", ":8443", "address of the admission webhook, HTTPS")
	metricsAddr := flags.String("metrics-bind-address", ":8444", "address of /metrics, HTTPS, for a bearer token allowed to get /metrics")
	probeAddr := flags.String("health-probe-bind-address", ":8081", "address of /healthz and /readyz")
	certDir := flags.String("cert-dir", "", "directory of tls.crt and tls.key, read again when they change (required)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *certDir == "" || flags.NArg() > 0 {
		return fmt.Errorf("want --cert-dir and no argument, got %q", flags.Args())
	}
	log := slog.New(slog.NewJSONHandler(logs, nil))

	cfg, err := config()
	if err != nil {
		return fmt.Errorf("client configuration: %w", err)
	}
	reader, err := newReader(cfg)
	if err != nil {
		return fmt.Errorf("client: %w", err)
	}
	guard, err := metricsauth.NewForConfig(cfg, nil, metricsauth.Options{Logger: log, Timeout: 5 * time.Second})
	if err != nil {
		return fmt.Errorf("metrics: %w", err)
	}
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	log.Info("starting the OpenShift AI helper", "version", version.String())
	return attach.Serve(ctx, attach.Options{
		WebhookAddr: *webhookAddr, MetricsAddr: *metricsAddr, ProbeAddr: *probeAddr, CertDir: *certDir,
		Webhook: attach.NewHandler(attach.FromCluster(reader, attach.ReadTimeout), log, registry),
		Metrics: guard.Wrap(promhttp.HandlerFor(registry, promhttp.HandlerOpts{})),
		Log:     log,
		Drain:   drain,
	})
}

// newReader returns an uncached client that knows GPUReservation alone: with
// its mapping given, no request waits for the API server's discovery. It has
// no rate of its own: a request that waited for its turn there would hold a
// slot of every team's, and the handler already bounds what runs at once.
func newReader(cfg *rest.Config) (client.Reader, error) {
	cfg = rest.CopyConfig(cfg)
	cfg.QPS = -1
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{v1alpha1.GroupVersion})
	mapper.Add(v1alpha1.GroupVersion.WithKind("GPUReservation"), meta.RESTScopeNamespace)
	return client.New(cfg, client.Options{Scheme: scheme, Mapper: mapper})
}
