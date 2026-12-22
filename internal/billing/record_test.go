package billing

import (
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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

// applied is a price per GB-hour in force from from.
func applied(gb string, from time.Time) v1alpha1.AppliedPriceWeight {
	return v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{CostPerGBHour: gb}, EffectiveFrom: metav1.NewTime(from)}
}

// holding is the reservation Reserved since start, seen at now, in a pool
// with the given prices.
func holding(start, now time.Time, a Attrs, prices ...v1alpha1.AppliedPriceWeight) Observation {
	return Observation{Now: now, Holding: true, HeldSince: start, Attrs: a, AttrsKnown: true, Tariff: NewTariff(prices), GPUSeconds: i64(7)}
}

// next applies Next and checks that applying it again changes nothing. An
// observation without a tariff is of a pool without prices.
func next(t *testing.T, r Record, o Observation) (Record, bool) {
	t.Helper()
	if o.Tariff == nil {
		o.Tariff = &Tariff{}
	}
	got, changed := Next(r, o)
	again, changedAgain := Next(got, o)
	if changedAgain || !reflect.DeepEqual(again, got) {
		t.Fatalf("Next is not idempotent:\nonce  %+v\ntwice %+v", got, again)
	}
	return got, changed
}

// gbPrice is the price per GB-hour of iv, "none" when unpriced.
func gbPrice(iv Interval) string {
	if iv.Weights.PerGBHour == nil {
		return "none"
	}
	return iv.Weights.PerGBHour.String()
}

