package portal

import (
	"cmp"
	"context"
	"errors"
	"maps"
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
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/history"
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
	t.Charts = drawCard("card", "card "+strconv.Itoa(c.Number)+" of "+c.Title, c.CardView, h.spec, c.sliced(), rng, now)
	if c.pastLimit && t.Charts.Empty != "" {
		t.Charts.Empty = "No usage history is kept for this card: the controller keeps those of " + strconv.Itoa(controller.MaxCardHistories) + " cards at most."
	}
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
		series, from, hourlyBefore := cardSeries(h.spec, rng, now)
		t.Words = useWords(series, c.sliced(), from, hourlyBefore, now)
	}
	return t
}

// useWords are the mean use of series over [from, now) and the share of the
// time without activity, both of the slots with a reading alone; "" without
// one. sliced: the use is that of the card's busiest slice. An hour's mean
// hides a few minutes of work, so of hours only their mean is said, also where
// they fill the slots before hourlyBefore (cardSeries).
func useWords(series *v1alpha1.UsageSeries, sliced bool, from, hourlyBefore, now time.Time) string {
	start, step := seriesStart(series)
	var n, sum, still, hourly int
	for i, v := range series.UtilizationPercent {
		at := start.Add(time.Duration(i) * step)
		if v == v1alpha1.NoReading || !at.Add(step).After(from) || !at.Before(now) {
			continue
		}
		n, sum = n+1, sum+int(v)
		if v < usage.ActivePercent {
			still++
		}
		if at.Before(hourlyBefore) {
			hourly++
		}
	}
	if n == 0 {
		return ""
	}
	what := "Mean GPU use "
	if sliced {
		what = "Mean GPU use of the busiest slice "
	}
	what += shareText(float64(sum), float64(100*n)) + " over the " + spanText(time.Duration(n)*step) + " measured; "
	share := shareText(float64(still), float64(n))
	hides := ""
	if still > 0 {
		hides = ", which can hide short work"
	}
	switch low := "a mean under 1" + nbsp + "%"; {
	case step >= v1alpha1.HistoryCoarseStep:
		return what + share + " of the hours had " + low + hides + "."
	case hourly == n:
		return what + low + " in " + share + " of that time" + hides + "; the figures are hourly means."
	case hourly > 0:
		return what + low + " in " + share + " of that time" + hides + "; the figures before " + hourlyBefore.UTC().Format("15:04 UTC") + " are hourly means."
	}
	return what + "no GPU activity (under 1" + nbsp + "%) in " + share + " of that time."
}

// shareText is part of total in percent; a little is never rounded to 0.
func shareText(part, total float64) string {
	p := 100 * part / total
	if p > 0 && p < 1 {
		return "under 1" + nbsp + "%"
	}
	return strconv.Itoa(int(math.Round(p))) + nbsp + "%"
}

// shareRange is what lies between low and high parts of total in percent, never
// one plain figure.
func shareRange(low, high, total int64) string {
	from, to := shareText(float64(low), float64(total)), shareText(float64(high), float64(total))
	if from == to {
		return "about " + from
	}
	return from + " to " + to
}

// mostlyNoData tells that too much of the memory held has no data to give a
// share: more than half.
func mostlyNoData(held, unmeasured int64) bool { return 2*unmeasured > held }

// idleShare is the idle share of the memory held: plain when all of it has
// data, else from the idle to the idle and all without data, and only the least
// it is over hours that do not say (unsaid). "" is no share.
func idleShare(held, idle, unmeasured int64, unsaid bool) string {
	switch {
	case held == 0 || mostlyNoData(held, unmeasured):
		return ""
	case unsaid:
		return "at least " + shareText(float64(idle), float64(held))
	case unmeasured > 0:
		return shareRange(idle, min(idle+unmeasured, held), held) // each mean is rounded alone
	}
	return shareText(float64(idle), float64(held))
}

