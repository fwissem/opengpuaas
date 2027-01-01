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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// The suite's pools (see createDeviceClasses): pool a offers 20Gi and 80Gi
// without counters, pool b offers 40Gi and 80Gi on two cards whose full devices
// and partitions share the counters of gpu-0-counters and gpu-1-counters.

func onPool(pool, memory string) func(*v1alpha1.GPUReservation) {
	return func(g *v1alpha1.GPUReservation) {
		g.Spec.Pool = pool
		g.Spec.Memory = sliceOf(memory)
	}
}

func reservedCondition(g *v1alpha1.GPUReservation) *metav1.Condition {
	return meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved)
}

// releaseAssignment deletes the assignment and waits until it and its claim
// are gone, so the device is free for the next test.
func releaseAssignment(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	if err := k8sClient.Delete(testCtx(t), ga); client.IgnoreNotFound(err) != nil {
		t.Fatalf("delete assignment %s: %v", ga.Name, err)
	}
	eventually(t, waitTimeout, "assignment "+ga.Name+" and its claim gone", func(ctx context.Context) (bool, string) {
		_, cerr := getClaim(ctx, ga)
		_, gerr := getAssignment(ctx, ga)
		return apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr), fmt.Sprintf("claim: %v, assignment: %v", cerr, gerr)
	})
}

// requirePoolBFree fails unless no claim of the controller holds a device of
// pool b: the capacity tests count pool b's free devices.
func requirePoolBFree(t *testing.T) {
	t.Helper()
	eventually(t, waitTimeout, "no allocated claim on pool b", func(ctx context.Context) (bool, string) {
		var claims resourcev1.ResourceClaimList
		if err := k8sClient.List(ctx, &claims, client.MatchingLabels{LabelPartOf: PartOfValue}); err != nil {
			return false, err.Error()
		}
		var held []string
		for _, c := range claims.Items {
			if c.Status.Allocation == nil {
				continue
			}
			for _, r := range c.Status.Allocation.Devices.Results {
				if r.Driver == testDriverB {
					held = append(held, c.Namespace+"/"+c.Name+"="+r.Device)
				}
			}
		}
		return len(held) == 0, strings.Join(held, ", ")
	})
}

// blockerClaim creates a claim of the portal on pool b, as claimWriter,
// and allocates the device to it, as the scheduler would for an assignment.
// The cleanup deletes it.
func blockerClaim(t *testing.T, ns, name, device string) *resourcev1.ResourceClaim {
	t.Helper()
	ctx := testCtx(t)
	c := poolBClaim(ns, name)
	c.Labels = map[string]string{LabelPartOf: PartOfValue}
	if err := claimWriter.Create(ctx, c); err != nil {
		t.Fatalf("create claim %s: %v", name, err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), c) })
	setBlockerAllocation(t, c, device)
	return c
}

// setBlockerAllocation allocates device to the claim, or clears the
// allocation when device is empty. It waits for the controller's copy: a
// request made before that is placed on a card that looks free.
func setBlockerAllocation(t *testing.T, c *resourcev1.ResourceClaim, device string) {
	t.Helper()
	ctx := testCtx(t)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cur resourcev1.ResourceClaim
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(c), &cur); err != nil {
			return err
		}
		cur.Status.Allocation = nil
		if device != "" {
			cur.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
				Results: []resourcev1.DeviceRequestAllocationResult{{Request: RequestName, Driver: testDriverB, Pool: testSlicePool, Device: device}},
			}}
		}
		return k8sClient.Status().Update(ctx, &cur)
	})
	if err != nil {
		t.Fatalf("set allocation of claim %s: %v", c.Name, err)
	}
	eventually(t, waitTimeout, "the controller sees the device of claim "+c.Name, func(ctx context.Context) (bool, string) {
		var seen resourcev1.ResourceClaim
		if err := testReconciler.client.Get(ctx, client.ObjectKeyFromObject(c), &seen); err != nil {
			return false, err.Error()
		}
		if seen.Status.Allocation == nil || device == "" {
			return seen.Status.Allocation == nil && device == "", "no device, or the old one"
		}
		return seen.Status.Allocation.Devices.Results[0].Device == device, seen.Status.Allocation.Devices.Results[0].Device
	})
}

// waitNoCapacity waits for Pending with reason NoCapacity and checks that no
// claim was created.
func waitNoCapacity(t *testing.T, ga *v1alpha1.GPUReservation, wantMsg string) {
	t.Helper()
	got := waitForAssignment(t, ga, "phase Pending, reason NoCapacity", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNoCapacity)
	})
	if msg := reservedCondition(got).Message; msg != wantMsg {
		t.Errorf("NoCapacity message = %q, want %q", msg, wantMsg)
	}
	if _, err := getClaim(testCtx(t), ga); !apierrors.IsNotFound(err) {
		t.Errorf("claim of an assignment without capacity: got %v, want not found", err)
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, eventNoCapacity)
}

