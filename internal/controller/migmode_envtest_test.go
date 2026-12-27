package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// TestOpenGPUaaSDynamicNeedsAcknowledgment pins the CRD rule of spec.mig, by
// dry run: Dynamic MIG is a Technology Preview, accepted only with
// technologyPreviewAcknowledged; Static is the default.
func TestOpenGPUaaSDynamicNeedsAcknowledgment(t *testing.T) {
	for _, c := range []struct {
		name     string
		mig      v1alpha1.OpenGPUaaSMIG
		ok       bool
		wantMode string // the mode stored, when ok
		message  string // in the refusal, when not ok
	}{
		{name: "default", ok: true, wantMode: "Static"},
		{name: "static", mig: v1alpha1.OpenGPUaaSMIG{Mode: "Static"}, ok: true, wantMode: "Static"},
		{name: "static acknowledged", mig: v1alpha1.OpenGPUaaSMIG{Mode: "Static", TechnologyPreviewAcknowledged: true}, ok: true, wantMode: "Static"},
		{name: "dynamic acknowledged", mig: v1alpha1.OpenGPUaaSMIG{Mode: "Dynamic", TechnologyPreviewAcknowledged: true}, ok: true, wantMode: "Dynamic"},
		{name: "dynamic not acknowledged", mig: v1alpha1.OpenGPUaaSMIG{Mode: "Dynamic"},
			message: "Dynamic MIG is a Technology Preview, not for production"},
		{name: "another mode", mig: v1alpha1.OpenGPUaaSMIG{Mode: "Mixed"}, message: "Unsupported value"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cr := &v1alpha1.OpenGPUaaS{
				ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName},
				Spec:       v1alpha1.OpenGPUaaSSpec{Pools: []string{testDeviceClass}, MIG: c.mig},
			}
			err := adminClient.Create(testCtx(t), cr, client.DryRunAll)
			switch {
			case c.ok && err != nil:
				t.Fatalf("refused: %v", err)
			case c.ok && cr.Spec.MIG.Mode != c.wantMode:
				t.Errorf("mode %q, want %q", cr.Spec.MIG.Mode, c.wantMode)
			case !c.ok && (!apierrors.IsInvalid(err) || !strings.Contains(err.Error(), c.message)):
				t.Errorf("%v, want refused as invalid with %q", err, c.message)
			}
		})
	}
}

// reserveDevice takes an assignment to Reserved on the given device of the
// driver's resource pool testSlicePool, playing the scheduler.
func reserveDevice(t *testing.T, ga *v1alpha1.GPUReservation, driver, device string) *v1alpha1.GPUReservation {
	t.Helper()
	pod := waitForPod(t, ga)
	allocateDevice(t, ga, pod, driver, testSlicePool, device)
	waitForPodGone(t, ga)
	removeEntry(t, ga, pod.UID)
	return waitForAssignment(t, ga, "phase Reserved on "+device, func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Device == device && len(g.Status.Consumers) == 0
	})
}

// waitMIGMismatch waits until the new reservation waits with MIGModeMismatch
// and the message of design section 3, with one Warning event and no claim.
func waitMIGMismatch(t *testing.T, ga *v1alpha1.GPUReservation, why string) {
	t.Helper()
	want := migMismatchMessage(ga.Spec.Pool, why)
	got := waitForAssignment(t, ga, "Pending, MIGModeMismatch", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonMIGModeMismatch)
	})
	if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved); c.Message != want {
		t.Errorf("message %q, want %q", c.Message, want)
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, v1alpha1.ReasonMIGModeMismatch)
	if n := countEvents(t, ga, corev1.EventTypeWarning, v1alpha1.ReasonMIGModeMismatch); n != 1 {
		t.Errorf("MIGModeMismatch events = %d, want 1", n)
	}
	assertNoClaim(t, ga)
}

