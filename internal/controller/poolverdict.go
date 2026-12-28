package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/poolguard"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// What the operator decided about a managed pool, and when the controller acts
// on it (docs/architecture.md section 5, "Chosen nodes"). The nodes of a pool
// are always those the operator accepted (GPUPoolClass.status.accepted), never
// those of the spec.

const (
	// What a request is told while its pool gives no claim: an edit is not
	// judged yet; only an administrator can end the wait (an edit was refused, or
	// the verdict may be a stranger's); the API server gives no answer. They name
	// no node and no other pool.
	poolChangingText  = "This pool is being changed by an administrator. Your request waits."
	poolReviewText    = "An administrator must check this pool first. Your request waits."
	openingTurnText   = "Requests that waited for the first price of this pool go first."
	poolUncheckedText = "This pool cannot be checked right now. Your request waits."
	// The operator is making the DeviceClass of the pool, or has not told this
	// controller its cards: nobody has to do anything.
	poolPreparingText = "This pool is being prepared. Your request waits."
	// The reasons of Accepted False for that.
	poolReasonPreparing    = "Preparing"
	poolReasonClassChanged = "DeviceClassChanged"
	// Why a reservation is not made longer.
	poolReviewHold    = "an administrator must check its pool first"
	poolUncheckedHold = "its pool cannot be checked right now"
	nodeLeftHold      = "its GPU is on a node that is not in the pool any more"
	nodeUnknownHold   = "the node of its GPU is not known"
	levelChangedHold  = "the service level of its namespace has just changed"
)

// acceptedNodes is the node choice in force of the class: names is nil for
// every node. ok is false when nothing was ever accepted, which is never every
// node.
func acceptedNodes(class *v1alpha1.GPUPoolClass) (names []string, ok bool) {
	a := class.Status.Accepted
	switch {
	case a == nil:
		return nil, false
	case a.AllNodes:
		return nil, true
	}
	return a.Nodes, len(a.Nodes) > 0
}

// PoolNodes are the nodes whose cards a managed pool shows and counts, as
// inventory.Options takes them: nil for every node, an empty set while nothing
// was accepted or the pool has no GPUPoolClass. reader may be a cache: a claim
// never follows from it (inForce).
func PoolNodes(ctx context.Context, reader client.Reader, pool string) (map[string]bool, error) {
	nodes, _, err := PoolState(ctx, reader, pool)
	return nodes, err
}

// PoolState is PoolNodes with whether the pool goes, or is ready.
func PoolState(ctx context.Context, reader client.Reader, pool string) (map[string]bool, pools.ClassState, error) {
	var class v1alpha1.GPUPoolClass
	if err := reader.Get(ctx, client.ObjectKey{Name: pool}, &class); apierrors.IsNotFound(err) {
		return map[string]bool{}, pools.ClassState{Removed: true}, nil
	} else if err != nil {
		return nil, pools.ClassState{}, fmt.Errorf("get GPUPoolClass %s: %w", pool, err)
	}
	names, ok := acceptedNodes(&class)
	state := pools.ClassState{Removed: !class.DeletionTimestamp.IsZero(), Ready: ok && poolAccepted(&class)}
	if !ok {
		return map[string]bool{}, state, nil
	}
	return nodeSet(names), state, nil
}

// poolAccepted tells whether the present version of the class was judged and
// accepted.
func poolAccepted(class *v1alpha1.GPUPoolClass) bool {
	return class.Status.ObservedGeneration == class.Generation &&
		meta.IsStatusConditionTrue(class.Status.Conditions, poolguard.ConditionAccepted)
}

// inForce returns the class of a managed pool as the API server has it, for a
// decision on its nodes: read now, accepted as it is, and with a verdict that
// can be relied on (poolguard.Check). It returns errPoolRemoved for a pool
// being removed, and a slotWaitError when no claim may be made now.
func (s *poolSlots) inForce(ctx context.Context, pool string) (*v1alpha1.GPUPoolClass, error) {
	class, err := s.readLive(ctx, pool)
	if err != nil {
		return nil, err
	}
	return class, s.checkInForce(ctx, class)
}

