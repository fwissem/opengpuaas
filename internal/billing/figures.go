package billing

import (
	"cmp"
	"math/big"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// A GB-hour is a GiB held for an hour, as the portal writes 20Gi as
// "20 GB".
var (
	bytesPerGB   = big.NewInt(1 << 30)
	secondsPerH  = big.NewInt(3600)
	byteSecPerGB = new(big.Int).Mul(bytesPerGB, secondsPerH)
	weightDenom  = big.NewInt(weightScale)
)

// Key is what figures are grouped by; a group function zeroes the fields
// it does not group on. Size is what a reservation holds, its
// paused cards too.
type Key struct {
	Team, Organisation, Level, Namespace, Pool, Model, Kind string
	Size                                                    Holding
}

// Line is the figures of one key, exact.
type Line struct {
	Key
	ByteSeconds *big.Int // reserved bytes x seconds
	CardSeconds *big.Int
	// Cost is the cost units, over the intervals priced in them; nil: none.
	// Amounts are the money, by currency, over the intervals priced in it:
	// two currencies are never added. nil: none.
	Cost                *big.Rat
	Amounts             map[string]*big.Rat
	UnpricedByteSeconds *big.Int
	UsedGPUSeconds      int64 // best effort
	UsedMeasured        bool  // every interval of the line was measured
	// NotCharged counts the intervals with impossible hours, which are in no
	// figure above; NotChargedByteSeconds and NotChargedCardSeconds are what
	// they recorded.
	NotCharged                                   int
	NotChargedByteSeconds, NotChargedCardSeconds *big.Int
}

// NewLine is a line of k with nothing in it.
func NewLine(k Key) Line {
	return Line{Key: k, ByteSeconds: new(big.Int), CardSeconds: new(big.Int), UnpricedByteSeconds: new(big.Int),
		UsedMeasured: true, NotChargedByteSeconds: new(big.Int), NotChargedCardSeconds: new(big.Int)}
}

// Add adds the figures of o to l, made by NewLine.
func (l *Line) Add(o Line) {
	l.ByteSeconds.Add(l.ByteSeconds, o.ByteSeconds)
	l.CardSeconds.Add(l.CardSeconds, o.CardSeconds)
	l.UnpricedByteSeconds.Add(l.UnpricedByteSeconds, o.UnpricedByteSeconds)
	l.charge("", o.Cost)
	for currency, amount := range o.Amounts {
		l.charge(currency, amount)
	}
	l.UsedGPUSeconds += o.UsedGPUSeconds
	l.UsedMeasured = l.UsedMeasured && o.UsedMeasured
	l.NotCharged += o.NotCharged
	l.NotChargedByteSeconds.Add(l.NotChargedByteSeconds, o.NotChargedByteSeconds)
	l.NotChargedCardSeconds.Add(l.NotChargedCardSeconds, o.NotChargedCardSeconds)
}

// charge adds amount, in currency ("": cost units), to l. nil adds nothing.
func (l *Line) charge(currency string, amount *big.Rat) {
	if amount == nil {
		return
	}
	if currency == "" {
		if l.Cost == nil {
			l.Cost = new(big.Rat)
		}
		l.Cost.Add(l.Cost, amount)
		return
	}
	if l.Amounts == nil {
		l.Amounts = map[string]*big.Rat{}
	}
	if l.Amounts[currency] == nil {
		l.Amounts[currency] = new(big.Rat)
	}
	l.Amounts[currency].Add(l.Amounts[currency], amount)
}

// NotChargedGBHours are the GiB-hours recorded by the intervals not charged.
func (l Line) NotChargedGBHours() *big.Rat {
	return new(big.Rat).SetFrac(l.NotChargedByteSeconds, byteSecPerGB)
}

// GBHours are the reserved GiB-hours.
func (l Line) GBHours() *big.Rat { return new(big.Rat).SetFrac(l.ByteSeconds, byteSecPerGB) }

// UnpricedGBHours are the GiB-hours of the intervals with no weight.
func (l Line) UnpricedGBHours() *big.Rat {
	return new(big.Rat).SetFrac(l.UnpricedByteSeconds, byteSecPerGB)
}

// CardHours are the reserved card-hours.
func (l Line) CardHours() *big.Rat { return new(big.Rat).SetFrac(l.CardSeconds, secondsPerH) }

// Row is one interval clipped to a month: one line of the export.
type Row struct {
	Namespace, Reservation string
	UID                    types.UID
	Pool, Model, Node      string
	Attrs
	Start, End     time.Time // End zero: open, counted up to now
	Seconds        int64     // in the month
	Memory         int64     // billed: without the paused cards
	Cards          int32
	Held           Holding  // what the reservation holds, the paused cards too
	Cost           *big.Rat // in cost units; nil: not priced in them
	Amount         *big.Rat // in Weights.Currency; nil: no price in a currency
	UsedGPUSeconds *int64   // nil: not measured
	CloseReason    v1alpha1.UsageCloseReason
	EndReason      v1alpha1.UsageEndReason
	Estimated      bool // the end is the time an orphan was found
	// Impossible: the interval has more hours than the reservation can have
	// held (window). It is not charged: Seconds is 0, Recorded what the
	// interval says and Possible the most it can have been, both in the month.
	// One dated wholly in another month is also in the month it was held in,
	// with all it recorded.
	Impossible         bool
	Recorded, Possible int64
	// WrongEnd: it is Impossible for the other reason, an end before its
	// start. Its hours are missing: Recorded is 0, and it is in each month
	// that can have some.
	WrongEnd bool
	// NotChecked: the record ended and the API server's time of its last
	// write is gone (a restore), so nothing tells whether its hours can be
	// right. They are charged.
	NotChecked bool
}

// charge sets what the row costs, in the unit of its weights.
func (r *Row) charge(amount *big.Rat) {
	if r.Weights.Currency == "" {
		r.Cost = amount
	} else {
		r.Amount = amount
	}
}

// Rows are the intervals of rs that overlap m, clipped to it, open ones up to
// now, in record then interval order.
func Rows(rs []Record, m Month, now time.Time) []Row {
	var rows []Row
	for _, r := range rs {
		for i, iv := range r.Intervals {
			from, to := r.window(i)
			if to.IsZero() && r.open() >= 0 && iv.End.After(later(now, r.Written)) {
				// Closed at a time to come, and the reservation goes on: up to
				// now, as an open one.
				iv.End, iv.CloseReason = time.Time{}, ""
			}
			start, end, secs := clip(iv, m, now)
			stray := secs <= 0 && r.strayIn(i, m)
			if stray { // shown whole, with its own times, in the month it was held in
				start, end, secs = iv.Start, iv.End, int64(iv.End.Sub(iv.Start)/time.Second)
			}
			if secs <= 0 && !stray { // a wrong end leaves no hour, and is shown
				continue
			}
			b := r.billed(iv)
			row := Row{
				Namespace: r.Namespace, Reservation: r.Name, UID: r.UID, Pool: r.Pool, Model: r.Model, Node: r.Node, Attrs: iv.Attrs,
				Start: start, Seconds: secs, Memory: b.Memory, Cards: b.Cards, Held: Holding{Memory: r.Memory, Cards: r.Cards},
				UsedGPUSeconds: used(iv, secs), CloseReason: iv.CloseReason, EndReason: r.EndReason,
				Estimated: iv.CloseReason == v1alpha1.UsageCloseOrphaned,
			}
			row.charge(cost(b, iv, secs))
			if !iv.Open() || end.Equal(m.End()) { // an open interval ends in the row only at the month's end
				row.End = end
			}
			switch {
			case iv.WrongEnd, iv.empty():
				row.Impossible, row.WrongEnd, row.Recorded = true, secs == 0, secs
				row.Possible = int64(r.possible(i, m, end) / time.Second)
			case iv.Undated, outside(start, end, from, to): // the part in m only: a right month stays right
				row.Impossible, row.Recorded = true, secs
				row.Possible = min(secs, int64(r.possible(i, m, end)/time.Second))
			case r.Ended() && to.IsZero():
				row.NotChecked = true
			}
			if row.Impossible { // the one place that sets a row aside, whatever the reason
				row.Seconds, row.UsedGPUSeconds = 0, nil
				row.charge(cost(b, iv, 0))
			}
			rows = append(rows, row)
		}
	}
	return rows
}

// billed is r with what iv is billed for: of several whole cards, those that
// were not paused (Interval.PausedCards).
func (r Record) billed(iv Interval) Record {
	if iv.PausedCards > 0 && r.Cards > 0 {
		n := max(r.Cards-iv.PausedCards, 0)
		r.Memory, r.Cards = r.Memory/int64(r.Cards)*int64(n), n
	}
	return r
}

// Figures sums the records over m, open intervals up to now, grouped by
// group (nil: by everything but the size), in key order.
func Figures(rs []Record, m Month, now time.Time, group func(Key) Key) []Line {
	if group == nil {
		group = func(k Key) Key { k.Size = Holding{}; return k }
	}
	byKey := map[Key]*Line{}
	for _, row := range Rows(rs, m, now) {
		k := group(Key{
			Team: row.Team, Organisation: row.Organisation, Level: row.Level, Namespace: row.Namespace,
			Pool: row.Pool, Model: row.Model, Kind: string(row.Kind), Size: row.Held,
		})
		l := byKey[k]
		if l == nil {
			n := NewLine(k)
			l = &n
			byKey[k] = l
		}
		secs := big.NewInt(row.Seconds)
		bs := new(big.Int).Mul(big.NewInt(row.Memory), secs)
		l.ByteSeconds.Add(l.ByteSeconds, bs)
		l.CardSeconds.Add(l.CardSeconds, new(big.Int).Mul(big.NewInt(int64(row.Cards)), secs))
		l.charge("", row.Cost)
		l.charge(row.Weights.Currency, row.Amount)
		if row.Cost == nil && row.Amount == nil {
			l.UnpricedByteSeconds.Add(l.UnpricedByteSeconds, bs)
		}
		switch {
		case row.Impossible:
			l.NotCharged++
			l.NotChargedByteSeconds.Add(l.NotChargedByteSeconds, new(big.Int).Mul(big.NewInt(row.Memory), big.NewInt(row.Recorded)))
			l.NotChargedCardSeconds.Add(l.NotChargedCardSeconds, new(big.Int).Mul(big.NewInt(int64(row.Cards)), big.NewInt(row.Recorded)))
		case row.UsedGPUSeconds == nil:
			l.UsedMeasured = false
		default:
			l.UsedGPUSeconds += *row.UsedGPUSeconds
		}
	}
	lines := make([]Line, 0, len(byKey))
	for _, l := range byKey {
		lines = append(lines, *l)
	}
	slices.SortFunc(lines, func(a, b Line) int {
		return cmp.Or(
			cmp.Compare(a.Team, b.Team), cmp.Compare(a.Organisation, b.Organisation), cmp.Compare(a.Level, b.Level),
			cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Pool, b.Pool), cmp.Compare(a.Model, b.Model),
			cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Size.Memory, b.Size.Memory), cmp.Compare(a.Size.Cards, b.Size.Cards),
		)
	})
	return lines
}