// poolMismatch reports the GPUPool's detected mode and condition.
func poolMismatch(mode, reason string, mismatch bool) func(*v1alpha1.GPUPool) bool {
	return func(gp *v1alpha1.GPUPool) bool {
		c := meta.FindStatusCondition(gp.Status.Conditions, v1alpha1.ConditionMIGModeMismatch)
		return gp.Status.MIGMode == mode && c != nil && c.Reason == reason && (c.Status == metav1.ConditionTrue) == mismatch
	}
}

// TestMIGModeMismatchHoldsNewReservations: in both directions a setting that
// disagrees with what a pool's driver publishes holds new reservations on the
// pool (Pending, MIGModeMismatch, the GPUPool's condition True), while one
// already running keeps its claim and can be renewed; aligning the setting
// releases the waiting one. Capacity follows the driver, never the setting.
func TestMIGModeMismatchHoldsNewReservations(t *testing.T) {
	t.Run("static setting, dynamic driver", func(t *testing.T) {
		ns := newNamespace(t, true)
		running := createAssignment(t, ns, "mig-running", time.Hour, onPoolB)
		t.Cleanup(func() { releaseAssignment(t, running) })
		before := reserveDevice(t, running, testDriverB, "gpu-0-partition-0")
		claim, err := getClaim(testCtx(t), running)
		if err != nil {
			t.Fatal(err)
		}

		setMIGMode(t, inventory.ModeStatic)
		waitGPUPool(t, testPoolB, "pool b Dynamic, MIGModeMismatch True SettingStatic",
			poolMismatch("Dynamic", v1alpha1.MIGReasonSettingStatic, true))
		waitGPUPool(t, testDeviceClass, "pool a (plain devices) not gated", poolMismatch("None", v1alpha1.MIGReasonAligned, false))

		rejected := rejections(t, v1alpha1.ReasonMIGModeMismatch)
		ga := createAssignment(t, ns, "mig-new", time.Hour, onPoolB)
		t.Cleanup(func() { releaseAssignment(t, ga) })
		waitMIGMismatch(t, ga, "the cluster is set to Static MIG but the driver publishes dynamic MIG devices")
		eventually(t, waitTimeout, "one MIGModeMismatch rejection counted", func(context.Context) (bool, string) {
			d := rejections(t, v1alpha1.ReasonMIGModeMismatch) - rejected
			return d == 1, fmt.Sprintf("delta %v", d)
		})

		// The running one: untouched, and its renewal is allowed.
		if err := updateAssignment(testCtx(t), running, func(g *v1alpha1.GPUReservation) {
			g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
		}); err != nil {
			t.Fatal(err)
		}
		want := heldDurationAnchor(t, before).Add(2 * time.Hour)
		got := waitForAssignment(t, running, "renewed to first hold + 2h", func(g *v1alpha1.GPUReservation) bool {
			return g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(want)
		})
		if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != before.Status.Device {
			t.Errorf("running reservation: %s, want Reserved on %s", describe(got), before.Status.Device)
		}
		if after, err := getClaim(testCtx(t), running); err != nil || after.UID != claim.UID || after.Status.Allocation == nil {
			t.Errorf("running reservation's claim: %v, want the same allocated claim", err)
		}

		// Aligned again: the waiting one is placed.
		setMIGMode(t, inventory.ModeDynamic)
		waitForAssignment(t, ga, "a claim once the setting is Dynamic", func(g *v1alpha1.GPUReservation) bool {
			return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation)
		})
	})

	t.Run("dynamic setting, static driver", func(t *testing.T) {
		republishPoolA(t,
			staticDevice("gpu-0-mig-0", testCardA, "20Gi"),
			staticDevice("gpu-0-mig-1", testCardA, "20Gi"))
		setMIGMode(t, inventory.ModeDynamic)
		waitGPUPool(t, testDeviceClass, "pool a Static, MIGModeMismatch True SettingDynamic",
			poolMismatch("Static", v1alpha1.MIGReasonSettingDynamic, true))
		waitGPUPool(t, testPoolB, "pool b aligned", poolMismatch("Dynamic", v1alpha1.MIGReasonAligned, false))

		ns := newNamespace(t, true)
		ga := createAssignment(t, ns, "mig-dyn", time.Hour, onPool(testDeviceClass, "20Gi"))
		t.Cleanup(func() { releaseAssignment(t, ga) })
		waitMIGMismatch(t, ga, "the cluster is set to Dynamic MIG but the driver publishes static MIG devices")

		setMIGMode(t, inventory.ModeStatic)
		waitForAssignment(t, ga, "a claim once the setting is Static", func(g *v1alpha1.GPUReservation) bool {
			return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation)
		})
	})
}

