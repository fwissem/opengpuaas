package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// livePodEntry creates a pod that uses ga's claim and returns its reservedFor
// entry: the controller prunes the entries of pods that do not exist
// (decision 46), so a consumer needs a real pod.
func livePodEntry(t *testing.T, ga *v1alpha1.GPUReservation, name string) resourcev1.ResourceClaimConsumerReference {
	t.Helper()
	p := createPod(t, consumerPod(ga.Namespace, name, ClaimName(ga.Name)))
	return podEntry(p.Name, p.UID)
}

// staleEntries returns entries of pods that do not exist: one never made, one
// whose name another pod took (its own UID differs).
func staleEntries(t *testing.T, ga *v1alpha1.GPUReservation) []resourcev1.ResourceClaimConsumerReference {
	t.Helper()
	taken := createPod(t, consumerPod(ga.Namespace, "taken", ClaimName(ga.Name)))
	return []resourcev1.ResourceClaimConsumerReference{
		podEntry("never-made", types.UID("11111111-2222-3333-4444-"+randomSuffix(t)+"0000")),
		podEntry(taken.Name, types.UID("55555555-6666-7777-8888-"+randomSuffix(t)+"0000")),
	}
}

func entryNames(c *resourcev1.ResourceClaim) []string {
	names := make([]string, 0, len(c.Status.ReservedFor))
	for _, r := range c.Status.ReservedFor {
		names = append(names, r.Name)
	}
	return names
}

// TestPrunePatch: the patch removes the given entries from the last to the
// first, each guarded by its UID, the whole by the version, and never
// touches the allocation.
func TestPrunePatch(t *testing.T) {
	t.Parallel()
	claim := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{ResourceVersion: "7"},
		Status: resourcev1.ResourceClaimStatus{
			Allocation: &resourcev1.AllocationResult{},
			ReservedFor: []resourcev1.ResourceClaimConsumerReference{
				podEntry("a", "ua"), {APIGroup: v1alpha1.GroupVersion.Group, Resource: "gpureservations", Name: "r", UID: "ur"}, podEntry("b", "ub"),
			},
		},
	}
	data, err := prunePatch(claim, []int{0, 2})
	if err != nil {
		t.Fatal(err)
	}
	var ops []jsonPatchOp
	if err := json.Unmarshal(data, &ops); err != nil {
		t.Fatal(err)
	}
	want := []jsonPatchOp{
		{Op: "test", Path: "/metadata/resourceVersion", Value: "7"},
		{Op: "test", Path: "/status/reservedFor/2/uid", Value: "ub"},
		{Op: "remove", Path: "/status/reservedFor/2"},
		{Op: "test", Path: "/status/reservedFor/0/uid", Value: "ua"},
		{Op: "remove", Path: "/status/reservedFor/0"},
	}
	if !slices.Equal(ops, want) {
		t.Errorf("ops = %+v, want %+v", ops, want)
	}
}

// Envtest runs no resourceclaim controller: nothing prunes reservedFor but
// the controller, as on Kubernetes 1.35 where the resourceclaim controller
// refuses claims carrying the reservation's entry (decision 46).

// TestStaleConsumersPrunedWhileReserved: the entries of pods that are gone
// (never made, or another pod under the name) are pruned while the
// reservation holds its claim, and only pods that exist are listed as
// consumers; a live pod's entry stays.
func TestStaleConsumersPrunedWhileReserved(t *testing.T) {
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "stale", time.Hour))
	before := counterValue(t, staleConsumersPruned, testDeviceClass)
	live := livePodEntry(t, ga, "live")
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, staleEntries(t, ga)...)
		c.Status.ReservedFor = append(c.Status.ReservedFor, live)
	})
	eventually(t, waitTimeout, "stale entries pruned, the live one kept", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		return len(c.Status.ReservedFor) == 2 && ourEntry(c, ga) != nil && slices.Contains(entryNames(c), "live") &&
			c.Status.Allocation != nil, fmt.Sprint(entryNames(c))
	})
	waitForAssignment(t, ga, "only the live pod listed", func(g *v1alpha1.GPUReservation) bool {
		return slices.Equal(g.Status.Consumers, []string{"live"})
	})
	if got := counterValue(t, staleConsumersPruned, testDeviceClass) - before; got != 2 {
		t.Errorf("%s grew by %v, want 2", metricStalePruned, got)
	}
}

