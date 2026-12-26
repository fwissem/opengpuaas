package controller

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// poolGate says whether the settings of a managed pool let it give a
// reservation a GPU, more time or a Lifetime (pools.WhyClosed). Whether the team
// has access and the class is accepted are asked beside it, with texts of
// their own (poolRules, inForce). The zero value is open: a pool made by hand.
type poolGate struct {
	// closed is the first reason why not, a reason of condition PoolEnabled;
	// "" is open.
	closed string
	price  billing.Priced
	// since is when the latest price in force began.
	since time.Time
	// otherShape: a size is asked of whole cards, or cards of a sliced pool.
	otherShape bool
}

// openingTurn is how long after the start of a price the requests that waited
// for it are served in the order they were made (olderAtOpening).
const openingTurn = 30 * time.Second

// poolGate reads the settings of the pool of ga with rd. The API server's
// decide; the cache's hold back, and tell when to look again.
func (r *GPUReservationReconciler) poolGate(ctx context.Context, rd client.Reader, ga *v1alpha1.GPUReservation, level string) (poolGate, error) {
	pool := ga.Spec.Pool
	if !r.slots.manages(pool) {
		return poolGate{}, nil
	}
	gp := &v1alpha1.GPUPool{}
	switch err := rd.Get(ctx, client.ObjectKey{Name: pool}, gp); {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		gp = nil
	case err != nil:
		return poolGate{}, fmt.Errorf("get GPUPool %s: %w", pool, err)
	case gp.Spec.DeviceClassName != pool:
		gp = nil // settings of another class, as the catalog reads them
	}
	now := r.nodeTime()
	f := pools.SettingsFacts(gp, askedOf(ga, gp), level, now)
	f.Access, f.Ready = true, true
	g := poolGate{price: f.Price}
	if gp != nil {
		g.since, g.otherShape = billing.PoolTariff(gp).InForce(now), asksOtherShape(ga, gp)
	}
	if why := pools.WhyClosed(f); len(why) > 0 {
		g.closed = why[0]
	}
	return g, nil
}

// nodeTime is this node's clock.
func (r *GPUReservationReconciler) nodeTime() time.Time {
	if r.nodeNow != nil {
		return r.nodeNow()
	}
	return time.Now()
}

// askedOf is what ga holds, or asks for. Whether that has a price depends on
// cards or memory, never on how much. A request of the shape that the pool
// does not give counts as the other one: it is refused for its shape.
func askedOf(ga *v1alpha1.GPUReservation, gp *v1alpha1.GPUPool) billing.Holding {
	cards, whole := ga.Spec.WholeCards()
	if gp != nil && asksOtherShape(ga, gp) {
		return pools.LeastHolding(gp.Spec.Mode)
	}
	if whole {
		return billing.Holding{Memory: 1 << 30, Cards: cards}
	}
	return billing.Holding{Memory: 1 << 30}
}

// asksOtherShape tells whether ga asks for the shape that the pool does not give.
func asksOtherShape(ga *v1alpha1.GPUReservation, gp *v1alpha1.GPUPool) bool {
	_, whole := ga.Spec.WholeCards()
	return whole != gp.Spec.IsWholeCard() && !isReserved(ga)
}

// tellsGate tells whether the reservation may be told what its pool's settings
// say: of a price, a team without access is told nothing, only that it has no
// access (condition PoolAccess).
func (s poolRulesState) tellsGate() bool {
	return s.access.Open || s.gate.closed != v1alpha1.ReasonNoPriceInForce && s.gate.closed != v1alpha1.ReasonCurrencyUnread
}

// reason is why the pool takes no request, as the conditions name it.
func (g poolGate) reason() string {
	if g.closed == "" {
		return v1alpha1.ReasonPoolDisabled // made by hand: its switch
	}
	return g.closed
}

// says is the start of what is told of a closed pool.
func (g poolGate) says(pool string) string {
	switch g.closed {
	case v1alpha1.ReasonNoPriceInForce:
		return "pool " + pool + " has no price in force"
	case v1alpha1.ReasonCurrencyUnread:
		return "the currency of the price of pool " + pool + " is not known yet"
	}
	return fmt.Sprintf(v1alpha1.PoolDisabledMessage, pool)
}

// holds is says in a sentence about more time or a Lifetime.
func (g poolGate) holds(pool string) string {
	if g.reason() == v1alpha1.ReasonPoolDisabled {
		return "pool " + pool + " is switched off"
	}
	return g.says(pool)
}

// waits is what a request that waits for the pool is told.
func (g poolGate) waits(pool string) string {
	const ask = " Ask an administrator."
	starts := pools.PriceStartText(g.price)
	if starts == "" {
		starts = ask
	}
	switch g.closed {
	case v1alpha1.ReasonNoPriceInForce:
		return "Pool " + pool + " has no price yet. Your request waits." + starts
	case v1alpha1.ReasonCurrencyUnread:
		return "The currency of the price of pool " + pool + " is not known yet. Your request waits." + starts
	}
	return poolOffMessage(pool)
}

// again is when the pool is told open.
func (g poolGate) again() string {
	if g.reason() == v1alpha1.ReasonPoolDisabled {
		return "once the pool is enabled again"
	}
	return "once a price is in force"
}

