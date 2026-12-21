package portal

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/portal/charts"
)

// timeCard is a whole card of 80 GB, or one in slices, for cardOverTime.
func timeCard(t *testing.T, whole bool) *fleetCard {
	t.Helper()
	s := observeServer(t)
	pool := "pool-a"
	if whole {
		pool = "pool-b"
	}
	return &fleetCard{CardView: poolCards(t, s, pool)[0], Key: "card-0123456789abcdef", Pool: pool, Title: "SIM-A 80 GB"}
}

// timeHistory is a card's history up to now: 24 hours of 5-minute slots, the
// first half at 50 % and the second at 0 %, without a reading for an hour in
// between; and 14 days by the hour at 20 %, without a reading for a day.
func timeHistory(now time.Time) *v1alpha1.GPUUsageHistorySpec {
	use := append(repeat(144, 50), repeat(144, 0)...)
	mem := repeat(288, 20480)
	for i := 144; i < 156; i++ {
		use[i], mem[i] = -1, -1
	}
	hourUse, hourMem := repeat(336, 20), repeat(336, 10240)
	for i := 100; i < 124; i++ {
		hourUse[i], hourMem[i] = -1, -1
	}
	return &v1alpha1.GPUUsageHistorySpec{Fine: usageSeries(now.Add(-5*time.Minute), 5*time.Minute, mem, use),
		Coarse: usageSeries(now.Add(-time.Hour), time.Hour, hourMem, hourUse)}
}

// cardTimeText is what a card's block says and draws, as text.
func cardTimeText(c *cardTime) string {
	out := c.Words + "\n" + c.Age + "\n" + c.Charts.Empty + "\n" + string(c.Charts.Table)
	for _, h := range c.Charts.Charts {
		out += "\n" + string(h)
	}
	return strings.ReplaceAll(html.UnescapeString(out), nbsp, " ")
}

// TestCardOverTime: a card's memory and use over 24 hours or 14 days, each
// with the range in its caption, its table, the mean and the share without
// activity of the time measured, and the age of the newest reading. A gap is
// a gap in the line and "–" in the table, never 0.
func TestCardOverTime(t *testing.T) {
	t.Parallel()
	now := billingNow
	c := timeCard(t, true)
	h := cardHistoryRead{spec: timeHistory(now.Add(-3 * time.Minute).Truncate(5 * time.Minute))}

	fine := cardOverTime(c, h, range24h, now)
	text := cardTimeText(fine)
	containsAll(t, "24 hours", text, "GPU memory used, GB, last 24 hours (UTC)", "GPU use, %, last 24 hours (UTC)",
		// 143 slots at 50 % (one is older than the window) and 132 at 0 %.
		"Mean GPU use 26 % over the 22 h measured; no GPU activity (under 1 %) in 48 % of that time.",
		"Newest reading 5 min ago.", "no reading in 13 of 288 slots", "<td class=\"num\">–</td>")
	if fine.Range != range24h || fine.Path != "/admin/observe/cards/card-0123456789abcdef" {
		t.Errorf("range %q path %q", fine.Range, fine.Path)
	}
	if len(fine.Charts.Charts) != 2 {
		t.Fatalf("%d charts, want memory and use", len(fine.Charts.Charts))
	}
	// Two runs of readings: two pen-downs in the line.
	if m := regexp.MustCompile(`<path class="line" d="([^"]*)"`).FindStringSubmatch(string(fine.Charts.Charts[1])); m == nil || strings.Count(m[1], "M") != 2 {
		t.Errorf("the gap is not a gap in the line: %q", m)
	}

	long := cardTimeText(cardOverTime(c, h, range14d, now))
	containsAll(t, "14 days", long, "GPU memory used, GB, last 14 days (UTC)", "GPU use, %, last 14 days (UTC)",
		"Mean GPU use 20 % over the 13 d measured; no GPU activity (under 1 %) in 0 % of that time.", "in slots of 1 h", "<td class=\"num\">–</td>")
	if strings.Contains(long, "24 hours") {
		t.Error("the 14 days speak of 24 hours")
	}

	containsAll(t, "a card in slices", cardTimeText(cardOverTime(timeCard(t, false), h, range14d, now)),
		"GPU use, busiest slice, %, last 14 days (UTC)", "Mean GPU use of the busiest slice 20 %")

	// A maintenance date in the 14 days is written with its day.
	c.Maintenance = now.Add(-50 * time.Hour).Format(time.RFC3339)
	containsAll(t, "the maintenance", cardTimeText(cardOverTime(c, h, range14d, now)), "Maintenance from 17 Jan, 22:00 UTC")
}