// TestReleaseWithStaleConsumers: a reservation whose claim lists only pods
// that are gone (the allocation pod's entry included) is released at once
// when deleted: no ClaimInUse wait for a stop date, no pod stopped, the
// claim and the reservation gone, the record closed at the release.
func TestReleaseWithStaleConsumers(t *testing.T) { forEachStore(t, releaseWithStaleConsumers) }

func releaseWithStaleConsumers(t *testing.T, store billing.Store) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "stuck", time.Hour)
	pod := waitForPod(t, ga)
	allocate(t, ga, pod)
	waitForPodGone(t, ga)
	// Nobody drops the allocation pod's entry: the controller does.
	waitForAssignment(t, ga, "Reserved without consumers", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && len(g.Status.Consumers) == 0
	})
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))
	stoppedBefore := counterValue(t, expiryPodsStopped, testDeviceClass)
	// A workload pod used the claim and went; its entry stays behind.
	user := createPod(t, consumerPod(ns, "gpu-workload", ClaimName(ga.Name)))
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, resourcev1.Finalizer) })
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(user.Name, user.UID))
	})
	waitForAssignment(t, ga, "the workload listed", func(g *v1alpha1.GPUReservation) bool { return len(g.Status.Consumers) == 1 })
	if err := clientAs(t, nodeIdentity).Delete(testCtx(t), user, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	if err := k8sClient.Delete(testCtx(t), ga.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	deleted := time.Now()
	eventually(t, waitTimeout, "reservation removed and allocation cleared", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		return len(c.Status.ReservedFor) == 0 && c.Status.Allocation == nil, fmt.Sprintf("reservedFor=%v", entryNames(c))
	})
	// The scheduler's finalizer goes once the claim is unused.
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.RemoveFinalizer(c, resourcev1.Finalizer) })
	waitForAssignmentGone(t, ga)
	if late := time.Since(deleted); late > inUseRequeue {
		t.Errorf("released %s after the delete, want at once (no wait for pods that are gone)", late)
	}
	rec := waitForRecord(t, store, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
	if end := rec.Intervals[len(rec.Intervals)-1].End; end.Before(deleted.Add(-time.Second)) || end.After(time.Now()) {
		t.Errorf("interval closed at %s, want at the release (deleted %s)", end, deleted)
	}
	if rec.EndReason != v1alpha1.UsageEndDeleted {
		t.Errorf("end reason %q, want Deleted", rec.EndReason)
	}
	if got := counterValue(t, expiryPodsStopped, testDeviceClass) - stoppedBefore; got != 0 {
		t.Errorf("%s grew by %v, want 0: no pod existed to stop", metricExpiryPodsStopped, got)
	}
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventClaimInUse); n != 0 {
		t.Errorf("%d ClaimInUse events, want none", n)
	}
}

