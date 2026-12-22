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

// The administrator's Overview (decision 38, charts 1 to 5): capacity and
// idle share per pool from its GPUPoolHistory, refusals and waits per day
// from the same histories, GB-hours per team and the reservations started
// and ended per day from the billing records. The portal reads, with its
// own ServiceAccount, one GPUPoolHistory per pool of its list (a Get each,
// never a list), and the billing months through the bounded month reads of
// the Billing page. Administrators only (route checks the fresh
// administrator check); drawn on the server, nothing needs a script.

const (
	routeAdminOverview = "/admin/overview"
	// overviewDays is the Overview's window: 30 UTC days to today.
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

// overviewPool is a pool's capacity and idle share.
type overviewPool struct {
	Name, Title    string
	Capacity, Idle chartBlock
	// IdleToday is the idle share of the last 24 hours in words.
	IdleToday string
}

// adminOverviewPage is the data of the Overview.
type adminOverviewPage struct {
	Pools []overviewPool
	// GBHours are the pools' GB-hours charts of the month; GBHoursEmpty is
	// said when there are none.
	GBHours                []chartBlock
	GBHoursEmpty           string
	Refused, Wait, Started chartBlock
}

// overviewPage is the charts of the Usage and billing page: the capacity and
// idle share, the GB-hours, the demand and the reservations started and ended.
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
	var daily []*v1alpha1.PoolDaily
	for i, name := range s.cfg.Pools {
		p, h, _ := s.overviewPool(ctx, i, name, cmp.Or(titles[name], name), now)
		if h != nil && h.Spec.Daily != nil {
			daily = append(daily, h.Spec.Daily)
		}
		page.Pools = append(page.Pools, p)
	}
	page.Refused, page.Wait = demandCharts(daily, now)
	page.GBHours, page.GBHoursEmpty, page.Started = s.billingCharts(ctx, &reads, titles, now)
	return page
}

