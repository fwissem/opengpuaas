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
	ctx := testCtx(t)
	for name, c := range map[string]struct {
		mig v1alpha1.OpenGPUaaSMIG
		ok  bool
	}{
		"default":                  {v1alpha1.OpenGPUaaSMIG{}, true},
		"static":                   {v1alpha1.OpenGPUaaSMIG{Mode: "Static"}, true},
		"static acknowledged":      {v1alpha1.OpenGPUaaSMIG{Mode: "Static", TechnologyPreviewAcknowledged: true}, true},
		"dynamic acknowledged":     {v1alpha1.OpenGPUaaSMIG{Mode: "Dynamic", TechnologyPreviewAcknowledged: true}, true},
		"dynamic not acknowledged": {v1alpha1.OpenGPUaaSMIG{Mode: "Dynamic"}, false},
		"another mode":             {v1alpha1.OpenGPUaaSMIG{Mode: "Mixed"}, false},
	} {
		cr := &v1alpha1.OpenGPUaaS{
			ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName},
			Spec:       v1alpha1.OpenGPUaaSSpec{Pools: []string{testDeviceClass}, MIG: c.mig},
		}
		err := adminClient.Create(ctx, cr, client.DryRunAll)
		if c.ok && err != nil || !c.ok && !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v, want ok=%v", name, err, c.ok)
		}
		if name == "dynamic not acknowledged" && (err == nil || !strings.Contains(err.Error(), "Dynamic MIG is a Technology Preview, not for production")) {
			t.Errorf("%s: %v, want the Technology Preview message", name, err)
		}
		if name == "default" && err == nil && cr.Spec.MIG.Mode != "Static" {
			t.Errorf("default mode %q, want Static", cr.Spec.MIG.Mode)
		}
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

		ga := createAssignment(t, ns, "mig-new", time.Hour, onPoolB)
		t.Cleanup(func() { releaseAssignment(t, ga) })
		waitMIGMismatch(t, ga, "the cluster is set to Static MIG but the driver publishes dynamic MIG devices")

		// The running one: untouched, and its renewal is allowed.
		if err := updateAssignment(testCtx(t), running, func(g *v1alpha1.GPUReservation) {
			g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
		}); err != nil {
			t.Fatal(err)
		}
		want := before.CreationTimestamp.Add(2 * time.Hour)
		got := waitForAssignment(t, running, "renewed to creation + 2h", func(g *v1alpha1.GPUReservation) bool {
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