// TestMixedDriverGated: a driver that publishes a whole GPU beside MIG
// devices of the same card (what a dynamic driver looks like when the API
// server dropped its counters) is Mixed and gated whatever the setting: no
// overlapping slice is offered.
func TestMixedDriverGated(t *testing.T) {
	whole := testDevice("gpu-0", testModelA, testCardA, "80Gi")
	whole.Attributes["type"] = resourcev1.DeviceAttribute{StringValue: ptr.To("gpu")}
	republishPoolA(t, whole, staticDevice("gpu-0-mig-0", testCardA, "40Gi"), staticDevice("gpu-0-mig-1", testCardA, "40Gi"))
	waitGPUPool(t, testDeviceClass, "pool a Mixed, MIGModeMismatch True Mixed", poolMismatch("Mixed", v1alpha1.MIGReasonMixed, true))

	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "mig-mixed", time.Hour, onPool(testDeviceClass, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	waitMIGMismatch(t, ga, "the cluster is set to Static MIG but the driver publishes static and dynamic MIG devices at once")
}

// TestDevicePublishedFlagged: a static layout republished with another
// layout (the reserved slice gone) flags the reservation DevicePublished
// False with the message of design section 3; the claim and the reservation
// are kept, nothing is placed again, the pool's sizes are recomputed, and a
// renewal is refused.
func TestDevicePublishedFlagged(t *testing.T) {
	republishPoolA(t,
		staticDevice("gpu-0-mig-0", testCardA, "20Gi"),
		staticDevice("gpu-0-mig-1", testCardA, "20Gi"),
		staticDevice("gpu-1-mig-0", "GPU-A-1", "40Gi"))
	waitGPUPool(t, testDeviceClass, "pool a published as static MIG", func(gp *v1alpha1.GPUPool) bool {
		return sizesAre(gp, "20Gi", "40Gi")
	})
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "mig-flagged", time.Hour, onPool(testDeviceClass, "20Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	reserved := reserveDevice(t, ga, testDriver, "gpu-0-mig-0")
	if meta.FindStatusCondition(reserved.Status.Conditions, v1alpha1.ConditionDevicePublished) != nil {
		t.Errorf("DevicePublished set on a published device: %+v", reserved.Status.Conditions)
	}
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}

	// An administrator re-cuts card GPU-A-0 as 2 x 40Gi and restarts the driver.
	if err := setPoolASlice(testCtx(t), []resourcev1.Device{
		staticDevice("gpu-0-mig-2", testCardA, "40Gi"),
		staticDevice("gpu-0-mig-3", testCardA, "40Gi"),
		staticDevice("gpu-1-mig-0", "GPU-A-1", "40Gi"),
	}); err != nil {
		t.Fatal(err)
	}
	waitGPUPool(t, testDeviceClass, "sizes recomputed: 40Gi", func(gp *v1alpha1.GPUPool) bool { return sizesAre(gp, "40Gi") })
	got := waitForAssignment(t, ga, "DevicePublished False", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionDevicePublished, metav1.ConditionFalse, v1alpha1.ReasonDeviceNotPublished)
	})
	c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionDevicePublished)
	if want := devicePublishedMessage(reserved.Status.ReadableDevice); c.Message != want || !strings.Contains(c.Message, "is no longer published by the driver") {
		t.Errorf("message %q, want %q", c.Message, want)
	}
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != "gpu-0-mig-0" || !got.DeletionTimestamp.IsZero() {
		t.Errorf("flagged reservation: %s, want kept Reserved on gpu-0-mig-0", describe(got))
	}
	if after, err := getClaim(testCtx(t), ga); err != nil || after.UID != claim.UID || after.Status.Allocation == nil ||
		after.Status.Allocation.Devices.Results[0].Device != "gpu-0-mig-0" {
		t.Errorf("claim after the re-cut: %v, want the same claim, still naming gpu-0-mig-0", err)
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, v1alpha1.ReasonDeviceNotPublished)
	eventually(t, waitTimeout, metricReservationsNotPublished+" of pool a is 1", func(context.Context) (bool, string) {
		for _, m := range gather(t)[metricReservationsNotPublished].GetMetric() {
			if labelValue(m, "pool") == testDeviceClass {
				return m.GetGauge().GetValue() == 1, fmt.Sprint(m.GetGauge().GetValue())
			}
		}
		return false, "no series for pool a"
	})

	// A renewal is refused while the device is not published.
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 3 * time.Hour}
	}); err != nil {
		t.Fatal(err)
	}
	after := waitForAssignment(t, ga, "the extension observed", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ObservedGeneration == g.Generation
	})
	if !after.Status.ExpiresAt.Equal(got.Status.ExpiresAt) {
		t.Errorf("expiresAt %v after an extension, want %v kept: no renewal while the device is not published", after.Status.ExpiresAt, got.Status.ExpiresAt)
	}
	if n := countEvents(t, ga, corev1.EventTypeNormal, v1alpha1.ReasonRenewed); n != 0 {
		t.Errorf("Renewed events = %d, want 0", n)
	}
}

