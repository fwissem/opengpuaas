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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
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
	// activated are the Lifetime reservations this process activated, by
	// UID, for createdClaimTTL (decideLifetime).
	activated map[types.UID]activation
	// turns are the turns members of the pool's waiting list had on their
	// own reconcile and did not take (missedOwnTurn, olderFitting).
	turns map[types.UID]missedTurn
	// slot is what this controller knows of the slot of a managed pool.
	slot slotState
}

type createdClaim struct {
	uid types.UID
	at  time.Time
	// unsure: the API server gave no certain answer, so the claim may not
	// exist. It counts for the quota, as one that was made, but it is not in
	// flight, and nobody is refused for good because of it (queueView.sure).
	unsure bool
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
		p = &poolQueue{created: map[types.NamespacedName]createdClaim{}, activated: map[types.UID]activation{}}
		q.pools[name] = p
	}
	return p
}

// queueTurn is the pool's lock, held by a reconcile from the read of the
// pool to the creation of its claim, whatever --serialize-per-pool says: the
// quota of a team in the pool is decided under it. The zero value does
// nothing.
type queueTurn struct {
	q *poolQueue
	// class is the GPUPoolClass of a managed pool, as enter read it; nil for
	// any other pool.
	class *v1alpha1.GPUPoolClass
}

// claimCreated records the assignment's new claim as held, and in flight,
// until the cache shows it.
func (t queueTurn) claimCreated(ga *v1alpha1.GPUReservation) {
	if t.q != nil {
		t.q.created[client.ObjectKeyFromObject(ga)] = createdClaim{uid: ga.UID, at: time.Now()}
		delete(t.q.turns, ga.UID) // it took its turn
	}
}

// claimUnsure records that the assignment's claim may exist (createdClaim).
// Each try that fails so comes here again: were it in flight, the time of the
// newest try would keep the pool from every team without an end. For the same
// reason it did not take its turn.
func (t queueTurn) claimUnsure(ga *v1alpha1.GPUReservation) {
	if t.q != nil {
		t.q.created[client.ObjectKeyFromObject(ga)] = createdClaim{uid: ga.UID, at: time.Now(), unsure: true}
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
}

// expired reports whether since is more than the cap ago.
func (l queueLimit) expired(since time.Time) bool {
	return l.Timeout > 0 && l.Now.Sub(since) > l.Timeout
}

// queueView is what the gate sees of a pool, apart from the assignment
// being reconciled. Every list is in queue order.
type queueView struct {
	// InFlight are the assignments whose claim waits for the scheduler.
	InFlight []*v1alpha1.GPUReservation
	// Since is when the claim of each in-flight or timed-out assignment
	// was created, by UID.
	Since map[types.UID]time.Time
	// Stuck would be in flight, but the scheduler cannot place their claim
	// (Unschedulable) or their allocation pod is refused (PodRejected):
	// they do not hold the pool.
	Stuck []*v1alpha1.GPUReservation
	// TimedOut would be in flight, but their claim has waited for a
	// reservation for longer than the cap: they do not hold the pool.
	TimedOut []*v1alpha1.GPUReservation
	// Waiting are the assignments without a claim that wait for their turn:
	// queued (reason Queued) or not evaluated yet (no Reserved condition).
	Waiting []*v1alpha1.GPUReservation
	// Queued counts the Waiting ones with reason Queued.
	Queued int
	// Capacity is the pool's waiting list: the assignments without a claim
	// that wait for capacity (OnWaitingList), every size together.
	Capacity []*v1alpha1.GPUReservation
	// Held is the memory each team holds in the pool, by the current team
	// of each namespace (holdings), the claims recorded in created included.
	Held map[string][]quota.Holding
	// Unsure are the reservations of Held whose claim may not exist.
	Unsure map[types.NamespacedName]bool
	// Waiters are the members of Capacity by the current team of their
	// namespace, for the waiting-list bound (overWaitingLimit).
	Waiters map[string][]*v1alpha1.GPUReservation
	// lim is the clock and cap the view was read with.
	lim queueLimit
}

// sure is held without the claims that may not exist: what a request may be
// refused for good for.
func (v queueView) sure(held []quota.Holding) []quota.Holding {
	return slices.DeleteFunc(slices.Clone(held), func(h quota.Holding) bool {
		return v.Unsure[types.NamespacedName{Namespace: h.Namespace, Name: h.Name}]
	})
}

// queueDecision says whether the assignment waits, for whom and where.
type queueDecision struct {
	Wait bool
	// Ahead is the assignment named in the message: the first in flight,
	// else the first waiting one created before this one.
	Ahead *v1alpha1.GPUReservation
	// Position is 1 for the next in line.
	Position int
	// Recheck is how soon the cap releases one of the assignments waited
	// for (zero: no cap).
	Recheck time.Duration
	// SkippedHeads are waiting assignments created before this one that it
	// no longer waits for: nothing is in flight and they are older than the
	// cap, so they are stuck before the gate.
	SkippedHeads []*v1alpha1.GPUReservation
}

// queueBefore orders assignments by creation, then namespace and name.
func queueBefore(a, b *v1alpha1.GPUReservation) bool {
	return queueCompare(a, b) < 0
}

func queueCompare(a, b *v1alpha1.GPUReservation) int {
	if c := a.CreationTimestamp.Time.Compare(b.CreationTimestamp.Time); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Namespace, b.Namespace); c != 0 {
		return c
	}
	return cmp.Compare(a.Name, b.Name)
}

