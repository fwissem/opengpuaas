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
// A nil weight is not set.
type Weights struct {
	PerGBHour, PerCardHour *Weight
	From                   time.Time
}

func (w Weights) equal(o Weights) bool {
	same := func(a, b *Weight) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }
	return same(w.PerGBHour, o.PerGBHour) && same(w.PerCardHour, o.PerCardHour) && w.From.Equal(o.From)
}

// Attrs are what an interval is billed as; a change of any of them splits it.
type Attrs struct {
	Team, Organisation, Level string
	Kind                      v1alpha1.ReservationKind
	Weights                   Weights
}

func sameAttrs(a, b Attrs) bool {
	return a.Team == b.Team && a.Organisation == b.Organisation && a.Level == b.Level && a.Kind == b.Kind &&
		a.Weights.equal(b.Weights)
}

// Interval is one stretch of a record with fixed attributes.
type Interval struct {
	Attrs
	Start, End time.Time // End zero: open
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
}

// Ended tells whether the record has its end reason: nothing changes it any
// more.
func (r Record) Ended() bool { return r.EndReason != "" }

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

// Observation is the reservation as stored, seen at Now.
type Observation struct {
	Now time.Time
	// Holding is true while condition Reserved is True; HeldSince is its
	// LastTransitionTime: the start, or the end when Holding is false.
	Holding   bool
	HeldSince time.Time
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
	// or the keys cannot be read: then nothing opens or splits.
	Attrs      Attrs
	AttrsKnown bool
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
	// Unhealthy is true when HoldEndedAt is a pause of the billing for an
	// unhealthy card (status.billingPausedAt, decision 85), not the end of
	// condition Reserved: an interval closed there is labelled CardUnhealthy.
	Unhealthy bool
}

// Hold is a hold that ended, [Start, End), from status.pendingCloses.
type Hold struct {
	Start, End time.Time
	Reason     v1alpha1.UsageCloseReason
	// Weights are those in force at Start: a hold the record never opened
	// is written with them and the attributes observed when it is written.
	Weights Weights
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
	o.AttrsKnown = true // whether a hold is settled does not depend on them
	changed, _ := c.closeHold(h, sortedHolds(o.PendingCloses), o)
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
	holds := sortedHolds(o.PendingCloses)
	for _, h := range holds {
		if _, blocked := c.closeHold(h, holds, o); blocked {
			return true
		}
	}
	return false
}

// sortedHolds is hs in start order.
func sortedHolds(hs []Hold) []Hold {
	hs = slices.Clone(hs)
	slices.SortStableFunc(hs, func(a, b Hold) int { return a.Start.Compare(b.Start) })
	return hs
}