// reserveOn takes an assignment that has, or is about to get, a claim to
// Reserved on the given device of pool b. The release must come from a watch,
// not from noCapacityRequeue: waitTimeout is shorter.
func reserveOn(t *testing.T, ga *v1alpha1.GPUReservation, device string) {
	t.Helper()
	pod := waitForPod(t, ga)
	allocateDevice(t, ga, pod, testDriverB, testSlicePool, device)
	waitForPodGone(t, ga)
	removeEntry(t, ga, pod.UID)
	got := waitForAssignment(t, ga, "phase Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
	if got.Status.Device != device {
		t.Errorf("device = %q, want %q", got.Status.Device, device)
	}
}

// TestAssignmentUnknownSize: a size the pool does not offer fails the
// assignment with UnknownSize, the sizes the pool offers and the nearest
// larger one, and creates nothing.
func TestAssignmentUnknownSize(t *testing.T) {
	if waitTimeout >= noCapacityRequeue {
		t.Fatal("waitTimeout must be shorter than noCapacityRequeue for the watch tests to mean anything")
	}
	ns := newNamespace(t, true)
	tests := []struct {
		name, pool, memory, want string
	}{
		{"30gi-a", testDeviceClass, "30Gi", "pool " + testDeviceClass + " does not offer 30Gi; sizes: 20Gi, 80Gi (nearest larger: 80Gi)"},
		{"120gi-a", testDeviceClass, "120Gi", "pool " + testDeviceClass + " does not offer 120Gi; sizes: 20Gi, 80Gi"},
		{"30gi-b", testPoolB, "30Gi", "pool " + testPoolB + " does not offer 30Gi; sizes: 40Gi, 80Gi (nearest larger: 40Gi)"},
		{"10gi-b", testPoolB, "10Gi", "pool " + testPoolB + " does not offer 10Gi; sizes: 40Gi, 80Gi (nearest larger: 40Gi)"},
	}
	var created []*v1alpha1.GPUReservation
	for _, tt := range tests {
		created = append(created, createAssignment(t, ns, tt.name, time.Hour, onPool(tt.pool, tt.memory)))
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ga := created[i]
			got := waitForAssignment(t, ga, "phase Failed, reason UnknownSize", func(g *v1alpha1.GPUReservation) bool {
				return g.Status.Phase == v1alpha1.PhaseFailed &&
					hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonUnknownSize)
			})
			if msg := reservedCondition(got).Message; msg != tt.want {
				t.Errorf("message = %q, want %q", msg, tt.want)
			}
			if !controllerutil.ContainsFinalizer(got, Finalizer) {
				t.Error("the assignment passed admission and should carry the finalizer")
			}
			assertNoClaim(t, ga)
			waitForEvent(t, ga, corev1.EventTypeWarning, eventRejected)
		})
	}
	for _, ga := range created {
		releaseAssignment(t, ga)
	}
}

// TestAssignmentUnknownSizeRecovers: a slice that starts to offer the size
// re-evaluates the failed assignment through the ResourceSlice watch.
func TestAssignmentUnknownSizeRecovers(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "size-later", time.Hour, onPool(testDeviceClass, "10Gi"))
	waitForAssignment(t, ga, "phase Failed, reason UnknownSize", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonUnknownSize)
	})

	slice := testSlice(testDriver, "node-sizes-"+randomSuffix(t), testDevice("gpu-9-partition-0", testModelA, "GPU-A-9", "10Gi"))
	if err := k8sClient.Create(testCtx(t), slice); err != nil {
		t.Fatalf("create slice: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), slice) })
	waitForAssignment(t, ga, "claim created once the size is offered", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation)
	})
	if _, err := getClaim(testCtx(t), ga); err != nil {
		t.Errorf("get claim: %v", err)
	}
	releaseAssignment(t, ga)
}

// emptyPoolB deletes pool b's slices, as a GPU node down does, waits until
// its GPUPool lists no size, and restores them when the test ends, deleting
// first the extra slices the test names.
func emptyPoolB(t *testing.T, extra ...*resourcev1.ResourceSlice) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, s := range extra {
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
	for _, s := range poolBSlices() {
		if err := k8sClient.Delete(testCtx(t), s); err != nil {
			t.Fatal(err)
		}
	}
	// The sizes go only when an inventory sizesEmptyConfirm after the first
	// empty one is still empty (decision 82): the refresh armed then clears them.
	eventually(t, sizesEmptyConfirm+waitTimeout, "pool b publishes no size", func(ctx context.Context) (bool, string) {
		gp, err := getGPUPool(ctx, testPoolB)
		if err != nil {
			return false, err.Error()
		}
		return sizesAre(gp), fmt.Sprintf("status %+v", gp.Status)
	})
}

