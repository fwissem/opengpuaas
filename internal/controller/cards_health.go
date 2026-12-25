package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// The billing pause of a reservation of several whole cards: only the
// unhealthy cards are not billed. status.cardStates says which. Each change of
// their number is a cut: the billed stretch before it ends
// (status.pendingCloses) and the next one begins (status.billedSince), with
// its number of paused cards. One card, or a slice, stays with applyCardHealth
// and pauseBilling.

// severalCards is the number of cards of a reservation of several whole
// cards, 0 for one card or a slice.
func severalCards(ga *v1alpha1.GPUReservation) int32 {
	if n, whole := ga.Spec.WholeCards(); whole && n > 1 {
		return n
	}
	return 0
}

// pausedCards is how many of several cards are not billed.
func pausedCards(ga *v1alpha1.GPUReservation) (n int32) {
	if severalCards(ga) == 0 {
		return 0
	}
	for _, s := range ga.Status.CardStates {
		if s.BillingPaused {
			n++
		}
	}
	return n
}

// stretchStart is when the current number of billed cards began: at the last
// cut, else with the hold.
func stretchStart(ga *v1alpha1.GPUReservation) metav1.Time {
	if b := ga.Status.BilledSince; b != nil {
		return *b
	}
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil {
		return c.LastTransitionTime
	}
	return metav1.Time{}
}

// billedHoldOfCards is billedHold for several cards: the hold is billed until
// all of them are paused.
func billedHoldOfCards(ga *v1alpha1.GPUReservation, reserved *metav1.Condition) (held bool, since metav1.Time, afterPause bool) {
	p := ga.Status.BillingPausedAt
	switch {
	case reserved.Status != metav1.ConditionTrue || p == nil:
		return reserved.Status == metav1.ConditionTrue, reserved.LastTransitionTime, false
	case pausedCards(ga) == severalCards(ga):
		return false, *p, true
	}
	return true, stretchStart(ga), true
}

// addPendingClose adds the end of a billed stretch to status.pendingCloses,
// unless the list is full (finish warns).
func addPendingClose(ga *v1alpha1.GPUReservation, p v1alpha1.PendingClose) {
	if len(ga.Status.PendingCloses) < v1alpha1.MaxPendingCloses {
		p.ClaimCreated = ga.Status.ClaimCreated
		ga.Status.PendingCloses = append(ga.Status.PendingCloses, p)
	}
}

// notBefore is at, or start when at is less than clockTolerance before it: a
// start moved on by seconds (cut) is no clock set back. An earlier time stays:
// the record then flags the end as wrong.
func notBefore(at, start time.Time) time.Time {
	if at.Before(start) && start.Sub(at) < clockTolerance {
		return start
	}
	return at
}

// cardLook is what one look at the slices says of a card.
type cardLook struct {
	health    inventory.Health
	noExecute bool
	// recovered: healthy, and its device is published.
	recovered bool
}

// lookAtCards reads the cards of results, whose states are states (their card
// is brought up to date). known is false while nothing can be said of one.
func (r *GPUReservationReconciler) lookAtCards(ctx context.Context, claim *resourcev1.ResourceClaim, results []resourcev1.DeviceRequestAllocationResult,
	states []v1alpha1.CardState, all []resourcev1.ResourceSlice, nodeGone bool) (looks []cardLook, known bool) {
	if nodeGone && poolUnpublished(all, results) {
		for range results {
			looks = append(looks, cardLook{health: inventory.HealthGone})
		}
		return looks, true
	}
	memory := recordedCardMemory(claim)
	for i, res := range results {
		// A card replaced under the same device name is judged as it is now.
		if info, found := r.deviceInfo(ctx, all, res); found {
			states[i].Card = info.card
		}
		h, noExecute, known := inventory.CardHealth(all, res.Driver, res.Pool, res.Device, states[i].Card, r.inventoryOptions())
		if !known {
			return nil, false
		}
		published, known := devicePublished(all, res, memory)
		looks = append(looks, cardLook{health: h, noExecute: noExecute, recovered: h == inventory.HealthOK && published && known})
	}
	return looks, true
}

