package controller

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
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
func startReservationNoticeManager(t *testing.T, dir string) *reservationNoticeCapture {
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
	// Observe the producer boundary and forward to the actual worker from
	// SetupWithManager. A missing connection must fail before any replacement.
	worker, ok := r.reservationNotices.(*notify.Notifier)
	if !ok || worker == nil {
		t.Fatal("SetupWithManager did not wire the reservation notifier")
	}
	capture := &reservationNoticeCapture{worker: worker}
	r.reservationNotices = capture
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
	return capture
}

// reservationNoticeCapture records the actual controller-produced events
// before forwarding them to the production notifier. It never logs causes.
type reservationNoticeCapture struct {
	mu     sync.Mutex
	events []notify.Event
	worker *notify.Notifier
}

func (c *reservationNoticeCapture) Enqueue(e notify.Event) {
	c.mu.Lock()
	c.events = append(c.events, e)
	c.mu.Unlock()
	c.worker.Enqueue(e)
}

func (c *reservationNoticeCapture) snapshot() []notify.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.events)
}

// noticeCounter reads only the notifier's own metrics to avoid unrelated
// collectors while the test waits for the real worker.
func noticeCounter(t *testing.T, reg *prometheus.Registry, event, result string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != notify.MetricDeliveries {
			continue
		}
		for _, metric := range family.GetMetric() {
			var eventLabel, resultLabel string
			for _, label := range metric.GetLabel() {
				switch label.GetName() {
				case "event":
					eventLabel = label.GetValue()
				case "result":
					resultLabel = label.GetValue()
				}
			}
			if eventLabel == event && resultLabel == result {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func waitNoticeRefusals(t *testing.T, reg *prometheus.Registry, event string, want float64) {
	t.Helper()
	eventually(t, waitTimeout, "real notifier refused loopback delivery", func(context.Context) (bool, string) {
		count := noticeCounter(t, reg, event, notify.ResultRefused)
		return count >= want, strconv.FormatFloat(count, 'f', 0, 64)
	})
	if noticeCounter(t, reg, event, notify.ResultRefused) != want {
		t.Fatal("unexpected number of delivery refusals")
	}
}

func checkReservationNotice(t *testing.T, got notify.Event, ga *v1alpha1.GPUReservation, marker, kind, team, pool string, at time.Time) {
	t.Helper()
	cause := string(ga.UID) + "\x00" + marker
	if got.Kind != kind || got.Cause != cause || got.ID() != (notify.Event{Kind: kind, Cause: cause}).ID() ||
		got.Team != team || got.Pool != pool || got.PoolRef != testPoolB ||
		got.PolicyUID == "" || got.PolicyUID != testReconciler.teamPublisher.Settings().notificationPolicyUID || !got.From.Equal(at) {
		t.Fatal("unexpected reservation notice routing, time, policy or persisted cause")
	}
}

// TestReservationWebhookWaitingAndLiveOptOut exercises the real manager,
// ConfigMap, allocation/queue transition, persisted marker and worker. The
// loopback destination deliberately has no listener and must be refused.
// Actual signed TLS/retry is covered within notify, and live ConfigMap
// changes between retry attempts by TestReservationNoticeRetryLiveOptOutEnvtest.
func TestReservationWebhookWaitingAndLiveOptOut(t *testing.T) {
	if os.Getenv("USE_EXISTING_CLUSTER") != "" || testCfg == nil {
		t.Fatal("requires the local envtest API server")
	}
	const poolLabel = "Notice test pool"
	reg := prometheus.NewRegistry()
	reg.MustRegister(notify.Collectors()...)
	servedBefore := noticeCounter(t, reg, "request_served", notify.ResultRefused)
	expiryBefore := noticeCounter(t, reg, "expiry_soon", notify.ResultRefused)
	dir := t.TempDir()
	for name, value := range map[string]string{
		"url":      "https://127.0.0.1:1",
		"hmac_key": strings.Repeat("a", 32),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	capture := startReservationNoticeManager(t, dir)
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
	// Creation timestamps can have the same second. Keep two distinct teams
	// but arrange the namespace tie-break so the first waiter stays ahead.
	if ns2 < ns1 {
		ns1, ns2 = ns2, ns1
	}
	free := fillPoolB40(t, ns1)
	first := createAssignment(t, ns1, "notice-served-first", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, first) })
	waitPlace(t, first, 1, 1)
	second := createAssignment(t, ns2, "notice-served-retry", 72*time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, second) })
	if !queueBefore(first, second) {
		t.Fatal("test reservation creation and namespace order disagree")
	}
	waitPlace(t, second, 2, 2)

	free()
	reserveOn(t, first, "gpu-0-partition-0")
	firstReserved := waitForAssignment(t, first, "served marker persisted", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && slices.Equal(g.Status.Notified, []string{"served"})
	})
	waitNoticeRefusals(t, reg, "request_served", servedBefore+1)
	calls := capture.snapshot()
	if len(calls) != 1 {
		t.Fatalf("queued %d notices, want 1", len(calls))
	}
	checkReservationNotice(t, calls[0], firstReserved, "served", "request_served", ns1, poolLabel, transition(t, firstReserved, v1alpha1.ConditionReserved))

	releaseAssignment(t, first)
	reserveOn(t, second, "gpu-0-partition-0")
	secondReserved := waitForAssignment(t, second, "second served marker persisted", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && slices.Equal(g.Status.Notified, []string{"served"})
	})
	waitNoticeRefusals(t, reg, "request_served", servedBefore+2)
	calls = capture.snapshot()
	if len(calls) != 2 {
		t.Fatalf("queued %d notices, want 2", len(calls))
	}
	checkReservationNotice(t, calls[1], secondReserved, "served", "request_served", ns2, poolLabel, transition(t, secondReserved, v1alpha1.ConditionReserved))
	if secondReserved.Status.ExpiresAt == nil || time.Until(secondReserved.Status.ExpiresAt.Time) <= 24*time.Hour {
		t.Fatal("second reservation needs an expiry outside the notice window")
	}
	// Withdraw request_served in the authoritative API.
	if err := patchParams(testCtx(t), adminClient, map[string]any{"notificationEvents": "expiry_soon"}); err != nil {
		t.Fatal(err)
	}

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
	waitNoticeRefusals(t, reg, "expiry_soon", expiryBefore+1)
	calls = capture.snapshot()
	if len(calls) != 3 {
		t.Fatalf("queued %d notices, want 3", len(calls))
	}
	marker := "expiry_soon@" + thirdReserved.Status.ExpiresAt.UTC().Format(time.RFC3339)
	checkReservationNotice(t, calls[2], thirdReserved, marker, "expiry_soon", ns3, poolLabel, thirdReserved.Status.ExpiresAt.Time)
	if noticeCounter(t, reg, "request_served", notify.ResultRefused) != servedBefore+2 {
		t.Fatal("the opted-out reservation caused a served delivery")
	}
}
