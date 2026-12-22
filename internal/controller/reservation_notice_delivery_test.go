package controller

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/client-go/tools/record"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/notify"
)

// The fake store exposes only successful writes to the enqueue observer.
type noticeStore struct {
	client.Client
	saved *v1alpha1.GPUReservation
	fail  bool
}

type noticeStatus struct {
	client.SubResourceWriter
	store *noticeStore
}

func (s *noticeStore) Status() client.SubResourceWriter {
	return noticeStatus{store: s}
}

func (w noticeStatus) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
	if w.store.fail {
		return errors.New("status unavailable")
	}
	w.store.saved = obj.(*v1alpha1.GPUReservation).DeepCopy()
	return nil
}

type noticeObserver struct {
	store       *noticeStore
	sent        []notify.Event
	beforeWrite bool
}

func (q *noticeObserver) Enqueue(e notify.Event) {
	if !slices.Equal(q.store.saved.Status.Notified, q.wantMarkers()) {
		q.beforeWrite = true
	}
	q.sent = append(q.sent, e)
}

func (q *noticeObserver) wantMarkers() []string {
	return []string{"served", "idle@2026-12-21T08:00:00Z", "expiry_soon@2026-12-22T08:00:00Z"}
}

func noticeFinishFixture() (*GPUReservationReconciler, *noticeObserver, *v1alpha1.GPUReservation) {
	orig := &v1alpha1.GPUReservation{}
	orig.UID = "synthetic-uid"
	orig.Spec.Pool = "internal-class"
	orig.Status.Team = "example"
	orig.Status.Notified = []string{"served"}
	store := &noticeStore{saved: orig}
	queue := &noticeObserver{store: store}
	p := &TeamPublisher{}
	p.settings.Store(&Settings{notificationPolicyUID: "policy-a", NotificationEvents: []string{"request_served", "idle_warning", "expiry_soon"}})
	r := &GPUReservationReconciler{
		client: store, events: &eventBuffer{}, teamPublisher: p,
		reservationNotices: queue, reservationNoticePool: "Display pool", reservationNoticeRef: "internal-class",
	}
	next := orig.DeepCopy()
	next.Status.Notified = queue.wantMarkers()
	return r, queue, next
}

func TestReservationNoticeDelivery(t *testing.T) {
	ctx := testCtx(t)
	r, q, next := noticeFinishFixture()
	orig := q.store.saved
	q.store.fail = true
	if _, err := r.finish(ctx, orig, next.DeepCopy(), ctrl.Result{}, nil); err == nil || len(q.sent) != 0 {
		t.Fatal("failed status write must return an error without delivery")
	}
	q.store.fail = false
	r.events = &eventBuffer{}
	if _, err := r.finish(ctx, orig, next, ctrl.Result{}, nil); err != nil {
		t.Fatal(err)
	}
	if q.beforeWrite || len(q.sent) != 2 {
		t.Fatal("expected only the two new causes, both after persistence")
	}
	want := map[string]time.Time{
		"idle_warning": time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC),
		"expiry_soon":  time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC),
	}
	for _, e := range q.sent {
		at, ok := want[e.Kind]
		if !ok || e.PolicyUID != "policy-a" || !e.From.Equal(at) || e.Team != "example" || e.Pool != "Display pool" || e.PoolRef != "internal-class" || e.Cause == "" {
			t.Fatal("unexpected event, missing cause or incorrect routing")
		}
		delete(want, e.Kind)
	}
	// A fresh reconciler sees persisted markers even on an unrelated write.
	restarted, _, _ := noticeFinishFixture()
	restarted.client = q.store
	restarted.reservationNotices = q
	saved := q.store.saved.DeepCopy()
	updated := saved.DeepCopy()
	updated.Generation++
	if _, err := restarted.finish(ctx, saved, updated, ctrl.Result{}, nil); err != nil || len(q.sent) != 2 {
		t.Fatal("persisted causes replayed after restart")
	}
}

