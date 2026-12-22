package controller

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/notify"
)

// startReservationNoticeManager replaces the suite manager only for this
// serial test. Supplying the real Secret directory to SetupWithManager makes
// both the reservation queue and its worker come from the production wiring.
func startReservationNoticeManager(t *testing.T, dir string) {
	t.Helper()
	cfg := testReconciler.cfg
	cfg.MaintenanceWebhookDir = dir
	stopErr := stopManager()
	// If setup fails, cleanup still starts an ordinary manager for later tests.
	stopManager = func() error { return nil }
	t.Cleanup(func() { restartManager(t) })
	if stopErr != nil {
		t.Fatalf("stop the ordinary manager: %v", stopErr)
	}
	mgr, err := ctrl.NewManager(impersonating(testCfg, controllerIdentity), ctrl.Options{
		Scheme: testScheme, Cache: CacheOptions(policyParamsKey, testPools), Client: ClientOptions(),
		Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatalf("new notice manager: %v", err)
	}
	r, err := NewGPUReservationReconciler(mgr, cfg)
	if err != nil {
		t.Fatal(err)
	}
	testReconciler = r
	demandFigures.Load().SetStatusEvery(0)
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	r.teamPublisher.noReservationQuota = true
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	stopManager = func() error { cancel(); return <-done }
	syncCtx, syncCancel := context.WithTimeout(ctx, 30*time.Second)
	defer syncCancel()
	if !mgr.GetCache().WaitForCacheSync(syncCtx) {
		t.Fatal("notice manager cache did not sync")
	}
}

// reservationWebhookCall keeps only contract fields and whether the receiver
// verified the signature. Never log the body or signing key.
type reservationWebhookCall struct {
	Version string `json:"version"`
	ID      string `json:"id"`
	Event   string `json:"event"`
	Team    string `json:"team"`
	Pool    string `json:"pool"`
	When    string `json:"when"`
	Count   int    `json:"count"`
	valid   bool
}

type reservationWebhookReceiver struct {
	mu          sync.Mutex
	calls       []reservationWebhookCall
	served      int
	secondEnded bool
	release     chan struct{}
	once        sync.Once
}

func (r *reservationWebhookReceiver) unblock() {
	r.once.Do(func() { close(r.release) })
}

func (r *reservationWebhookReceiver) snapshot() ([]reservationWebhookCall, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls), r.secondEnded
}