// TestMIGLayoutLostAfterRebootStaysFlagged: after a reboot or a preemption
// every slice of a card disappears and the card comes back with new device
// names. The reservation is flagged DevicePublished False when the card goes,
// stays flagged when it returns under other names (the name it holds is not
// among them), is kept with its claim, and is not renewed.
func TestMIGLayoutLostAfterRebootStaysFlagged(t *testing.T) {
	republishPoolA(t,
		staticDevice("gpu-0-mig-0", testCardA, "20Gi"),
		staticDevice("gpu-0-mig-1", testCardA, "20Gi"),
		staticDevice("gpu-1-mig-0", "GPU-A-1", "40Gi"))
	waitGPUPool(t, testDeviceClass, "pool a published as static MIG", func(gp *v1alpha1.GPUPool) bool {
		return sizesAre(gp, "20Gi", "40Gi")
	})
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "mig-lost", time.Hour, onPool(testDeviceClass, "20Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	reserved := reserveDevice(t, ga, testDriver, "gpu-0-mig-0")
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}

	// The node goes down: no slice of card 0 is published.
	other := staticDevice("gpu-1-mig-0", "GPU-A-1", "40Gi")
	if err := setPoolASlice(testCtx(t), []resourcev1.Device{other}); err != nil {
		t.Fatal(err)
	}
	waitGPUPool(t, testDeviceClass, "sizes recomputed: card 0 gone", func(gp *v1alpha1.GPUPool) bool { return sizesAre(gp, "40Gi") })
	waitForAssignment(t, ga, "DevicePublished False", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionDevicePublished, metav1.ConditionFalse, v1alpha1.ReasonDeviceNotPublished)
	})

	// It is back, the layout cut again, with new device names.
	if err := setPoolASlice(testCtx(t), []resourcev1.Device{
		staticDevice("gpu-0-mig-7", testCardA, "20Gi"),
		staticDevice("gpu-0-mig-8", testCardA, "20Gi"),
		other,
	}); err != nil {
		t.Fatal(err)
	}
	waitGPUPool(t, testDeviceClass, "card 0 published again", func(gp *v1alpha1.GPUPool) bool { return sizesAre(gp, "20Gi", "40Gi") })
	consistently(t, 3*time.Second, "still DevicePublished False, kept Reserved on its old device", func(ctx context.Context) string {
		g, err := getAssignment(ctx, ga)
		switch {
		case err != nil:
			return err.Error()
		case !hasCondition(g, v1alpha1.ConditionDevicePublished, metav1.ConditionFalse, v1alpha1.ReasonDeviceNotPublished),
			g.Status.Phase != v1alpha1.PhaseReserved, g.Status.Device != reserved.Status.Device, !g.DeletionTimestamp.IsZero():
			return describe(g)
		}
		return ""
	})
	if after, err := getClaim(testCtx(t), ga); err != nil || after.UID != claim.UID || after.Status.Allocation == nil {
		t.Errorf("claim after the card returned: %v, want the same, still allocated", err)
	}

	// Not renewable.
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 3 * time.Hour}
	}); err != nil {
		t.Fatal(err)
	}
	after := waitForAssignment(t, ga, "the extension observed", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ObservedGeneration == g.Generation
	})
	if !after.Status.ExpiresAt.Equal(reserved.Status.ExpiresAt) {
		t.Errorf("expiresAt %v after an extension, want %v kept", after.Status.ExpiresAt, reserved.Status.ExpiresAt)
	}
	if n := countEvents(t, ga, corev1.EventTypeNormal, v1alpha1.ReasonRenewed); n != 0 {
		t.Errorf("Renewed events = %d, want 0", n)
	}

	// Positive control: the flag was kept because the name is not published,
	// not because the controller does not react to slice changes. With the
	// original names back it clears.
	if err := setPoolASlice(testCtx(t), []resourcev1.Device{
		staticDevice("gpu-0-mig-0", testCardA, "20Gi"),
		staticDevice("gpu-0-mig-1", testCardA, "20Gi"),
		other,
	}); err != nil {
		t.Fatal(err)
	}
	waitForAssignment(t, ga, "DevicePublished True with the original names", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionDevicePublished, metav1.ConditionTrue, v1alpha1.ReasonDevicePublished)
	})
}

