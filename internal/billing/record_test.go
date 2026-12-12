package billing

import (
	"reflect"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

var t0 = time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)

func weight(t *testing.T, s string) *Weight {
	t.Helper()
	w, err := ParseWeight(s)
	if err != nil {
		t.Fatal(err)
	}
	return &w
}

func i64(v int64) *int64 { return &v }

const gi = int64(1) << 30

func redAttrs() Attrs {
	return Attrs{Team: "red", Organisation: "north", Level: "default", Kind: v1alpha1.KindTimed}
}

func newRecord() Record {
	return Record{UID: "uid-1", Namespace: "ns-a", Name: "r1", Pool: "gpu-a", Model: "SIM-A", Memory: 20 * gi, QuotaTeam: "red"}
}

// holding is the reservation Reserved since start, seen at now.
func holding(start, now time.Time, a Attrs) Observation {
	return Observation{Now: now, Holding: true, HeldSince: start, Attrs: a, AttrsKnown: true, GPUSeconds: i64(7)}
}

// next applies Next and checks that applying it again changes nothing.
func next(t *testing.T, r Record, o Observation) (Record, bool) {
	t.Helper()
	got, changed := Next(r, o)
	again, changedAgain := Next(got, o)
	if changedAgain || !reflect.DeepEqual(again, got) {
		t.Fatalf("Next is not idempotent:\nonce  %+v\ntwice %+v", got, again)
	}
	return got, changed
}

// opened is a record with one interval open since t0 with redAttrs.
func opened(t *testing.T) Record {
	t.Helper()
	r, _ := next(t, newRecord(), holding(t0, t0.Add(time.Minute), redAttrs()))
	return r
}

func TestNextOpensAtHeldSince(t *testing.T) {
	r, changed := next(t, newRecord(), holding(t0, t0.Add(5*time.Minute), redAttrs()))
	if !changed || len(r.Intervals) != 1 {
		t.Fatalf("changed %v, intervals %+v", changed, r.Intervals)
	}
	iv := r.Intervals[0]
	if !iv.Start.Equal(t0) || !iv.End.IsZero() || iv.Attrs != redAttrs() || iv.GPUSecondsAtStart == nil || *iv.GPUSecondsAtStart != 7 {
		t.Errorf("opened interval %+v", iv)
	}
}

func TestNextOpensNothing(t *testing.T) {
	unknown := holding(t0, t0.Add(time.Minute), redAttrs())
	unknown.AttrsKnown = false
	for name, o := range map[string]Observation{
		"not holding":        {Now: t0, HeldSince: t0, Attrs: redAttrs(), AttrsKnown: true},
		"attributes unknown": unknown,
		"no stored time":     {Now: t0, Holding: true, Attrs: redAttrs(), AttrsKnown: true},
	} {
		t.Run(name, func(t *testing.T) {
			if r, changed := next(t, newRecord(), o); changed || len(r.Intervals) != 0 {
				t.Errorf("changed %v, intervals %+v", changed, r.Intervals)
			}
		})
	}
}

func TestNextSplits(t *testing.T) {
	now := t0.Add(2 * time.Hour)
	kindAt := t0.Add(30 * time.Minute)
	priceAt := t0.Add(time.Hour)
	for _, tc := range []struct {
		name   string
		change func(*Observation)
		at     time.Time
		reason v1alpha1.UsageCloseReason
	}{
		{"team at the observation", func(o *Observation) { o.Attrs.Team = "blue" }, now, v1alpha1.UsageCloseTeamChanged},
		{"organisation at the observation", func(o *Observation) { o.Attrs.Organisation = "south" }, now, v1alpha1.UsageCloseOrganisationChanged},
		{"organisation key switched off", func(o *Observation) { o.Attrs.Organisation = "" }, now, v1alpha1.UsageCloseOrganisationChanged},
		{"level at the observation", func(o *Observation) { o.Attrs.Level = "gold" }, now, v1alpha1.UsageCloseLevelChanged},
		{"kind at KindSince", func(o *Observation) { o.Attrs.Kind, o.KindSince = v1alpha1.KindLifetime, kindAt }, kindAt, v1alpha1.UsageCloseKindChanged},
		{"kind without a time at the observation", func(o *Observation) { o.Attrs.Kind = v1alpha1.KindLifetime }, now, v1alpha1.UsageCloseKindChanged},
		{"weights at their effective time", func(o *Observation) {
			o.Attrs.Weights = Weights{PerGBHour: weight(t, "0.5"), From: priceAt}
		}, priceAt, v1alpha1.UsageClosePriceChanged},
		{"a weight value at its effective time", func(o *Observation) {
			o.Attrs.Weights = Weights{PerCardHour: weight(t, "2"), From: priceAt}
		}, priceAt, v1alpha1.UsageClosePriceChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := holding(t0, now.Add(400*time.Millisecond), redAttrs())
			tc.change(&o)
			r, changed := next(t, opened(t), o)
			if !changed || len(r.Intervals) != 2 {
				t.Fatalf("changed %v, intervals %+v", changed, r.Intervals)
			}
			first, second := r.Intervals[0], r.Intervals[1]
			if !first.Start.Equal(t0) || !first.End.Equal(tc.at) || first.CloseReason != tc.reason || first.Attrs != redAttrs() {
				t.Errorf("closed interval %+v, want end %v reason %s", first, tc.at, tc.reason)
			}
			if !second.Start.Equal(tc.at) || !second.End.IsZero() || !sameAttrs(second.Attrs, o.Attrs) || second.CloseReason != "" {
				t.Errorf("new interval %+v, want start %v attrs %+v", second, tc.at, o.Attrs)
			}
			if *first.GPUSecondsAtEnd != 7 || *second.GPUSecondsAtStart != 7 {
				t.Errorf("gpu seconds not carried over: %+v %+v", first, second)
			}
		})
	}
}

