package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// setPoolASliceCount sets the ResourceSliceCount of pool a's slice: above 1
// the resource pool reads as being republished (its generation incomplete).
func setPoolASliceCount(t *testing.T, n int64) {
	t.Helper()
	var s resourcev1.ResourceSlice
	if err := k8sClient.Get(testCtx(t), client.ObjectKey{Name: testDriver + "-" + testSlicePool}, &s); err != nil {
		t.Fatal(err)
	}
	s.Spec.Pool.ResourceSliceCount = n
	if err := k8sClient.Update(testCtx(t), &s); err != nil {
		t.Fatal(err)
	}
}

// nudge touches an annotation of the reservation, so that it is reconciled.
func nudge(t *testing.T, ga *v1alpha1.GPUReservation, v string) {
	t.Helper()
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		if g.Annotations == nil {
			g.Annotations = map[string]string{}
		}
		g.Annotations["example.com/nudge"] = v
	}); err != nil {
		t.Fatal(err)
	}
}

// TestMaintenanceUnknownHolds (Part B, review H1): while the card of a
// reservation cannot be told (its resource pool is being republished), what
// maintenance bounds is held, never lifted: an extension past the date is
// not stored, an approved Lifetime on the card is not activated, and the
// Maintenance condition stays as it was, with no new event. Once the card is
// known again the extension is cut at the date and the Lifetime stays held.
func TestMaintenanceUnknownHolds(t *testing.T) {
	held := staticDevice("gpu-0-mig-u0", testCardA, "20Gi")
	sibling := staticDevice("gpu-0-mig-u1", testCardA, "20Gi")
	other := staticDevice("gpu-1-mig-u0", "GPU-A-1", "20Gi")
	republishPoolA(t, held, sibling, other)
	waitGPUPool(t, testDeviceClass, "pool a published as static MIG", func(gp *v1alpha1.GPUPool) bool {
		return sizesAre(gp, "20Gi")
	})
	t.Cleanup(func() { clearMaintenance(t, testDeviceClass) })
	ns := newNamespace(t, true)
	setLifetimeLimit(t, ns, "", "40Gi")
	short := createAssignment(t, ns, "maint-unknown-short", 10*time.Minute, onPool(testDeviceClass, "20Gi"))
	t.Cleanup(func() { releaseAssignment(t, short) })
	before := reserveDevice(t, short, testDriver, held.Name)
	life := createAssignment(t, ns, "maint-unknown-life", time.Hour, onPool(testDeviceClass, "20Gi"), lifetimeKind)
	t.Cleanup(func() { releaseAssignment(t, life) })
	reserveDevice(t, life, testDriver, sibling.Name)

	from := time.Now().Add(30 * time.Minute).Truncate(time.Second)
	setMaintenance(t, testDeviceClass, testCardA, from)
	waitForAssignment(t, life, "Maintenance True (Scheduled)", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionMaintenance, metav1.ConditionTrue, v1alpha1.ReasonMaintenanceScheduled)
	})
	decide(t, life, approvalOf(v1alpha1.DecisionApproved, ""))
	waitForAssignment(t, life, "the activation held by the maintenance", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionLifetime)
		return c != nil && c.Reason == v1alpha1.ReasonNotRenewable && strings.Contains(c.Message, "is in maintenance from")
	})

	// The republish window.
	t.Cleanup(func() { setPoolASliceCount(t, 1) })
	setPoolASliceCount(t, 2)
	if err := updateAssignment(testCtx(t), short, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
	}); err != nil {
		t.Fatal(err)
	}
	got := waitForAssignment(t, short, "the extension reconciled", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ObservedGeneration == g.Generation
	})
	if !got.Status.ExpiresAt.Equal(before.Status.ExpiresAt) {
		t.Errorf("an extension stored while the card is not known: expires %s, want %s held", got.Status.ExpiresAt, before.Status.ExpiresAt)
	}
	nudge(t, life, "window")
	got = waitForAssignment(t, life, "the activation held while the card is not known", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionLifetime)
		return c != nil && strings.Contains(c.Message, maintenanceUnknown)
	})
	if reservation.LifetimeActive(got) || !hasCondition(got, v1alpha1.ConditionMaintenance, metav1.ConditionTrue, v1alpha1.ReasonMaintenanceScheduled) {
		t.Errorf("in the window: %s, want not active and Maintenance kept Scheduled", describe(got))
	}

	// Known again: the extension is cut at the date, the Lifetime stays held.
	setPoolASliceCount(t, 1)
	nudge(t, short, "known")
	waitForAssignment(t, short, "the extension cut at the date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(from)
	})
	nudge(t, life, "known")
	got = waitForAssignment(t, life, "held by the maintenance again", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionLifetime)
		return c != nil && strings.Contains(c.Message, "is in maintenance from")
	})
	if reservation.LifetimeActive(got) {
		t.Errorf("activated on a card in maintenance: %s", describe(got))
	}
	if n := countEvents(t, life, corev1.EventTypeWarning, v1alpha1.EventMaintenanceScheduled); n != 1 {
		t.Errorf("MaintenanceScheduled events = %d, want 1", n)
	}
}