// TestCardOverTimeWithoutFigures: each reason for no chart in its own words,
// and no figure beside it.
func TestCardOverTimeWithoutFigures(t *testing.T) {
	t.Parallel()
	now := billingNow
	c := timeCard(t, true)
	young := &v1alpha1.GPUUsageHistorySpec{Fine: usageSeries(now.Add(-5*time.Minute), 5*time.Minute, repeat(3, 1024), repeat(3, 10))}
	stale := &v1alpha1.GPUUsageHistorySpec{Fine: usageSeries(now.Add(-20*day), 5*time.Minute, repeat(3, 1024), repeat(3, 10)),
		Coarse: usageSeries(now.Add(-20*day), time.Hour, repeat(3, 1024), repeat(3, 10))}
	for _, tt := range []struct {
		name string
		h    cardHistoryRead
		rng  string
		want string
	}{
		{"no history", cardHistoryRead{}, range24h, "No measurements yet. The first is expected within 6 min."},
		{"no history, 14 days", cardHistoryRead{}, range14d, "No measurements yet. The first is expected within 2 h."},
		{"nothing measured", cardHistoryRead{off: true}, range24h, "Usage is not measured on this cluster."},
		{"unread", cardHistoryRead{err: errors.New("the API is down")}, range24h, "The usage history of this card cannot be read now."},
		{"no namespace", cardHistoryRead{err: errNoAppNamespace}, range14d, "The portal reads no usage history."},
		{"young, 14 days", cardHistoryRead{spec: young}, range14d, "No measurements yet. The first is expected at 2026-01-20 01:01 UTC."},
		{"stale, 24 hours", cardHistoryRead{spec: stale}, range24h, "No measurement in the last 24 hours."},
		{"stale, 14 days", cardHistoryRead{spec: stale}, range14d, "No measurement in the last 14 days."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := cardOverTime(c, tt.h, tt.rng, now)
			if got.Charts.Empty != tt.want || got.Words != "" || len(got.Charts.Charts) != 0 {
				t.Errorf("got %q, words %q, %d charts; want %q", got.Charts.Empty, got.Words, len(got.Charts.Charts), tt.want)
			}
		})
	}
	// Readings in the other window keep their age.
	if got := cardOverTime(c, cardHistoryRead{spec: stale}, range14d, now); got.Age != "Newest reading 19 d ago." {
		t.Errorf("age %q", got.Age)
	}
}

// TestObserveTimeIsTheSameInEveryZone: the windows are spans of UTC, so the
// day the clocks change is a day of 24 slots, whatever zone the clock of the
// portal is in.
func TestObserveTimeIsTheSameInEveryZone(t *testing.T) {
	t.Parallel()
	paris, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC), time.Date(2026, 10, 25, 10, 0, 0, 0, time.UTC)} {
		h := poolHourly(at)
		draw := func(now time.Time) string {
			capacity, idle, today := capacityCharts("0", "p", h, now)
			var b strings.Builder
			for _, x := range poolTiles(h, "", false, now) {
				b.WriteString(x.Figure + x.Note)
			}
			for _, rng := range []string{range24h, range14d} {
				b.WriteString(cardTimeText(cardOverTime(timeCard(t, true), cardHistoryRead{spec: timeHistory(at)}, rng, now)))
			}
			return string(capacity.Chart+capacity.Table+idle.Chart+idle.Table) + today + b.String()
		}
		if utc, local := draw(at), draw(at.In(paris)); utc != local {
			t.Errorf("%s: the page differs with the zone of the clock", at)
		}
	}
}

// timeServer is overviewServer (120 GB-hours of pool-a on 10 January, 20 of
// team-a and 100 of team-b) with a reservation of team-c that ended 24 hours
// into the window (240 GB-hours of it count) and one of team-a that holds
// 5 GB for 12 hours now.
func timeServer(t *testing.T) testServer {
	t.Helper()
	s := overviewServer(t)
	mem, ok := s.srv.billing.(*billing.Memory)
	if !ok {
		t.Fatal("no billing records in memory")
	}
	open := billed("a2", "team-a", "team-a", 5, billingNow.Add(-12*time.Hour), 0, nil)
	open.Intervals[0].End, open.Intervals[0].CloseReason, open.EndReason = time.Time{}, "", ""
	putRecords(t, mem, billed("c1", "team-c", "team-c", 10, time.Date(2025, 12, 20, 0, 0, 0, 0, time.UTC), 72, nil), open)
	return s
}

