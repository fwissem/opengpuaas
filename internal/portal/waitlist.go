package portal

import (
	"fmt"
	"slices"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
)

// The waiting list when a pool is full (Part B): the controller places the
// reservations of a pool that wait for capacity in creation order, per size
// (or the pool's whole cards), and writes each one's place in
// status.waiting. The pages show that place; Assign lets a user join the
// list of a full size. Everything here is best effort.

// waitingCards is the key of a pool's list of whole cards.
const waitingCards = "cards"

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

// waitingKey is the list of a reservation in its pool: its size, or cards.
func waitingKey(a *v1alpha1.GPUReservation) string {
	if _, whole := a.Spec.WholeCards(); whole {
		return waitingCards
	}
	size := a.Spec.SliceSize()
	return size.String()
}

// waitingCounts counts the reservations of pool on each of its waiting
// lists, by waitingKey.
func waitingCounts(gas []v1alpha1.GPUReservation, pool string) map[string]int {
	out := map[string]int{}
	for i := range gas {
		if a := &gas[i]; a.Spec.Pool == pool && controller.OnWaitingList(a) {
			out[waitingKey(a)]++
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

// waitingIn counts the reservations on every waiting list of a pool.
func waitingIn(pv PoolView) int {
	n := 0
	for _, c := range pv.waiting {
		n += c
	}
	return n
}

// joinText says how many wait on a full pool or size and that a request
// joins them.
func joinText(waiting int) string {
	return fmt.Sprintf("full: %d waiting; you can join the waiting list", waiting)
}
