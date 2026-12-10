//go:build e2e && !dynamic

package e2e

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The end of a reservation used by a Deployment, and the reuse of its
// slice, on the simulated driver's static base, where the second pool has
// exactly two independent 40Gi devices: one is the ended reservation's,
// the other a filler's, so a request of another namespace waits for the
// freed one (decision 68, owner's request of 10 Dec 2026).

// restarts sums the restart counts of the pod's containers.
func restarts(p *corev1.Pod) int32 {
	var n int32
	for _, s := range p.Status.ContainerStatuses {
		n += s.RestartCount
	}
	return n
}

// keepsRunning checks, until until, that pod runs on unchanged (same UID,
// not terminating, no restart) and is the only pod with labels.
func keepsRunning(t *testing.T, pod corev1.Pod, labels map[string]string, until time.Time) {
	t.Helper()
	for time.Now().Before(until) {
		checkRunning(t, pod, labels)
		time.Sleep(pollInterval)
	}
}

// checkRunning checks once that pod runs on unchanged and is the only pod
// with labels.
func checkRunning(t *testing.T, pod corev1.Pod, labels map[string]string) {
	t.Helper()
	var pods corev1.PodList
	if err := k8sClient.List(opContext(t), &pods, client.InNamespace(pod.Namespace), client.MatchingLabels(labels)); err != nil {
		t.Fatal(err)
	}
	if len(pods.Items) != 1 {
		t.Fatalf("%d pods of %s, want only %s", len(pods.Items), labels["app"], pod.Name)
	}
	cur := pods.Items[0]
	if cur.UID != pod.UID || cur.DeletionTimestamp != nil || cur.Status.Phase != corev1.PodRunning || restarts(&cur) != restarts(&pod) {
		t.Fatalf("pod %s: uid %s (was %s), deleting %v, phase %s, restarts %d (were %d), want it running on unchanged",
			cur.Name, cur.UID, pod.UID, cur.DeletionTimestamp != nil, cur.Status.Phase, restarts(&cur), restarts(&pod))
	}
}

// onlyPod checks, for window, that no pod with labels other than uid
// exists: the owner makes none.
func onlyPod(t *testing.T, ns string, labels map[string]string, uid types.UID, window time.Duration) {
	t.Helper()
	for deadline := time.Now().Add(window); time.Now().Before(deadline); time.Sleep(pollInterval) {
		var pods corev1.PodList
		if err := k8sClient.List(opContext(t), &pods, client.InNamespace(ns), client.MatchingLabels(labels)); err != nil {
			t.Fatal(err)
		}
		for _, p := range pods.Items {
			if p.UID != uid {
				t.Fatalf("pod %s (%s, phase %s) of %s was created while the reservation has ended", p.Name, p.UID, p.Status.Phase, labels["app"])
			}
		}
	}
}

// namespaceQuotaUsed is the gauge of the memory a namespace holds in a pool.
const namespaceQuotaUsed = "opengpuaas_namespace_quota_used_bytes"

// endReservation ends ga and returns when its pods are stopped and when its
// slice is freed.
type endReservation func(t *testing.T, ga *v1alpha1.GPUReservation) (stop, freed time.Time)