// TestObserveTimePools: per pool the utilisation and the idle share of the
// 30 days with the hours they are measured over and the age of the newest,
// their charts, and the teams by the GB-hours they reserved in the window,
// across the month's end and up to now for what is still held.
func TestObserveTimePools(t *testing.T) {
	t.Parallel()
	s := timeServer(t)
	page := s.do(http.MethodGet, routeObserveTime, "root").Body.String()
	first := strings.ReplaceAll(section(t, page, "pool-0"), nbsp, " ")
	wantTiles(t, first, map[string]string{"Utilisation": "26 %", "Idle share": "33 %", "Measured": "672 h"})
	containsAll(t, "pool-a", first, "of 696 h", "newest hour closed just now", "Capacity, GB, last 30 days (UTC)", "Idle share of held memory, %, last 30 days (UTC days)",
		"GB-hours reserved per team, last 30 days (UTC days)", "counted just now", "Top consumers")
	rows := tableRows(t, first, "Share of the pool")
	want := [][]string{{"Team", "GB-hours", "Share of the pool’s GB-hours"}, {"team-c", "240.000000", "57 %"}, {"team-b", "100.000000", "24 %"}, {"team-a", "80.000000", "19 %"}}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Errorf("top consumers %q, want %q", rows, want)
	}
	if charts, tables := strings.Count(first, `<figure class="chart">`), strings.Count(first, `<details class="chart-table">`); charts != 3 || tables != 3 {
		t.Errorf("%d charts and %d tables, want 3 each", charts, tables)
	}

	// A pool without a history has no figure, and no 0.
	second := strings.ReplaceAll(section(t, page, "pool-1"), nbsp, " ")
	wantTiles(t, second, map[string]string{"Utilisation": "no data", "Idle share": "no data", "Measured": "no data"})
	containsAll(t, "pool-b", second, "No history yet. The first hourly point is expected at", "No team reserved this pool in the last 30 days.")
	if strings.Contains(second, "0 %") {
		t.Error("a missing figure reads 0")
	}
}