func (s *poolSlots) readLive(ctx context.Context, pool string) (*v1alpha1.GPUPoolClass, error) {
	ctx, cancel := context.WithTimeout(ctx, slotTimeout)
	defer cancel()
	class := &v1alpha1.GPUPoolClass{}
	switch err := s.live.Get(ctx, client.ObjectKey{Name: pool}, class); {
	case apierrors.IsNotFound(err):
		return nil, errPoolRemoved
	case err != nil:
		return nil, fmt.Errorf("get GPUPoolClass %s: %w", pool, err)
	case !class.DeletionTimestamp.IsZero():
		return nil, errPoolRemoved
	}
	return class, nil
}

// checkInForce is inForce for a class just read from the API server. Under the
// pool's lock it is the last word before a claim: the slot is then taken on
// the version of the class that was judged here.
func (s *poolSlots) checkInForce(ctx context.Context, class *v1alpha1.GPUPoolClass) error {
	wait := func(why string) error { return &slotWaitError{after: noCapacityRequeue, why: why} }
	if class.Status.ObservedGeneration != class.Generation {
		return wait(poolChangingText)
	}
	if _, ok := acceptedNodes(class); !ok || !poolAccepted(class) {
		if c := meta.FindStatusCondition(class.Status.Conditions, poolguard.ConditionAccepted); c != nil && c.Status != metav1.ConditionTrue &&
			(c.Reason == poolReasonPreparing || c.Reason == poolReasonClassChanged) {
			return wait(poolPreparingText)
		}
		return wait(poolReviewText)
	}
	if _, known := s.cardsOf(class.Name); !known {
		return wait(poolPreparingText)
	}
	switch err := s.trusted(ctx, class); {
	case errors.Is(err, poolguard.ErrNotTrusted):
		return wait(poolReviewText)
	case err != nil:
		return wait(poolUncheckedText)
	}
	return nil
}

// trusted is poolguard.Check with its log line and the metric's note. What
// cannot be read counts as not trusted: the caller does the safe thing, and
// goes on with what runs.
func (s *poolSlots) trusted(ctx context.Context, class *v1alpha1.GPUPoolClass) error {
	checkCtx, cancel := context.WithTimeout(ctx, slotTimeout)
	defer cancel()
	err := poolguard.Check(checkCtx, s.live, class)
	if err == nil {
		s.distrusted.Delete(class.Name)
		return nil
	}
	if last, told := s.distrusted.Load(class.Name); !told || last != err.Error() {
		logf.FromContext(ctx).Error(err, "the pool gives no new GPU and no reservation in it is made longer; what runs goes on", "pool", class.Name)
	}
	s.distrusted.Store(class.Name, err.Error())
	return err
}

