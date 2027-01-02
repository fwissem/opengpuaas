package portal

import (
	"cmp"
	"context"
	"html/template"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/history"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/portal/charts"
)

// The administrator's charts of decision 38 (1 to 5). On Observe, Over time:
// capacity and idle share per pool from its GPUPoolHistory, refusals and waits
// per day from the same history. On Usage and billing: GB-hours per team and
// the reservations started and ended per day from the billing records. The
// portal reads, with its own ServiceAccount, one GPUPoolHistory per pool of
// the page (a Get each, never a list), and the billing months through the
// bounded month reads of the Billing page. Administrators only (route checks the fresh
// administrator check); drawn on the server, nothing needs a script.

const (
	routeAdminOverview = "/admin/overview"
	// overviewDays is the window of these charts: 30 UTC days to today.
	overviewDays = 30
	// maxTeamBars bounds the bars of a pool's GB-hours chart: the teams
	// past it are summed in one bar.
	maxTeamBars = 12
	// namedReasons is how many refusal reasons the chart names when there
	// are more than namedReasons+1; the others are summed.
	namedReasons = 2
	// quotaLabel names the reference marks of the GB-hours chart.
	quotaLabel = "Quota × hours so far"
	// Said instead of a chart of the billing records.
	billingOffText    = "Billing is off on this cluster: there is no record to chart."
	billingUnreadText = "The billing records cannot be read now."
)

// chartBlock is a chart and its table, or the sentence said instead; Note
// is a line said with the chart (a history younger than the window).
type chartBlock struct {
	Chart, Table template.HTML
	Empty, Note  string
}

// overviewPool is a pool's capacity and idle share, and its demand: the
// requests refused and the wait.
type overviewPool struct {
	Name, Title    string
	Capacity, Idle chartBlock
	Refused, Wait  chartBlock
	// IdleToday is the idle share of the last 24 hours in words.
	IdleToday string
}

// adminOverviewPage is the data of the charts of Usage and billing.
type adminOverviewPage struct {
	// GBHours are the pools' GB-hours charts of the month; GBHoursEmpty is
	// said when there are none.
	GBHours      []chartBlock
	GBHoursEmpty string
	Started      chartBlock
}

// overviewPage is the charts of the Usage and billing page: the GB-hours and
// the reservations started and ended.
func (s *Server) overviewPage(ctx context.Context) *adminOverviewPage {
	now := s.now()
	reads := teamReads{ctx: ctx, s: s}
	titles := map[string]string{}
	if inv, err := reads.inventory(); err == nil {
		for _, p := range inv.Pools {
			titles[p.Name] = readableName(p.ReadableName)
		}
	}
	page := &adminOverviewPage{}
	page.GBHours, page.GBHoursEmpty, page.Started = s.billingCharts(ctx, &reads, titles, now)
	return page
}

// drawPool is the capacity, idle share and demand of the pool name, the i-th
// of the list, from its history h: nil when it has none, or unread.
func drawPool(i int, name, title string, h *v1alpha1.GPUPoolHistory, unread bool, now time.Time) overviewPool {
	p := overviewPool{Name: name, Title: title}
	id := strconv.Itoa(i)
	switch {
	case unread:
		p.Capacity.Empty = "The history of this pool cannot be read now."
		p.Refused.Empty = p.Capacity.Empty
	case h == nil:
		p.Capacity.Empty = noHistory("The first hourly point is expected at", now)
		p.Refused, p.Wait = demandCharts(id, title, nil, now)
	default:
		p.Capacity, p.Idle, p.IdleToday = capacityCharts(id, title, h.Spec.Hourly, now)
		p.Refused, p.Wait = demandCharts(id, title, h, now)
	}
	return p
}

// poolHistory is the GPUPoolHistory of pool, nil when it has none yet.
func (s *Server) poolHistory(ctx context.Context, pool string) (*v1alpha1.GPUPoolHistory, error) {
	var h v1alpha1.GPUPoolHistory
	err := s.kube.Get(ctx, client.ObjectKey{Name: pool}, &h)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		s.log.Warn("reading a pool history failed; its charts are not shown", "pool", pool, "error", err)
		return nil, err
	}
	return &h, nil
}