// TestPoolTiles: the figures of the window from the hours measured alone.
func TestPoolTiles(t *testing.T) {
	t.Parallel()
	now := billingNow
	hours := func(n int, capacity, held, idle int32) *v1alpha1.PoolHourly {
		return &v1alpha1.PoolHourly{StepSeconds: 3600, End: metav1.NewTime(now.Add(-time.Hour)),
			CapacityMiB: repeat(n, capacity), HeldMiB: repeat(n, held), IdleMiB: repeat(n, idle), UnavailableMiB: repeat(n, 0)}
	}
	short := hours(48, 81920, 40960, 0)
	short.IdleMiB = short.IdleMiB[:24]
	stopped := hours(48, 81920, 40960, 0)
	stopped.End = metav1.NewTime(now.Add(-49 * time.Hour))
	old := hours(48, 81920, 40960, 0)
	old.End = metav1.NewTime(now.Add(-40 * day))
	const none, never = "no data", "nothing was held in the last 30 days"
	for _, tt := range []struct {
		name                                         string
		h                                            *v1alpha1.PoolHourly
		why                                          string
		off                                          bool
		use, useNote, idle, idleNote, span, spanNote string
	}{
		{name: "measured", h: hours(48, 81920, 40960, 10240), use: "38 %", useNote: "mean of 30 days, memory held and active", idle: "25 %", idleNote: "of the memory held in 30 days", span: "48 h", spanNote: "of 696 h; newest hour closed just now"},
		{name: "nothing held", h: hours(2, 81920, 0, 0), use: "0 %", useNote: "mean of 30 days, memory held and active", idle: none, idleNote: never, span: "2 h", spanNote: "of 696 h; newest hour closed just now"},
		{name: "a little is not nothing", h: hours(2, 81920, 100, 100), use: "0 %", useNote: "mean of 30 days, memory held and active", idle: "100 %", idleNote: "of the memory held in 30 days", span: "2 h", spanNote: "of 696 h; newest hour closed just now"},
		{name: "little use", h: hours(2, 81920, 100, 0), use: "under 1 %", useNote: "mean of 30 days, memory held and active", idle: "0 %", idleNote: "of the memory held in 30 days", span: "2 h", spanNote: "of 696 h; newest hour closed just now"},
		{name: "a short column is a gap", h: short, use: "50 %", useNote: "mean of 30 days, memory held and active", idle: "0 %", idleNote: "of the memory held in 30 days", span: "24 h", spanNote: "of 696 h; newest hour closed 24 h ago"},
		{name: "the writer stopped", h: stopped, use: "50 %", useNote: "mean of 30 days, memory held and active", idle: "0 %", idleNote: "of the memory held in 30 days", span: "48 h", spanNote: "of 696 h; newest hour closed 2 d ago"},
		{name: "before the window", h: old, use: none, useNote: "no hour measured in the last 30 days", idle: none, idleNote: "no hour measured in the last 30 days", span: none, spanNote: "no hour measured in the last 30 days"},
		{name: "none", use: none, useNote: "no history yet", idle: none, idleNote: "no history yet", span: none, spanNote: "no history yet"},
		{name: "unread", why: "the history cannot be read now", use: none, useNote: "the history cannot be read now", idle: none, idleNote: "the history cannot be read now", span: none, spanNote: "the history cannot be read now"},
		// Nobody measures: held memory is never found idle, so neither share is a figure.
		{name: "source off", h: hours(48, 81920, 40960, 0), off: true, use: none, useNote: whySourceOff, idle: none, idleNote: whySourceOff, span: "48 h", spanNote: "of 696 h; newest hour closed just now"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := poolTiles(tt.h, tt.why, tt.off, now)
			want := []tile{{Label: "Utilisation", Figure: tt.use, Note: tt.useNote}, {Label: "Idle share", Figure: tt.idle, Note: tt.idleNote}, {Label: "Measured", Figure: tt.span, Note: tt.spanNote}}
			if g, w := strings.ReplaceAll(fmt.Sprintf("%+v", got), nbsp, " "), fmt.Sprintf("%+v", want); g != w {
				t.Errorf("got  %s\nwant %s", g, w)
			}
		})
	}
}

// TestObserveTimeFilters: pool, node and model choose the pools, team its own
// lines and the pools where it has some; the choice stays in the links.
func TestObserveTimeFilters(t *testing.T) {
	t.Parallel()
	s := timeServer(t)
	for query, want := range map[string]string{
		"": "pool-0 pool-1", "pool=pool-b": "pool-1", "node=node-a": "pool-0", "node=node-z": "", "team=team-c": "pool-0", "team=team-z": "",
		"team=team-c&pool=pool-b": "",
	} {
		var got []string
		body := observe(t, s, routeObserveTime+"?"+query)
		for _, m := range regexp.MustCompile(`<section class="card" id="(pool-\d+)">`).FindAllStringSubmatch(body, -1) {
			got = append(got, m[1])
		}
		if strings.Join(got, " ") != want {
			t.Errorf("?%s: %v, want %q", query, got, want)
		}
		if want == "" {
			containsAll(t, query, body, "No pool matches the filters", `href="/admin/observe/time"`)
		}
	}
	body := observe(t, s, routeObserveTime+"?team=team-c")
	// The share stays that of the whole pool.
	if rows := tableRows(t, body, "Share of the pool"); len(rows) != 2 || strings.Join(rows[1], "|") != "team-c|240.000000|57"+nbsp+"%" {
		t.Errorf("the lines of one team: %q", rows)
	}
	containsAll(t, "the links and the form", body, `<option value="team-c" selected>`, `href="/admin/observe?team=team-c"`,
		`href="/admin/observe/cards?team=team-c"`, `href="/admin/observe/time?team=team-c" aria-current="page"`)
	containsAll(t, "a filter no pool can have", observe(t, s, routeObserveTime+"?pool=zzz"), "The pool filter is not valid and is ignored.", `id="pool-0"`)
}

