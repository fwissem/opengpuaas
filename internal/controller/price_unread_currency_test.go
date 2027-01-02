package controller

import (
	"context"
	"fmt"
	"math/big"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// currencyPool is a clockedPool whose currency cannot always be read, and the
// records of a slice and of a card that are held on it, written at each pass.
type currencyPool struct {
	*clockedPool
	unread  bool
	level   string // of the namespace
	records [2]billing.Record
}

func newCurrencyPool(t *testing.T, prices ...v1alpha1.PriceWeight) *currencyPool {
	u := &currencyPool{clockedPool: newClockedPool(t, prices...), records: [2]billing.Record{aSlice, aCard}}
	u.restart()
	return u
}

// restart is a new process of the controller: only the cluster is left.
func (u *currencyPool) restart() {
	u.p = u.publisher(u.s)
	u.p.currency = func(context.Context) (string, bool) { return "", !u.unread }
}

// write is a pass at now, and the records brought up to it.
func (u *currencyPool) write(from, now time.Time) {
	u.pass(now)
	for i := range u.records {
		u.records[i], _ = billing.Next(u.records[i], billing.Observation{Now: now, Holding: true, HeldSince: from, AttrsKnown: true,
			Attrs: billing.Attrs{Team: "red", Level: u.level, Kind: v1alpha1.KindTimed}, Tariff: billing.PoolTariff(u.s.pool)})
	}
}

// written is what the records say that the slice and the card cost up to now.
func (u *currencyPool) written(now time.Time) (costs [2]float64) {
	u.t.Helper()
	for i, r := range u.records {
		if len(r.Intervals) == 0 || !now.After(r.Intervals[0].Start) {
			continue // no hour yet
		}
		for _, line := range billing.Figures([]billing.Record{r}, billing.MonthOf(now), now, nil) { // one for each level
			if line.Cost != nil {
				v, _ := line.Cost.Float64()
				costs[i] += v
			}
		}
	}
	return costs
}

// TestPriceEditedWhileTheCurrencyIsUnread: a hold from 08:00 to 20:00; the
// prices are edited at 12:00 (and at 14:00), while the currency cannot be read
// until 16:00. No bill is higher than with a currency that can be read, the
// edit counts once it can, and a restart of the controller changes nothing. A
// record written each hour, one written at the end and the estimate of the whole
// hold say the same; so does the estimate of a day at each hour.
func TestPriceEditedWhileTheCurrencyIsUnread(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	price := func(h int, gb string, card ...string) v1alpha1.PriceWeight {
		p := v1alpha1.PriceWeight{From: metav1.NewTime(hour(h)), CostPerGBHour: gb}
		if len(card) > 0 {
			p.CostPerCardHour = card[0]
		}
		return p
	}
	type list = []v1alpha1.PriceWeight
	old, rise, cut := price(-9, "1"), price(13, "3"), price(13, "0.5")
	for _, tc := range []struct {
		name           string
		before, edited list
		again          list // the prices from 14:00, if edited again
		card           bool
		want, readable float64 // the bill, and with a currency that can be read
	}{
		{"a rise made smaller", list{old, rise}, list{old, price(13, "2")}, nil, false, 16, 19},
		{"a rise made larger", list{old, rise}, list{old, price(13, "5")}, nil, false, 28, 40},
		{"a rise made a cut", list{old, rise}, list{old, cut}, nil, false, 8.5, 8.5},
		{"a rise withdrawn", list{old, rise}, list{old}, nil, false, 12, 12},
		{"a rise moved to 15:00", list{old, rise}, list{old, price(15, "3")}, nil, false, 20, 22},
		{"a rise moved to 17:00", list{old, rise}, list{old, price(17, "3")}, nil, false, 18, 18},
		{"a cut made larger", list{old, cut}, list{old, price(13, "0.4")}, nil, false, 7.8, 7.8},
		{"a cut made a rise", list{old, cut}, list{old, rise}, nil, false, 20, 26},
		{"a cut moved to 15:00", list{old, cut}, list{old, price(15, "0.5")}, nil, false, 9.5, 9.5},
		{"a new cut", list{old}, list{old, cut}, nil, false, 8.5, 8.5},
		{"a new rise dated in the past", list{old}, list{old, price(6, "3")}, nil, false, 20, 28},
		{"a first price", nil, list{rise}, nil, false, 12, 21},
		{"a later price takes over before the currency is read", list{old, rise, price(15, "2")}, list{old, price(13, "5"), price(15, "2")}, nil, false, 17, 25},
		{"edited again once in force", list{old, rise}, list{old, price(13, "2")}, list{old, price(13, "9")}, false, 16, 19},
		{"withdrawn once in force", list{old, rise}, list{old, price(13, "2")}, list{old}, false, 16, 19},
		{"a card, more by the GB and less by the card", list{price(-9, "1", "10"), price(13, "3", "30")}, list{price(-9, "1", "10"), price(13, "2", "5")}, nil, true, 85, 85},
		{"a card without a card price any more", list{price(-9, "1", "10"), price(13, "3", "30")}, list{price(-9, "1", "10"), price(13, "0.1")}, nil, true, 64, 64},
	} {
		for _, restarts := range []bool{false, true} {
			run := func(unread bool) (atOnce, hourly float64) {
				u := newCurrencyPool(t, tc.before...)
				held, i := aSlice, 0
				if tc.card {
					held, i = aCard, 1
				}
				u.pass(hour(7))
				for h := 8; h <= 20; h++ {
					switch {
					case h == 12:
						u.edit(tc.edited)
					case h == 14 && tc.again != nil:
						u.edit(tc.again)
					}
					u.unread = unread && h >= 12 && h < 16
					if restarts && h >= 12 {
						u.restart()
					}
					u.write(hour(8), hour(h))
				}
				if c := u.s.pool.Status.PricingByServerClock; c != nil {
					t.Errorf("%s: two lists by clocks that agree: %+v", tc.name, c)
				}
				tariff := billing.PoolTariff(u.s.pool)
				hold, attrs := billing.Holding{Memory: held.Memory, Cards: held.Cards}, billing.Attrs{Team: "red", Kind: v1alpha1.KindTimed}
				bill, estimate := u.bill(held, hour(8), hour(20)), new(big.Rat)
				if e := tariff.Estimate(hold, attrs, hour(8), hour(20)); e.Amounts[""] != nil {
					estimate = e.Amounts[""]
				}
				if got, _ := estimate.Float64(); got != bill {
					t.Errorf("%s, unread %v: estimate %g, bill %g", tc.name, unread, got, bill)
				}
				for h := 8; h < 20; h++ {
					var day float64
					if a := tariff.Day(hold, attrs, hour(h)).Amounts[""]; a != nil {
						day, _ = new(big.Rat).Quo(a, big.NewRat(24, 1)).Float64()
					}
					if got := u.bill(held, hour(h), hour(h+1)); got != day {
						t.Errorf("%s, unread %v: an hour of the day from %d:00 is %g, its bill %g", tc.name, unread, h, day, got)
					}
				}
				return bill, u.written(hour(20))[i]
			}
			if got, hourly := run(false); got != tc.readable || hourly != tc.readable {
				t.Errorf("%s, restarts %v: bill %g, written each hour %g with a currency that is read, want %g", tc.name, restarts, got, hourly, tc.readable)
			}
			if got, hourly := run(true); got != tc.want || hourly != tc.want {
				t.Errorf("%s, restarts %v: bill %g, written each hour %g, want %g; with a currency that is read %g", tc.name, restarts, got, hourly, tc.want, tc.readable)
			}
		}
	}
}

// TestUnreadCurrencyWorlds is that for random changes over 60 hours, of the
// service level of the namespace too, with one of the clocks wrong now and then
// in every other world, in half of these with a currency always read: no record of a slice
// or a card, and no hour of the lists at the end, costs more than with a
// currency that can always be read and clocks that are right. Once all is
// known the next hours cost the same.
func TestUnreadCurrencyWorlds(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	lower := 0
	for seed := range uint64(100) {
		rng := rand.New(rand.NewPCG(seed, 13)) //nolint:gosec // G404: a reproducible test world, no secret
		u, right := newCurrencyPool(t), newCurrencyPool(t)
		for h := range 60 {
			if seed%2 == 0 && rng.IntN(6) == 0 {
				u.node = []time.Duration{0, 3 * time.Hour, -3 * time.Hour}[rng.IntN(3)]
			}
			if rng.IntN(6) == 0 {
				u.level = []string{"gold", "default"}[rng.IntN(2)]
				right.level = u.level
			}
			if rng.IntN(4) == 0 && seed%4 != 0 {
				u.unread = !u.unread
			}
			if rng.IntN(5) == 0 {
				u.restart()
			}
			spec := slices.Clone(u.s.pool.Spec.Pricing)
			p := v1alpha1.PriceWeight{From: metav1.NewTime(hour(h + rng.IntN(24) - 6)), CostPerGBHour: fmt.Sprint(rng.IntN(5))}
			if rng.IntN(2) == 0 {
				p.CostPerCardHour = fmt.Sprint(rng.IntN(80))
			}
			if f := rng.IntN(5); f < 4 {
				p.LevelFactors = factors("gold", []string{"0", "0.5", "2", "3"}[f])
			}
			i := rng.IntN(len(spec) + 1)
			switch n := rng.IntN(8); {
			case n < 2 && !slices.ContainsFunc(spec, func(q v1alpha1.PriceWeight) bool { return q.From.Equal(&p.From) }):
				spec = append(spec, p)
			case n == 2 && i < len(spec):
				p.From = spec[i].From
				spec[i] = p
			case n == 3 && i < len(spec):
				spec = slices.Delete(spec, i, i+1)
			}
			u.edit(spec)
			right.edit(slices.Clone(spec))
			u.write(hour(0), hour(h))
			right.write(hour(0), hour(h))
			got, most := u.written(hour(h)), right.written(hour(h))
			for i := range got {
				if got[i] > most[i] {
					t.Fatalf("seed %d, at %d: record %d says %g, with a currency that is read %g; %+v, right %+v", seed, h, i, got[i], most[i],
						u.s.pool.Status.AppliedPricing, right.s.pool.Status.AppliedPricing)
				}
				if got[i] < most[i] {
					lower++
				}
			}
		}
		u.unread, u.twoClocks = false, twoClocks{now: u.now}
		u.pass(hour(60))
		right.pass(hour(60))
		for at := range 90 {
			from := hour(at).Add(2 * time.Minute)
			for _, held := range []billing.Record{aSlice, aCard} {
				got, most := u.bill(held, from, from.Add(time.Hour)), right.bill(held, from, from.Add(time.Hour))
				if got > most || seed%2 == 1 && at >= 60 && got != most {
					t.Fatalf("seed %d: the hour %d costs %g, with a currency that is read %g; %+v, by the server %+v, right %+v", seed, at, got, most,
						u.s.pool.Status.AppliedPricing, u.s.pool.Status.PricingByServerClock, right.s.pool.Status.AppliedPricing)
				}
			}
		}
	}
	if lower < 300 {
		t.Errorf("only %d hours at which a record says less", lower)
	}
}