// pending is why a renewal waits.
func (g poolGate) pending() string {
	switch g.closed {
	case v1alpha1.ReasonNoPriceInForce:
		return "no price"
	case v1alpha1.ReasonCurrencyUnread:
		return "currency not known"
	}
	return "pool disabled"
}

// event is the reason of the event of a pool that closes.
func (g poolGate) event() string {
	if g.reason() == v1alpha1.ReasonPoolDisabled {
		return eventPoolDisabled
	}
	return g.closed
}

// wait is how long until a price of the pool begins or ends for the
// reservation: no event says so. 0: none is known. At most an hour, so that a
// clock that is put right counts.
func (g poolGate) wait(now time.Time) time.Duration {
	if g.price.Changes.IsZero() {
		return 0
	}
	return min(max(g.price.Changes.Sub(now), 0)+10*time.Millisecond, time.Hour)
}

// lastGate is the word on the pool before a claim or more time: the settings as
// the API server has them, read under the pool's lock. What cannot be read is
// told by the error, a slotWaitError.
func (r *GPUReservationReconciler) lastGate(ctx context.Context, ga *v1alpha1.GPUReservation, level string) (poolGate, error) {
	ctx, cancel := context.WithTimeout(ctx, slotTimeout)
	defer cancel()
	g, err := r.poolGate(ctx, r.slots.live, ga, level)
	if err != nil {
		logf.FromContext(ctx).Error(err, "cannot read the settings of the pool; no claim and no more time until then", "pool", ga.Spec.Pool)
		return poolGate{}, &slotWaitError{after: noCapacityRequeue, why: poolUncheckedText}
	}
	return g, nil
}

// poolAccessNow is poolAccess as the API server has it, for a claim: access taken
// away a moment ago gives no GPU. What cannot be read is told by the error, a
// slotWaitError.
func (r *GPUReservationReconciler) poolAccessNow(ctx context.Context, s Settings, pool, team string, nsRank int) (pools.Access, string, error) {
	ctx, cancel := context.WithTimeout(ctx, slotTimeout)
	defer cancel()
	a, level, err := r.accessFrom(ctx, r.slots.live, s, pool, team, nsRank)
	if err != nil {
		logf.FromContext(ctx).Error(err, "cannot read who has access to the pool; no claim until then", "pool", pool)
		return pools.Access{}, "", &slotWaitError{after: noCapacityRequeue, why: poolUncheckedText}
	}
	return a, level, nil
}

// waitsForPrice tells whether ga was told that its pool has no price.
func waitsForPrice(ga *v1alpha1.GPUReservation) bool {
	return waitsForPool(ga, v1alpha1.ReasonNoPriceInForce, v1alpha1.ReasonCurrencyUnread)
}

// olderAtOpening tells whether ga must let an older request go first: all those
// that wait for a price wake up at the same moment. Only for openingTurn, so
// that one that cannot be served holds nobody up.
func (r *GPUReservationReconciler) olderAtOpening(ctx context.Context, ga *v1alpha1.GPUReservation, g poolGate) (bool, error) {
	if g.since.IsZero() || r.nodeTime().Sub(g.since) >= openingTurn {
		return false, nil
	}
	var all v1alpha1.GPUReservationList
	if err := r.client.List(ctx, &all, client.MatchingFields{gpuReservationPoolField: ga.Spec.Pool}); err != nil {
		return false, fmt.Errorf("list GPUReservations: %w", err)
	}
	return slices.ContainsFunc(all.Items, func(o v1alpha1.GPUReservation) bool {
		return o.DeletionTimestamp.IsZero() && waitsForPrice(&o) && queueBefore(&o, ga)
	}), nil
}

// applyStoredDuration is applyDuration, unless ga ended with more time stored
// (endedWithStoredTime) and its settings let the pool give time now (poolOn):
// that time is then given up, which is said once, the end date stays and the
// edit is settled.
func (r *GPUReservationReconciler) applyStoredDuration(orig, ga *v1alpha1.GPUReservation, poolOn bool, maximum time.Duration, renewable bool,
	m *cardMaintenance) (pending *time.Time) {
	if !poolOn || !r.endedWithStoredTime(orig, time.Now()) {
		return r.applyDuration(ga, maximum, renewable, m)
	}
	if ga.Spec.Kind != v1alpha1.KindLifetime && asksForLonger(ga, maximum, m) {
		r.recorder.Eventf(ga, corev1.EventTypeWarning, eventRenewalHeld,
			"the renewal is not applied: the reservation ended at %s, before pool %s could give it more time", expiryText(ga), ga.Spec.Pool)
	}
	return nil
}

// endedWithStoredTime tells whether a reservation of a managed pool has ended
// and an edit seen before has not been settled: something held it back, and
// whatever that was (the price, the access, the class, the node), stored time
// never brings back a reservation that has ended. More time asked for after the
// end is no stored time. orig is the reservation as stored.
func (r *GPUReservationReconciler) endedWithStoredTime(orig *v1alpha1.GPUReservation, now time.Time) bool {
	c := meta.FindStatusCondition(orig.Status.Conditions, v1alpha1.ConditionPoolEnabled)
	return r.slots.manages(orig.Spec.Pool) && isExpired(orig, now) &&
		c != nil && c.ObservedGeneration == orig.Generation &&
		durationSettledAt(orig) != orig.Generation
}
