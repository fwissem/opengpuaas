package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// One placement at a time per pool (--serialize-per-pool). The unit tests
// cover the gate as pure functions; the envtest tests run it on pool b, whose
// two cards each hold two 40Gi partitions, playing the scheduler.

// queueAssignment is an assignment of pool p created at second sec, with the
// given phase and Reserved reason ("" for no condition).
func queueAssignment(name, pool string, sec int, phase v1alpha1.GPUReservationPhase, reason string) v1alpha1.GPUReservation {
	ga := v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "ns", UID: types.UID("uid-" + name),
			CreationTimestamp: metav1.NewTime(time.Unix(int64(1_800_000_000+sec), 0)),
		},
		Spec:   v1alpha1.GPUReservationSpec{Pool: pool},
		Status: v1alpha1.GPUReservationStatus{Phase: phase},
	}
	if reason != "" {
		status := metav1.ConditionFalse
		if reason == v1alpha1.ReasonReserved {
			status = metav1.ConditionTrue
		}
		ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: status, Reason: reason}}
	}
	return ga
}

// queueClaim is the claim of the assignment, controlled by it, reserved for
// it when reserved is true.
func queueClaim(ga *v1alpha1.GPUReservation, reserved bool) *resourcev1.ResourceClaim {
	c := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{
		Name: ClaimName(ga.Name), Namespace: ga.Namespace, Labels: map[string]string{LabelPartOf: PartOfValue},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUReservation", Name: ga.Name, UID: ga.UID, Controller: ptr.To(true),
		}},
	}}
	if reserved {
		c.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{reservationEntry(ga)}
	}
	return c
}

func names(l []*v1alpha1.GPUReservation) []string {
	out := make([]string, 0, len(l))
	for _, a := range l {
		out = append(out, a.Name)
	}
	return out
}

// TestBuildQueueView: which assignments of the pool are in flight (claim
// without their reservation), stuck (Unschedulable or PodRejected, so not
// holding the pool), waiting (Queued or not evaluated yet), and which do not
// count at all.
func TestBuildQueueView(t *testing.T) {
	const pool, other = "pool.example.com", "other.example.com"
	pending := v1alpha1.PhasePending
	all := []v1alpha1.GPUReservation{
		queueAssignment("self", pool, 5, pending, ""),
		queueAssignment("in-flight-late", pool, 3, pending, v1alpha1.ReasonWaitingForAllocation),
		queueAssignment("in-flight", pool, 1, pending, v1alpha1.ReasonWaitingForAllocation),
		queueAssignment("reserved", pool, 0, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved),
		queueAssignment("failed", pool, 0, v1alpha1.PhaseFailed, v1alpha1.ReasonNameConflict),
		queueAssignment("expired", pool, 0, v1alpha1.PhaseExpired, v1alpha1.ReasonWaitingForAllocation),
		queueAssignment("unschedulable", pool, 0, pending, v1alpha1.ReasonUnschedulable),
		queueAssignment("pod-rejected", pool, 0, pending, v1alpha1.ReasonPodRejected),
		queueAssignment("deleting", pool, 0, pending, v1alpha1.ReasonWaitingForAllocation),
		queueAssignment("other-pool", other, 0, pending, v1alpha1.ReasonWaitingForAllocation),
		queueAssignment("claim-gone", pool, 0, pending, v1alpha1.ReasonWaitingForAllocation),
		queueAssignment("claim-deleting", pool, 0, pending, v1alpha1.ReasonWaitingForAllocation),
		queueAssignment("foreign-claim", pool, 0, pending, v1alpha1.ReasonWaitingForAllocation),
		queueAssignment("just-created", pool, 2, pending, v1alpha1.ReasonQueued),
		queueAssignment("queued", pool, 4, pending, v1alpha1.ReasonQueued),
		queueAssignment("fresh", pool, 6, "", ""),
		queueAssignment("no-capacity", pool, 0, pending, v1alpha1.ReasonNoCapacity),
	}
	byName := map[string]*v1alpha1.GPUReservation{}
	for i := range all {
		byName[all[i].Name] = &all[i]
	}
	byName["deleting"].DeletionTimestamp = ptr.To(metav1.Now())
	byName["deleting"].Finalizers = []string{Finalizer}
	byName["claim-gone"].Status.ClaimName = ClaimName("claim-gone")
	claims := map[types.NamespacedName]*resourcev1.ResourceClaim{}
	add := func(c *resourcev1.ResourceClaim) {
		claims[types.NamespacedName{Namespace: c.Namespace, Name: c.Name}] = c
	}
	for _, n := range []string{"in-flight", "in-flight-late", "failed", "expired", "unschedulable", "pod-rejected", "deleting", "other-pool"} {
		add(queueClaim(byName[n], false))
	}
	add(queueClaim(byName["reserved"], true))
	deleting := queueClaim(byName["claim-deleting"], false)
	deleting.DeletionTimestamp = ptr.To(metav1.Now())
	add(deleting)
	foreign := queueClaim(byName["foreign-claim"], false)
	foreign.OwnerReferences[0].UID = "someone-else"
	add(foreign)
	created := map[types.NamespacedName]createdClaim{{Namespace: "ns", Name: "just-created"}: {uid: "uid-just-created"}}

	v := buildQueueView(byName["self"], pool, all, claims, created, queueLimit{})
	if want := []string{"in-flight", "just-created", "in-flight-late"}; !slices.Equal(names(v.InFlight), want) {
		t.Errorf("in flight = %v, want %v", names(v.InFlight), want)
	}
	if want := []string{"pod-rejected", "unschedulable"}; !slices.Equal(names(v.Stuck), want) {
		t.Errorf("stuck = %v, want %v", names(v.Stuck), want)
	}
	if want := []string{"queued", "fresh"}; !slices.Equal(names(v.Waiting), want) {
		t.Errorf("waiting = %v, want %v", names(v.Waiting), want)
	}
	if v.Queued != 1 {
		t.Errorf("queued = %d, want 1", v.Queued)
	}

	// A record of this process for another assignment of the same name
	// (deleted and created again) does not count.
	created[types.NamespacedName{Namespace: "ns", Name: "just-created"}] = createdClaim{uid: "uid-older"}
	v = buildQueueView(byName["self"], pool, all, claims, created, queueLimit{})
	if want := []string{"in-flight", "in-flight-late"}; !slices.Equal(names(v.InFlight), want) {
		t.Errorf("with a stale record: in flight = %v, want %v", names(v.InFlight), want)
	}
}

