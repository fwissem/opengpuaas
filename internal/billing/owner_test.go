package billing

import (
	"fmt"
	"math/big"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestOwnersPayTheirOwnHours: a namespace moves between two teams and two
// levels, prices and discounts change and a GPUTeam goes, while one clock is
// hours wrong now and then. No team pays more than its own hours cost, each at
// its own price; with right clocks it pays exactly that. The GPUTeam does not
// go within the error of the clock after a date of its discounts: that one is
// lost with it, as in an outage (known limit).
func TestOwnersPayTheirOwnHours(t *testing.T) {
	const start, end = 2, 58
	wrong := 0
	for seed := range uint64(1000) {
		rng := rand.New(rand.NewPCG(seed, 17)) //nolint:gosec // G404: a reproducible test world, no secret
		right := seed%4 == 0
		var prices []v1alpha1.AppliedPriceWeight
		cost := map[int][2]int{} // by the hour of a price: that, and the factor of gold
		for h := -1; h < end; h += 1 + rng.IntN(20) {
			gb, gold := rng.IntN(9), 1+rng.IntN(3)
			cost[h] = [2]int{gb, gold}
			prices = append(prices, withFactor(eur(fmt.Sprint(gb), discountHour(float64(h))), "gold", fmt.Sprint(gold)))
		}
		off10 := map[string]map[int]int{"red": {}, "blue": {}} // tenths off, by hour
		applied := map[string][]v1alpha1.AppliedTeamDiscount{}
		for team, off10s := range off10 {
			for h := rng.IntN(20) - 1; h < end; h += 1 + rng.IntN(20) {
				off10s[h] = rng.IntN(11)
				applied[team] = append(applied[team], off(fmt.Sprint(10*off10s[h]), discountHour(float64(h))))
			}
		}
		goes, gone := start+rng.IntN(120), false // the GPUTeam of red
		// last is the value of the latest hour not after h.
		last := func(m map[int]int, h int) (v int) {
			for ; h >= -1; h-- {
				if v, ok := m[h]; ok {
					return v
				}
			}
			return 0
		}
		r, team, level, node := newRecord(), "red", "default", time.Duration(0)
		r.Memory = gi
		owed := map[string]int64{} // in tenths
		for h := start; h <= end; h++ {
			if rng.IntN(12) == 0 {
				team = []string{"red", "blue"}[rng.IntN(2)]
			}
			if rng.IntN(12) == 0 {
				level = []string{"default", "gold"}[rng.IntN(2)]
			}
			if !right && rng.IntN(6) == 0 {
				node = []time.Duration{0, 3 * time.Hour, -3 * time.Hour, 11 * time.Hour, -11 * time.Hour}[rng.IntN(5)]
			}
			if h == end {
				node = 0
			}
			a := teamAttrs(team)
			a.Level = level
			now := discountHour(float64(h))
			o := holding(discountHour(start), now.Add(min(node, 0)), a, prices...)
			if node != 0 {
				o.NowLatest = now.Add(max(node, 0))
				wrong++
			}
			quiet := true
			for d := h; d > h-12; d-- {
				_, dated := off10["red"][d]
				quiet = quiet && !dated
			}
			gone = gone || h >= goes && quiet
			for _, name := range []string{"red", "blue"} {
				ds := applied[name]
				if name == "red" && gone {
					ds = nil
				}
				o.Tariff.SetDiscounts(name, time.Time{}, ds)
			}
			if h == end {
				o.Holding, o.Released, o.HeldSince = false, true, now
			}
			r, _ = next(t, r, o)
			if h < end {
				at := h
				for _, ok := cost[at]; !ok; _, ok = cost[at] {
					at--
				}
				price := cost[at][0]
				if level == "gold" {
					price *= cost[at][1]
				}
				less := last(off10[team], h)
				if team == "red" && gone {
					less = 0
				}
				owed[team] += int64(price * (10 - less))
			}
		}
		for _, l := range Figures([]Record{r}, MonthOf(t0), discountHour(end), func(k Key) Key { return Key{Team: k.Team} }) {
			paid, own := l.Amounts["EUR"], big.NewRat(owed[l.Team], 10)
			if paid == nil {
				paid = new(big.Rat)
			}
			if c := paid.Cmp(own); c > 0 || right && c != 0 {
				t.Fatalf("seed %d: %s pays %s, its own hours cost %s: %+v", seed, l.Team, decimal(paid), decimal(own), r.Intervals)
			}
		}
	}
	if wrong < 5000 {
		t.Errorf("only %d looks with a wrong clock", wrong)
	}
}