// assignmentClaimName is the claim an assignment has or will have.
func assignmentClaimName(ga *v1alpha1.GPUReservation) string {
	if ga.Status.ClaimName != "" {
		return ga.Status.ClaimName
	}
	return ClaimName(ga.Name)
}

// buildQueueView classifies the assignments of the pool other than self.
// claims holds the claims found by assignmentClaimName (absent: none);
// created the claims this process created that the cache does not show yet.
func buildQueueView(self *v1alpha1.GPUReservation, pool string, assignments []v1alpha1.GPUReservation,
	claims map[types.NamespacedName]*resourcev1.ResourceClaim, created map[types.NamespacedName]createdClaim, lim queueLimit) queueView {
	v := queueView{Since: map[types.UID]time.Time{}}
	inFlight := func(a *v1alpha1.GPUReservation, since time.Time) {
		v.Since[a.UID] = since
		if lim.expired(since) {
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
		case recorded && !rec.unsure && rec.uid == a.UID && a.UID != "":
			// Created by this process, not in the cache yet. One that may not
			// exist waits below, as before its try.
			inFlight(a, rec.at)
		case cond == nil && (a.Status.Phase == "" || a.Status.Phase == v1alpha1.PhasePending):
			v.Waiting = append(v.Waiting, a)
		case cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == v1alpha1.ReasonQueued:
			v.Waiting = append(v.Waiting, a)
			v.Queued++
		case OnWaitingList(a):
			v.Capacity = append(v.Capacity, a)
		}
	}
	for _, l := range [][]*v1alpha1.GPUReservation{v.InFlight, v.Stuck, v.TimedOut, v.Waiting, v.Capacity} {
		slices.SortFunc(l, queueCompare)
	}
	return v
}