// setMaintenance writes spec.maintenance of the pool: card from date, or
// nothing when card is empty.
func setMaintenance(t *testing.T, pool, card string, from time.Time) {
	t.Helper()
	var v any
	if card != "" {
		v = []map[string]any{{"card": card, "from": from.UTC().Format(time.RFC3339)}}
	}
	patchPoolSpec(t, pool, map[string]any{"maintenance": v})
}

// clearMaintenance is the cleanup of the maintenance tests: no entry, and
// the status of the new generation written.
func clearMaintenance(t *testing.T, pool string) {
	t.Helper()
	setMaintenance(t, pool, "", time.Time{})
	waitGPUPool(t, pool, "the status of "+pool+" without maintenance", func(gp *v1alpha1.GPUPool) bool {
		return gp.Status.ObservedGeneration == gp.Generation && len(gp.Status.Maintenance) == 0
	})
}

// exactSelector waits for the claim of a request placed on a static pool
// (one exact request) and returns its selector.
func exactSelector(t *testing.T, ga *v1alpha1.GPUReservation) string {
	t.Helper()
	waitForAssignment(t, ga, "a claim", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation)
	})
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}
	return claim.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression
}

// TestMaintenanceLifecycle (Part B, maintenance mode): pool a republished as
// card GPU-A-0 cut 2 x 20Gi and card GPU-A-1 cut as one 20Gi slice. A
// one-hour reservation holds a slice of GPU-A-0; GPU-A-0 goes into
// maintenance in 30 minutes. The reservation is told (Scheduled, one
// event); the GPUPool lists its team and namespace; a new one-hour request
// rules GPU-A-0 out, a ten-minute one does not; a ten-minute reservation on
// GPU-A-0 extended to two hours ends at the date; another one-hour request
// waits NoCapacity with the maintenance hint once GPU-A-1 is taken. Moved to
// now, the reservation is InProgress after the requeue (one event), still
// Reserved. Cleared, it is Cleared (one event) and the waiting request
// places.
func TestMaintenanceLifecycle(t *testing.T) {
	held := staticDevice("gpu-0-mig-m0", testCardA, "20Gi")
	sibling := staticDevice("gpu-0-mig-m1", testCardA, "20Gi")
	other := staticDevice("gpu-1-mig-m0", "GPU-A-1", "20Gi")
	republishPoolA(t, held, sibling, other)
	waitGPUPool(t, testDeviceClass, "pool a published as static MIG", func(gp *v1alpha1.GPUPool) bool {
		return sizesAre(gp, "20Gi")
	})
	t.Cleanup(func() { clearMaintenance(t, testDeviceClass) })
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "maint-held", time.Hour, onPool(testDeviceClass, "20Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	reserved := reserveDevice(t, ga, testDriver, held.Name)

	from := time.Now().Add(30 * time.Minute).Truncate(time.Second)
	setMaintenance(t, testDeviceClass, testCardA, from)
	got := waitForAssignment(t, ga, "Maintenance True (Scheduled)", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionMaintenance, metav1.ConditionTrue, v1alpha1.ReasonMaintenanceScheduled)
	})
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != held.Name {
		t.Errorf("reservation on the card in maintenance: %s, want kept Reserved", describe(got))
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, v1alpha1.EventMaintenanceScheduled)
	waitGPUPool(t, testDeviceClass, "status.maintenance lists the team", func(gp *v1alpha1.GPUPool) bool {
		return len(gp.Status.Maintenance) == 1 && gp.Status.Maintenance[0].Card == testCardA && !gp.Status.Maintenance[0].Started &&
			gp.Status.Maintenance[0].Reservations == 1 && slices.Equal(gp.Status.Maintenance[0].Teams, []string{reserved.Status.Team}) &&
			slices.Equal(gp.Status.Maintenance[0].Namespaces, []string{ns})
	})

	// A request ending after the date rules the card out; one ending
	// before may take it (one claim waits for the scheduler at a time).
	long := createAssignment(t, ns, "maint-long", time.Hour, onPool(testDeviceClass, "20Gi"))
	t.Cleanup(func() { releaseAssignment(t, long) })
	if sel := exactSelector(t, long); !strings.Contains(sel, `"`+testCardA+`"`) {
		t.Errorf("a request ending after the date does not rule out %s: %s", testCardA, sel)
	}
	reserveDevice(t, long, testDriver, other.Name)
	short := createAssignment(t, ns, "maint-short", 10*time.Minute, onPool(testDeviceClass, "20Gi"))
	t.Cleanup(func() { releaseAssignment(t, short) })
	if sel := exactSelector(t, short); strings.Contains(sel, testCardA) {
		t.Errorf("a request ending before the date rules out %s: %s", testCardA, sel)
	}
	reserveDevice(t, short, testDriver, sibling.Name)

	// An extension across the date ends at the date.
	if err := updateAssignment(testCtx(t), short, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
	}); err != nil {
		t.Fatal(err)
	}
	cut := waitForAssignment(t, short, "the extension cut at the date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(from)
	})
	if c := meta.FindStatusCondition(cut.Status.Conditions, v1alpha1.ConditionMaintenance); c != nil && c.Status == metav1.ConditionTrue {
		t.Errorf("a reservation ending at the date is told: %+v", c)
	}
	releaseAssignment(t, short)

	// The only free slice is on the card in maintenance: a one-hour request
	// waits, told that a shorter one could use it.
	waiting := createAssignment(t, ns, "maint-waiting", time.Hour, onPool(testDeviceClass, "20Gi"))
	t.Cleanup(func() { releaseAssignment(t, waiting) })
	w := waitForAssignment(t, waiting, "NoCapacity", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNoCapacity)
	})
	if c := reservedCondition(w); !strings.Contains(c.Message, "1 free 20Gi device is on a card in maintenance from "+maintenanceDate(from)) {
		t.Errorf("NoCapacity message %q, want the maintenance hint", c.Message)
	}

	// The date comes: InProgress after the requeue, still running.
	setMaintenance(t, testDeviceClass, testCardA, time.Now().Add(3*time.Second))
	got = waitForAssignment(t, ga, "Maintenance True (InProgress)", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionMaintenance, metav1.ConditionTrue, v1alpha1.ReasonMaintenanceInProgress)
	})
	if got.Status.Phase != v1alpha1.PhaseReserved || !got.DeletionTimestamp.IsZero() {
		t.Errorf("reservation after the date: %s, want kept Reserved", describe(got))
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, v1alpha1.EventMaintenanceStarted)
	waitGPUPool(t, testDeviceClass, "status.maintenance started", func(gp *v1alpha1.GPUPool) bool {
		return len(gp.Status.Maintenance) == 1 && gp.Status.Maintenance[0].Started
	})

	// Cleared: the reservation is told, the waiting request places.
	setMaintenance(t, testDeviceClass, "", time.Time{})
	waitForAssignment(t, ga, "Maintenance False (Cleared)", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionMaintenance, metav1.ConditionFalse, v1alpha1.ReasonMaintenanceCleared)
	})
	waitForEvent(t, ga, corev1.EventTypeNormal, v1alpha1.EventMaintenanceCleared)
	if sel := exactSelector(t, waiting); strings.Contains(sel, testCardA) {
		t.Errorf("the waiting request still rules out %s: %s", testCardA, sel)
	}
	for reason, typ := range map[string]string{v1alpha1.EventMaintenanceStarted: corev1.EventTypeWarning, v1alpha1.EventMaintenanceCleared: corev1.EventTypeNormal} {
		if n := countEvents(t, ga, typ, reason); n != 1 {
			t.Errorf("%s events = %d, want 1", reason, n)
		}
	}
}