func (r *reservationWebhookReceiver) handler(key string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		body, readErr := io.ReadAll(io.LimitReader(req.Body, 64<<10))
		var call reservationWebhookCall
		decodeErr := json.Unmarshal(body, &call)
		if decodeErr == nil && !slices.Contains([]string{"request_served", "expiry_soon", "stop_time", "idle_warning"}, call.Event) {
			// The same transport can legitimately send maintenance notices.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		stamp, digest, separated := strings.Cut(req.Header.Get("X-OpenGPUaaS-Signature"), ",v1=")
		seconds, prefix := strings.CutPrefix(stamp, "t=")
		_, timeErr := strconv.ParseInt(seconds, 10, 64)
		given, hexErr := hex.DecodeString(digest)
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(seconds + "."))
		mac.Write(body)
		call.valid = readErr == nil && decodeErr == nil && separated && prefix && timeErr == nil && hexErr == nil &&
			hmac.Equal(given, mac.Sum(nil)) && req.Method == http.MethodPost && call.ID != "" && req.Header.Get("X-OpenGPUaaS-Delivery") == call.ID
		r.mu.Lock()
		r.calls = append(r.calls, call)
		second := false
		if call.Event == "request_served" {
			r.served++
			second = r.served == 2
		}
		r.mu.Unlock()
		if !call.valid {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if second {
			// A retryable response only after the test has withdrawn its
			// opt-in in the real ConfigMap. The next attempt must read that.
			select {
			case <-r.release:
				r.mu.Lock()
				r.secondEnded = true
				r.mu.Unlock()
				w.WriteHeader(http.StatusServiceUnavailable)
			case <-req.Context().Done():
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func waitWebhookCalls(t *testing.T, r *reservationWebhookReceiver, n int, timeout time.Duration) []reservationWebhookCall {
	t.Helper()
	eventually(t, timeout, "received reservation webhook calls", func(context.Context) (bool, string) {
		got, _ := r.snapshot()
		return len(got) >= n, strconv.Itoa(len(got))
	})
	got, _ := r.snapshot()
	if len(got) != n {
		t.Fatalf("received %d reservation calls, want exactly %d", len(got), n)
	}
	return got
}

func checkReservationWebhookCall(t *testing.T, got reservationWebhookCall, ga *v1alpha1.GPUReservation, marker, kind, team, pool string, at time.Time) {
	t.Helper()
	id := (notify.Event{Kind: kind, Cause: string(ga.UID) + "\x00" + marker}).ID()
	if !got.valid || got.Version != "v1" || got.ID != id || got.Event != kind || got.Team != team || got.Pool != pool ||
		got.When != at.UTC().Format(time.RFC3339) || got.Count != 1 {
		t.Fatal("unexpected reservation notice contract, signature, routing or persisted cause")
	}
}

// TestReservationWebhookWaitingAndLiveOptOut exercises the real manager,
// policy ConfigMap, allocation/queue transition, persisted marker, notifier
// worker, TLS and signed HTTP. A retry in flight is withdrawn by live opt-out,
// then a third served reservation produces only an expiry notice. That later
// notice is a same-queue barrier, rather than a sleep to claim absence.
func TestReservationWebhookWaitingAndLiveOptOut(t *testing.T) {
	const poolLabel = "Notice test pool"
	key := strings.Repeat("a", 32) // synthetic fixture, not a cluster Secret
	receiver := &reservationWebhookReceiver{release: make(chan struct{})}
	defer receiver.unblock()
	server := httptest.NewTLSServer(receiver.handler(key))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	for name, data := range map[string][]byte{
		"url": []byte(server.URL), "hmac_key": []byte(key),
		"ca.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	startReservationNoticeManager(t, dir)
	setReadSetting(t, "notificationEvents", "request_served", func(s Settings) bool {
		return slices.Equal(s.NotificationEvents, []string{"request_served"})
	}, true, false)
	setReadSetting(t, "expiryNoticeHours", "24", func(s Settings) bool { return s.ExpiryNoticeHours == 24 }, true, true)

	var gp v1alpha1.GPUPool
	if err := adminClient.Get(testCtx(t), client.ObjectKey{Name: testPoolB}, &gp); err != nil {
		t.Fatal(err)
	}
	previousName := gp.Spec.DisplayName
	t.Cleanup(func() { patchPoolSpec(t, testPoolB, map[string]any{"displayName": previousName}) })
	patchPoolSpec(t, testPoolB, map[string]any{"displayName": poolLabel})
	eventually(t, waitTimeout, "notice pool name read by the controller", func(ctx context.Context) (bool, string) {
		var current v1alpha1.GPUPool
		if err := testReconciler.client.Get(ctx, client.ObjectKey{Name: testPoolB}, &current); err != nil {
			return false, "pool cannot be read"
		}
		return current.Spec.DisplayName == poolLabel, "waiting for the pool name"
	})

	ns1, ns2 := newNamespace(t, true), newNamespace(t, true)
	free := fillPoolB40(t, ns1)
	first := createAssignment(t, ns1, "notice-served-first", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, first) })
	waitPlace(t, first, 1, 1)
	second := createAssignment(t, ns2, "notice-served-retry", 72*time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, second) })
	waitPlace(t, second, 2, 2)

	free()
	reserveOn(t, first, "gpu-0-partition-0")
	firstReserved := waitForAssignment(t, first, "served marker persisted", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && slices.Equal(g.Status.Notified, []string{"served"})
	})
	calls := waitWebhookCalls(t, receiver, 1, waitTimeout)
	checkReservationWebhookCall(t, calls[0], firstReserved, "served", "request_served", ns1, poolLabel, transition(t, firstReserved, v1alpha1.ConditionReserved))

	releaseAssignment(t, first)
	reserveOn(t, second, "gpu-0-partition-0")
	secondReserved := waitForAssignment(t, second, "second served marker persisted", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && slices.Equal(g.Status.Notified, []string{"served"})
	})
	calls = waitWebhookCalls(t, receiver, 2, waitTimeout)
	checkReservationWebhookCall(t, calls[1], secondReserved, "served", "request_served", ns2, poolLabel, transition(t, secondReserved, v1alpha1.ConditionReserved))
	if secondReserved.Status.ExpiresAt == nil || time.Until(secondReserved.Status.ExpiresAt.Time) <= 24*time.Hour {
		t.Fatal("second reservation needs an expiry outside the notice window")
	}
	// The retryable response is still withheld. Withdraw request_served in
	// the authoritative API before letting the worker receive the failure.
	if err := patchParams(testCtx(t), adminClient, map[string]any{"notificationEvents": "expiry_soon"}); err != nil {
		t.Fatal(err)
	}
	receiver.unblock()
	eventually(t, waitTimeout, "controller reads live opt-out", func(context.Context) (bool, string) {
		return slices.Equal(testReconciler.teamPublisher.Settings().NotificationEvents, []string{"expiry_soon"}), "waiting for notification settings"
	})

	ns3 := newNamespace(t, true)
	third := createAssignment(t, ns3, "notice-served-opted-out", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, third) })
	waitPlace(t, third, 1, 1)
	releaseAssignment(t, second)
	reserveOn(t, third, "gpu-0-partition-0")
	thirdReserved := waitForAssignment(t, third, "only the expiry marker persisted", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ExpiresAt != nil &&
			slices.Equal(g.Status.Notified, []string{"expiry_soon@" + g.Status.ExpiresAt.UTC().Format(time.RFC3339)})
	})
	calls = waitWebhookCalls(t, receiver, 3, 2*waitTimeout)
	marker := "expiry_soon@" + thirdReserved.Status.ExpiresAt.UTC().Format(time.RFC3339)
	checkReservationWebhookCall(t, calls[2], thirdReserved, marker, "expiry_soon", ns3, poolLabel, thirdReserved.Status.ExpiresAt.Time)
	if _, responded := receiver.snapshot(); !responded {
		t.Fatal("retryable response was not sent after the explicit opt-out")
	}
}
