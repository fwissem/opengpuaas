package billing

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// MaxIntervals bounds the intervals of a record (the CRD's MaxItems). A
// split stops one short of it, so that a record never runs out of room
// to close an interval; a record that is full opens no new one.
const MaxIntervals = v1alpha1.MaxUsageIntervals

// Weights are the weights of an interval; From is when they took effect.
// A nil weight is not set. Currency is their unit; "": cost units. Factor
// multiplies them for the interval's level; nil: 1. Discount is what its team
// has off, nil: nothing, and DiscountFrom since when, also when it is
// nothing again: zero when the team never had one. The two say how the
// interval follows the dates to come, so they do not depend on a price.
type Weights struct {
	PerGBHour, PerCardHour *Weight
	From                   time.Time
	Currency               string
	Factor                 *Weight
	Discount               *Percent
	DiscountFrom           time.Time
}

// setPrice gives w the price of p and keeps its discount.
func (w *Weights) setPrice(p Weights) {
	p.Discount, p.DiscountFrom = w.Discount, w.DiscountFrom
	*w = p
}

// setDiscount gives w the discount of d and keeps its price.
func (w *Weights) setDiscount(d Weights) { w.Discount, w.DiscountFrom = d.Discount, d.DiscountFrom }

// priced tells whether w has a price at all.
func (w Weights) priced() bool { return w.PerGBHour != nil || w.PerCardHour != nil }

// Attrs are what an interval is billed as; a change of any of them splits it.
type Attrs struct {
	Team, Organisation, Level string
	Kind                      v1alpha1.ReservationKind
	Weights                   Weights
}

// Interval is one stretch of a record with fixed attributes.
type Interval struct {
	Attrs
	Start, End time.Time // End zero: open
	// ClaimCreated is when the claim of its hold was created, by the API
	// server's clock: the hold cannot have started before. Zero: not known.
	ClaimCreated time.Time
	// Undated: nothing said that the clock was right when its hold began or
	// ended. It is not charged.
	Undated bool
	// WrongEnd: the end stored for its hold is before Start, or after the next
	// hold's start (the controller's clock changed meanwhile), so it ends at
	// that start and the hours really held are not known.
	WrongEnd bool
	// PausedCards is how many of the record's cards are not billed (Record.billed).
	PausedCards int32
	// GPUSecondsAtStart and GPUSecondsAtEnd are the activity counter at the
	// two ends; nil: not measured. A split dated in the past (kind, weights)
	// carries the counter read when it is written, so the activity up to then
	// goes to the earlier interval: an approximation, since no caller has the
	// counter at the split instant.
	GPUSecondsAtStart, GPUSecondsAtEnd *int64
	CloseReason                        v1alpha1.UsageCloseReason
}

// Open tells whether the interval has not ended.
func (iv Interval) Open() bool { return iv.End.IsZero() }

// Record is the billing record of one reservation.
type Record struct {
	UID             types.UID
	Namespace, Name string
	Pool, Model     string
	Node            string // the device's node at the first interval; "": not known
	Memory          int64  // bytes held
	Cards           int32  // 0: sliced
	QuotaTeam       string
	Intervals       []Interval
	EndReason       v1alpha1.UsageEndReason
	Version         string // the store's version; "": not stored yet
	// Created is when the reservation was created and Written the last write
	// of the record's intervals, both by the API server's clock, never the
	// controller's: what the hours are checked against (window). Zero: not
	// known.
	Created, Written time.Time
	// Overruns are the closed intervals found to end after the write that
	// closed them, and those with a wrong end. A later write moves Written, so
	// the finding is kept.
	Overruns []Overrun
}

// Overrun is the interval that started at Start and ran to PossibleEnd at
// most, whatever it says.
type Overrun struct{ Start, PossibleEnd time.Time }

// Ended tells whether the record has its end reason: nothing changes it any
// more.
func (r Record) Ended() bool { return r.EndReason != "" }

// Team is the team of the last interval, whose discounts it follows; "" for
// a record without one.
func (r Record) Team() string {
	if n := len(r.Intervals); n > 0 {
		return r.Intervals[n-1].Team
	}
	return ""
}

