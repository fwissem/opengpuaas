package portal

import (
	"context"
	"errors"
	"math"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/portal/charts"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// Observe over time (F3): a card over 24 hours or 14 days, on its own page,
// and the pools over 30 days with the teams that reserved the most. Drawn
// from the histories the controller keeps and the billing records, by the
// charts of Pools and cards (drawCard) and of Usage and billing
// (overviewPool, teamChart). Every window is a span of UTC, so a day the
// clocks change is a day like the others.
const (
	routeObserveTime = "/admin/observe/time"
	// observePoolsPerPage bounds the pools of a page, and so the histories it
	// reads, one Get each: a pool's charts and tables are up to 720 hours.
	observePoolsPerPage = 4
)

// cardHistoryRead is a card's usage history as its page read it: spec, nil
// when it has none yet, or err. off tells that nothing on the cluster is
// measured.
type cardHistoryRead struct {
	spec *v1alpha1.GPUUsageHistorySpec
	err  error
	off  bool
}

// cardTime is a card over time (the block "cardovertime"): its charts over
// the window Range, or why there are none.
type cardTime struct {
	// Path is the card's page, for the links to the two windows.
	Range, Path string
	// Words are the mean use and the share of time without activity; Age is
	// how old the newest reading of the window's series is. "" when not known.
	Words, Age string
	Charts     *cardCharts
}

// cardOverTime is the card c over the window rng, range24h or range14d, from
// the history h its page has read: no read of its own.
func cardOverTime(c *fleetCard, h cardHistoryRead, rng string, now time.Time) *cardTime {
	t := &cardTime{Range: rng, Path: c.Path(), Charts: &cardCharts{}}
	switch {
	case errors.Is(h.err, errNoAppNamespace):
		t.Charts.Empty = "The portal reads no usage history."
		return t
	case h.err != nil:
		t.Charts.Empty = "The usage history of this card cannot be read now."
		return t
	case h.off && (h.spec == nil || !hasAnyReading(h.spec)):
		t.Charts.Empty = "Usage is not measured on this cluster."
		return t
	}
	t.Charts = drawCard("card", "card "+strconv.Itoa(c.Number)+" of "+c.Title, c.CardView, h.spec, rng, now)
	if h.spec == nil {
		return t
	}
	rings := []*v1alpha1.UsageSeries{h.spec.Fine, h.spec.Coarse}
	if rng == range14d {
		rings = rings[1:]
	}
	for _, ring := range rings {
		if _, closed := lastReading(ring); !closed.IsZero() {
			t.Age = "Newest reading " + agoText(now, closed) + "."
			break
		}
	}
	if t.Charts.Empty == "" {
		series, from, _ := cardSeries(h.spec, rng, now)
		t.Words = useWords(series, !c.card.Whole(), from, now)
	}
	return t
}

// useWords are the mean use of series over [from, now) and the share of the
// time without activity, both of the slots with a reading alone; "" without
// one. sliced: the use is that of the card's busiest slice.
func useWords(series *v1alpha1.UsageSeries, sliced bool, from, now time.Time) string {
	start, step := seriesStart(series)
	var n, sum, still int
	for i, v := range series.UtilizationPercent {
		at := start.Add(time.Duration(i) * step)
		if v == v1alpha1.NoReading || !at.Add(step).After(from) || !at.Before(now) {
			continue
		}
		n, sum = n+1, sum+int(v)
		if v < usage.ActivePercent {
			still++
		}
	}
	if n == 0 {
		return ""
	}
	what := "Mean GPU use "
	if sliced {
		what = "Mean GPU use of the busiest slice "
	}
	return what + shareText(float64(sum), float64(100*n)) + " over the " + spanText(time.Duration(n)*step) +
		" measured; no GPU activity (under 1" + nbsp + "%) in " + shareText(float64(still), float64(n)) + " of that time."
}

// shareText is part of total in percent; a little is never rounded to 0.
func shareText(part, total float64) string {
	p := 100 * part / total
	if p > 0 && p < 1 {
		return "under 1" + nbsp + "%"
	}
	return strconv.Itoa(int(math.Round(p))) + nbsp + "%"
}

// timePage is the data of the page of the pools over time.
type timePage struct {
	*observePage
	Pools []poolTime
	// Off tells that nothing on the cluster is measured now.
	Off bool
}

// poolTime is a pool over 30 days: its figures, its capacity and idle share,
// and its teams by the GB-hours they reserved.
type poolTime struct {
	overviewPool
	// Anchor is the id of its section.
	Anchor string
	Tiles  []tile
	Teams  chartBlock
}

// TimeLink is the page of the pools over time with the filters of this one.
func (p *observePage) TimeLink() string { return p.Form.address(routeObserveTime, 1) }

// handleObserveTimePage serves the pools over 30 days, observePoolsPerPage a
// page.
func (s *Server) handleObserveTimePage(w http.ResponseWriter, r *http.Request) {
	p, f, _, ok := s.observed(w, r, routeObserveTime)
	if !ok {
		return
	}
	now, ctx := p.Drawn, r.Context()
	page := &timePage{observePage: p, Off: f.off}
	if p.Form.Node == "" && p.Form.Model == "" {
		p.Notes = nil // they are about the cards, which choose no pool here
	}
	teams := s.teamHours(ctx, now)
	chosen := timePools(s.cfg.Pools, f, p.Form.observeFilter, teams)
	at, valid := pageNumber(r.URL.Query())
	if !valid {
		p.Form.Problem = strings.TrimSpace(p.Form.Problem + " The page number is not valid and is ignored.")
	}
	last := max((len(chosen)+observePoolsPerPage-1)/observePoolsPerPage, 1)
	at = min(at, last)
	p.From, p.Matching = (at-1)*observePoolsPerPage+1, len(chosen)
	p.To = min(at*observePoolsPerPage, len(chosen))
	for _, i := range chosen[p.From-1 : p.To] {
		name := s.cfg.Pools[i]
		op, h, err := s.overviewPool(ctx, i, name, f.titles.of(name), now)
		why := ""
		if err != nil {
			why = "the history cannot be read now"
		}
		if f.off {
			op.IdleToday = "" // nothing held can be found idle
		}
		var hourly *v1alpha1.PoolHourly
		if h != nil {
			hourly = h.Spec.Hourly
		}
		page.Pools = append(page.Pools, poolTime{overviewPool: op, Anchor: "pool-" + strconv.Itoa(i),
			Tiles: poolTiles(hourly, why, f.off, now), Teams: teams.chart(strconv.Itoa(i), name, op.Title, p.Form.Team, now)})
	}
	if at > 1 {
		p.Previous = p.Form.address(routeObserveTime, at-1)
	}
	if at < last {
		p.Next = p.Form.address(routeObserveTime, at+1)
	}
	id, _ := auth.FromContext(ctx)
	data, ok := s.adminPage(w, r, id, "observe")
	if !ok {
		return
	}
	data.ObserveTime, data.Live = page, s.pageVersion(r, id)
	s.render(w, r, "observe_time", data)
}

// timePools are the indexes in names of the pools q chooses: those with a card
// of the node and the model, and with a line of the team, when the records say
// so. A history is its whole pool's, whatever the filter.
func timePools(names []string, f *fleet, q observeFilter, teams teamHours) []int {
	team := q.Team
	q.Team = ""
	var out []int
	for i, name := range names {
		switch {
		case q.Pool != "" && q.Pool != name:
		case (q.Node != "" || q.Model != "") && !slices.ContainsFunc(f.cards, func(c fleetCard) bool { return c.Pool == name && q.has(&c) }):
		case team != "" && teams.why == "" && !slices.ContainsFunc(teams.lines[name], func(l billing.Line) bool { return l.Team == team }):
		default:
			out = append(out, i)
		}
	}
	return out
}

// poolTiles are the figures of a pool's window: the utilisation (the memory
// held and active, of the capacity) and the idle share (of the memory held),
// over the hours measured alone, and how many those are. why says that the
// history cannot be read. off: nobody measures, so what is held is never
// found idle and neither share is a figure.
func poolTiles(h *v1alpha1.PoolHourly, why string, off bool, now time.Time) []tile {
	const (
		utilisation, idleShare, measured = "Utilisation", "Idle share", "Measured"
		noData                           = "no data"
	)
	none := func(why string) []tile {
		return []tile{{Label: utilisation, Figure: noData, Note: why}, {Label: idleShare, Figure: noData, Note: why}, {Label: measured, Figure: noData, Note: why}}
	}
	if why != "" {
		return none(why)
	}
	if h == nil || h.StepSeconds <= 0 || len(h.CapacityMiB) == 0 {
		return none("no history yet")
	}
	first, _ := overviewWindow(now)
	step, n := time.Duration(h.StepSeconds)*time.Second, len(h.CapacityMiB)
	var capacity, held, idle int64
	var hours int
	var closed time.Time
	for i := range min(n, len(h.HeldMiB), len(h.IdleMiB)) {
		at := h.End.Add(-time.Duration(n-1-i) * step)
		if h.CapacityMiB[i] == charts.NoReading || h.HeldMiB[i] == charts.NoReading || h.IdleMiB[i] == charts.NoReading ||
			at.Before(first) || !at.Before(now) {
			continue
		}
		capacity, held, idle = capacity+int64(h.CapacityMiB[i]), held+int64(h.HeldMiB[i]), idle+int64(h.IdleMiB[i])
		hours, closed = hours+1, at.Add(step)
	}
	if hours == 0 {
		return none("no hour measured in the last 30 days")
	}
	hoursText := func(d time.Duration) string { return strconv.Itoa(int(d/time.Hour)) + nbsp + "h" }
	out := []tile{
		{Label: utilisation, Figure: noData, Note: "the pool had no card"},
		{Label: idleShare, Figure: noData, Note: "nothing was held in the last 30 days"},
		{Label: measured, Figure: hoursText(time.Duration(hours) * step), Note: "of " + hoursText(now.Sub(first)) + "; newest hour closed " + agoText(now, closed)},
	}
	if off {
		out[0].Note, out[1].Note = whySourceOff, whySourceOff
		return out
	}
	if capacity > 0 {
		out[0].Figure, out[0].Note = shareText(float64(held-idle), float64(capacity)), "mean of 30 days, memory held and active"
	}
	if held > 0 {
		out[1].Figure, out[1].Note = shareText(float64(idle), float64(held)), "of the memory held in 30 days"
	}
	return out
}

// teamHours are the GB-hours each team reserved in each pool over the window
// of the pools' charts, from the billing records counted at at; why says that
// there are none to read.
type teamHours struct {
	lines map[string][]billing.Line
	at    time.Time
	why   string
}

// teamHours reads the months of the window, three at most (30 days from 1
// March), through the cache of Usage and billing.
func (s *Server) teamHours(ctx context.Context, now time.Time) teamHours {
	if s.billing == nil {
		return teamHours{why: billingOffText}
	}
	first, _ := overviewWindow(now)
	out := teamHours{at: now, lines: map[string][]billing.Line{}}
	sums := map[billing.Key]*big.Int{}
	for m := billing.MonthOf(first); !m.Start().After(now); m = billing.MonthOf(m.End()) {
		rs, err := s.monthRecords(ctx, m)
		if err != nil {
			s.log.Error("reading the billing records failed", "month", m.String(), "error", err)
			return teamHours{why: billingUnreadText}
		}
		rows, at := s.billingRows(m, rs, now)
		if at.Before(out.at) {
			out.at = at
		}
		for _, row := range rows {
			// A row ends in its month, and by now: only its start can lie
			// before the window.
			secs := row.Seconds
			if row.Start.Before(first) {
				secs -= int64(first.Sub(row.Start) / time.Second)
			}
			if secs <= 0 {
				continue
			}
			k := billing.Key{Team: row.Team, Pool: row.Pool}
			if sums[k] == nil {
				sums[k] = new(big.Int)
			}
			sums[k].Add(sums[k], new(big.Int).Mul(big.NewInt(row.Memory), big.NewInt(secs)))
		}
	}
	for k, byteSeconds := range sums {
		out.lines[k.Pool] = append(out.lines[k.Pool], billing.Line{Key: k, ByteSeconds: byteSeconds, CardSeconds: new(big.Int), UnpricedByteSeconds: new(big.Int)})
	}
	return out
}

// chart draws the teams of pool, the most GB-hours first, each with its share
// of the pool's; team, when set, alone.
func (t teamHours) chart(id, pool, title, team string, now time.Time) chartBlock {
	if t.why != "" {
		return chartBlock{Empty: t.why}
	}
	lines := t.lines[pool]
	if len(lines) == 0 {
		return chartBlock{Empty: "No team reserved this pool in the last 30 days."}
	}
	total, _ := sumLines(lines).GBHours().Float64()
	if team != "" {
		lines = slices.DeleteFunc(slices.Clone(lines), func(l billing.Line) bool { return l.Team != team })
	}
	b := teamChart(charts.HBars{ID: "teams-" + id, Caption: "GB-hours reserved per team, last 30 days (UTC days)",
		Title: "GB-hours reserved per team in " + title + ", last 30 days", Name: "GB-hours"},
		charts.Grid{Label: "top consumers", Columns: []string{"Team", "GB-hours", "Share of the pool’s GB-hours"},
			Note: "The memory reserved times the hours it was held, used or not, from the billing records."},
		lines, func(l billing.Line, _ *charts.Bar) string {
			v, _ := l.GBHours().Float64()
			return shareText(v, total)
		})
	b.Note = "Reserved memory times hours, from the billing records, counted " + agoText(now, t.at) + "."
	return b
}
