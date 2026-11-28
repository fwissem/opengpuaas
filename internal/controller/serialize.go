package controller

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// One placement at a time per pool (--serialize-per-pool, docs/architecture.md
// section 5, "Packing"). An assignment is in flight while its claim exists
// and carries no reservedFor entry of the assignment: the claim waits for the
// scheduler, and the pool's inventory does not show its device yet. While an
// assignment of a pool is in flight, the next assignment of the pool waits
// with reason Queued before its claim is created, so its placement sees the
// previous one. The state is read from the cache (assignments and claims),
// so it survives a restart and needs no lock object.

const (
	// queuedRequeue is the fallback while an assignment is queued; the
	// release of the gate (a reservation, a failure, a deletion) normally
	// requeues it first.
	queuedRequeue = 15 * time.Second
	// createdClaimTTL bounds how long a claim this process has just created
	// counts as in flight before the cache shows it.
	createdClaimTTL = time.Minute

	eventQueued = "Queued"
)

// poolQueues holds the in-process state of the gate: one lock per pool,
// held from the in-flight check to the claim's creation so that two
// concurrent reconciles cannot both find the pool free, and the claims
// created under it that the cache may not show yet.
type poolQueues struct {
	on atomic.Bool
	// timeoutNs is --serialize-timeout, in nanoseconds.
	timeoutNs atomic.Int64
	mu        sync.Mutex
	pools     map[string]*poolQueue
}

type poolQueue struct {
	mu sync.Mutex
	// created are the claims this process created, by assignment, until
	// the cache shows them.
	created map[types.NamespacedName]createdClaim
	// moving are the reservation moves this process started, by
	// assignment, until the reservation is back or the move is given up
	// (move.go). They count as in flight.
	moving map[types.NamespacedName]movingEntry
}

type createdClaim struct {
	uid types.UID
	at  time.Time
}

func newPoolQueues(on bool, timeout time.Duration) *poolQueues {
	q := &poolQueues{pools: map[string]*poolQueue{}}
	q.on.Store(on)
	q.timeoutNs.Store(int64(timeout))
	return q
}

func (q *poolQueues) timeout() time.Duration { return time.Duration(q.timeoutNs.Load()) }

func (q *poolQueues) enabled() bool { return q != nil && q.on.Load() }

func (q *poolQueues) pool(name string) *poolQueue {
	q.mu.Lock()
	defer q.mu.Unlock()
	p, ok := q.pools[name]
	if !ok {
		p = &poolQueue{created: map[types.NamespacedName]createdClaim{}, moving: map[types.NamespacedName]movingEntry{}}
		q.pools[name] = p
	}
	return p
}

// queueTurn is the pool's turn handed to a reconcile that may create its
// claim. The zero value (serialization off) does nothing.
type queueTurn struct{ q *poolQueue }

// claimCreated records the assignment's new claim as in flight until the
// cache shows it.
func (t queueTurn) claimCreated(ga *v1alpha1.GPUAssignment) {
	if t.q != nil {
		t.q.created[client.ObjectKeyFromObject(ga)] = createdClaim{uid: ga.UID, at: time.Now()}
	}
}

// done gives the turn back.
func (t queueTurn) done() {
	if t.q != nil {
		t.q.mu.Unlock()
	}
}

// queueLimit is the gate's clock and its cap (--serialize-timeout): an
// assignment in flight for longer than Timeout, counted from the creation of
// its claim, no longer holds the pool, nor does a waiting assignment created
// longer than Timeout ago once nothing is in flight. Zero means no cap.
type queueLimit struct {
	Now     time.Time
	Timeout time.Duration
	// MoveHold is how long a reservation move holds its pool, counted from
	// the start of the move (the Moving transition, or this process's
	// record): the move's decision cap plus Timeout. Within it the move is
	// not timed out by Timeout, past it it is, so a move that is never
	// decided cannot hold the pool for good. Zero: moves time out as any
	// placement.
	MoveHold time.Duration
}

// moveHeld reports whether a move started at since still holds its pool.
func (l queueLimit) moveHeld(since time.Time) bool {
	return l.MoveHold > 0 && l.Now.Sub(since) < l.MoveHold
}

// expired reports whether since is more than the cap ago.
func (l queueLimit) expired(since time.Time) bool {
	return l.Timeout > 0 && l.Now.Sub(since) > l.Timeout
}