// Full tells whether the record holds MaxIntervals intervals, none open: a
// new hold cannot be recorded, and Next opens nothing for it. A caller that
// observes the reservation holding a full record raises a Warning event and
// a counter, as for an interval closed with SplitsExhausted.
func (r Record) Full() bool { return len(r.Intervals) >= MaxIntervals && r.open() < 0 }

// open is the index of the open interval, -1 when none is.
func (r Record) open() int {
	if n := len(r.Intervals); n > 0 && r.Intervals[n-1].Open() {
		return n - 1
	}
	return -1
}

// OpenSince is the start of the open interval; zero: none is open.
func (r Record) OpenSince() time.Time {
	if i := r.open(); i >= 0 {
		return r.Intervals[i].Start
	}
	return time.Time{}
}

// Observation is the reservation as stored, seen at Now.
type Observation struct {
	Now time.Time
	// NowLatest is Now by the later of two clocks that differ, Now being by the
	// earlier; zero: they agree. A change of the owner between them (split) ends
	// the old one's hours at Now and starts the new one's at NowLatest: neither
	// gets an hour of the other's.
	NowLatest time.Time
	// NowUnknown: Now can be wrong. A hold that goes on is not split then: the
	// change waits for a time that is known.
	NowUnknown bool
	// Holding is true while condition Reserved is True; HeldSince is its
	// LastTransitionTime: the start, or the end when Holding is false.
	Holding   bool
	HeldSince time.Time
	// ClaimCreated is when the claim of the current hold was created; zero:
	// not known.
	ClaimCreated time.Time
	// Undated is status.undated: nothing said that the clock was right when the
	// hold began, or ended when Holding is false.
	Undated bool
	// HoldEndedAt is status.holdEndedAt: when Reserved last turned False (a
	// controller before decision 86 kept an earlier end the record had not
	// closed). It survives a new hold, so a close the record missed and that
	// no pending close covers is still dated right. Zero: not stored.
	HoldEndedAt time.Time
	// Retaken is true while Reserved is True again for pods that took the
	// claim after its release was published (ClaimInUse): the end before
	// this hold was a release.
	Retaken bool
	// Released is true when Reserved turned False for the release
	// (WaitingForClaimDeletion), false when the allocation was lost.
	Released bool
	// Attrs are the attributes now; AttrsKnown is false while the namespace
	// or the keys cannot be read: then nothing opens, and only a new price
	// splits. Their Weights are not read: the prices are the Tariff's.
	Attrs      Attrs
	AttrsKnown bool
	// Tariff are the prices of the reservation's pool, empty when it does not
	// exist, and the discounts of its teams: the one of the record's last
	// interval and the one of Attrs. Nil, or without one of the two: they
	// could not be read, and Next writes nothing, since an interval closed at
	// a wrong price stays wrong.
	Tariff *Tariff
	// KindSince is the LastTransitionTime of the Lifetime condition while a
	// Lifetime is active: its turn to True, where the activation splits.
	// Zero: the split is at Now, as when a Lifetime runs as Timed again (no
	// time is stored for that turn).
	KindSince time.Time
	// GPUSeconds is status.usage.gpuSeconds; nil: not measured. It is the
	// counter now, used for both pieces of a split even one dated in the
	// past (see Interval).
	GPUSeconds *int64
	// Ending is true when the finalizer is about to go: the open interval
	// closes and EndReason is set.
	Ending    bool
	EndReason v1alpha1.UsageEndReason
	// PendingCloses are status.pendingCloses: the holds that ended and that
	// the record may not show yet (decision 86). While there are any,
	// HoldEndedAt only dates an earlier hold that is not among them.
	PendingCloses []Hold
	// PausedCards is how many of several whole cards are not billed in the
	// hold that goes on: a change of it is a new hold for the record.
	PausedCards int32
	// Unhealthy is true when HoldEndedAt is a pause of the billing for an
	// unhealthy card (status.billingPausedAt, decision 85), not the end of
	// condition Reserved: an interval closed there is labelled CardUnhealthy.
	Unhealthy bool
}