// noHistory is the sentence of a chart without history: what comes next,
// at the close of the current hour (the controller writes a pool's history
// once an hour).
func noHistory(next string, now time.Time) string {
	return "No history yet. " + next + " " + now.UTC().Truncate(time.Hour).Add(time.Hour).Format(timeFormat) + "."
}

// overviewWindow is the first UTC day of the window and the end of today.
func overviewWindow(now time.Time) (first, end time.Time) {
	today := now.UTC().Truncate(day)
	return today.Add(-(overviewDays - 1) * day), today.Add(day)
}

// idleSums are the sums of a day, or of the last 24 hours, in MiB over the
// hours that count (countedHour).
type idleSums struct {
	held, idle, unmeasured int64
	// counted is the time of these hours, recorded also of those left out.
	counted, recorded time.Duration
	// over: an hour is left out; unsaid: one that held memory does not say
	// what had no data.
	over, unsaid bool
}

// percents are the day's idle memory over the held, and with what had no data
// added, where the day says what had none; without one, why. The second is not
// the most the share can be: a missing reading restarts the controller's idle
// clock, and the hours after it miss idle memory too, which the page says.
func (s idleSums) percents() (idle, most int32, whyIdle, whyMost string) {
	percent := func(part int64) int32 { return int32(math.Round(100 * float64(part) / float64(s.held))) }
	why := ""
	switch {
	case s.held == 0 && s.over:
		why = "more was held than the cards had"
	case s.counted == 0:
		why = "no hour recorded"
	case s.held == 0:
		why = "nothing was held"
	case mostlyNoData(s.held, s.unmeasured):
		why = "over half of the memory held has no data"
	case s.unsaid:
		return percent(s.idle), charts.NoReading, "", "an hour does not say what was measured"
	default:
		return percent(s.idle), percent(s.idle + s.unmeasured), "", ""
	}
	return charts.NoReading, charts.NoReading, why, why
}

// hourFigures are the hours of a pool's history as its chart, its table and its
// file show them, in MiB: NoReading in a gap.
type hourFigures struct {
	start                                      time.Time
	step                                       time.Duration
	capacity, notIdle, idle, unavailable, free []int32
	// unmeasured is the memory held without data, NoReading also where the
	// hour does not say; unmeasuredBand has 0 there.
	unmeasured, unmeasuredBand []int32
	days                       [overviewDays]idleSums
	last                       idleSums // the last 24 hours
	// first is the first reading in the window, zero without one; before
	// tells of a reading older than the window; kept of an hour in it that
	// says what had no data.
	first        time.Time
	before, kept bool
}

// at is when the hour i begins.
func (p *hourFigures) at(i int) time.Time { return p.start.Add(time.Duration(i) * p.step) }

// hourFiguresOf reads the hours of h, nil when it has none.
func hourFiguresOf(h *v1alpha1.PoolHourly, now time.Time) *hourFigures {
	if h == nil || len(h.CapacityMiB) == 0 || h.StepSeconds <= 0 {
		return nil
	}
	n := len(h.CapacityMiB)
	p := &hourFigures{step: time.Duration(h.StepSeconds) * time.Second, capacity: noReadings(n), notIdle: noReadings(n), idle: noReadings(n),
		unavailable: noReadings(n), free: noReadings(n), unmeasured: history.UnmeasuredHours(h), unmeasuredBand: noReadings(n)}
	p.start = h.End.UTC().Add(-time.Duration(n-1) * p.step)
	at := func(v []int32, i int) int32 {
		if i >= len(v) {
			return charts.NoReading
		}
		return v[i]
	}
	add := func(s *idleSums, i int) {
		s.recorded += p.step
		held, idle, without, ok := countedHour(h.CapacityMiB[i], h.HeldMiB[i], h.IdleMiB[i], p.unmeasured[i])
		if !ok {
			s.over = true
			return
		}
		s.held, s.idle, s.unmeasured, s.counted = s.held+int64(held), s.idle+int64(idle), s.unmeasured+int64(without), s.counted+p.step
		s.unsaid = s.unsaid || held > 0 && p.unmeasured[i] == charts.NoReading
	}
	first, end := overviewWindow(now)
	for i := range n {
		c, hd, idl, u := at(h.CapacityMiB, i), at(h.HeldMiB, i), at(h.IdleMiB, i), at(h.UnavailableMiB, i)
		if c == charts.NoReading || hd == charts.NoReading || idl == charts.NoReading || u == charts.NoReading {
			continue
		}
		// shortcut: free is clamped at 0 should an hour hold more than its
		// cards (cards gone mid-hour); the bands then pass the capacity.
		idl = min(idl, hd) // each mean is rounded alone
		m := min(max(p.unmeasured[i], 0), hd-idl)
		p.capacity[i], p.notIdle[i], p.idle[i], p.unmeasuredBand[i], p.unavailable[i], p.free[i] = c, hd-idl-m, idl, m, u, max(c-hd-u, 0)
		t := p.at(i)
		if t.Before(first) {
			p.before = true
		} else {
			p.kept = p.kept || p.unmeasured[i] != charts.NoReading
			if t.Before(now) && p.first.IsZero() {
				p.first = t
			}
			if t.Before(end) {
				add(&p.days[int(t.Sub(first)/day)], i)
			}
		}
		if !t.Before(now.Add(-24*time.Hour)) && t.Before(now) {
			add(&p.last, i)
		}
	}
	return p
}