// TestDecideQueue: the assignment waits while one is in flight, or while one
// created before it waits; it goes when it is first and nothing is in
// flight, and always when serialization is off. Ties of creation time go by
// namespace, then name.
func TestDecideQueue(t *testing.T) {
	const pool = "pool.example.com"
	mk := func(name string, sec int) *v1alpha1.GPUReservation {
		ga := queueAssignment(name, pool, sec, v1alpha1.PhasePending, v1alpha1.ReasonQueued)
		return &ga
	}
	self := mk("m", 10)
	flight := mk("flight", 1)
	early, tie, late := mk("early", 5), mk("a-same-second", 10), mk("z-same-second", 10)

	tests := []struct {
		name     string
		view     queueView
		enabled  bool
		wait     bool
		ahead    string
		position int
	}{
		{"nothing in flight, nobody earlier", queueView{Waiting: []*v1alpha1.GPUReservation{late}}, true, false, "", 1},
		{"in flight", queueView{InFlight: []*v1alpha1.GPUReservation{flight}}, true, true, "flight", 1},
		{"in flight and earlier waiting", queueView{InFlight: []*v1alpha1.GPUReservation{flight}, Waiting: []*v1alpha1.GPUReservation{early, tie, late}}, true, true, "flight", 3},
		{"earlier waiting only", queueView{Waiting: []*v1alpha1.GPUReservation{early, late}}, true, true, "early", 2},
		{"stuck only", queueView{Stuck: []*v1alpha1.GPUReservation{flight}}, true, false, "", 1},
		{"off", queueView{InFlight: []*v1alpha1.GPUReservation{flight}, Waiting: []*v1alpha1.GPUReservation{early}}, false, false, "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := decideQueue(self, tt.view, tt.enabled, queueLimit{})
			ahead := ""
			if d.Ahead != nil {
				ahead = d.Ahead.Name
			}
			if d.Wait != tt.wait || ahead != tt.ahead || d.Position != tt.position {
				t.Errorf("decideQueue = wait %v, ahead %q, position %d; want %v, %q, %d", d.Wait, ahead, d.Position, tt.wait, tt.ahead, tt.position)
			}
		})
	}

	d := decideQueue(self, queueView{InFlight: []*v1alpha1.GPUReservation{flight}, Waiting: []*v1alpha1.GPUReservation{early}}, true, queueLimit{})
	if got, want := queuedMessage(self, pool, d), "waiting for the placement of ns/flight in pool pool.example.com to finish (position 2)"; got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
}

