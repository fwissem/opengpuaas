package billing

import (
	"fmt"
	"maps"
	"math/big"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestTariffAt: the price in force at t is that of the applied entry with
// the latest effectiveFrom not after t; next is the first one after t.
func TestTariffAt(t *testing.T) {
	now := t0
	entry := func(d time.Duration, gb, card string) v1alpha1.AppliedPriceWeight {
		return v1alpha1.AppliedPriceWeight{
			PriceWeight:   v1alpha1.PriceWeight{From: metav1.NewTime(now.Add(d)), CostPerGBHour: gb, CostPerCardHour: card},
			EffectiveFrom: metav1.NewTime(now.Add(d)),
		}
	}
	tariff := NewTariff([]v1alpha1.AppliedPriceWeight{entry(-time.Hour, "0.5", ""), entry(-2*time.Hour, "0.25", "3"), entry(time.Hour, "1", "")})
	w, next := tariff.At(now, redAttrs())
	if w.PerGBHour == nil || w.PerGBHour.String() != "0.5" || w.PerCardHour != nil || !w.From.Equal(now.Add(-time.Hour)) {
		t.Errorf("weights now = %+v", w)
	}
	if !next.Equal(now.Add(time.Hour)) {
		t.Errorf("next = %s, want %s", next, now.Add(time.Hour))
	}
	w, _ = tariff.At(now.Add(-90*time.Minute), redAttrs())
	if w.PerCardHour == nil || w.PerCardHour.String() != "3" {
		t.Errorf("weights 90 min ago = %+v", w)
	}
	if w, next := tariff.At(now.Add(-3*time.Hour), redAttrs()); w.PerGBHour != nil || !next.Equal(now.Add(-2*time.Hour)) {
		t.Errorf("before every entry: %+v, next %s", w, next)
	}
	if w, next := (&Tariff{}).At(now, redAttrs()); w != (Weights{}) || !next.IsZero() {
		t.Errorf("no price: %+v, next %s", w, next)
	}
}

// TestTariffWithAnUnreadCurrency: a price without a known currency counts only
// below the price before, in the currency of that one, in the list by either
// clock.
func TestTariffWithAnUnreadCurrency(t *testing.T) {
	entry := func(h int, gb, currency string, unread bool) v1alpha1.AppliedPriceWeight {
		at := metav1.NewTime(t0.Add(time.Duration(h) * time.Hour))
		return v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{From: at, CostPerGBHour: gb}, EffectiveFrom: at, Currency: currency, CurrencyUnread: unread}
	}
	type list = []v1alpha1.AppliedPriceWeight
	for name, tc := range map[string]struct {
		node, server list
		want         string // at hour 2
	}{
		"less than before":      {list{entry(0, "1", "EUR", false), entry(1, "0.5", "", true)}, nil, "0.5 EUR"},
		"more than before":      {list{entry(0, "1", "EUR", false), entry(1, "2", "", true)}, nil, "1 EUR"},
		"nothing before":        {list{entry(1, "2", "", true)}, nil, "none"},
		"by the server's clock": {list{entry(0, "5", "EUR", false)}, list{entry(0, "1", "EUR", false), entry(1, "3", "", true)}, "1 EUR"},
		"by the node's clock":   {list{entry(0, "1", "EUR", false), entry(1, "3", "", true)}, list{entry(0, "5", "EUR", false)}, "1 EUR"},
	} {
		pool := &v1alpha1.GPUPool{Status: v1alpha1.GPUPoolStatus{AppliedPricing: tc.node}}
		if tc.server != nil {
			pool.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: tc.server}
		}
		w, _ := PoolTariff(pool).forHolding(Record{Memory: 1 << 30}).At(t0.Add(2*time.Hour), Attrs{})
		got := "none"
		if w.PerGBHour != nil {
			got = w.PerGBHour.String() + " " + w.Currency
		}
		if got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}

