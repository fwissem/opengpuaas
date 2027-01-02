package attach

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
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeCertificate writes a certificate for localhost with the serial number,
// as the service CA does: tls.crt and tls.key.
func writeCertificate(t *testing.T, dir string, serial int64) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "localhost"}, DNSNames: []string{"localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for name, block := range map[string]*pem.Block{
		"tls.key": {Type: "PRIVATE KEY", Bytes: keyDER}, "tls.crt": {Type: "CERTIFICATE", Bytes: der},
	} {
		if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// started runs the servers on free ports until the test ends, and returns
// their addresses.
func started(t *testing.T, dir string, webhook, metrics http.Handler) (webhookAddr, metricsAddr, probeAddr string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	addrs, ended := make(chan []string, 1), make(chan error, 1)
	go func() {
		ended <- Serve(ctx, Options{
			WebhookAddr: "127.0.0.1:0", MetricsAddr: "127.0.0.1:0", ProbeAddr: "127.0.0.1:0", CertDir: dir,
			Webhook: webhook, Metrics: metrics, Log: slog.New(slog.DiscardHandler),
			certInterval: 10 * time.Millisecond, listening: func(a []string) { addrs <- a },
		})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-ended; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	select {
	case a := <-addrs:
		return a[0], a[1], a[2]
	case err := <-ended:
		ended <- nil
		t.Fatalf("Serve ended: %v", err)
	}
	return "", "", ""
}

// get returns the status, the body and the serial number of the certificate.
func get(t *testing.T, c *http.Client, url string) (status int, body string, serial int64, err error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.TLS != nil {
		serial = resp.TLS.PeerCertificates[0].SerialNumber.Int64()
	}
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data), serial, err
}

func say(text string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, text) })
}

// insecure is a client that takes any certificate, one connection a request.
func insecure() *http.Client {
	return &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // G402: a test certificate, its serial number is what is read
	}}
}

func TestServe(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeCertificate(t, dir, 1)
	webhook, metrics, probe := started(t, dir, say("webhook"), say("metrics"))

	for url, want := range map[string]string{
		"https://" + webhook + Path: "webhook", "https://" + metrics + "/metrics": "metrics",
		"http://" + probe + "/healthz": "ok", "http://" + probe + "/readyz": "ok",
	} {
		if status, body, _, err := get(t, insecure(), url); err != nil || status != http.StatusOK || strings.TrimSpace(body) != want {
			t.Errorf("GET %s: %d %q, %v, want %q", url, status, body, err, want)
		}
	}
	// Each port serves its own path only: no metrics on the port the whole
	// host network reaches.
	for _, url := range []string{"https://" + webhook + "/metrics", "https://" + metrics + Path, "https://" + webhook + "/healthz"} {
		if status, _, _, err := get(t, insecure(), url); err != nil || status != http.StatusNotFound {
			t.Errorf("GET %s: %d, %v, want 404", url, status, err)
		}
	}
	old := insecure()
	old.Transport.(*http.Transport).TLSClientConfig.MaxVersion = tls.VersionTLS11
	if _, _, _, err := get(t, old, "https://"+webhook+Path); err == nil {
		t.Error("TLS 1.1 is accepted")
	}
}

// TestServeRenewsCertificate: the service CA renews the certificate in the
// mounted Secret; new connections get it without a restart.
func TestServeRenewsCertificate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeCertificate(t, dir, 1)
	webhook, metrics, _ := started(t, dir, say(""), say(""))
	writeCertificate(t, dir, 2)
	for _, addr := range []string{webhook, metrics} {
		var serial int64
		for deadline := time.Now().Add(30 * time.Second); serial != 2 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, _, got, err := get(t, insecure(), "https://"+addr+"/"); err == nil {
				serial = got
			}
		}
		if serial != 2 {
			t.Errorf("%s still serves certificate %d", addr, serial)
		}
	}
}

func TestServeNeedsCertificate(t *testing.T) {
	t.Parallel()
	err := Serve(t.Context(), Options{
		WebhookAddr: "127.0.0.1:0", MetricsAddr: "127.0.0.1:0", ProbeAddr: "127.0.0.1:0", CertDir: t.TempDir(),
		Webhook: say(""), Metrics: say(""), Log: slog.New(slog.DiscardHandler),
	})
	if err == nil {
		t.Error("served without a certificate")
	}
}