func TestNextSplitEdges(t *testing.T) {
	now := t0.Add(2 * time.Hour)
	t.Run("weights effective before the start change the open interval in place", func(t *testing.T) {
		o := holding(t0, now, redAttrs())
		o.Attrs.Weights = Weights{PerGBHour: weight(t, "0.5"), From: t0.Add(-time.Hour)}
		r, changed := next(t, opened(t), o)
		if !changed || len(r.Intervals) != 1 || !sameAttrs(r.Intervals[0].Attrs, o.Attrs) || !r.Intervals[0].Start.Equal(t0) {
			t.Fatalf("changed %v, intervals %+v", changed, r.Intervals)
		}
	})
	t.Run("two changes split in time order", func(t *testing.T) {
		o := holding(t0, now, redAttrs())
		o.Attrs.Team = "blue"
		o.Attrs.Weights = Weights{PerGBHour: weight(t, "0.5"), From: t0.Add(time.Hour)}
		r, _ := next(t, opened(t), o)
		if len(r.Intervals) != 3 {
			t.Fatalf("intervals %+v", r.Intervals)
		}
		price, team := r.Intervals[0], r.Intervals[1]
		if !price.End.Equal(t0.Add(time.Hour)) || price.CloseReason != v1alpha1.UsageClosePriceChanged || price.Weights.PerGBHour != nil {
			t.Errorf("first %+v", price)
		}
		if team.Team != "red" || team.Weights.PerGBHour == nil || !team.End.Equal(now) || team.CloseReason != v1alpha1.UsageCloseTeamChanged {
			t.Errorf("second %+v", team)
		}
		if last := r.Intervals[2]; last.Team != "blue" || !last.Start.Equal(now) {
			t.Errorf("third %+v", last)
		}
	})
	t.Run("no split while the attributes are unknown", func(t *testing.T) {
		o := holding(t0, now, redAttrs())
		o.Attrs.Team, o.AttrsKnown = "", false
		if r, changed := next(t, opened(t), o); changed || len(r.Intervals) != 1 {
			t.Fatalf("changed %v, intervals %+v", changed, r.Intervals)
		}
	})
	t.Run("same attributes, nothing to write", func(t *testing.T) {
		if _, changed := next(t, opened(t), holding(t0, now, redAttrs())); changed {
			t.Fatal("changed")
		}
	})
	t.Run("sub-second times are taken to the second", func(t *testing.T) {
		o := holding(t0, now, redAttrs())
		o.Attrs.Weights = Weights{PerGBHour: weight(t, "0.5"), From: t0.Add(time.Hour + 300*time.Millisecond)}
		r, _ := next(t, opened(t), o)
		if len(r.Intervals) != 2 || !r.Intervals[1].Start.Equal(t0.Add(time.Hour)) || !r.Intervals[1].Weights.From.Equal(t0.Add(time.Hour)) {
			t.Fatalf("intervals %+v", r.Intervals)
		}
		// As the store gives it back (whole seconds), the same observation
		// writes nothing.
		if _, changed := Next(r, o); changed {
			t.Error("a sub-second effective time makes every observation write")
		}
	})
}