// TestTariffWithAnUnreadCurrencyByLevel: an unread price counts for the levels
// that pay less by it, the others keep the price before, by either clock.
func TestTariffWithAnUnreadCurrencyByLevel(t *testing.T) {
	entry := func(h int, gb string, unread bool, gold string) v1alpha1.AppliedPriceWeight {
		at := metav1.NewTime(t0.Add(time.Duration(h) * time.Hour))
		a := v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{From: at, CostPerGBHour: gb}, EffectiveFrom: at, CurrencyUnread: unread}
		if gold != "" {
			a.LevelFactors = []v1alpha1.LevelFactor{{Level: "gold", Factor: gold}}
		}
		return a
	}
	type list = []v1alpha1.AppliedPriceWeight
	for name, tc := range map[string]struct {
		node, server          list
		gold, silver, without string // what an hour costs by level
	}{
		"less for gold alone":       {list{entry(0, "1", false, ""), entry(1, "2", true, "0.1")}, nil, "1/5", "1", "1"},
		"less for all but gold":     {list{entry(0, "1", false, "0.1"), entry(1, "0.5", true, "")}, nil, "1/10", "1/2", "1/2"},
		"more for all":              {list{entry(0, "1", false, "0.1"), entry(1, "2", true, "0.2")}, nil, "1/10", "1", "1"},
		"by the server's list only": {list{entry(0, "9", false, "")}, list{entry(0, "1", false, ""), entry(1, "2", true, "0.1")}, "1/5", "1", "1"},
	} {
		pool := &v1alpha1.GPUPool{Status: v1alpha1.GPUPoolStatus{AppliedPricing: tc.node}}
		if tc.server != nil {
			pool.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: tc.server}
		}
		held := Record{Memory: 1 << 30}
		tariff := PoolTariff(pool).forHolding(held)
		for level, want := range map[string]string{"gold": tc.gold, "silver": tc.silver, "": tc.without} {
			w, _ := tariff.At(t0.Add(2*time.Hour), Attrs{Level: level})
			if got := cost(held, Interval{Attrs: Attrs{Weights: w}}, 3600); got == nil || got.RatString() != want {
				t.Errorf("%s: level %q pays %v, want %s", name, level, got, want)
			}
		}
	}
}

// totalCost is the cost of the closed intervals of r, and their hours
// without a price.
func totalCost(r Record) (sum *big.Rat, unpriced time.Duration) {
	sum = new(big.Rat)
	for _, iv := range r.Intervals {
		if iv.Open() {
			continue
		}
		d := iv.End.Sub(iv.Start)
		if c := cost(r, iv, int64(d/time.Second)); c != nil {
			sum.Add(sum, c)
		} else {
			unpriced += d
		}
	}
	return sum, unpriced
}

