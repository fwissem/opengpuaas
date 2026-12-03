package controller

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestCardHealthFlagsAndClears (Part B, card health): pool a republished as
// card GPU-A-0 cut 2 x 20Gi and card GPU-A-1 cut as one 20Gi slice. A 20Gi
// reservation holds GPU-A-0's first slice; the driver then taints the other
// slice of that card. The reservation stays Reserved on its claim and gets
// CardHealthy False (MemoryErrors) and one CardUnhealthy event; the GPUPool
// counts one unhealthy card; a new 20Gi request rules GPU-A-0 out of its
// claim. Once the taint is gone the condition is True (Recovered), with one
// CardRecovered event, and the GPUPool counts none.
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

	// The driver reports memory errors on the sibling slice.
	tainted := sibling
	tainted.Taints = []resourcev1.DeviceTaint{{Key: testDriver + "/unhealthy", Value: "memoryErrors", Effect: resourcev1.DeviceTaintEffectNoSchedule}}
	if err := setPoolASlice(testCtx(t), []resourcev1.Device{held, tainted, other}); err != nil {
		t.Fatal(err)
	}
	var s resourcev1.ResourceSlice
	if err := k8sClient.Get(testCtx(t), client.ObjectKey{Name: testDriver + "-" + testSlicePool}, &s); err != nil {
		t.Fatal(err)
	}
	if !slicesCarryTaints(&s) {
		t.Skip("DRA device taints are not served by this API server")
	}
	got := waitForAssignment(t, ga, "CardHealthy False (MemoryErrors)", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, v1alpha1.ReasonCardMemoryErrors)
	})
	if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionCardHealthy); c.Message != cardUnhealthyMessage(reserved.Status.ReadableDevice, c.Reason) {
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

	// A new 20Gi request never lands on the unhealthy card's free slice.
	next := createAssignment(t, ns, "health-next", time.Hour, onPool(testDeviceClass, "20Gi"))
	t.Cleanup(func() { releaseAssignment(t, next) })
	waitForAssignment(t, next, "a claim", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation)
	})
	nextClaim, err := getClaim(testCtx(t), next)
	if err != nil {
		t.Fatal(err)
	}
	if expr := nextClaim.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression; !strings.Contains(expr, `"`+testCardA+`"`) {
		t.Errorf("the claim does not rule out %s: %s", testCardA, expr)
	}

	// The taint goes: healthy again.
	if err := setPoolASlice(testCtx(t), []resourcev1.Device{held, sibling, other}); err != nil {
		t.Fatal(err)
	}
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

// slicesCarryTaints reports whether a device of the slice kept its taints.
func slicesCarryTaints(s *resourcev1.ResourceSlice) bool {
	for _, d := range s.Spec.Devices {
		if len(d.Taints) > 0 {
			return true
		}
	}
	return false
}