func sameAttrs(a, b Attrs) bool {
	same := func(a, b *Weight) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }
	return a.Team == b.Team && a.Organisation == b.Organisation && a.Level == b.Level && a.Kind == b.Kind &&
		same(a.Weights.PerGBHour, b.Weights.PerGBHour) && same(a.Weights.PerCardHour, b.Weights.PerCardHour) && a.Weights.From.Equal(b.Weights.From)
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
			o.Tariff = NewTariff([]v1alpha1.AppliedPriceWeight{applied("0.5", priceAt)})
		}, priceAt, v1alpha1.UsageClosePriceChanged},
		{"a weight value at its effective time", func(o *Observation) {
			card := v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{CostPerCardHour: "2"}, EffectiveFrom: metav1.NewTime(priceAt)}
			o.Tariff = NewTariff([]v1alpha1.AppliedPriceWeight{card})
		}, priceAt, v1alpha1.UsageClosePriceChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := holding(t0, now.Add(400*time.Millisecond), redAttrs())
			tc.change(&o)
			want := o.Attrs
			want.Weights, _ = o.Tariff.At(now, o.Attrs)
			r, changed := next(t, opened(t), o)
			if !changed || len(r.Intervals) != 2 {
				t.Fatalf("changed %v, intervals %+v", changed, r.Intervals)
			}
			first, second := r.Intervals[0], r.Intervals[1]
			if !first.Start.Equal(t0) || !first.End.Equal(tc.at) || first.CloseReason != tc.reason || first.Attrs != redAttrs() {
				t.Errorf("closed interval %+v, want end %v reason %s", first, tc.at, tc.reason)
			}
			if !second.Start.Equal(tc.at) || !second.End.IsZero() || !sameAttrs(second.Attrs, want) || second.CloseReason != "" {
				t.Errorf("new interval %+v, want start %v attrs %+v", second, tc.at, want)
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
		want := redAttrs()
		want.Weights = Weights{PerGBHour: weight(t, "0.5"), From: t0.Add(-time.Hour)}
		r, changed := next(t, opened(t), holding(t0, now, redAttrs(), applied("0.5", t0.Add(-time.Hour))))
		if !changed || len(r.Intervals) != 1 || !sameAttrs(r.Intervals[0].Attrs, want) || !r.Intervals[0].Start.Equal(t0) {
			t.Fatalf("changed %v, intervals %+v", changed, r.Intervals)
		}
	})
	t.Run("two changes split in time order", func(t *testing.T) {
		o := holding(t0, now, redAttrs(), applied("0.5", t0.Add(time.Hour)))
		o.Attrs.Team = "blue"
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
		o := holding(t0, now, redAttrs(), applied("0.5", t0.Add(time.Hour+300*time.Millisecond)))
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

// TestNextPendingCloses (decision 86): the ends of the holds of one store
// outage are kept in status.pendingCloses; when the store answers, Next
// writes them in start order: no hold is billed twice and no gap is billed.
func TestNextPendingCloses(t *testing.T) {
	lostA := t0.Add(20 * time.Minute)
	placedB, lostB := t0.Add(25*time.Minute), t0.Add(40*time.Minute)
	placedC, lostC := t0.Add(45*time.Minute), t0.Add(50*time.Minute)
	placedD := t0.Add(55 * time.Minute)
	a := Hold{Start: t0, End: lostA, Reason: v1alpha1.UsageCloseAllocationLost}
	b := Hold{Start: placedB, End: lostB, Reason: v1alpha1.UsageCloseAllocationLost}
	c := Hold{Start: placedC, End: lostC.Add(300 * time.Millisecond), Reason: v1alpha1.UsageCloseReleased}
	type span struct {
		start, end time.Time // end zero: open
		reason     v1alpha1.UsageCloseReason
	}
	check := func(t *testing.T, r Record, want []span) {
		t.Helper()
		if len(r.Intervals) != len(want) {
			t.Fatalf("intervals %+v, want %+v", r.Intervals, want)
		}
		for i, w := range want {
			if iv := r.Intervals[i]; !iv.Start.Equal(w.start) || !iv.End.Equal(w.end) || iv.CloseReason != w.reason {
				t.Errorf("interval %d %+v, want [%v, %v) %s", i, iv, w.start, w.end, w.reason)
			}
		}
	}
	// pending is the reservation holding since placedD (zero: not holding,
	// its last end lostC) with the given pending closes.
	pending := func(held time.Time, holds ...Hold) Observation {
		o := holding(held, placedD.Add(time.Minute), redAttrs())
		if held.IsZero() {
			o = Observation{Now: placedD, HeldSince: lostC, Released: true, Attrs: redAttrs(), AttrsKnown: true, Tariff: &Tariff{}}
		}
		o.PendingCloses = holds
		for _, h := range holds { // the controller writes the latest end there
			if h.End.After(o.HoldEndedAt) {
				o.HoldEndedAt = h.End
			}
		}
		return o
	}

	t.Run("one entry closes the open interval", func(t *testing.T) {
		r, changed := next(t, opened(t), pending(placedB, a))
		if !changed {
			t.Fatal("not changed")
		}
		check(t, r, []span{{t0, lostA, v1alpha1.UsageCloseAllocationLost}, {placedB, time.Time{}, ""}})
	})
	t.Run("two entries close A, open and close B, then C opens", func(t *testing.T) {
		o := pending(placedC, b, a) // any order: written in start order
		o.Tariff = NewTariff([]v1alpha1.AppliedPriceWeight{applied("0.5", placedB), applied("0.75", placedC)})
		r, _ := next(t, opened(t), o)
		check(t, r, []span{{t0, lostA, v1alpha1.UsageCloseAllocationLost}, {placedB, lostB, v1alpha1.UsageCloseAllocationLost},
			{placedC, time.Time{}, ""}})
		if a, b, c := gbPrice(r.Intervals[0]), gbPrice(r.Intervals[1]), gbPrice(r.Intervals[2]); a != "none" || b != "0.5" || c != "0.75" {
			t.Errorf("prices %s, %s, %s, want each hold at the price of its own hours: none, 0.5, 0.75", a, b, c)
		}
	})
	t.Run("three entries, released last, not holding", func(t *testing.T) {
		r, _ := next(t, opened(t), pending(time.Time{}, a, b, c))
		check(t, r, []span{{t0, lostA, v1alpha1.UsageCloseAllocationLost}, {placedB, lostB, v1alpha1.UsageCloseAllocationLost},
			{placedC, lostC, v1alpha1.UsageCloseReleased}})
	})
	t.Run("entries already written are skipped", func(t *testing.T) {
		o := pending(placedD, a, b, c)
		r, _ := next(t, opened(t), o)
		if again, changed := Next(r, o); changed || !reflect.DeepEqual(again, r) {
			t.Errorf("written twice: %+v", again.Intervals)
		}
		for _, h := range []Hold{a, b, c} {
			if !Settled(r, o, h) {
				t.Errorf("hold %v not settled in %+v", h.Start, r.Intervals)
			}
		}
		if Settled(opened(t), o, a) || Settled(opened(t), o, b) {
			t.Error("a hold not written yet is settled")
		}
	})
	t.Run("a stale entry is skipped", func(t *testing.T) {
		stale := Hold{Start: t0.Add(-time.Hour), End: t0.Add(-30 * time.Minute), Reason: v1alpha1.UsageCloseAllocationLost}
		o := pending(placedB, stale, a)
		r, _ := next(t, opened(t), o)
		check(t, r, []span{{t0, lostA, v1alpha1.UsageCloseAllocationLost}, {placedB, time.Time{}, ""}})
		if !Settled(r, o, stale) || !Settled(opened(t), o, stale) {
			t.Error("a stale hold is not settled")
		}
	})
	t.Run("a hold split before its end closes at its end", func(t *testing.T) {
		split := opened(t)
		split.Intervals[0].End, split.Intervals[0].CloseReason = t0.Add(10*time.Minute), v1alpha1.UsageCloseTeamChanged
		split.Intervals = append(split.Intervals, Interval{Attrs: redAttrs(), Start: t0.Add(10 * time.Minute)})
		r, _ := next(t, split, pending(placedB, a))
		check(t, r, []span{{t0, t0.Add(10 * time.Minute), v1alpha1.UsageCloseTeamChanged},
			{t0.Add(10 * time.Minute), lostA, v1alpha1.UsageCloseAllocationLost}, {placedB, time.Time{}, ""}})
	})
	t.Run("no record yet: every hold opens and closes", func(t *testing.T) {
		r, _ := next(t, newRecord(), pending(placedC, a, b))
		check(t, r, []span{{t0, lostA, v1alpha1.UsageCloseAllocationLost}, {placedB, lostB, v1alpha1.UsageCloseAllocationLost},
			{placedC, time.Time{}, ""}})
	})
	t.Run("attributes unknown: closes, opens nothing until known", func(t *testing.T) {
		o := pending(placedC, a, b)
		o.AttrsKnown = false
		r, changed := next(t, opened(t), o)
		if !changed {
			t.Fatal("not changed")
		}
		check(t, r, []span{{t0, lostA, v1alpha1.UsageCloseAllocationLost}})
		if !Settled(r, o, a) || Settled(r, o, b) {
			t.Error("settled: want A only")
		}
		o.AttrsKnown = true
		r, _ = next(t, r, o)
		check(t, r, []span{{t0, lostA, v1alpha1.UsageCloseAllocationLost}, {placedB, lostB, v1alpha1.UsageCloseAllocationLost},
			{placedC, time.Time{}, ""}})
	})
	t.Run("ending writes the entries then the end reason", func(t *testing.T) {
		o := pending(time.Time{}, a, b, c)
		o.Ending, o.EndReason = true, v1alpha1.UsageEndDeleted
		r, _ := next(t, opened(t), o)
		check(t, r, []span{{t0, lostA, v1alpha1.UsageCloseAllocationLost}, {placedB, lostB, v1alpha1.UsageCloseAllocationLost},
			{placedC, lostC, v1alpha1.UsageCloseReleased}})
		if r.EndReason != v1alpha1.UsageEndDeleted || !Settled(r, o, a) {
			t.Errorf("end reason %q", r.EndReason)
		}
	})
	t.Run("upgraded in an outage, an earlier hold not in the list closes at the next start", func(t *testing.T) {
		// A controller before decision 86 kept A's end in holdEndedAt; B's end
		// is the first in the list and setCondition wrote it to holdEndedAt
		// too (pending sets the last end), so A closes at B's start: the gap
		// A..B is billed (docs/follow-ups.md, known edge).
		o := pending(placedC, b)
		r, _ := next(t, opened(t), o)
		check(t, r, []span{{t0, placedB, v1alpha1.UsageCloseAllocationLost}, {placedB, lostB, v1alpha1.UsageCloseAllocationLost},
			{placedC, time.Time{}, ""}})
	})
	t.Run("ending with the attributes unknown leaves a hold unwritten", func(t *testing.T) {
		o := pending(time.Time{}, a, b, c)
		o.Ending, o.EndReason, o.AttrsKnown = true, v1alpha1.UsageEndDeleted, false
		if !Blocked(opened(t), o) {
			t.Error("not blocked: B and C cannot open without the attributes")
		}
		if o.AttrsKnown = true; Blocked(opened(t), o) {
			t.Error("blocked with the attributes known")
		}
		if o.AttrsKnown, o.PendingCloses = false, []Hold{a}; Blocked(opened(t), o) {
			t.Error("blocked when the only hold closes the open interval")
		}
		ended := opened(t)
		ended.Intervals[0].End, ended.EndReason = lostA, v1alpha1.UsageEndDeleted
		if o.PendingCloses = []Hold{a, b, c}; Blocked(ended, o) {
			t.Error("an ended record is blocked: Next writes nothing to it")
		}
	})
	t.Run("empty list with holdEndedAt: decision 78", func(t *testing.T) {
		o := holding(placedB, placedB.Add(time.Minute), redAttrs())
		o.HoldEndedAt = lostA
		r, _ := next(t, opened(t), o)
		check(t, r, []span{{t0, lostA, v1alpha1.UsageCloseAllocationLost}, {placedB, time.Time{}, ""}})
	})
	t.Run("a full record closes its open interval and opens nothing", func(t *testing.T) {
		full := newRecord()
		for i := range MaxIntervals - 1 {
			s := t0.Add(-time.Duration(MaxIntervals-i) * time.Minute)
			full.Intervals = append(full.Intervals, Interval{Attrs: redAttrs(), Start: s, End: s.Add(30 * time.Second),
				CloseReason: v1alpha1.UsageCloseAllocationLost})
		}
		full.Intervals = append(full.Intervals, Interval{Attrs: redAttrs(), Start: t0})
		o := pending(placedC, a, b)
		r, _ := next(t, full, o)
		if len(r.Intervals) != MaxIntervals || !r.Intervals[MaxIntervals-1].End.Equal(lostA) || !r.Full() {
			t.Fatalf("%d intervals, last %+v", len(r.Intervals), r.Intervals[len(r.Intervals)-1])
		}
		if !Settled(r, o, b) {
			t.Error("a hold a full record cannot take is not settled")
		}
	})
	t.Run("an ended record settles everything", func(t *testing.T) {
		ended := opened(t)
		ended.Intervals[0].End, ended.EndReason = lostA, v1alpha1.UsageEndDeleted
		if r, changed := next(t, ended, pending(placedC, a, b)); changed || !Settled(r, pending(placedC, a, b), b) {
			t.Errorf("changed %v", changed)
		}
	})
	t.Run("placed again in the second it was lost", func(t *testing.T) {
		// The new hold starts at the second of the end: its interval is not
		// the lost hold's, and the lost one is not closed twice.
		lost := Hold{Start: t0, End: placedB, Reason: v1alpha1.UsageCloseAllocationLost}
		o := pending(placedB, lost)
		r, _ := next(t, opened(t), o)
		check(t, r, []span{{t0, placedB, v1alpha1.UsageCloseAllocationLost}, {placedB, time.Time{}, ""}})
		if !Settled(r, o, lost) {
			t.Error("not settled")
		}
	})
}

// TestNextCardUnhealthy (decision 85): with billingPauseWhileCardUnhealthy
// the controller reports the hold paused at the stored instant the card
// turned unhealthy (billingPausedAt, kept as HoldEndedAt) and held again from
// its stored recovery: the open interval closes there as CardUnhealthy, the
// next opens at the recovery, and the sick stretch is not billed.
func TestNextCardUnhealthy(t *testing.T) {
	sick := t0.Add(2 * time.Hour)
	recovered := sick.Add(90 * time.Minute)
	released := recovered.Add(2 * time.Hour)
	paused := Observation{Now: sick.Add(time.Minute), HeldSince: sick, HoldEndedAt: sick, Unhealthy: true,
		Attrs: redAttrs(), AttrsKnown: true, GPUSeconds: i64(30)}
	for name, o := range map[string]Observation{
		"from the status": paused,
		"from the pending close": func() Observation {
			p := paused
			p.PendingCloses = []Hold{{Start: t0, End: sick, Reason: v1alpha1.UsageCloseCardUnhealthy}}
			return p
		}(),
		"to the second of the time": func() Observation { p := paused; p.HeldSince = sick.Add(400 * time.Millisecond); return p }(),
	} {
		t.Run(name, func(t *testing.T) {
			r, changed := next(t, opened(t), o)
			if iv := r.Intervals[0]; !changed || len(r.Intervals) != 1 || !iv.End.Equal(sick) || iv.CloseReason != v1alpha1.UsageCloseCardUnhealthy {
				t.Fatalf("changed %v, intervals %+v, want one closed at %v CardUnhealthy", changed, r.Intervals, sick)
			}
		})
	}
	r, _ := next(t, opened(t), paused)
	resumed := holding(recovered, recovered.Add(time.Minute), redAttrs())
	resumed.HoldEndedAt, resumed.Unhealthy = sick, true
	r, changed := next(t, r, resumed)
	if !changed || len(r.Intervals) != 2 || !r.Intervals[1].Start.Equal(recovered) || !r.Intervals[1].Open() {
		t.Fatalf("changed %v, intervals %+v, want a second open from %v", changed, r.Intervals, recovered)
	}
	r, _ = next(t, r, Observation{Now: released, HeldSince: released, HoldEndedAt: released, Released: true})
	if iv := r.Intervals[1]; !iv.End.Equal(released) || iv.CloseReason != v1alpha1.UsageCloseReleased {
		t.Errorf("closed %+v, want %v Released", iv, released)
	}
	if r.Intervals[0].CloseReason != v1alpha1.UsageCloseCardUnhealthy {
		t.Errorf("the first interval changed: %+v", r.Intervals[0])
	}
}

// TestNextCardUnhealthyMissedClose (decision 85): the store refused writes
// across the pause and the recovery, and no pending close is left (a full
// list): the open interval closes at the stored pause, the sick stretch is
// not billed, and the interval is labelled CardUnhealthy.
func TestNextCardUnhealthyMissedClose(t *testing.T) {
	sick := t0.Add(2 * time.Hour)
	recovered := sick.Add(90 * time.Minute)
	t.Run("seen held again from the recovery", func(t *testing.T) {
		o := holding(recovered, recovered.Add(time.Minute), redAttrs())
		o.HoldEndedAt, o.Unhealthy, o.Retaken = sick, true, false
		r, _ := next(t, opened(t), o)
		if len(r.Intervals) != 2 || !r.Intervals[0].End.Equal(sick) || r.Intervals[0].CloseReason != v1alpha1.UsageCloseCardUnhealthy ||
			!r.Intervals[1].Start.Equal(recovered) {
			t.Errorf("intervals %+v, want [t0, %v) CardUnhealthy then open from %v", r.Intervals, sick, recovered)
		}
	})
	t.Run("released while the card was unhealthy", func(t *testing.T) {
		end := recovered.Add(time.Hour)
		o := Observation{Now: end, HeldSince: end, HoldEndedAt: sick, Unhealthy: true, Released: true}
		r, _ := next(t, opened(t), o)
		if len(r.Intervals) != 1 || !r.Intervals[0].End.Equal(sick) || r.Intervals[0].CloseReason != v1alpha1.UsageCloseCardUnhealthy {
			t.Errorf("intervals %+v, want one closed at %v CardUnhealthy", r.Intervals, sick)
		}
	})
}

// TestNextCardUnhealthyFlapsToFull (decision 85): a card that keeps flapping
// opens and closes an interval per recovery; at MaxIntervals the record is
// full and a later hold is not recorded: under-billed, never billed twice.
func TestNextCardUnhealthyFlapsToFull(t *testing.T) {
	r := newRecord()
	start := t0
	var billed time.Duration
	for i := range MaxIntervals + 4 {
		r, _ = next(t, r, holding(start, start.Add(time.Second), redAttrs()))
		sick := start.Add(10 * time.Minute)
		o := Observation{Now: sick.Add(time.Second), HeldSince: sick, HoldEndedAt: sick, Unhealthy: true, Attrs: redAttrs(), AttrsKnown: true,
			PendingCloses: []Hold{{Start: start, End: sick, Reason: v1alpha1.UsageCloseCardUnhealthy}}}
		r, _ = next(t, r, o)
		if i < MaxIntervals {
			billed += 10 * time.Minute
		}
		start = sick.Add(5 * time.Minute)
	}
	if len(r.Intervals) != MaxIntervals || !r.Full() {
		t.Fatalf("%d intervals, full %v", len(r.Intervals), r.Full())
	}
	var got time.Duration
	for i, iv := range r.Intervals {
		if iv.CloseReason != v1alpha1.UsageCloseCardUnhealthy || i > 0 && iv.Start.Before(r.Intervals[i-1].End) {
			t.Fatalf("interval %d %+v", i, iv)
		}
		got += iv.End.Sub(iv.Start)
	}
	if got != billed {
		t.Errorf("billed %v, want %v", got, billed)
	}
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
		o := holding(t0, now, redAttrs(), applied("0.5", now.Add(-time.Hour)))
		o.Attrs.Team = "blue"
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