// TestQueueTimeoutCap: with --serialize-timeout, a claim that has waited for
// its reservation for longer than the cap no longer holds the pool, the
// recheck falls when the next cap expires, and once nothing is in flight a
// waiting assignment older than the cap is not waited for.
func TestQueueTimeoutCap(t *testing.T) {
	const pool = "pool.example.com"
	now := time.Unix(1_800_001_000, 0)
	lim := queueLimit{Now: now, Timeout: 5 * time.Minute}
	pending := v1alpha1.PhasePending
	all := []v1alpha1.GPUReservation{
		queueAssignment("self", pool, 900, pending, ""),
		queueAssignment("old", pool, 1, pending, v1alpha1.ReasonWaitingForAllocation),
		queueAssignment("recent", pool, 2, pending, v1alpha1.ReasonWaitingForAllocation),
		queueAssignment("recorded-old", pool, 3, pending, v1alpha1.ReasonQueued),
	}
	claims := map[types.NamespacedName]*resourcev1.ResourceClaim{}
	for i, age := range []time.Duration{6 * time.Minute, 4 * time.Minute} {
		c := queueClaim(&all[i+1], false)
		c.CreationTimestamp = metav1.NewTime(now.Add(-age))
		claims[types.NamespacedName{Namespace: c.Namespace, Name: c.Name}] = c
	}
	created := map[types.NamespacedName]createdClaim{
		{Namespace: "ns", Name: "recorded-old"}: {uid: "uid-recorded-old", at: now.Add(-10 * time.Minute)},
	}

	v := buildQueueView(&all[0], pool, all, claims, created, lim)
	if want := []string{"recent"}; !slices.Equal(names(v.InFlight), want) {
		t.Errorf("in flight = %v, want %v", names(v.InFlight), want)
	}
	if want := []string{"old", "recorded-old"}; !slices.Equal(names(v.TimedOut), want) {
		t.Errorf("timed out = %v, want %v", names(v.TimedOut), want)
	}
	d := decideQueue(&all[0], v, true, lim)
	if !d.Wait || d.Ahead.Name != "recent" {
		t.Fatalf("decision = %+v, want to wait for recent", d)
	}
	// recent's claim is 4m old: the cap releases it in 1m.
	if want := time.Minute + 10*time.Millisecond; d.Recheck != want || queueRequeue(d) != queuedRequeue {
		t.Errorf("recheck = %s, requeue %s; want %s and the 15s fallback first", d.Recheck, queueRequeue(d), want)
	}

	// Two minutes later recent is past the cap too: nothing holds the pool.
	lim.Now = now.Add(2 * time.Minute)
	v = buildQueueView(&all[0], pool, all, claims, created, lim)
	if d := decideQueue(&all[0], v, true, lim); d.Wait || len(v.InFlight) != 0 {
		t.Errorf("after the cap: in flight %v, decision %+v; want to go", names(v.InFlight), d)
	}
	// Without a cap the old claims still hold the pool.
	v = buildQueueView(&all[0], pool, all, claims, created, queueLimit{Now: lim.Now})
	if len(v.InFlight) != 3 {
		t.Errorf("without a cap: in flight = %v, want all three", names(v.InFlight))
	}

	// A stuck head: an earlier waiting assignment older than the cap is not
	// waited for once nothing is in flight; a recent one is, with a recheck
	// at its cap.
	self := queueAssignment("self", pool, 1000, pending, "")
	head := queueAssignment("head", pool, 1, pending, v1alpha1.ReasonQueued)
	lim = queueLimit{Now: now, Timeout: 5 * time.Minute}
	d = decideQueue(&self, queueView{Waiting: []*v1alpha1.GPUReservation{&head}}, true, lim)
	if d.Wait || len(d.SkippedHeads) != 1 {
		t.Errorf("stuck head: %+v, want to go past it", d)
	}
	head.CreationTimestamp = metav1.NewTime(now.Add(-time.Minute))
	d = decideQueue(&self, queueView{Waiting: []*v1alpha1.GPUReservation{&head}}, true, lim)
	if !d.Wait || d.Ahead.Name != "head" || d.Recheck != 4*time.Minute+10*time.Millisecond {
		t.Errorf("recent head: %+v, want to wait for it, recheck in 4m", d)
	}
	// While something is in flight the head keeps its place, however old.
	head.CreationTimestamp = metav1.NewTime(now.Add(-time.Hour))
	flight := queueAssignment("flight", pool, 0, pending, v1alpha1.ReasonWaitingForAllocation)
	d = decideQueue(&self, queueView{InFlight: []*v1alpha1.GPUReservation{&flight}, Since: map[types.UID]time.Time{flight.UID: now.Add(-time.Second)},
		Waiting: []*v1alpha1.GPUReservation{&head}}, true, lim)
	if !d.Wait || d.Position != 2 || len(d.SkippedHeads) != 0 {
		t.Errorf("old head behind a claim in flight: %+v, want position 2", d)
	}
	if got := queueRequeue(queueDecision{Recheck: 2 * time.Second}); got != 2*time.Second {
		t.Errorf("queueRequeue with a 2s cap = %s, want 2s", got)
	}
}

// TestQueuePredicates: the events that can release a pool's gate.
func TestQueuePredicates(t *testing.T) {
	ga := queueAssignment("a", "p", 0, v1alpha1.PhasePending, v1alpha1.ReasonWaitingForAllocation)
	same := ga.DeepCopy()
	same.Status.Conditions[0].Message = "other message"
	reserved := ga.DeepCopy()
	reserved.Status.Phase = v1alpha1.PhaseReserved
	unschedulable := ga.DeepCopy()
	unschedulable.Status.Conditions[0].Reason = v1alpha1.ReasonUnschedulable
	deleting := ga.DeepCopy()
	deleting.DeletionTimestamp = ptr.To(metav1.Now())

	p := queueReleasePredicate()
	for _, tt := range []struct {
		name string
		n    *v1alpha1.GPUReservation
		want bool
	}{{"message only", same, false}, {"reserved", reserved, true}, {"unschedulable", unschedulable, true}, {"deletion", deleting, true}} {
		if got := p.Update(event.UpdateEvent{ObjectOld: &ga, ObjectNew: tt.n}); got != tt.want {
			t.Errorf("assignment update %s: %v, want %v", tt.name, got, tt.want)
		}
	}
	if p.Create(event.CreateEvent{Object: &ga}) || !p.Delete(event.DeleteEvent{Object: &ga}) {
		t.Error("assignment create must not pass, delete must")
	}

	claim := queueClaim(&ga, false)
	withEntry := queueClaim(&ga, true)
	allocated := claim.DeepCopy()
	allocated.Status.Allocation = &resourcev1.AllocationResult{}
	cp := claimReservationChangedPredicate()
	if !cp.Update(event.UpdateEvent{ObjectOld: claim, ObjectNew: withEntry}) {
		t.Error("claim reservation added: want pass")
	}
	if cp.Update(event.UpdateEvent{ObjectOld: claim, ObjectNew: allocated}) {
		t.Error("claim allocated without a reservation change: want no pass")
	}
	if !cp.Delete(event.DeleteEvent{Object: claim}) {
		t.Error("claim deletion: want pass")
	}
}

