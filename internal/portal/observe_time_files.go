package portal

import (
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/history"
	"github.com/fwissem/opengpuaas/internal/portal/charts"
)

// "Download CSV" of Over time (F3): the tables of its page as files, of the
// pools the page shows and with its filters, from the page's reads
// (observedTime): 720 hours or 30 days a pool, four pools. And a card's use
// over the window of its page.
const (
	routeObserveHoursCSV = "/admin/observe/time/hours.csv"
	routeObserveDaysCSV  = "/admin/observe/time/days.csv"
	routeObserveTeamsCSV = "/admin/observe/time/teams.csv"
	routeObserveUsageCSV = routeObserveCard + "/usage.csv"

	observeTableHours observeTable = "pool-hours"
	observeTableDays  observeTable = "pool-days"
	observeTableTeams observeTable = "pool-teams"
	observeTableUsage observeTable = "card-usage"
)

// handleObserveTimeFile serves a table of Over time as a file.
func (s *Server) handleObserveTimeFile(table observeTable) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		page, _, shown, teams, ok := s.observedTime(w, r)
		if !ok {
			return
		}
		if page.Form.Problem != "" {
			s.refuseFile(w, r, routeObserveTime, "Back to Over time")
			return
		}
		var columns []string
		var rows [][]csvCell
		notes := page.Notes[:len(page.Notes):len(page.Notes)]
		switch table {
		case observeTableTeams:
			columns, rows = teamsCSV(shown, teams, page.Form.Team)
			if teams.why != "" {
				notes = append(notes, teams.why)
			}
			for i := range shown {
				if aside := teams.setAside(shown[i].name, page.Form.Team); aside != "" {
					notes = append(notes, shown[i].title+": "+aside)
				}
			}
			if page.Gone > 0 {
				notes = append(notes, "The hours of "+plural(page.Gone, "pool")+" no longer offered are not in this file")
			}
		case observeTableHours:
			columns, rows = hoursCSV(shown, page.Drawn)
		case observeTableDays:
			columns, rows = daysCSV(shown, page.Drawn)
		}
		if table != observeTableTeams {
			for i := range shown {
				switch t := &shown[i]; {
				case t.unread:
					notes = append(notes, t.title+": "+historyUnread)
				case t.history == nil || table == observeTableHours: // a day without an hour says so itself
					if why := hoursMissing(t.hourly(), page.Drawn); why != "" {
						notes = append(notes, t.title+": "+why)
					}
				}
			}
			if page.Off {
				notes = append(notes, "The activity source is off now: what is held has no data until it is back")
			}
		}
		if page.Form.Team != "" && page.NoRecords {
			notes = append(notes, "Without the billing records the team filter cannot narrow the pools")
		}
		if len(shown) < page.Matching {
			notes = append(notes, "Only pools "+strconv.Itoa(page.From)+" to "+strconv.Itoa(page.To)+" of "+strconv.Itoa(page.Matching)+" are in this file")
		}
		id, _ := auth.FromContext(r.Context())
		s.sendObserveCSV(w, r, id, table, page.Form.observeFilter, columns, append(rows, csvNotes(columns, 0, notes)...))
	}
}

// csvTenths is a figure v rounded as the charts' tables round it.
func csvTenths(v float64) csvCell {
	return csvCell{value: strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64)}
}

// csvShare is a share p in percent to a tenth, or to its first digit when it
// is smaller: a little is never 0.
func csvShare(p float64) csvCell {
	digits := 1
	for scale := 10.0; p > 0 && digits < 12 && math.Round(p*scale) == 0; scale *= 10 {
		digits++
	}
	if digits == 1 {
		return csvTenths(p)
	}
	return csvCell{value: strconv.FormatFloat(p, 'f', digits, 64)}
}

// csvReading is the slot i of v over scale; missing says why it has none.
func csvReading(v []int32, i int, scale float64, missing string) csvCell {
	if i >= len(v) || v[i] == charts.NoReading {
		return csvNoData(missing)
	}
	return csvTenths(float64(v[i]) / scale)
}

// hoursCSV is the capacity table of each pool, one row an hour.
func hoursCSV(shown []timePool, now time.Time) (columns []string, rows [][]csvCell) {
	columns = []string{"pool", "hour", "capacity_gb", "held_not_found_idle_gb", "held_idle_gb", "held_no_data_gb", "unavailable_gb", "free_gb"}
	first, _ := overviewWindow(now)
	for k := range shown {
		p := hourFiguresOf(shown[k].hourly(), now)
		if p == nil {
			continue
		}
		for i := range p.capacity {
			at := p.at(i)
			if at.Before(first) || !at.Before(now) {
				continue
			}
			gb := func(v []int32) csvCell { return csvReading(v, i, 1024, "no sample of this hour") }
			noData := gb(p.capacity)
			if noData.missing == "" {
				noData = csvReading(p.unmeasured, i, 1024, "the hour does not say what was measured")
			}
			rows = append(rows, []csvCell{csvText(shown[k].title), csvTime(at, ""), gb(p.capacity), gb(p.notIdle), gb(p.idle), noData, gb(p.unavailable), gb(p.free)})
		}
	}
	return columns, rows
}