// nodesChanged makes the claim of a managed pool again, with its allocation
// pod, when it was made for another list of nodes than the accepted one. The
// copy says whether to look; the API server decides, under the pool's lock.
// While a later edit is refused or not judged no claim can be made, so the
// claim stays, but for one that names a node taken out of the pool: that one
// goes, and its request waits. An allocated claim stays, and so does any when
// the accepted list may be a stranger's (notVouched). In a pool being removed
// every claim without a GPU goes, for good (dropClaim).
//
// again is true when the reconcile must stop and come back after the time.
// Else nodes is the list to judge the claim by, as inventory.Options takes it:
// a claim that stays on another list than the accepted one can still only be
// placed on its own. The time is then when to look at that again: what vouches
// for the class can come back without an event.
func (r *GPUReservationReconciler) nodesChanged(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim) (nodes map[string]bool, again bool, after time.Duration, err error) {
	pool := claimClass(claim)
	if !r.slots.manages(pool) || pool != ga.Spec.Pool || claim.Status.Allocation != nil {
		return nil, false, 0, nil // of another pool: verifyClaim refuses it
	}
	var copied v1alpha1.GPUPoolClass
	if err := r.client.Get(ctx, client.ObjectKey{Name: pool}, &copied); client.IgnoreNotFound(err) != nil {
		return nil, false, 0, fmt.Errorf("get GPUPoolClass %s: %w", pool, err)
	}
	// A pool being removed is asked about whatever its list says.
	if names, ok := acceptedNodes(&copied); ok && copied.DeletionTimestamp.IsZero() && nodesHash(names) == claimNodesHash(claim) {
		return nodeSet(names), false, 0, nil
	}
	q := r.queues.pool(pool)
	q.mu.Lock()
	defer q.mu.Unlock()
	class, err := r.slots.readLive(ctx, pool)
	removed := errors.Is(err, errPoolRemoved)
	if err != nil && !removed {
		return nil, false, 0, err
	}
	now, err := r.claimNow(ctx, ga, claim)
	if now == nil || err != nil {
		return nil, true, shortRequeue, err
	}
	if removed {
		return nil, true, shortRequeue, r.dropClaim(ctx, ga, claim, &q.slot)
	}
	own := storedNodes(now)
	names, ok := acceptedNodes(class)
	switch {
	case ok && nodesHash(names) == nodesHash(own):
		return nodeSet(own), false, 0, nil // the copy is behind
	case !ok || r.slots.notVouched(ctx, class) != "" || !poolAccepted(class) && !namesRemoved(own, names):
		return nodeSet(own), false, noCapacityRequeue, nil
	}
	return nil, true, shortRequeue, r.recreateClaim(ctx, ga, claim, "the nodes of the pool changed")
}

// dropClaim deletes the claim of a request that has no GPU yet, in a pool being
// removed: it would hold the pool, and nobody can get a new GPU there. A claim
// allocated at that moment is spared (deleteUnallocated) and runs to its end.
// The slot is settled first: it may stand for this very claim, whose answer
// came late, and once the claim is gone nothing tells that it had come. The
// caller holds the pool's lock.
func (r *GPUReservationReconciler) dropClaim(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim, st *slotState) error {
	pool := claimClass(claim)
	_, err := r.slots.enter(ctx, st, pool)
	var wait *slotWaitError
	if err == nil || !errors.Is(err, errPoolRemoved) && !errors.As(err, &wait) {
		return err // nil: another class has the name by now
	}
	gone, deleted, err := r.deleteUnallocated(ctx, claim)
	if !gone || err != nil {
		return err
	}
	if deleted {
		// Sent at once, once, as in recreateClaim.
		r.actionEvent(ga, corev1.EventTypeNormal, eventClaimDeleted, "claim %s is deleted: it has no GPU, and pool %s is being removed", claim.Name, pool)
	}
	return r.requestRemoved(ctx, ga)
}

// requestRemoved tells a request that has no claim, in a pool being removed, to
// choose another pool. A refused one keeps its refusal. The allocation pod of a
// claim deleted here goes too, also after a stop between the two.
func (r *GPUReservationReconciler) requestRemoved(ctx context.Context, ga *v1alpha1.GPUReservation) error {
	if ga.Status.Phase != v1alpha1.PhaseFailed && reservedReason(ga) == v1alpha1.ReasonPoolBeingRemoved {
		return nil
	}
	if _, err := r.removeAllocationPod(ctx, ga); err != nil {
		return err
	}
	if ga.Status.Phase != v1alpha1.PhaseFailed {
		r.setPending(ga, v1alpha1.ReasonPoolBeingRemoved, poolRemovedText)
	}
	return nil
}

// namesRemoved tells whether a claim for the nodes was, nil for every node,
// may be placed on a node that is not among those accepted now.
func namesRemoved(was, now []string) bool {
	if now == nil {
		return false
	}
	return was == nil || slices.ContainsFunc(was, func(n string) bool { return !slices.Contains(now, n) })
}

