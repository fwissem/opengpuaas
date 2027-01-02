package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The slot of a managed pool (docs/architecture.md section 5, "Removing a
// managed pool"). A pool that has a GPUPoolClass can be deleted while claims
// are being made in it, and no cache tells the two apart in time. So the
// controller stores, in the status of the class, which reservation it makes a
// claim for, before it makes the claim, and frees the slot when the answer is
// known. The write is conditional on the version of the class it read; a
// delete changes that version. Whoever sees the class deleted and its slot
// free therefore knows that no claim is on its way and that none will come.
//
// The status names the controller too. A new one writes its own name first,
// after which the one before can take no slot, and decides nothing until its
// copy of the cluster shows every claim made in the pool so far.
//
// Pools without a GPUPoolClass have no slot, and cost no read and no write.

const (
	// slotSettle is how long a slot is kept that its controller left without
	// an answer, when no claim is found: the request carries its own limit
	// (claimTimeout), counted from before the slot is written, so the claim
	// cannot arrive any more. It is counted from when this controller first saw
	// the slot, never from a date another machine wrote.
	slotSettle = 90 * time.Second
	// slotRequeue is when to look again at a pool whose slot is taken or
	// whose claims this controller does not all see yet.
	slotRequeue = time.Second
	// slotTimeout bounds each request about the slot.
	slotTimeout = 15 * time.Second
	// slotTend is how often the slots are looked at without any request.
	slotTend = 30 * time.Second
)

// errPoolRemoved: the pool's GPUPoolClass is being deleted, or gone.
var errPoolRemoved = errors.New("the pool is being removed")

// slotWaitError says that the pool cannot be decided on now, and why, in
// words for the user.
type slotWaitError struct {
	after time.Duration
	why   string
}

func (e *slotWaitError) Error() string { return e.why }

// slotState is what one controller knows of a pool's slot. It is guarded by
// the pool's lock (poolQueue).
type slotState struct {
	// fresh holds the controller back, once it has written its name, until its
	// copy shows all that was done in the pool before; nil before that.
	fresh *freshCopy
	// left is the slot found taken, and since when this controller sees it. A
	// slot taken again, also for the same reservation, is another one.
	left  v1alpha1.PoolAllocationSlot
	since time.Time
}

// poolSlots keeps the slots of the managed pools; nil when there is none.
type poolSlots struct {
	// client reads the controller's copy and writes; live reads the API
	// server.
	client client.Client
	live   client.Reader
	pools  []string
	// cards are those of each pool, by its name (Config.PoolCards).
	cards map[string]namedCards
	// id names this controller process.
	id  string
	now func() time.Time
	// unwritten are the pools whose status could not be written at the last
	// try, for the metric (tendSlot).
	unwritten sync.Map
	// distrusted are the pools whose verdict could not be relied on at the
	// last look, with why, for the metric and one log line per cause
	// (trusted).
	distrusted sync.Map
}

func newPoolSlots(cfg Config, c client.Client, live client.Reader) *poolSlots {
	if len(cfg.ManagedPools) == 0 {
		return nil
	}
	return &poolSlots{client: c, live: live, pools: cfg.ManagedPools, cards: cfg.namedCards(), id: string(uuid.NewUUID()), now: time.Now}
}

// manages tells whether the pool has a GPUPoolClass. It is false for every
// pool of a nil poolSlots.
func (s *poolSlots) manages(pool string) bool { return s != nil && slices.Contains(s.pools, pool) }

// removed tells whether the managed pool is being removed, from rd: the
// controller's copy, or the API server while that is behind (liveReads). It
// decides texts and renewals; a new claim is decided by the slot.
func (s *poolSlots) removed(ctx context.Context, rd client.Reader, pool string) (bool, error) {
	if s == nil {
		return false, nil
	}
	return managedGone(ctx, rd, s.pools, pool)
}

// managedGone tells whether the pool is one of the managed ones and has no
// GPUPoolClass that stays.
func managedGone(ctx context.Context, rd client.Reader, managed []string, pool string) (bool, error) {
	if !slices.Contains(managed, pool) {
		return false, nil
	}
	var class v1alpha1.GPUPoolClass
	err := rd.Get(ctx, client.ObjectKey{Name: pool}, &class)
	switch {
	case apierrors.IsNotFound(err):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("get GPUPoolClass %s: %w", pool, err)
	}
	return !class.DeletionTimestamp.IsZero(), nil
}

// enter prepares a decision in the pool: it makes this controller the one that
// works on the pool, settles a slot that was left, and returns the class, its
// slot free, as the API server has it. The slot may then be taken with
// takeSlot. It returns errPoolRemoved for a pool being removed, once its slot
// is settled, and a slotWaitError when the caller must come back. The caller
// holds the pool's lock. It returns nil for a pool that is not managed.
//
// A slot found is settled whoever left it, also this controller for the same
// reservation: a slot stands for one request for a claim. Were it used for a
// second one, the answer to that one would free it while the first may still
// be on its way.
func (s *poolSlots) enter(ctx context.Context, st *slotState, pool string) (*v1alpha1.GPUPoolClass, error) {
	if !s.manages(pool) {
		return nil, nil
	}
	look := ctx // the comparison of the copy has a time of its own
	ctx, cancel := context.WithTimeout(ctx, slotTimeout)
	defer cancel()
	class := &v1alpha1.GPUPoolClass{}
	if err := s.live.Get(ctx, client.ObjectKey{Name: pool}, class); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, errPoolRemoved
		}
		return nil, fmt.Errorf("get GPUPoolClass %s: %w", pool, err)
	}
	if class.Status.Allocation == nil || class.Status.Allocation.Controller != s.id {
		// Before the write: it may be done although its answer is lost, and the
		// next look then finds this controller's name.
		st.fresh = newFreshCopy(s.client, s.live)
		if err := s.write(ctx, class, func(a *v1alpha1.PoolAllocation) { a.Controller = s.id }); err != nil {
			return nil, err
		}
		logf.FromContext(ctx).Info("this controller now makes the claims of the pool", "pool", pool, "controller", s.id)
	}
	if class.Status.Allocation.Slot != nil {
		if err := s.settle(ctx, st, class); err != nil {
			return nil, err
		}
	}
	if !class.DeletionTimestamp.IsZero() {
		return nil, errPoolRemoved
	}
	if err := st.fresh.check(look); err != nil {
		return nil, err
	}
	return class, nil
}