// daysCSV is the idle share and the demand of each pool, one row a UTC day,
// with how many of its hours were counted.
func daysCSV(shown []timePool, now time.Time) (columns []string, rows [][]csvCell) {
	columns = []string{"pool", "day", "found_idle_percent", "found_idle_or_no_data_percent", "hours_counted", "requests_refused", "refused_by_reason", "median_wait_minutes", "requests_reserved"}
	first, _ := overviewWindow(now)
	for k := range shown {
		h := shown[k].history
		if h == nil {
			continue
		}
		p := hourFiguresOf(h.Spec.Hourly, now)
		if p == nil {
			p = &hourFigures{}
		}
		demand := demandDays(h, now)
		for d := range overviewDays {
			idle, most, whyIdle, whyMost := p.days[d].percents()
			row := []csvCell{csvText(shown[k].title), csvTime(first.Add(time.Duration(d)*day), ""),
				csvReading([]int32{idle}, 0, 1, whyIdle), csvReading([]int32{most}, 0, 1, whyMost), csvTenths(demand.recorded[d].Hours())}
			if !demand.counted[d] {
				const why = "not counted"
				rows = append(rows, append(row, csvNoData(why), csvText(""), csvNoData(why), csvNoData(why)))
				continue
			}
			var refused, reserved int64
			reasons := map[string]int64{}
			for reason, n := range demand.byReason {
				reasons[reason] = int64(n[d])
				refused += int64(n[d])
			}
			for _, n := range demand.waits[d] {
				reserved += int64(n)
			}
			wait := csvNoData("no request was reserved")
			if m, ok := history.MedianWait(demand.waits[d]); ok {
				wait = csvTenths(float64(seconds32(m)) / 60)
			}
			rows = append(rows, append(row, csvNumber(refused), csvText(reasonsText(reasons)), wait, csvNumber(reserved)))
		}
	}
	return columns, rows
}

// teamsCSV is the top consumers of each pool: every team, or team alone, with
// its share of the whole pool's GB-hours.
func teamsCSV(shown []timePool, teams teamHours, team string) (columns []string, rows [][]csvCell) {
	columns = []string{"pool", "team", "gb_hours", "share_percent"}
	for k := range shown {
		lines := teams.lines[shown[k].name]
		if len(lines) == 0 {
			continue
		}
		total, _ := sumLines(lines).GBHours().Float64()
		for _, l := range byGBHours(lines) {
			if team != "" && l.Team != team {
				continue
			}
			name, share := csvText(l.Team), csvNoData("nothing was counted")
			if l.Team == "" {
				name = csvText("no team")
			}
			if total > 0 {
				v, _ := l.GBHours().Float64()
				share = csvShare(100 * v / total)
			}
			rows = append(rows, []csvCell{csvText(shown[k].title), name, {value: billing.Decimal(l.GBHours())}, share})
		}
	}
	return columns, rows
}

// handleObserveUsageFile serves a card's use over the window of its page.
func (s *Server) handleObserveUsageFile(w http.ResponseWriter, r *http.Request) {
	rng, _, ok := chartRange(r)
	if !ok {
		s.refuseRange(w, r)
		return
	}
	p, d, ok := s.observedCard(w, r)
	if !ok {
		return
	}
	columns := []string{"from", "memory_used_gb", "compute_percent", "power_watts", "temperature_celsius", "state", "hourly_mean"}
	var rows [][]csvCell
	if why := cardOverTime(&d.fleetCard, d.history, rng, p.Drawn).Charts.Empty; why != "" {
		rows = csvNotes(columns, 0, []string{why})
	} else {
		series, from, hourlyBefore := cardSeries(d.history.spec, rng, p.Drawn)
		start, step := seriesStart(series)
		const none = "no reading"
		for i := range series.MemoryMiB {
			at := start.Add(time.Duration(i) * step)
			if !at.Add(step).After(from) || !at.Before(p.Drawn) {
				continue
			}
			rows = append(rows, []csvCell{csvTime(at, ""), csvReading(series.MemoryMiB, i, 1024, none), csvReading(series.UtilizationPercent, i, 1, none),
				csvReading(series.PowerWatts, i, 1, none), csvReading(series.TemperatureCelsius, i, 1, none), csvState(series.State, i),
				csvYesNo(step >= v1alpha1.HistoryCoarseStep || at.Before(hourlyBefore))})
		}
		if d.sliced() {
			rows = append(rows, csvNotes(columns, 0, []string{"The compute is that of the card's busiest slice"})...)
		}
	}
	id, _ := auth.FromContext(r.Context())
	s.sendObserveCSV(w, r, id, observeTableUsage, observeFilter{}, columns, rows)
}

// csvState is the state of a card in the slot i of v.
func csvState(v []int32, i int) csvCell {
	switch {
	case i >= len(v) || v[i] == charts.NoReading:
		return csvNoData("no reading")
	case v[i]&v1alpha1.CardStateUnhealthy != 0 && v[i]&v1alpha1.CardStateMaintenance != 0:
		return csvText("unhealthy, in maintenance")
	case v[i]&v1alpha1.CardStateUnhealthy != 0:
		return csvText("unhealthy")
	case v[i]&v1alpha1.CardStateMaintenance != 0:
		return csvText("in maintenance")
	}
	return csvText("healthy")
}