// rangeWords says what of a range of idleShare was found: what had no data was
// not.
func rangeWords(held, idle int64, share string) string {
	if strings.HasPrefix(share, "about ") {
		return "a little of it had no data"
	}
	return shareText(float64(idle), float64(held)) + " was found idle, the rest of the range had no data"
}

// noDataShare is the part of the memory held that has no data: the least it was
// over hours that do not say (unsaid).
func noDataShare(held, unmeasured int64, unsaid bool) string {
	share := shareText(float64(unmeasured), float64(held))
	if unsaid {
		return "At least " + share
	}
	return share
}

// timePage is the data of the page of the pools over time.
type timePage struct {
	*observePage
	Pools []poolTime
	// Off tells that nothing on the cluster is measured now; NoRecords that
	// the billing records are off or unread, so there are no lines of teams.
	Off, NoRecords bool
	// Gone is how many pools of the records are no longer offered.
	Gone int
	// Demand is the demand of every pool in the last 24 hours (allDemand).
	Demand string
	// The addresses of the tables of this page's pools as files.
	HoursFile, DaysFile, TeamsFile string
}

// allDemand is the demand of the pools names in the last 24 hours, added up
// from the figures the controller publishes in each pool's status, which the
// page has read: the days are per pool, since a sum of them would need every
// pool's history at each load.
func allDemand(names []string, f *fleet, now time.Time) string {
	if f.poolsUnread {
		return "the pools cannot be read now."
	}
	refused, total, waiting := map[string]int64{}, int64(0), int64(0)
	counted, young := 0, 0
	for i := range f.pools {
		d := f.pools[i].Status.Demand
		if d == nil || !slices.Contains(names, f.pools[i].Name) {
			continue
		}
		counted++
		if demandSince(d, now) != nil {
			young++
		}
		waiting += int64(d.Waiting)
		for _, r := range d.Refused24h {
			refused[r.Reason] += int64(r.Count)
			total += int64(r.Count)
		}
	}
	if counted == 0 {
		return "no figures from the controller yet."
	}
	out := "none refused"
	if total > 0 {
		out = plural(int(total), "request") + " refused (" + reasonsText(refused) + ")"
	}
	if waiting > 0 {
		out += ", " + strconv.FormatInt(waiting, 10) + " waiting now."
	} else {
		out += ", none waiting now."
	}
	if young > 0 {
		out += " The counts of " + plural(young, "pool") + " start only later in that time."
	}
	if n := len(names) - counted; n > 0 {
		out += " Not counted: " + plural(n, "pool") + " without figures yet."
	}
	return out
}

// reasonsText is each reason with its count, the most frequent first.
func reasonsText(counts map[string]int64) string {
	reasons := slices.SortedFunc(maps.Keys(counts), func(a, b string) int {
		return cmp.Or(cmp.Compare(counts[b], counts[a]), cmp.Compare(a, b))
	})
	var out []string
	for _, r := range reasons {
		if counts[r] > 0 {
			out = append(out, r+" "+strconv.FormatInt(counts[r], 10))
		}
	}
	return strings.Join(out, ", ")
}

// poolTime is a pool over 30 days: its figures, its capacity and idle share,
// and its teams by the GB-hours they reserved.
type poolTime struct {
	overviewPool
	// Anchor is the id of its section.
	Anchor string
	Tiles  []tile
	// NoData says how much of the memory held has no data; Unmeasured how
	// many reservations held now are not measured, where there is a chart.
	NoData, Unmeasured string
	Teams              chartBlock
}

// heldNow are the reservations that hold a GPU of a pool now, and how many of
// them are measured: found active or idle.
type heldNow struct{ Total, Measured int }