func TestNextCloses(t *testing.T) {
	end := t0.Add(3 * time.Hour)
	released := Observation{Now: end.Add(time.Second), HeldSince: end, Released: true, GPUSeconds: i64(99)}
	r, changed := next(t, opened(t), released)
	if !changed || len(r.Intervals) != 1 {
		t.Fatalf("changed %v, intervals %+v", changed, r.Intervals)
	}
	closed := r.Intervals[0]
	if !closed.End.Equal(end) || closed.CloseReason != v1alpha1.UsageCloseReleased || *closed.GPUSecondsAtEnd != 99 || r.EndReason != "" {
		t.Fatalf("closed %+v, end reason %q", closed, r.EndReason)
	}

	// Nothing moves a closed interval: a later end, a stale start.
	for name, o := range map[string]Observation{
		"a later end":       {Now: end.Add(time.Hour), HeldSince: end.Add(time.Hour)},
		"the stale holding": holding(t0, end.Add(time.Hour), redAttrs()),
	} {
		t.Run(name, func(t *testing.T) {
			if got, changed := next(t, r, o); changed || !reflect.DeepEqual(got, r) {
				t.Errorf("changed %v: %+v", changed, got.Intervals)
			}
		})
	}

	// Reserved again: a second interval; the first is untouched.
	again := end.Add(time.Hour)
	r2, _ := next(t, r, holding(again, again.Add(time.Minute), redAttrs()))
	if len(r2.Intervals) != 2 || !reflect.DeepEqual(r2.Intervals[0], closed) || !r2.Intervals[1].Start.Equal(again) {
		t.Fatalf("intervals %+v", r2.Intervals)
	}

	t.Run("allocation lost", func(t *testing.T) {
		lost := Observation{Now: end, HeldSince: end}
		got, _ := next(t, opened(t), lost)
		if iv := got.Intervals[0]; !iv.End.Equal(end) || iv.CloseReason != v1alpha1.UsageCloseAllocationLost {
			t.Errorf("closed %+v", iv)
		}
	})
	t.Run("a stored end before the start is stale", func(t *testing.T) {
		stale := Observation{Now: end, HeldSince: t0.Add(-time.Hour), Released: true}
		if got, changed := next(t, opened(t), stale); changed || !got.Intervals[0].End.IsZero() {
			t.Errorf("changed %v: %+v", changed, got.Intervals)
		}
	})
}