// clip is the part of iv inside m, an open interval running to now, and its
// whole seconds.
func clip(iv Interval, m Month, now time.Time) (start, end time.Time, secs int64) {
	end = iv.End
	if iv.Open() {
		end = now.UTC().Truncate(time.Second)
	}
	start = clampTime(iv.Start, m.Start(), m.End())
	end = clampTime(end, start, m.End())
	return start, end, int64(end.Sub(start) / time.Second)
}

// cost prices secs of iv: on a whole-card pool by the card weight when set,
// else by the GB weight, never both; nil when neither applies.
func cost(r Record, iv Interval, secs int64) *big.Rat {
	w := iv.Weights
	switch {
	case r.Cards > 0 && w.PerCardHour != nil:
		return w.effective(price(big.NewInt(int64(r.Cards)), secs, secondsPerH, *w.PerCardHour))
	case w.PerGBHour != nil:
		return w.effective(price(big.NewInt(r.Memory), secs, byteSecPerGB, *w.PerGBHour))
	}
	return nil
}

// effective is list, a price or a cost at the weights of w, with what
// multiplies them. It changes list.
func (w Weights) effective(list *big.Rat) *big.Rat {
	if w.Factor != nil {
		list.Mul(list, w.Factor.rat())
	}
	if w.Discount != nil {
		list.Mul(list, w.Discount.left())
	}
	return list
}

// price is amount held for secs at w per unit-hour, unit-hours being
// amount x seconds / perHour.
func price(amount *big.Int, secs int64, perHour *big.Int, w Weight) *big.Rat {
	num := new(big.Int).Mul(amount, big.NewInt(secs))
	num.Mul(num, big.NewInt(int64(w)))
	return new(big.Rat).SetFrac(num, new(big.Int).Mul(perHour, weightDenom))
}

// used is the activity-weighted seconds of iv that fall in secs of it, in
// proportion; nil when the interval was not measured at both ends.
func used(iv Interval, secs int64) *int64 {
	a, b := iv.GPUSecondsAtStart, iv.GPUSecondsAtEnd
	total := int64(iv.End.Sub(iv.Start) / time.Second)
	if iv.Open() || a == nil || b == nil || *b < *a || total <= 0 {
		return nil
	}
	u := (*b - *a) * secs / total
	return &u
}