// applyCardsHealth is applyCardHealth for several whole cards. CardHealthy is
// False while any of them is unhealthy, with one event for each change of
// their number. A card that fails during the hold pauses, when the setting is
// on or the hold paused already; one that was unhealthy when it was given is
// billed until it has recovered once. When nothing is known nothing changes.
func (r *GPUReservationReconciler) applyCardsHealth(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim,
	all []resourcev1.ResourceSlice, nodeGone bool) {
	st := &ga.Status
	results := claim.Status.Allocation.Devices.Results
	results = results[:min(len(results), v1alpha1.MaxWholeCards)]
	states, given := make([]v1alpha1.CardState, len(results)), make([]bool, len(results))
	for i, res := range results {
		name := truncate(res.Device, maxReadableLength)
		j := slices.IndexFunc(st.CardStates, func(s v1alpha1.CardState) bool { return s.Device == name })
		if given[i] = j < 0; given[i] {
			states[i].Device = name
		} else {
			states[i] = st.CardStates[j]
		}
	}
	looks, known := r.lookAtCards(ctx, claim, results, states, all, nodeGone)
	if !known {
		return
	}
	on := r.teamPublisher.Settings().PauseWhileCardUnhealthy || st.BillingPausedAt != nil
	var failed, late []int
	for i := range states {
		s := &states[i]
		switch sick := looks[i].health != inventory.HealthOK; {
		case sick && given[i]:
			s.Unhealthy = true
		case sick && !s.Unhealthy:
			s.Unhealthy = true
			failed = append(failed, i)
		case s.Unhealthy && looks[i].recovered:
			s.Unhealthy, s.UnhealthySince, s.BillingPaused = false, nil, false
		case on && s.UnhealthySince != nil:
			late = append(late, i)
		}
	}
	was := unhealthyCards(st.CardStates)
	// Before the hold nothing is billed: a card unhealthy by then was given so.
	if meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionReserved) {
		r.cutBilling(ctx, ga, states, failed, late, on)
	}
	st.CardStates = states
	r.tellCardsHealth(ga, looks, was)
}

// unhealthyCards counts the unhealthy cards of states.
func unhealthyCards(states []v1alpha1.CardState) (n int) {
	for _, s := range states {
		if s.Unhealthy {
			n++
		}
	}
	return n
}

// cutBilling brings the billed stretches of ga from the paused cards of its
// status to those of states: first the faults of before the setting was
// turned on (late), each from its own time, then what changed in this look
// (failed, and the recoveries in states), in one cut.
func (r *GPUReservationReconciler) cutBilling(ctx context.Context, ga *v1alpha1.GPUReservation, states []v1alpha1.CardState, failed, late []int, on bool) {
	st := &ga.Status
	if !on {
		if len(failed) > 0 {
			end, known, _ := r.clock.at(false) // finish returns the error
			// After the start: an earlier one is not of this hold.
			at := toSecond(end)
			if first := toSecond(stretchStart(ga).Time).Add(time.Second); at.Before(first) {
				at = first
			}
			for _, i := range failed {
				states[i].UnhealthySince = &metav1.Time{Time: at}
			}
			st.Undated = st.Undated || !known
		}
		return
	}
	before := pausedCards(ga)
	after := before
	var rec billing.Record
	if be := r.backend(); be != nil && len(late) > 0 {
		rec, _, _ = be.record(ctx, ga.UID) // unread: the times in the status are used
	}
	slices.SortStableFunc(late, func(a, b int) int { return states[a].UnhealthySince.Compare(states[b].UnhealthySince.Time) })
	for k, i := range late {
		// The part a change closed is final (pauseBilling).
		at := toSecond(states[i].UnhealthySince.Time)
		if split := toSecond(rec.OpenSince()); split.After(at) {
			at = split
		}
		after++
		next := k + 1
		if next < len(late) && !toSecond(states[late[next]].UnhealthySince.Time).After(at) {
			continue // one cut for those of one second
		}
		r.cut(ctx, ga, before, after, at, at, !st.Undated)
		before = after
	}
	for _, i := range late {
		states[i].UnhealthySince, states[i].BillingPaused = nil, true
	}
	for _, i := range failed {
		states[i].BillingPaused = true
	}
	after = 0
	for _, s := range states {
		if s.BillingPaused {
			after++
		}
	}
	if after == before {
		return
	}
	end, known, _ := r.clock.at(false)
	from := end
	if r.clock.differs() {
		from, _, _ = r.clock.at(true)
	}
	r.cut(ctx, ga, before, after, end, from, known)
}