// TestQueueLengths counts the queued assignments per pool, zero for a pool
// with none.
func TestQueueLengths(t *testing.T) {
	deleting := queueAssignment("d", "a", 0, v1alpha1.PhasePending, v1alpha1.ReasonQueued)
	deleting.DeletionTimestamp = ptr.To(metav1.Now())
	got := queueLengths([]string{"a", "b"}, []v1alpha1.GPUReservation{
		queueAssignment("1", "a", 0, v1alpha1.PhasePending, v1alpha1.ReasonQueued),
		queueAssignment("2", "a", 0, v1alpha1.PhasePending, v1alpha1.ReasonQueued),
		queueAssignment("3", "a", 0, v1alpha1.PhasePending, v1alpha1.ReasonWaitingForAllocation),
		queueAssignment("4", "unlisted", 0, v1alpha1.PhasePending, v1alpha1.ReasonQueued),
		deleting,
	})
	if got["a"] != 2 || got["b"] != 0 || len(got) != 2 {
		t.Errorf("queueLengths = %v, want a=2 b=0", got)
	}
}

// queueLengthValue returns opengpuaas_queue_length of the pool.
func queueLengthValue(t *testing.T, pool string) float64 {
	t.Helper()
	f := gather(t)[metricQueueLength]
	if f == nil {
		return 0
	}
	for _, m := range f.GetMetric() {
		if labelValue(m, "pool") == pool {
			return m.GetGauge().GetValue()
		}
	}
	return 0
}

// waitQueued waits until the assignment is Pending, Queued behind ahead at
// the position, and checks that it has no claim.
func waitQueued(t *testing.T, ga, ahead *v1alpha1.GPUReservation, position int) {
	t.Helper()
	want := fmt.Sprintf("waiting for the placement of %s/%s in pool %s to finish (position %d)", ahead.Namespace, ahead.Name, testPoolB, position)
	waitForAssignment(t, ga, "Queued: "+want, func(g *v1alpha1.GPUReservation) bool {
		c := reservedCondition(g)
		return g.Status.Phase == v1alpha1.PhasePending && c != nil && c.Reason == v1alpha1.ReasonQueued && c.Message == want
	})
	if _, err := getClaim(testCtx(t), ga); !apierrors.IsNotFound(err) {
		t.Errorf("claim of queued assignment %s: got %v, want not found", ga.Name, err)
	}
}

// waitClaimed waits for the assignment's claim and returns the card it
// prefers.
func waitClaimed(t *testing.T, ga *v1alpha1.GPUReservation) string {
	t.Helper()
	waitForAssignment(t, ga, "phase Pending with a claim", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation)
	})
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatalf("get claim of %s: %v", ga.Name, err)
	}
	if ourEntry(claim, ga) != nil {
		t.Errorf("claim of %s is already reserved", ga.Name)
	}
	return claim.Annotations[AnnotationPreferredCard]
}

// queueOnPoolB creates 40Gi assignments of pool b, in the order of names,
// released when the test ends. Creation times have a resolution of one
// second and ties go by name, so the names must sort in creation order.
func queueOnPoolB(t *testing.T, names ...string) []*v1alpha1.GPUReservation {
	t.Helper()
	if !slices.IsSorted(names) {
		t.Fatalf("names %v do not sort in creation order", names)
	}
	requirePoolBFree(t)
	ns := newNamespace(t, true)
	var out []*v1alpha1.GPUReservation
	for _, n := range names {
		ga := createAssignment(t, ns, n, time.Hour, onPool(testPoolB, "40Gi"))
		// Released even when the test fails: the next tests need pool b free.
		t.Cleanup(func() { releaseAssignment(t, ga) })
		out = append(out, ga)
	}
	return out
}

// TestQueueSecondWaitsForFirst: of two assignments created together, the
// second waits (Queued, position 1, one event) while the first's claim waits
// for the scheduler. The scheduler places the first on card 1 although its
// claim preferred card 0; once it is reserved, the second goes on and its
// claim prefers card 1, the card with the least remaining capacity: it saw
// the first's placement.
func TestQueueSecondWaitsForFirst(t *testing.T) {
	// The suite's two-second cap can expire before the next publication.
	// Exercise normal placement here. TestQueueTimeout covers cap expiry.
	q := testReconciler.queues
	previous := q.timeoutNs.Swap(int64(DefaultSerializeTimeout))
	t.Cleanup(func() { q.timeoutNs.Store(previous) })
	gas := queueOnPoolB(t, "q-1-first", "q-2-second")
	first, second := gas[0], gas[1]
	if card := waitClaimed(t, first); card != testCardB {
		t.Fatalf("first claim prefers %q, want %q on an empty pool", card, testCardB)
	}
	waitQueued(t, second, first, 1)
	// The publisher can still be reporting a snapshot from before the
	// second assignment queued. Wait for the gauge before placing the first.
	eventually(t, waitTimeout, "queue length 1", func(context.Context) (bool, string) {
		n, present := queueMetricSeries(t, testPoolB)
		return present && n == 1, fmt.Sprintf("%v (present %t)", n, present)
	})
	waitQueued(t, second, first, 1)

	reserveThrough(t, first, "gpu-1-partition-0", SubRequestAny)
	if card := waitClaimed(t, second); card != testCardB1 {
		t.Errorf("second claim prefers %q, want %q, where the first landed", card, testCardB1)
	}
	if n := countEvents(t, second, corev1.EventTypeNormal, eventQueued); n != 1 {
		t.Errorf("%d Queued events, want exactly one", n)
	}
	eventually(t, waitTimeout, "queue length 0", func(context.Context) (bool, string) {
		n, present := queueMetricSeries(t, testPoolB)
		return present && n == 0, fmt.Sprintf("%v (present %t)", n, present)
	})
}