// TestNextPricesEachHour: each held hour costs the price of that hour,
// however late the record is written. In each case the store answers at the
// opening and at the end only; hours are counted from t0.
func TestNextPricesEachHour(t *testing.T) {
	h := func(n float64) time.Time { return t0.Add(time.Duration(n * float64(time.Hour))) }
	ended := func(now, end float64, prices ...v1alpha1.AppliedPriceWeight) Observation {
		return Observation{Now: h(now), HeldSince: h(end), HoldEndedAt: h(end), Released: true, Attrs: redAttrs(), AttrsKnown: true,
			Tariff: NewTariff(prices)}
	}
	for _, tc := range []struct {
		name   string
		memory int64
		prices []v1alpha1.AppliedPriceWeight
		late   Observation // the one observation after the opening
		want   string
	}{
		{
			name: "two price dates pass while the store is down", memory: 10,
			prices: []v1alpha1.AppliedPriceWeight{applied("1", h(-1)), applied("2", h(1)), applied("3", h(2))},
			late:   holding(h(0), h(3), redAttrs()), want: "60",
		},
		{
			name: "a hold starts again, then the price changes, before the store answers", memory: 10,
			prices: []v1alpha1.AppliedPriceWeight{applied("1", h(-1)), applied("3", h(2))},
			late: func() Observation {
				o := holding(h(1.5), h(3), redAttrs())
				o.PendingCloses = []Hold{{Start: h(0), End: h(1), Reason: v1alpha1.UsageCloseCardUnhealthy}}
				return o
			}(), want: "45",
		},
		{
			name: "a price change and the release in one outage", memory: 10,
			prices: []v1alpha1.AppliedPriceWeight{applied("1", h(-1)), applied("3", h(1))},
			late: func() Observation {
				o := ended(3, 2)
				o.PendingCloses = []Hold{{Start: h(0), End: h(2), Reason: v1alpha1.UsageCloseReleased}}
				return o
			}(), want: "40",
		},
		{
			name: "a hold the record never opened, across a price date", memory: 10,
			prices: []v1alpha1.AppliedPriceWeight{applied("1", h(-1)), applied("3", h(3))},
			late: func() Observation {
				o := ended(5, 4)
				o.PendingCloses = []Hold{{Start: h(0), End: h(1), Reason: v1alpha1.UsageCloseAllocationLost},
					{Start: h(2), End: h(4), Reason: v1alpha1.UsageCloseReleased}}
				return o
			}(), want: "50",
		},
		{
			name: "a missed close, found when a later hold runs", memory: 10,
			prices: []v1alpha1.AppliedPriceWeight{applied("1", h(-1)), applied("3", h(1))},
			late: func() Observation {
				o := holding(h(3), h(3), redAttrs())
				o.HoldEndedAt = h(2)
				return o
			}(), want: "40",
		},
		{
			name: "an orphan closed when it is found", memory: 20,
			prices: []v1alpha1.AppliedPriceWeight{applied("1", h(-1)), applied("3", h(1))},
			late:   Observation{Now: h(4), Ending: true, EndReason: v1alpha1.UsageEndOrphaned}, want: "200",
		},
		{
			name: "the last close while the namespace cannot be read", memory: 20,
			prices: []v1alpha1.AppliedPriceWeight{applied("1", h(-1)), applied("3", h(1))},
			late: Observation{Now: h(4), HeldSince: h(3), HoldEndedAt: h(3), Released: true, Ending: true,
				EndReason: v1alpha1.UsageEndDeleted}, want: "140",
		},
		{
			name: "a price dated at the end prices nothing", memory: 10,
			prices: []v1alpha1.AppliedPriceWeight{applied("1", h(-1)), applied("3", h(2))},
			late:   ended(3, 2), want: "20",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRecord()
			r.Memory = tc.memory * gi
			r, _ = next(t, r, holding(h(0), h(0), redAttrs(), tc.prices...))
			o := tc.late
			o.Tariff = NewTariff(tc.prices)
			r, _ = next(t, r, o)
			if n := len(r.Intervals); r.Intervals[n-1].Open() { // end the running hold now
				r, _ = next(t, r, Observation{Now: o.Now, HeldSince: o.Now, Released: true, Tariff: o.Tariff})
			}
			if got, unpriced := totalCost(r); got.Cmp(rat(t, tc.want)) != 0 || unpriced != 0 {
				t.Errorf("cost %s with %s unpriced, want %s: %+v", got.FloatString(2), unpriced, tc.want, r.Intervals)
			}
			for i, iv := range r.Intervals {
				if !iv.End.After(iv.Start) && iv.CloseReason == v1alpha1.UsageClosePriceChanged || i > 0 && iv.Start.Before(r.Intervals[i-1].End) {
					t.Errorf("interval %d %+v", i, iv)
				}
			}
		})
	}
}