func TestReservationNoticeDeliveryOptIn(t *testing.T) {
	for _, tc := range []struct {
		enabled []string
		count   int
	}{{nil, 0}, {[]string{"expiry_soon"}, 1}} {
		r, q, next := noticeFinishFixture()
		r.teamPublisher.settings.Store(&Settings{notificationPolicyUID: "policy-a", NotificationEvents: tc.enabled})
		if _, err := r.finish(testCtx(t), q.store.saved, next, ctrl.Result{}, nil); err != nil {
			t.Fatal(err)
		}
		if len(q.sent) != tc.count || (tc.count == 1 && q.sent[0].Kind != "expiry_soon") || !slices.Equal(q.store.saved.Status.Notified, next.Status.Notified) {
			t.Fatal("delivery ignored opt-in or altered local markers")
		}
	}
}

func TestReservationNoticeDeliveryFullQueue(t *testing.T) {
	r, q, next := noticeFinishFixture()
	// No worker is started. No credentials, receiver or network are needed.
	sink := notify.New("", logr.Discard(), nil)
	r.reservationNotices = sink
	ctx := testCtx(t)
	done := make(chan error, 1)
	go func() {
		for range 512 {
			sink.Enqueue(notify.Event{Kind: "idle_warning"})
		}
		_, err := r.finish(ctx, q.store.saved, next, ctrl.Result{}, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil || !slices.Equal(q.store.saved.Status.Notified, next.Status.Notified) {
			t.Fatal("full queue interfered with status persistence")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("finish blocked on a full queue")
	}
}

type noticePoolStore struct {
	client.Client
	pool v1alpha1.GPUPool
}

func (s noticePoolStore) Get(_ context.Context, key client.ObjectKey, o client.Object, _ ...client.GetOption) error {
	if key.Name != s.pool.Name {
		return errors.New("unknown pool")
	}
	*o.(*v1alpha1.GPUPool) = s.pool
	return nil
}

func TestReservationNoticePoolAndFailures(t *testing.T) {
	ctx := testCtx(t)
	store := noticePoolStore{}
	store.pool.Name = "private-class"
	r := &GPUReservationReconciler{client: store, reservationNotices: &noticeObserver{}}
	for _, label := range []string{"Display pool", "private-class", ""} {
		store.pool.Spec.DisplayName = label
		r.client = store
		_, _, _, err := r.poolEnabled(ctx, store.pool.Name)
		if err != nil || r.reservationNoticeRef != store.pool.Name || (label == "Display pool" && r.reservationNoticePool != label) || (label != "Display pool" && r.reservationNoticePool != "") {
			t.Fatal("expected authoritative reference with no class fallback")
		}
	}
	rec := record.NewFakeRecorder(4)
	failed := webhookFailed(store, rec)
	for _, tc := range []struct{ kind, reason string }{
		{"idle_warning", "ReservationWebhookFailed"},
		{notify.EventStarted, "MaintenanceWebhookFailed"},
	} {
		failed(ctx, notify.Event{Kind: tc.kind, Pool: store.pool.Name}, "refused")
		select {
		case got := <-rec.Events:
			if got != "Warning "+tc.reason+" refused" {
				t.Fatal("wrong warning reason")
			}
		default:
			t.Fatal("missing failure warning")
		}
	}
	failed(ctx, notify.Event{Kind: "idle_warning", Pool: "Display pool"}, "refused")
	failed(ctx, notify.Event{Kind: "budget", Pool: store.pool.Name}, "refused")
	if len(rec.Events) != 0 {
		t.Fatal("unknown pool or event caused a warning")
	}
}

func TestReservationLivePolicy(t *testing.T) {
	r, _ := probePolicyFixture(t)
	check := reservationCheck(r, r.key)
	uid := string(r.cm.UID)
	for _, tc := range []struct {
		events  string
		allowed bool
	}{{"idle_warning", true}, {"stop_time,idle_warning", true}, {"stop_time", false}, {"", false}, {"unknown,idle_warning", false}} {
		r.cm.Data["notificationEvents"] = tc.events
		if check(t.Context(), uid, "idle_warning") != tc.allowed {
			t.Fatal("selection mismatch")
		}
	}
	r.cm.Data["notificationEvents"] = "idle_warning"
	if check(t.Context(), "", "idle_warning") || check(t.Context(), "other", "idle_warning") {
		t.Fatal("missing or replaced policy accepted")
	}
	r.fail = true
	if check(t.Context(), uid, "idle_warning") {
		t.Fatal("unreadable policy accepted")
	}
}
