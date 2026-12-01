package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/fwissem/dra-gpu-portal/internal/metricsauth"
)

const (
	readerToken = "sha256~reader"
	nobodyToken = "sha256~nobody"
	readerUser  = "system:serviceaccount:openshift-monitoring:prometheus-k8s"
)

type fakeTokens struct{}

func (fakeTokens) Create(_ context.Context, tr *authenticationv1.TokenReview, _ metav1.CreateOptions) (*authenticationv1.TokenReview, error) {
	out := tr.DeepCopy()
	switch tr.Spec.Token {
	case readerToken:
		out.Status = authenticationv1.TokenReviewStatus{Authenticated: true, User: authenticationv1.UserInfo{Username: readerUser}}
	case nobodyToken:
		out.Status = authenticationv1.TokenReviewStatus{Authenticated: true, User: authenticationv1.UserInfo{Username: "system:serviceaccount:my-namespace:default"}}
	}
	return out, nil
}

type fakeSARs struct{}

func (fakeSARs) Create(_ context.Context, sar *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	out := sar.DeepCopy()
	nr := sar.Spec.NonResourceAttributes
	out.Status.Allowed = sar.Spec.User == readerUser && nr != nil && nr.Path == "/metrics" && nr.Verb == "get"
	return out, nil
}

func fakeFilter(*rest.Config, *http.Client) (metricsserver.Filter, error) {
	g := metricsauth.New(fakeTokens{}, fakeSARs{}, metricsauth.Options{Logger: slog.New(slog.DiscardHandler)})
	return func(_ logr.Logger, h http.Handler) (http.Handler, error) { return g.Wrap(h), nil }, nil
}

// writeCertPair writes a self-signed certificate for 127.0.0.1 as tls.crt
// and tls.key in dir and returns the certificate's pool.
func writeCertPair(t *testing.T, dir string) *x509.CertPool {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "controller-metrics-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.key"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return pool
}

func TestMetricsOptions(t *testing.T) {
	certs := t.TempDir()
	writeCertPair(t, certs)
	for _, tc := range []struct {
		name    string
		addr    string
		secure  bool
		certDir string
		wantErr string
		https   bool
	}{
		{name: "off", addr: "0", secure: true},
		{name: "secure, deployment", addr: ":8443", secure: true, certDir: certs, https: true},
		{name: "secure, self-signed", addr: ":8443", secure: true, https: true},
		{name: "secure, missing pair", addr: ":8443", secure: true, certDir: t.TempDir(), wantErr: "--metrics-cert-dir"},
		{name: "plain on loopback", addr: "127.0.0.1:8080", secure: false},
		{name: "plain on IPv6 loopback", addr: "[::1]:8080", secure: false},
		{name: "plain on every interface", addr: ":8080", secure: false, wantErr: "loopback"},
		{name: "plain on a pod address", addr: "10.0.0.1:8080", secure: false, wantErr: "loopback"},
		{name: "plain on localhost name", addr: "localhost:8080", secure: false, wantErr: "loopback"},
		{name: "bad address", addr: "8443", secure: true, wantErr: "--metrics-bind-address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, err := metricsOptions(tc.addr, tc.secure, tc.certDir, fakeFilter)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %v, want one mentioning %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if o.BindAddress != tc.addr || o.SecureServing != tc.https || (o.FilterProvider != nil) != tc.https {
				t.Errorf("options %+v: want bind %s, secure and filtered %v", o, tc.addr, tc.https)
			}
			if o.CertDir != tc.certDir {
				t.Errorf("cert dir %q, want %q", o.CertDir, tc.certDir)
			}
		})
	}
	if _, err := metricsOptions(":8443", true, "", nil); err == nil {
		t.Error("secure metrics without a filter accepted")
	}
}

// freeAddr returns a loopback address with a free port.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// TestSecureMetricsServer runs the manager's metrics server as the
// Deployment configures it: plain HTTP is refused, no token is 401, a token
// without the right is 403, the reader's token is 200 with the metrics.
func TestSecureMetricsServer(t *testing.T) {
	dir := t.TempDir()
	pool := writeCertPair(t, dir)
	addr := freeAddr(t)
	o, err := metricsOptions(addr, true, dir, fakeFilter)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := metricsserver.NewServer(o, &rest.Config{Host: "https://api.invalid"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("metrics server stopped with %v", err)
		}
	})

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}}
	get := func(url, token string) (int, string, error) {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			return 0, "", err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b), nil
	}
	url := "https://" + addr + "/metrics"
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, _, err := get(url, ""); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("metrics server not up: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	for _, tc := range []struct {
		name, token string
		want        int
	}{
		{"no token", "", http.StatusUnauthorized},
		{"unknown token", "sha256~unknown", http.StatusUnauthorized},
		{"token without the right", nobodyToken, http.StatusForbidden},
		{"reader", readerToken, http.StatusOK},
	} {
		code, body, err := get(url, tc.token)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, code, tc.want)
		}
		if has := strings.Contains(body, "go_goroutines"); has != (tc.want == http.StatusOK) {
			t.Errorf("%s: metrics in the body %v, want %v", tc.name, has, tc.want == http.StatusOK)
		}
	}

	// Plain HTTP to the TLS port gets no metrics.
	code, body, err := get("http://"+addr+"/metrics", readerToken)
	if err == nil && (code != http.StatusBadRequest || strings.Contains(body, "go_goroutines")) {
		t.Errorf("plain HTTP: status %d (want 400, the TLS server's answer to plain HTTP), body %q", code, body)
	}

	// Only HTTP/1.1 is offered.
	conn, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: pool, NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS12})
	if err == nil {
		if p := conn.ConnectionState().NegotiatedProtocol; p == "h2" {
			t.Error("the metrics port negotiated HTTP/2")
		}
		_ = conn.Close()
	}
	// TLS 1.1 is refused.
	if conn, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: pool, MaxVersion: tls.VersionTLS11}); err == nil { //nolint:gosec // the test checks the refusal
		_ = conn.Close()
		t.Error("the metrics port accepted TLS 1.1")
	}
}