// TestNextMissedClose: the allocation is lost and placed again before the
// record is written (a store outage, a restart): the earlier hold closes at
// its stored end, the gap is not billed, the new hold opens at its start.
func TestNextMissedClose(t *testing.T) {
	lost := t0.Add(3 * time.Hour)
	again := lost.Add(40 * time.Minute)
	for _, tc := range []struct {
		name    string
		ended   time.Time
		wantEnd time.Time
	}{
		{"closed at the stored end of the hold", lost.Add(300 * time.Millisecond), lost},
		// Without a usable stored end the earlier hold ends where the new one starts.
		{"no stored end", time.Time{}, again},
		{"a stored end before the open interval", t0.Add(-time.Hour), again},
		{"a stored end after the new start", again.Add(time.Minute), again},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := holding(again, again.Add(time.Minute), redAttrs())
			o.HoldEndedAt, o.GPUSeconds = tc.ended, i64(50)
			r, changed := next(t, opened(t), o)
			if !changed || len(r.Intervals) != 2 {
				t.Fatalf("changed %v, intervals %+v", changed, r.Intervals)
			}
			first, second := r.Intervals[0], r.Intervals[1]
			if !first.Start.Equal(t0) || !first.End.Equal(tc.wantEnd) || first.CloseReason != v1alpha1.UsageCloseAllocationLost ||
				first.GPUSecondsAtEnd == nil || *first.GPUSecondsAtEnd != 50 {
				t.Errorf("closed interval %+v, want end %v AllocationLost at 50", first, tc.wantEnd)
			}
			if !second.Start.Equal(again) || !second.End.IsZero() || second.Attrs != redAttrs() ||
				second.GPUSecondsAtStart == nil || *second.GPUSecondsAtStart != 50 {
				t.Errorf("new interval %+v, want open from %v", second, again)
			}
		})
	}
	t.Run("the attributes unknown: closed, nothing opens yet", func(t *testing.T) {
		o := holding(again, again.Add(time.Minute), redAttrs())
		o.HoldEndedAt, o.AttrsKnown = lost, false
		r, changed := next(t, opened(t), o)
		if !changed || len(r.Intervals) != 1 || !r.Intervals[0].End.Equal(lost) {
			t.Fatalf("changed %v, intervals %+v", changed, r.Intervals)
		}
		o.AttrsKnown = true
		if r, _ = next(t, r, o); len(r.Intervals) != 2 || !r.Intervals[1].Start.Equal(again) {
			t.Errorf("intervals %+v", r.Intervals)
		}
	})
	// The same hold seen again, or an older observation: nothing closes.
	for name, start := range map[string]time.Time{
		"held since the start": t0,
		"held since before it": t0.Add(-time.Hour),
		"to the second of it":  t0.Add(400 * time.Millisecond),
	} {
		t.Run(name, func(t *testing.T) {
			o := holding(start, again, redAttrs())
			o.HoldEndedAt = lost
			if r, changed := next(t, opened(t), o); changed || len(r.Intervals) != 1 || !r.Intervals[0].Open() {
				t.Errorf("changed %v, intervals %+v", changed, r.Intervals)
			}
		})
	}
	t.Run("a full record closes and opens nothing", func(t *testing.T) {
		r := newRecord()
		for i := range MaxIntervals - 1 {
			s := t0.Add(time.Duration(i) * 10 * time.Second)
			r.Intervals = append(r.Intervals, Interval{Attrs: redAttrs(), Start: s, End: s.Add(5 * time.Second),
				CloseReason: v1alpha1.UsageCloseAllocationLost})
		}
		r.Intervals = append(r.Intervals, Interval{Attrs: redAttrs(), Start: t0.Add(2 * time.Hour)})
		o := holding(again, again.Add(time.Minute), redAttrs())
		o.HoldEndedAt = lost
		got, changed := next(t, r, o)
		if !changed || len(got.Intervals) != MaxIntervals || !got.Intervals[MaxIntervals-1].End.Equal(lost) || !got.Full() {
			t.Errorf("changed %v, %d intervals, last %+v", changed, len(got.Intervals), got.Intervals[len(got.Intervals)-1])
		}
	})
	t.Run("taken again after a published release: the missed end was a release", func(t *testing.T) {
		o := holding(again, again.Add(time.Minute), redAttrs())
		o.HoldEndedAt, o.Retaken = lost, true
		r, _ := next(t, opened(t), o)
		if iv := r.Intervals[0]; !iv.End.Equal(lost) || iv.CloseReason != v1alpha1.UsageCloseReleased {
			t.Errorf("closed interval %+v, want end %v Released", iv, lost)
		}
	})
	// The controller keeps an earlier unrecorded end in holdEndedAt when a
	// later hold ends in the same outage: the open interval closes there,
	// not at the later end, so the time between the holds is not billed.
	t.Run("an earlier end kept past a later one", func(t *testing.T) {
		later := again.Add(time.Hour)
		for name, o := range map[string]Observation{
			"lost again": {Now: later, HeldSince: later, HoldEndedAt: lost, GPUSeconds: i64(60)},
			"released":   {Now: later, HeldSince: later, HoldEndedAt: lost, Released: true, GPUSeconds: i64(60)},
			"ending":     {Now: later, HeldSince: later, HoldEndedAt: lost, Released: true, Ending: true, EndReason: v1alpha1.UsageEndDeleted},
		} {
			t.Run(name, func(t *testing.T) {
				r, changed := next(t, opened(t), o)
				if iv := r.Intervals[0]; !changed || len(r.Intervals) != 1 || !iv.End.Equal(lost) ||
					iv.CloseReason != v1alpha1.UsageCloseAllocationLost {
					t.Errorf("changed %v, intervals %+v, want one closed at %v AllocationLost", changed, r.Intervals, lost)
				}
			})
		}
	})
}

