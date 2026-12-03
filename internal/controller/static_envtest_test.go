package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// setMIGMode sets the cluster's MIG mode in the parameter ConfigMap (with the
// acknowledgment for Dynamic) and waits until the controller reads it; the
// suite's mode (Dynamic) is back, and read, when the test ends.
func setMIGMode(t *testing.T, mode inventory.Mode) {
	t.Helper()
	wait := func(want inventory.Mode) error {
		ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
		defer cancel()
		for testReconciler.teamPublisher.Settings().MIGMode != want {
			testReconciler.teamPublisher.Notify()
			select {
			case <-ctx.Done():
				return fmt.Errorf("the controller still reads MIG mode %s, want %s", testReconciler.teamPublisher.Settings().MIGMode, want)
			case <-time.After(100 * time.Millisecond):
			}
		}
		return nil
	}
	// Registered first, so it runs after the keys are restored.
	t.Cleanup(func() {
		if err := wait(inventory.Mode(initialParams[inventory.ParamMIGMode])); err != nil {
			t.Error(err)
		}
	})
	ack := "false"
	if mode == inventory.ModeDynamic {
		ack = "true"
	}
	setParamKey(t, inventory.ParamMIGMode, string(mode))
	setParamKey(t, inventory.ParamMIGTechnologyPreviewAcknowledged, ack)
	if err := wait(mode); err != nil {
		t.Fatal(err)
	}
}

// setPoolASlice replaces the devices of pool a's slice with devices in a new
// generation, as a driver restarting with another layout does.
func setPoolASlice(ctx context.Context, devices []resourcev1.Device) error {
	var s resourcev1.ResourceSlice
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: testDriver + "-" + testSlicePool}, &s); err != nil {
		return err
	}
	s.Spec.Pool.Generation++
	s.Spec.Devices = devices
	return k8sClient.Update(ctx, &s)
}

// republishPoolA replaces the devices of pool a's slice with devs, as a
// driver restart with another layout does (a new generation), on a cluster
// set to static MIG (setMIGMode), and restores the suite's devices when the
// test ends, waiting for the published sizes to come back.
func republishPoolA(t *testing.T, devs ...resourcev1.Device) {
	t.Helper()
	setMIGMode(t, inventory.ModeStatic)
	key := client.ObjectKey{Name: testDriver + "-" + testSlicePool}
	set := setPoolASlice
	var orig resourcev1.ResourceSlice
	if err := k8sClient.Get(testCtx(t), key, &orig); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := set(ctx, orig.Spec.Devices); err != nil {
			t.Errorf("restore the slice of pool a: %v", err)
			return
		}
		waitGPUPool(t, testDeviceClass, "pool a's sizes back to 20Gi and 80Gi", func(gp *v1alpha1.GPUPool) bool {
			return sizesAre(gp, "20Gi", "80Gi")
		})
	})
	if err := set(testCtx(t), devs); err != nil {
		t.Fatalf("republish the slice of pool a: %v", err)
	}
}

// staticDevice is a pre-cut MIG slice of the card, as the simulated driver's
// static mode publishes it: type "mig", the card's UUID in parentUUID and uuid.
func staticDevice(name, card, memory string) resourcev1.Device {
	d := testDevice(name, testModelA, card, memory)
	d.Attributes["type"] = resourcev1.DeviceAttribute{StringValue: ptr.To("mig")}
	d.Attributes["parentUUID"] = resourcev1.DeviceAttribute{StringValue: ptr.To(card)}
	return d
}

// TestPlaceStaticExactClaim: on a pool the driver publishes as static MIG
// (pool a republished as card GPU-A-0 cut 2 x 20Gi and card GPU-A-1 cut as
// one 40Gi slice), with GPU-A-0 marked for whole-card use and packing on,
// the claim is the exact claim: one request, the size's selector alone, no
// preferred card, no card ruled out (the marking is ignored on a MIG card).
// It is counted as placement "none", and a second look at the claim (a new
// allocation pod) keeps it: no recreation, no NameConflict. The slices have
// names of their own: claims of earlier tests may still hold pool a's
// devices (envtest has no garbage collector).
func TestPlaceStaticExactClaim(t *testing.T) {
	republishPoolA(t,
		staticDevice("gpu-0-mig-0", testCardA, "20Gi"),
		staticDevice("gpu-0-mig-1", testCardA, "20Gi"),
		staticDevice("gpu-1-mig-0", "GPU-A-1", "40Gi"))
	waitGPUPool(t, testDeviceClass, "pool a published as static MIG", func(gp *v1alpha1.GPUPool) bool {
		return sizesAre(gp, "20Gi", "40Gi") && gp.Status.CardsPerNode == 0
	})
	setFullCardOnly(t, testDeviceClass, testCardA)
	t.Cleanup(func() { clearFullCardOnly(t, testDeviceClass) })
	waitGPUPool(t, testDeviceClass, "the marking observed", func(gp *v1alpha1.GPUPool) bool {
		return gp.Status.ObservedGeneration == gp.Generation
	})

	before := placementCount(t, testDeviceClass, placementNone)
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "static-exact", time.Hour, onPool(testDeviceClass, "20Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	waitForAssignment(t, ga, "phase Pending with a claim", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation)
	})
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}
	reqs := claim.Spec.Devices.Requests
	want := CELSelector(testDriver, resource.MustParse("20Gi"))
	if len(reqs) != 1 || reqs[0].Exactly == nil || len(reqs[0].FirstAvailable) != 0 ||
		len(reqs[0].Exactly.Selectors) != 1 || reqs[0].Exactly.Selectors[0].CEL.Expression != want {
		t.Errorf("claim requests %+v, want the exact request with the selector %s alone", reqs, want)
	}
	if p := claim.Annotations[AnnotationPreferredCard]; p != "" {
		t.Errorf("claim prefers card %q, want none: a static pool does not pack", p)
	}
	if got := placementCount(t, testDeviceClass, placementNone); got != before+1 {
		t.Errorf("placements none of pool a = %g, want %g", got, before+1)
	}

	// The controller looks at the claim again: it is kept.
	pod := waitForPod(t, ga)
	if err := k8sClient.Delete(testCtx(t), pod); err != nil {
		t.Fatalf("delete allocation pod: %v", err)
	}
	eventually(t, waitTimeout, "a new allocation pod", func(ctx context.Context) (bool, string) {
		var cur corev1.Pod
		err := k8sClient.Get(ctx, podKey(ga), &cur)
		return err == nil && cur.UID != pod.UID, fmt.Sprint(err)
	})
	after, err := getClaim(testCtx(t), ga)
	if err != nil || after.UID != claim.UID {
		t.Errorf("claim after a second look: %v, want the same claim %s", err, claim.UID)
	}
	if g, err := getAssignment(testCtx(t), ga); err != nil || hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNameConflict) {
		t.Errorf("after a second look: %v, want no NameConflict", err)
	}
}
