package main

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"

	"k8s.io/client-go/rest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// filterProvider builds the filter in front of the metrics handler from the
// manager's REST configuration (metricsauth.FilterProvider in main).
type filterProvider = func(*rest.Config, *http.Client) (metricsserver.Filter, error)

// metricsOptions returns the options of the manager's metrics server.
//
// Secure (the default): HTTPS, TLS 1.2 or later, HTTP/1.1 only, and every
// request authenticated and authorized by filter (a TokenReview of the
// bearer token and a SubjectAccessReview for get on /metrics). The
// certificate pair is tls.crt and tls.key in certDir, reloaded when it
// changes; certDir must hold both, so a missing Secret mount stops the
// controller instead of falling back to a certificate no scraper trusts.
// An empty certDir uses a self-signed certificate (local runs).
//
// Not secure: plain HTTP without authentication, allowed only on a
// loopback address, for local use. "0" turns the metrics server off.
func metricsOptions(addr string, secure bool, certDir string, filter filterProvider) (metricsserver.Options, error) {
	o := metricsserver.Options{BindAddress: addr}
	if addr == "0" {
		return o, nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return o, fmt.Errorf("--metrics-bind-address %q: %w", addr, err)
	}
	if !secure {
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			return o, fmt.Errorf("--metrics-secure=false serves /metrics over plain HTTP without authentication, so --metrics-bind-address must be a loopback IP address (such as 127.0.0.1:8080), got %q", addr)
		}
		return o, nil
	}
	if filter == nil {
		return o, fmt.Errorf("secure metrics need an authentication filter")
	}
	o.SecureServing = true
	o.FilterProvider = filter
	o.TLSOpts = []func(*tls.Config){func(c *tls.Config) {
		c.MinVersion = tls.VersionTLS12
		// No HTTP/2 on the metrics port: Prometheus speaks HTTP/1.1, and
		// this keeps the HTTP/2 stream-reset class of attacks away.
		c.NextProtos = []string{"http/1.1"}
	}}
	if certDir != "" {
		for _, name := range []string{"tls.crt", "tls.key"} {
			if _, err := os.Stat(filepath.Join(certDir, name)); err != nil {
				return o, fmt.Errorf("--metrics-cert-dir: %w", err)
			}
		}
		o.CertDir = certDir
		o.CertName = "tls.crt"
		o.KeyName = "tls.key"
	}
	return o, nil
}