// TestObserveTimeSaysWhatItLacks: a failed read costs its own part, with the
// reason; without an activity source nothing held is called active.
func TestObserveTimeSaysWhatItLacks(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.srv.billing = nil
	containsAll(t, "billing off", observe(t, s, routeObserveTime), "Billing is off on this cluster")

	s = timeServer(t)
	s.srv.billing = failingBilling{}
	body := observe(t, s, routeObserveTime+"?team=team-c")
	containsAll(t, "records unread", body, "The billing records cannot be read now.", `id="pool-0"`, `id="pool-1"`)

	s = observeServer(t)
	s.invr.assignments = s.invr.assignments[2:] // held for an hour, never measured
	s.kube.poolHistories = map[string]*v1alpha1.GPUPoolHistory{"pool-a": {Spec: v1alpha1.GPUPoolHistorySpec{Hourly: poolHourly(s.clk.Now())}}}
	body = observe(t, s, routeObserveTime)
	wantTiles(t, section(t, body, "pool-0"), map[string]string{"Utilisation": "no data", "Idle share": "no data"})
	containsAll(t, "source off", body, "The activity source is off", "drawn as active")
	if strings.Contains(body, "in the last 24 hours was idle") {
		t.Error("an idle share of the last day without a source")
	}
}

// failingBilling is a store of billing records that cannot be read.
type failingBilling struct{ billing.Store }

func (failingBilling) List(context.Context, billing.Query) ([]billing.Record, error) {
	return nil, errors.New("the API is down")
}

// manyPools is n pools with the largest history a pool can have: 720 hours,
// no two alike.
func manyPools(t *testing.T, n int) testServer {
	t.Helper()
	s := timeServer(t)
	h := poolHourly(s.clk.Now())
	for i := range h.HeldMiB {
		k := int32(i)
		h.CapacityMiB[i], h.HeldMiB[i], h.IdleMiB[i], h.UnavailableMiB[i] = 81920000+97*k, 40960000+1031*(k%7), 1024000+577*(k%5), 81920+113*(k%11)
	}
	s.srv.cfg.Pools = nil
	for i := range n {
		name := fmt.Sprintf("many-%03d", i)
		s.srv.cfg.Pools = append(s.srv.cfg.Pools, name)
		s.kube.poolHistories[name] = &v1alpha1.GPUPoolHistory{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolHistorySpec{Hourly: h}}
	}
	return s
}

// TestObserveTimeLoadBounded: a page reads one history per pool it shows and
// shows observePoolsPerPage at most, whatever the number of pools; no usage
// history, no list of histories; the pages are linked.
func TestObserveTimeLoadBounded(t *testing.T) {
	t.Parallel()
	s := manyPools(t, 2*observePoolsPerPage+1)
	s.do(http.MethodGet, routeObserveTime, "root") // the approvals count is cached
	for query, want := range map[string]struct {
		pools int
		links []string
	}{
		"":        {observePoolsPerPage, []string{`href="/admin/observe/time?page=2"`}},
		"?page=2": {observePoolsPerPage, []string{`href="/admin/observe/time"`, `href="/admin/observe/time?page=3"`}},
		"?page=9": {1, []string{`href="/admin/observe/time?page=2"`}},
	} {
		lists0, gets0 := s.kube.apiCalls()
		histories0 := len(s.kube.poolHistoryGets)
		rec := s.do(http.MethodGet, routeObserveTime+query, "root")
		lists1, gets1 := s.kube.apiCalls()
		histories := len(s.kube.poolHistoryGets) - histories0
		t.Logf("%q: %d lists, %d gets, %d pool histories, %d bytes", query, lists1-lists0, gets1-gets0, histories, rec.Body.Len())
		if rec.Code != http.StatusOK || histories != want.pools || gets1-gets0 > want.pools || lists1-lists0 > 1 || rec.Body.Len() > 2<<20 {
			t.Errorf("%q: %d, want %d histories, one list and 2 MiB at most", query, rec.Code, want.pools)
		}
		containsAll(t, query, rec.Body.String(), want.links...)
	}
	if len(s.kube.historyGets) != 0 {
		t.Errorf("%d usage histories read", len(s.kube.historyGets))
	}
	for kind := range s.kube.listKinds {
		if strings.Contains(kind, "History") {
			t.Errorf("a list of histories: %s", kind)
		}
	}
}