// capacityCharts are a pool's capacity over 30 days as a stacked area of
// held and not found idle, held and idle, held without data (where the history
// keeps it), unavailable and free memory (they sum to the capacity), its idle
// share per day, and the idle share of the last 24 hours in words. Memory
// without data makes a share a range (idleShare), and over hours that do not
// say what had none (history.UnmeasuredHours) it is the least it was. What was
// not found idle is never called active: that is not known.
func capacityCharts(id, title string, h *v1alpha1.PoolHourly, now time.Time) (capacity, idle chartBlock, today string) {
	p := hourFiguresOf(h, now)
	switch {
	case p != nil && p.first.IsZero() && p.before:
		capacity.Empty = "No hour was recorded in the last 30 days."
		return capacity, idle, ""
	case p == nil || p.first.IsZero():
		capacity.Empty = noHistory("The first hourly point is expected at", now)
		return capacity, idle, ""
	}
	// A history younger than the window says since when it exists
	// (decision 42), instead of leaving empty days unexplained; a gap after
	// older readings is not a young history.
	first, end := overviewWindow(now)
	if !p.before && p.first.After(first.Add(p.step)) {
		capacity.Note = "History since " + p.first.UTC().Format(timeFormat) + ": the earlier days of the chart are empty."
	}
	bands := []charts.Band{
		{Name: "Held, not found idle", Class: "area-held", Values: p.notIdle},
		{Name: "Held and idle", Class: "area-idle", Values: p.idle},
	}
	const withoutData = "Held, no data"
	parts := "held and not found idle, held and idle"
	if p.kept {
		bands = append(bands, charts.Band{Name: withoutData, Class: "area-unmeasured", Values: p.unmeasuredBand})
		parts += ", held without data"
	}
	bands = append(bands, charts.Band{Name: "Unavailable", Class: "area-unavailable", Values: p.unavailable},
		charts.Band{Name: "Free", Class: "area-free", Values: p.free})
	capacity.Chart = charts.Area{ID: "capacity-" + id, Caption: "Capacity, GB, last 30 days (UTC)",
		Title: "Memory of " + title + ": " + parts + ", unavailable and free", Unit: "GB", Scale: 1024,
		// The window of the idle-share chart beside it (UTC days), so one tick is one day in both.
		From: first, To: end, Start: p.start, Step: p.step, Bands: bands}.HTML()
	cols := []charts.Column{{Name: "Capacity", Unit: "GB", Scale: 1024, Values: p.capacity}}
	for _, b := range bands {
		if b.Name == withoutData {
			b.Values = p.unmeasured // "–" where the history does not say
		}
		cols = append(cols, charts.Column{Name: b.Name, Unit: "GB", Scale: 1024, Values: b.Values})
	}
	note := ""
	if p.kept {
		note = " Held, no data: nobody measured its use; – there is an hour that does not say."
	}
	capacity.Table = charts.Table{Label: "capacity of " + title, Start: p.start, Step: p.step, From: first, To: end, Columns: cols, Time: localTime,
		Note: withLocalTimes("One row per span of equal hours, each the mean of its hour; – is an hour without a sample. Unavailable is the free memory of unhealthy cards and cards in maintenance; free is the capacity less the held and the unavailable memory. An hour can show more held than capacity: a reservation outlives the cards of a lost node." + note)}.HTML()

	shares, most := noReadings(overviewDays), noReadings(overviewDays)
	held, drawn, without, over, unsaid, outage := false, false, false, false, false, false
	for d, s := range p.days {
		held, over, unsaid, outage = held || s.held > 0, over || s.over, unsaid || s.unsaid, outage || s.unmeasured > 0
		shares[d], most[d], _, _ = s.percents()
		drawn, without = drawn || shares[d] != charts.NoReading, without || most[d] != charts.NoReading && s.unmeasured > 0
	}
	last := p.last
	// Said beside the chart.
	var notes []string
	if unsaid {
		notes = append(notes, "Older hours do not say whether the GPU was measured, so an idle share over them is only the least it can be.")
	}
	if outage {
		notes = append(notes, "After an outage of the measurement, idle memory is found again only after the idle threshold, so the idle share can be higher still.")
	}
	if over {
		notes = append(notes, "Hours with clearly more held than the cards had are in no idle share.")
	}
	idle.Note = strings.Join(notes, " ")
	switch {
	case !held && over:
		idle.Empty = "No idle share: more was held than the cards had in every hour that held memory."
	case !held:
		idle.Empty = "Nothing was held in the hours recorded."
	case !drawn:
		idle.Empty = "Over half of the memory held on each day has no data."
	default:
		line := charts.Line{ID: "idle-" + id, Caption: "Idle share of held memory, %, last 30 days (UTC days)",
			Title: "Idle share of the memory held in " + title + ", per day", Name: "Found idle, each day", Unit: "%", Top: 100,
			From: first, To: end, Now: now, Data: charts.Series{Start: first, Step: day, Values: shares}}
		cols := []charts.Column{{Name: "Found idle", Unit: "%", Values: shares}}
		note := "The memory found idle over the held memory of each UTC day, hour by hour; – is a day with nothing held or no sample. Memory is found idle only after the idle threshold, with readings all along, so the real idle share can be higher."
		if without {
			line.Extra = []charts.Named{{Name: "Found idle or without data", Data: charts.Series{Start: first, Step: day, Values: most}}}
			cols = append(cols, charts.Column{Name: "Found idle or without data", Unit: "%", Values: most})
			note += " Memory without data may have been idle: the share is at most that much, leaving out the hours just after an outage. A day has no share when over half of what it held has no data, and no second figure when an hour does not say."
		}
		idle.Chart = line.HTML()
		idle.Table = charts.Table{Label: "idle share of " + title, Start: first, Step: day, From: first, To: end, Time: localTime, Columns: cols, Note: withLocalTimes(note)}.HTML()
	}
	// The last 24 hours hold 24 closed hours on the hour, and 23 within one.
	closed := 24 * time.Hour
	if now.Sub(p.start)%p.step != 0 {
		closed -= p.step
	}
	lastDay := "the last 24 hours"
	if last.counted < closed {
		lastDay = "the " + spanText(last.counted) + map[bool]string{true: " counted", false: " recorded"}[last.over] + " of the last 24"
	}
	switch share := strings.ReplaceAll(idleShare(last.held, last.idle, last.unmeasured, last.unsaid), nbsp, " "); {
	case last.held == 0 && last.over:
		today = "No idle share for the last 24 hours: more was held than the cards had."
	case last.counted == 0:
		today = "No hour was recorded in the last 24 hours."
	case last.held == 0:
		today = "Nothing was held in " + lastDay + "."
	case share == "":
		today = strings.ReplaceAll(noDataShare(last.held, last.unmeasured, last.unsaid), nbsp, " ") + " of the memory held in " + lastDay + " has no data."
	case last.unsaid && last.idle == 0:
		today = "No idle memory was found in " + lastDay + "."
	case !last.unsaid && last.unmeasured > 0:
		today = "The idle share of the memory held in " + lastDay + " is estimated at " + share + ": " +
			strings.ReplaceAll(rangeWords(last.held, last.idle, share), nbsp, " ") + "."
	default:
		today = strings.ToUpper(share[:1]) + share[1:] + " of the memory held in " + lastDay + " was found idle."
	}
	return capacity, idle, today
}