// priced tells whether o has the prices, and the discounts of the teams, that
// bringing r up to date needs.
func (o Observation) priced(r Record) bool {
	if o.Tariff == nil {
		return false
	}
	return o.Tariff.knows(r.Team()) && (!o.AttrsKnown || o.Tariff.knows(o.Attrs.Team))
}

// Latest is the latest time o knows of: when it was seen, or the stored end of
// a hold when the clock was set back since. Next takes no price later. A start
// can be later (two clocks that differ), and takes none: pricedAt.
func (o Observation) Latest() time.Time {
	times := []time.Time{o.Now, o.HoldEndedAt}
	if !o.Holding {
		times = append(times, o.HeldSince)
	}
	for _, h := range o.PendingCloses {
		times = append(times, h.End)
	}
	return slices.MaxFunc(times, time.Time.Compare)
}

// pricedAt is the time whose price a hold that started at start takes: start,
// or Now while that is still to come. A price announced for the time between
// can be taken back; once it is in force the hold is split at it (split).
func (o Observation) pricedAt(start time.Time) time.Time {
	if now := toSecond(o.Now); start.After(now) {
		return now
	}
	return start
}

// Hold is a hold that ended, [Start, End), from status.pendingCloses. One the
// record never opened is written with the attributes observed when it is
// written and the prices of its own hours.
type Hold struct {
	Start, End time.Time
	Reason     v1alpha1.UsageCloseReason
	// ClaimCreated and Undated are as in Observation.
	ClaimCreated time.Time
	Undated      bool
	PausedCards  int32
}

// Settled tells whether the record needs nothing more from the pending
// hold h of o: it shows h closed, or h is stale, or the record cannot take
// it (ended, or full). The controller drops a settled hold from the status.
func Settled(r Record, o Observation, h Hold) bool {
	if r.Ended() {
		return true
	}
	c := r
	c.Intervals = slices.Clone(r.Intervals)
	o.AttrsKnown, o.Tariff = true, &Tariff{} // whether a hold is settled does not depend on them
	changed, _ := c.closeHold(h, o)
	return !changed
}

// Blocked tells whether Next leaves a pending hold of o unwritten because it
// must open and the attributes are unknown. Ending then, the record ends
// without it: the controller warns. An ended record takes nothing: not blocked.
func Blocked(r Record, o Observation) bool {
	if r.Ended() {
		return false
	}
	c := r
	c.Intervals = slices.Clone(r.Intervals)
	o.Tariff = &Tariff{} // as in Settled
	for _, h := range c.sortedHolds(o.PendingCloses) {
		if _, blocked := c.closeHold(h, o); blocked {
			return true
		}
	}
	return false
}

// sortedHolds is hs in the order they were held: the one that owns the open
// interval, then by claim, then by start. The API server dates the claims, so
// a clock that changed between two holds does not swap them.
func (r Record) sortedHolds(hs []Hold) []Hold {
	hs = slices.Clone(hs)
	slices.SortStableFunc(hs, func(a, b Hold) int {
		switch i := r.open(); {
		case i < 0:
		case r.owns(a.Start, i):
			return -1
		case r.owns(b.Start, i):
			return 1
		}
		if !a.ClaimCreated.IsZero() && !b.ClaimCreated.IsZero() && !a.ClaimCreated.Equal(b.ClaimCreated) {
			return a.ClaimCreated.Compare(b.ClaimCreated)
		}
		return a.Start.Compare(b.Start)
	})
	return hs
}

// closeHolds writes the pending holds in the order they were held, and stops
// at one it cannot open yet (the attributes unknown), so that none is skipped.
func (r *Record) closeHolds(o Observation) bool {
	changed := false
	for _, h := range r.sortedHolds(o.PendingCloses) {
		ch, blocked := r.closeHold(h, o)
		changed = changed || ch
		if blocked {
			break
		}
	}
	return changed
}