// heldIn counts the reservations that hold a GPU of pool. One being released is
// left out, and, unless there is no source to poll (off), one without a reading
// that is younger than the longest activity interval, which the controller may
// not have polled yet: neither tells that readings are missing, and the pool's
// history counts neither as unmeasured.
func heldIn(pool string, reservations []v1alpha1.GPUReservation, off bool, now time.Time) heldNow {
	var n heldNow
	for i := range reservations {
		a := &reservations[i]
		if a.Spec.Pool != pool || !holdsDevice(a) || a.Status.Phase == v1alpha1.PhaseReleasing {
			continue
		}
		switch {
		case useOf(a) != useUnknown:
			n.Total, n.Measured = n.Total+1, n.Measured+1
		case off || now.Sub(reservedSince(a)) > maxActivityInterval:
			n.Total++
		}
	}
	return n
}

// CardsLink is the Cards page with the filters of this one.
func (p *timePage) CardsLink() string { return p.Form.address(routeObserveCards, 1) }

// timeTitle is the title of the pool name; one whose only name is its class is
// said to have none, as on the other pages of Observe.
func (f *fleet) timeTitle(name string) string {
	if title := f.titles.of(name); title != name {
		return title
	}
	return untitledPool
}

// timePool is a pool of the page: the i-th of the list, and its history as it
// was read; nil when it has none, or unread.
type timePool struct {
	i           int
	name, title string
	history     *v1alpha1.GPUPoolHistory
	unread      bool
}

// hourly is the hours of the pool's history, nil without any.
func (t *timePool) hourly() *v1alpha1.PoolHourly {
	if t.history == nil {
		return nil
	}
	return t.history.Spec.Hourly
}

// observedTime reads what Over time and its files show: the pools the filters
// choose, observePoolsPerPage a page, each with its history, and the teams;
// false when it answered the request.
func (s *Server) observedTime(w http.ResponseWriter, r *http.Request) (page *timePage, f *fleet, shown []timePool, teams teamHours, ok bool) {
	p, f, _, ok := s.observed(w, r, routeObserveTime)
	if !ok {
		return nil, nil, nil, teams, false
	}
	now, ctx := p.Drawn, r.Context()
	if p.Form.Node == "" && p.Form.Model == "" {
		p.Notes = nil // they are about the cards, which choose no pool here
	}
	teams = s.teamHours(ctx, now)
	page = &timePage{observePage: p, Off: f.off, NoRecords: teams.why != ""}
	more := problemPlaces{Pools: map[string]string{}} // every pool has a section here, with or without a card
	for _, name := range s.cfg.Pools {
		more.Pools[name] = f.timeTitle(name)
	}
	keys := slices.Collect(maps.Keys(teams.aside))
	for _, lines := range teams.lines {
		for _, l := range lines {
			keys = append(keys, l.Key)
		}
	}
	gone := map[string]bool{}
	for _, k := range keys {
		if slices.Contains(s.cfg.Pools, k.Pool) {
			more.Teams = append(more.Teams, k.Team)
		} else {
			gone[k.Pool] = true
		}
	}
	page.Gone = len(gone)
	p.Form.offer(more)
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
		h, err := s.poolHistory(ctx, name)
		shown = append(shown, timePool{i: i, name: name, title: f.timeTitle(name), history: h, unread: err != nil})
	}
	if at > 1 {
		p.Previous = p.Form.address(routeObserveTime, at-1)
	}
	if at < last {
		p.Next = p.Form.address(routeObserveTime, at+1)
	}
	page.HoursFile, page.DaysFile, page.TeamsFile = p.Form.address(routeObserveHoursCSV, at), p.Form.address(routeObserveDaysCSV, at), p.Form.address(routeObserveTeamsCSV, at)
	return page, f, shown, teams, true
}

// historyUnread is said of a pool whose history cannot be read.
const historyUnread = "the history cannot be read now"