// TestPreemptedNodeFlagged (decision 49): a spot preemption deletes the node
// and its slices. While the slices alone are gone (a driver restarting, or
// the node about to go) nothing changes; once the Node is gone too the
// reservation is flagged DevicePublished False naming the node, its card
// Gone, with no slice event to requeue it (nodeRecheck), kept Reserved with
// its claim, and not renewed. The suite's allocations name the resource
// pool as the node (allocateThrough): with the slices gone, status.node is
// read from the allocation, so that is the Node.
func TestPreemptedNodeFlagged(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: testSlicePool}}
	if err := adminClient.Create(testCtx(t), node); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := client.IgnoreNotFound(adminClient.Delete(ctx, node)); err != nil {
			t.Errorf("delete node %s: %v", node.Name, err)
		}
		for _, s := range poolBSlices() {
			if err := k8sClient.Create(ctx, s); err != nil && !apierrors.IsAlreadyExists(err) {
				t.Errorf("restore slice %s: %v", s.Name, err)
			}
		}
		waitGPUPool(t, testPoolB, "pool b's sizes back to 40Gi and 80Gi", func(gp *v1alpha1.GPUPool) bool {
			return sizesAre(gp, "40Gi", "80Gi")
		})
	})
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "node-gone", time.Hour, onPoolB)
	t.Cleanup(func() { releaseAssignment(t, ga) })
	reserved := reserveDevice(t, ga, testDriverB, "gpu-1-partition-0")
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}

	// The slices go first; the Node is still there.
	for _, s := range poolBSlices() {
		if err := k8sClient.Delete(testCtx(t), s); err != nil {
			t.Fatal(err)
		}
	}
	consistently(t, 3*time.Second, "slices gone, node there: nothing flagged", func(ctx context.Context) string {
		g, err := getAssignment(ctx, ga)
		switch {
		case err != nil:
			return err.Error()
		case meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionDevicePublished) != nil,
			meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionCardHealthy) != nil,
			g.Status.Phase != v1alpha1.PhaseReserved:
			return describe(g)
		}
		return ""
	})

	// The Node goes: no event of a slice tells, the recheck does.
	if err := adminClient.Delete(testCtx(t), node); err != nil {
		t.Fatal(err)
	}
	want := nodeGoneMessage(node.Name, reserved.Status.ReadableDevice)
	var got *v1alpha1.GPUReservation
	eventually(t, nodeRecheck+waitTimeout, "DevicePublished False, the node gone", func(ctx context.Context) (bool, string) {
		g, err := getAssignment(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		got = g
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionDevicePublished)
		return c != nil && c.Status == metav1.ConditionFalse && c.Message == want, describe(g)
	})
	if !hasCondition(got, v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, v1alpha1.ReasonCardGone) {
		t.Errorf("CardHealthy %+v, want False Gone", meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionCardHealthy))
	}
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Node != node.Name || !got.DeletionTimestamp.IsZero() {
		t.Errorf("flagged reservation: %s, want kept Reserved on %s", describe(got), node.Name)
	}
	if after, err := getClaim(testCtx(t), ga); err != nil || after.UID != claim.UID || after.Status.Allocation == nil {
		t.Errorf("claim after the node went: %v, want the same, still allocated", err)
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, v1alpha1.ReasonDeviceNotPublished)

	// Not renewable.
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 3 * time.Hour}
	}); err != nil {
		t.Fatal(err)
	}
	after := waitForAssignment(t, ga, "the extension observed", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ObservedGeneration == g.Generation
	})
	if !after.Status.ExpiresAt.Equal(reserved.Status.ExpiresAt) {
		t.Errorf("expiresAt %v after an extension, want %v kept", after.Status.ExpiresAt, reserved.Status.ExpiresAt)
	}
	if n := countEvents(t, ga, corev1.EventTypeNormal, v1alpha1.ReasonRenewed); n != 0 {
		t.Errorf("Renewed events = %d, want 0", n)
	}
}

