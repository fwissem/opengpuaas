package billing

import (
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const day = 24 * time.Hour

// clocks is one reservation billed by a controller whose clock can be wrong.
// A time is given since t0 by the API server's clock, which is the right one;
// off is how far the controller's clock is ahead then.
type clocks struct {
	t      *testing.T
	r      Record
	claim  time.Time
	tariff *Tariff
}

func newClocks(t *testing.T, created, claim time.Duration) *clocks {
	r := newRecord()
	r.Created = t0.Add(created)
	return &clocks{t: t, r: r, claim: t0.Add(claim), tariff: NewTariff([]v1alpha1.AppliedPriceWeight{applied("1", t0.Add(-900*day))})}
}

// see is a reconcile at the time at, and its write.
func (c *clocks) see(at, off time.Duration, o Observation) {
	c.t.Helper()
	o.Now, o.Attrs, o.AttrsKnown, o.Tariff = t0.Add(at+off), redAttrs(), true, c.tariff
	if next, changed := Next(c.r, o); changed {
		c.r = next
		c.r.Version, c.r.Written = "stored", toSecond(t0.Add(at))
	}
}

// hold is a hold since start, by the controller's clock.
func (c *clocks) hold(start time.Duration) Observation {
	return Observation{Holding: true, HeldSince: t0.Add(start), ClaimCreated: c.claim}
}

// price is a new price from the time from.
func (c *clocks) price(from time.Duration) {
	c.tariff = NewTariff([]v1alpha1.AppliedPriceWeight{applied("1", t0.Add(-900*day)), applied("3", t0.Add(from))})
}

// lost is a hold that ended, its reservation still there; with end, the
// reservation is deleted too.
func (c *clocks) lost(start, end time.Duration) Observation {
	return Observation{HeldSince: t0.Add(end), HoldEndedAt: t0.Add(end), Released: true,
		PendingCloses: []Hold{{Start: t0.Add(start), End: t0.Add(end), Reason: v1alpha1.UsageCloseReleased}}}
}

func (c *clocks) deleted(end time.Duration) Observation {
	return Observation{HeldSince: t0.Add(end), HoldEndedAt: t0.Add(end), Released: true, Ending: true, EndReason: v1alpha1.UsageEndDeleted}
}

// month are the hours charged, set aside and possible at most in the month n
// months after t0's, reported at the time at.
func (c *clocks) month(n int, at time.Duration) (charged, aside, possible float64) {
	m := MonthOf(MonthOf(t0).Start().AddDate(0, n, 0))
	if !(Query{Month: &m}).matches(c.r) {
		return 0, 0, 0
	}
	for _, row := range Rows([]Record{c.r}, m, t0.Add(at)) {
		charged += float64(row.Seconds) / 3600
		if row.Impossible {
			aside += float64(row.Recorded) / 3600
			possible += float64(row.Possible) / 3600
		}
	}
	return charged, aside, possible
}

func (c *clocks) want(what string, n int, at time.Duration, charged, aside, possible float64) {
	c.t.Helper()
	ch, as, po := c.month(n, at)
	near := func(a, b float64) bool { return math.Abs(a-b) < 0.0001 }
	if !near(ch, charged) || !near(as, aside) || !near(po, possible) {
		c.t.Errorf("%s: month %+d has %.3f h charged, %.3f h set aside, %.3f h possible; want %.3f, %.3f, %.3f", what, n, ch, as, po, charged, aside, possible)
	}
}

// decHours are the hours of December from t0.
var decHours = MonthOf(t0).End().Sub(t0).Hours()

// TestGuardKeepsRightHours: hours that were held stay charged, whatever a
// clock did, and a month already billed does not change.
func TestGuardKeepsRightHours(t *testing.T) {
	for _, off := range []time.Duration{90 * time.Second, 4 * time.Minute, -90 * time.Second, -4 * time.Minute} {
		c := newClocks(t, 0, 0)
		c.see(0, off, c.hold(off))
		c.see(20*day, off, c.lost(off, 20*day+off))
		c.see(20*day, off, c.deleted(20*day+off))
		c.want("20 days, the clock off by "+off.String(), 0, 21*day, 480, 0, 0)
		if len(c.r.Overruns) != 0 {
			t.Errorf("the clock off by %s: overruns %+v", off, c.r.Overruns)
		}
	}

	// Restored between its close and its end: when it closed is not known.
	restored := newClocks(t, 0, 0)
	restored.see(0, 0, restored.hold(0))
	restored.see(day, 0, restored.lost(0, day))
	restored.r.Written = time.Time{}
	restored.see(2*day, 0, restored.deleted(day))
	restored.want("restored, then deleted", 0, 3*day, 24, 0, 0)
	if len(restored.r.Overruns) != 0 {
		t.Errorf("restored: overruns %+v", restored.r.Overruns)
	}

	// The clock 30 days ahead for one price change on the 13th.
	c := newClocks(t, 0, 0)
	c.see(0, 0, c.hold(0))
	c.price(40 * day)
	c.see(10*day, 30*day, c.hold(0))
	c.want("still running, before the wrong time", 0, 15*day, 360, 0, 0)
	c.want("still running, December's report in January", 0, 31*day, decHours, 0, 0)
	c.want("still running, January so far", 1, 31*day, 31*24-decHours, 0, 0)
	running := *c
	c.want("still running, past the wrong time", 0, 41*day, decHours, 0, 0)
	c.see(32*day, 0, c.lost(0, 32*day))
	c.see(32*day, 0, c.deleted(32*day))
	c.want("released on 4 January, December stays", 0, 33*day, decHours, 0, 0)
	c.want("released on 4 January, January is wrong", 1, 33*day, 0, 40*24-decHours, 32*24-decHours)
	c = &running
	c.see(50*day, 0, c.lost(0, 50*day))
	c.see(50*day, 0, c.deleted(50*day))
	c.want("released past the wrong time", 0, 51*day, decHours, 0, 0)
	c.want("released past the wrong time", 1, 51*day, 50*24-decHours, 0, 0)

	// Lost and held again: the first hold's overrun leaves the second alone.
	c = newClocks(t, 0, 0)
	c.see(0, 0, c.hold(0))
	c.see(day, 2*time.Hour, c.lost(0, day+2*time.Hour))
	c.claim = t0.Add(2 * day)
	c.see(2*day, 0, c.hold(2*day))
	c.want("a second hold, running", 0, 3*day, 24, 26, 24)
	c.see(3*day, 0, c.lost(2*day, 3*day))
	c.want("a second hold, ended", 0, 4*day, 24, 26, 24)
}

// TestGuardSetsAsideWrongHours: hours that were not held are not charged,
// and no later write, restore or date hides them.
func TestGuardSetsAsideWrongHours(t *testing.T) {
	ahead := func(end time.Duration) *clocks {
		c := newClocks(t, 0, 0)
		c.see(0, 0, c.hold(0))
		c.price(time.Hour + 30*day)
		c.see(time.Hour, 30*day, c.hold(0))
		c.see(3*time.Hour, 0, c.lost(0, 3*time.Hour))
		c.see(end, 0, c.deleted(3*time.Hour))
		return c
	}
	ahead(3*time.Hour).want("3 hours billed as 721", 0, 4*time.Hour, 0, decHours, 3)
	c := ahead(60 * day)
	c.want("the same, its reservation deleted after 60 days", 0, 61*day, 0, decHours, 3)
	c.want("the same, January", 1, 61*day, 0, 721-decHours, 0)
	c.r.Cards = 2
	dec := Figures([]Record{c.r}, MonthOf(t0), t0.Add(61*day), nil)
	if len(dec) != 1 || dec[0].CardSeconds.Sign() != 0 || dec[0].NotChargedCardSeconds.Int64() != int64(2*3600*decHours) {
		t.Errorf("two cards: %+v, want their hours set aside", dec)
	}
	c.r.Written = time.Time{}
	c.want("the same, restored from a backup", 0, 61*day, 0, decHours, 3)

	c = newClocks(t, -3*day, 0) // from here inside December: it waited for a GPU
	c.see(0, -2*day, c.hold(-2*day))
	c.see(3*time.Hour, 0, c.lost(-2*day, 3*time.Hour))
	c.want("waited, then the clock behind at the start", 0, 4*time.Hour, 0, 51, 3)
	c = newClocks(t, -3*day, 0)
	c.see(0, -2*day, c.hold(-2*day))
	c.price(-day)
	c.see(time.Hour, 0, c.hold(-2*day))
	c.see(3*time.Hour, 0, c.lost(-2*day, 3*time.Hour))
	c.want("the same, split by a price before the claim", 0, 4*time.Hour, 0, 51, 6)

	for _, split := range []func(*Attrs){func(a *Attrs) { a.Team = "blue" }, func(a *Attrs) { a.Level = "low" }} {
		c = newClocks(t, 0, 0)
		c.see(0, 0, c.hold(0))
		o := c.hold(0)
		o.Now, o.Attrs, o.AttrsKnown, o.Tariff = t0.Add(5*day), redAttrs(), true, c.tariff
		split(&o.Attrs)
		c.r, _ = Next(c.r, o)
		c.r.Version, c.r.Written = "stored", t0.Add(time.Hour)
		c.see(3*time.Hour, 0, c.lost(0, 3*time.Hour))
		c.want("a new team or level with the clock 5 days ahead", 0, 4*time.Hour, 0, 120, 3)
	}
}

// TestGuardHoldOverWhileTheNextRuns: a hold that ended is judged by the write
// that shows it closed, also when the same write opens the next hold, whose
// own hours stay charged. No later write hides it.
func TestGuardHoldOverWhileTheNextRuns(t *testing.T) {
	const h = time.Hour
	// both is one write: the ended holds, and the next one open.
	both := func(c *clocks, claim, start time.Duration, ended ...Hold) Observation {
		c.claim = t0.Add(claim)
		o := c.hold(start)
		o.PendingCloses, o.HoldEndedAt = ended, ended[len(ended)-1].End
		return o
	}
	hold := func(start, end time.Duration, reason v1alpha1.UsageCloseReason) Hold {
		return Hold{Start: t0.Add(start), End: t0.Add(end), Reason: reason}
	}

	// Held one hour, dated three by a clock 2 hours ahead; written after 70
	// minutes with the next hold, which ends when the clock is right again.
	for _, reason := range []v1alpha1.UsageCloseReason{v1alpha1.UsageCloseReleased, v1alpha1.UsageCloseAllocationLost, v1alpha1.UsageCloseCardUnhealthy,
		v1alpha1.UsageCloseSplitsExhausted} {
		c := newClocks(t, 0, 0)
		c.see(0, 0, c.hold(0))
		if reason == v1alpha1.UsageCloseSplitsExhausted { // the open interval has it, and keeps it when it closes
			c.r.Intervals[0].CloseReason = reason
		}
		c.see(70*time.Minute, 2*h, both(c, 70*time.Minute, 3*h+10*time.Minute, hold(0, 3*h, reason)))
		if len(c.r.Intervals) != 2 || !c.r.Intervals[1].Open() {
			t.Fatalf("%s: intervals %+v, want the close and the next hold in one write", reason, c.r.Intervals)
		}
		c.want(string(reason)+", the next hold just open", 0, 2*h, 0, 3, 7./6)
		c.want(string(reason)+", the next hold running", 0, 5*h, 5-19./6, 3, 7./6)
		c.see(6*h, 0, c.lost(3*h+10*time.Minute, 6*h))
		c.want(string(reason)+", the next hold ended", 0, 7*h, 6-19./6, 3, 7./6)
		c.see(20*day, 0, c.deleted(6*h))
		c.want(string(reason)+", the reservation deleted later", 0, 21*day, 6-19./6, 3, 7./6)
		c.r.Written = time.Time{}
		c.want(string(reason)+", restored from a backup", 0, 21*day, 6-19./6, 3, 7./6)
	}

	// The next hold ends and the record too in one write.
	c := newClocks(t, 0, 0)
	c.see(0, 0, c.hold(0))
	c.see(70*time.Minute, 2*h, both(c, 70*time.Minute, 3*h+10*time.Minute, hold(0, 3*h, v1alpha1.UsageCloseReleased)))
	c.see(6*h, 0, c.deleted(6*h))
	c.want("ended in one write", 0, 7*h, 6-19./6, 3, 7./6)

	// Two holds closed in the write that opens the third, the first split by a
	// price: 0 to 2 can have been held, 2 to 11 and 12 to 13 cannot.
	c = newClocks(t, 0, 0)
	c.see(0, 0, c.hold(0))
	c.price(2 * h)
	c.see(4*h, 10*h, both(c, 4*h, 14*h, hold(0, 11*h, v1alpha1.UsageCloseAllocationLost), hold(12*h, 13*h, v1alpha1.UsageCloseAllocationLost)))
	if n := len(c.r.Intervals); n != 4 {
		t.Fatalf("%d intervals, want 4: %+v", n, c.r.Intervals)
	}
	c.want("two holds and a price, the third running", 0, 15*h, 2+1, 9+1, 2)
	c.see(20*h, 0, c.lost(14*h, 20*h))
	c.see(30*h, 0, c.deleted(20*h))
	c.want("two holds and a price", 0, 31*h, 2+6, 9+1, 2)

	// Two losses in an outage, the last first in the list: both dated 2 hours
	// late, both judged, and the same look again writes nothing.
	c = newClocks(t, 0, 0)
	c.r.Cards = 2
	c.see(0, 0, c.hold(0))
	two := both(c, 80*time.Minute, 3*h+25*time.Minute, hold(3*h+10*time.Minute, 3*h+20*time.Minute, v1alpha1.UsageCloseAllocationLost),
		hold(0, 3*h, v1alpha1.UsageCloseAllocationLost))
	c.see(85*time.Minute, 2*h, two)
	stored := clone(c.r)
	c.see(86*time.Minute, 2*h, two)
	if len(c.r.Intervals) != 3 || !reflect.DeepEqual(c.r, stored) {
		t.Fatalf("two losses: %+v, then %+v", stored, c.r)
	}
	c.see(9*h, 0, c.lost(3*h+25*time.Minute, 9*h))
	c.see(20*h, 0, c.deleted(9*h))
	c.want("two losses in an outage", 0, 21*h, 9-41./12, 3+1./6, 17./12)
	for _, row := range Rows([]Record{c.r}, MonthOf(t0), t0.Add(day))[:2] {
		if !row.Impossible || row.Seconds != 0 || row.Cost.Sign() != 0 || row.UsedGPUSeconds != nil {
			t.Errorf("two losses, charged: %+v", row)
		}
	}
	if l := Figures([]Record{c.r}, MonthOf(t0), t0.Add(day), nil); len(l) != 1 || l[0].NotCharged != 2 ||
		l[0].CardSeconds.Int64() != 2*(9*3600-205*60) || l[0].NotChargedCardSeconds.Int64() != 2*190*60 {
		t.Errorf("two losses, figures %+v", l)
	}

	// A new team or level while held, dated in the future, then a loss and the
	// next hold in one write: both parts of the hold are judged.
	for _, split := range []func(*Attrs){func(a *Attrs) { a.Team = "blue" }, func(a *Attrs) { a.Level = "low" }} {
		c = newClocks(t, 0, 0)
		c.see(0, 0, c.hold(0))
		o := c.hold(0)
		o.Now, o.Attrs, o.AttrsKnown, o.Tariff = t0.Add(7*h), redAttrs(), true, c.tariff
		split(&o.Attrs)
		c.r, _ = Next(c.r, o)
		c.r.Written = t0.Add(h)
		c.want("split, still held", 0, 90*time.Minute, 1.5, 0, 0)
		c.see(2*h, 6*h, both(c, 2*h, 9*h, hold(0, 8*h, v1alpha1.UsageCloseAllocationLost)))
		c.see(20*h, 0, c.lost(9*h, 20*h))
		c.see(30*h, 0, c.deleted(20*h))
		c.want("split, lost and held again", 0, 31*h, 11, 8, 2)
	}

	// The split itself is in the future of the write: the pieces before the
	// close of the same hold are over with it.
	c = newClocks(t, 0, 0)
	c.see(0, 0, c.hold(0))
	c.price(8 * h)
	c.see(4*h, 10*h, both(c, 4*h, 14*h, hold(0, 11*h, v1alpha1.UsageCloseAllocationLost)))
	c.see(20*h, 0, c.lost(14*h, 20*h))
	c.want("a split too late in a hold that is over", 0, 31*h, 6, 11, 4)

	// Across a month's edge: held until an hour before it.
	end := time.Duration(decHours * float64(h))
	c = newClocks(t, 0, 0)
	c.see(0, 0, c.hold(0))
	c.see(end-h, 5*h, both(c, end-h, end+4*h, hold(0, end+3*h, v1alpha1.UsageCloseReleased)))
	c.see(end+10*h, 0, c.lost(end+4*h, end+10*h))
	c.see(end+20*h, 0, c.deleted(end+10*h))
	c.want("across the month, December", 0, end+21*h, 0, decHours, decHours-1)
	c.want("across the month, January", 1, end+21*h, 6, 3, 0)
}

// TestGuardKeepsRightHoldsBeforeTheNext: the same writes with right dates, or
// a small difference, set nothing aside; nor does a split of the hold that
// goes on, after a hold that ended.
func TestGuardKeepsRightHoldsBeforeTheNext(t *testing.T) {
	const h = time.Hour
	next := func(c *clocks, claim, start, prevStart, prevEnd time.Duration) Observation {
		c.claim = t0.Add(claim)
		o := c.hold(start)
		o.HoldEndedAt = t0.Add(prevEnd)
		o.PendingCloses = []Hold{{Start: t0.Add(prevStart), End: t0.Add(prevEnd), Reason: v1alpha1.UsageCloseReleased}}
		return o
	}
	for _, off := range []time.Duration{0, 90 * time.Second, 4 * time.Minute, -4 * time.Minute} {
		c := newClocks(t, 0, 0)
		c.see(0, off, c.hold(off))
		c.see(10*h, off, next(c, 10*h, 10*h+off+time.Second, off, 10*h+off))
		c.see(20*h, off, c.lost(10*h+off+time.Second, 20*h+off))
		c.see(20*h, off, c.deleted(20*h+off))
		c.want("off by "+off.String(), 0, 30*h, 20-1./3600, 0, 0)
		if len(c.r.Overruns) != 0 {
			t.Errorf("off by %s: overruns %+v", off, c.r.Overruns)
		}
	}

	// Two short holds in an outage, the clock right: the gaps are not billed.
	c := newClocks(t, 0, 0)
	c.see(0, 0, c.hold(0))
	o := next(c, 9*h, 9*h, 6*h, 7*h)
	o.PendingCloses = append(o.PendingCloses, Hold{Start: t0, End: t0.Add(5 * h), Reason: v1alpha1.UsageCloseAllocationLost})
	c.see(day, 0, o)
	c.want("two holds in an outage, the next running", 0, day, 5+1+15, 0, 0)
	c.see(30*h, 0, c.lost(9*h, 30*h))
	c.see(30*h, 0, c.deleted(30*h))
	c.want("two holds in an outage", 0, 40*h, 5+1+21, 0, 0)

	// After an outage of the store the write comes days late.
	c = newClocks(t, 0, 0)
	c.see(0, 0, c.hold(0))
	c.see(5*day, 0, next(c, 11*h, 11*h, 0, 10*h))
	c.want("after an outage, running", 0, 5*day, 10+109, 0, 0)
	c.see(6*day, 0, c.lost(11*h, 6*day))
	c.see(6*day, 0, c.deleted(6*day))
	c.want("after an outage, ended", 0, 7*day, 10+133, 0, 0)

	// The second hold is split in the future by a clock 5 days ahead, and it
	// really runs past that time.
	c = newClocks(t, 0, 0)
	c.see(0, 0, c.hold(0))
	c.see(11*h, 0, next(c, 11*h, 11*h, 0, 10*h))
	c.price(6 * day)
	c.see(day, 5*day, c.hold(11*h))
	c.want("split in the future, running", 0, 2*day, 10+37, 0, 0)
	c.r.Intervals[2].CloseReason = v1alpha1.UsageCloseSplitsExhausted // still open: it records no more splits
	c.want("split in the future, the record full of splits", 0, 2*day, 10+37, 0, 0)
	c.see(8*day, 0, c.lost(11*h, 8*day))
	c.see(9*day, 0, c.deleted(8*day))
	c.want("split in the future, it ran that long", 0, 10*day, 10+181, 0, 0)
}

// TestGuardEndBeforeStart: a hold whose stored end is before its start (the
// clock changed in between) ends at once, not when the reservation is deleted
// days later; its hours are missing from the bill and the record says so, in
// each month it can have held.
func TestGuardEndBeforeStart(t *testing.T) {
	const h = time.Hour
	marked := func(c *clocks, what string, want bool) {
		t.Helper()
		if got := c.r.Intervals[len(c.r.Intervals)-1].WrongEnd; got != want || c.r.Impossible() != want {
			t.Errorf("%s: wrong end %v, wrong dates %v, want %v", what, got, c.r.Impossible(), want)
		}
	}

	c := newClocks(t, 0, 0) // held 50 hours, the clock 107 hours behind at the end
	c.see(0, 0, c.hold(0))
	c.see(50*h, -107*h, c.lost(0, -57*h))
	c.want("lost with the clock behind", 0, 60*h, 0, 0, 50)
	c.see(185*h, 0, c.deleted(-57*h))
	c.want("lost with the clock behind, deleted later", 0, 200*h, 0, 0, 50)
	marked(c, "lost with the clock behind", true)
	c.r.Written = time.Time{}
	c.want("the same, restored", 0, 200*h, 0, 0, 50)

	c = newClocks(t, 0, 0) // held 98 hours, the clock 175 hours ahead at the start
	c.see(0, 175*h, c.hold(175*h))
	c.see(98*h, 0, c.lost(175*h, 98*h))
	c.see(320*h, 0, c.deleted(98*h))
	c.want("given with the clock ahead", 0, 330*h, 0, 0, 98)

	c = newClocks(t, 0, 0) // December is billed, then the end is dated before it all
	c.see(0, 0, c.hold(0))
	c.want("December before", 0, 31*day, decHours, 0, 0)
	o := c.lost(0, -day)
	o.Ending, o.EndReason = true, v1alpha1.UsageEndDeleted
	c.see(35*day, -36*day, o)
	c.want("deleted with the clock behind, December", 0, 36*day, 0, 0, decHours)
	c.want("deleted with the clock behind, January", 1, 36*day, 0, 0, 35*24-decHours)
	marked(c, "deleted with the clock behind", true)
	c.r.Written = time.Time{} // restored: closed in its last write, so nothing says until when
	for n, want := range []int{1, 0} {
		m := MonthOf(MonthOf(t0).Start().AddDate(0, n, 0))
		if rows := Rows([]Record{c.r}, m, t0.Add(36*day)); len(rows) != want || want == 1 && (!rows[0].WrongEnd || rows[0].NotChecked) {
			t.Errorf("restored, %s: rows %+v, want %d with a wrong end", m, rows, want)
		}
	}

	c = newClocks(t, 0, 0) // no pending close (the list was full)
	c.see(0, 0, c.hold(0))
	c.see(185*h, 0, c.deleted(-57*h))
	c.want("no pending close", 0, 200*h, 0, 0, 185)
	c = newClocks(t, 0, 0)
	c.see(0, 0, c.hold(0))
	c.see(30*h, 0, Observation{HeldSince: t0.Add(-57 * h), Released: true})
	c.want("not deleted: maybe an old look at the reservation", 0, 30*h, 30, 0, 0)

	c = newClocks(t, 0, 0) // split at 20 hours, held 50, the end dated 10
	c.see(0, 0, c.hold(0))
	c.price(20 * h)
	c.see(20*h, 0, c.hold(0))
	c.see(50*h, -40*h, c.lost(0, 10*h))
	c.see(80*h, 0, c.deleted(10*h))
	c.want("the end before the last split", 0, 90*h, 20, 0, 30)

	c = newClocks(t, 0, 0) // a hold given and lost while the store was down
	c.see(0, 0, c.hold(0))
	c.see(10*h, 0, c.lost(0, 10*h))
	c.see(40*h, 0, c.lost(12*h, 11*h))
	c.see(80*h, 0, c.deleted(11*h))
	c.want("never open in the record", 0, 90*h, 10, 0, 30)

	c = newClocks(t, 0, 0) // right dates: held less than a second
	c.see(0, 0, c.hold(0))
	c.see(0, 0, c.lost(0, 0))
	c.see(h, 0, c.deleted(0))
	c.want("less than a second", 0, 2*h, 0, 0, 0)
	marked(c, "less than a second", false)
}

// TestGuardKnowsHoldsWithoutTheirDates: which hold is meant comes from its
// start and its claim, when a clock that changed swapped the dates of two.
func TestGuardKnowsHoldsWithoutTheirDates(t *testing.T) {
	const h = time.Hour
	at := t0.Add
	look := func(o Observation) Observation {
		o.Now, o.Attrs, o.AttrsKnown, o.Tariff = at(20*h), redAttrs(), true, &Tariff{}
		return o
	}
	ended := func(claim, start, end time.Duration) Hold {
		return Hold{Start: at(start), End: at(end), Reason: v1alpha1.UsageCloseAllocationLost, ClaimCreated: at(claim)}
	}
	open := func(claim, start time.Duration) Record {
		r, _ := next(t, newRecord(), look(Observation{Holding: true, HeldSince: at(start), ClaimCreated: at(claim)}))
		return r
	}
	spans := func(what string, r Record, want ...time.Duration) {
		t.Helper()
		var got []time.Duration
		for _, iv := range r.Intervals {
			got = append(got, iv.Start.Sub(t0))
			if !iv.Open() {
				got = append(got, iv.End.Sub(t0))
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}

	// The first of two holds never recorded was dated 3 hours ahead: it
	// starts and ends within the second.
	r, _ := next(t, newRecord(), look(Observation{HeldSince: at(6 * h), PendingCloses: []Hold{ended(2*h, 90*time.Minute+h, 6*h), ended(0, 3*h, 5*h)}}))
	spans("by claim", r, 3*h, 5*h, 150*time.Minute, 6*h)
	// Two stretches of one claim, the open one dated after the next.
	r, _ = next(t, open(0, 3*h), look(Observation{HeldSince: at(6 * h), PendingCloses: []Hold{ended(0, h, 2*h), ended(0, 3*h, 5*h)}}))
	spans("the open one first", r, 3*h, 5*h, h, 2*h)
	// An ended stretch the record missed does not close the one going on.
	r, changed := next(t, open(0, 3*h), look(Observation{Holding: true, HeldSince: at(3 * h), ClaimCreated: t0, PendingCloses: []Hold{ended(0, h, 2*h)}}))
	if spans("the hold goes on", r, 3*h); changed {
		t.Error("the hold goes on: written")
	}
	// A hold of a newer claim is a new one, though dated before; the end of the
	// last one lies after its start, so that one's hours are missing.
	r, _ = next(t, r, look(Observation{Holding: true, HeldSince: at(h), ClaimCreated: at(5 * h), HoldEndedAt: at(4 * h)}))
	if spans("the next hold, dated before", r, 3*h, 3*h, h); !r.Intervals[0].WrongEnd {
		t.Error("the next hold, dated before: the missing hours are not marked")
	}
}

// TestGuardMissedClose: an end that was never listed is wrong when it is
// stored and lies outside the hold; none stored, or one of a listed later
// hold, says nothing against the hours.
func TestGuardMissedClose(t *testing.T) {
	const h = time.Hour
	for _, tc := range []struct {
		name  string
		ended time.Duration // 0: none stored
		later []Hold
		wrong bool
	}{
		{"none stored", 0, nil, false},
		{"stored right", 2 * h, nil, false},
		{"before the start", -h, nil, true},
		{"after the next start", 9 * h, nil, true},
		{"of a listed later hold", 6 * h, []Hold{{Start: t0.Add(5 * h), End: t0.Add(6 * h), Reason: v1alpha1.UsageCloseReleased}}, false},
	} {
		o := Observation{Now: t0.Add(8 * h), Holding: tc.later == nil, HeldSince: t0.Add(5 * h), PendingCloses: tc.later, Attrs: redAttrs(), AttrsKnown: true}
		if tc.later != nil {
			o.HeldSince = t0.Add(6 * h)
		}
		if tc.ended != 0 {
			o.HoldEndedAt = t0.Add(tc.ended)
		}
		r, _ := next(t, opened(t), o)
		if len(r.Intervals) != 2 || r.Intervals[0].Open() || r.Intervals[0].WrongEnd != tc.wrong {
			t.Errorf("%s: %+v, want the first closed, wrong end %v", tc.name, r.Intervals, tc.wrong)
		}
		if row := Rows([]Record{r}, MonthOf(t0), t0.Add(8*h))[0]; (row.Seconds == 0) != tc.wrong || row.Impossible != tc.wrong {
			t.Errorf("%s: %+v, want charged %v", tc.name, row, !tc.wrong)
		}
	}
}

// TestGuardPossibleAfterAWrongEnd: the hours possible of a stretch begin when
// the one before was over, not at the later end it says.
func TestGuardPossibleAfterAWrongEnd(t *testing.T) {
	const h = time.Hour
	r := newRecord()
	r.Created, r.Written, r.EndReason = t0, t0.Add(5*h), v1alpha1.UsageEndDeleted
	r.Overruns = []Overrun{{Start: t0, PossibleEnd: t0.Add(h)}}
	r.Intervals = []Interval{{Attrs: redAttrs(), Start: t0, End: t0.Add(10 * h), CloseReason: v1alpha1.UsageCloseCardUnhealthy},
		{Attrs: redAttrs(), Start: t0.Add(12 * h), End: t0.Add(20 * h), CloseReason: v1alpha1.UsageCloseReleased}}
	rows := Rows([]Record{r}, MonthOf(t0), t0.Add(day))
	if len(rows) != 2 || rows[0].Possible != 3600 || rows[1].Possible != 4*3600 {
		t.Errorf("possible %d s and %d s, want 1 and 4 hours", rows[0].Possible, rows[len(rows)-1].Possible)
	}
}

// TestGuardMargin: 5 minutes and nothing more, at both ends, to the second.
func TestGuardMargin(t *testing.T) {
	for _, tc := range []struct {
		start, end time.Duration
		aside      bool
	}{
		{0, 3*time.Hour + 5*time.Minute, false},
		{0, 3*time.Hour + 5*time.Minute + time.Second, true},
		{-5 * time.Minute, 3 * time.Hour, false},
		{-5*time.Minute - time.Second, 3 * time.Hour, true},
	} {
		c := newClocks(t, -day, 0)
		c.see(0, tc.start, c.hold(tc.start))
		c.see(3*time.Hour, tc.end-3*time.Hour, c.lost(tc.start, tc.end))
		for _, what := range []string{"closed", "deleted later"} {
			if got := c.r.Impossible(); got != tc.aside || len(c.r.Overruns) > 0 && !tc.aside {
				t.Errorf("%s to %s, %s: set aside %v, want %v (%+v)", tc.start, tc.end, what, got, tc.aside, c.r.Overruns)
			}
			c.see(9*time.Hour, 0, c.deleted(tc.end))
		}
	}
}

// TestGuardShowsAndKeepsFarRecords: 3 hours recorded two years away are in
// the report of the month they were held in, and the retention keeps them.
func TestGuardShowsAndKeepsFarRecords(t *testing.T) {
	for _, off := range []time.Duration{730 * day, -730 * day} {
		c := newClocks(t, 0, 0)
		c.see(0, off, c.hold(off))
		c.see(3*time.Hour, off, c.lost(off, 3*time.Hour+off))
		c.see(3*time.Hour, off, c.deleted(3*time.Hour+off))
		c.want("off by "+off.String(), 0, day, 0, 3, 3)
		c.want("off by "+off.String()+", the month after", 1, 31*day, 0, 0, 0)

		store, ledger := &Memory{}, &Ledger{}
		if _, err := store.Put(t.Context(), func() Record { r := c.r; r.Version = ""; return r }()); err != nil {
			t.Fatal(err)
		}
		if err := ledger.Rebuild(t.Context(), store, t0); err != nil {
			t.Fatal(err)
		}
		if n := ledger.Prune(MonthOf(t0).Prev().Start()); n != 0 || len(ledger.Totals(t0, nil)[MonthOf(t0)]) != 1 {
			t.Errorf("off by %s: pruned %d, or not in the metrics", off, n)
		}
		cut := MonthOf(t0)
		if old, err := store.List(t.Context(), Query{EndedBefore: &cut}); err != nil || len(old) != 0 {
			t.Errorf("off by %s: the retention of this month deletes %d records (err %v)", off, len(old), err)
		}
	}
}

// TestGuardNotChecked: an ended record without the API server's time is
// charged and says that nothing checked it; one still open does not.
func TestGuardNotChecked(t *testing.T) {
	r := closedRecord("u", "ns-a", 20*gi, 0, redAttrs(), t0, t0.Add(time.Hour))
	m := MonthOf(t0)
	if rows := Rows([]Record{r}, m, t0.Add(day)); rows[0].NotChecked {
		t.Error("a record that has not ended says not checked")
	}
	r.EndReason = v1alpha1.UsageEndDeleted
	if rows := Rows([]Record{r}, m, t0.Add(day)); !rows[0].NotChecked || rows[0].Impossible || rows[0].Seconds != 3600 {
		t.Errorf("row %+v, want charged and not checked", rows[0])
	}
	r.Written = t0.Add(time.Hour)
	if rows := Rows([]Record{r}, m, t0.Add(day)); rows[0].NotChecked {
		t.Error("a checked record says not checked")
	}
}

// TestCRStoreLabelsFollowTheAPIServer: the month labels of a record cover
// the month of its stored write, so that a wrong clock hides it from no
// report.
func TestCRStoreLabelsFollowTheAPIServer(t *testing.T) {
	for _, tc := range []struct {
		off        time.Duration
		start, end string
	}{{0, "2026-12", "2026-12"}, {730 * day, "2026-12", "2028-12"}, {-730 * day, "2024-12", "2026-12"}} {
		c := newClocks(t, 0, 0)
		c.see(0, tc.off, c.hold(tc.off))
		c.see(3*time.Hour, tc.off, c.lost(tc.off, 3*time.Hour+tc.off))
		c.see(3*time.Hour, tc.off, c.deleted(3*time.Hour+tc.off))
		if got := (&CRStore{}).toObject(c.r).Labels; got[LabelStartMonth] != tc.start || got[LabelEndMonth] != tc.end {
			t.Errorf("off by %s: labels %v, want %s and %s", tc.off, got, tc.start, tc.end)
		}
	}
	// Held in November and dated December, then a hold in December: the last
	// write is of December, the kept finding or the claim says November.
	nov, dec := t0.AddDate(0, 0, -6), t0.AddDate(0, 0, 21)
	for what, r := range map[string]Record{
		"finding": {Overruns: []Overrun{{Start: dec, PossibleEnd: nov}}, Intervals: []Interval{{Start: dec, End: dec.Add(time.Hour)}}},
		"claim":   {Intervals: []Interval{{Start: dec, End: dec.Add(time.Hour), ClaimCreated: nov}}},
	} {
		r.Written, r.EndReason = t0, v1alpha1.UsageEndDeleted
		if got := (&CRStore{}).toObject(r).Labels; got[LabelStartMonth] != "2026-11" || got[LabelEndMonth] != "2026-12" {
			t.Errorf("%s: labels %v, want November to December", what, got)
		}
	}
	if ms := pastMonths(MonthOf(t0)); len(ms) != MaxRetentionMonths || ms[0] != "2026-11" || slices.Contains(ms, "2026-12") {
		t.Errorf("months before December: %v", ms)
	}
}

// TestGuardUndatedInAllItsParts: a hold whose dates nobody vouches for charges
// nothing and is flagged, also in the parts that a new price makes of it when
// it closes, and also when it has no length. Parts closed while it was seen to
// go on stay as they were, and so do other holds.
func TestGuardUndatedInAllItsParts(t *testing.T) {
	const h = time.Hour
	pending := func(c *clocks, start, end time.Duration) Observation {
		o := c.lost(start, end)
		o.PendingCloses[0].Undated, o.PendingCloses[0].ClaimCreated = true, c.claim
		return o
	}
	for name, tc := range map[string]struct {
		run     func(c *clocks)
		charged float64
		rows    int
	}{
		"an open hold": {func(c *clocks) {
			c.see(0, 0, c.hold(0))
			c.price(2 * h)
			c.see(9*h, 0, pending(c, 0, 5*h))
		}, 0, 2},
		"a hold written late": {func(c *clocks) {
			c.price(2 * h)
			c.see(9*h, 0, pending(c, 0, 5*h))
		}, 0, 2},
		"no length": {func(c *clocks) { c.see(9*h, 0, pending(c, 0, 0)) }, 0, 1},
		"at the deletion": {func(c *clocks) {
			c.see(0, 0, c.hold(0))
			c.price(2 * h)
			o := c.deleted(5 * h)
			o.Undated = true
			c.see(9*h, 0, o)
		}, 0, 2},
		"split while it goes on": {func(c *clocks) {
			o := c.hold(0)
			o.Undated = true
			c.see(0, 0, o)
			c.price(2 * h)
			c.see(2*h, 0, o)
			c.see(9*h, 0, pending(c, 0, 5*h))
		}, 0, 2},
		"a part closed before": {func(c *clocks) {
			c.see(0, 0, c.hold(0))
			c.price(2 * h)
			c.see(2*h, 0, c.hold(0))
			c.see(9*h, 0, pending(c, 0, 5*h))
		}, 2, 1},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClocks(t, 0, 0)
			tc.run(c)
			flagged := 0
			for _, row := range Rows([]Record{c.r}, MonthOf(t0), t0.Add(day)) {
				if row.Impossible {
					flagged++
				}
				if row.Impossible && (row.Seconds != 0 || row.Cost != nil && row.Cost.Sign() != 0 || row.UsedGPUSeconds != nil) {
					t.Errorf("a row set aside counts: %+v", row)
				}
				if name == "no length" && row.Possible != int64(9*h/time.Second) {
					t.Errorf("%d s possible, want until the write", row.Possible)
				}
			}
			if charged, _, _ := c.month(0, day); charged != tc.charged || flagged != tc.rows || !c.r.Impossible() {
				t.Errorf("%.2f h charged, %d rows flagged, want %.0f and %d: %+v", charged, flagged, tc.charged, tc.rows, c.r.Intervals)
			}
		})
	}
}

// TestSplitBetweenTwoClocks: when the clocks differ by 3 hours, a change of
// the owner ends the old one's hours by the earlier clock and starts the new
// one's by the later. The hold stays one: only its last part ends it.
func TestSplitBetweenTwoClocks(t *testing.T) {
	const h = time.Hour
	type part struct {
		team       string
		start, end time.Duration
		wrong      bool
	}
	// see is a look at a hold since 0 by team, at now by the clock behind.
	see := func(c *clocks, team string, now, gap time.Duration, o Observation) {
		c.t.Helper()
		if len(o.PendingCloses) == 0 {
			o = c.hold(0)
		}
		o.Now, o.NowLatest, o.Attrs, o.AttrsKnown, o.Tariff = t0.Add(now), t0.Add(now+gap), redAttrs(), true, c.tariff
		o.Attrs.Team = team
		next, changed := Next(c.r, o)
		if !changed {
			return
		}
		if again, twice := Next(next, o); twice {
			c.t.Errorf("Next of its own result changes it: %+v", again.Intervals)
		}
		s := &CRStore{Namespace: "x"}
		stored, err := toRecord(s.toObject(next))
		if err != nil || !reflect.DeepEqual(stored.Intervals, next.Intervals) {
			c.t.Errorf("not the same when stored (err %v): %+v, want %+v", err, stored.Intervals, next.Intervals)
		}
		c.r = next
		c.r.Version, c.r.Written = "stored", toSecond(t0.Add(now+gap))
	}
	for name, tc := range map[string]struct {
		run  func(c *clocks)
		want []part
	}{
		"one move": {func(c *clocks) {
			see(c, "blue", 1*h, 3*h, Observation{})
			see(c, "blue", 12*h, 0, c.lost(0, 12*h))
		}, []part{{"red", 0, 1 * h, false}, {"blue", 4 * h, 12 * h, false}}},
		"clocks that agree": {func(c *clocks) {
			see(c, "blue", 4*h, 0, Observation{})
			see(c, "blue", 12*h, 0, c.lost(0, 12*h))
		}, []part{{"red", 0, 4 * h, false}, {"blue", 4 * h, 12 * h, false}}},
		"two moves": {func(c *clocks) {
			see(c, "blue", 1*h, 3*h, Observation{})
			see(c, "green", 2*h, 3*h, Observation{})
			see(c, "green", 12*h, 0, c.lost(0, 12*h))
		}, []part{{"red", 0, 1 * h, false}, {"blue", 4 * h, 4 * h, true}, {"green", 5 * h, 12 * h, false}}},
		"a move after the clocks agree again, before the new part began": {func(c *clocks) {
			see(c, "blue", 4*h, 3*h, Observation{})
			see(c, "green", 5*h, 0, Observation{})
			see(c, "green", 12*h, 0, c.lost(0, 12*h))
		}, []part{{"red", 0, 4 * h, false}, {"green", 7 * h, 12 * h, false}}},
		"a move before the start, by the clock that is behind": {func(c *clocks) {
			see(c, "blue", -1*h, 3*h, Observation{})
			see(c, "blue", 12*h, 0, c.lost(0, 12*h))
		}, []part{{"red", 0, 0, true}, {"blue", 2 * h, 12 * h, false}}},
		"a gap longer than the rest": {func(c *clocks) {
			see(c, "blue", 4*h, 3*h, Observation{})
			see(c, "blue", 5*h, 0, c.lost(0, 5*h))
		}, []part{{"red", 0, 4 * h, false}, {"blue", 7 * h, 7 * h, true}}},
		"a price in the gap": {func(c *clocks) {
			c.price(2 * h)
			see(c, "blue", 1*h, 3*h, Observation{})
			see(c, "blue", 6*h, 0, Observation{})
			see(c, "blue", 12*h, 0, c.lost(0, 12*h))
		}, []part{{"red", 0, 1 * h, false}, {"blue", 4 * h, 12 * h, false}}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClocks(t, 0, 0)
			see(c, "red", 0, 0, Observation{})
			tc.run(c)
			var got []part
			for _, iv := range c.r.Intervals {
				got = append(got, part{iv.Team, iv.Start.Sub(t0), iv.End.Sub(t0), iv.WrongEnd})
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("%+v, want %+v", got, tc.want)
			}
			last := c.r.Intervals[len(c.r.Intervals)-1]
			if name == "a price in the gap" && last.Weights.PerGBHour.String() != "3" {
				t.Errorf("the new part has price %s, want the one since the gap", last.Weights.PerGBHour)
			}
			for i, iv := range c.r.Intervals {
				if !c.r.owns(t0, i) {
					t.Errorf("part %d is not of the hold: %+v", i, iv)
				}
			}
			for _, row := range Rows([]Record{c.r}, MonthOf(t0), t0.Add(day)) {
				if row.Impossible != row.WrongEnd {
					t.Errorf("flagged: %+v", row)
				}
			}
		})
	}
}

// TestSplitKeepsStartsApart: the start is the key of an interval, and the API
// server refuses two alike: a new owner's part that would start in the second
// of an earlier hold starts a second later.
func TestSplitKeepsStartsApart(t *testing.T) {
	const h = time.Hour
	c := newClocks(t, 0, 0)
	c.r.Intervals = []Interval{{Attrs: redAttrs(), Start: t0.Add(4 * h), End: t0.Add(5 * h), CloseReason: v1alpha1.UsageCloseReleased},
		{Attrs: redAttrs(), Start: t0}}
	o := c.hold(0)
	o.Now, o.NowLatest, o.Attrs, o.AttrsKnown, o.Tariff = t0.Add(h), t0.Add(4*h), redAttrs(), true, c.tariff
	o.Attrs.Team = "blue"
	r, _ := Next(c.r, o)
	if n := len(r.Intervals); n != 3 || !r.Intervals[2].Start.Equal(t0.Add(4*h+time.Second)) || !r.Intervals[1].End.Equal(t0.Add(h)) {
		t.Errorf("%+v, want blue from 4:00:01 and red until 1:00", r.Intervals)
	}
}