// closeHold writes the pending hold h: the open interval, when h owns it,
// closes at h's end; an open interval of an earlier hold not in the list
// closes as a missed close (decision 78); then h, not in the record yet,
// opens and closes at once. h is skipped when the record has it already, or
// when it is older than what the record shows (past). An end before the start
// (a clock that changed in between) is an end all the same: left out, the
// interval would stay open until the reservation goes. blocked is true when h
// must open and the attributes are unknown.
func (r *Record) closeHold(h Hold, o Observation) (changed, blocked bool) {
	start, end := toSecond(h.Start), toSecond(h.End)
	if start.IsZero() || end.IsZero() {
		return false, false // not a hold
	}
	i := r.open()
	if i >= 0 && r.owns(start, i) {
		r.undate(h.Undated)
		r.closeAt(end, h.Reason, o)
		return true, false
	}
	if r.past(start, h.ClaimCreated) || i >= 0 && o.Holding && r.owns(o.HeldSince, i) {
		return false, false
	}
	if i >= 0 {
		missed := o
		missed.HeldSince, missed.Retaken = start, false
		r.closeMissed(i, missed)
		changed = true
	}
	if len(r.Intervals) >= MaxIntervals {
		return changed, false // the record is full: not recorded
	}
	if !o.AttrsKnown {
		return changed, true
	}
	a := o.Attrs
	a.Weights, _ = o.Tariff.At(o.pricedAt(start), a)
	r.Intervals = append(r.Intervals, Interval{Attrs: a, Start: start, ClaimCreated: h.ClaimCreated, Undated: h.Undated,
		PausedCards: h.PausedCards, GPUSecondsAtStart: o.GPUSeconds})
	r.closeAt(end, h.Reason, o)
	return true, false
}

// undate marks the open interval when undated, before it closes: a price can
// split it then (closeAt), and each part has the mark.
func (r *Record) undate(undated bool) {
	last := &r.Intervals[len(r.Intervals)-1]
	last.Undated = last.Undated || undated
}

// firstOf is the first interval of the hold of interval i: those before it
// that a change of a hold that went on closed belong to it.
func (r Record) firstOf(i int) int {
	for i > 0 && isSplit(r.Intervals[i-1].CloseReason) {
		i--
	}
	return i
}

// owns tells whether the hold that started at start is that of interval i. A
// hold is known by its stored start, never by the order of two dates: they
// can come from two different clocks.
func (r Record) owns(start time.Time, i int) bool {
	return r.Intervals[r.firstOf(i)].Start.Equal(toSecond(start))
}

// HoldOpen tells whether the record shows the hold that started at start, and
// shows it going on.
func (r Record) HoldOpen(start time.Time) bool {
	i := r.open()
	return i >= 0 && r.owns(start, i)
}

// past tells whether the record has a hold that started at start, or shows a
// later one: an old look at the reservation. One whose claim is not older than
// the last one's is new, whatever its dates say (the same claim: a stretch
// after a pause); else the recorded dates tell.
func (r Record) past(start, claim time.Time) bool {
	n := len(r.Intervals)
	if n == 0 {
		return false
	}
	if slices.ContainsFunc(r.Intervals, func(iv Interval) bool { return iv.Start.Equal(start) }) {
		return true
	}
	last := r.Intervals[n-1]
	if !claim.IsZero() && !last.ClaimCreated.IsZero() && !claim.Before(last.ClaimCreated) {
		return false
	}
	return start.Before(last.Start) || start.Before(last.End)
}