// settle frees a slot that was left, once it is known what became of its
// claim: it exists and this controller's copy shows it, or it cannot arrive any
// more. A claim that exists is the answer to the slot's own request, since the
// slot is only taken while there is none (takeSlot).
func (s *poolSlots) settle(ctx context.Context, st *slotState, class *v1alpha1.GPUPoolClass) error {
	slot := class.Status.Allocation.Slot
	key := client.ObjectKey{Namespace: slot.Namespace, Name: ClaimName(slot.Name)}
	busy := &slotWaitError{after: slotRequeue, why: slotBusyText}
	var claim resourcev1.ResourceClaim
	err := s.live.Get(ctx, key, &claim)
	switch {
	case err == nil && ownedBy(&claim, slot.UID):
		if shown, err := s.shows(ctx, &claim); err != nil {
			return err
		} else if !shown {
			return busy
		}
	case err != nil && !apierrors.IsNotFound(err):
		return fmt.Errorf("get claim %s: %w", key, err)
	default:
		if st.left.UID != slot.UID || !st.left.Since.Equal(&slot.Since) {
			st.left, st.since = *slot, s.now()
		}
		if left := slotSettle - s.now().Sub(st.since); left > 0 {
			busy.after = left
			return busy
		}
		logf.FromContext(ctx).Info("the slot of the pool was left without a claim; it is free again",
			"pool", class.Name, "assignment", slot.Name, "namespace", slot.Namespace)
	}
	// The next slot is another one, also when a clock gives it the same time.
	st.left, st.since = v1alpha1.PoolAllocationSlot{}, time.Time{}
	return s.write(ctx, class, func(a *v1alpha1.PoolAllocation) { a.Slot = nil })
}

// shows tells whether the controller's copy has the claim and the
// reservation it belongs to, which the quota is counted from. A claim whose
// reservation is gone counts for nobody.
func (s *poolSlots) shows(ctx context.Context, claim *resourcev1.ResourceClaim) (bool, error) {
	owner := metav1.GetControllerOf(claim)
	if owner == nil || owner.Kind != "GPUReservation" {
		return true, nil
	}
	key := client.ObjectKey{Namespace: claim.Namespace, Name: owner.Name}
	var ga v1alpha1.GPUReservation
	err := s.client.Get(ctx, key, &ga)
	if apierrors.IsNotFound(err) || err == nil && ga.UID != owner.UID {
		err = s.live.Get(ctx, key, &ga)
		return apierrors.IsNotFound(err) || err == nil && ga.UID != owner.UID, client.IgnoreNotFound(err)
	}
	if err != nil {
		return false, fmt.Errorf("get GPUReservation %s: %w", key, err)
	}
	var copied resourcev1.ResourceClaim
	err = s.client.Get(ctx, client.ObjectKeyFromObject(claim), &copied)
	return err == nil && copied.UID == claim.UID, client.IgnoreNotFound(err)
}