// notVouched says why the accepted nodes of the class may be a stranger's, ""
// when they are the operator's, also while a later edit is refused: then what
// vouches for the class is there, and the last verdict is none of the two that
// leave the nodes in doubt. Without a verdict nobody accepted them.
func (s *poolSlots) notVouched(ctx context.Context, class *v1alpha1.GPUPoolClass) string {
	c := meta.FindStatusCondition(class.Status.Conditions, poolguard.ConditionAccepted)
	switch err := s.trusted(ctx, class); {
	case err != nil && !errors.Is(err, poolguard.ErrNotTrusted):
		return poolUncheckedHold
	case err != nil, c == nil, c.Status != metav1.ConditionTrue &&
		(c.Reason == poolguard.ReasonWrittenUnprotected || c.Reason == poolguard.ReasonUsedNamesLost):
		return poolReviewHold
	}
	return ""
}

// poolRemovedHold is why nothing in a pool being removed is made longer.
func poolRemovedHold(pool string) string { return "pool " + pool + " is being removed" }

// longerHold says why a reservation in a managed pool may not be made longer
// now, "" when it may. It is asked only when something would make it longer.
// It asks under the pool's lock (longerHoldLocked).
func (r *GPUReservationReconciler) longerHold(ctx context.Context, ga *v1alpha1.GPUReservation, rules poolRulesState) string {
	if !r.slots.manages(ga.Spec.Pool) {
		return ""
	}
	q := r.queues.pool(ga.Spec.Pool)
	q.mu.Lock()
	defer q.mu.Unlock()
	_, why := r.longerHoldLocked(ctx, ga, rules)
	return why
}

// longerHoldLocked is longerHold for a caller that holds the lock of the
// managed pool, with the access now. It reads the class and what vouches for it
// (notVouched), the access and the settings from the API server. The list of
// nodes is the accepted one also while an edit is refused. At another level than
// rules has, which the caller's maximum is of, nothing is made longer. All of it
// has one slotTimeout: others wait for the lock.
func (r *GPUReservationReconciler) longerHoldLocked(ctx context.Context, ga *v1alpha1.GPUReservation, rules poolRulesState) (pools.Access, string) {
	ctx, cancel := context.WithTimeout(ctx, slotTimeout)
	defer cancel()
	hold := func(why string) (pools.Access, string) { return pools.Access{}, why }
	pool := ga.Spec.Pool
	class, err := r.slots.readLive(ctx, pool)
	switch {
	case errors.Is(err, errPoolRemoved):
		return hold(poolRemovedHold(pool))
	case err != nil:
		logf.FromContext(ctx).Error(err, "the reservation is not made longer; trying again")
		return hold(poolUncheckedHold)
	}
	if why := r.slots.notVouched(ctx, class); why != "" {
		return hold(why)
	}
	switch names, ok := acceptedNodes(class); {
	case ga.Status.Device == "": // it holds no card yet: any node may still be its own
	case !ok:
		return hold(poolReviewHold)
	case names != nil && ga.Status.Node == "":
		return hold(nodeUnknownHold)
	case names != nil && !slices.Contains(names, ga.Status.Node):
		return hold(nodeLeftHold)
	}
	if rules.gate.closed != "" || !rules.access.Open {
		return hold("") // PoolEnabled or PoolAccess says it
	}
	access, facts, err := r.poolAccessNow(ctx, rules.settings, ga)
	var off *teamHeldError
	switch {
	case errors.As(err, &off) && off.team.reason == v1alpha1.ReasonTeamDisabled:
		return hold(fmt.Sprintf(v1alpha1.TeamDisabledMessage, ga.Status.Team))
	case errors.As(err, &off):
		return hold(teamHold(off.team))
	case err != nil:
		return hold(poolUncheckedHold)
	case !access.Open:
		return hold(notOpenRule(pool, ga.Status.Team, access.Why))
	case facts.Level != rules.facts.Level:
		return hold(levelChangedHold)
	}
	gate, err := r.lastGate(ctx, ga, facts.Level, false)
	switch {
	case err != nil:
		return hold(poolUncheckedHold)
	case gate.closed != "":
		return hold(gate.holds(pool))
	}
	return access, ""
}