// TestReclaimWhileStoppingKeepsReason: Reclaim now pressed on a reservation
// whose release already passed its stop date (StoppingPods, the pod still
// terminating) ends Reclaimed once the pod is gone: the condition, one
// event, the counter, the record. Before decision 46 the reclaim was
// applied only when it moved the stop date, so this one ended Deleted.
func TestReclaimWhileStoppingKeepsReason(t *testing.T) {
	forEachStore(t, func(t *testing.T, store billing.Store) {
		ctx := testCtx(t)
		ns := newNamespace(t, true)
		ga := reserve(t, createAssignment(t, ns, "reclaim-late", time.Hour))
		waitForRecord(t, store, ga, "one open interval", intervals(1, true))
		user := livePodEntry(t, ga, "user")
		updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, resourcev1.Finalizer) })
		updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) { c.Status.ReservedFor = append(c.Status.ReservedFor, user) })
		if err := k8sClient.Delete(ctx, ga.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		waitForAssignment(t, ga, "waiting for the pod", func(g *v1alpha1.GPUReservation) bool {
			return hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse)
		})
		// The stop date passes: the pod is stopped (no kubelet here, so it
		// stays terminating).
		setDeleteAfter(t, ga, time.Now().Add(-time.Second))
		waitForAssignment(t, ga, "stopping the pod", func(g *v1alpha1.GPUReservation) bool {
			return hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonStoppingPods)
		})
		reclaimsBefore := counterValue(t, reclaims, testDeviceClass)
		value, err := ReclaimValue(time.Now(), "urgent job")
		if err != nil {
			t.Fatal(err)
		}
		patch := client.RawPatch(types.MergePatchType,
			[]byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, v1alpha1.AnnotationReclaim, value)))
		if err := k8sClient.Patch(ctx, ga.DeepCopy(), patch); err != nil {
			t.Fatal(err)
		}
		waitForAssignment(t, ga, "the reclaim applied", func(g *v1alpha1.GPUReservation) bool {
			return meta.IsStatusConditionTrue(g.Status.Conditions, v1alpha1.ConditionReclaimed)
		})
		// The kubelet ends the pod: the controller prunes its entry itself.
		if err := clientAs(t, nodeIdentity).Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: user.Name}},
			client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		eventually(t, waitTimeout, "reservation removed and allocation cleared", func(ctx context.Context) (bool, string) {
			c, err := getClaim(ctx, ga)
			if err != nil {
				return apierrors.IsNotFound(err), err.Error()
			}
			return len(c.Status.ReservedFor) == 0 && c.Status.Allocation == nil, fmt.Sprintf("reservedFor=%v", entryNames(c))
		})
		updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.RemoveFinalizer(c, resourcev1.Finalizer) })
		waitForAssignmentGone(t, ga)
		rec := waitForRecord(t, store, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
		if rec.EndReason != v1alpha1.UsageEndReclaimed {
			t.Errorf("end reason %q, want Reclaimed", rec.EndReason)
		}
		if n := countEvents(t, ga, corev1.EventTypeWarning, eventReclaimed); n != 1 {
			t.Errorf("%d Reclaimed events, want 1", n)
		}
		if got := counterValue(t, reclaims, testDeviceClass) - reclaimsBefore; got != 1 {
			t.Errorf("%s grew by %v, want 1", metricReclaims, got)
		}
	})
}

// TestMarkReclaimedOnce: the reclaim of a deleted reservation is applied
// once, pods or not; a live reservation, an annotation that does not count,
// or none, apply nothing.
func TestMarkReclaimedOnce(t *testing.T) {
	t.Parallel()
	now := time.Now()
	valid, err := ReclaimValue(now, "urgent job")
	if err != nil {
		t.Fatal(err)
	}
	stale, err := ReclaimValue(now.Add(-time.Hour), "old")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, value string
		live, want  bool
	}{
		{"deleted, valid", valid, false, true},
		{"live", valid, true, false},
		{"stale", stale, false, false},
		{"malformed", "{", false, false},
		{"none", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGraceReconciler(DefaultExpiryGrace)
			ga := reclaimed("mark", tc.value, now)
			if tc.live {
				ga.DeletionTimestamp = nil
			}
			r.markReclaimed(context.Background(), ga)
			r.markReclaimed(context.Background(), ga)
			if got := meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionReclaimed); got != tc.want {
				t.Errorf("Reclaimed = %v, want %v", got, tc.want)
			}
			if n := reclaimEvents(r.recorder.(*record.FakeRecorder)); (n == 1) != tc.want || n > 1 {
				t.Errorf("%d Reclaimed events, want one only when applied", n)
			}
		})
	}
}