// TestNoDevicePublishedWaits (decision 50): while the pool publishes no
// device at all (its GPU node down), admission lets a request in and the
// controller holds it Pending NoDevicePublished, with one Warning event and
// no claim, instead of failing it UnknownSize; once the driver publishes
// again a slice event places it and it is reserved, while a request of a
// size the returning devices do not have fails UnknownSize as before.
func TestNoDevicePublishedWaits(t *testing.T) {
	requirePoolBFree(t)
	emptyPoolB(t)

	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "no-device", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	odd := createAssignment(t, ns, "no-device-30gi", time.Hour, onPool(testPoolB, "30Gi"))
	t.Cleanup(func() { releaseAssignment(t, odd) })
	waitForAssignment(t, odd, "30Gi: phase Pending, reason NoDevicePublished", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNoDevicePublished)
	})
	got := waitForAssignment(t, ga, "phase Pending, reason NoDevicePublished", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNoDevicePublished)
	})
	if msg, want := reservedCondition(got).Message, noDevicePublishedMessage(testPoolB); msg != want {
		t.Errorf("message = %q, want %q", msg, want)
	}
	assertNoClaim(t, ga)
	waitForEvent(t, ga, corev1.EventTypeWarning, v1alpha1.ReasonNoDevicePublished)

	// The node is back: the slices' events place it.
	for _, s := range poolBSlices() {
		if err := k8sClient.Create(testCtx(t), s); err != nil {
			t.Fatal(err)
		}
	}
	reserveOn(t, ga, "gpu-0-partition-0")
	if n := countEvents(t, ga, corev1.EventTypeWarning, v1alpha1.ReasonNoDevicePublished); n != 1 {
		t.Errorf("NoDevicePublished events = %d, want 1", n)
	}
	// Back without 30Gi: that one fails as an unknown size always did.
	got = waitForAssignment(t, odd, "30Gi: phase Failed, reason UnknownSize", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonUnknownSize)
	})
	if msg, want := reservedCondition(got).Message, "pool "+testPoolB+" does not offer 30Gi; sizes: 40Gi, 80Gi (nearest larger: 40Gi)"; msg != want {
		t.Errorf("message = %q, want %q", msg, want)
	}
	assertNoClaim(t, odd)
}

// TestNoMemoryCapacityStaysUnknownSize (decision 50): a pool whose devices
// are published but carry no memory capacity offers no size; that is not a
// node down, so a request fails UnknownSize ("sizes: none") as before and
// never waits NoDevicePublished.
func TestNoMemoryCapacityStaysUnknownSize(t *testing.T) {
	requirePoolBFree(t)
	d := testDevice("gpu-9-partition-0", testModelB, "GPU-B-9", "40Gi")
	d.Capacity = nil
	noMemory := testSlice(testDriverB, "node-no-memory", d)
	emptyPoolB(t, noMemory)
	if err := k8sClient.Create(testCtx(t), noMemory); err != nil {
		t.Fatal(err)
	}

	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "no-memory", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	got := waitForAssignment(t, ga, "phase Failed, reason UnknownSize", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonUnknownSize)
	})
	if msg, want := reservedCondition(got).Message, "pool "+testPoolB+" does not offer 40Gi; sizes: none"; msg != want {
		t.Errorf("message = %q, want %q", msg, want)
	}
	if n := countEvents(t, ga, corev1.EventTypeWarning, v1alpha1.ReasonNoDevicePublished); n != 0 {
		t.Errorf("NoDevicePublished events = %d, want 0", n)
	}
	assertNoClaim(t, ga)
}

// TestAssignmentNoCapacityThenRelease: with both 40Gi devices of pool b's
// card 0 allocated and card 1 taken whole, a 40Gi assignment waits with
// NoCapacity and no claim; deleting one of the claims lets it through,
// without waiting for the periodic requeue.
func TestAssignmentNoCapacityThenRelease(t *testing.T) {
	requirePoolBFree(t)
	ns := newNamespace(t, true)
	first := blockerClaim(t, ns, "blocker-0", "gpu-0-partition-0")
	blockerClaim(t, ns, "blocker-1", "gpu-0-partition-1")
	blockerClaim(t, ns, "blocker-card-1", "gpu-1-full")

	ga := createAssignment(t, ns, "waits", time.Hour, onPool(testPoolB, "40Gi"))
	waitNoCapacity(t, ga, "Pool "+testPoolB+" is full, contact the administrator. No free 40Gi device in pool "+testPoolB+" (4 of 4 in use); the reservation waits for a release"+
		aloneOnPoolB("40Gi"))

	if err := k8sClient.Delete(testCtx(t), first); err != nil {
		t.Fatalf("delete claim: %v", err)
	}
	reserveOn(t, ga, "gpu-0-partition-0")
	releaseAssignment(t, ga)
}

