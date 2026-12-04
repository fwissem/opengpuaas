package demand

import (
	"slices"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// clock is a settable time source for a Tracker.
type clock struct{ t time.Time }

func (c *clock) now() time.Time             { return c.t }
func (c *clock) advance(d time.Duration)    { c.t = c.t.Add(d) }
func newTracker(c *clock) *Tracker          { return New([]string{"a", "b"}, c.now) }
func start() *clock                         { return &clock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)} }
func peaks(tr *Tracker, pool string) Gauges { g, _ := tr.Gauges(pool); return g }

func TestTrackerStartsEmpty(t *testing.T) {
	c := start()
	c.advance(123456789 * time.Nanosecond)
	tr := newTracker(c)
	c.advance(-123456789 * time.Nanosecond)
	if _, ok := tr.Gauges("a"); ok {
		t.Error("a new tracker has gauges for pool a before any sample")
	}
	st := tr.Status("a")
	if st == nil || !st.Since.Time.Equal(c.t) || st.Waiting != 0 || st.PeakInUse24h != 0 ||
		st.FullSeconds24h != 0 || len(st.Refused24h) != 0 {
		t.Errorf("Status of a new tracker = %+v, want empty figures since %v (whole seconds, as the API stores it)", st, c.t)
	}
	if tr.Status("x") != nil {
		t.Error("Status of a pool that is not configured is not nil")
	}
}

func TestTrackerPeakOverWindows(t *testing.T) {
	c := start()
	tr := newTracker(c)
	tr.Sample("a", 3, false, 0)
	c.advance(30 * time.Minute)
	tr.Sample("a", 1, false, 0)
	c.advance(2 * time.Hour)
	tr.Sample("a", 2, false, 0)
	g := peaks(tr, "a")
	if g.Peak[0] != 2 || g.Peak[1] != 3 || g.Peak[2] != 3 {
		t.Errorf("peaks (1h, 24h, 7d) = %v, want [2 3 3]", g.Peak)
	}
	// A level held with no new sample counts in a window that has no sample.
	c2 := start()
	tr2 := newTracker(c2)
	tr2.Sample("a", 5, false, 0)
	c2.advance(3 * time.Hour)
	if g := peaks(tr2, "a"); g.Peak[0] != 5 {
		t.Errorf("1h peak of a level held for 3 h without a new sample = %d, want 5", g.Peak[0])
	}
}

func TestTrackerPeakPruned(t *testing.T) {
	c := start()
	tr := newTracker(c)
	tr.Sample("a", 7, false, 0)
	c.advance(time.Minute)
	tr.Sample("a", 1, false, 0)
	c.advance(25 * time.Hour)
	if g := peaks(tr, "a"); g.Peak[1] != 1 || g.Peak[2] != 7 {
		t.Errorf("after 25 h, peaks 24h, 7d = %d, %d, want 1, 7", g.Peak[1], g.Peak[2])
	}
	c.advance(7 * 24 * time.Hour)
	tr.Sample("a", 0, false, 0)
	if g := peaks(tr, "a"); g.Peak[2] != 1 {
		t.Errorf("after 8 days, 7d peak = %d, want 1 (the level held into the window)", g.Peak[2])
	}
}