// TestNextPriceEdges: what the prices do to an open interval besides a new
// price in time order.
func TestNextPriceEdges(t *testing.T) {
	hour := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Hour) }
	price1 := applied("1", hour(-1))
	open := func(t *testing.T, prices ...v1alpha1.AppliedPriceWeight) Record {
		t.Helper()
		r, _ := next(t, newRecord(), holding(t0, t0, redAttrs(), prices...))
		return r
	}
	t.Run("prices not read: nothing opens, splits, closes or ends", func(t *testing.T) {
		unread := holding(t0, hour(3), redAttrs())
		unread.Attrs.Team, unread.Tariff = "blue", nil
		if r, changed := Next(newRecord(), unread); changed || len(r.Intervals) != 0 {
			t.Errorf("opened %+v", r.Intervals)
		}
		r := open(t, applied("1", hour(-1)))
		ending := Observation{Now: hour(3), HeldSince: hour(2), Released: true, Ending: true, EndReason: v1alpha1.UsageEndDeleted,
			PendingCloses: []Hold{{Start: t0, End: hour(2), Reason: v1alpha1.UsageCloseReleased}}}
		for name, o := range map[string]Observation{"split": unread, "end": ending} {
			if got, changed := Next(r, o); changed || !reflect.DeepEqual(got, r) {
				t.Errorf("%s: %+v", name, got)
			}
		}
		if Settled(r, ending, ending.PendingCloses[0]) {
			t.Error("the end of the hold is settled before the record shows it")
		}
	})
	t.Run("a price dated in the second it is seen, or in the second of the end", func(t *testing.T) {
		prices := []v1alpha1.AppliedPriceWeight{price1, applied("2", hour(1))}
		r, _ := next(t, open(t, prices...), holding(t0, hour(1), redAttrs(), prices...))
		if len(r.Intervals) != 2 || !r.Intervals[1].Start.Equal(hour(1)) || gbPrice(r.Intervals[1]) != "2" {
			t.Errorf("seen: %+v, want the new price from its second", r.Intervals)
		}
		r, _ = next(t, open(t, prices...), Observation{Now: hour(2), HeldSince: hour(1), Released: true, Tariff: NewTariff(prices)})
		if len(r.Intervals) != 1 || !r.Intervals[0].End.Equal(hour(1)) || r.Intervals[0].CloseReason != v1alpha1.UsageCloseReleased {
			t.Errorf("ended: %+v, want one interval, Released", r.Intervals)
		}
	})
	t.Run("a price never goes back", func(t *testing.T) {
		r := open(t, applied("1", hour(-2)), applied("2", hour(-1)))
		// A stale read of the pool, and a clock behind the price in force.
		stale := holding(t0, hour(1), redAttrs(), applied("1", hour(-2)))
		behind := holding(t0, hour(-2), redAttrs(), applied("2", hour(-1)))
		for name, o := range map[string]Observation{"stale": stale, "behind": behind} {
			if got, changed := next(t, r, o); changed || gbPrice(got.Intervals[0]) != "2" {
				t.Errorf("%s: %+v", name, got.Intervals)
			}
		}
	})
	t.Run("the pool is gone: unpriced from now, never before", func(t *testing.T) {
		for name, prices := range map[string][]v1alpha1.AppliedPriceWeight{
			"no pool": nil, "made again with a later price": {applied("5", hour(4))},
		} {
			r, _ := next(t, open(t, applied("1", hour(-1))), holding(t0, hour(2), redAttrs(), prices...))
			if len(r.Intervals) != 2 || !r.Intervals[0].End.Equal(hour(2)) || gbPrice(r.Intervals[0]) != "1" || gbPrice(r.Intervals[1]) != "none" {
				t.Errorf("%s: %+v", name, r.Intervals)
			}
		}
	})
	t.Run("a new price splits while the namespace cannot be read", func(t *testing.T) {
		prices := []v1alpha1.AppliedPriceWeight{applied("1", hour(-1)), applied("3", hour(1))}
		o := holding(t0, hour(2), Attrs{Kind: v1alpha1.KindTimed}, prices...)
		o.AttrsKnown = false
		r, _ := next(t, open(t, prices...), o)
		if len(r.Intervals) != 2 || !r.Intervals[1].Start.Equal(hour(1)) || r.Intervals[1].Team != "red" || gbPrice(r.Intervals[1]) != "3" {
			t.Errorf("intervals %+v", r.Intervals)
		}
		// A Lifetime activated before the price waits for the namespace, as
		// without prices, and the price with it: both keep their own time.
		o.Attrs.Kind, o.KindSince = v1alpha1.KindLifetime, t0.Add(30*time.Minute)
		if got, changed := next(t, open(t, prices...), o); changed {
			t.Errorf("split before the activation is known: %+v", got.Intervals)
		}
		o.Attrs, o.AttrsKnown = redAttrs(), true
		o.Attrs.Kind = v1alpha1.KindLifetime
		r, _ = next(t, open(t, prices...), o)
		if len(r.Intervals) != 3 || !r.Intervals[1].Start.Equal(o.KindSince) || !r.Intervals[2].Start.Equal(hour(1)) {
			t.Errorf("intervals %+v", r.Intervals)
		}
	})
	t.Run("a record short of room keeps its price to the end", func(t *testing.T) {
		r := newRecord()
		for i := range MaxIntervals - 3 {
			s := t0.Add(-time.Duration(MaxIntervals-i) * time.Minute)
			r.Intervals = append(r.Intervals, Interval{Attrs: redAttrs(), Start: s, End: s.Add(30 * time.Second),
				CloseReason: v1alpha1.UsageCloseAllocationLost})
		}
		r, _ = next(t, r, holding(t0, t0, redAttrs()))
		prices := []v1alpha1.AppliedPriceWeight{applied("1", hour(1)), applied("2", hour(2)), applied("3", hour(3))}
		r, _ = next(t, r, Observation{Now: hour(5), HeldSince: hour(4), Released: true, Tariff: NewTariff(prices)})
		last := r.Intervals[len(r.Intervals)-1]
		if len(r.Intervals) != MaxIntervals-1 || gbPrice(last) != "1" || !last.End.Equal(hour(4)) || last.CloseReason != v1alpha1.UsageCloseSplitsExhausted {
			t.Errorf("%d intervals, last %+v", len(r.Intervals), last)
		}
	})
}

