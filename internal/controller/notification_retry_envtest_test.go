package controller

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"

	"github.com/fwissem/opengpuaas/internal/notify"
)

// The notifier's synchronous retry log means its first transport attempt has
// finished. Change the real API object there, before the next attempt.
type reservationRetryLog struct {
	afterAttempt func()
}

func (l reservationRetryLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("retrying reservation notice")) {
		l.afterAttempt()
	}
	return len(p), nil
}

func TestReservationNoticeRetryLiveOptOutEnvtest(t *testing.T) {
	if os.Getenv("USE_EXISTING_CLUSTER") != "" || testCfg == nil {
		t.Fatal("requires the local envtest API server")
	}
	setParamKey(t, "notificationEvents", "idle_warning")
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()

	reader, err := impersonatingClient(controllerIdentity)
	if err != nil {
		t.Fatal("create controller API reader")
	}
	var cm corev1.ConfigMap
	if err := reader.Get(ctx, policyParamsKey, &cm); err != nil || cm.UID == "" {
		t.Fatal("read live notification policy identity")
	}
	uid := string(cm.UID)
	check := reservationCheck(reader, policyParamsKey)
	if !check(ctx, uid, "idle_warning") {
		t.Fatal("the initial live policy must enable the queued event")
	}

	dir := t.TempDir()
	// URL parsing accepts a decimal port, but net.LookupPort rejects ports
	// above 65535 before a socket or DNS lookup. The production HTTP transport
	// therefore returns a retryable dial error without contacting any receiver.
	for name, value := range map[string]string{
		"url":      "https://127.0.0.1:65536",
		"hmac_key": strings.Repeat("x", 32),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatalf("write synthetic notification configuration: %v", err)
		}
	}

	// All these observations are written only on the notifier's worker and
	// read only after it has returned.
	var retries, failed int
	var optOutErr error
	log := logr.FromSlogHandler(slog.NewTextHandler(reservationRetryLog{afterAttempt: func() {
		retries++
		if retries == 1 {
			optOutErr = patchParams(ctx, adminClient, map[string]any{"notificationEvents": nil})
		}
	}}, nil))
	n := notify.New(dir, log, func(context.Context, notify.Event, string) { failed++ })
	type policyCheck struct {
		kind    string
		allowed bool
	}
	var checks []policyCheck
	sentinel := make(chan struct{})
	n.SetReservationCheck(func(ctx context.Context, policyUID, kind string) bool {
		allowed := check(ctx, policyUID, kind)
		checks = append(checks, policyCheck{kind: kind, allowed: allowed})
		if kind == "stop_time" && len(checks) == 3 {
			close(sentinel)
		}
		return allowed
	})

	e := notify.Event{
		Kind: "idle_warning", PolicyUID: uid, Team: "fixture", Pool: "Fixture pool",
		PoolRef: "fixture-pool", Cause: "fixture-first", From: time.Now().UTC(),
	}
	n.Enqueue(e)
	// FIFO barrier: the next event cannot reach its policy check until the
	// worker has returned from the first event's retry loop.
	e.Kind, e.Cause = "stop_time", "fixture-barrier"
	n.Enqueue(e)
	done := make(chan error, 1)
	go func() { done <- n.Start(ctx) }()

	reachedSentinel := false
	select {
	case <-sentinel:
		reachedSentinel = true
	case <-ctx.Done():
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal("notification worker failed to stop")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("notification worker did not stop after cancellation")
	}

	if optOutErr != nil {
		t.Fatalf("opt out through the local API: %v", optOutErr)
	}
	if !reachedSentinel {
		t.Fatal("notification worker did not reach the next queued event")
	}
	want := []policyCheck{{"idle_warning", true}, {"idle_warning", false}, {"stop_time", false}}
	if !slices.Equal(checks, want) || retries != 1 || failed != 0 {
		t.Errorf("live checks %v, retryable failures %d, terminal failures %d; want one attempt before opt-out, no additional attempt or warning", checks, retries, failed)
	}
}