// handleObserveTimePage serves the pools over 30 days, observePoolsPerPage a
// page.
func (s *Server) handleObserveTimePage(w http.ResponseWriter, r *http.Request) {
	page, f, shown, teams, ok := s.observedTime(w, r)
	if !ok {
		return
	}
	now := page.Drawn
	page.Demand = allDemand(s.cfg.Pools, f, now)
	for i := range shown {
		t := &shown[i]
		why := ""
		if t.unread {
			why = historyUnread
		}
		op := drawPool(t.i, t.name, t.title, t.history, t.unread, now)
		held := heldIn(t.name, f.inv.reservations, f.off, now)
		pt := poolTime{overviewPool: op, Anchor: "pool-" + strconv.Itoa(t.i), Tiles: poolTiles(t.hourly(), why, now), NoData: sumHours(t.hourly(), now).noData(),
			Teams: teams.chart(strconv.Itoa(t.i), t.name, t.title, page.Form.Team, now)}
		if n := held.Total - held.Measured; n > 0 && op.Capacity.Empty == "" {
			pt.Unmeasured = strconv.Itoa(n) + " of " + plural(held.Total, "reservation") + " held here now " +
				map[bool]string{true: "is", false: "are"}[n == 1] + " not measured."
		}
		page.Pools = append(page.Pools, pt)
	}
	id, _ := auth.FromContext(r.Context())
	data, ok := s.adminPage(w, r, id, "observe")
	if !ok {
		return
	}
	data.ObserveTime, data.Live = page, s.pageVersion(r, id)
	s.render(w, r, "observe_time", data)
}

// timePools are the indexes in names of the pools q chooses: those with a card
// of the node and the model, and with a line of the team or a bill of it set
// aside, when the records say so. A history is its whole pool's, whatever the filter.
func timePools(names []string, f *fleet, q observeFilter, teams teamHours) []int {
	team := q.Team
	q.Team = ""
	var out []int
	for i, name := range names {
		switch {
		case q.Pool != "" && q.Pool != name:
		case (q.Node != "" || q.Model != "") && !slices.ContainsFunc(f.cards, func(c fleetCard) bool { return c.Pool == name && q.has(&c) }):
		case team != "" && teams.why == "" && teams.setAside(name, team) == "" && !slices.ContainsFunc(teams.lines[name], func(l billing.Line) bool { return l.Team == team }):
		default:
			out = append(out, i)
		}
	}
	return out
}

// hourSums are the sums of a pool's history over the window of its charts:
// memory in MiB over the time counted, the time over left out because clearly
// more memory was held than the cards had (a reservation outlives the cards of
// a lost node, and such an hour has no share), and when the newest hour closed.
// unmeasured is the part of held that has no data. unsaid is the memory held in
// hours that do not say (recorded before the history kept it, or by an older
// controller): there what was not found idle may have had no data either.
type hourSums struct {
	capacity, held, idle, unmeasured, unsaid int64
	counted, over                            time.Duration
	closed                                   time.Time
}

// overHeld is the part of the capacity, 1 in overHeld, by which an hour may
// hold more and still be a full one: a slice that changes hands can be held
// twice for a moment.
const overHeld = 100

// countedHour is what an hour counts in the shares of a pool, on every page:
// its memory held, cut at the capacity c, and of that the idle and what is
// known to have no data, since each mean is rounded alone. ok is false for an
// hour that has no share: clearly more was held than the cards had.
func countedHour(c, held, idle, unmeasured int32) (h, i, u int32, ok bool) {
	if held-c > c/overHeld {
		return 0, 0, 0, false
	}
	h = min(held, c)
	i = min(idle, h)
	return h, i, min(max(unmeasured, 0), h-i), true
}

func sumHours(h *v1alpha1.PoolHourly, now time.Time) hourSums {
	var s hourSums
	if h == nil || h.StepSeconds <= 0 {
		return s
	}
	first, _ := overviewWindow(now)
	step, n := time.Duration(h.StepSeconds)*time.Second, len(h.CapacityMiB)
	unmeasured := history.UnmeasuredHours(h)
	for i := range min(n, len(h.HeldMiB), len(h.IdleMiB)) {
		c, held, idle, at := h.CapacityMiB[i], h.HeldMiB[i], h.IdleMiB[i], h.End.Add(-time.Duration(n-1-i)*step)
		if c == charts.NoReading || held == charts.NoReading || idle == charts.NoReading || at.Before(first) || !at.Before(now) {
			continue
		}
		s.closed = at.Add(step)
		held, idle, without, ok := countedHour(c, held, idle, unmeasured[i])
		if !ok {
			s.over += step
			continue
		}
		s.capacity, s.held, s.idle, s.counted = s.capacity+int64(c), s.held+int64(held), s.idle+int64(idle), s.counted+step
		s.unmeasured += int64(without)
		if unmeasured[i] == charts.NoReading {
			s.unsaid += int64(held)
		}
	}
	return s
}

