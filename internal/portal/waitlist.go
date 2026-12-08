package portal

import (
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The waiting list when a pool is full (Part B): the controller places the
// reservations of a pool that wait for capacity in creation order, per size
// (or the pool's whole cards), and writes each one's place in
// status.waiting. The pages show that place; Assign lets a user join the
// list of a full size while the team's quota leaves room for it. Everything
// here is best effort.

// waitingQuotaMessage refuses a join whose team's reservations and waiting
// requests of the size already take its quota (decision of 11e: a waiting
// request holds nothing in the controller, so the portal bounds the list).
const waitingQuotaMessage = "Your team's limit for this size is used up by its reservations and waiting requests: release one, or ask your portal administrator to raise the limit."

// WaitingView is a reservation's place in its waiting list, as the API
// carries it.
type WaitingView struct {
	Position int32 `json:"position"`
	Length   int32 `json:"length"`
}

// waitingOf is the place of a reservation on a waiting list, nil when it is
// not on one (a stale status.waiting included).
func waitingOf(a *v1alpha1.GPUReservation) *WaitingView {
	if w := a.Status.Waiting; w != nil && controller.OnWaitingList(a) {
		return &WaitingView{Position: w.Position, Length: w.Length}
	}
	return nil
}

// waiter is a reservation on a waiting list of its pool: its list (whole
// cards, or a size) and what it would count against its team's quota.
type waiter struct {
	cards   bool
	size    resource.Quantity
	holding quota.Holding
}

// inList tells whether w waits in the list of whole cards (cards) or of size.
func (w waiter) inList(cards bool, size resource.Quantity) bool {
	return w.cards == cards && (cards || w.size.Cmp(size) == 0)
}

// waitersBy lists, by pool, the reservations on a waiting list, each with
// what it would count against its team's quota (whole cards by the pool's
// card memory, 0 when not known: a figure for the form only).
func waitersBy(items []v1alpha1.GPUReservation, cardMemory map[string]*resource.Quantity) map[string][]waiter {
	out := map[string][]waiter{}
	for i := range items {
		a := &items[i]
		if !controller.OnWaitingList(a) {
			continue
		}
		_, whole := a.Spec.WholeCards()
		h, _ := quota.HoldingOf(a, reservation.LifetimeActive(a), cardMemory[a.Spec.Pool])
		out[a.Spec.Pool] = append(out[a.Spec.Pool], waiter{cards: whole, size: a.Spec.SliceSize(), holding: h})
	}
	return out
}

// countWaiting counts the waiters of one list.
func countWaiting(ws []waiter, cards bool, size resource.Quantity) int {
	n := 0
	for _, w := range ws {
		if w.inList(cards, size) {
			n++
		}
	}
	return n
}

// waitingHoldings are the quota holdings of the waiters of one list.
func waitingHoldings(ws []waiter, cards bool, size resource.Quantity) []quota.Holding {
	var out []quota.Holding
	for _, w := range ws {
		if w.inList(cards, size) {
			out = append(out, w.holding)
		}
	}
	return out
}

// poolFull tells that a pool has nothing free now: no free device of any
// size, or no free whole card.
func poolFull(pv PoolView) bool {
	if pv.wholeCard {
		return pv.freeTogether == 0
	}
	return len(pv.Sizes) > 0 && !slices.ContainsFunc(pv.Sizes, func(s SizeView) bool { return s.Free > 0 })
}

// joinText says how many wait on a full pool and that a request joins
// them; never "0 waiting" (decision 42).
func joinText(waiting int) string {
	if waiting == 0 {
		return "full; nobody is waiting: a request would be first in the waiting list"
	}
	return fmt.Sprintf("full; %d waiting ahead of you: a request joins the waiting list", waiting)
}