// Next is the record after observing o. It is pure and idempotent: Next of
// its own result with the same o changes nothing. changed is false when
// there is nothing to write. Every instant comes from the stored times of
// o, but the split of a label change, which Kubernetes does not time, is
// at o.Now. A closed interval never changes, and an ended record not at all.
// A record without an interval is never written: a reservation that never
// held a GPU has no record. A hold on a Full record is not recorded. The
// pending closes are written first, in the order they were held (decision
// 86). A hold the record does not have is a new one, whatever its dates,
// unless its claim is older (past): the open interval closes at HoldEndedAt
// (decision 78) and the new one opens.
// Whatever opens, splits or closes, each hour is written at the price of
// that hour, however late the write is.
// Instants are taken to the second, as the record stores them.
func Next(r Record, o Observation) (next Record, changed bool) {
	if r.Ended() || !o.priced(r) {
		return r, false
	}
	o.KindSince = toSecond(o.KindSince)
	o.Tariff = o.Tariff.forHolding(r)
	next = r
	next.Intervals = slices.Clone(r.Intervals)
	now := toSecond(o.Now)
	changed = next.closeHolds(o)
	var ch bool
	switch i := next.open(); {
	case i >= 0 && (!o.Holding || o.Ending):
		ch = next.close(i, o, now)
	case i >= 0 && !next.owns(o.HeldSince, i) && !next.past(toSecond(o.HeldSince), o.ClaimCreated):
		// A later hold than the open interval's: the earlier one ended
		// (allocation lost) and its close was missed.
		next.closeMissed(i, o)
		next.start(o)
		ch = true
	case i < 0 && o.Holding && !o.Ending:
		ch = next.start(o)
	}
	changed = changed || ch
	if i := next.open(); i >= 0 && o.Holding && !o.Ending && !o.NowUnknown {
		// A hold just opened too: at the prices since its start.
		changed = next.split(i, o, now) || changed
	}
	if o.Ending && o.EndReason != "" && next.open() < 0 {
		next.EndReason = o.EndReason
		changed = true
	}
	if len(next.Intervals) == 0 {
		return r, false
	}
	if changed {
		next.keepOverruns(r)
	}
	return next, changed
}

// toSecond is t in UTC, to the second; the zero time stays zero.
func toSecond(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC().Truncate(time.Second)
}

// start opens an interval at the stored start, after the last one.
func (r *Record) start(o Observation) bool {
	at := toSecond(o.HeldSince)
	if !o.AttrsKnown || at.IsZero() || len(r.Intervals) >= MaxIntervals {
		return false
	}
	if r.past(at, o.ClaimCreated) {
		return false // a stale observation of a stretch already recorded
	}
	a := o.Attrs
	a.Weights, _ = o.Tariff.At(o.pricedAt(at), a)
	r.Intervals = append(r.Intervals, Interval{Attrs: a, Start: at, ClaimCreated: o.ClaimCreated, Undated: o.Undated,
		PausedCards: o.PausedCards, GPUSecondsAtStart: o.GPUSeconds})
	return true
}

// change is one attribute that differs from the open interval's.
type change struct {
	at     time.Time
	from   time.Time // when the next interval starts, if later than at
	reason v1alpha1.UsageCloseReason
	// apply makes the change and tells whether there was one: a step that
	// changes nothing for the interval does not split it.
	apply func(*Attrs) bool
}

// always is a change that is one whatever the attributes are.
func always(apply func(*Attrs)) func(*Attrs) bool {
	return func(a *Attrs) bool { apply(a); return true }
}

