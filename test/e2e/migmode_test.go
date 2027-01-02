//go:build e2e && !dynamic

// The MIG mode setting on the static cluster (decision 26): a setting that
// disagrees with what the drivers publish holds new reservations, and stops
// nothing.

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// poolMIG reports a GPUPool's status.migMode and its MIGModeMismatch
// condition (nil when absent).
func poolMIG(ctx context.Context, pool string) (string, *metav1.Condition, error) {
	var gp v1alpha1.GPUPool
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: pool}, &gp); err != nil {
		return "", nil, err
	}
	return gp.Status.MIGMode, meta.FindStatusCondition(gp.Status.Conditions, v1alpha1.ConditionMIGModeMismatch), nil
}

// waitPoolMIG waits until the pool's driver is detected as mode and its
// MIGModeMismatch condition has the status and reason.
func waitPoolMIG(t *testing.T, pool, mode string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	poll(t, 2*time.Minute, fmt.Sprintf("GPUPool %s migMode %s, MIGModeMismatch %s/%s", pool, mode, status, reason), func(ctx context.Context) (bool, string) {
		m, c, err := poolMIG(ctx, pool)
		if err != nil {
			return false, err.Error()
		}
		return m == mode && c != nil && c.Status == status && c.Reason == reason, fmt.Sprintf("migMode %q, condition %+v", m, c)
	})
}

// TestMIGModeMismatch: on the static cluster, migMode Dynamic with the
// acknowledgment closes the static pools to new reservations (their GPUPool
// condition MIGModeMismatch True SettingDynamic; a new reservation waits
// Pending with reason MIGModeMismatch and gets no claim), leaves the
// whole-GPU pool open (None fits both), and does not touch a running
// reservation. The setting is restored when the test ends (after a killed run
// or a -timeout panic the cleanup does not run: make sim-mode MODE=static
// restores it).
func TestMIGModeMismatch(t *testing.T) {
	requireAssignmentAPI(t)
	pool := waitFirstPoolFree(t)
	waitPoolMIG(t, pool, v1alpha1.MIGModeStatic, metav1.ConditionFalse, v1alpha1.MIGReasonAligned)
	ns := newTestNamespace(t, "mig-mismatch")
	joinTeam(t, ns)
	running := reserveOne(t, ns, "mig-running")
	claim := getClaim(t, running.Namespace, running.Status.ClaimName)

	// Registered first, so it runs once the keys are restored.
	t.Cleanup(func() { waitPoolMIG(t, pool, v1alpha1.MIGModeStatic, metav1.ConditionFalse, v1alpha1.MIGReasonAligned) })
	setParam(t, "migMode", "Dynamic")
	setParam(t, "migTechnologyPreviewAcknowledged", "true")
	waitPoolMIG(t, pool, v1alpha1.MIGModeStatic, metav1.ConditionTrue, v1alpha1.MIGReasonSettingDynamic)
	if !card.real { // a real card has no second pool, of whole GPUs
		waitPoolMIG(t, thirdPool, v1alpha1.MIGModeNone, metav1.ConditionFalse, v1alpha1.MIGReasonAligned)
	}

	ga := newAssignment(ns, "mig-new")
	createAssignment(t, ga)
	got := waitForAssignment(t, ga, time.Minute, "phase Pending, reason MIGModeMismatch", func(g *v1alpha1.GPUReservation) bool {
		reason, _ := reservedReason(g)
		return g.Status.Phase == v1alpha1.PhasePending && reason == v1alpha1.ReasonMIGModeMismatch
	})
	want := "pool " + pool + ": the cluster is set to Dynamic MIG but the driver publishes static MIG devices; " +
		"no new reservation on this pool until an administrator aligns the setting or the driver. Reservations already running are not affected."
	if _, msg := reservedReason(got); msg != want {
		t.Errorf("message %q, want %q", msg, want)
	}
	assertNoClaim(t, ga)

	// The running reservation is untouched.
	cur := waitForAssignment(t, running, 30*time.Second, "still Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
	if cur.Status.Device != running.Status.Device {
		t.Errorf("running reservation on %s, want %s", cur.Status.Device, running.Status.Device)
	}
	if after := getClaim(t, running.Namespace, running.Status.ClaimName); after.UID != claim.UID || after.Status.Allocation == nil {
		t.Errorf("running reservation's claim changed: %s, allocation %v", after.UID, after.Status.Allocation)
	}
}
