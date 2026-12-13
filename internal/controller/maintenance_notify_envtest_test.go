package controller

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/notify"
)

// noticeRecorder records the maintenance webhook events the sizes
// publisher enqueues (startManager wires it in place of the webhook).
type noticeRecorder struct {
	mu     sync.Mutex
	events []notify.Event
}

func (r *noticeRecorder) add(e notify.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

// of returns the recorded events of a card and date, as their kinds.
func (r *noticeRecorder) of(card string, from time.Time) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, e := range r.events {
		if e.Card == card && e.From.Equal(from) {
			out = append(out, e.Kind)
		}
	}
	return out
}

var testNotices noticeRecorder

// waitNotices waits until the events of card and from are want.
func waitNotices(t *testing.T, card string, from time.Time, want ...string) {
	t.Helper()
	eventually(t, waitTimeout, "webhook events "+card, func(_ context.Context) (bool, string) {
		got := testNotices.of(card, from)
		return slices.Equal(got, want), "got " + strings.Join(got, ",")
	})
}

// TestMaintenanceWebhookTrigger (decision 87): an entry added to spec
// enqueues one scheduled event; the card leaving the inventory and coming
// back enqueues nothing (security review M1); the entry removed from spec
// enqueues one cleared event.
func TestMaintenanceWebhookTrigger(t *testing.T) {
	held := staticDevice("gpu-0-mig-w0", testCardA, "20Gi")
	other := staticDevice("gpu-1-mig-w0", "GPU-A-1", "20Gi")
	republishPoolA(t, held, other)
	waitGPUPool(t, testDeviceClass, "pool a published as static MIG", func(gp *v1alpha1.GPUPool) bool {
		return sizesAre(gp, "20Gi")
	})
	t.Cleanup(func() { clearMaintenance(t, testDeviceClass) })

	from := time.Now().Add(40 * time.Minute).Truncate(time.Second).UTC()
	setMaintenance(t, testDeviceClass, testCardA, from)
	waitNotices(t, testCardA, from, notify.EventScheduled)

	// The card leaves the inventory (its node drained for the work): its
	// status entry goes, nothing is sent.
	if err := setPoolASlice(testCtx(t), []resourcev1.Device{other}); err != nil {
		t.Fatal(err)
	}
	waitGPUPool(t, testDeviceClass, "the card gone from status.maintenance", func(gp *v1alpha1.GPUPool) bool {
		return len(gp.Spec.Maintenance) == 1 && len(gp.Status.Maintenance) == 0
	})
	// Back: its status entry returns, nothing is sent either.
	if err := setPoolASlice(testCtx(t), []resourcev1.Device{held, other}); err != nil {
		t.Fatal(err)
	}
	waitGPUPool(t, testDeviceClass, "the card back in status.maintenance", func(gp *v1alpha1.GPUPool) bool {
		return len(gp.Status.Maintenance) == 1 && gp.Status.Maintenance[0].Card == testCardA
	})
	if got := testNotices.of(testCardA, from); !slices.Equal(got, []string{notify.EventScheduled}) {
		t.Errorf("events after the card left and came back: %v, want only scheduled", got)
	}

	// Removed from spec: cleared.
	clearMaintenance(t, testDeviceClass)
	waitNotices(t, testCardA, from, notify.EventScheduled, notify.EventCleared)
}