// takeSlot stores that the claim of the reservation is about to be made, in the
// class that enter returned. Only after a nil answer may the claim be asked
// for, once. The reservation may have its claim already, which the copy did not
// show when the reconcile began: then no other is asked for, and the next try
// finds it.
func (s *poolSlots) takeSlot(ctx context.Context, class *v1alpha1.GPUPoolClass, ga *v1alpha1.GPUReservation) error {
	if class == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, slotTimeout)
	defer cancel()
	key := client.ObjectKey{Namespace: ga.Namespace, Name: ClaimName(ga.Name)}
	var claim resourcev1.ResourceClaim
	switch err := s.live.Get(ctx, key, &claim); {
	case err == nil && ownedBy(&claim, ga.UID):
		return &slotWaitError{after: slotRequeue, why: slotBusyText}
	case client.IgnoreNotFound(err) != nil:
		return fmt.Errorf("get claim %s: %w", key, err)
	}
	return s.write(ctx, class, func(a *v1alpha1.PoolAllocation) {
		a.Slot = &v1alpha1.PoolAllocationSlot{Namespace: ga.Namespace, Name: ga.Name, UID: ga.UID, Since: metav1.NewTime(s.now())}
	})
}

// claimAnswered frees the slot once the creation of the claim has a certain
// answer: made, or refused. After any other (no answer, a server error) the
// claim may still be made, so the slot stays until enter settles it: at the
// next request in the pool, or by tendSlots. So does a slot that cannot be
// freed now.
func (s *poolSlots) claimAnswered(ctx context.Context, class *v1alpha1.GPUPoolClass, ga *v1alpha1.GPUReservation, answer error) {
	if class == nil || answer != nil && !refused(answer) {
		return
	}
	if err := s.leaveSlot(ctx, class, ga); err != nil {
		logf.FromContext(ctx).Error(err, "the slot of the pool is not free yet; it is looked at again", "pool", class.Name)
	}
}

// leaveSlot frees the slot of the reservation.
func (s *poolSlots) leaveSlot(ctx context.Context, class *v1alpha1.GPUPoolClass, ga *v1alpha1.GPUReservation) error {
	// The claim is made: the end of the reconcile must not keep the slot.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), slotTimeout)
	defer cancel()
	free := func(a *v1alpha1.PoolAllocation) { a.Slot = nil }
	err := s.write(ctx, class, free)
	var changed *slotWaitError
	if !errors.As(err, &changed) {
		return err
	}
	// The class changed meanwhile: deleted, its nodes edited, or its status.
	if err := s.live.Get(ctx, client.ObjectKeyFromObject(class), class); err != nil {
		return client.IgnoreNotFound(err)
	}
	a := class.Status.Allocation
	if a == nil || a.Controller != s.id || a.Slot == nil || a.Slot.UID != ga.UID {
		return nil // not ours any more
	}
	return s.write(ctx, class, free)
}

// write changes the allocation of the class on the version that was read. A
// class changed since is a slotWaitError, one gone errPoolRemoved.
func (s *poolSlots) write(ctx context.Context, class *v1alpha1.GPUPoolClass, change func(*v1alpha1.PoolAllocation)) error {
	next := class.DeepCopy()
	if next.Status.Allocation == nil {
		next.Status.Allocation = &v1alpha1.PoolAllocation{}
	}
	change(next.Status.Allocation)
	err := s.client.Status().Patch(ctx, next, client.MergeFromWithOptions(class, client.MergeFromWithOptimisticLock{}))
	switch {
	case apierrors.IsConflict(err):
		return &slotWaitError{after: conflictRequeue, why: "the pool has just changed; the request goes on in a moment"}
	case apierrors.IsNotFound(err):
		return errPoolRemoved
	case err != nil:
		s.unwritten.Store(class.Name, true)
		return fmt.Errorf("write the slot of GPUPoolClass %s: %w", class.Name, err)
	}
	s.unwritten.Delete(class.Name)
	*class = *next
	return nil
}

// ownedBy tells whether the claim is the one the controller made for the
// reservation. A tenant's that only names it as its owner is not: the copy never
// shows it, so the slot would wait for it for ever.
func ownedBy(claim *resourcev1.ResourceClaim, uid types.UID) bool {
	owner := metav1.GetControllerOf(claim)
	return owner != nil && owner.UID == uid && markedFor(claim, uid)
}