// endedReuse checks, for a reservation of the second pool whose claim a
// Deployment uses, ended by end:
//   - until the stop date the Deployment's pod runs on unchanged, a new pod
//     on the claim is refused, the Deployment scaled to two shows
//     FailedCreate and no pod is made;
//   - a reservation created meanwhile in the same namespace is allocated;
//   - at the stop date the pod is stopped once (one PodStopped event) and no
//     pod is made again; once the slice is freed (the claim gone) the
//     request waiting in another namespace gets it within 30 s and the
//     namespace's quota usage drops;
//   - a new reservation of the same size in the same namespace (named as the
//     old one when sameName, so with the same claim name) is reserved and
//     the Deployment's pod starts on its claim (pointed at it otherwise).
func endedReuse(t *testing.T, prefix string, end endReservation, sameName bool) {
	t.Helper()
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	nsA := newTestNamespace(t, prefix)
	joinTeam(t, nsA)
	nsB := newTestNamespace(t, prefix+"-other")
	joinTeam(t, nsB)

	old := poolBAssignment(nsA, "e2e-old", "40Gi")
	createAssignment(t, old)
	old = waitReserved(t, old)
	claim := old.Status.ClaimName
	dep, labels := claimDeployment(t, nsA, prefix, claim)
	first := runningPodOf(t, nsA, labels, "")
	waitForAssignment(t, old, 3*time.Minute, "the Deployment's pod listed as a consumer", func(g *v1alpha1.GPUReservation) bool {
		return slices.Contains(g.Status.Consumers, first.Name)
	})
	filler := poolBAssignment(nsB, "e2e-fill", "40Gi")
	createAssignment(t, filler)
	filler = waitReserved(t, filler)
	waiter := poolBAssignment(nsB, "e2e-wait", "40Gi")
	createAssignment(t, waiter)
	waitNoCapacity(t, waiter)

	scrape := controllerScraper(t, nsA)
	used := map[string]string{"namespace": nsA, "pool": secondPool}
	poll(t, 2*time.Minute, "the namespace's quota usage counted", func(context.Context) (bool, string) {
		v := metricValue(scrape, namespaceQuotaUsed, used)
		return v > 0, fmt.Sprint(v)
	})

	stop, freed := end(t, old)
	// Checked at once, so that the check before the stop date never falls
	// out of a short window (an expiry's 20 s).
	if !time.Now().Before(stop) {
		t.Fatalf("the stop date %s passed before the running pod could be checked; raise the stop delay", stop)
	}
	checkRunning(t, first, labels)
	waitForEndedDenial(t, nsA, claim, old.Name)
	scale := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":2}}`))
	if err := k8sClient.Patch(opContext(t), dep.DeepCopy(), scale); err != nil {
		t.Fatalf("scale the Deployment to 2: %v", err)
	}
	waitForFailedCreate(t, nsA, labels, old.Name, min(time.Minute, time.Until(freed)-20*time.Second))

	// The controller's own work goes on in the namespace while the old
	// reservation has ended: a reservation made then (on the first pool) is
	// allocated, its allocation pod admitted. Before the stop date when
	// there is time (a release), else before the deletion date (an expiry).
	// It needs one free 20Gi slice of the first pool, and fails saying so.
	meanwhileDone := false
	meanwhile := func(timeout time.Duration) {
		ga := newAssignment(nsA, "e2e-meanwhile")
		createAssignment(t, ga)
		got := waitForAssignment(t, ga, timeout, "a reservation made meanwhile Reserved or NoCapacity", func(g *v1alpha1.GPUReservation) bool {
			reason, _ := reservedReason(g)
			return (g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ClaimName != "") || reason == reasonNoCapacity
		})
		if got.Status.Phase != v1alpha1.PhaseReserved {
			t.Fatalf("the first pool %s has no free 20Gi slice for the reservation made meanwhile: free one before the run", firstPool())
		}
		deleteAssignment(t, ga)
		meanwhileDone = true
	}
	if time.Until(stop) > 45*time.Second {
		meanwhile(time.Until(stop) - 10*time.Second)
	}

	keepsRunning(t, first, labels, stop.Add(-3*time.Second))
	poll(t, time.Until(stop)+time.Minute, "the Deployment's pod stopped at the stop date", func(ctx context.Context) (bool, string) {
		var p corev1.Pod
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&first), &p)
		return apierrors.IsNotFound(err) || (err == nil && p.DeletionTimestamp != nil), fmt.Sprint(err)
	})
	if !meanwhileDone {
		if time.Until(freed) < 20*time.Second {
			t.Fatalf("no time left before the deletion date %s to create a reservation meanwhile; raise --expiry-grace", freed)
		}
		meanwhile(time.Until(freed) - 5*time.Second)
	}
	if left := time.Until(freed); left > 10*time.Second {
		// An expiry keeps the slice, counted, until the deletion date.
		if v := metricValue(scrape, namespaceQuotaUsed, used); v <= 0 {
			t.Errorf("quota usage %v %s before the deletion date, want still counted", v, left)
		}
	}
	onlyPod(t, nsA, labels, first.UID, max(time.Until(freed)-5*time.Second, 10*time.Second))

	var freedAt time.Time
	poll(t, time.Until(freed)+3*time.Minute, "the old claim and reservation gone", func(ctx context.Context) (bool, string) {
		cerr := k8sClient.Get(ctx, client.ObjectKey{Namespace: nsA, Name: claim}, &resourcev1.ResourceClaim{})
		gerr := k8sClient.Get(ctx, client.ObjectKeyFromObject(old), &v1alpha1.GPUReservation{})
		freedAt = time.Now()
		return apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr), fmt.Sprintf("claim: %v, reservation: %v", cerr, gerr)
	})
	waitForAssignment(t, waiter, time.Minute, "the waiting request of the other namespace Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
	if d := time.Since(freedAt); d > 30*time.Second {
		t.Errorf("the waiting request got the freed slice %s after it was freed, want within 30s", d)
	}
	poll(t, 2*time.Minute, "the namespace's quota usage dropped", func(context.Context) (bool, string) {
		v := metricValue(scrape, namespaceQuotaUsed, used)
		return v <= 0, fmt.Sprint(v)
	})
	if n := podStoppedEvents(t, &first); n != 1 {
		t.Errorf("%d PodStopped events on pod %s, want 1", n, first.Name)
	}

	// Reuse in the same namespace: the filler goes, a reservation of the
	// same size takes its slice, and the Deployment runs on its claim.
	deleteAssignment(t, filler)
	poll(t, 2*time.Minute, "the filler's claim gone", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKey{Namespace: nsB, Name: filler.Status.ClaimName}, &resourcev1.ResourceClaim{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	name := "e2e-new"
	if sameName {
		name = old.Name
	}
	fresh := poolBAssignment(nsA, name, "40Gi")
	createAssignment(t, fresh)
	fresh = waitForAssignment(t, fresh, time.Minute, "the new reservation Reserved at once", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ClaimName != ""
	})
	if sameName {
		if fresh.Status.ClaimName != claim {
			t.Fatalf("the reservation named as the old one has claim %s, want %s", fresh.Status.ClaimName, claim)
		}
		pokeReplicaSets(t, nsA, labels)
	} else {
		repoint := client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(
			`{"spec":{"replicas":1,"template":{"spec":{"resourceClaims":[{"name":"gpu","resourceClaimName":%q}]}}}}`, fresh.Status.ClaimName)))
		if err := k8sClient.Patch(opContext(t), dep.DeepCopy(), repoint); err != nil {
			t.Fatalf("point the Deployment at claim %s: %v", fresh.Status.ClaimName, err)
		}
	}
	next := runningPodOf(t, nsA, labels, first.UID)
	if got := ptr.Deref(next.Spec.ResourceClaims[0].ResourceClaimName, ""); got != fresh.Status.ClaimName {
		t.Errorf("pod %s uses claim %q, want %s", next.Name, got, fresh.Status.ClaimName)
	}
}