// applyNodeLeft keeps more time asked for (pending) on a node that left its
// pool as stored and not granted: DurationAllowed is False (NodeLeftPool), the
// generation settled before stays the settled one, so the time is granted when
// nothing holds it, and it returns true. A hold for another reason, as a pool
// that cannot be checked, does not end that. Once the time is granted,
// withdrawn or held by the team alone, it returns the condition to True for
// applyDurationAllowed to judge, and tells what orig did not have yet.
func (r *GPUReservationReconciler) applyNodeLeft(orig, ga *v1alpha1.GPUReservation, ns *corev1.Namespace, pending *time.Time, hold string, poolErr error) bool {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionDurationAllowed)
	left := c != nil && c.Reason == v1alpha1.ReasonNodeLeftPool
	if poolErr != nil {
		hold = poolUncheckedHold // longerHold was not asked
	}
	settled := durationSettledAt(ga)
	set := func(status metav1.ConditionStatus, reason, msg string) {
		setCondition(ga, v1alpha1.ConditionDurationAllowed, status, reason, msg)
		meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionDurationAllowed).ObservedGeneration = settled
	}
	if pending != nil && (hold == nodeLeftHold || left && hold != "") {
		set(metav1.ConditionFalse, v1alpha1.ReasonNodeLeftPool,
			"Stored, not granted: the GPU is on a node that is no longer in the pool. The end date stays "+expiryText(ga)+".")
		return true
	}
	if !left || ns == nil {
		return false
	}
	set(metav1.ConditionTrue, v1alpha1.ReasonWithinMaximum, "no more time is stored")
	if before := orig.Status.ExpiresAt; before != nil && ga.Status.ExpiresAt != nil && ga.Status.ExpiresAt.After(before.Time) {
		r.recorder.Eventf(ga, corev1.EventTypeNormal, eventStoredTimeGranted,
			"the GPU's node is in the pool again: the stored time is granted, it now ends at %s", expiryText(ga))
	}
	return false
}

// asksForLonger tells whether this reconcile would make the reservation longer
// if nothing held it: an edit of the duration not settled yet that moves the
// expiry, or an approved Lifetime.
func asksForLonger(ga *v1alpha1.GPUReservation, maximum time.Duration, m *cardMaintenance) bool {
	if reservation.LifetimeActive(ga) {
		return false
	}
	if ga.Spec.Kind == v1alpha1.KindLifetime && ga.Spec.Approval != nil && ga.Spec.Approval.Decision == v1alpha1.DecisionApproved {
		return true
	}
	if ga.Spec.Duration == nil || ga.Status.ExpiresAt == nil || durationSettledAt(ga) == ga.Generation {
		return false
	}
	anchor, _ := durationAnchor(ga)
	longest, _ := maintenanceBound(maximum, anchor, m)
	_, change := reservation.NextExpiry(anchor, &ga.Status.ExpiresAt.Time, ga.Spec.Duration.Duration, longest, true)
	return change == reservation.Renewed
}

func poolClassChangedPredicate() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		o, ook := e.ObjectOld.(*v1alpha1.GPUPoolClass)
		n, nok := e.ObjectNew.(*v1alpha1.GPUPoolClass)
		return !ook || !nok || poolClassChanged(o, n)
	}}
}

// poolClassChanged passes the changes of a GPUPoolClass a reservation depends
// on: its spec or deletion, and the operator's part of the status. The slot,
// which every claim writes twice, is not among them.
func poolClassChanged(o, n *v1alpha1.GPUPoolClass) bool {
	return o.Generation != n.Generation || o.Status.ObservedGeneration != n.Status.ObservedGeneration || poolAccepted(o) != poolAccepted(n) ||
		!acceptedEqual(o.Status.Accepted, n.Status.Accepted)
}

func acceptedEqual(a, b *v1alpha1.PoolClassNodes) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.AllNodes == b.AllNodes && slices.Equal(a.Nodes, b.Nodes)
}