func TestNextEndReasons(t *testing.T) {
	end := t0.Add(3 * time.Hour)
	for _, reason := range []v1alpha1.UsageEndReason{v1alpha1.UsageEndExpired, v1alpha1.UsageEndIdleReleased, v1alpha1.UsageEndDeleted} {
		t.Run(string(reason), func(t *testing.T) {
			o := Observation{Now: end.Add(time.Minute), HeldSince: end, Released: true, Ending: true, EndReason: reason}
			r, changed := next(t, opened(t), o)
			if !changed || r.EndReason != reason || !r.Intervals[0].End.Equal(end) || r.Intervals[0].CloseReason != v1alpha1.UsageCloseReleased {
				t.Fatalf("changed %v, record %+v", changed, r)
			}
			// An ended record is final.
			if got, changed := Next(r, holding(end.Add(time.Hour), end.Add(2*time.Hour), redAttrs())); changed || !reflect.DeepEqual(got, r) {
				t.Errorf("an ended record changed: %+v", got)
			}
		})
	}
	t.Run("orphan closed at the observation", func(t *testing.T) {
		now := end.Add(1500 * time.Millisecond)
		r, _ := next(t, opened(t), Observation{Now: now, Ending: true, EndReason: v1alpha1.UsageEndOrphaned})
		iv := r.Intervals[0]
		if r.EndReason != v1alpha1.UsageEndOrphaned || !iv.End.Equal(end.Add(time.Second)) || iv.CloseReason != v1alpha1.UsageCloseOrphaned {
			t.Errorf("record %+v", r)
		}
	})
	t.Run("a reservation that never held a GPU has no record", func(t *testing.T) {
		r, changed := next(t, newRecord(), Observation{Now: end, Ending: true, EndReason: v1alpha1.UsageEndDeleted})
		if changed || r.EndReason != "" || len(r.Intervals) != 0 {
			t.Errorf("changed %v, record %+v", changed, r)
		}
	})
	t.Run("ending while still holding closes at the observation", func(t *testing.T) {
		o := holding(t0, end.Add(700*time.Millisecond), redAttrs())
		o.Ending, o.EndReason = true, v1alpha1.UsageEndDeleted
		r, changed := next(t, opened(t), o)
		iv := r.Intervals[0]
		if !changed || r.EndReason != v1alpha1.UsageEndDeleted || !iv.End.Equal(end) || iv.CloseReason != v1alpha1.UsageCloseReleased {
			t.Errorf("changed %v, record %+v", changed, r)
		}
	})
}

func TestNextIntervalCap(t *testing.T) {
	full := func(n int, open bool) Record {
		r := newRecord()
		for i := range n {
			start := t0.Add(time.Duration(i) * time.Minute)
			iv := Interval{Attrs: redAttrs(), Start: start, End: start.Add(30 * time.Second), CloseReason: v1alpha1.UsageCloseAllocationLost}
			if open && i == n-1 {
				iv.End, iv.CloseReason = time.Time{}, ""
			}
			r.Intervals = append(r.Intervals, iv)
		}
		return r
	}
	now := t0.Add(10 * time.Hour)
	blue := holding(t0, now, redAttrs())
	blue.Attrs.Team = "blue"

	t.Run("a split that crosses 127", func(t *testing.T) {
		o := holding(t0, now, redAttrs())
		o.Attrs.Team = "blue"
		o.Attrs.Weights = Weights{PerGBHour: weight(t, "0.5"), From: now.Add(-time.Hour)}
		r, changed := next(t, full(MaxIntervals-2, true), o)
		if !changed || len(r.Intervals) != MaxIntervals-1 {
			t.Fatalf("changed %v, %d intervals", changed, len(r.Intervals))
		}
		price, last := r.Intervals[MaxIntervals-3], r.Intervals[MaxIntervals-2]
		if !price.End.Equal(now.Add(-time.Hour)) || price.CloseReason != v1alpha1.UsageClosePriceChanged {
			t.Errorf("the first split %+v", price)
		}
		if last.Team != "red" || last.Weights.PerGBHour == nil || !last.End.IsZero() || last.CloseReason != v1alpha1.UsageCloseSplitsExhausted {
			t.Errorf("the open interval %+v", last)
		}
	})

	r, changed := next(t, full(MaxIntervals-1, true), blue)
	if !changed || len(r.Intervals) != MaxIntervals-1 {
		t.Fatalf("changed %v, %d intervals", changed, len(r.Intervals))
	}
	last := r.Intervals[len(r.Intervals)-1]
	if last.Team != "red" || !last.End.IsZero() || last.CloseReason != v1alpha1.UsageCloseSplitsExhausted {
		t.Fatalf("open interval %+v", last)
	}
	r, _ = next(t, r, Observation{Now: now, HeldSince: now, Released: true})
	if last := r.Intervals[len(r.Intervals)-1]; !last.End.Equal(now) || last.CloseReason != v1alpha1.UsageCloseSplitsExhausted {
		t.Errorf("closed %+v", last)
	}

	if r.Full() {
		t.Error("a record of 127 intervals says it is full")
	}

	t.Run("reopening a full record", func(t *testing.T) {
		f := full(MaxIntervals, false)
		if !f.Full() {
			t.Fatal("a record of 128 closed intervals does not say it is full")
		}
		r, changed := next(t, f, holding(now, now, redAttrs()))
		if changed || len(r.Intervals) != MaxIntervals || !r.Full() {
			t.Errorf("a full record opened an interval: changed %v, %d", changed, len(r.Intervals))
		}
		if withOpen := full(MaxIntervals, true); withOpen.Full() {
			t.Error("a record with an open interval says it is full")
		}
	})
}