// priceWorld is a reservation in a pool with dated prices: a random history
// in whole hours from t0, whose cost is known apart from the record.
type priceWorld struct {
	prices  []v1alpha1.AppliedPriceWeight
	holds   [][2]int // [start, end), at most to end
	answers []bool   // by hour: the store takes a write
	nsKnown []bool   // by hour: the namespace is read
	levels  []string // by hour, the end included: the level of the namespace
	teams   []string // by hour, the end included: its team
	// discounts are those of each team, in time order.
	discounts map[string][]v1alpha1.AppliedTeamDiscount
	end       int
}

func (w priceWorld) hour(n int) time.Time { return t0.Add(time.Duration(n) * time.Hour) }

func randomPriceWorld(rng *rand.Rand) priceWorld {
	w := priceWorld{end: 24}
	at := -4 + rng.IntN(8) // hours before the first price are unpriced
	for range 1 + rng.IntN(6) {
		p := in([]string{"", "EUR", "USD"}[rng.IntN(3)], fmt.Sprint(1+rng.IntN(9)), w.hour(at))
		for _, level := range []string{"default", "gold"} {
			if f := rng.IntN(5); f < 4 {
				p = withFactor(p, level, []string{"0", "0.5", "1", "3"}[f])
			}
		}
		w.prices = append(w.prices, p)
		at += 1 + rng.IntN(7)
	}
	labels := func(names ...string) (byHour []string) {
		for now := rng.IntN(len(names)); len(byHour) <= w.end; {
			byHour = append(byHour, names[now])
			if rng.IntN(8) == 0 {
				now = rng.IntN(len(names))
			}
		}
		return byHour
	}
	w.levels, w.teams = labels("default", "gold", ""), labels("red", "blue", "green")
	w.discounts = map[string][]v1alpha1.AppliedTeamDiscount{}
	for _, team := range []string{"red", "blue"} {
		at := -4 + rng.IntN(8)
		for range rng.IntN(5) {
			w.discounts[team] = append(w.discounts[team], off([]string{"0", "12.5", "50", "100"}[rng.IntN(4)], w.hour(at)))
			at += 1 + rng.IntN(7)
		}
	}
	for range w.end {
		w.answers = append(w.answers, rng.IntN(4) == 0)
		w.nsKnown = append(w.nsKnown, rng.IntN(4) != 0)
	}
	for x := rng.IntN(3); x < 20; {
		h := [2]int{x, min(x+1+rng.IntN(9), w.end)}
		w.holds = append(w.holds, h)
		x = h[1] + 1 + rng.IntN(3)
	}
	return w
}

// observe is the reservation at hour now, with the ends of pending.
func (w priceWorld) observe(now int, pending []Hold) Observation {
	o := Observation{Now: w.hour(now), AttrsKnown: now == w.end || w.nsKnown[now], Tariff: NewTariff(w.prices), PendingCloses: pending}
	if o.Attrs = (Attrs{Kind: v1alpha1.KindTimed}); o.AttrsKnown {
		o.Attrs = levelAttrs(w.levels[now])
		o.Attrs.Team = w.teams[now]
	}
	for _, team := range []string{"red", "blue", "green"} {
		o.Tariff.SetDiscounts(team, time.Time{}, w.discounts[team])
	}
	for _, h := range w.holds {
		if h[0] <= now {
			o.Holding, o.HeldSince = h[1] > now, w.hour(h[0])
		}
		if h[1] <= now {
			o.HeldSince, o.HoldEndedAt = w.hour(h[1]), w.hour(h[1])
		}
	}
	if now == w.end {
		o.Ending, o.EndReason = true, v1alpha1.UsageEndDeleted
	}
	return o
}