// decideQueue applies the gate: with serialization on, the assignment waits
// while an assignment of the pool is in flight, or while an assignment
// created before it waits for its turn. Once nothing is in flight, a waiting
// assignment created longer than the cap ago is not waited for. Off, it
// never waits.
func decideQueue(self *v1alpha1.GPUReservation, v queueView, enabled bool, lim queueLimit) queueDecision {
	if !enabled {
		return queueDecision{}
	}
	var d queueDecision
	var earlier []*v1alpha1.GPUReservation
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
// The reader may see its own namespace's reservations and the names of its
// team's other namespaces, never another team's: the reservation ahead is named
// only in the same namespace, a team's other namespace only by its name.
func queuedMessage(self *v1alpha1.GPUReservation, pool string, d queueDecision) string {
	ahead := "a reservation of another team"
	switch {
	case d.Ahead.Namespace == self.Namespace:
		ahead = client.ObjectKeyFromObject(d.Ahead).String()
	case self.Status.Team != "" && d.Ahead.Status.Team == self.Status.Team:
		ahead = "a reservation of namespace " + d.Ahead.Namespace + " of your team"
	}
	return fmt.Sprintf("waiting for the placement of %s in pool %s to finish (position %d)", ahead, pool, d.Position)
}

// queueRequeue is when a queued assignment looks again: after
// queuedRequeue, or sooner when the cap releases the pool before.
func queueRequeue(d queueDecision) time.Duration {
	if d.Recheck > 0 && d.Recheck < queuedRequeue {
		return d.Recheck
	}
	return queuedRequeue
}

// enterPool takes the pool's lock, whatever --serialize-per-pool says, and
// reads the pool under it: the queue and the holdings of every team. The
// caller holds the turn until its claim is created, or it gives up, and then
// gives it back with done. Lock order: poolQueues.mu (map access only,
// released at once), then the pool's mu; nothing under it calls the API
// server but the claim's Create, when that create finds the name taken one
// apiReader.Get of the claim, and in a managed pool the reads and writes of the
// slot (poolSlots) and one read of its settings (lastGate). The lock cannot outlive the reconcile:
// ensureClaim defers done right after enterPool, so it runs on every return
// and on a panic too (the controller recovers panics, RecoverPanic is set),
// and these calls carry the reconcile's context, bounded by
// reconcileTimeout.
//
// cardMemory is the pool's card memory as the reconcile's inventory read it
// (nil: not known), which a reservation of whole cards counts per card.
func (r *GPUReservationReconciler) enterPool(ctx context.Context, ga *v1alpha1.GPUReservation,
	pool string, cardMemory *resource.Quantity) (queueTurn, queueView, error) {
	if err := r.decide(ctx); err != nil {
		return queueTurn{}, queueView{}, err
	}
	q := r.queues.pool(pool)
	q.mu.Lock()
	class, err := r.slots.enter(ctx, &q.slot, pool)
	if err == nil && class != nil {
		err = r.slots.checkInForce(ctx, class)
	}
	if err != nil {
		q.mu.Unlock()
		return queueTurn{}, queueView{}, err
	}
	v, err := r.readQueue(ctx, ga, pool, cardMemory, q, r.queueLimit(time.Now()))
	if err != nil {
		q.mu.Unlock()
		return queueTurn{}, queueView{}, err
	}
	return queueTurn{q: q, class: class}, v, nil
}

// takeTurn applies the queue to an assignment that holds the pool's turn
// (enterPool): with serialization on, it waits while another claim of the
// pool waits for the scheduler. When it must wait, the status says so and
// takeTurn returns when to look again; the caller still gives the turn back.
// Off, it never waits.
func (r *GPUReservationReconciler) takeTurn(ctx context.Context, ga *v1alpha1.GPUReservation, pool string,
	v queueView) time.Duration {
	if !r.queues.enabled() {
		return 0
	}
	lim := v.lim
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
	// A member of the waiting list keeps its reason, message and place while
	// the gate holds it: no NoCapacity, Queued, NoCapacity flap per release.
	waiting := OnWaitingList(ga)
	if !d.Wait {
		return 0
	}
	if waiting {
		return queueRequeue(d)
	}
	msg := queuedMessage(ga, pool, d)
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if prev == nil || prev.Reason != v1alpha1.ReasonQueued {
		r.recorder.Event(ga, corev1.EventTypeNormal, eventQueued, msg)
	}
	r.setPending(ga, v1alpha1.ReasonQueued, msg)
	return queueRequeue(d)
}

// queueLimit is the gate's clock and caps at now.
func (r *GPUReservationReconciler) queueLimit(now time.Time) queueLimit {
	return queueLimit{Now: now, Timeout: r.queues.timeout()}
}

// readQueue builds the pool's view from the cache, with the claims q
// recorded, and forgets the recorded claims the cache now shows. q.mu is
// held. Assignments being deleted are read too: their claims are held until
// they are gone.
func (r *GPUReservationReconciler) readQueue(ctx context.Context, ga *v1alpha1.GPUReservation, pool string,
	cardMemory *resource.Quantity, q *poolQueue, lim queueLimit) (queueView, error) {
	var list v1alpha1.GPUReservationList
	if err := r.client.List(ctx, &list, client.MatchingFields{gpuReservationPoolField: pool}); err != nil {
		return queueView{}, fmt.Errorf("list assignments of pool %s: %w", pool, err)
	}
	claims := map[types.NamespacedName]*resourcev1.ResourceClaim{}
	live := map[types.NamespacedName]types.UID{}
	for i := range list.Items {
		a := &list.Items[i]
		if a.Spec.Pool != pool {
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
	created, unsure := map[types.NamespacedName]createdClaim{}, map[types.NamespacedName]bool{}
	for key, c := range q.created {
		_, seen := claims[types.NamespacedName{Namespace: key.Namespace, Name: ClaimName(key.Name)}]
		if seen || live[key] != c.uid || lim.Now.Sub(c.at) > createdClaimTTL {
			delete(q.created, key)
			continue
		}
		created[key] = c
		if c.unsure {
			unsure[key] = true
		}
	}
	v := buildQueueView(ga, pool, list.Items, claims, created, lim)
	v.lim, v.Unsure = lim, unsure
	keys, known := r.teamPublisher.Keys()
	if !known {
		return v, nil // no team is known, so no request gets this far (ensureClaim)
	}
	hasClaim := func(a *v1alpha1.GPUReservation) (bool, error) {
		if c, ok := claims[types.NamespacedName{Namespace: a.Namespace, Name: assignmentClaimName(a)}]; ok {
			return metav1.IsControlledBy(c, a), nil
		}
		rec, ok := created[client.ObjectKeyFromObject(a)]
		return ok && rec.uid == a.UID, nil
	}
	cardMemories := map[string]*resource.Quantity{pool: cardMemory}
	teamOf := namespaceTeams(ctx, r.client, keys)
	held, err := holdings(teamOf, pool, list.Items, ga.UID, hasClaim, cardMemories, true)
	if err != nil {
		return queueView{}, err
	}
	v.Held = held[pool]
	v.Waiters = map[string][]*v1alpha1.GPUReservation{}
	for _, m := range v.Capacity {
		team, err := teamOf(m.Namespace)
		if err != nil {
			return queueView{}, err
		}
		if team != "" {
			v.Waiters[team] = append(v.Waiters[team], m)
		}
	}
	return v, nil
}

// holdings is the memory each team holds in a pool ("" for every pool), by
// pool and then by the current team of each namespace (docs/architecture.md
// section 5: a namespace moved to another team counts against its new team
// from then on): the assignments other than except for which held reports a
// claim, those being deleted included, as the device stays allocated until
// the claim is gone. The memory is spec.memory, which admission and the
// pool's inventory checked against the sizes the driver publishes (Rule 2),
// or for whole cards their number times the pool's card memory
// (quota.MemoryOf, cardMemory by pool). A whole-card holding whose card
// memory is not known is never counted 0 where quota is decided: strict, it
// is errCardMemoryUnknown (the placement waits, the renewal is held);
// otherwise, for figures only shown, it counts 0.
// An assignment whose namespace has no team (teamOf gives "") holds for
// none.
func holdings(teamOf func(ns string) (string, error), pool string, gas []v1alpha1.GPUReservation, except types.UID,
	held func(*v1alpha1.GPUReservation) (bool, error),
	cardMemory map[string]*resource.Quantity, strict bool) (map[string]map[string][]quota.Holding, error) {
	out := map[string]map[string][]quota.Holding{}
	for i := range gas {
		a := &gas[i]
		if (pool != "" && a.Spec.Pool != pool) || (except != "" && a.UID == except) {
			continue
		}
		ok, err := held(a)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		team, err := teamOf(a.Namespace)
		if err != nil {
			return nil, err
		}
		if team == "" {
			continue
		}
		if out[a.Spec.Pool] == nil {
			out[a.Spec.Pool] = map[string][]quota.Holding{}
		}
		h, known := quota.HoldingOf(a, reservation.LifetimeActive(a), cardMemory[a.Spec.Pool])
		if !known && strict {
			return nil, fmt.Errorf("%w: pool %s, reservation %s/%s", errCardMemoryUnknown, a.Spec.Pool, a.Namespace, a.Name)
		}
		out[a.Spec.Pool][team] = append(out[a.Spec.Pool][team], h)
	}
	return out, nil
}

// namespaceTeams reads the current team of namespaces from the cache, each
// once: a missing namespace has no team.
func namespaceTeams(ctx context.Context, rd client.Reader, keys teams.Keys) func(ns string) (string, error) {
	seen := map[string]string{}
	return func(name string) (string, error) {
		if team, ok := seen[name]; ok {
			return team, nil
		}
		var ns corev1.Namespace
		switch err := rd.Get(ctx, client.ObjectKey{Name: name}, &ns); {
		case err == nil:
			seen[name] = keys.TeamOf(ns.Labels)
		case apierrors.IsNotFound(err):
			seen[name] = ""
		default:
			return "", fmt.Errorf("get namespace %s: %w", name, err)
		}
		return seen[name], nil
	}
}

// claimHeld reports, from the cache, whether an assignment's own claim exists.
func claimHeld(ctx context.Context, rd client.Reader) func(*v1alpha1.GPUReservation) (bool, error) {
	return func(a *v1alpha1.GPUReservation) (bool, error) {
		var c resourcev1.ResourceClaim
		key := types.NamespacedName{Namespace: a.Namespace, Name: assignmentClaimName(a)}
		switch err := rd.Get(ctx, key, &c); {
		case apierrors.IsNotFound(err):
			return false, nil
		case err != nil:
			return false, fmt.Errorf("get claim %s: %w", key, err)
		}
		return metav1.IsControlledBy(&c, a), nil
	}
}

// warnOnce logs msg at warning level once per key.
func (r *GPUReservationReconciler) warnOnce(ctx context.Context, key, msg string, kv ...any) {
	if _, seen := r.warned.LoadOrStore(key, struct{}{}); seen {
		return
	}
	slog.New(logr.ToSlogHandler(logf.FromContext(ctx))).WarnContext(ctx, msg, kv...)
}

// warnStuck logs, once per assignment and reason, that an assignment whose
// claim cannot be placed no longer holds its pool.
func (r *GPUReservationReconciler) warnStuck(ctx context.Context, ga *v1alpha1.GPUReservation, pool string) {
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

// queuedAssignmentsOfPool wakes the oldest queued assignment of the pool,
// except the one with UID except (decision 81): only the oldest goes when the
// gate opens, and its own change of reason opens it for the next. One that
// waits for a claim that may not exist cannot go: it looks again by itself.
func (r *GPUReservationReconciler) queuedAssignmentsOfPool(ctx context.Context, pool string, except types.UID) []reconcile.Request {
	if !r.queues.enabled() {
		return nil
	}
	queued := r.poolMembers(ctx, pool, except, func(ga *v1alpha1.GPUReservation) bool {
		return waitsForPool(ga, v1alpha1.ReasonQueued) &&
			meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved).Message != quotaUnsureText
	})
	if len(queued) == 0 {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(slices.MinFunc(queued, queueCompare))}}
}

// assignmentsOfPoolWhere lists the assignments of the pool that keep says,
// except the one with UID except (poolMembers).
func (r *GPUReservationReconciler) assignmentsOfPoolWhere(ctx context.Context, pool string, except types.UID,
	keep func(*v1alpha1.GPUReservation) bool) []reconcile.Request {
	var reqs []reconcile.Request
	for _, ga := range r.poolMembers(ctx, pool, except, keep) {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(ga)})
	}
	return reqs
}