// demandCharts are the refusals per day by reason and the median wait per
// day over the window, from a pool's history h, nil when it has none.
func demandCharts(id, title string, h *v1alpha1.GPUPoolHistory, now time.Time) (refused, wait chartBlock) {
	d := demandDays(h, now)
	if !slices.Contains(d.counted[:], true) {
		// Said once for the two charts.
		if h != nil && hoursMissing(h.Spec.Hourly, now) == noRecentHour {
			return chartBlock{Empty: "No hour was recorded in the last 30 days."}, chartBlock{}
		}
		return chartBlock{Empty: noHistory("The counts of a day are stored with the next hourly point, expected at", now)}, chartBlock{}
	}
	return refusalChart(id, title, d, now), waitChart(id, title, d, now)
}

// noRecentHour is said of a history whose hours are older than the window.
const noRecentHour = "no hour recorded in the last 30 days"

// hoursMissing says why the window has no hour of h, "" when it has one.
func hoursMissing(h *v1alpha1.PoolHourly, now time.Time) string {
	switch p := hourFiguresOf(h, now); {
	case p != nil && !p.first.IsZero():
		return ""
	case p != nil && p.before:
		return noRecentHour
	}
	return "no history yet"
}

// poolDemand is the demand of a pool on each day of the window: the refusals
// by reason, the reserved by their wait, whether anything of the day was
// counted, and for how much of it: a count says nothing of the other hours.
type poolDemand struct {
	byReason map[string][]int32
	waits    [][]int32
	counted  [overviewDays]bool
	recorded [overviewDays]time.Duration
}

