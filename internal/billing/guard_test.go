package billing

import (
	"math"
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
	if ms := pastMonths(MonthOf(t0)); len(ms) != MaxRetentionMonths || ms[0] != "2026-11" || slices.Contains(ms, "2026-12") {
		t.Errorf("months before December: %v", ms)
	}
}
