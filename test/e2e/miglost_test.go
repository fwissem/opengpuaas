//go:build e2e && !dynamic

// The MIG layout lost after a reboot or a preemption (real-GPU test 7.7),
// on the simulated driver's static MIG base (make sim-mode MODE=static).

package e2e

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

// TestMIGLayoutLostAfterReboot: pool b's card 0 stops publishing every slice
// (UNHEALTHY_CARDS 0=gone, as a node that went down), then comes back cut
// differently (MIG_LAYOUT 20Gi,20Gi,40Gi;80Gi, as an administrator re-cuts it
// after the reboot). The 40Gi reservation held on card 0 is flagged
// DevicePublished False when the card goes, stays flagged when it returns
// (the device it holds is not what the card publishes now), is kept with its
// claim, and its renewal is not applied. The team's quota in pool b is 40Gi,
// all of it held by the flagged reservation: a second 40Gi request of the
// team waits, Pending with QuotaHeldByUnpublished, instead of failing
// OverQuota (decision 71, real-GPU finding S17). The flagged reservation is
// then deleted (a flagged reservation can be released) and the waiting
// request is reserved. The driver's settings are restored when the
// test ends (after a killed run make sim-mode MODE=static restores them).
//
// What it exercises: the controller's reaction to slices that vanish and
// return with another layout, through the simulated driver's real
// republication. What it does not: the simulated driver cannot give a device
// a new name from a test, so the returning card differs by what its devices
// carry (the memory behind a name) and not by the names alone; the names-only
// case (new names, same card) runs in the controller's envtest
// TestMIGLayoutLostAfterRebootStaysFlagged. A resource pool whose slices
// all vanish with its Node (a preemption, decision 49) is not covered here:
// it would mean deleting a node of the development cluster; it runs in the
// controller's envtest TestPreemptedNodeFlagged (see docs/real-gpu-test.md
// 7.7). With the Node still there the controller leaves the flag as it is
// until the driver publishes again. It restarts the driver four times
// (about 4 to 8 minutes): it runs serially, with the other scenarios that do.
func TestMIGLayoutLostAfterReboot(t *testing.T) {
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	waitPoolBSizes(t, "40Gi,80Gi")
	ns := newTestNamespace(t, "mig-lost")
	joinTeam(t, ns)
	// The namespace is its own team (joinTeam): 40Gi in pool b, one slice.
	setTeamPools(t, ns, quotaPool(secondPool, "40Gi"))
	ga := newAssignment(ns, "lost")
	ga.Spec.Pool, ga.Spec.Memory = secondPool, sliceOf("40Gi")
	createAssignment(t, ga)
	held := waitReserved(t, ga)
	t.Logf("40Gi held on %s", held.Status.Device)
	claim := getClaim(t, ns, held.Status.ClaimName)

	var cm corev1.ConfigMap
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: simNamespace, Name: "sim-driver-b-config"}, &cm); err != nil {
		t.Fatalf("read the settings of pool b: %v", err)
	}
	layout, healthy := cm.Data["MIG_LAYOUT"], cm.Data["UNHEALTHY_CARDS"]

	// The node goes down: no slice of card 0 is published. (setSimHealth
	// restores the health setting and waits for the sizes at the end.)
	setSimHealth(t, "0=gone")
	waitCardGone(t, 0)
	waitPoolBSizes(t, "80Gi")
	// Registered after setSimHealth's cleanup, so it runs first: the layout is
	// back before the cards are.
	t.Cleanup(func() {
		setSimLayout(t, layout)
		waitSimRestarted(t)
		// With the cards back (the health cleanup has nothing left to wait
		// for then) the next scenario starts on the sizes it expects.
		var now corev1.ConfigMap
		err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: simNamespace, Name: "sim-driver-b-config"}, &now)
		if err == nil && now.Data["UNHEALTHY_CARDS"] == healthy {
			waitPoolBSizes(t, "40Gi,80Gi")
		}
	})
	waitForAssignment(t, ga, 3*time.Minute, "DevicePublished False", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionDevicePublished)
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonDeviceNotPublished
	})

	// The card is back, cut differently.
	setSimLayout(t, "20Gi,20Gi,40Gi;80Gi")
	waitSimRestarted(t)
	setSimSetting(t, "UNHEALTHY_CARDS", healthy)
	waitSimRestarted(t)
	waitPoolBSizes(t, "20Gi,40Gi,80Gi")

	// The flag must stay: watch it for a while after the card is back.
	var got *v1alpha1.GPUReservation
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Second) {
		got = waitForAssignment(t, ga, time.Minute, "the reservation read", func(*v1alpha1.GPUReservation) bool { return true })
		if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionDevicePublished); c == nil || c.Status != metav1.ConditionFalse {
			t.Fatalf("DevicePublished %+v after card 0 came back with another layout, want it False", c)
		}
	}
	c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionDevicePublished)
	if !strings.Contains(c.Message, "is no longer published by the driver (a re-cut or a card fault); the reservation is kept and counted until you delete it") {
		t.Errorf("DevicePublished message %q", c.Message)
	}
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != held.Status.Device {
		t.Errorf("flagged reservation: phase %s on %s, want kept Reserved on %s", got.Status.Phase, got.Status.Device, held.Status.Device)
	}
	if after := getClaim(t, ns, held.Status.ClaimName); after.UID != claim.UID || after.Status.Allocation == nil {
		t.Errorf("claim changed: %s, allocation %v; want the same, kept", after.UID, after.Status.Allocation)
	}
	renewRefused(t, ga)

	// Over the quota only because of the flagged reservation: it waits.
	waits := newAssignment(ns, "waits")
	waits.Spec.Pool, waits.Spec.Memory = secondPool, sliceOf("40Gi")
	createAssignment(t, waits)
	t.Cleanup(func() { deleteAssignment(t, waits) })
	w := waitForAssignment(t, waits, 2*time.Minute, "waits Pending QuotaHeldByUnpublished", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && condition(g, v1alpha1.ConditionReserved,
			metav1.ConditionFalse, v1alpha1.ReasonQuotaHeldByUnpublished)
	})
	if msg := conditionMessage(w, v1alpha1.ConditionReserved); !strings.Contains(msg, ns+"/"+ga.Name) {
		t.Errorf("QuotaHeldByUnpublished message %q does not name %s/%s", msg, ns, ga.Name)
	}
	if w.Status.ClaimName != "" {
		if err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: ns, Name: w.Status.ClaimName},
			&resourcev1.ResourceClaim{}); err == nil {
			t.Errorf("claim %s exists for a request waiting for quota", w.Status.ClaimName)
		}
	}

	// The flagged reservation deleted, the waiting request goes ahead.
	deleteAssignment(t, ga)
	waitReserved(t, waits)
}