func TestTrackerFullSeconds(t *testing.T) {
	c := start()
	tr := newTracker(c)
	tr.Sample("a", 2, true, 0)
	c.advance(90 * time.Second)
	if added := tr.Sample("a", 2, false, 0); added != 90 {
		t.Errorf("Sample returned %v seconds full, want 90", added)
	}
	c.advance(time.Hour)
	tr.Sample("a", 2, true, 0)
	c.advance(30 * time.Second)
	// Still full: the 30 s since the last sample count at the next one, and
	// the status counts whole minutes, so that it changes only with a
	// sample, a refusal or the window, and at most once a minute.
	if st := tr.Status("a"); st.FullSeconds24h != 60 {
		t.Errorf("fullSeconds24h = %d, want 60 (90 s in whole minutes)", st.FullSeconds24h)
	}
	if g := peaks(tr, "a"); g.FullSecondsTotal != 90 {
		t.Errorf("FullSecondsTotal = %v, want 90 (the counter grows at samples)", g.FullSecondsTotal)
	}
	c.advance(25 * time.Hour)
	tr.Sample("a", 0, false, 0)
	tr.SetStatusEvery(0)
	if st := tr.Status("a"); st.FullSeconds24h != 86400 {
		t.Errorf("full for the last 25 h: fullSeconds24h = %d, want 86400", st.FullSeconds24h)
	}
	if g := peaks(tr, "a"); g.FullSecondsTotal != 90+30+25*3600 {
		t.Errorf("FullSecondsTotal = %v, want %d", g.FullSecondsTotal, 90+30+25*3600)
	}
	c.advance(24 * time.Hour)
	if st := tr.Status("a"); st.FullSeconds24h != 0 {
		t.Errorf("a day after the pool had room: fullSeconds24h = %d, want 0", st.FullSeconds24h)
	}
}

func TestTrackerRefusals(t *testing.T) {
	c := start()
	tr := newTracker(c)
	tr.SetStatusEvery(0)
	tr.Refuse("a", v1alpha1.ReasonOverQuota)
	tr.Refuse("a", v1alpha1.ReasonOverQuota)
	tr.Refuse("a", v1alpha1.ReasonPoolNotOpen)
	tr.Refuse("b", v1alpha1.ReasonOverQuota)
	tr.Refuse("x", v1alpha1.ReasonOverQuota) // not configured: ignored
	got := tr.Status("a").Refused24h
	want := []v1alpha1.DemandReasonCount{{Reason: v1alpha1.ReasonOverQuota, Count: 2}, {Reason: v1alpha1.ReasonPoolNotOpen, Count: 1}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("refused24h of a = %v, want %v", got, want)
	}
	c.advance(23 * time.Hour)
	tr.Refuse("a", v1alpha1.ReasonOverQuota)
	if got := tr.Status("a").Refused24h; len(got) != 2 || got[0].Count != 3 {
		t.Errorf("after 23 h refused24h = %v, want OverQuota 3 and PoolNotOpen 1", got)
	}
	c.advance(2 * time.Hour)
	got = tr.Status("a").Refused24h
	if len(got) != 1 || got[0] != (v1alpha1.DemandReasonCount{Reason: v1alpha1.ReasonOverQuota, Count: 1}) {
		t.Errorf("after 25 h refused24h = %v, want only the one of 23 h", got)
	}
}

func TestTrackerStatusAtMostOnceAMinute(t *testing.T) {
	c := start()
	tr := newTracker(c)
	first := tr.Status("a")
	tr.Sample("a", 4, false, 2)
	tr.Refuse("a", v1alpha1.ReasonOverQuota)
	c.advance(59 * time.Second)
	if st := tr.Status("a"); st.Waiting != 0 || st.PeakInUse24h != 0 || len(st.Refused24h) != 0 {
		t.Errorf("Status within a minute = %+v, want the first one %+v", st, first)
	}
	c.advance(time.Second)
	if st := tr.Status("a"); st.Waiting != 2 || st.PeakInUse24h != 4 || len(st.Refused24h) != 1 {
		t.Errorf("Status after a minute = %+v, want waiting 2, peak 4, one reason", st)
	}
}