// poolMembers returns the assignments of the pool that keep says, except the
// one with UID except: through the pool index, without copying them (keep
// and the caller only read), and none for no pool (F19).
func (r *GPUReservationReconciler) poolMembers(ctx context.Context, pool string, except types.UID,
	keep func(*v1alpha1.GPUReservation) bool) []*v1alpha1.GPUReservation {
	if pool == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, mapTimeout)
	defer cancel()
	var list v1alpha1.GPUReservationList
	if err := r.client.List(ctx, &list, client.MatchingFields{gpuReservationPoolField: pool}, client.UnsafeDisableDeepCopy); err != nil {
		logf.FromContext(ctx).Error(err, "list assignments", "pool", pool)
		return nil
	}
	var out []*v1alpha1.GPUReservation
	for i := range list.Items {
		if ga := &list.Items[i]; ga.UID != except && keep(ga) {
			out = append(out, ga)
		}
	}
	return out
}

// queuedForAssignment maps a change of an assignment that can release its
// pool's gate to the queued assignments of the pool.
func (r *GPUReservationReconciler) queuedForAssignment(ctx context.Context, obj client.Object) []reconcile.Request {
	ga, ok := obj.(*v1alpha1.GPUReservation)
	if !ok {
		return nil
	}
	return r.queuedAssignmentsOfPool(ctx, ga.Spec.Pool, ga.UID)
}