// noData says how much of the memory held has no data, "" for none.
func (s hourSums) noData() string {
	if s.unmeasured == 0 {
		return ""
	}
	return noDataShare(s.held, s.unmeasured, s.unsaid > 0) + " of the memory held in these hours has no data."
}

// poolTiles are the figures of a pool's window: the memory held and not found
// idle, of the capacity, and the idle share, of the memory held, over the hours
// recorded alone, and how many those are. why says that the history cannot be
// read. Memory without data makes both a range, called an estimate and never
// all found idle, and no figure when it is over
// half of what was held. Over hours that do not say (hourSums.unsaid) the first
// is the most it can be and the second the least.
func poolTiles(h *v1alpha1.PoolHourly, why string, now time.Time) []tile {
	const noData = "no data"
	out := []tile{{Label: "Held, not found idle", Figure: noData}, {Label: "Found idle", Figure: noData}, {Label: "Hours recorded", Figure: noData}}
	s := sumHours(h, now)
	switch {
	case why != "":
	case h == nil || len(h.CapacityMiB) == 0:
		why = "no history yet"
	case s.counted+s.over == 0:
		why = noRecentHour
	}
	if why != "" {
		out[0].Note, out[1].Note, out[2].Note = why, why, why
		return out
	}
	text := hoursText
	first, _ := overviewWindow(now)
	const over = "left out, with more held than the cards had"
	hours := text(s.counted) + " recorded" // that the shares are of
	out[2].Figure, out[2].Note = text(s.counted+s.over), "of "+text(now.Sub(first))+"; newest closed "+agoText(now, s.closed)
	switch {
	case s.counted == 0:
		out[0].Note = "more was held than the cards had in every hour recorded"
		out[1].Note, out[2].Note = out[0].Note, out[2].Note+"; all "+over
		return out
	case s.over > 0:
		hours = text(s.counted) + " counted"
		out[2].Note += "; " + text(s.over) + " of them " + over
	}
	if mostlyNoData(s.held, s.unmeasured) {
		out[0].Note = "over half of the held memory has no data"
		out[1].Note = out[0].Note
		return out
	}
	out[0].Note = "the pool had no card"
	if s.capacity > 0 {
		notIdle := s.held - s.idle
		out[0].Note = "of the pool's memory, mean of the " + hours
		switch most := shareText(float64(notIdle), float64(s.capacity)); {
		case s.unsaid > 0:
			out[0].Figure = "at most " + most
		case s.unmeasured > 0:
			out[0].Label += " (estimate)"
			out[0].Figure = shareRange(notIdle-s.unmeasured, notIdle, s.capacity)
			if strings.HasPrefix(out[0].Figure, "about ") {
				out[0].Note += ": a little of it had no data"
			} else {
				out[0].Note += ": the low end leaves out what had no data"
			}
		default:
			out[0].Figure = most
		}
	}
	switch {
	case s.held == 0:
		out[1].Note = "nothing was held in the " + hours
	case s.idle == 0 && s.unsaid > 0: // "at least 0 %" says nothing
		out[1].Note = "older hours do not say if the GPU was measured"
	default:
		out[1].Figure, out[1].Note = idleShare(s.held, s.idle, s.unmeasured, s.unsaid > 0), "of the memory held in the "+hours
		if s.unsaid == 0 && s.unmeasured > 0 {
			out[1].Label = "Idle share (estimate)"
			out[1].Note += ": " + rangeWords(s.held, s.idle, out[1].Figure)
		}
	}
	return out
}