// TestQueueKeepsCreationOrder: three assignments created together are
// placed in creation order, and the positions follow it.
func TestQueueKeepsCreationOrder(t *testing.T) {
	gas := queueOnPoolB(t, "q1", "q2", "q3")
	waitClaimed(t, gas[0])
	waitQueued(t, gas[1], gas[0], 1)
	waitQueued(t, gas[2], gas[0], 2)

	reserveThrough(t, gas[0], "gpu-0-partition-0", SubRequestPreferred)
	if card := waitClaimed(t, gas[1]); card != testCardB {
		t.Errorf("second claim prefers %q, want %q, half used", card, testCardB)
	}
	waitQueued(t, gas[2], gas[1], 1)

	reserveThrough(t, gas[1], "gpu-0-partition-1", SubRequestPreferred)
	if card := waitClaimed(t, gas[2]); card != testCardB1 {
		t.Errorf("third claim prefers %q, want %q (card 0 is full)", card, testCardB1)
	}
}

// TestQueueReleasedByUnschedulable: an assignment whose allocation pod
// stays unschedulable past the window no longer holds the pool.
func TestQueueReleasedByUnschedulable(t *testing.T) {
	gas := queueOnPoolB(t, "q-1-stuck", "q-2-next")
	waitClaimed(t, gas[0])
	waitQueued(t, gas[1], gas[0], 1)

	pod := waitForPod(t, gas[0])
	pod.Status.Phase = corev1.PodPending
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable,
		Message: "0/1 nodes are available: cannot allocate all claims", LastTransitionTime: metav1.Now(),
	}}
	if err := k8sClient.Status().Update(testCtx(t), pod); err != nil {
		t.Fatalf("update pod status: %v", err)
	}
	// The suite's UnschedulableAfter is one second.
	waitForAssignment(t, gas[0], "reason Unschedulable", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonUnschedulable)
	})
	waitClaimed(t, gas[1])
}

// TestQueueReleasedByDeletion: deleting the assignment in flight releases
// the pool.
func TestQueueReleasedByDeletion(t *testing.T) {
	gas := queueOnPoolB(t, "q-1-deleted", "q-2-after")
	waitClaimed(t, gas[0])
	waitQueued(t, gas[1], gas[0], 1)
	if err := k8sClient.Delete(testCtx(t), gas[0]); err != nil {
		t.Fatalf("delete assignment: %v", err)
	}
	waitClaimed(t, gas[1])
}

// TestQueueOff: with --serialize-per-pool=false (switched on the running
// reconciler), assignments created together get their claims at once.
func TestQueueOff(t *testing.T) {
	testReconciler.setSerializePerPool(false)
	t.Cleanup(func() { testReconciler.setSerializePerPool(true) })
	gas := queueOnPoolB(t, "off-1", "off-2")
	waitClaimed(t, gas[0])
	waitClaimed(t, gas[1])
	if n := countEvents(t, gas[1], corev1.EventTypeNormal, eventQueued); n != 0 {
		t.Errorf("%d Queued events with serialization off, want none", n)
	}
}

// TestQueueTimeout: an assignment whose allocation pod never gets a verdict
// from the scheduler holds its pool for --serialize-timeout at most (two
// seconds in this suite); then the next one goes ahead, woken by its
// requeue, not by an event.
func TestQueueTimeout(t *testing.T) {
	gas := queueOnPoolB(t, "q-1-silent", "q-2-patient")
	waitClaimed(t, gas[0])
	waitQueued(t, gas[1], gas[0], 1)
	start := time.Now()
	waitClaimed(t, gas[1])
	// Claim creation times are whole seconds, so the cap can expire up to
	// a second early.
	if waited := time.Since(start); waited > 10*time.Second {
		t.Errorf("the second waited %s, want about the two-second cap", waited)
	}
	got, err := getAssignment(testCtx(t), gas[0])
	if err != nil {
		t.Fatal(err)
	}
	if !hasCondition(got, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation) {
		t.Errorf("first after the cap: %s, want still waiting for allocation", describe(got))
	}
}

// gateReader is a cache holding fixed namespaces and assignments that never
// shows a claim, as a cache that lags behind every claim just created.
type gateReader struct {
	client.Client
	namespaces  []corev1.Namespace
	assignments []v1alpha1.GPUReservation
}

func (g gateReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if ns, ok := obj.(*corev1.Namespace); ok {
		for i := range g.namespaces {
			if g.namespaces[i].Name == key.Name {
				g.namespaces[i].DeepCopyInto(ns)
				return nil
			}
		}
	}
	return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
}

// List serves the assignments, only those of one pool for the spec.pool
// index, as the cache does.
func (g gateReader) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	l, ok := list.(*v1alpha1.GPUReservationList)
	if !ok {
		return fmt.Errorf("list %T is not supported", list)
	}
	o := &client.ListOptions{}
	o.ApplyOptions(opts)
	pool, byPool := "", false
	if o.FieldSelector != nil {
		pool, byPool = o.FieldSelector.RequiresExactMatch(gpuReservationPoolField)
	}
	for i := range g.assignments {
		if !byPool || g.assignments[i].Spec.Pool == pool {
			l.Items = append(l.Items, *g.assignments[i].DeepCopy())
		}
	}
	return nil
}