// TestEndedReservationRelease: endedReuse after a release. The new
// reservation has another name and the Deployment is pointed at its claim.
// It needs --release-stop-delay of at most two minutes (as
// TestReleaseStopDelay).
func TestEndedReservationRelease(t *testing.T) {
	delay := deployedDuration(t, "--release-stop-delay", 15*time.Minute)
	if delay > maxE2EGrace {
		t.Fatalf("the controller runs with --release-stop-delay=%s, this test needs at most %s: add --release-stop-delay=1m to the controller's arguments in the overlay you deploy from before running the suite", delay, maxE2EGrace)
	}
	endedReuse(t, "ended-release", func(t *testing.T, ga *v1alpha1.GPUReservation) (time.Time, time.Time) {
		t.Helper()
		if err := k8sClient.Delete(opContext(t), ga.DeepCopy()); err != nil {
			t.Fatalf("release the reservation: %v", err)
		}
		got := waitForAssignment(t, ga, time.Minute, "Releasing with a published stop date", func(g *v1alpha1.GPUReservation) bool {
			return g.Status.Phase == v1alpha1.PhaseReleasing && g.Status.PodsStopAt != nil &&
				condition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse)
		})
		return got.Status.PodsStopAt.Time, got.Status.PodsStopAt.Time
	}, false)
}

// TestEndedReservationExpiry: endedReuse after an expiry, the regression
// test of the loop: past the stop date the claim stays until the deletion
// date, and no pod is made on it. The new reservation has the old one's
// name, so its claim has the same name and the Deployment, unchanged,
// runs on it. It needs --expiry-stop-delay shorter than --expiry-grace,
// both at most two minutes (as TestExpiryStopDelay).
func TestEndedReservationExpiry(t *testing.T) {
	grace := deployedExpiryGrace(t)
	delay := deployedDuration(t, "--expiry-stop-delay", 24*time.Hour)
	if grace > maxE2EGrace || delay >= grace {
		t.Fatalf("the controller runs with --expiry-grace=%s and --expiry-stop-delay=%s, this test needs a stop delay shorter than the grace, both at most %s: add --expiry-stop-delay=20s and --expiry-grace=1m to the controller's arguments in the overlay you deploy from", grace, delay, maxE2EGrace)
	}
	endedReuse(t, "ended-expiry", func(t *testing.T, ga *v1alpha1.GPUReservation) (time.Time, time.Time) {
		t.Helper()
		mustSetDuration(t, ga, time.Second)
		got := waitForAssignment(t, ga, time.Minute, "Expired with a stop date before the deletion date", func(g *v1alpha1.GPUReservation) bool {
			return g.Status.Phase == v1alpha1.PhaseExpired && g.Status.PodsStopAt != nil && g.Status.DeleteAfter != nil
		})
		stop, del := got.Status.PodsStopAt.Time, got.Status.DeleteAfter.Time
		if !stop.Before(del) {
			t.Fatalf("podsStopAt %s not before deleteAfter %s", stop, del)
		}
		return stop, del
	}, true)
}
