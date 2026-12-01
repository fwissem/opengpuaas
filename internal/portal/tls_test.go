package portal

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
)

// writeCert writes a self-signed certificate for 127.0.0.1 with serial to
// certPath and keyPath.
func writeCert(t *testing.T, certPath, keyPath string, serial int64) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "portal-test"},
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
	// Key first, then certificate: the watcher reloads on the pair.
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// servedSerial connects with the TLS version bounds and returns the serial
// number of the certificate served.
func servedSerial(addr string, maxVersion uint16) (int64, error) {
	conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true, MaxVersion: maxVersion}) //nolint:gosec // the test inspects the served certificate
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close() }()
	return conn.ConnectionState().PeerCertificates[0].SerialNumber.Int64(), nil
}

// TestUserListenerTLS serves the user listener as the portal does with
// --tls-cert-file: TLS 1.1 is refused, TLS 1.2 is served, and a renewed
// certificate is picked up without a restart.
func TestUserListenerTLS(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	writeCert(t, certPath, keyPath, 1)

	cw, err := certwatcher.New(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	cw = cw.WithWatchInterval(100 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = cw.Start(ctx) }()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewHTTPServer(l.Addr().String(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	go func() { _ = srv.Serve(TLSListener(l, TLSConfig(cw.GetCertificate))) }()
	defer func() { _ = srv.Close() }()
	addr := l.Addr().String()

	if _, err := servedSerial(addr, tls.VersionTLS11); err == nil {
		t.Fatal("a TLS 1.1 handshake succeeded")
	}
	if serial, err := servedSerial(addr, tls.VersionTLS12); err != nil || serial != 1 {
		t.Fatalf("TLS 1.2: serial %d, %v; want the first certificate", serial, err)
	}

	writeCert(t, certPath, keyPath, 2)
	deadline := time.Now().Add(15 * time.Second)
	for {
		serial, err := servedSerial(addr, 0)
		if err == nil && serial == 2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("renewed certificate not served: serial %d, %v", serial, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestTLSConfig(t *testing.T) {
	t.Parallel()
	cfg := TLSConfig(nil)
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Errorf("MinVersion %x, want TLS 1.2", cfg.MinVersion)
	}
	if cfg.InsecureSkipVerify || cfg.Certificates != nil {
		t.Errorf("unexpected TLS settings %+v", cfg)
	}
}