// queueView is what the gate sees of a pool, apart from the assignment
// being reconciled. Every list is in queue order.
type queueView struct {
	// InFlight are the assignments whose claim waits for the scheduler.
	InFlight []*v1alpha1.GPUAssignment
	// Since is when the claim of each in-flight or timed-out assignment
	// was created, by UID.
	Since map[types.UID]time.Time
	// Stuck would be in flight, but the scheduler cannot place their claim
	// (Unschedulable) or their allocation pod is refused (PodRejected):
	// they do not hold the pool.
	Stuck []*v1alpha1.GPUAssignment
	// TimedOut would be in flight, but their claim has waited for a
	// reservation for longer than the cap: they do not hold the pool.
	TimedOut []*v1alpha1.GPUAssignment
	// Waiting are the assignments without a claim that wait for their turn:
	// queued (reason Queued) or not evaluated yet (no Reserved condition).
	Waiting []*v1alpha1.GPUAssignment
	// Queued counts the Waiting ones with reason Queued.
	Queued int
}

// queueDecision says whether the assignment waits, for whom and where.
type queueDecision struct {
	Wait bool
	// Ahead is the assignment named in the message: the first in flight,
	// else the first waiting one created before this one.
	Ahead *v1alpha1.GPUAssignment
	// Position is 1 for the next in line.
	Position int
	// Recheck is how soon the cap releases one of the assignments waited
	// for (zero: no cap).
	Recheck time.Duration
	// SkippedHeads are waiting assignments created before this one that it
	// no longer waits for: nothing is in flight and they are older than the
	// cap, so they are stuck before the gate.
	SkippedHeads []*v1alpha1.GPUAssignment
}

// queueBefore orders assignments by creation, then namespace and name.
func queueBefore(a, b *v1alpha1.GPUAssignment) bool {
	return queueCompare(a, b) < 0
}

func queueCompare(a, b *v1alpha1.GPUAssignment) int {
	if c := a.CreationTimestamp.Time.Compare(b.CreationTimestamp.Time); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Namespace, b.Namespace); c != 0 {
		return c
	}
	return cmp.Compare(a.Name, b.Name)
}

// assignmentClaimName is the claim an assignment has or will have.
func assignmentClaimName(ga *v1alpha1.GPUAssignment) string {
	if ga.Status.ClaimName != "" {
		return ga.Status.ClaimName
	}
	return ClaimName(ga.Name)
}

// buildQueueView classifies the assignments of the pool other than self.
// claims holds the claims found by assignmentClaimName (absent: none);
// created the claims this process created that the cache does not show yet.
func buildQueueView(self *v1alpha1.GPUAssignment, pool string, assignments []v1alpha1.GPUAssignment,
	claims map[types.NamespacedName]*resourcev1.ResourceClaim, created map[types.NamespacedName]createdClaim, lim queueLimit) queueView {
	v := queueView{Since: map[types.UID]time.Time{}}
	inFlight := func(a *v1alpha1.GPUAssignment, since time.Time) {
		v.Since[a.UID] = since
		// A move is not timed out by the serialize timeout while it is
		// within its hold bound (lim.MoveHold: the decision cap plus the
		// timeout, from the start of the move), as applyMove decides it
		// within the cap; past the bound it is timed out as any placement.
		if lim.expired(since) && !(isMoving(a) && lim.moveHeld(movingSince(a))) {
			v.TimedOut = append(v.TimedOut, a)
			return
		}
		v.InFlight = append(v.InFlight, a)
	}
	for i := range assignments {
		a := &assignments[i]
		if a.Spec.Pool != pool || a.UID == self.UID || !a.DeletionTimestamp.IsZero() {
			continue
		}
		if a.Status.Phase == v1alpha1.PhaseFailed || a.Status.Phase == v1alpha1.PhaseExpired {
			// A failed assignment gets no device; an expired one creates
			// no allocation pod, so its claim may never be placed.
			continue
		}
		claim, hasClaim := claims[types.NamespacedName{Namespace: a.Namespace, Name: assignmentClaimName(a)}]
		cond := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionReserved)
		rec, recorded := created[client.ObjectKeyFromObject(a)]
		// A reservation being moved holds the pool from the start of the
		// move, while its old claim is still reserved or being deleted and
		// before the new one exists; the new claim, once created, is in
		// flight as any other.
		if isMoving(a) && (!hasClaim || !claim.DeletionTimestamp.IsZero() || reservationIndex(claim.Status.ReservedFor, a.UID) >= 0) {
			inFlight(a, movingSince(a))
			continue
		}
		switch {
		case hasClaim:
			if !claim.DeletionTimestamp.IsZero() || !metav1.IsControlledBy(claim, a) ||
				reservationIndex(claim.Status.ReservedFor, a.UID) >= 0 {
				continue
			}
			if cond != nil && cond.Status == metav1.ConditionFalse &&
				(cond.Reason == v1alpha1.ReasonUnschedulable || cond.Reason == v1alpha1.ReasonPodRejected) {
				v.Stuck = append(v.Stuck, a)
				continue
			}
			inFlight(a, claim.CreationTimestamp.Time)
		case recorded && rec.uid == a.UID && a.UID != "":
			// Created by this process, not in the cache yet.
			inFlight(a, rec.at)
		case cond == nil && (a.Status.Phase == "" || a.Status.Phase == v1alpha1.PhasePending):
			v.Waiting = append(v.Waiting, a)
		case cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == v1alpha1.ReasonQueued:
			v.Waiting = append(v.Waiting, a)
			v.Queued++
		}
	}
	for _, l := range [][]*v1alpha1.GPUAssignment{v.InFlight, v.Stuck, v.TimedOut, v.Waiting} {
		slices.SortFunc(l, queueCompare)
	}
	return v
}

