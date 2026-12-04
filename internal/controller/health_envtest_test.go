package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// TestCardHealthFlagsAndClears (Part B, card health): pool a republished as
// card GPU-A-0 cut 2 x 20Gi and card GPU-A-1 cut as one 20Gi slice. A 20Gi
// reservation holds GPU-A-0's first slice; the driver then taints the other
// slice of that card. The reservation stays Reserved on its claim and gets
// CardHealthy False (MemoryErrors) and one CardUnhealthy event; the GPUPool
// counts one unhealthy card; a 20Gi request whose claim was waiting for the
// scheduler before the fault gets its claim made again, ruling GPU-A-0 out.
// Once the taint is gone the condition is True (Recovered), with one
// CardRecovered event, and the GPUPool counts none. The driver changes the
// taint in place, without a new generation, as drivers do.
func TestCardHealthFlagsAndClears(t *testing.T) {
	held := staticDevice("gpu-0-mig-h0", testCardA, "20Gi")
	sibling := staticDevice("gpu-0-mig-h1", testCardA, "20Gi")
	other := staticDevice("gpu-1-mig-h0", "GPU-A-1", "20Gi")
	republishPoolA(t, held, sibling, other)
	waitGPUPool(t, testDeviceClass, "pool a published as static MIG", func(gp *v1alpha1.GPUPool) bool {
		return sizesAre(gp, "20Gi") && gp.Status.UnhealthyCards == 0
	})
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "health", time.Hour, onPool(testDeviceClass, "20Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	reserved := reserveDevice(t, ga, testDriver, held.Name)
	if meta.FindStatusCondition(reserved.Status.Conditions, v1alpha1.ConditionCardHealthy) != nil {
		t.Errorf("CardHealthy set on a healthy card: %+v", reserved.Status.Conditions)
	}
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}
	// A request whose claim waits for the scheduler (envtest has none).
	pending := createAssignment(t, ns, "health-pending", time.Hour, onPool(testDeviceClass, "20Gi"))
	t.Cleanup(func() { releaseAssignment(t, pending) })
	waitForAssignment(t, pending, "a claim waiting for allocation", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation)
	})
	before, err := getClaim(testCtx(t), pending)
	if err != nil {
		t.Fatal(err)
	}
	if expr := before.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression; strings.Contains(expr, `"`+testCardA+`"`) {
		t.Fatalf("the claim rules out %s before the fault: %s", testCardA, expr)
	}

	// The driver reports memory errors on the sibling slice, in place.
	tainted := sibling
	tainted.Taints = []resourcev1.DeviceTaint{{Key: testDriver + "/unhealthy", Value: "memoryErrors", Effect: resourcev1.DeviceTaintEffectNoSchedule}}
	s := updatePoolAInPlace(t, held, tainted, other)
	if !slicesCarryTaints(s) {
		t.Skip("DRA device taints are not served by this API server")
	}
	got := waitForAssignment(t, ga, "CardHealthy False (MemoryErrors)", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, v1alpha1.ReasonCardMemoryErrors)
	})
	if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionCardHealthy); c.Message != cardUnhealthyMessage(reserved.Status.ReadableDevice, inventory.HealthMemoryErrors, false) {
		t.Errorf("message %q", c.Message)
	}
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != held.Name || !got.DeletionTimestamp.IsZero() {
		t.Errorf("reservation on the unhealthy card: %s, want kept Reserved on %s", describe(got), held.Name)
	}
	if after, err := getClaim(testCtx(t), ga); err != nil || after.UID != claim.UID || after.Status.Allocation == nil {
		t.Errorf("claim after the fault: %v, want the same allocated claim", err)
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, v1alpha1.EventCardUnhealthy)
	waitGPUPool(t, testDeviceClass, "one unhealthy card", func(gp *v1alpha1.GPUPool) bool {
		c := meta.FindStatusCondition(gp.Status.Conditions, v1alpha1.PoolConditionCardsHealthy)
		return gp.Status.UnhealthyCards == 1 && c != nil && c.Status == metav1.ConditionFalse && strings.Contains(c.Message, testCardA)
	})

	// The waiting claim is made again and never lands on the unhealthy
	// card's free slice.
	waitForEvent(t, pending, corev1.EventTypeNormal, eventClaimRecreated)
	eventually(t, waitTimeout, "the waiting claim made again ruling out "+testCardA, func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, pending)
		if err != nil {
			return false, err.Error()
		}
		expr := c.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression
		return c.UID != before.UID && strings.Contains(expr, `"`+testCardA+`"`), expr
	})

	// The taint goes, in place: healthy again.
	updatePoolAInPlace(t, held, sibling, other)
	waitForAssignment(t, ga, "CardHealthy True (Recovered)", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionCardHealthy, metav1.ConditionTrue, v1alpha1.ReasonCardRecovered)
	})
	waitForEvent(t, ga, corev1.EventTypeNormal, v1alpha1.EventCardRecovered)
	for typ, reason := range map[string]string{corev1.EventTypeWarning: v1alpha1.EventCardUnhealthy, corev1.EventTypeNormal: v1alpha1.EventCardRecovered} {
		if n := countEvents(t, ga, typ, reason); n != 1 {
			t.Errorf("%s events = %d, want 1", reason, n)
		}
	}
	waitGPUPool(t, testDeviceClass, "no unhealthy card", func(gp *v1alpha1.GPUPool) bool {
		return gp.Status.UnhealthyCards == 0 && meta.IsStatusConditionTrue(gp.Status.Conditions, v1alpha1.PoolConditionCardsHealthy)
	})
}

// updatePoolAInPlace replaces the devices of pool a's slice without a new
// generation, as a driver updates its taints, and returns the slice as stored.
func updatePoolAInPlace(t *testing.T, devs ...resourcev1.Device) *resourcev1.ResourceSlice {
	t.Helper()
	var s resourcev1.ResourceSlice
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		if err := k8sClient.Get(testCtx(t), client.ObjectKey{Name: testDriver + "-" + testSlicePool}, &s); err != nil {
			return err
		}
		s.Spec.Devices = devs
		return k8sClient.Update(testCtx(t), &s)
	})
	if err != nil {
		t.Fatalf("update the slice of pool a in place: %v", err)
	}
	return &s
}

// slicesCarryTaints reports whether a device of the slice kept its taints.
func slicesCarryTaints(s *resourcev1.ResourceSlice) bool {
	for _, d := range s.Spec.Devices {
		if len(d.Taints) > 0 {
			return true
		}
	}
	return false
}