// hours is the time counted in the window.
func (d *poolDemand) hours() (sum time.Duration) {
	for _, n := range d.recorded {
		sum += n
	}
	return sum
}

// span names the time a chart without a count speaks of.
func (d *poolDemand) span() string {
	return "the " + hoursText(d.hours()) + " counted of the last 30 days"
}

// hoursText writes a span in hours: "696 h"; one under an hour as spanText.
func hoursText(d time.Duration) string {
	if d > 0 && d < time.Hour {
		return spanText(d)
	}
	return strconv.Itoa(int(d/time.Hour)) + nbsp + "h"
}

// demandDays reads the demand of h, nil for none. A day nobody asked in is not
// stored, so the hours, stored by the same write, tell a quiet day from one
// that was not counted: it has an hour recorded, or else a count.
func demandDays(h *v1alpha1.GPUPoolHistory, now time.Time) *poolDemand {
	out := &poolDemand{byReason: map[string][]int32{}, waits: make([][]int32, overviewDays)}
	for k := range out.waits {
		out.waits[k] = make([]int32, len(v1alpha1.WaitBucketSeconds)+1)
	}
	if h == nil {
		return out
	}
	if hours := hourFiguresOf(h.Spec.Hourly, now); hours != nil {
		for k, s := range hours.days {
			out.counted[k], out.recorded[k] = s.recorded > 0, s.recorded
		}
	}
	d := h.Spec.Daily
	if d == nil {
		return out
	}
	first, end := overviewWindow(now)
	// add adds the count n of slot i of size, which ends at d.End, to a day.
	add := func(to func(k int) *int32, i, size int, n int32) {
		t := d.End.UTC().Add(-time.Duration(size-1-i) * day)
		if n <= 0 || t.Before(first) || !t.Before(end) {
			return
		}
		k := int(t.Sub(first) / day)
		*to(k) += n
		out.counted[k] = true
	}
	for _, r := range d.Refused {
		if out.byReason[r.Reason] == nil {
			out.byReason[r.Reason] = make([]int32, overviewDays)
		}
		for i, n := range r.Counts {
			add(func(k int) *int32 { return &out.byReason[r.Reason][k] }, i, len(r.Counts), n)
		}
	}
	for b, c := range d.Waits[:min(len(d.Waits), len(v1alpha1.WaitBucketSeconds)+1)] {
		for i, n := range c.Counts {
			add(func(k int) *int32 { return &out.waits[k][b] }, i, len(c.Counts), n)
		}
	}
	return out
}