// split brings the open interval up to now: it closes and the next opens at
// each change of an attribute and at each price since its own. The price it
// has stands until a later one, so a stale read of the pool or a clock
// behind never takes a price back. A pool that is gone has no stored time:
// its hours are unpriced from now. The discount is told the same way, by the
// dates of the interval's own team: a new team counts from now with what it
// has off now, and a GPUTeam that is gone, or made again without a discount
// in force, leaves nothing off from now.
func (r *Record) split(i int, o Observation, now time.Time) bool {
	cur, want := r.Intervals[i].Attrs, o.Attrs
	if !o.AttrsKnown {
		if cur.Kind != want.Kind {
			return false // it waits for the attributes, and a price after it with it: splits are in time order
		}
		want = cur
	}
	atOrNow := func(t time.Time) time.Time {
		if t.IsZero() {
			return now
		}
		return t
	}
	var changes []change
	// Between at and gap after it nobody knows whose the hours were.
	gap := max(toSecond(o.NowLatest).Sub(now), 0)
	add := func(differs bool, at time.Time, reason v1alpha1.UsageCloseReason, apply func(*Attrs)) {
		if differs {
			changes = append(changes, change{at: at, from: at.Add(gap), reason: reason, apply: always(apply)})
		}
	}
	add(cur.Team != want.Team, now, v1alpha1.UsageCloseTeamChanged, func(a *Attrs) {
		a.Team = want.Team
		w, _ := o.Tariff.At(now, *a)
		a.Weights.setDiscount(w)
	})
	add(cur.Organisation != want.Organisation, now, v1alpha1.UsageCloseOrganisationChanged, func(a *Attrs) { a.Organisation = want.Organisation })
	add(cur.Level != want.Level, now, v1alpha1.UsageCloseLevelChanged, func(a *Attrs) {
		a.Level = want.Level
		// The price it has, for its new level: that can be another number, not
		// only another factor (forHolding). Of one that is no longer in the
		// lists, as after a wrong clock, the lower counts, before the discount:
		// that has its own dates, and with all off both would cost nothing.
		kept := a.Weights
		w, _ := o.Tariff.At(kept.From, *a)
		kept.setDiscount(Weights{})
		w.setDiscount(Weights{})
		kept.Factor = w.Factor
		if w.From.Equal(kept.From) || !w.From.IsZero() && r.paysLess(w, kept) {
			w.From = kept.From
			kept = w
		}
		a.Weights.setPrice(kept)
	})
	add(cur.Kind != want.Kind, atOrNow(o.KindSince), v1alpha1.UsageCloseKindChanged, func(a *Attrs) { a.Kind = want.Kind })
	soon := now.Add(time.Second) // one effective now counts
	prices, discounts := o.Tariff.priceChanges(cur, soon), o.Tariff.discountChanges(cur, soon)
	known, _ := o.Tariff.At(cur.Weights.From, cur)
	if len(prices) == 0 && !cur.Weights.From.IsZero() && known.From.IsZero() {
		changes = append(changes, change{at: now, reason: v1alpha1.UsageClosePriceChanged,
			apply: always(func(a *Attrs) { a.Weights.setPrice(Weights{}) })})
	}
	// The end of a discount is nobody's between two clocks too: at the earlier
	// one the team would pay in full for hours it had something off.
	known, _ = o.Tariff.At(cur.Weights.DiscountFrom, cur)
	add(cur.Team == want.Team && len(discounts) == 0 && cur.Weights.Discount != nil && known.DiscountFrom.IsZero(), now, v1alpha1.UsageClosePriceChanged,
		func(a *Attrs) { a.Weights.setDiscount(Weights{DiscountFrom: now}) })
	changes = append(append(changes, prices...), discounts...)
	slices.SortStableFunc(changes, func(a, b change) int { return a.at.Compare(b.at) })
	return r.splitAt(changes, now, o.GPUSeconds)
}