// TestMaintenanceWholeCards: on pool b in whole cards, a one-card request
// whose claim was made before GPU-B-1 went into maintenance gets a claim made
// again that rules GPU-B-1 out, and a new one rules it out from the start.
func TestMaintenanceWholeCards(t *testing.T) {
	wholeCardPoolB(t)
	t.Cleanup(func() { clearMaintenance(t, testPoolB) })
	ns := newNamespace(t, true)
	before := createAssignment(t, ns, "maint-whole-before", 2*time.Hour, cardsOnPoolB(1))
	t.Cleanup(func() { releaseAssignment(t, before) })
	waitForAssignment(t, before, "a claim", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation)
	})
	old, err := getClaim(testCtx(t), before)
	if err != nil {
		t.Fatal(err)
	}

	setMaintenance(t, testPoolB, testCardB1, time.Now().Add(time.Hour))
	eventually(t, waitTimeout, "the pending claim made again without "+testCardB1, func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, before)
		if err != nil {
			return false, err.Error()
		}
		sel := c.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression
		return c.UID != old.UID && strings.Contains(sel, `"`+testCardB1+`"`), sel
	})
	waitForEvent(t, before, corev1.EventTypeNormal, eventClaimRecreated)
	// One claim waits for the scheduler at a time.
	releaseAssignment(t, before)

	next := createAssignment(t, ns, "maint-whole-next", 2*time.Hour, cardsOnPoolB(1))
	t.Cleanup(func() { releaseAssignment(t, next) })
	if sel := exactSelector(t, next); !strings.Contains(sel, `"`+testCardB1+`"`) {
		t.Errorf("a whole-card request does not rule out %s: %s", testCardB1, sel)
	}
}
