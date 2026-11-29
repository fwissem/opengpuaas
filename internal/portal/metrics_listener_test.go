package portal

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"

	"github.com/fwissem/dra-gpu-portal/internal/metricsauth"
)

// metricsSAR allows only root to get the non-resource URL /metrics.
type metricsSAR struct{}

func (metricsSAR) Create(_ context.Context, sar *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	out := sar.DeepCopy()
	nr := sar.Spec.NonResourceAttributes
	out.Status.Allowed = sar.Spec.ResourceAttributes == nil && nr != nil && nr.Path == routeMetrics && nr.Verb == "get" && sar.Spec.User == "root"
	return out, nil
}

// TestSecureMetricsListener runs the metrics listener as cmd/portal does
// with --metrics-tls-cert-file: TLS with the certificate, and a bearer token
// allowed to get /metrics on every request.
func TestSecureMetricsListener(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	writeCert(t, certPath, keyPath, 7)
	pemBytes, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(pemBytes)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)

	cw, err := certwatcher.New(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	reg := prometheus.NewRegistry()
	c := prometheus.NewCounter(prometheus.CounterOpts{Name: "portal_test_total", Help: "test"})
	reg.MustRegister(c)
	guard := metricsauth.New(&fakeTokens{}, metricsSAR{}, metricsauth.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewHTTPServer(l.Addr().String(), GuardedMetricsHandler(reg, guard))
	go func() { _ = srv.Serve(TLSListener(l, TLSConfig(cw.GetCertificate))) }()
	t.Cleanup(func() { _ = srv.Close() })
	addr := l.Addr().String()

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}}
	get := func(method, url, token string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, url, err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	base := "https://" + addr
	for _, tc := range []struct {
		name, method, path, token string
		want                      int
	}{
		{"no token", http.MethodGet, routeMetrics, "", http.StatusUnauthorized},
		{"unknown token", http.MethodGet, routeMetrics, "sha256~unknown", http.StatusUnauthorized},
		{"token without the right", http.MethodGet, routeMetrics, tokenMallory, http.StatusForbidden},
		{"reader", http.MethodGet, routeMetrics, tokenRoot, http.StatusOK},
		{"reader, POST", http.MethodPost, routeMetrics, tokenRoot, http.StatusForbidden},
		// Another path is a different non-resource URL: not granted.
		{"reader, other path", http.MethodGet, "/healthz", tokenRoot, http.StatusForbidden},
		{"no token, other path", http.MethodGet, "/", "", http.StatusUnauthorized},
	} {
		code, body := get(tc.method, base+tc.path, tc.token)
		if code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, code, tc.want)
		}
		if has := strings.Contains(body, "portal_test_total"); has != (tc.want == http.StatusOK) {
			t.Errorf("%s: metrics in the body %v, want %v", tc.name, has, tc.want == http.StatusOK)
		}
	}

	// Plain HTTP to the TLS port: Go's TLS server answers 400, never the
	// metrics.
	plain := &http.Client{Timeout: 5 * time.Second}
	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+routeMetrics, nil)
	req.Header.Set("Authorization", "Bearer "+tokenRoot)
	if res, err := plain.Do(req); err == nil {
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusBadRequest || strings.Contains(string(b), "portal_test_total") {
			t.Errorf("plain HTTP: status %d, body %q; want 400 without metrics", res.StatusCode, b)
		}
	}

	// Only HTTP/1.1 is offered: a client asking for HTTP/2 alone gets no
	// protocol, one offering both gets HTTP/1.1.
	for _, offer := range [][]string{{"h2"}, {"h2", "http/1.1"}} {
		conn, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: pool, NextProtos: offer, MinVersion: tls.VersionTLS12})
		if err != nil {
			continue
		}
		if p := conn.ConnectionState().NegotiatedProtocol; p == "h2" || (len(offer) == 2 && p != "http/1.1") {
			t.Errorf("offering %v: negotiated %q, want HTTP/1.1 only", offer, p)
		}
		_ = conn.Close()
	}
	// TLS 1.1 is refused.
	if conn, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: pool, MaxVersion: tls.VersionTLS11}); err == nil { //nolint:gosec // the test checks the refusal
		_ = conn.Close()
		t.Error("the metrics port accepted TLS 1.1")
	}
}