// overviewPool is the capacity and idle share of the pool name, the i-th of
// its page, with the history they come from: nil when it has none or, with
// the error poolHistory logged, when it cannot be read.
func (s *Server) overviewPool(ctx context.Context, i int, name, title string, now time.Time) (overviewPool, *v1alpha1.GPUPoolHistory, error) {
	p := overviewPool{Name: name, Title: title}
	h, err := s.poolHistory(ctx, name)
	switch {
	case err != nil:
		p.Capacity.Empty = "The history of this pool cannot be read now."
	case h == nil:
		p.Capacity.Empty = noHistory("The first hourly point is expected at", now)
	default:
		p.Capacity, p.Idle, p.IdleToday = capacityCharts(strconv.Itoa(i), title, h.Spec.Hourly, now)
	}
	return p, h, err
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

// capacityCharts are a pool's capacity over 30 days as a stacked area of
// held and not found idle, held and idle, held without data (where the history
// keeps it), unavailable and free memory (they sum to the capacity), its idle
// share per day, and the idle share of the last 24 hours in words. Memory
// without data makes a share a range (idleShare), and over hours that do not
// say what had none (history.UnmeasuredHours) it is the least it was. What was
// not found idle is never called active: that is not known.
func capacityCharts(id, title string, h *v1alpha1.PoolHourly, now time.Time) (capacity, idle chartBlock, today string) {
	if h == nil || len(h.CapacityMiB) == 0 || h.StepSeconds <= 0 {
		capacity.Empty = noHistory("The first hourly point is expected at", now)
		return capacity, idle, ""
	}
	step := time.Duration(h.StepSeconds) * time.Second
	n := len(h.CapacityMiB)
	start := h.End.UTC().Add(-time.Duration(n-1) * step)
	at := func(v []int32, i int) int32 {
		if i >= len(v) {
			return charts.NoReading
		}
		return v[i]
	}
	notIdle, idleMiB, unavailable, free, capMiB := noReadings(n), noReadings(n), noReadings(n), noReadings(n), noReadings(n)
	readings := false
	var firstReading time.Time
	before := false // a reading older than the window: a gap is not a young history
	first, end := overviewWindow(now)
	unmeasured, unmeasuredMiB := history.UnmeasuredHours(h), noReadings(n)
	kept := false // the window has an hour that says what had no data
	type sums struct {
		held, idle, unmeasured int64
		counted                time.Duration
		// over: an hour is left out (countedHour); unsaid: one that held
		// memory does not say what had no data.
		over, unsaid bool
	}
	add := func(s *sums, i int) {
		held, idle, without, ok := countedHour(h.CapacityMiB[i], h.HeldMiB[i], h.IdleMiB[i], unmeasured[i])
		if !ok {
			s.over = true
			return
		}
		s.held, s.idle, s.unmeasured, s.counted = s.held+int64(held), s.idle+int64(idle), s.unmeasured+int64(without), s.counted+step
		s.unsaid = s.unsaid || held > 0 && unmeasured[i] == charts.NoReading
	}
	var days [overviewDays]sums
	var last sums // the last 24 hours
	for i := range n {
		c, hd, idl, u := at(h.CapacityMiB, i), at(h.HeldMiB, i), at(h.IdleMiB, i), at(h.UnavailableMiB, i)
		if c == charts.NoReading || hd == charts.NoReading || idl == charts.NoReading || u == charts.NoReading {
			continue
		}
		// shortcut: free is clamped at 0 should an hour hold more than its
		// cards (cards gone mid-hour); the bands then pass the capacity.
		idl = min(idl, hd) // each mean is rounded alone
		m := min(max(unmeasured[i], 0), hd-idl)
		capMiB[i], notIdle[i], idleMiB[i], unmeasuredMiB[i], unavailable[i], free[i] = c, hd-idl-m, idl, m, u, max(c-hd-u, 0)
		t := start.Add(time.Duration(i) * step)
		kept = kept || unmeasured[i] != charts.NoReading && !t.Before(first)
		if t.Before(first) {
			before = true
		}
		if !t.Before(first) && t.Before(now) {
			if !readings {
				firstReading = t
			}
			readings = true
		}
		if d := int(t.Sub(first) / day); !t.Before(first) && t.Before(end) {
			add(&days[d], i)
		}
		if !t.Before(now.Add(-24*time.Hour)) && t.Before(now) {
			add(&last, i)
		}
	}
	switch {
	case !readings && before:
		capacity.Empty = "No hour was recorded in the last 30 days."
		return capacity, idle, ""
	case !readings:
		capacity.Empty = noHistory("The first hourly point is expected at", now)
		return capacity, idle, ""
	}
	// A history younger than the window says since when it exists
	// (decision 42), instead of leaving empty days unexplained; a gap after
	// older readings is not a young history.
	if !before && firstReading.After(first.Add(step)) {
		capacity.Note = "History since " + firstReading.UTC().Format(timeFormat) + ": the earlier days of the chart are empty."
	}
	bands := []charts.Band{
		{Name: "Held, not found idle", Class: "area-held", Values: notIdle},
		{Name: "Held and idle", Class: "area-idle", Values: idleMiB},
	}
	const withoutData = "Held, no data"
	parts := "held and not found idle, held and idle"
	if kept {
		bands = append(bands, charts.Band{Name: withoutData, Class: "area-unmeasured", Values: unmeasuredMiB})
		parts += ", held without data"
	}
	bands = append(bands, charts.Band{Name: "Unavailable", Class: "area-unavailable", Values: unavailable},
		charts.Band{Name: "Free", Class: "area-free", Values: free})
	capacity.Chart = charts.Area{ID: "capacity-" + id, Caption: "Capacity, GB, last 30 days (UTC)",
		Title: "Memory of " + title + ": " + parts + ", unavailable and free", Unit: "GB", Scale: 1024,
		// The window of the idle-share chart beside it (UTC days), so one tick is one day in both.
		From: first, To: end, Start: start, Step: step, Bands: bands}.HTML()
	cols := []charts.Column{{Name: "Capacity", Unit: "GB", Scale: 1024, Values: capMiB}}
	for _, b := range bands {
		if b.Name == withoutData {
			b.Values = unmeasured // "–" where the history does not say
		}
		cols = append(cols, charts.Column{Name: b.Name, Unit: "GB", Scale: 1024, Values: b.Values})
	}
	note := ""
	if kept {
		note = " Held, no data: nobody measured its use; – there is an hour that does not say."
	}
	capacity.Table = charts.Table{Label: "capacity of " + title, Start: start, Step: step, From: first, To: end, Columns: cols, Time: localTime,
		Note: withLocalTimes("One row per span of equal hours, each the mean of its hour; – is an hour without a sample. Unavailable is the free memory of unhealthy cards and cards in maintenance; free is the capacity less the held and the unavailable memory. An hour can show more held than capacity: a reservation outlives the cards of a lost node." + note)}.HTML()

	// A day's share is its idle memory over the held; most adds what had no
	// data, where the day says what had none. It is not the most the share can
	// be: a missing reading restarts the controller's idle clock, and the hours
	// after it miss idle memory too, which the note says on every page.
	shares, most := noReadings(overviewDays), noReadings(overviewDays)
	held, drawn, without, over, unsaid, outage := false, false, false, false, false, false
	percent := func(part, total int64) int32 { return int32(math.Round(100 * float64(part) / float64(total))) }
	for d, s := range days {
		held, over, unsaid, outage = held || s.held > 0, over || s.over, unsaid || s.unsaid, outage || s.unmeasured > 0
		if s.held == 0 || mostlyNoData(s.held, s.unmeasured) {
			continue
		}
		shares[d], drawn = percent(s.idle, s.held), true
		if !s.unsaid {
			most[d], without = percent(s.idle+s.unmeasured, s.held), without || s.unmeasured > 0
		}
	}
	// Said beside the chart on every page that shows it.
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
	if now.Sub(start)%step != 0 {
		closed -= step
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
// day over the window, summed over the pools' daily counts.
func demandCharts(daily []*v1alpha1.PoolDaily, now time.Time) (refused, wait chartBlock) {
	if len(daily) == 0 {
		// Said once for the two charts.
		return chartBlock{Empty: noHistory("The counts of a day are stored with the next hourly point, expected at", now)}, chartBlock{}
	}
	first, end := overviewWindow(now)
	// index is the window's day of slot i of n counts ending at d.End.
	index := func(d *v1alpha1.PoolDaily, i, n int) (int, bool) {
		t := d.End.UTC().Add(-time.Duration(n-1-i) * day)
		return int(t.Sub(first) / day), !t.Before(first) && t.Before(end)
	}
	byReason := map[string][]int32{}
	waits := make([][]int32, overviewDays)
	for k := range waits {
		waits[k] = make([]int32, len(v1alpha1.WaitBucketSeconds)+1)
	}
	for _, d := range daily {
		for _, r := range d.Refused {
			if byReason[r.Reason] == nil {
				byReason[r.Reason] = make([]int32, overviewDays)
			}
			for i, n := range r.Counts {
				if k, ok := index(d, i, len(r.Counts)); ok {
					byReason[r.Reason][k] += n
				}
			}
		}
		for b, c := range d.Waits {
			for i, n := range c.Counts {
				if k, ok := index(d, i, len(c.Counts)); ok && b < len(waits[k]) {
					waits[k][b] += n
				}
			}
		}
	}
	return refusalChart(byReason, first), waitChart(waits, first, end, now)
}

// refusalChart is the refusals per day as stacked bars: every reason when
// there are namedReasons+1 at most, else the namedReasons most frequent and
// the others together.
func refusalChart(byReason map[string][]int32, first time.Time) chartBlock {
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
		return chartBlock{Empty: "No request was refused in the last 30 days."}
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
	grid := charts.Grid{Label: "refusals", Columns: []string{"Day"}, Note: "Requests refused per UTC day, from the pools' histories."}
	for _, b := range bands {
		grid.Columns = append(grid.Columns, b.Name)
	}
	grid.Columns = append(grid.Columns, "Total")
	for k := range overviewDays {
		row := charts.GridRow{Head: localTime(first.Add(time.Duration(k) * day))}
		sum := int32(0)
		for _, b := range bands {
			row.Cells = append(row.Cells, strconv.Itoa(int(b.Values[k])))
			sum += b.Values[k]
		}
		row.Cells = append(row.Cells, strconv.Itoa(int(sum)))
		grid.Rows = append(grid.Rows, row)
	}
	return chartBlock{
		Chart: charts.Bars{ID: "refused", Caption: "Requests refused per day, by reason (UTC days)",
			Title: "Requests refused per day in every pool, by reason", Unit: "requests", Start: first, Step: day, Bands: bands}.HTML(),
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
func waitChart(waits [][]int32, first, end, now time.Time) chartBlock {
	medians, reserved := noReadings(overviewDays), make([]int32, overviewDays)
	waited := false
	for k, b := range waits {
		for _, n := range b {
			reserved[k] += n
		}
		if m, ok := history.MedianWait(b); ok {
			medians[k], waited = seconds32(m), true
		}
	}
	if !waited {
		return chartBlock{Empty: "No request was reserved in the last 30 days."}
	}
	return chartBlock{
		Chart: charts.Line{ID: "wait", Caption: "Median wait before reserved, min, last 30 days (UTC days)",
			Title: "Median wait from request to reserved per day, every pool", Name: "Median wait (to the bucket)", Unit: "min", Scale: 60,
			From: first, To: end, Now: now, Data: charts.Series{Start: first, Step: day, Values: medians}}.HTML(),
		Table: charts.Table{Label: "waits", Start: first, Step: day, From: first, To: end, Time: localTime, Columns: []charts.Column{
			{Name: "Median wait", Unit: "min", Scale: 60, Values: medians},
			{Name: "Reserved", Unit: "requests", Values: reserved},
		}, Note: "The median is interpolated inside its bucket of the waiting-time histogram; – is a day without a request reserved."}.HTML(),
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
	slices.SortFunc(lines, func(a, b billing.Line) int {
		return cmp.Or(b.GBHours().Cmp(a.GBHours()), cmp.Compare(a.Team, b.Team))
	})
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