// decideQueue applies the gate: with serialization on, the assignment waits
// while an assignment of the pool is in flight, or while an assignment
// created before it waits for its turn. Once nothing is in flight, a waiting
// assignment created longer than the cap ago is not waited for. Off, it
// never waits.
func decideQueue(self *v1alpha1.GPUAssignment, v queueView, enabled bool, lim queueLimit) queueDecision {
	if !enabled {
		return queueDecision{}
	}
	var d queueDecision
	var earlier []*v1alpha1.GPUAssignment
	for _, w := range v.Waiting {
		if !queueBefore(w, self) {
			continue
		}
		if len(v.InFlight) == 0 && lim.expired(w.CreationTimestamp.Time) {
			d.SkippedHeads = append(d.SkippedHeads, w)
			continue
		}
		earlier = append(earlier, w)
	}
	d.Position = 1 + len(earlier)
	// recheck keeps the earliest moment the cap releases one waited for.
	recheck := func(since time.Time) {
		if lim.Timeout <= 0 {
			return
		}
		// Just past the cap: expired compares with >.
		after := max(since.Add(lim.Timeout).Sub(lim.Now)+10*time.Millisecond, 10*time.Millisecond)
		if d.Recheck == 0 || after < d.Recheck {
			d.Recheck = after
		}
	}
	switch {
	case len(v.InFlight) > 0:
		d.Ahead = v.InFlight[0]
		for _, a := range v.InFlight {
			recheck(v.Since[a.UID])
		}
	case len(earlier) > 0:
		d.Ahead = earlier[0]
		for _, a := range earlier {
			recheck(a.CreationTimestamp.Time)
		}
	}
	d.Wait = d.Ahead != nil
	return d
}

// queuedMessage is the Reserved condition's message of a queued assignment.
func queuedMessage(pool string, d queueDecision) string {
	return fmt.Sprintf("waiting for the placement of %s/%s in pool %s to finish (position %d)",
		d.Ahead.Namespace, d.Ahead.Name, pool, d.Position)
}

// queueRequeue is when a queued assignment looks again: after
// queuedRequeue, or sooner when the cap releases the pool before.
func queueRequeue(d queueDecision) time.Duration {
	if d.Recheck > 0 && d.Recheck < queuedRequeue {
		return d.Recheck
	}
	return queuedRequeue
}