// TestAssignmentNoCapacityFromCounters: pool b's full devices consume their
// card's counters, so with both taken a 40Gi assignment waits although no
// 40Gi device is allocated; clearing card 0's full device lets it through.
func TestAssignmentNoCapacityFromCounters(t *testing.T) {
	requirePoolBFree(t)
	ns := newNamespace(t, true)
	full := blockerClaim(t, ns, "full-card", "gpu-0-full")
	blockerClaim(t, ns, "full-card-1", "gpu-1-full")

	ga := createAssignment(t, ns, "partition", time.Hour, onPool(testPoolB, "40Gi"))
	waitNoCapacity(t, ga, "Pool "+testPoolB+" is full, contact the administrator. No free 40Gi device in pool "+testPoolB+" (4 of 4 in use); the reservation waits for a release"+
		aloneOnPoolB("40Gi"))

	// A second 80Gi request waits too: the full devices are taken.
	ga80 := createAssignment(t, ns, "full", time.Hour, onPool(testPoolB, "80Gi"))
	waitNoCapacity(t, ga80, "Pool "+testPoolB+" is full, contact the administrator. No free 80Gi device in pool "+testPoolB+" (2 of 2 in use); the reservation waits for a release"+
		aloneOnPoolB("80Gi"))

	// Both would be let through by the release below: claims not yet
	// allocated are not counted, so only one waiter is kept.
	releaseAssignment(t, ga80)

	// Deallocation, not deletion: the claim stays, its device is free.
	setBlockerAllocation(t, full, "")
	reserveOn(t, ga, "gpu-0-partition-1")
	releaseAssignment(t, ga)
}

// TestPoolBSlicesKeepCounters makes sure the counters of the suite's slices
// reach the API server and the controller's cache.
func TestPoolBSlicesKeepCounters(t *testing.T) {
	if err := checkCountersKept(testCtx(t)); err != nil {
		t.Fatal(err)
	}
}

func TestClaimReleasedPredicate(t *testing.T) {
	alloc := &resourcev1.AllocationResult{}
	claim := func(a *resourcev1.AllocationResult) *resourcev1.ResourceClaim {
		return &resourcev1.ResourceClaim{Status: resourcev1.ResourceClaimStatus{Allocation: a}}
	}
	p := claimReleasedPredicate()
	if p.Create(event.CreateEvent{Object: claim(nil)}) {
		t.Error("create passes")
	}
	if !p.Delete(event.DeleteEvent{Object: claim(alloc)}) {
		t.Error("delete does not pass")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: claim(alloc), ObjectNew: claim(nil)}) {
		t.Error("deallocation does not pass")
	}
	if p.Update(event.UpdateEvent{ObjectOld: claim(nil), ObjectNew: claim(alloc)}) {
		t.Error("allocation passes")
	}
	if p.Update(event.UpdateEvent{ObjectOld: claim(alloc), ObjectNew: claim(alloc)}) {
		t.Error("an update keeping the allocation passes")
	}
}

func TestClaimClass(t *testing.T) {
	if got := claimClass(poolBClaim("ns", "c")); got != testPoolB {
		t.Errorf("claimClass = %q, want %q", got, testPoolB)
	}
	if got := claimClass(&resourcev1.ResourceClaim{}); got != "" {
		t.Errorf("claimClass of an empty claim = %q", got)
	}
}

func TestUnknownSizeAndNoCapacityMessages(t *testing.T) {
	pool := &inventory.Pool{Name: "p", Sizes: []inventory.Size{
		{Memory: resource.MustParse("20Gi"), Total: 4, Free: 0},
		{Memory: resource.MustParse("80Gi"), Total: 1, Free: 1},
	}}
	for size, want := range map[string]string{
		"30Gi":  "pool p does not offer 30Gi; sizes: 20Gi, 80Gi (nearest larger: 80Gi)",
		"10Gi":  "pool p does not offer 10Gi; sizes: 20Gi, 80Gi (nearest larger: 20Gi)",
		"120Gi": "pool p does not offer 120Gi; sizes: 20Gi, 80Gi",
	} {
		if got := unknownSizeMessage(pool, resource.MustParse(size)); got != want {
			t.Errorf("unknownSizeMessage(%s) = %q, want %q", size, got, want)
		}
	}
	if got, want := unknownSizeMessage(&inventory.Pool{Name: "p"}, resource.MustParse("20Gi")), "pool p does not offer 20Gi; sizes: none"; got != want {
		t.Errorf("without sizes: %q, want %q", got, want)
	}
	if got, want := noCapacityMessage(pool, resource.MustParse("20Gi")), "Pool p is full, contact the administrator. No free 20Gi device in pool p (4 of 4 in use); the reservation waits for a release"; got != want {
		t.Errorf("noCapacityMessage = %q, want %q", got, want)
	}
}