// refusalChart is the refusals per day as stacked bars: every reason when
// there are namedReasons+1 at most, else the namedReasons most frequent and
// the others together. A day not counted has no bar, and its row says so; each
// row says how many hours it counted.
func refusalChart(id, title string, d *poolDemand, now time.Time) chartBlock {
	first, _ := overviewWindow(now)
	byReason := d.byReason
	total := func(v []int32) (n int64) {
		for _, c := range v {
			n += int64(c)
		}
		return n
	}
	var reasons []string
	for r, v := range byReason {
		if total(v) > 0 {
			reasons = append(reasons, r)
		}
	}
	if len(reasons) == 0 {
		return chartBlock{Empty: "No request was refused in " + d.span() + "."}
	}
	slices.SortFunc(reasons, func(a, b string) int {
		return cmp.Or(cmp.Compare(total(byReason[b]), total(byReason[a])), cmp.Compare(a, b))
	})
	var bands []charts.Band
	for i, r := range reasons {
		if len(reasons) > namedReasons+1 && i == namedReasons {
			other := make([]int32, overviewDays)
			for _, r := range reasons[i:] {
				for k, n := range byReason[r] {
					other[k] += n
				}
			}
			bands = append(bands, charts.Band{Name: "Other reasons", Class: "series-3", Values: other})
			break
		}
		bands = append(bands, charts.Band{Name: r, Class: "series-" + strconv.Itoa(i+1), Values: byReason[r]})
	}
	grid := charts.Grid{Label: "refusals of " + title, Columns: []string{"Day"}, Note: "Requests refused per UTC day, from the pool's history."}
	for _, b := range bands {
		grid.Columns = append(grid.Columns, b.Name)
	}
	grid.Columns = append(grid.Columns, "Total", "Hours counted of 24")
	for k := range overviewDays {
		row := charts.GridRow{Head: localTime(first.Add(time.Duration(k) * day))}
		sum := int32(0)
		cell := func(n int32) {
			text := "not counted"
			if d.counted[k] {
				text = strconv.Itoa(int(n))
			}
			row.Cells = append(row.Cells, text)
		}
		for _, b := range bands {
			cell(b.Values[k])
			sum += b.Values[k]
		}
		cell(sum)
		row.Cells = append(row.Cells, csvTenths(d.recorded[k].Hours()).value)
		grid.Rows = append(grid.Rows, row)
	}
	note := ""
	if all := now.UTC().Truncate(time.Hour).Sub(first); d.hours() < all {
		note = "Only " + hoursText(d.hours()) + " of the " + hoursText(all) + " so far were counted: the others are not known, not 0."
	}
	return chartBlock{Note: note,
		Chart: charts.Bars{ID: "refused-" + id, Caption: "Requests refused per day, by reason (UTC days)",
			Title: "Requests refused per day in " + title + ", by reason", Unit: "requests", Start: first, Step: day, Bands: bands}.HTML(),
		Table: grid.HTML(),
	}
}

// seconds32 is d in whole seconds, held to the int32 range of a chart
// value: a median wait is at most the last bucket bound (a day), far below.
func seconds32(d time.Duration) int32 {
	return int32(min(max(d.Round(time.Second)/time.Second, 0), math.MaxInt32))
}