// replacementNode is the node that replaces the suite's node in
// TestNodeReplacedFlaggedHoldQuota: pool b's slices under its name.
const replacementNode = "replacement-node"

// replacementSlices are pool b's slices published by replacementNode, a
// resource pool of its own, as the driver of a new node publishes them.
func replacementSlices() []*resourcev1.ResourceSlice {
	out := poolBSlices()
	for _, s := range out {
		s.Name += "-replacement"
		s.Spec.Pool.Name = replacementNode
		s.Spec.NodeName = ptr.To(replacementNode)
	}
	return out
}

// waitQuotaHeldByUnpublished waits until the request waits, Pending with
// QuotaHeldByUnpublished and a message holding every part, with no claim.
func waitQuotaHeldByUnpublished(t *testing.T, ga *v1alpha1.GPUReservation, parts ...string) {
	t.Helper()
	got := waitForAssignment(t, ga, "Pending, reason QuotaHeldByUnpublished", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonQuotaHeldByUnpublished)
	})
	for _, p := range parts {
		if !strings.Contains(reservedMessage(got), p) {
			t.Errorf("message %q does not contain %q", reservedMessage(got), p)
		}
	}
	assertNoClaim(t, ga)
}

// TestNodeReplacedFlaggedHoldQuota (decision 71, real-GPU finding S17): a
// team's quota is full with two reservations on a node that a preemption
// replaced (its slices and its Node gone, the claims still allocated on its
// resource pool, the reservations flagged), and a new node publishes the
// same devices under another resource pool. A request of the team over the
// quota only because of the flagged reservations waits, Pending with
// QuotaHeldByUnpublished and no claim, instead of failing OverQuota; one is
// admitted when a flagged reservation is deleted; and when the old node
// comes back with the old claims still allocated, the flagged reservation
// counts as live again and the request still waiting fails OverQuota: the
// team never holds more than its quota.
func TestNodeReplacedFlaggedHoldQuota(t *testing.T) {
	serializeOff(t)
	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testPoolB, "80Gi"))
	ns := namespaceOfTeam(t, team)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: testSlicePool}}
	if err := adminClient.Create(testCtx(t), node); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := client.IgnoreNotFound(adminClient.Delete(ctx, node)); err != nil {
			t.Errorf("delete node %s: %v", node.Name, err)
		}
		for _, s := range replacementSlices() {
			if err := client.IgnoreNotFound(k8sClient.Delete(ctx, s)); err != nil {
				t.Errorf("delete slice %s: %v", s.Name, err)
			}
		}
		for _, s := range poolBSlices() {
			if err := k8sClient.Create(ctx, s); err != nil && !apierrors.IsAlreadyExists(err) {
				t.Errorf("restore slice %s: %v", s.Name, err)
			}
		}
		waitGPUPool(t, testPoolB, "pool b's sizes back to 40Gi and 80Gi", func(gp *v1alpha1.GPUPool) bool {
			return sizesAre(gp, "40Gi", "80Gi")
		})
	})
	lost := []*v1alpha1.GPUReservation{
		createAssignment(t, ns, "lost-0", time.Hour, onPoolB),
		createAssignment(t, ns, "lost-1", time.Hour, onPoolB),
	}
	for i, ga := range lost {
		t.Cleanup(func() { releaseAssignment(t, ga) })
		reserveDevice(t, ga, testDriverB, fmt.Sprintf("gpu-%d-partition-0", i))
	}

	// The preemption: the slices go, then the Node.
	for _, s := range poolBSlices() {
		if err := k8sClient.Delete(testCtx(t), s); err != nil {
			t.Fatal(err)
		}
	}
	if err := adminClient.Delete(testCtx(t), node); err != nil {
		t.Fatal(err)
	}
	for _, ga := range lost {
		eventually(t, nodeRecheck+waitTimeout, ga.Name+" flagged, its node gone", func(ctx context.Context) (bool, string) {
			g, err := getAssignment(ctx, ga)
			if err != nil {
				return false, err.Error()
			}
			return hasCondition(g, v1alpha1.ConditionDevicePublished, metav1.ConditionFalse, v1alpha1.ReasonDeviceNotPublished) &&
				hasCondition(g, v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, v1alpha1.ReasonCardGone), describe(g)
		})
	}

	// The replacement node publishes the same devices.
	for _, s := range replacementSlices() {
		if err := k8sClient.Create(testCtx(t), s); err != nil {
			t.Fatal(err)
		}
	}
	waitGPUPool(t, testPoolB, "pool b published by the replacement node", func(gp *v1alpha1.GPUPool) bool {
		return sizesAre(gp, "40Gi", "80Gi")
	})

	// Two requests of the team: over the quota only because of the flagged
	// reservations, they wait.
	waiting := []*v1alpha1.GPUReservation{
		createAssignment(t, ns, "waits-0", time.Hour, onPoolB),
		createAssignment(t, ns, "waits-1", time.Hour, onPoolB),
	}
	for _, ga := range waiting {
		t.Cleanup(func() { releaseAssignment(t, ga) })
		waitQuotaHeldByUnpublished(t, ga, "team "+team, "80Gi", lost[0].Name, lost[1].Name)
	}
	consistently(t, 3*time.Second, "the requests keep waiting", func(ctx context.Context) string {
		for _, ga := range waiting {
			g, err := getAssignment(ctx, ga)
			if err != nil {
				return err.Error()
			}
			if g.Status.Phase != v1alpha1.PhasePending {
				return describe(g)
			}
		}
		return ""
	})
	waitForEvent(t, waiting[0], corev1.EventTypeWarning, v1alpha1.ReasonQuotaHeldByUnpublished)
	// One event per transition, not one per requeue of the wait.
	if n := countEvents(t, waiting[0], corev1.EventTypeWarning, v1alpha1.ReasonQuotaHeldByUnpublished); n != 1 {
		t.Errorf("%d QuotaHeldByUnpublished events after several reconciles, want 1", n)
	}

	// One flagged reservation deleted: room for one request, the other waits.
	releaseAssignment(t, lost[0])
	var admitted, still *v1alpha1.GPUReservation
	eventually(t, quotaRequeue+waitTimeout, "one request admitted, the other waiting", func(ctx context.Context) (bool, string) {
		admitted, still = nil, nil
		for _, ga := range waiting {
			g, err := getAssignment(ctx, ga)
			if err != nil {
				return false, err.Error()
			}
			_, cerr := getClaim(ctx, ga)
			switch {
			case cerr == nil:
				admitted = ga
			case hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonQuotaHeldByUnpublished):
				still = ga
			}
		}
		return admitted != nil && still != nil, fmt.Sprintf("admitted %v, waiting %v", admitted, still)
	})

	// The old node comes back with its devices: the flagged reservation left
	// is live again and counts; the team holds its quota, so the request
	// still waiting fails OverQuota and no claim is made for it.
	for _, s := range poolBSlices() {
		if err := k8sClient.Create(testCtx(t), s); err != nil {
			t.Fatal(err)
		}
	}
	waitForAssignment(t, lost[1], "DevicePublished True, the old node back", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionDevicePublished, metav1.ConditionTrue, v1alpha1.ReasonDevicePublished)
	})
	eventually(t, quotaRequeue+waitTimeout, still.Name+" Failed OverQuota", func(ctx context.Context) (bool, string) {
		g, err := getAssignment(ctx, still)
		if err != nil {
			return false, err.Error()
		}
		return g.Status.Phase == v1alpha1.PhaseFailed &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonOverQuota), describe(g)
	})
	assertNoClaim(t, still)
}