// TestTrackerNotify: a refusal asks for a status refresh at once; a status
// served from the last minute's figures while newer ones wait asks for one
// when the minute is over, once.
func TestTrackerNotify(t *testing.T) {
	c := start()
	tr := newTracker(c)
	var notified int
	var timers []time.Duration
	var fire func()
	tr.after = func(d time.Duration, f func()) { timers, fire = append(timers, d), f }
	tr.SetNotify(func() { notified++ })
	tr.Status("a")
	tr.Refuse("a", v1alpha1.ReasonOverQuota)
	if notified != 1 {
		t.Fatalf("a refusal notified %d times, want 1", notified)
	}
	c.advance(20 * time.Second)
	tr.Status("a")
	tr.Status("b")
	if len(timers) != 1 || timers[0] != 40*time.Second {
		t.Fatalf("a stale status armed %v, want one timer of 40s", timers)
	}
	fire()
	if notified != 2 {
		t.Errorf("the timer notified %d times in all, want 2", notified)
	}
	c.advance(40 * time.Second)
	if st := tr.Status("a"); len(st.Refused24h) != 1 {
		t.Errorf("after the minute: %+v, want the refusal", st)
	}
	tr.Status("a")
	if len(timers) != 1 {
		t.Errorf("an up-to-date status armed a timer: %v", timers)
	}
}

func TestTrackerGauges(t *testing.T) {
	c := start()
	tr := newTracker(c)
	tr.Sample("b", 1, false, 3)
	g, ok := tr.Gauges("b")
	if !ok || g.Waiting != 3 || g.Peak != [3]int{1, 1, 1} {
		t.Errorf("Gauges(b) = %+v, %v, want waiting 3, peaks 1", g, ok)
	}
	if _, ok := tr.Gauges("a"); ok {
		t.Error("pool a has gauges without a sample")
	}
	if got := tr.Pools(); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("Pools() = %v, want [a b]", got)
	}
	tr.Sample("x", 1, true, 1) // not configured: ignored
	if _, ok := tr.Gauges("x"); ok {
		t.Error("a pool that is not configured has gauges")
	}
}

func TestTrackerClockBack(t *testing.T) {
	c := start()
	tr := newTracker(c)
	tr.Sample("a", 1, true, 0)
	c.advance(-time.Hour)
	if added := tr.Sample("a", 1, true, 0); added != 0 {
		t.Errorf("a sample before the last one added %v seconds full, want 0", added)
	}
}

// TestTrackerRefuseClockBack: a refusal after the clock went back a day
// lands in the slot of the newer hour without emptying it.
func TestTrackerRefuseClockBack(t *testing.T) {
	c := start()
	tr := newTracker(c)
	tr.SetStatusEvery(0)
	tr.Refuse("a", v1alpha1.ReasonOverQuota)
	c.advance(-24 * time.Hour)
	tr.Refuse("a", v1alpha1.ReasonOverQuota)
	c.advance(24 * time.Hour)
	if got := tr.Status("a").Refused24h; len(got) != 1 || got[0].Count != 2 {
		t.Errorf("refused24h = %v, want OverQuota 2", got)
	}
	c2 := &clock{t: time.Unix(-7200, 0)} // before 1970: a negative hour
	tr2 := newTracker(c2)
	tr2.SetStatusEvery(0)
	tr2.Refuse("a", v1alpha1.ReasonOverQuota)
	if got := tr2.Status("a").Refused24h; len(got) != 1 {
		t.Errorf("refused24h before 1970 = %v, want one", got)
	}
}

// TestTrackerIdenticalSampleArmsNoTimer: a sample that changes nothing
// (only full time accruing) asks for no refresh; a changed one does.
func TestTrackerIdenticalSampleArmsNoTimer(t *testing.T) {
	c := start()
	tr := newTracker(c)
	var timers int
	tr.after = func(time.Duration, func()) { timers++ }
	tr.Sample("a", 1, true, 0)
	tr.Status("a")
	c.advance(10 * time.Second)
	tr.Sample("a", 1, true, 0)
	tr.Status("a")
	if timers != 0 {
		t.Fatalf("an identical sample armed %d timers, want 0", timers)
	}
	tr.Sample("a", 2, true, 0)
	tr.Status("a")
	if timers != 1 {
		t.Errorf("a changed sample armed %d timers, want 1", timers)
	}
}