// takeTurn runs the gate for an assignment about to get a claim of the
// pool. When the assignment may go on, it returns the pool's turn, which the
// caller holds until the claim is created and then gives back with done.
// When it must wait, it sets the status and returns when to look again.
func (r *GPUAssignmentReconciler) takeTurn(ctx context.Context, ga *v1alpha1.GPUAssignment, pool string) (queueTurn, time.Duration, error) {
	if !r.queues.enabled() {
		return queueTurn{}, 0, nil
	}
	q := r.queues.pool(pool)
	q.mu.Lock()
	lim := r.queueLimit(time.Now())
	v, err := r.readQueue(ctx, ga, pool, q, lim)
	if err != nil {
		q.mu.Unlock()
		return queueTurn{}, 0, err
	}
	for _, s := range v.Stuck {
		r.warnStuck(ctx, s, pool)
	}
	for _, s := range v.TimedOut {
		r.warnOnce(ctx, "queue-timeout/"+string(s.UID), fmt.Sprintf(
			"assignment %s/%s has held pool %s for more than %s without a reservation; letting others proceed",
			s.Namespace, s.Name, pool, lim.Timeout), "pool", pool, "heldSince", v.Since[s.UID].UTC().Format(time.RFC3339))
	}
	d := decideQueue(ga, v, true, lim)
	for _, s := range d.SkippedHeads {
		r.warnOnce(ctx, "queue-head-timeout/"+string(s.UID), fmt.Sprintf(
			"assignment %s/%s has waited first in the queue of pool %s for more than %s without taking its turn; letting others proceed",
			s.Namespace, s.Name, pool, lim.Timeout), "pool", pool)
	}
	queued := v.Queued
	if d.Wait {
		queued++
	}
	recordQueueLength(pool, queued)
	if !d.Wait {
		return queueTurn{q: q}, 0, nil
	}
	q.mu.Unlock()
	msg := queuedMessage(pool, d)
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if prev == nil || prev.Reason != v1alpha1.ReasonQueued {
		r.recorder.Event(ga, corev1.EventTypeNormal, eventQueued, msg)
	}
	r.setPending(ga, v1alpha1.ReasonQueued, msg)
	return queueTurn{}, queueRequeue(d), nil
}

// queueLimit is the gate's clock and caps at now.
func (r *GPUAssignmentReconciler) queueLimit(now time.Time) queueLimit {
	return queueLimit{Now: now, Timeout: r.queues.timeout(), MoveHold: r.moveDecisionCap() + r.queues.timeout()}
}

// readQueue builds the pool's view from the cache, with the claims q
// recorded, and forgets the recorded claims the cache now shows. q.mu is
// held.
func (r *GPUAssignmentReconciler) readQueue(ctx context.Context, ga *v1alpha1.GPUAssignment, pool string, q *poolQueue, lim queueLimit) (queueView, error) {
	var list v1alpha1.GPUAssignmentList
	if err := r.client.List(ctx, &list); err != nil {
		return queueView{}, fmt.Errorf("list assignments of pool %s: %w", pool, err)
	}
	claims := map[types.NamespacedName]*resourcev1.ResourceClaim{}
	live := map[types.NamespacedName]types.UID{}
	for i := range list.Items {
		a := &list.Items[i]
		if a.Spec.Pool != pool || !a.DeletionTimestamp.IsZero() {
			continue
		}
		live[client.ObjectKeyFromObject(a)] = a.UID
		key := types.NamespacedName{Namespace: a.Namespace, Name: assignmentClaimName(a)}
		var c resourcev1.ResourceClaim
		switch err := r.client.Get(ctx, key, &c); {
		case err == nil:
			claims[key] = &c
		case !apierrors.IsNotFound(err):
			return queueView{}, fmt.Errorf("get claim %s: %w", key, err)
		}
	}
	forgetMovesOf(q, live)
	created := map[types.NamespacedName]createdClaim{}
	for key, c := range q.created {
		_, seen := claims[types.NamespacedName{Namespace: key.Namespace, Name: ClaimName(key.Name)}]
		if seen || live[key] != c.uid || lim.Now.Sub(c.at) > createdClaimTTL {
			delete(q.created, key)
			continue
		}
		created[key] = c
	}
	v := buildQueueView(ga, pool, list.Items, claims, created, lim)
	addMoving(&v, q, list.Items, ga.UID, lim)
	return v, nil
}

// warnOnce logs msg at warning level once per key.
func (r *GPUAssignmentReconciler) warnOnce(ctx context.Context, key, msg string, kv ...any) {
	if _, seen := r.warned.LoadOrStore(key, struct{}{}); seen {
		return
	}
	slog.New(logr.ToSlogHandler(logf.FromContext(ctx))).WarnContext(ctx, msg, kv...)
}

// warnStuck logs, once per assignment and reason, that an assignment whose
// claim cannot be placed no longer holds its pool.
func (r *GPUAssignmentReconciler) warnStuck(ctx context.Context, ga *v1alpha1.GPUAssignment, pool string) {
	reason := ""
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil {
		reason = c.Reason
	}
	if _, seen := r.warned.LoadOrStore("queue-stuck/"+string(ga.UID)+"/"+reason, struct{}{}); seen {
		return
	}
	warn := slog.New(logr.ToSlogHandler(logf.FromContext(ctx)))
	warn.WarnContext(ctx, "an assignment of the pool waits for the scheduler but cannot be placed; "+
		"the next request of the pool goes ahead without waiting for it, so the two may compete for the same slot",
		"pool", pool, "stuckAssignment", ga.Name, "stuckNamespace", ga.Namespace, "reason", reason)
}