// splitAt closes the open interval and opens the next at each of changes,
// which are in time order. An instant is never before the open interval's
// start nor after hi; a change at the start changes the open interval in
// place, unless the next starts later (change.from): the open one is then left
// with no hour. A discount without a price changes it in place too, and what
// changes nothing is left out. It tells whether the record changed.
func (r *Record) splitAt(changes []change, hi time.Time, gpuSeconds *int64) (changed bool) {
	if len(changes) == 0 || r.Intervals[len(r.Intervals)-1].CloseReason == v1alpha1.UsageCloseSplitsExhausted {
		return false
	}
	for _, c := range changes {
		last := &r.Intervals[len(r.Intervals)-1]
		attrs := last.Attrs
		if !c.apply(&attrs) {
			continue
		}
		changed = true
		at := clampTime(c.at, last.Start, hi)
		// The start is the key of an interval. After a wrong clock another
		// hold can have been split at the same price: a second before, then,
		// or after when the next starts later.
		taken := func(at time.Time) bool {
			return slices.ContainsFunc(r.Intervals, func(iv Interval) bool { return iv.Start.Equal(at) })
		}
		from := later(at, c.from)
		if from.After(at) {
			for from.After(last.Start) && taken(from) {
				from = from.Add(time.Second)
			}
		} else {
			for at.After(last.Start) && taken(at) {
				at = at.Add(-time.Second)
			}
			from = at
		}
		// A discount of hours without a price is not worth an interval, which
		// would tell a user that something changed.
		if !from.After(last.Start) || !last.Weights.priced() && !attrs.Weights.priced() && c.reason == v1alpha1.UsageClosePriceChanged {
			last.Attrs = attrs
			continue
		}
		if len(r.Intervals) >= MaxIntervals-1 {
			last.CloseReason = v1alpha1.UsageCloseSplitsExhausted
			return true
		}
		nextIv := Interval{Attrs: attrs, Start: from, ClaimCreated: last.ClaimCreated, Undated: last.Undated,
			PausedCards: last.PausedCards, GPUSecondsAtStart: gpuSeconds}
		last.End, last.CloseReason, last.GPUSecondsAtEnd = at, c.reason, gpuSeconds
		last.WrongEnd = c.at.Before(last.Start) // by a clock that is behind: it had hours
		r.Intervals = append(r.Intervals, nextIv)
	}
	return changed
}

// closeAt ends the open interval at end, for reason unless it already has
// one (SplitsExhausted), split first at each price that took effect before:
// a closed interval is final, so no later write could price those hours. An
// end before its start is a wrong one (WrongEnd): it ends at its start.
func (r *Record) closeAt(end time.Time, reason v1alpha1.UsageCloseReason, o Observation) {
	start := r.Intervals[len(r.Intervals)-1].Start
	wrong := end.Before(start)
	cur := r.Intervals[len(r.Intervals)-1].Attrs
	changes := append(o.Tariff.priceChanges(cur, end), o.Tariff.discountChanges(cur, end)...) // until the end as stored: none to come
	slices.SortStableFunc(changes, func(a, b change) int { return a.at.Compare(b.at) })
	if wrong {
		end = start
	}
	r.splitAt(changes, end, o.GPUSeconds)
	iv := &r.Intervals[len(r.Intervals)-1]
	if iv.CloseReason == "" {
		iv.CloseReason = reason
	}
	iv.End, iv.WrongEnd, iv.GPUSecondsAtEnd = end, wrong, o.GPUSeconds
}

// clampTime is t within [lo, hi]; lo wins when hi is before it.
func clampTime(t, lo, hi time.Time) time.Time {
	if t.After(hi) {
		t = hi
	}
	if t.Before(lo) {
		t = lo
	}
	return t
}

// close ends the open interval at the stored end. Without a usable stored
// end (none, or one before the start: maybe a stale observation) it waits,
// unless the record is ending: then the interval closes at the stored end, a
// wrong one too, or at now when none is stored.
func (r *Record) close(i int, o Observation, now time.Time) bool {
	iv := &r.Intervals[i]
	end := toSecond(o.HeldSince)
	none := o.Holding || end.IsZero()
	if !o.Ending && (none || end.Before(iv.Start)) {
		return false
	}
	if none {
		end = now
	}
	// An earlier end the controller kept (a later hold ended in the same
	// outage): the hold of this interval ended there; the later one is not
	// recorded (a BillingHoldNotRecorded Warning said so).
	earlier := toSecond(o.HoldEndedAt)
	missed := earlier.After(iv.Start) && earlier.Before(end)
	if missed {
		end = earlier
	}
	reason := v1alpha1.UsageCloseAllocationLost
	switch {
	case o.Unhealthy && end.Equal(earlier):
		reason = v1alpha1.UsageCloseCardUnhealthy
	case missed: // lost
	case o.EndReason == v1alpha1.UsageEndOrphaned:
		reason = v1alpha1.UsageCloseOrphaned
	case o.Released || o.Ending:
		reason = v1alpha1.UsageCloseReleased
	}
	r.undate(o.Undated)
	r.closeAt(end, reason, o)
	return true
}