// tendSlots looks at every managed pool at start and then every slotTend: a
// slot left by a controller that stopped is settled although nobody asks for
// a GPU, so that the removal of the pool never waits for a request.
func (r *GPUReservationReconciler) tendSlots(ctx context.Context) error {
	tick := time.NewTicker(slotTend)
	defer tick.Stop()
	for {
		for _, pool := range r.slots.pools {
			err := r.tendSlot(ctx, pool)
			var wait *slotWaitError
			if err != nil && !errors.Is(err, errPoolRemoved) && !errors.Is(err, errCopyBehind) && !errors.As(err, &wait) && ctx.Err() == nil {
				logf.FromContext(ctx).Error(err, "the slot of the pool cannot be looked at; trying again", "pool", pool, "every", slotTend.String())
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// tendSlot looks at the slot of one managed pool, and says in a metric whether
// a request could be decided there. This controller's own request is never seen
// under way: it is made under the same lock. A free slot is looked at without a
// write; after one that failed, the look writes, so that the metric says when
// the pool can be written again.
func (r *GPUReservationReconciler) tendSlot(ctx context.Context, pool string) error {
	q := r.queues.pool(pool)
	q.mu.Lock()
	defer q.mu.Unlock()
	class, err := r.slots.enter(ctx, &q.slot, pool)
	if _, failed := r.slots.unwritten.Load(pool); failed && err == nil {
		ctx, cancel := context.WithTimeout(ctx, slotTimeout)
		defer cancel()
		err = r.slots.write(ctx, class, func(*v1alpha1.PoolAllocation) {})
	}
	// A verdict that cannot be relied on places nobody either.
	if err == nil {
		_ = r.slots.trusted(ctx, class) // logged there
	}
	_, distrusted := r.slots.distrusted.Load(pool)
	held := 0.0
	if err != nil && !errors.Is(err, errPoolRemoved) || err == nil && distrusted {
		held = 1
	}
	poolRequestsHeld.WithLabelValues(pool).Set(held)
	return err
}

// slotBusyText is what a request is told while the pool's slot is taken. The
// slot may be that of its own last try.
const slotBusyText = "The pool waits for the cluster's answer to a request. This request goes on by itself, within about two minutes."

// poolRemovedText is what a request that has no GPU is told when its pool is
// being removed: it would wait for ever.
const poolRemovedText = "This pool is being removed. Delete this request and choose another pool."

// slotHeld sets the state of a request the slot holds back, and tells
// whether err was that; after is when to look again.
func (r *GPUReservationReconciler) slotHeld(ga *v1alpha1.GPUReservation, err error) (held bool, after time.Duration) {
	var wait *slotWaitError
	switch {
	case errors.Is(err, errPoolRemoved):
		if ga.Status.Phase != v1alpha1.PhaseFailed {
			r.setPending(ga, v1alpha1.ReasonPoolBeingRemoved, poolRemovedText)
		}
		return true, 0
	case errors.As(err, &wait):
		// A member of the waiting list keeps its reason and its place.
		if !OnWaitingList(ga) {
			r.setPending(ga, v1alpha1.ReasonQueued, wait.why)
		}
		return true, wait.after
	}
	return false, 0
}

// applyPoolRemoved sets the PoolEnabled condition of an assignment whose pool
// is being removed. pending is the expiry of a renewal held back. A request that
// is neither told yet nor holds its GPU has a claim that may be getting one just
// now: it is told at the next look, which finds out which.
func (r *GPUReservationReconciler) applyPoolRemoved(ga *v1alpha1.GPUReservation, pending *time.Time) {
	var msg string
	switch {
	case ga.Status.Phase == v1alpha1.PhaseFailed:
		msg = "Pool " + ga.Spec.Pool + " is being removed. This request was refused and holds no GPU."
	case reservedReason(ga) == v1alpha1.ReasonPoolBeingRemoved:
		msg = poolRemovedText
	case !isReserved(ga):
		return
	case reservation.LifetimeActive(ga):
		msg = "The pool is being removed. This reservation has no end date and keeps its GPU until it is deleted."
	default:
		msg = fmt.Sprintf("pool %s is being removed: this reservation keeps running until it expires at %s; it cannot be renewed", ga.Spec.Pool, expiryText(ga))
		if pending != nil {
			msg += fmt.Sprintf(" (spec.duration asks for an expiry at %s, which is not applied)", pending.UTC().Format(time.RFC3339))
		}
		msg += ". If it loses its GPU it cannot get another one here."
	}
	r.applySwitch(ga, switchState{
		condition: v1alpha1.ConditionPoolEnabled, offReason: v1alpha1.ReasonPoolBeingRemoved,
		offEvent: eventPoolBeingRemoved, offMsg: msg,
	}, false)
}