// queuedAssignmentsOfPool lists the queued assignments of the pool ("" for
// every pool), except the one with UID except.
func (r *GPUAssignmentReconciler) queuedAssignmentsOfPool(ctx context.Context, pool string, except types.UID) []reconcile.Request {
	if !r.queues.enabled() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, mapTimeout)
	defer cancel()
	var list v1alpha1.GPUAssignmentList
	if err := r.client.List(ctx, &list); err != nil {
		logf.FromContext(ctx).Error(err, "list assignments")
		return nil
	}
	var reqs []reconcile.Request
	for _, ga := range list.Items {
		if (pool == "" || ga.Spec.Pool == pool) && ga.UID != except && waitsForPool(&ga, v1alpha1.ReasonQueued) {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&ga)})
		}
	}
	return reqs
}

// queuedForAssignment maps a change of an assignment that can release its
// pool's gate to the queued assignments of the pool.
func (r *GPUAssignmentReconciler) queuedForAssignment(ctx context.Context, obj client.Object) []reconcile.Request {
	ga, ok := obj.(*v1alpha1.GPUAssignment)
	if !ok {
		return nil
	}
	return r.queuedAssignmentsOfPool(ctx, ga.Spec.Pool, ga.UID)
}

// queuedForClaim maps a change of a claim's reservations, or its deletion,
// to the queued assignments of the claim's pool.
func (r *GPUAssignmentReconciler) queuedForClaim(ctx context.Context, obj client.Object) []reconcile.Request {
	claim, ok := obj.(*resourcev1.ResourceClaim)
	if !ok {
		return nil
	}
	return r.queuedAssignmentsOfPool(ctx, claimClass(claim), "")
}

// reservedReason is the reason of the Reserved condition, or "".
func reservedReason(ga *v1alpha1.GPUAssignment) string {
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil {
		return c.Reason
	}
	return ""
}

// queueReleasePredicate passes the assignment events that can release the
// gate of its pool: a change of phase or of the Reserved reason (reserved,
// failed, unschedulable, or another queued assignment taking its turn), the
// end of a reservation move (Moving), the start of its deletion, and its
// deletion.
func queueReleasePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ook := e.ObjectOld.(*v1alpha1.GPUAssignment)
			n, nok := e.ObjectNew.(*v1alpha1.GPUAssignment)
			if !ook || !nok {
				return false
			}
			return o.Status.Phase != n.Status.Phase || reservedReason(o) != reservedReason(n) ||
				isMoving(o) != isMoving(n) || o.DeletionTimestamp.IsZero() != n.DeletionTimestamp.IsZero()
		},
	}
}

// claimReservationChangedPredicate passes a claim's deletion and an update
// of its reservations.
func claimReservationChangedPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ook := e.ObjectOld.(*resourcev1.ResourceClaim)
			n, nok := e.ObjectNew.(*resourcev1.ResourceClaim)
			if !ook || !nok {
				return false
			}
			return !slices.EqualFunc(o.Status.ReservedFor, n.Status.ReservedFor, func(a, b resourcev1.ResourceClaimConsumerReference) bool {
				return a.UID == b.UID
			}) || o.DeletionTimestamp.IsZero() != n.DeletionTimestamp.IsZero()
		},
	}
}

// queueLengths counts the queued assignments of each pool, for the gauge.
func queueLengths(pools []string, assignments []v1alpha1.GPUAssignment) map[string]int {
	out := make(map[string]int, len(pools))
	for _, p := range pools {
		out[p] = 0
	}
	for i := range assignments {
		a := &assignments[i]
		if _, ok := out[a.Spec.Pool]; ok && a.DeletionTimestamp.IsZero() && waitsForPool(a, v1alpha1.ReasonQueued) {
			out[a.Spec.Pool]++
		}
	}
	return out
}

// setSerializePerPool switches the gate at run time. The suite uses it to
// test --serialize-per-pool=false without a second manager.
func (r *GPUAssignmentReconciler) setSerializePerPool(on bool) {
	r.queues.on.Store(on)
}
