package attach

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
)

// shutdownTimeout is how long the requests being answered may take once the
// program is told to stop; the webhook's own timeout is 3 s.
const shutdownTimeout = 5 * time.Second

// Options configures Serve.
type Options struct {
	// WebhookAddr and MetricsAddr are served over TLS, each its own path
	// only; ProbeAddr is plain HTTP for the kubelet.
	WebhookAddr, MetricsAddr, ProbeAddr string
	// CertDir holds tls.crt and tls.key, read again when they change.
	CertDir          string
	Webhook, Metrics http.Handler
	Log              *slog.Logger
	// Drain is how long the ports stay open once ctx has ended: the cluster
	// still sends requests to a pod that stops until every node knows.
	Drain time.Duration

	// For the tests: how often the certificate is read again (10 s when 0),
	// and the addresses once every port is open.
	certInterval time.Duration
	listening    func([]string)
}

// Serve runs the webhook, the metrics and the probes until ctx ends.
func Serve(ctx context.Context, o Options) error {
	certs, err := certwatcher.New(filepath.Join(o.CertDir, "tls.crt"), filepath.Join(o.CertDir, "tls.key"))
	if err != nil {
		return fmt.Errorf("serving certificate: %w", err)
	}
	if o.certInterval > 0 {
		certs = certs.WithWatchInterval(o.certInterval)
	}

	ok := func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") }
	webhook, metrics, probes := http.NewServeMux(), http.NewServeMux(), http.NewServeMux()
	webhook.Handle(Path, o.Webhook)
	metrics.Handle("/metrics", o.Metrics)
	probes.HandleFunc("/healthz", ok)
	probes.HandleFunc("/readyz", ok)

	servers := []*http.Server{newServer(o.WebhookAddr, webhook, o.Log), newServer(o.MetricsAddr, metrics, o.Log), newServer(o.ProbeAddr, probes, o.Log)}
	listeners := make([]net.Listener, 0, len(servers))
	addrs := make([]string, 0, len(servers))
	for i, s := range servers {
		l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.Addr)
		if err != nil {
			for _, open := range listeners {
				_ = open.Close()
			}
			return fmt.Errorf("listen %s: %w", s.Addr, err)
		}
		addrs = append(addrs, l.Addr().String())
		if i < 2 {
			l = tls.NewListener(l, &tls.Config{
				MinVersion: tls.VersionTLS12, GetCertificate: certs.GetCertificate,
				// HTTP/1.1 only, as the metrics port of the controller.
				NextProtos: []string{"http/1.1"},
			})
		}
		listeners = append(listeners, l)
	}

	// A watcher that stops would leave the ports on a certificate that runs
	// out: the program ends instead, and the restart loads the current one.
	watchCtx, stopWatch := context.WithCancel(context.WithoutCancel(ctx))
	defer stopWatch()
	ended := make(chan error, len(servers)+1)
	go func() {
		if err := certs.Start(watchCtx); watchCtx.Err() == nil {
			ended <- fmt.Errorf("the certificate watcher stopped: %w", err)
		}
	}()
	for i, s := range servers {
		go func() {
			if err := s.Serve(listeners[i]); !errors.Is(err, http.ErrServerClosed) {
				ended <- fmt.Errorf("serve %s: %w", s.Addr, err)
			}
		}()
	}
	if o.listening != nil {
		o.listening(addrs)
	}
	o.Log.Info("serving", "webhook", addrs[0], "metrics", addrs[1], "probes", addrs[2])

	var errs []error
	select {
	case err := <-ended:
		errs = append(errs, err)
	case <-ctx.Done():
		select {
		case err := <-ended:
			errs = append(errs, err)
		case <-time.After(o.Drain):
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	for _, s := range servers {
		if err := s.Shutdown(shutdownCtx); err != nil {
			errs = append(errs, fmt.Errorf("shutdown %s: %w", s.Addr, err))
		}
	}
	return errors.Join(errs...)
}

// newServer bounds every phase of a request: the webhook's port is open to
// the whole host network.
func newServer(addr string, h http.Handler, log *slog.Logger) *http.Server {
	return &http.Server{
		Addr: addr, Handler: h,
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       3 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
}