// TestQuotaGateConcurrent: eight requests of one team, from two namespaces,
// race for a pool whose limit holds two of them, over a cache that never
// shows the claims created. The pool's lock and the claims it records let
// exactly two through, with serialization on and off.
func TestQuotaGateConcurrent(t *testing.T) {
	const pool, team = "gate.example.com", "gate-team"
	limit := resource.MustParse("40Gi")
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("serialize %v", on), func(t *testing.T) {
			r := &GPUReservationReconciler{
				queues:        newPoolQueues(on, 0),
				teamPublisher: NewTeamPublisher(nil, nil, types.NamespacedName{}),
				warned:        &sync.Map{},
			}
			reader := gateReader{}
			for _, name := range []string{"gate-a", "gate-b"} {
				reader.namespaces = append(reader.namespaces, corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
					Name: name, Labels: map[string]string{teams.DefaultTeamKey: team},
				}})
			}
			for i := range 8 {
				ga := queueAssignment(fmt.Sprintf("req-%d", i), pool, i, v1alpha1.PhasePending,
					v1alpha1.ReasonNoCapacity)
				ga.Namespace = reader.namespaces[i%2].Name
				ga.Spec.Memory = sliceOf("20Gi")
				reader.assignments = append(reader.assignments, ga)
			}
			r.client = reader
			var passed atomic.Int32
			var wg sync.WaitGroup
			for i := range reader.assignments {
				wg.Go(func() {
					ga := &reader.assignments[i]
					turn, v, err := r.enterPool(context.Background(), ga, pool, nil)
					if err != nil {
						t.Errorf("enter the pool: %v", err)
						return
					}
					defer turn.done()
					req := quota.Request{Team: team, Pool: pool, Namespace: ga.Namespace, Memory: *ga.Spec.Memory}
					if quota.Check(req, quota.Limits{Team: &limit}, v.Held[team]).Allowed {
						turn.claimCreated(ga)
						passed.Add(1)
					}
				})
			}
			wg.Wait()
			if n := passed.Load(); n != 2 {
				t.Errorf("requests through the gate = %d, want 2", n)
			}
		})
	}
}

// selectorReader is a gateReader that records the field selector of its
// last List.
type selectorReader struct {
	gateReader
	selector *string
}

func (s selectorReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	o := &client.ListOptions{}
	o.ApplyOptions(opts)
	if o.FieldSelector != nil {
		*s.selector = o.FieldSelector.String()
	}
	return s.gateReader.List(ctx, list, opts...)
}

// TestReadQueueListsThePoolOnly: the pool's view, read under its lock, lists
// the reservations of the pool through the spec.pool index, not every
// reservation of the cluster.
func TestReadQueueListsThePoolOnly(t *testing.T) {
	const pool = "gate.example.com"
	var selector string
	ga := queueAssignment("self", pool, 0, v1alpha1.PhasePending, "")
	r := &GPUReservationReconciler{
		client: selectorReader{gateReader: gateReader{assignments: []v1alpha1.GPUReservation{ga}},
			selector: &selector},
		queues:        newPoolQueues(true, 0),
		teamPublisher: NewTeamPublisher(nil, nil, types.NamespacedName{}),
		warned:        &sync.Map{},
	}
	turn, _, err := r.enterPool(context.Background(), &ga, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	turn.done()
	if want := gpuReservationPoolField + "=" + pool; selector != want {
		t.Errorf("field selector of the pool's list = %q, want %q", selector, want)
	}
}

// TestAssignmentsOfPoolByIndex: a GPUPool change maps to the reservations
// of its pool read through the spec.pool index.
func TestAssignmentsOfPoolByIndex(t *testing.T) {
	const pool = "gate.example.com"
	var selector string
	ga := queueAssignment("held", pool, 0, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
	r := &GPUReservationReconciler{client: selectorReader{gateReader: gateReader{assignments: []v1alpha1.GPUReservation{ga}}, selector: &selector}}
	reqs := r.assignmentsOfPool(context.Background(), &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: pool}})
	if want := gpuReservationPoolField + "=" + pool; selector != want || len(reqs) != 1 {
		t.Errorf("selector %q and %d requests, want %q and 1", selector, len(reqs), want)
	}
}

// TestHeldOfTeamForClaimRequeuesOverQuota: a claim gone requeues the
// team's Reserved reservations of the pool and every one still flagged
// WithinQuota=False, a Pending one included, so that a stale "over its
// limit" clears; other reservations and other teams' are left alone.
func TestHeldOfTeamForClaimRequeuesOverQuota(t *testing.T) {
	const pool, team = "gate.example.com", "gate-team"
	ns := func(name, team string) corev1.Namespace {
		return corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name,
			Labels: map[string]string{teams.DefaultTeamKey: team}}}
	}
	in := func(name, namespace string, phase v1alpha1.GPUReservationPhase, reason string) v1alpha1.GPUReservation {
		ga := queueAssignment(name, pool, 0, phase, reason)
		ga.Namespace = namespace
		return ga
	}
	reserved := in("reserved", "gate-a", v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
	over := in("over", "gate-a", v1alpha1.PhasePending, v1alpha1.ReasonWaitingForAllocation)
	setCondition(&over, v1alpha1.ConditionWithinQuota, metav1.ConditionFalse, v1alpha1.ReasonOverQuota, "over")
	plain := in("plain", "gate-a", v1alpha1.PhasePending, v1alpha1.ReasonQueued)
	other := in("other", "gate-b", v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
	r := &GPUReservationReconciler{
		client: gateReader{
			namespaces:  []corev1.Namespace{ns("gate-a", team), ns("gate-b", "another")},
			assignments: []v1alpha1.GPUReservation{reserved, over, plain, other},
		},
		teamPublisher: NewTeamPublisher(nil, nil, types.NamespacedName{}),
	}
	gone := buildClaim(&reserved, pool, pool, nil)
	var got []string
	for _, req := range r.heldOfTeamForClaim(context.Background(), gone) {
		got = append(got, req.Name)
	}
	slices.Sort(got)
	if want := []string{"over", "reserved"}; !slices.Equal(got, want) {
		t.Errorf("requeued %v, want %v", got, want)
	}
}

// listRecorder is gateReader recording the field selector of each list.
type listRecorder struct {
	gateReader
	selectors *[]string
}

func (l listRecorder) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	o := &client.ListOptions{}
	o.ApplyOptions(opts)
	sel := ""
	if o.FieldSelector != nil {
		sel = o.FieldSelector.String()
	}
	*l.selectors = append(*l.selectors, sel)
	return l.gateReader.List(ctx, list, opts...)
}