// TestDynamicRestartFlagsNothing: a dynamic driver restarting republishes the
// same devices in a new generation, its counter slice first (the resource
// pool incomplete meanwhile): the reservation is never flagged.
func TestDynamicRestartFlagsNothing(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "mig-restart", time.Hour, onPoolB)
	t.Cleanup(func() { releaseAssignment(t, ga) })
	reserveDevice(t, ga, testDriverB, "gpu-1-partition-0")

	for _, s := range poolBSlices() { // the counter slice, then the device slice
		var cur resourcev1.ResourceSlice
		if err := k8sClient.Get(testCtx(t), client.ObjectKeyFromObject(s), &cur); err != nil {
			t.Fatal(err)
		}
		cur.Spec.Pool.Generation++
		if err := k8sClient.Update(testCtx(t), &cur); err != nil {
			t.Fatal(err)
		}
		consistently(t, 3*time.Second, "no DevicePublished condition", func(ctx context.Context) string {
			g, err := getAssignment(ctx, ga)
			if err != nil {
				return err.Error()
			}
			if c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionDevicePublished); c != nil || g.Status.Phase != v1alpha1.PhaseReserved {
				return fmt.Sprintf("%s, DevicePublished %+v", describe(g), c)
			}
			return ""
		})
	}
}