// closeHolds writes the pending holds in start order, and stops at one it
// cannot open yet (the attributes unknown), so that none is skipped.
func (r *Record) closeHolds(o Observation) bool {
	holds := sortedHolds(o.PendingCloses)
	changed := false
	for _, h := range holds {
		ch, blocked := r.closeHold(h, holds, o)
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
// opens and closes at once. h is skipped when a later hold owns the open
// interval or the record already has a later start: it is written already,
// or stale. blocked is true when h must open and the attributes are unknown.
func (r *Record) closeHold(h Hold, holds []Hold, o Observation) (changed, blocked bool) {
	start, end := toSecond(h.Start), toSecond(h.End)
	if start.IsZero() || end.Before(start) {
		return false, false // not a hold
	}
	if i := r.open(); i >= 0 {
		iv := &r.Intervals[i]
		owner := ownerStart(iv.Start, holds, o)
		switch {
		case owner.After(start):
			return false, false
		case owner.Equal(start):
			iv.End, iv.GPUSecondsAtEnd = clampTime(end, iv.Start, end), o.GPUSeconds
			if iv.CloseReason == "" {
				iv.CloseReason = h.Reason
			}
			return true, false
		}
		missed := o
		missed.HeldSince, missed.Retaken = start, false
		r.closeMissed(i, missed)
		changed = true
	}
	n := len(r.Intervals)
	if n > 0 && (!start.After(r.Intervals[n-1].Start) || start.Before(r.Intervals[n-1].End)) || n >= MaxIntervals {
		return changed, false // stale, or the record is full: not recorded
	}
	if !o.AttrsKnown {
		return changed, true
	}
	a := o.Attrs
	a.Weights = h.Weights
	a.Weights.From = toSecond(a.Weights.From)
	r.Intervals = append(r.Intervals, Interval{Attrs: a, Start: start, End: end, CloseReason: h.Reason,
		GPUSecondsAtStart: o.GPUSeconds, GPUSecondsAtEnd: o.GPUSeconds})
	return true, false
}

// ownerStart is the start of the hold an interval opened at belongs to: the
// latest start, among the pending holds and the current one, not after at.
// Zero: none, an earlier hold not in the list.
func ownerStart(at time.Time, holds []Hold, o Observation) time.Time {
	var owner time.Time
	for _, h := range holds {
		if s := toSecond(h.Start); !s.After(at) && s.After(owner) {
			owner = s
		}
	}
	if s := toSecond(o.HeldSince); o.Holding && !s.After(at) && s.After(owner) {
		owner = s
	}
	return owner
}

// Next is the record after observing o. It is pure and idempotent: Next of
// its own result with the same o changes nothing. changed is false when
// there is nothing to write. Every instant comes from the stored times of
// o, but the split of a label change, which Kubernetes does not time, is
// at o.Now. A closed interval never changes, and an ended record not at all.
// A record without an interval is never written: a reservation that never
// held a GPU has no record. A hold on a Full record is not recorded. The
// pending closes are written first, in start order (decision 86). A hold
// whose stored start is after the open interval's is a new one: the open
// interval closes at HoldEndedAt (decision 78) and the new one opens.
// Instants are taken to the second, as the record stores them.
func Next(r Record, o Observation) (next Record, changed bool) {
	if r.Ended() {
		return r, false
	}
	o.Attrs.Weights.From = toSecond(o.Attrs.Weights.From)
	o.KindSince = toSecond(o.KindSince)
	next = r
	next.Intervals = slices.Clone(r.Intervals)
	now := toSecond(o.Now)
	changed = next.closeHolds(o)
	var ch bool
	switch i := next.open(); {
	case i >= 0 && (!o.Holding || o.Ending):
		ch = next.close(i, o, now)
	case i >= 0 && toSecond(o.HeldSince).After(next.Intervals[i].Start):
		// A hold that started after the open interval: the earlier one
		// ended (allocation lost) and its close was missed.
		next.closeMissed(i, o)
		next.start(o)
		ch = true
	case i >= 0:
		ch = next.split(i, o, now)
	case o.Holding && !o.Ending:
		ch = next.start(o)
	}
	changed = changed || ch
	if o.Ending && o.EndReason != "" && next.open() < 0 {
		next.EndReason = o.EndReason
		changed = true
	}
	if len(next.Intervals) == 0 {
		return r, false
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
	if n := len(r.Intervals); n > 0 && (!at.After(r.Intervals[n-1].Start) || at.Before(r.Intervals[n-1].End)) {
		return false // a stale observation of a stretch already recorded
	}
	r.Intervals = append(r.Intervals, Interval{Attrs: o.Attrs, Start: at, GPUSecondsAtStart: o.GPUSeconds})
	return true
}

// change is one attribute that differs from the open interval's.
type change struct {
	at     time.Time
	reason v1alpha1.UsageCloseReason
	apply  func(*Attrs)
}

// split closes the open interval and opens the next at each change, in
// time order. An instant is never before the open interval's start nor
// after now; a change at the start changes the open interval in place.
func (r *Record) split(i int, o Observation, now time.Time) bool {
	cur, want := r.Intervals[i].Attrs, o.Attrs
	if !o.AttrsKnown || sameAttrs(cur, want) || r.Intervals[i].CloseReason == v1alpha1.UsageCloseSplitsExhausted {
		return false
	}
	atOrNow := func(t time.Time) time.Time {
		if t.IsZero() {
			return now
		}
		return t
	}
	var changes []change
	add := func(differs bool, at time.Time, reason v1alpha1.UsageCloseReason, apply func(*Attrs)) {
		if differs {
			changes = append(changes, change{at: at, reason: reason, apply: apply})
		}
	}
	add(cur.Team != want.Team, now, v1alpha1.UsageCloseTeamChanged, func(a *Attrs) { a.Team = want.Team })
	add(cur.Organisation != want.Organisation, now, v1alpha1.UsageCloseOrganisationChanged, func(a *Attrs) { a.Organisation = want.Organisation })
	add(cur.Level != want.Level, now, v1alpha1.UsageCloseLevelChanged, func(a *Attrs) { a.Level = want.Level })
	add(cur.Kind != want.Kind, atOrNow(o.KindSince), v1alpha1.UsageCloseKindChanged, func(a *Attrs) { a.Kind = want.Kind })
	add(!cur.Weights.equal(want.Weights), atOrNow(want.Weights.From), v1alpha1.UsageClosePriceChanged, func(a *Attrs) { a.Weights = want.Weights })
	slices.SortStableFunc(changes, func(a, b change) int { return a.at.Compare(b.at) })

	for _, c := range changes {
		last := &r.Intervals[len(r.Intervals)-1]
		at := clampTime(c.at, last.Start, now)
		if !at.After(last.Start) {
			c.apply(&last.Attrs)
			continue
		}
		if len(r.Intervals) >= MaxIntervals-1 {
			last.CloseReason = v1alpha1.UsageCloseSplitsExhausted
			return true
		}
		nextIv := Interval{Attrs: last.Attrs, Start: at, GPUSecondsAtStart: o.GPUSeconds}
		c.apply(&nextIv.Attrs)
		last.End, last.CloseReason, last.GPUSecondsAtEnd = at, c.reason, o.GPUSeconds
		r.Intervals = append(r.Intervals, nextIv)
	}
	return true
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
// end (none, or one before the start: a stale observation) it waits, unless
// the record is ending: then the interval closes at now.
func (r *Record) close(i int, o Observation, now time.Time) bool {
	iv := &r.Intervals[i]
	end := toSecond(o.HeldSince)
	if o.Holding || end.IsZero() || end.Before(iv.Start) {
		if !o.Ending {
			return false
		}
		end = clampTime(now, iv.Start, now)
	}
	// An earlier end the controller kept (a later hold ended in the same
	// outage): the hold of this interval ended there; the later one is not
	// recorded (a BillingHoldNotRecorded Warning said so).
	earlier := toSecond(o.HoldEndedAt)
	missed := earlier.After(iv.Start) && earlier.Before(end)
	if missed {
		end = earlier
	}
	if iv.CloseReason == "" {
		switch {
		case o.Unhealthy && end.Equal(earlier):
			iv.CloseReason = v1alpha1.UsageCloseCardUnhealthy
		case missed:
			iv.CloseReason = v1alpha1.UsageCloseAllocationLost
		case o.EndReason == v1alpha1.UsageEndOrphaned:
			iv.CloseReason = v1alpha1.UsageCloseOrphaned
		case o.Released || o.Ending:
			iv.CloseReason = v1alpha1.UsageCloseReleased
		default:
			iv.CloseReason = v1alpha1.UsageCloseAllocationLost
		}
	}
	iv.End, iv.GPUSecondsAtEnd = end, o.GPUSeconds
	return true
}

// closeMissed closes the open interval of a hold that a later one shows
// lost, at its stored end, so the time between the two holds is not billed.
func (r *Record) closeMissed(i int, o Observation) {
	iv := &r.Intervals[i]
	start, end := toSecond(o.HeldSince), toSecond(o.HoldEndedAt)
	if end.Before(iv.Start) || end.After(start) {
		// No usable stored end (none, from before the field, or skewed): the
		// latest the hold can have ended; dropping it all would lose held time.
		end = start
	}
	if iv.CloseReason == "" {
		switch {
		case o.Unhealthy && end.Equal(toSecond(o.HoldEndedAt)):
			iv.CloseReason = v1alpha1.UsageCloseCardUnhealthy
		case o.Retaken:
			iv.CloseReason = v1alpha1.UsageCloseReleased
		default:
			iv.CloseReason = v1alpha1.UsageCloseAllocationLost
		}
	}
	iv.End, iv.GPUSecondsAtEnd = end, o.GPUSeconds
}

// Query selects records: those with an interval in Month (open ones
// included), and those that ended with their last interval before the
// start of EndedBefore. A nil field selects everything.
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
	if q.Month != nil && !slices.ContainsFunc(r.Intervals, func(iv Interval) bool {
		return iv.Start.Before(q.Month.End()) && (iv.Open() || iv.End.After(q.Month.Start()))
	}) {
		return false
	}
	if q.EndedBefore != nil {
		n := len(r.Intervals)
		if !r.Ended() || n > 0 && !r.Intervals[n-1].End.Before(q.EndedBefore.Start()) {
			return false
		}
	}
	return true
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
	if next, changed = Next(cur, o); !changed {
		return cur, nil
	}
	return s.Put(ctx, next)
}

// byUID orders records for stable lists.
func byUID(a, b Record) int { return cmp.Compare(a.UID, b.UID) }