// teamHours are the GB-hours each team reserved in each pool over the window
// of the pools' charts, from the billing records counted at at; why says that
// there are none to read.
type teamHours struct {
	lines map[string][]billing.Line
	// aside are, by team and pool, the months read, in order, whose report has
	// a bill with hours that cannot be right (decision 103): it is in no line.
	// Its dates are the ones that are wrong, so they do not say whether it is
	// in the window.
	aside map[billing.Key][]billing.Month
	at    time.Time
	why   string
}

// setAside says which bills of pool, of team when it is set, are in no line,
// "" without one.
func (t teamHours) setAside(pool, team string) string {
	var months []string
	for k, ms := range t.aside {
		if k.Pool != pool || team != "" && k.Team != team {
			continue
		}
		for _, m := range ms {
			months = append(months, m.String())
		}
	}
	slices.Sort(months)
	months = slices.Compact(months)
	if len(months) == 0 {
		return ""
	}
	names := months[len(months)-1]
	if before := months[:len(months)-1]; len(before) > 0 {
		names = strings.Join(before, ", ") + " and " + names
	}
	return "Bills of " + names + " with hours that cannot be right are not counted here: Usage and billing names them, month by month."
}

// teamHours reads the months of the window, three at most (30 days from 1
// March), through the cache of Usage and billing.
func (s *Server) teamHours(ctx context.Context, now time.Time) teamHours {
	if s.billing == nil {
		return teamHours{why: billingOffText}
	}
	first, _ := overviewWindow(now)
	out := teamHours{at: now, lines: map[string][]billing.Line{}, aside: map[billing.Key][]billing.Month{}}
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
			k := billing.Key{Team: row.Team, Pool: row.Pool}
			if row.Impossible {
				out.aside[k] = append(out.aside[k], m)
				continue
			}
			// A row ends in its month, and by now: only its start can lie
			// before the window.
			secs := row.Seconds
			if row.Start.Before(first) {
				secs -= int64(first.Sub(row.Start) / time.Second)
			}
			if secs <= 0 {
				continue
			}
			if sums[k] == nil {
				sums[k] = new(big.Int)
			}
			sums[k].Add(sums[k], new(big.Int).Mul(big.NewInt(row.Memory), big.NewInt(secs)))
		}
	}
	for k, byteSeconds := range sums {
		l := billing.NewLine(k)
		l.ByteSeconds = byteSeconds
		out.lines[k.Pool] = append(out.lines[k.Pool], l)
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
	total, _ := sumLines(lines).GBHours().Float64()
	if team != "" {
		lines = slices.DeleteFunc(slices.Clone(lines), func(l billing.Line) bool { return l.Team != team })
	}
	aside := t.setAside(pool, team)
	switch {
	case len(lines) == 0 && aside != "":
		return chartBlock{Empty: aside + " No other bill counts in the last 30 days."}
	case len(lines) == 0:
		return chartBlock{Empty: "No team reserved this pool in the last 30 days."}
	}
	b := teamChart(charts.HBars{ID: "teams-" + id, Caption: "GB-hours reserved per team, last 30 days (UTC days)",
		Title: "GB-hours reserved per team in " + title + ", last 30 days", Name: "GB-hours"},
		charts.Grid{Label: "top consumers of " + title, Columns: []string{"Team", "GB-hours", "Share of the pool’s GB-hours"},
			Note: "The memory reserved times the hours billing counts, used or not: without those paused for an unhealthy card, where that is set."},
		lines, func(l billing.Line, _ *charts.Bar) string {
			v, _ := l.GBHours().Float64()
			return shareText(v, total)
		})
	b.Note = "Reserved memory times hours, from the billing records, counted " + agoText(now, t.at) + "."
	if aside != "" {
		b.Note += " " + aside
	}
	return b
}