// requestNames are the names of reqs, sorted.
func requestNames(reqs []reconcile.Request) []string {
	got := make([]string, 0, len(reqs))
	for _, req := range reqs {
		got = append(got, req.Name)
	}
	slices.Sort(got)
	return got
}

// TestClaimMappersIgnoreForeignClaims (F10, F8): a claim a namespace user
// labelled as the portal's, with no device class, or with an owner
// reference to a reservation but no pool, requeues nothing: before, its
// empty class stood for every pool and its change requeued every queued and
// waiting reservation of the cluster.
func TestClaimMappersIgnoreForeignClaims(t *testing.T) {
	const pool = "gate.example.com"
	queued := queueAssignment("queued", pool, 0, v1alpha1.PhasePending, v1alpha1.ReasonQueued)
	waiting := queueAssignment("waiting", pool, 1, v1alpha1.PhasePending, v1alpha1.ReasonNoCapacity)
	var selectors []string
	r := &GPUReservationReconciler{
		client:        listRecorder{gateReader: gateReader{assignments: []v1alpha1.GPUReservation{queued, waiting}}, selectors: &selectors},
		queues:        newPoolQueues(true, 0),
		teamPublisher: NewTeamPublisher(nil, nil, types.NamespacedName{}),
	}
	bare := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "mine", Namespace: "tenant",
		Labels: map[string]string{LabelPartOf: PartOfValue}}}
	forged := queueClaim(&queued, false)
	forged.Namespace = "tenant"
	mappers := map[string]func(context.Context, client.Object) []reconcile.Request{
		"queuedForClaim": r.queuedForClaim, "noCapacityAssignmentsForClaim": r.noCapacityAssignmentsForClaim,
		"heldOfTeamForClaim": r.heldOfTeamForClaim,
	}
	for _, claim := range []*resourcev1.ResourceClaim{bare, forged} {
		for name, mapper := range mappers {
			if got := requestNames(mapper(context.Background(), claim)); len(got) != 0 {
				t.Errorf("%s of a claim with no pool (owner %v) requeued %v, want none", name, claim.OwnerReferences != nil, got)
			}
		}
	}
	if len(selectors) != 0 {
		t.Errorf("a claim with no pool still listed the reservations %d times", len(selectors))
	}
}

// TestPoolMappersListOnePool (F19, F10): the claim and slice mappers read
// the reservations of one pool through the spec.pool index, never the whole
// cache, and requeue only that pool's.
func TestPoolMappersListOnePool(t *testing.T) {
	const pool, other = "gate.example.com", "other.example.com"
	mine := queueAssignment("mine", pool, 0, v1alpha1.PhasePending, v1alpha1.ReasonNoCapacity)
	theirs := queueAssignment("theirs", other, 1, v1alpha1.PhasePending, v1alpha1.ReasonNoCapacity)
	var selectors []string
	r := &GPUReservationReconciler{
		client:        listRecorder{gateReader: gateReader{assignments: []v1alpha1.GPUReservation{mine, theirs}}, selectors: &selectors},
		queues:        newPoolQueues(true, 0),
		teamPublisher: NewTeamPublisher(nil, nil, types.NamespacedName{}),
		cfg:           Config{Pools: []string{pool}},
	}
	claim := queueClaim(&mine, false)
	claim.Spec = buildClaim(&mine, pool, pool, nil).Spec
	slice := &resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{Driver: pool}}
	for name, got := range map[string][]reconcile.Request{
		"queuedForClaim":                r.queuedForClaim(context.Background(), claim),
		"noCapacityAssignmentsForClaim": r.noCapacityAssignmentsForClaim(context.Background(), claim),
		"assignmentsForSlice":           r.assignmentsForSlice(context.Background(), slice),
	} {
		if names := requestNames(got); !slices.Equal(names, []string{"mine"}) {
			t.Errorf("%s requeued %v, want [mine]", name, names)
		}
	}
	for _, sel := range selectors {
		if sel != gpuReservationPoolField+"="+pool {
			t.Errorf("a mapper listed the reservations with the field selector %q, want %s=%s", sel, gpuReservationPoolField, pool)
		}
	}
	if len(selectors) == 0 {
		t.Error("no list recorded")
	}
}