// TestRenewalJudgesDevicePublishedFirst: an extension pending in the reconcile
// that first sees the slice change has DevicePublished judged before it is
// applied (refreshDevicePublished, called before applyDuration), so it is
// refused in that very reconcile; without a pending extension nothing is read.
func TestRenewalJudgesDevicePublishedFirst(t *testing.T) {
	republishPoolA(t,
		staticDevice("gpu-0-mig-0", testCardA, "20Gi"),
		staticDevice("gpu-0-mig-1", testCardA, "20Gi"))
	waitGPUPool(t, testDeviceClass, "pool a published as static MIG", func(gp *v1alpha1.GPUPool) bool { return sizesAre(gp, "20Gi") })
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "mig-refresh", time.Hour, onPool(testDeviceClass, "20Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	snapshot := reserveDevice(t, ga, testDriver, "gpu-0-mig-0") // not flagged: the device is published
	if err := setPoolASlice(testCtx(t), []resourcev1.Device{staticDevice("gpu-0-mig-2", testCardA, "40Gi")}); err != nil {
		t.Fatal(err)
	}
	eventually(t, waitTimeout, "DevicePublished False judged before a pending extension", func(ctx context.Context) (bool, string) {
		g := snapshot.DeepCopy()
		g.Generation++ // an edit of spec.duration not settled yet
		testReconciler.refreshDevicePublished(ctx, g)
		return devicePublishedFalse(g), fmt.Sprintf("%+v", g.Status.Conditions)
	})
	g := snapshot.DeepCopy() // no pending edit: left to reserve()
	testReconciler.refreshDevicePublished(testCtx(t), g)
	if meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionDevicePublished) != nil {
		t.Errorf("DevicePublished judged without a pending extension: %+v", g.Status.Conditions)
	}
}
