package notify

import (
	"bytes"
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestReservationDeliveryTLSOptOut covers the signed HTTP boundary using the
// existing package-private loopback test seam. The controller envtests cover
// the actual queue producer and actual ConfigMap authorization separately.
func TestReservationDeliveryTLSOptOut(t *testing.T) {
	key := strings.Repeat("a", 32)
	served := reservationPayloadFixture("request_served")
	expiry := reservationPayloadFixture("expiry_soon")
	barrier := reservationPayloadFixture("stop_time")

	var optedOut atomic.Bool
	var mu sync.Mutex
	type received struct {
		request *http.Request
		body    []byte
		err     error
	}
	var calls []received
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(io.LimitReader(req.Body, maxBody+1))
		mu.Lock()
		calls = append(calls, received{req.Clone(req.Context()), body, err})
		mu.Unlock()
		if req.Header.Get("X-OpenGPUaaS-Delivery") == served.ID() {
			optedOut.Store(true)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	writeSecret(t, dir, map[string]string{
		keyURL:  server.URL,
		keyHMAC: key,
		keyCA:   string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})),
	})
	fail := new(failures)
	n := newTestNotifier(dir, io.Discard, fail)
	var checks []string
	reachedBarrier := make(chan struct{})
	n.SetReservationCheck(func(_ context.Context, uid, kind string) bool {
		checks = append(checks, kind)
		if uid != served.PolicyUID {
			return false
		}
		switch kind {
		case "request_served":
			return !optedOut.Load()
		case "expiry_soon":
			return optedOut.Load()
		case "stop_time":
			close(reachedBarrier)
		}
		return false
	})
	servedBefore := counter(t, served.Kind, ResultSent)
	expiryBefore := counter(t, expiry.Kind, ResultSent)
	n.Enqueue(served)
	n.Enqueue(expiry)
	n.Enqueue(barrier)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- n.Start(ctx) }()
	var finished bool
	select {
	case <-reachedBarrier:
		finished = true
	case <-ctx.Done():
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal("notification worker failed to stop")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("notification worker did not stop")
	}
	if !finished {
		t.Fatal("worker did not finish the reservation queue in order")
	}
	if !slices.Equal(checks, []string{"request_served", "request_served", "expiry_soon", "stop_time"}) {
		t.Fatal("unexpected per-attempt live policy checks")
	}
	mu.Lock()
	got := slices.Clone(calls)
	mu.Unlock()
	if len(got) != 2 || !optedOut.Load() {
		t.Fatalf("received %d signed requests, want first served attempt and expiry barrier only", len(got))
	}
	for i, event := range []Event{served, expiry} {
		if got[i].err != nil || len(got[i].body) > maxBody {
			t.Fatal("could not read bounded signed request")
		}
		got[i].request.Body = io.NopCloser(bytes.NewReader(got[i].body))
		verifyNoticeRequest(t, got[i].request, event, key)
	}
	if counter(t, served.Kind, ResultSent) != servedBefore || counter(t, expiry.Kind, ResultSent) != expiryBefore+1 || len(fail.list()) != 0 {
		t.Fatal("opted-out retry or subsequent expiry produced incorrect delivery results")
	}
}