// TestTakeTurnQueuedMessageVisibility (F6): through takeTurn, the production
// caller, the Reserved condition and the recorded Queued event name the
// in-flight reservation ahead only as the reader may see it: its namespace and
// name in the reader's own namespace, only the namespace of a team's other
// namespace, and nothing of another team's (or of an unknown team's).
func TestTakeTurnQueuedMessageVisibility(t *testing.T) {
	const pool = "pool.example.com"
	tests := []struct {
		name                     string
		aheadNS, aheadTeam, team string
		want                     string
	}{
		{"same namespace", "ns", "team-a", "team-a", "ns/alice-llama-finetune"},
		{"same team, other namespace", "team-a-two", "team-a", "team-a", "a reservation of namespace team-a-two of your team"},
		{"other team", "team-b-secret", "team-b", "team-a", "a reservation of another team"},
		{"reader's team unknown", "team-b-secret", "", "", "a reservation of another team"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ahead := queueAssignment("alice-llama-finetune", pool, 1, v1alpha1.PhasePending, "")
			ahead.Namespace, ahead.Status.Team = tt.aheadNS, tt.aheadTeam
			self := queueAssignment("mine", pool, 10, v1alpha1.PhasePending, "")
			self.Status.Team = tt.team
			rec := record.NewFakeRecorder(4)
			r := &GPUReservationReconciler{recorder: rec, queues: newPoolQueues(true, 0)}
			v := queueView{InFlight: []*v1alpha1.GPUReservation{&ahead}, Since: map[types.UID]time.Time{}}

			if r.takeTurn(t.Context(), &self, pool, v) == 0 {
				t.Fatal("takeTurn did not queue the reservation")
			}
			wantMsg := "waiting for the placement of " + tt.want + " in pool pool.example.com to finish (position 1)"
			c := meta.FindStatusCondition(self.Status.Conditions, v1alpha1.ConditionReserved)
			if c == nil || c.Reason != v1alpha1.ReasonQueued || c.Message != wantMsg {
				t.Errorf("condition = %+v, want Queued %q", c, wantMsg)
			}
			if e := <-rec.Events; e != "Normal "+eventQueued+" "+wantMsg {
				t.Errorf("event = %q, want %q", e, "Normal "+eventQueued+" "+wantMsg)
			}
			if tt.aheadTeam != tt.team || tt.aheadNS != self.Namespace {
				if c != nil && strings.Contains(c.Message, ahead.Name) {
					t.Errorf("message %q names the reservation %q of another namespace", c.Message, ahead.Name)
				}
			}
		})
	}
}

type queueSnapshotReader struct {
	poolListFailing
	reservations       []v1alpha1.GPUReservation
	afterSnapshot      func()
	reservationListErr error
}

func (r *queueSnapshotReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	reservations, ok := list.(*v1alpha1.GPUReservationList)
	if !ok {
		return r.poolListFailing.List(ctx, list, opts...)
	}
	if r.reservationListErr != nil {
		return r.reservationListErr
	}
	reservations.Items = make([]v1alpha1.GPUReservation, len(r.reservations))
	for i := range r.reservations {
		r.reservations[i].DeepCopyInto(&reservations.Items[i])
	}
	if after := r.afterSnapshot; after != nil {
		r.afterSnapshot = nil
		after()
	}
	return nil
}

// serial: writes the registered metrics.
func TestQueuePublisherCountsPersistedQueue(t *testing.T) {
	const pool = "queue-snapshot.example.com"
	t.Cleanup(func() {
		queueLength.DeleteLabelValues(pool)
		forgetPool(pool)
	})
	first := queueAssignment("first", pool, 0, v1alpha1.PhasePending, v1alpha1.ReasonWaitingForAllocation)
	second := queueAssignment("second", pool, 1, v1alpha1.PhasePending, "")
	reader := &queueSnapshotReader{
		poolListFailing: poolListFailing{class: &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: pool}}},
		reservations:    []v1alpha1.GPUReservation{first, second},
	}
	p := NewSizesPublisher(nil, nil, Config{Pools: []string{pool}})
	p.reader = reader
	p.armGrace = func(time.Duration, func()) func() { return func() {} }
	p.newPoolsDefault = func(context.Context) (bool, bool) { return false, false }
	r := &GPUReservationReconciler{
		queues:   newPoolQueues(true, 0),
		recorder: record.NewFakeRecorder(4),
	}
	ctx := context.Background()
	if err := p.publish(ctx); err != nil {
		t.Fatalf("initial publish: %v", err)
	}
	if n := queueLengthValue(t, pool); n != 0 {
		t.Fatalf("initial queue length = %v, want 0", n)
	}
	reader.afterSnapshot = func() {
		// The publisher already copied the old reservation list. A gate turn
		// sees the first waiting for allocation and queues the second.
		q := r.queues.pool(pool)
		q.mu.Lock()
		defer q.mu.Unlock()
		if delay := r.takeTurn(ctx, &second, pool, queueView{InFlight: []*v1alpha1.GPUReservation{&first}}); delay <= 0 {
			t.Fatal("second reservation should wait for the first")
		}
		if reservedReason(&second) != v1alpha1.ReasonQueued {
			t.Fatal("second reservation did not enter the queue")
		}
		if n := queueLengthValue(t, pool); n != 0 {
			t.Errorf("gate changed queue length before publication = %v, want 0", n)
		}
		reader.reservations[1] = second
	}
	if err := p.publish(ctx); err != nil {
		t.Fatalf("overlapping publish: %v", err)
	}
	if n := queueLengthValue(t, pool); n != 0 {
		t.Errorf("queue length after old snapshot = %v, want 0", n)
	}
	if err := p.publish(ctx); err != nil {
		t.Fatalf("fresh publish: %v", err)
	}
	if n := queueLengthValue(t, pool); n != 1 {
		t.Errorf("queue length after fresh publication = %v, want 1", n)
	}
	reader.reservationListErr = context.DeadlineExceeded
	if err := p.publish(ctx); err == nil {
		t.Error("failed reservation list must request retry")
	}
	if n := queueLengthValue(t, pool); n != 1 {
		t.Errorf("queue length after failed reservation list = %v, want 1 kept", n)
	}
	reader.reservationListErr = nil
	reader.reservations = reader.reservations[:1]
	if err := p.publish(ctx); err != nil {
		t.Fatalf("publish after queue disappears: %v", err)
	}
	if n := queueLengthValue(t, pool); n != 0 {
		t.Errorf("queue length after queue disappears = %v, want 0", n)
	}
}