// waitChart is the median wait from request to reserved per day, from the
// day's wait buckets, interpolated inside its bucket.
func waitChart(id, title string, d *poolDemand, now time.Time) chartBlock {
	first, end := overviewWindow(now)
	medians, reserved, minutes := noReadings(overviewDays), noReadings(overviewDays), make([]int32, overviewDays)
	waited := false
	for k, b := range d.waits {
		minutes[k] = int32(d.recorded[k] / time.Minute) //nolint:gosec // G115: a day at most
		if !d.counted[k] {
			continue
		}
		reserved[k] = 0
		for _, n := range b {
			reserved[k] += n
		}
		if m, ok := history.MedianWait(b); ok {
			medians[k], waited = seconds32(m), true
		}
	}
	if !waited {
		return chartBlock{Empty: "No request was reserved in " + d.span() + "."}
	}
	return chartBlock{
		Chart: charts.Line{ID: "wait-" + id, Caption: "Median wait before reserved, min, last 30 days (UTC days)",
			Title: "Median wait from request to reserved per day in " + title, Name: "Median wait (to the bucket)", Unit: "min", Scale: 60,
			From: first, To: end, Now: now, Data: charts.Series{Start: first, Step: day, Values: medians}}.HTML(),
		Table: charts.Table{Label: "waits of " + title, Start: first, Step: day, From: first, To: end, Time: localTime, Columns: []charts.Column{
			{Name: "Median wait", Unit: "min", Scale: 60, Values: medians},
			{Name: "Reserved", Unit: "requests", Values: reserved},
			{Name: "Hours counted", Unit: "of 24", Scale: 60, Values: minutes},
		}, Note: "The median is interpolated inside its bucket of the waiting-time histogram; – is a day without a request reserved, and under Reserved a day that was not counted."}.HTML(),
	}
}

// billingCharts are the month's GB-hours per team in each pool, with each
// team's quota times the hours so far, and the reservations started and
// ended per day over the window, from the billing records.
func (s *Server) billingCharts(ctx context.Context, reads *teamReads, titles map[string]string, now time.Time) ([]chartBlock, string, chartBlock) {
	if s.billing == nil {
		return nil, billingOffText, chartBlock{Empty: billingOffText}
	}
	first, end := overviewWindow(now)
	cur := billing.MonthOf(now)
	seen := map[types.UID]bool{}
	var records, month []billing.Record
	for m := billing.MonthOf(first); !m.Start().After(cur.Start()); m = billing.MonthOf(m.End()) {
		rs, err := s.monthRecords(ctx, m)
		if err != nil {
			s.log.Error("reading the billing records failed", "month", m.String(), "error", err)
			return nil, billingUnreadText, chartBlock{Empty: billingUnreadText}
		}
		if m == cur {
			month = rs
		}
		for _, r := range rs {
			if !seen[r.UID] {
				seen[r.UID] = true
				records = append(records, r)
			}
		}
	}
	gbh, empty := s.gbHoursCharts(month, cur, reads, titles, now)
	return gbh, empty, startedChart(records, first, end, now)
}

// gbHoursCharts are the GB-hours charts of the month, one per pool: the
// listed pools first, then those of the records only.
func (s *Server) gbHoursCharts(rs []billing.Record, m billing.Month, reads *teamReads, titles map[string]string, now time.Time) ([]chartBlock, string) {
	byPool := map[string][]billing.Line{}
	for _, l := range billing.Figures(rs, m, now, func(k billing.Key) billing.Key { return billing.Key{Team: k.Team, Pool: k.Pool} }) {
		byPool[l.Pool] = append(byPool[l.Pool], l)
	}
	if len(byPool) == 0 {
		return nil, "No GB-hours this month yet: they appear once a reservation holds a GPU."
	}
	// The listed pools first, then those of the records only, by name.
	var others []string
	for p := range byPool {
		if !slices.Contains(s.cfg.Pools, p) {
			others = append(others, p)
		}
	}
	slices.Sort(others)
	order := append(slices.Clone(s.cfg.Pools), others...)
	hours := now.Sub(m.Start()).Hours()
	var out []chartBlock
	for i, pool := range order {
		lines := byPool[pool]
		if len(lines) == 0 {
			continue
		}
		title := cmp.Or(titles[pool], pool)
		c := charts.HBars{ID: "gbhours-" + strconv.Itoa(i), Caption: "GB-hours this month per team, " + title,
			Title: "GB-hours per team in " + title + ", " + m.String(), Name: "GB-hours", RefLabel: quotaLabel}
		grid := charts.Grid{Label: "GB-hours in " + title, Columns: []string{"Team", "GB-hours", quotaLabel},
			Note: template.HTML(template.HTMLEscapeString("The figures of the report above for " + m.String() + //nolint:gosec // escaped
				"; the quota mark is the team's quota in the pool times the hours since the month began."))}
		out = append(out, teamChart(c, grid, lines, func(l billing.Line, bar *charts.Bar) string {
			limit, ok := teamLimit(reads, l.Team, pool)
			if !ok {
				return ""
			}
			bar.Ref, bar.HasRef = limit*hours, true
			return strconv.FormatFloat(math.Round(bar.Ref*10)/10, 'f', -1, 64)
		}))
	}
	return out, ""
}