// TestObserveTimeRefusedToOthers: a user gets 404 and nothing is read for
// him; the page takes no POST, holds no script and no class name.
func TestObserveTimeRefusedToOthers(t *testing.T) {
	t.Parallel()
	s := timeServer(t)
	lists0, gets0 := s.kube.apiCalls()
	for _, user := range []string{"alice", "mallory"} {
		if rec := s.do(http.MethodGet, routeObserveTime, user); rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "team-c") {
			t.Errorf("%s: %d", user, rec.Code)
		}
	}
	if rec := s.do(http.MethodGet, routeObserveTime, ""); rec.Code == http.StatusOK {
		t.Error("200 without a login")
	}
	if lists, gets := s.kube.apiCalls(); lists != lists0 || gets != gets0 || len(s.kube.poolHistoryGets) != 0 {
		t.Errorf("a refused request read %d lists, %d gets, %d histories", lists-lists0, gets-gets0, len(s.kube.poolHistoryGets))
	}
	if rec := s.do(http.MethodPost, routeObserveTime, "root"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d, want 405", rec.Code)
	}
	body := observe(t, s, routeObserveTime)
	if text := regexp.MustCompile(`<[^>]*>`).ReplaceAllString(body, " "); strings.Contains(text, "pool-a") || strings.Contains(text, "pool-b") {
		t.Error("the page shows a class name")
	}
	if strings.Contains(body, "<script") {
		t.Error("the page has a script")
	}
	full := s.do(http.MethodGet, routeObserveTime, "root").Body.String()
	containsAll(t, "the page", full, `<link rel="stylesheet" href="/static/charts.css">`, `<link rel="stylesheet" href="/static/observe.css">`)
}

// TestTeamChartNamesTheOthers: past the bars a chart holds, the other teams
// are one bar and one row, their sum counted.
func TestTeamChartNamesTheOthers(t *testing.T) {
	t.Parallel()
	s := timeServer(t)
	mem, _ := s.srv.billing.(*billing.Memory)
	start := time.Date(2026, 1, 11, 0, 0, 0, 0, time.UTC)
	for i := range maxTeamBars {
		putRecords(t, mem, billed(fmt.Sprintf("m%d", i), "ns", fmt.Sprintf("many-%02d", i), 1, start, 1, nil))
	}
	rows := tableRows(t, observe(t, s, routeObserveTime), "Share of the pool")
	// team-c, team-b, team-a and eight of the twelve, then the last four.
	if len(rows) != maxTeamBars+1 || strings.Join(rows[maxTeamBars], "|") != "4 other teams|4.000000|under 1"+nbsp+"%" {
		t.Errorf("%d rows, the last %q", len(rows), rows[len(rows)-1])
	}
}

// renderObserveTimePages adds the Over time pages to those
// TestRenderPagesToDir writes: two pools of moving figures with their teams,
// a pool without history, no activity source, and no match.
func renderObserveTimePages(t *testing.T, pages map[string]string) {
	t.Helper()
	s := timeServer(t)
	now := s.clk.Now()
	hourly := poolHourly(now)
	for i := range hourly.HeldMiB {
		if hourly.HeldMiB[i] != charts.NoReading {
			hourly.HeldMiB[i] = int32(20480 + 10240*(i/24%5) - 5120*(i/8%2))
			hourly.IdleMiB[i] = int32(2048 * (i / 36 % 6))
		}
	}
	s.kube.poolHistories["pool-a"].Spec.Hourly = hourly
	mem, _ := s.srv.billing.(*billing.Memory)
	putRecords(t, mem, billed("l1", "ns", "team-long-name-research", 20, time.Date(2026, 1, 12, 0, 0, 0, 0, time.UTC), 9, nil))
	pages["root observe time"] = s.do(http.MethodGet, routeObserveTime, "root").Body.String()
	pages["root observe time no match"] = s.do(http.MethodGet, routeObserveTime+"?team=team-z", "root").Body.String()

	off := observeServer(t)
	off.invr.assignments = off.invr.assignments[2:]
	off.kube.poolHistories = map[string]*v1alpha1.GPUPoolHistory{"pool-a": {Spec: v1alpha1.GPUPoolHistorySpec{Hourly: poolHourly(off.clk.Now())}}}
	pages["root observe time off"] = off.do(http.MethodGet, routeObserveTime, "root").Body.String()
	pages["root observe time pages"] = manyPools(t, 2*observePoolsPerPage).do(http.MethodGet, routeObserveTime, "root").Body.String()
}