// record is the record the controller would leave: written when the store
// answers, and at the end.
func (w priceWorld) record(t *testing.T) Record {
	t.Helper()
	r := newRecord()
	var pending []Hold
	for now := 0; now <= w.end; now++ {
		for _, h := range w.holds {
			if h[1] == now {
				pending = append(pending, Hold{Start: w.hour(h[0]), End: w.hour(now), Reason: v1alpha1.UsageCloseAllocationLost})
			}
		}
		if now < w.end && !w.answers[now] {
			continue
		}
		o := w.observe(now, pending)
		n, _ := next(t, r, o)
		for i, iv := range r.Intervals {
			if !iv.Open() && !reflect.DeepEqual(iv, n.Intervals[i]) {
				t.Fatalf("hour %d rewrites the closed interval %+v as %+v", now, iv, n.Intervals[i])
			}
		}
		r = stored(t, n)
		if !reflect.DeepEqual(r.Intervals, n.Intervals) {
			t.Fatalf("hour %d: read back %+v, want %+v", now, r.Intervals, n.Intervals)
		}
		if _, changed := Next(r, o); changed {
			t.Fatalf("hour %d: the record read back is written again: %+v", now, r.Intervals)
		}
		pending = slices.DeleteFunc(slices.Clone(pending), func(h Hold) bool { return Settled(r, o, h) })
	}
	return r
}

// seen is the hour whose labels hour x of a hold from start is billed with:
// the last one at which they were written, or the first one after when the
// hold was not in the record yet. Labels have no stored time of their own.
func (w priceWorld) seen(start, x int) int {
	written := func(k int) bool { return k == w.end || w.answers[k] && w.nsKnown[k] }
	for k := x; k >= start; k-- {
		if written(k) {
			return k
		}
	}
	for k := x + 1; ; k++ {
		if written(k) {
			return k
		}
	}
}

// cost is the cost by definition, by currency, and the held hours without a
// price.
func (w priceWorld) cost() (sums map[string]*big.Rat, unpriced time.Duration) {
	sums = map[string]*big.Rat{}
	for _, h := range w.holds {
		for x := h[0]; x < h[1]; x++ {
			amount, currency := new(big.Rat), ""
			for _, p := range w.prices { // in time order
				if p.EffectiveFrom.After(w.hour(x)) {
					continue
				}
				amount.SetString(p.CostPerGBHour)
				currency = p.Currency
				for _, f := range p.LevelFactors {
					if f.Level == w.levels[w.seen(h[0], x)] {
						factor, _ := new(big.Rat).SetString(f.Factor)
						amount.Mul(amount, factor)
					}
				}
			}
			if w.prices[0].EffectiveFrom.After(w.hour(x)) {
				unpriced += time.Hour
				continue
			}
			left := big.NewRat(1, 1)
			for _, d := range w.discounts[w.teams[w.seen(h[0], x)]] { // in time order
				if !d.EffectiveFrom.After(w.hour(x)) {
					percent, _ := new(big.Rat).SetString(d.Percent)
					left.Sub(big.NewRat(1, 1), percent.Mul(percent, big.NewRat(1, 100)))
				}
			}
			if sums[currency] == nil {
				sums[currency] = new(big.Rat)
			}
			sums[currency].Add(sums[currency], amount.Mul(amount.Mul(amount, left), big.NewRat(20, 1)))
		}
	}
	return sums, unpriced
}

// reported is what the reports of r say: its amounts by currency, and its
// hours without a price.
func reported(r Record, now time.Time) (sums map[string]*big.Rat, unpriced time.Duration) {
	l := NewLine(Key{})
	for m := MonthOf(r.Intervals[0].Start); m.Start().Before(now); m = MonthOf(m.End()) {
		for _, x := range Figures([]Record{r}, m, now, nil) {
			l.Add(x)
		}
	}
	sums = map[string]*big.Rat{}
	maps.Copy(sums, l.Amounts)
	if l.Cost != nil {
		sums[""] = l.Cost
	}
	secs := new(big.Int).Quo(l.UnpricedByteSeconds, big.NewInt(r.Memory))
	return sums, time.Duration(secs.Int64()) * time.Second
}

func sameAmounts(a, b map[string]*big.Rat) bool {
	return maps.EqualFunc(a, b, func(x, y *big.Rat) bool { return x.Cmp(y) == 0 })
}

