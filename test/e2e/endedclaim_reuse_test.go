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
//
// Needs: pool B free at the start (its two 40Gi slices), one free 20Gi
// slice of the first pool, and the controller run with
// --release-stop-delay=1m, --expiry-stop-delay=20s and --expiry-grace=1m.

// restarts sums the restart counts of the pod's containers.
func restarts(p *corev1.Pod) int32 {
	var n int32
	for _, s := range p.Status.ContainerStatuses {
		n += s.RestartCount
	}
	return n
}

// keepsRunning checks, until until (a cluster time) on the cluster's clock,
// that pod runs on unchanged (same UID, not terminating, no restart) and is
// the only pod with labels.
func keepsRunning(t *testing.T, pod corev1.Pod, labels map[string]string, until time.Time) {
	t.Helper()
	for clusterNow(t).Before(until) {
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
//   - a new reservation of the same size in the same namespace is reserved
//     and the Deployment pointed at its claim starts its pod. (Not under the
//     old name: the pods the Deployment makes once the old reservation is
//     gone would wait for a claim of that name and take it from the new
//     reservation before its own allocation.)
func endedReuse(t *testing.T, prefix string, end endReservation) {
	t.Helper()
	requireAssignmentAPI(t)
	requireTwoSlices(t)
	meanwhileSize := card.first.slice
	if card.real {
		// The one pool is full in the asked size by then: another of its sizes.
		i := slices.IndexFunc(card.first.sizeList(), func(s string) bool { return s != card.first.slice })
		if i < 0 {
			t.Fatalf("%s has only slices of %s, this scenario needs a second size: cut the card so and set %s", card.first.name, card.first.slice, cardLayoutEnv)
		}
		meanwhileSize = card.first.sizeList()[i]
	}
	waitPoolBFree(t)
	nsA := newTestNamespace(t, prefix)
	joinTeam(t, nsA)
	nsB := newTestNamespace(t, prefix+"-other")
	joinTeam(t, nsB)

	old := poolBAssignment(nsA, "e2e-old", card.second.slice)
	createAssignment(t, old)
	old = waitReserved(t, old)
	claim := old.Status.ClaimName
	dep, labels := claimDeployment(t, nsA, prefix, claim)
	first := runningPodOf(t, nsA, labels, "")
	waitForAssignment(t, old, 3*time.Minute, "the Deployment's pod listed as a consumer", func(g *v1alpha1.GPUReservation) bool {
		return slices.Contains(g.Status.Consumers, first.Name)
	})
	filler := poolBAssignment(nsB, "e2e-fill", card.second.slice)
	createAssignment(t, filler)
	filler = waitReserved(t, filler)
	waiter := poolBAssignment(nsB, "e2e-wait", card.second.slice)
	createAssignment(t, waiter)
	waitNoCapacity(t, waiter)

	scrape := controllerScraper(t, nsA)
	used := map[string]string{"namespace": nsA, "pool": secondPool}
	poll(t, 2*time.Minute, "the namespace's quota usage counted", func(context.Context) (bool, string) {
		v := metricValue(scrape, namespaceQuotaUsed, used)
		return v > 0, fmt.Sprint(v)
	})

	stop, freed := end(t, old)
	// Checked at once, for the time left before the stop date (an expiry's
	// is 20 s); past it, the pod may only have been stopped at the stop
	// date or later, never restarted. The stop date is the controller's
	// clock, compared with the API server's (to the second, so a second is
	// added): running is expected only while surely before it.
	if clusterNow(t).Add(time.Second).Before(stop) {
		checkRunning(t, first, labels)
	} else {
		var p corev1.Pod
		err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(&first), &p)
		switch {
		case apierrors.IsNotFound(err):
			t.Logf("the stop date %s passed before the first check; pod %s already gone", stop, first.Name)
		case err != nil:
			t.Fatal(err)
		case restarts(&p) != restarts(&first) || (p.DeletionTimestamp != nil && p.DeletionTimestamp.Time.Before(stop)):
			t.Fatalf("pod %s changed before the stop date %s: restarts %d (were %d), deletion %v", p.Name, stop, restarts(&p), restarts(&first), p.DeletionTimestamp)
		}
	}
	waitForEndedDenial(t, nsA, claim, old.Name)
	scale := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":2}}`))
	if err := k8sClient.Patch(opContext(t), dep.DeepCopy(), scale); err != nil {
		t.Fatalf("scale the Deployment to 2: %v", err)
	}
	// While the old reservation exists every attempt is refused: a floor of
	// 30 s covers a ReplicaSet backoff on a slow cluster.
	waitForFailedCreate(t, nsA, labels, old.Name, max(30*time.Second, min(time.Minute, untilCluster(t, freed)-20*time.Second)))

	// The controller's own work goes on in the namespace while the old
	// reservation has ended: a reservation made then (on the first pool) is
	// allocated, its allocation pod admitted. Before the stop date when
	// there is time (a release), else before the deletion date (an expiry).
	// It needs one free slice of its size in the first pool (20Gi), and fails
	// saying so.
	meanwhileDone := false
	meanwhile := func(timeout time.Duration) {
		ga := newAssignment(nsA, "e2e-meanwhile")
		ga.Spec.Memory = sliceOf(meanwhileSize)
		createAssignment(t, ga)
		got := waitForAssignment(t, ga, timeout, "a reservation made meanwhile Reserved or NoCapacity", func(g *v1alpha1.GPUReservation) bool {
			reason, _ := reservedReason(g)
			return (g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ClaimName != "") || reason == reasonNoCapacity
		})
		if got.Status.Phase != v1alpha1.PhaseReserved {
			t.Fatalf("the first pool %s has no free %s slice for the reservation made meanwhile: free one before the run", firstPool(), meanwhileSize)
		}
		deleteAssignment(t, ga)
		meanwhileDone = true
	}
	if left := untilCluster(t, stop); left > 45*time.Second {
		meanwhile(left - 10*time.Second)
	}

	keepsRunning(t, first, labels, stop.Add(-3*time.Second))
	poll(t, untilCluster(t, stop)+time.Minute, "the Deployment's pod stopped at the stop date", func(ctx context.Context) (bool, string) {
		var p corev1.Pod
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&first), &p)
		return apierrors.IsNotFound(err) || (err == nil && p.DeletionTimestamp != nil), fmt.Sprint(err)
	})
	switch left := untilCluster(t, freed); {
	case meanwhileDone:
	case left < 20*time.Second:
		// The release scenario and the envtest cover it.
		t.Logf("no time left before the deletion date %s for a reservation made meanwhile; not checked here", freed)
	default:
		meanwhile(left - 5*time.Second)
	}
	if left := untilCluster(t, freed); left > 10*time.Second {
		// An expiry keeps the slice, counted, until the deletion date.
		if v := metricValue(scrape, namespaceQuotaUsed, used); v <= 0 {
			t.Errorf("quota usage %v %s before the deletion date, want still counted", v, left)
		}
	}
	// Until the old reservation is gone, the Deployment makes no pod; after
	// it, a pod it makes is admitted and waits for the missing claim.
	var freedAt time.Time
	poll(t, untilCluster(t, freed)+3*time.Minute, "the old claim and reservation gone, no pod made meanwhile", func(ctx context.Context) (bool, string) {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(nsA), client.MatchingLabels(labels)); err != nil {
			return false, err.Error()
		}
		cerr := k8sClient.Get(ctx, client.ObjectKey{Namespace: nsA, Name: claim}, &resourcev1.ResourceClaim{})
		gerr := k8sClient.Get(ctx, client.ObjectKeyFromObject(old), &v1alpha1.GPUReservation{})
		if gerr == nil {
			for _, p := range pods.Items {
				if p.UID != first.UID {
					t.Fatalf("pod %s of the Deployment was created while reservation %s has ended", p.Name, old.Name)
				}
			}
		}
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
	fresh := poolBAssignment(nsA, "e2e-new", card.second.slice)
	createAssignment(t, fresh)
	fresh = waitForAssignment(t, fresh, time.Minute, "the new reservation Reserved at once", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ClaimName != ""
	})
	repoint := client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(
		`{"spec":{"replicas":1,"template":{"spec":{"resourceClaims":[{"name":"gpu","resourceClaimName":%q}]}}}}`, fresh.Status.ClaimName)))
	if err := k8sClient.Patch(opContext(t), dep.DeepCopy(), repoint); err != nil {
		t.Fatalf("point the Deployment at claim %s: %v", fresh.Status.ClaimName, err)
	}
	next := runningPodOf(t, nsA, labels, first.UID)
	if got := ptr.Deref(next.Spec.ResourceClaims[0].ResourceClaimName, ""); got != fresh.Status.ClaimName {
		t.Errorf("pod %s uses claim %q, want %s", next.Name, got, fresh.Status.ClaimName)
	}
}

// TestEndedReservationRelease: endedReuse after a release. It needs --release-stop-delay of at most two minutes (as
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
	})
}

// TestEndedReservationExpiry: endedReuse after an expiry, the regression
// test of the loop: past the stop date the claim stays until the deletion
// date, and no pod is made on it. It needs --expiry-stop-delay shorter than --expiry-grace,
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
	})
}
