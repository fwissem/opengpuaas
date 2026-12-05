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
// it does not group on.
type Key struct{ Team, Organisation, Level, Namespace, Pool, Model, Kind string }

// Line is the figures of one key, exact.
type Line struct {
	Key
	ByteSeconds         *big.Int // reserved bytes x seconds
	CardSeconds         *big.Int
	Cost                *big.Rat // over the priced intervals; nil: none priced
	UnpricedByteSeconds *big.Int
	UsedGPUSeconds      int64 // best effort
	UsedMeasured        bool  // every interval of the line was measured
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
	Memory         int64
	Cards          int32
	Cost           *big.Rat // nil: unpriced
	UsedGPUSeconds *int64   // nil: not measured
	CloseReason    v1alpha1.UsageCloseReason
	EndReason      v1alpha1.UsageEndReason
	Estimated      bool // the end is the time an orphan was found
}

// Rows are the intervals of rs that overlap m, clipped to it, open ones up to
// now, in record then interval order.
func Rows(rs []Record, m Month, now time.Time) []Row {
	var rows []Row
	for _, r := range rs {
		for _, iv := range r.Intervals {
			start, end, secs := clip(iv, m, now)
			if secs <= 0 {
				continue
			}
			row := Row{
				Namespace: r.Namespace, Reservation: r.Name, UID: r.UID, Pool: r.Pool, Model: r.Model, Node: r.Node, Attrs: iv.Attrs,
				Start: start, Seconds: secs, Memory: r.Memory, Cards: r.Cards, Cost: cost(r, iv, secs),
				UsedGPUSeconds: used(iv, secs), CloseReason: iv.CloseReason, EndReason: r.EndReason,
				Estimated: iv.CloseReason == v1alpha1.UsageCloseOrphaned,
			}
			if !iv.Open() || end.Equal(m.End()) { // an open interval ends in the row only at the month's end
				row.End = end
			}
			rows = append(rows, row)
		}
	}
	return rows
}

// Figures sums the records over m, open intervals up to now, grouped by
// group (nil: no grouping), in key order.
func Figures(rs []Record, m Month, now time.Time, group func(Key) Key) []Line {
	byKey := map[Key]*Line{}
	for _, row := range Rows(rs, m, now) {
		k := Key{
			Team: row.Team, Organisation: row.Organisation, Level: row.Level, Namespace: row.Namespace,
			Pool: row.Pool, Model: row.Model, Kind: string(row.Kind),
		}
		if group != nil {
			k = group(k)
		}
		l := byKey[k]
		if l == nil {
			l = &Line{Key: k, ByteSeconds: new(big.Int), CardSeconds: new(big.Int), UnpricedByteSeconds: new(big.Int), UsedMeasured: true}
			byKey[k] = l
		}
		secs := big.NewInt(row.Seconds)
		bs := new(big.Int).Mul(big.NewInt(row.Memory), secs)
		l.ByteSeconds.Add(l.ByteSeconds, bs)
		l.CardSeconds.Add(l.CardSeconds, new(big.Int).Mul(big.NewInt(int64(row.Cards)), secs))
		switch {
		case row.Cost == nil:
			l.UnpricedByteSeconds.Add(l.UnpricedByteSeconds, bs)
		case l.Cost == nil:
			l.Cost = new(big.Rat).Set(row.Cost)
		default:
			l.Cost.Add(l.Cost, row.Cost)
		}
		if row.UsedGPUSeconds == nil {
			l.UsedMeasured = false
		} else {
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
			cmp.Compare(a.Kind, b.Kind),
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
		return price(big.NewInt(int64(r.Cards)), secs, secondsPerH, *w.PerCardHour)
	case w.PerGBHour != nil:
		return price(big.NewInt(r.Memory), secs, byteSecPerGB, *w.PerGBHour)
	}
	return nil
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