// queuedForClaim maps a change of a claim's reservations, or its deletion,
// to the oldest queued assignment of the claim's pool and the oldest member
// of its waiting list (gate on or off; decision 81). A claim with no class
// requeues nothing (F10, noCapacityAssignmentsForClaim).
func (r *GPUReservationReconciler) queuedForClaim(ctx context.Context, obj client.Object) []reconcile.Request {
	claim, ok := obj.(*resourcev1.ResourceClaim)
	if !ok {
		return nil
	}
	pool := claimClass(claim)
	return append(r.queuedAssignmentsOfPool(ctx, pool, ""), r.wakeOldest(ctx, pool, "")...)
}

// reservedReason is the reason of the Reserved condition, or "".
func reservedReason(ga *v1alpha1.GPUReservation) string {
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil {
		return c.Reason
	}
	return ""
}

// queueReleasePredicate passes the assignment events that can release the
// gate of its pool: a change of phase or of the Reserved reason (reserved,
// failed, unschedulable, or another queued assignment taking its turn), the
// start of its deletion, and its deletion.
func queueReleasePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ook := e.ObjectOld.(*v1alpha1.GPUReservation)
			n, nok := e.ObjectNew.(*v1alpha1.GPUReservation)
			if !ook || !nok {
				return false
			}
			return o.Status.Phase != n.Status.Phase || reservedReason(o) != reservedReason(n) ||
				o.DeletionTimestamp.IsZero() != n.DeletionTimestamp.IsZero()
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
func queueLengths(pools []string, assignments []v1alpha1.GPUReservation) map[string]int {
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
func (r *GPUReservationReconciler) setSerializePerPool(on bool) {
	r.queues.on.Store(on)
}