// cut ends the stretch of ga with before paused cards at end, and begins the
// one with after paused cards at from (the same time, unless the two clocks
// differ). The start names a stretch in the record, so from moves on by
// seconds while another stretch began then. known is false when nothing says
// that the time is right: both stretches are then not charged.
func (r *GPUReservationReconciler) cut(ctx context.Context, ga *v1alpha1.GPUReservation, before, after int32, end, from time.Time, known bool) {
	st, n := &ga.Status, severalCards(ga)
	start := stretchStart(ga)
	last := start.Time // the last time billed
	if before == n && st.BillingPausedAt != nil {
		last = st.BillingPausedAt.Time
	}
	same := end.Equal(from)
	end, from = notBefore(toSecond(end), toSecond(last)), notBefore(toSecond(from), toSecond(last))
	taken := r.stretchStarts(ctx, ga)
	for slices.ContainsFunc(taken, from.Equal) {
		from = from.Add(time.Second)
	}
	if same {
		end = from
	}
	if before < n {
		reason := v1alpha1.UsageCloseCardUnhealthy
		if after < before {
			reason = v1alpha1.UsageCloseCardRecovered
		}
		st.Undated = st.Undated || !known
		addPendingClose(ga, v1alpha1.PendingClose{Start: start, End: metav1.NewTime(end), Reason: string(reason), Undated: st.Undated, PausedCards: before})
		st.BillingPausedAt = &metav1.Time{Time: end}
	}
	if after < n {
		st.BilledSince, st.Undated = &metav1.Time{Time: from}, !known
	}
}

// stretchStarts are the starts that name a stretch already, to the second:
// the current one, those waiting for the record and those in it.
func (r *GPUReservationReconciler) stretchStarts(ctx context.Context, ga *v1alpha1.GPUReservation) []time.Time {
	starts := []time.Time{toSecond(stretchStart(ga).Time)}
	for _, p := range ga.Status.PendingCloses {
		starts = append(starts, toSecond(p.Start.Time))
	}
	if be := r.backend(); be != nil {
		rec, _, _ := be.record(ctx, ga.UID) // unread: the times in the status are used
		for _, iv := range rec.Intervals {
			starts = append(starts, toSecond(iv.Start))
		}
	}
	return starts
}

// tellCardsHealth sets CardHealthy from status.cardStates, and gives an event
// when the number of unhealthy cards is no longer was.
func (r *GPUReservationReconciler) tellCardsHealth(ga *v1alpha1.GPUReservation, looks []cardLook, was int) {
	now := unhealthyCards(ga.Status.CardStates)
	msg := "all cards are healthy again; the reservation can be renewed"
	if now > 0 {
		var reason inventory.Health
		reason, msg = cardsUnhealthyMessage(ga, looks)
		r.turn(ga, v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, string(reason), msg)
	} else if cardUnhealthy(ga) {
		r.turn(ga, v1alpha1.ConditionCardHealthy, metav1.ConditionTrue, v1alpha1.ReasonCardRecovered, msg)
	}
	switch {
	case now > was:
		r.recorder.Event(ga, corev1.EventTypeWarning, v1alpha1.EventCardUnhealthy, msg)
	case now < was:
		r.recorder.Event(ga, corev1.EventTypeNormal, v1alpha1.EventCardRecovered, msg)
	}
}

// cardsUnhealthyMessage is the reason and message of CardHealthy False for
// several cards: which are unhealthy, and what is billed.
func cardsUnhealthyMessage(ga *v1alpha1.GPUReservation, looks []cardLook) (inventory.Health, string) {
	var reason inventory.Health
	var named []string
	evicts := false
	for i, s := range ga.Status.CardStates {
		if !s.Unhealthy {
			continue
		}
		h := looks[i].health
		if h == inventory.HealthOK {
			h = inventory.HealthGone // no fault now, but not published yet
		}
		if len(named) == 0 {
			reason = h
		}
		named = append(named, fmt.Sprintf("%s: %s", s.Device, pools.HealthText(h)))
		evicts = evicts || looks[i].noExecute
	}
	n, paused := severalCards(ga), pausedCards(ga)
	verb := "are"
	if len(named) == 1 {
		verb = "is"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d of the %d cards %s unhealthy (%s); ", len(named), n, verb, strings.Join(named, ", "))
	switch {
	case paused == 0:
	case paused == n:
		b.WriteString("none is billed until one is healthy again; ")
	default:
		off := fmt.Sprintf("%d are not billed until they are healthy again", paused)
		if paused == 1 {
			off = "one is not billed until it is healthy again"
			if len(named) == 1 {
				off = "it is not billed until it is healthy again"
			}
		}
		others := fmt.Sprintf("the other %d are billed", n-paused)
		if n-paused == 1 {
			others = "the other one is billed"
		}
		fmt.Fprintf(&b, "%s, %s; ", off, others)
	}
	if evicts {
		b.WriteString("Kubernetes evicts the pods that use them (the driver's NoExecute taint): release it and reserve again; " +
			"the reservation is kept and counted until you delete it; ")
	} else {
		b.WriteString("the reservation keeps running and is counted until you delete it; ")
	}
	b.WriteString("it cannot be renewed while a card is unhealthy; reserve again for healthy cards")
	return reason, b.String()
}