// TestNextPricesRandomWorlds: whatever the holds, the prices and the hours
// the store or the namespace could not be read, the record costs what each
// held hour cost, its closed intervals never change and an observation seen
// twice writes once.
func TestNextPricesRandomWorlds(t *testing.T) {
	for seed := range uint64(3000) {
		w := randomPriceWorld(rand.New(rand.NewPCG(seed, 1))) //nolint:gosec // G404: a reproducible test world, no secret
		r := w.record(t)
		got, unpriced := reported(r, w.hour(w.end))
		if want, free := w.cost(); !sameAmounts(got, want) || unpriced != free || !r.Ended() {
			t.Fatalf("seed %d: cost %v with %s unpriced, want %v with %s: %+v\n%+v", seed, got, unpriced, want, free, w, r.Intervals)
		}
	}
}

// TestLowerOfTwoPlans: of the prices by two clocks each hour has the one by
// which the holding pays less, against every hour of random lists: slices, and
// cards with and without a card price, at each level. No price is the least.
func TestLowerOfTwoPlans(t *testing.T) {
	hour := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Hour) }
	for seed := range uint64(300) {
		rng := rand.New(rand.NewPCG(seed, 23)) //nolint:gosec // G404: a reproducible test world, no secret
		plan := func() (list []v1alpha1.AppliedPriceWeight) {
			for h := rng.IntN(20); h < 60 && rng.IntN(8) != 0; h += 1 + rng.IntN(20) {
				p := v1alpha1.AppliedPriceWeight{EffectiveFrom: metav1.NewTime(hour(h))}
				if rng.IntN(5) != 0 {
					p.CostPerGBHour = fmt.Sprint(rng.IntN(5))
				}
				if p.CostPerGBHour == "" || rng.IntN(2) == 0 {
					p.CostPerCardHour = fmt.Sprint(rng.IntN(100))
				}
				if rng.IntN(2) == 0 {
					p = withFactor(p, []string{"gold", "silver"}[rng.IntN(2)], fmt.Sprint(rng.IntN(4)))
				}
				list = append(list, p)
			}
			return list
		}
		a, b := plan(), plan()
		pool := &v1alpha1.GPUPool{Status: v1alpha1.GPUPoolStatus{AppliedPricing: a, PricingByServerClock: &v1alpha1.PricingByClock{Applied: b}}}
		for _, held := range []Record{{Memory: gi}, {Memory: 20 * gi, Cards: 1}, {Memory: 160 * gi, Cards: 2}} {
			costAt := func(w Weights) string { return decimal(cost(held, Interval{Attrs: Attrs{Weights: w}}, 3600)) }
			one := PoolTariff(pool).forHolding(held)
			for h := range 70 {
				level := Attrs{Level: []string{"default", "gold", "silver"}[rng.IntN(3)]}
				x, _ := NewTariff(a).At(hour(h), level)
				y, _ := NewTariff(b).At(hour(h), level)
				got, _ := one.At(hour(h), level)
				want := costAt(x)
				if w := costAt(y); w == "" || want != "" && rat(t, w).Cmp(rat(t, want)) < 0 {
					want = w
				}
				if costAt(got) != want {
					t.Fatalf("seed %d, hour %d, %d cards: %q, want %q of %q and %q", seed, h, held.Cards, costAt(got), want, costAt(x), costAt(y))
				}
				if _, next := PoolTariff(pool).At(hour(h), level); !next.Equal(nextDate(hour(h), a, b)) {
					t.Fatalf("seed %d, hour %d: looks again at %s, want %s", seed, h, next, nextDate(hour(h), a, b))
				}
			}
		}
	}
	eurs, usds := []v1alpha1.AppliedPriceWeight{eur("5", hour(1))}, []v1alpha1.AppliedPriceWeight{in("USD", "1", hour(3))}
	pool := &v1alpha1.GPUPool{Status: v1alpha1.GPUPoolStatus{AppliedPricing: append(slices.Clone(eurs), usds...), PricingByServerClock: &v1alpha1.PricingByClock{Applied: eurs}}}
	if w, _ := PoolTariff(pool).forHolding(Record{Memory: gi}).At(hour(9), Attrs{}); w.Currency != "EUR" {
		t.Errorf("of 5 EUR and 1 USD: %+v, want the older price", w)
	}
}

// nextDate is the first date of the lists after at; zero: none.
func nextDate(at time.Time, lists ...[]v1alpha1.AppliedPriceWeight) (next time.Time) {
	for _, l := range lists {
		for _, p := range l {
			if d := p.EffectiveFrom.UTC(); d.After(at) && (next.IsZero() || d.Before(next)) {
				next = d
			}
		}
	}
	return next
}