// teamChart draws lines, a pool's teams, the most GB-hours first, into the
// chart c and its table grid: maxTeamBars bars at most, the teams past them
// summed in the last. third is a row's cell after the GB-hours, and may mark
// its bar; the summed row's line has no team.
func teamChart(c charts.HBars, grid charts.Grid, lines []billing.Line, third func(l billing.Line, bar *charts.Bar) string) chartBlock {
	lines = byGBHours(lines)
	add := func(label string, l billing.Line) {
		v, _ := l.GBHours().Float64()
		bar := charts.Bar{Label: label, Value: v}
		cell := third(l, &bar)
		c.Bars = append(c.Bars, bar)
		grid.Rows = append(grid.Rows, charts.GridRow{Head: template.HTML(template.HTMLEscapeString(label)), //nolint:gosec // escaped
			Cells: []string{billing.Decimal(l.GBHours()), cell}})
	}
	shown := len(lines)
	if shown > maxTeamBars {
		shown = maxTeamBars - 1
	}
	for _, l := range lines[:shown] {
		add(cmp.Or(l.Team, "no team"), l)
	}
	if others := lines[shown:]; len(others) > 0 {
		add(strconv.Itoa(len(others))+" other teams", sumLines(others))
	}
	return chartBlock{Chart: c.HTML(), Table: grid.HTML()}
}

// byGBHours is lines with the most GB-hours first.
func byGBHours(lines []billing.Line) []billing.Line {
	return slices.SortedFunc(slices.Values(lines), func(a, b billing.Line) int {
		return cmp.Or(b.GBHours().Cmp(a.GBHours()), cmp.Compare(a.Team, b.Team))
	})
}

// teamLimit is team's quota in pool, in GB; ok is false without one, or
// when it cannot be read (logged once by the standings).
func teamLimit(reads *teamReads, team, pool string) (float64, bool) {
	if team == "" {
		return 0, false
	}
	st, _, err := reads.standings(team, nil, pools.AnyLevel)
	if err != nil {
		return 0, false
	}
	for _, p := range st {
		if p.Access.Pool == pool && p.Access.Limit != nil {
			return float64(p.Access.Limit.Value()) / (1 << 30), true
		}
	}
	return 0, false
}

// startedChart is the reservations started (their first interval) and ended
// (closed, at their last interval's end) per day of the window.
func startedChart(records []billing.Record, first, end, now time.Time) chartBlock {
	started, ended := make([]int32, overviewDays), make([]int32, overviewDays)
	count := func(v []int32, t time.Time) bool {
		if t.IsZero() || t.Before(first) || !t.Before(end) {
			return false
		}
		v[int(t.Sub(first)/day)]++
		return true
	}
	counted := false
	for _, r := range records {
		if len(r.Intervals) == 0 {
			continue
		}
		counted = count(started, r.Intervals[0].Start) || counted
		if r.EndReason != "" {
			counted = count(ended, r.Intervals[len(r.Intervals)-1].End) || counted
		}
	}
	if !counted {
		return chartBlock{Empty: "No reservation started or ended in the last 30 days."}
	}
	return chartBlock{
		Chart: charts.Line{ID: "started", Caption: "Reservations started and ended per day (UTC days)",
			Title: "Reservations started and ended per day, every pool", Name: "Started", Unit: "reservations",
			From: first, To: end, Now: now, Data: charts.Series{Start: first, Step: day, Values: started},
			Extra: []charts.Named{{Name: "Ended", Data: charts.Series{Start: first, Step: day, Values: ended}}}}.HTML(),
		Table: charts.Table{Label: "reservations", Start: first, Step: day, From: first, To: end, Time: localTime, Columns: []charts.Column{
			{Name: "Started", Unit: "reservations", Values: started}, {Name: "Ended", Unit: "reservations", Values: ended},
		}, Note: "From the billing records: a reservation starts when it first holds a GPU and ends when its record is closed."}.HTML(),
	}
}
