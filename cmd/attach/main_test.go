package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"k8s.io/client-go/rest"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/attach"
)

func TestRunRefusesBadArguments(t *testing.T) {
	t.Parallel()
	config := func() (*rest.Config, error) { return nil, errors.New("read the configuration") }
	for _, args := range [][]string{{}, {"--cert-dir=x", "more"}, {"--unknown"}, {"--cert-dir=x"}} {
		if err := run(t.Context(), args, io.Discard, config); err == nil {
			t.Errorf("run(%q) succeeded", args)
		}
	}
}

// TestReaderHasNoRate: client-go's default, ten requests and then five a
// second, would hold everybody's slots for the reads of one team.
func TestReaderHasNoRate(t *testing.T) {
	t.Parallel()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"apiVersion":"opengpuaas.io/v1alpha1","kind":"GPUReservationList","metadata":{},"items":[]}`)
	}))
	defer api.Close()
	reader, err := newReader(&rest.Config{Host: api.URL})
	if err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	for range 60 { // ten seconds at the default rate
		if err := reader.List(t.Context(), &v1alpha1.GPUReservationList{}); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("60 reads took %s", took)
	}
}

// addresses hands over the ports of the log line "serving".
type addresses chan string

func (a addresses) Write(line []byte) (int, error) {
	var l struct{ Msg, Metrics string }
	if json.Unmarshal(line, &l) == nil && l.Msg == "serving" {
		a <- l.Metrics
	}
	return len(line), nil
}

// TestMetricsNeedAToken: the program itself refuses /metrics without a token,
// and with one asks the API server, which knows none here.
func TestMetricsNeedAToken(t *testing.T) {
	t.Parallel()
	asked := make(chan string, 10)
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"apiVersion":"authentication.k8s.io/v1","kind":"TokenReview","status":{"authenticated":false}}`)
	}))
	defer api.Close()
	// Its certificate serves the program too.
	pair := api.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, block := range map[string]*pem.Block{"tls.crt": {Type: "CERTIFICATE", Bytes: pair.Certificate[0]}, "tls.key": {Type: "PRIVATE KEY", Bytes: key}} {
		if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	logs, ended := make(addresses, 1), make(chan error, 1)
	go func() {
		ended <- run(ctx, []string{"--cert-dir=" + dir, "--webhook-bind-address=127.0.0.1:0", "--metrics-bind-address=127.0.0.1:0", "--health-probe-bind-address=127.0.0.1:0"},
			logs, func() (*rest.Config, error) {
				return &rest.Config{Host: api.URL, TLSClientConfig: rest.TLSClientConfig{Insecure: true}}, nil
			})
	}()
	var addr string
	select {
	case addr = <-logs:
	case err := <-ended:
		t.Fatalf("ended: %v", err)
	}
	for _, token := range []string{"", "unknown"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+addr+"/metrics", nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := api.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("token %q: status %d, want 401", token, res.StatusCode)
		}
	}
	if len(asked) != 1 || <-asked != "/apis/authentication.k8s.io/v1/tokenreviews" {
		t.Error("the token was not reviewed by the API server, once")
	}
	cancel()
	if err := <-ended; err != nil {
		t.Errorf("run: %v", err)
	}
}

// TestReaderAsksOnlyForReservations: one request, for the reservations of one
// claim in one namespace, bounded, and no discovery before it.
func TestReaderAsksOnlyForReservations(t *testing.T) {
	t.Parallel()
	var asked []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.Path+" "+r.URL.Query().Encode())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"apiVersion":"opengpuaas.io/v1alpha1","kind":"GPUReservationList","items":[
			{"metadata":{"name":"x","namespace":"a"},"spec":{"openshiftAI":true},"status":{"claimName":"gpur-x","phase":"Reserved"}}]}`)
	}))
	defer api.Close()
	reader, err := newReader(&rest.Config{Host: api.URL})
	if err != nil {
		t.Fatal(err)
	}
	got, err := attach.FromCluster(reader, time.Minute)(t.Context(), "a", "gpur-x")
	if err != nil || len(got) != 1 || got[0].ClaimName != "gpur-x" || !got[0].Marked || !got[0].Reserved {
		t.Errorf("read %+v, %v", got, err)
	}
	if want := "GET /apis/opengpuaas.io/v1alpha1/namespaces/a/gpureservations fieldSelector=status.claimName%3Dgpur-x&limit=5"; len(asked) != 1 || asked[0] != want {
		t.Errorf("asked %q, want %q alone", asked, want)
	}
}