// closeMissed closes the open interval of a hold that a later one shows
// lost, at its stored end, so the time between the two holds is not billed.
func (r *Record) closeMissed(i int, o Observation) {
	iv := &r.Intervals[i]
	start, end := toSecond(o.HeldSince), toSecond(o.HoldEndedAt)
	unusable := end.Before(iv.Start) || end.After(start)
	// With no pending close the stored end is this hold's own: only a wrong
	// clock dates it outside.
	wrong := unusable && !end.IsZero() && len(o.PendingCloses) == 0
	if unusable {
		// No usable stored end: the latest the hold can have ended; dropping
		// it all would lose held time.
		end = start
	}
	reason := v1alpha1.UsageCloseAllocationLost
	switch {
	case o.Unhealthy && end.Equal(toSecond(o.HoldEndedAt)):
		reason = v1alpha1.UsageCloseCardUnhealthy
	case o.Retaken:
		reason = v1alpha1.UsageCloseReleased
	}
	r.closeAt(end, reason, o)
	last := &r.Intervals[len(r.Intervals)-1]
	last.WrongEnd = last.WrongEnd || wrong
}

// Query selects records: those with an interval in Month (open ones
// included, and one with impossible hours held in Month, whatever its own
// times), and those that ended with their last interval and their last write
// before the start of EndedBefore. A nil field selects everything.
type Query struct {
	Month       *Month
	EndedBefore *Month
	// NotEnded selects only the records without an end reason.
	NotEnded bool
}

// matches tells whether r is selected.
func (q Query) matches(r Record) bool {
	if q.NotEnded && r.Ended() {
		return false
	}
	if q.Month != nil && !r.in(*q.Month) {
		return false
	}
	return q.EndedBefore == nil || r.Ended() && r.lastSeen().Before(q.EndedBefore.Start())
}

// in tells whether the report of m reads r.
func (r Record) in(m Month) bool {
	for i, iv := range r.Intervals {
		if iv.Start.Before(m.End()) && (iv.Open() || iv.End.After(m.Start())) || r.strayIn(i, m) {
			return true
		}
	}
	return false
}

// Store keeps the records. The controller is its only writer.
type Store interface {
	Get(ctx context.Context, uid types.UID) (Record, bool, error)
	// Put creates (Version "") or updates (optimistic lock) the record and
	// returns it with its new Version. ErrConflict on a stale Version,
	// ErrGone when a stored record (Version set) was deleted since.
	Put(ctx context.Context, r Record) (Record, error)
	List(ctx context.Context, q Query) ([]Record, error)
	// Delete removes an ended record, with UID and version preconditions.
	Delete(ctx context.Context, r Record) error
}

// ErrConflict is a write on a record that changed since it was read.
var ErrConflict = errors.New("billing record changed")

// ErrGone is a write on a record that was deleted since it was read (by a
// cluster administrator: the controller deletes only ended records). An
// error that is ErrGone is also ErrConflict, for callers that only retry.
var ErrGone = errors.New("billing record deleted")

// Apply brings the stored record of r up to date with o: Next, a write when
// it changed, and once more from a fresh read after a conflict. A second
// conflict is returned, for the caller's retry.
func Apply(ctx context.Context, s Store, r Record, o Observation) (Record, error) {
	next, changed := Next(r, o)
	if !changed {
		return r, nil
	}
	stored, err := s.Put(ctx, next)
	if !errors.Is(err, ErrConflict) {
		return stored, err
	}
	cur, found, err := s.Get(ctx, r.UID)
	if err != nil {
		return Record{}, err
	}
	if !found {
		return Record{}, fmt.Errorf("billing record %s: %w, %w", r.UID, ErrConflict, ErrGone)
	}
	if !o.priced(cur) {
		return Record{}, fmt.Errorf("billing record %s: %w: the discounts of its team were not read", r.UID, ErrConflict)
	}
	if next, changed = Next(cur, o); !changed {
		return cur, nil
	}
	return s.Put(ctx, next)
}

// byUID orders records for stable lists.
func byUID(a, b Record) int { return cmp.Compare(a.UID, b.UID) }
