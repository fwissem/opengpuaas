package portal

import (
	"fmt"
	"html"
	"net/http"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/portal/charts"
)

// withUnmeasured gives h the column of the memory held without a measurement:
// mib in its last hours, 0 in those before, back to the first since hours; the
// hours before that were recorded without the column.
func withUnmeasured(h *v1alpha1.PoolHourly, since, last int, mib int32) *v1alpha1.PoolHourly {
	h.Unmeasured = &v1alpha1.PoolUnmeasured{End: h.End, MemoryMiB: append(repeat(since-last, 0), repeat(last, mib)...)}
	return h
}

// allMeasured gives h the column with everything held measured.
func allMeasured(h *v1alpha1.PoolHourly) *v1alpha1.PoolHourly {
	return withUnmeasured(h, len(h.CapacityMiB), 0, 0)
}

// poolHours are n hours of a pool up to now, all alike and all measured.
func poolHours(now time.Time, n int, capacity, held, idle int32) *v1alpha1.PoolHourly {
	return allMeasured(oldPoolHours(now, n, capacity, held, idle))
}

// oldPoolHours are such hours recorded before the column was kept.
func oldPoolHours(now time.Time, n int, capacity, held, idle int32) *v1alpha1.PoolHourly {
	return &v1alpha1.PoolHourly{StepSeconds: 3600, End: metav1.NewTime(now.Add(-time.Hour)),
		CapacityMiB: repeat(n, capacity), HeldMiB: repeat(n, held), IdleMiB: repeat(n, idle), UnavailableMiB: repeat(n, 0)}
}

// TestPoolTiles: the figures of the window from the hours recorded alone, and
// how many they are. Held memory nobody measured is in neither share; in the
// hours that do not say, it was recorded as not found idle: the shares are limits.
func TestPoolTiles(t *testing.T) {
	t.Parallel()
	now := billingNow
	hours := func(n int, capacity, held, idle int32) *v1alpha1.PoolHourly {
		return poolHours(now, n, capacity, held, idle)
	}
	old := func(n int, capacity, held, idle int32) *v1alpha1.PoolHourly {
		return oldPoolHours(now, n, capacity, held, idle)
	}
	short := hours(48, 81920, 40960, 0)
	short.IdleMiB = short.IdleMiB[:24]
	stopped := hours(48, 81920, 40960, 0)
	stopped.End = metav1.NewTime(now.Add(-49 * time.Hour))
	stopped.Unmeasured.End = stopped.End
	before := hours(48, 81920, 40960, 0)
	before.End = metav1.NewTime(now.Add(-40 * day))
	gap := hours(4, 81920, 40960, 10240)
	gap.IdleMiB[1] = -1
	lost := hours(4, 81920, 40960, 10240)
	lost.CapacityMiB[2], lost.CapacityMiB[3] = 10240, 0 // a node lost, then the last one: held memory stays
	fast := hours(9, 81920, 40960, 10240)
	fast.StepSeconds, fast.End = 360, metav1.NewTime(now.Add(-6*time.Minute))
	fast.Unmeasured.End = fast.End
	// An older controller wrote the last 12 hours and left the column behind.
	behind := hours(48, 81920, 40960, 10240)
	behind.Unmeasured = &v1alpha1.PoolUnmeasured{End: metav1.NewTime(now.Add(-13 * time.Hour)), MemoryMiB: repeat(36, 0)}
	// The hours before the column held nothing: there is nothing to doubt.
	quiet := old(48, 81920, 40960, 10240)
	for i := range 24 {
		quiet.HeldMiB[i], quiet.IdleMiB[i] = 0, 0
	}
	withUnmeasured(quiet, 24, 0, 0)
	const (
		none      = "no data"
		noHour    = "no hour recorded in the last 30 days"
		noHistory = "no history yet"
		unread    = "the history cannot be read now"
		over      = "more was held than the cards had in every hour recorded"
		newest    = "of 696 h; newest closed just now"
		most      = "over half of the held memory has no data"
		unsaid    = "older hours do not say if the GPU was measured"
	)
	mean := func(d string) string { return "of the pool's memory, mean of the " + d + " recorded" }
	of := func(d string) string { return "of the memory held in the " + d + " recorded" }
	for _, tt := range []struct {
		name                                         string
		h                                            *v1alpha1.PoolHourly
		why                                          string
		use, useNote, idle, idleNote, span, spanNote string
	}{
		{"recorded", hours(48, 81920, 40960, 10240), "", "38 %", mean("48 h"), "25 %", of("48 h"), "48 h", newest},
		{"always at work", hours(48, 81920, 40960, 0), "", "50 %", mean("48 h"), "0 %", of("48 h"), "48 h", newest},
		{"nothing held", hours(2, 81920, 0, 0), "", "0 %", mean("2 h"), none, "nothing was held in the 2 h recorded", "2 h", newest},
		{"all idle", hours(2, 81920, 100, 100), "", "0 %", mean("2 h"), "100 %", of("2 h"), "2 h", newest},
		{"little use", hours(2, 81920, 100, 0), "", "under 1 %", mean("2 h"), "0 %", of("2 h"), "2 h", newest},
		{"a short column is a gap", short, "", "50 %", mean("24 h"), "0 %", of("24 h"), "24 h", "of 696 h; newest closed 24 h ago"},
		{"a gap in the idle column", gap, "", "38 %", mean("3 h"), "25 %", of("3 h"), "3 h", newest},
		{"the writer stopped", stopped, "", "50 %", mean("48 h"), "0 %", of("48 h"), "48 h", "of 696 h; newest closed 2 d ago"},
		{"steps under an hour", fast, "", "38 %", mean("54 min"), "25 %", of("54 min"), "54 min", newest},
		{"before the window", before, "", none, noHour, none, noHour, none, noHour},
		{"no card, nothing held", hours(2, 0, 0, 0), "", none, "the pool had no card", none, "nothing was held in the 2 h recorded", "2 h", newest},
		{"none", nil, "", none, noHistory, none, noHistory, none, noHistory},
		{"unread", nil, unread, none, unread, none, unread, none, unread},
		// Held memory outlives a lost node's cards: such an hour has no share.
		{"cards lost", lost, "", "38 %", "of the pool's memory, mean of the 2 h counted", "25 %", "of the memory held in the 2 h counted", "4 h",
			newest + "; 2 h of them left out, with more held than the cards had"},
		{"only with cards lost", hours(3, 10240, 40960, 0), "", none, over, none, over, "3 h", newest + "; all left out, with more held than the cards had"},
		// A slice that changes hands can be held twice for a moment: the hour is a full one.
		{"a little over the capacity", hours(3, 10000, 10100, 0), "", "100 %", mean("3 h"), "0 %", of("3 h"), "3 h", newest},
		{"a little over, all idle", hours(3, 10000, 10100, 10100), "", "0 %", mean("3 h"), "100 %", of("3 h"), "3 h", newest},
		{"clearly over the capacity", hours(3, 81920, 84000, 0), "", none, over, none, over, "3 h", newest + "; all left out, with more held than the cards had"},

		// Memory without data makes each share a range, and no share past half of what was held.
		{"half the time without data", withUnmeasured(halfIdle(now), 48, 24, 40960), "", "0 % to 25 %", mean("48 h"), "50 % to 100 %", of("48 h"), "48 h", newest},
		{"over half without data", withUnmeasured(old(48, 81920, 40960, 0), 48, 25, 40960), "", none, most, none, most, "48 h", newest},
		{"a part without data", withUnmeasured(old(48, 81920, 40960, 10240), 48, 48, 10240), "", "25 % to 38 %", mean("48 h"), "25 % to 50 %", of("48 h"), "48 h", newest},
		{"a little without data is not plain", withUnmeasured(old(48, 81920, 40960, 8192), 48, 1, 100), "", "about 40 %", mean("48 h"), "about 20 %", of("48 h"), "48 h", newest},
		{"nothing measured", withUnmeasured(old(48, 81920, 40960, 0), 48, 48, 40960), "", none, most, none, most, "48 h", newest},
		{"rounded apart", withUnmeasured(old(3, 100, 100, 51), 3, 3, 50), "", "0 % to 49 %", mean("3 h"), "51 % to 100 %", of("3 h"), "3 h", newest},

		// Hours before the column do not say what was measured: limits.
		{"before the column", old(48, 81920, 40960, 10240), "", "at most 38 %", mean("48 h"), "at least 25 %", of("48 h"), "48 h", newest},
		{"before the column, never idle", old(48, 81920, 40960, 0), "", "at most 50 %", mean("48 h"), none, unsaid, "48 h", newest},
		{"partly before the column", withUnmeasured(old(48, 81920, 40960, 10240), 24, 0, 0), "", "at most 38 %", mean("48 h"), "at least 25 %", of("48 h"), "48 h", newest},
		{"partly before, never idle", withUnmeasured(old(48, 81920, 40960, 0), 24, 0, 0), "", "at most 50 %", mean("48 h"), none, unsaid, "48 h", newest},
		{"partly before, partly without data", withUnmeasured(old(48, 81920, 40960, 10240), 24, 24, 10240), "", "at most 38 %", mean("48 h"), "at least 25 %", of("48 h"), "48 h", newest},
		{"an older controller since", behind, "", "at most 38 %", mean("48 h"), "at least 25 %", of("48 h"), "48 h", newest},
		{"nothing held before the column", quiet, "", "19 %", mean("48 h"), "25 %", of("48 h"), "48 h", newest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := poolTiles(tt.h, tt.why, now)
			want := []tile{{Label: "Held, not found idle", Figure: tt.use, Note: tt.useNote}, {Label: "Found idle", Figure: tt.idle, Note: tt.idleNote},
				{Label: "Hours recorded", Figure: tt.span, Note: tt.spanNote}}
			// A range is an estimate, and says what of it was found.
			if low, _, ok := strings.Cut(tt.idle, " to "); ok {
				want[0].Label, want[0].Note = "Held, not found idle (estimate)", tt.useNote+": the low end leaves out what had no data"
				want[1].Label, want[1].Note = "Idle share (estimate)", tt.idleNote+": "+low+" was found idle, the rest of the range had no data"
			} else if strings.HasPrefix(tt.idle, "about ") {
				want[0].Label, want[0].Note = "Held, not found idle (estimate)", tt.useNote+": a little of it had no data"
				want[1].Label, want[1].Note = "Idle share (estimate)", tt.idleNote+": a little of it had no data"
			}
			if g, w := strings.ReplaceAll(fmt.Sprintf("%+v", got), nbsp, " "), fmt.Sprintf("%+v", want); g != w {
				t.Errorf("got  %s\nwant %s", g, w)
			}
		})
	}
}

// halfIdle is 48 hours with half the memory held: idle for 24 hours, then not
// found idle.
func halfIdle(now time.Time) *v1alpha1.PoolHourly {
	h := oldPoolHours(now, 48, 81920, 40960, 0)
	for i := range 24 {
		h.IdleMiB[i] = 40960
	}
	return h
}

// TestPoolTilesWithoutASource (review of PR 283, first probe): with no activity
// source for 30 days and reservations of 1 to 72 hours, a controller that
// leaves out the first 20 minutes of each still leaves most of the held memory
// without data: no share, never "0 % idle".
func TestPoolTilesWithoutASource(t *testing.T) {
	t.Parallel()
	now := billingNow
	for _, hours := range []int32{1, 2, 8, 72} {
		h := withUnmeasured(oldPoolHours(now, 696, 81920, 43200, 0), 696, 696, 43200-14400/hours)
		got := poolTiles(h, "", now)
		if got[0].Figure != "no data" || got[1].Figure != "no data" {
			t.Errorf("reservations of %d h: %q held, not found idle; idle share %q", hours, got[0].Figure, got[1].Figure)
		}
	}
}

// outages is 29 days of a GPU nobody ever used, half of its pool, whose
// readings are lost for 30 minutes at the start of every period: idle memory
// is then found again only after the idle threshold of 4 hours.
func outages(now time.Time, period int) *v1alpha1.PoolHourly {
	const held = 40960
	h := withUnmeasured(oldPoolHours(now, 696, 2*held, held, held), 696, 0, 0)
	for i := range h.HeldMiB {
		if period == 0 {
			break
		}
		switch at := i % period; {
		case at == 0:
			h.IdleMiB[i], h.Unmeasured.MemoryMiB[i] = 0, held/2
		case at < 4:
			h.IdleMiB[i] = 0
		case at == 4:
			h.IdleMiB[i] = held / 2
		}
	}
	return h
}

// TestIdleShare: the upper end is cut at all that was held, since each mean is
// rounded alone, and nothing held has no share.
func TestIdleShare(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		held, idle, unmeasured int64
		unsaid                 bool
		want                   string
	}{
		{0, 0, 0, false, ""}, {0, 0, 0, true, ""}, {100, 60, 41, false, "60 % to 100 %"}, {100, 40, 50, false, "40 % to 90 %"},
		{100, 40, 51, false, ""}, {100, 40, 0, false, "40 %"}, {100, 40, 10, true, "at least 40 %"},
	} {
		if got := strings.ReplaceAll(idleShare(tt.held, tt.idle, tt.unmeasured, tt.unsaid), nbsp, " "); got != tt.want {
			t.Errorf("%+v: %q", tt, got)
		}
	}
}

// TestPoolTilesRepeatedOutages (review of PR 283, second probe): after each
// outage idle memory is not found for hours, so no figure is plain while the
// window holds one, and both pages that show the charts say that the idle share
// can be higher still. That it can be higher at all is always said.
func TestPoolTilesRepeatedOutages(t *testing.T) {
	t.Parallel()
	const after = "After an outage of the measurement, idle memory is found again only after the idle threshold, so the idle share can be higher still."
	const always = "so the real idle share can be higher."
	for _, tt := range []struct {
		period                 int
		notIdle, idle, without string
	}{
		{0, "0 %", "100 %", ""},
		{24, "8 % to 9 %", "81 % to 83 %", "2 %"},
		{6, "33 % to 38 %", "25 % to 33 %", "8 %"},
		{4, "44 % to 50 %", "0 % to 13 %", "13 %"},
	} {
		s := observeServer(t)
		putPoolHours(s, outages(s.clk.Now(), tt.period))
		body := observe(t, s, routeObserveTime)
		held, idle := "Held, not found idle", "Found idle"
		if tt.without != "" {
			held, idle = held+" (estimate)", "Idle share (estimate)"
		}
		wantTiles(t, section(t, body, "pool-0"), map[string]string{held: tt.notIdle, idle: tt.idle})
		first := timeSection(t, body, "pool-0")
		usage := section(t, s.do(http.MethodGet, routeAdminUsage, "root").Body.String(), "capacity")
		containsAll(t, "Over time", textOf(body), always)
		containsAll(t, "Usage and billing", textOf(usage), always)
		if tt.without == "" {
			if strings.Contains(first, "no data.") || strings.Contains(first, after) || strings.Contains(usage, after) {
				t.Errorf("without an outage: %s", first)
			}
			continue
		}
		containsAll(t, fmt.Sprintf("every %d h", tt.period), first, tt.without+" of the memory held in these hours has no data.")
		if strings.Count(first, after) != 1 || strings.Count(usage, after) != 1 {
			t.Errorf("every %d h: the sentence is there %d and %d times, want once on each page", tt.period, strings.Count(first, after), strings.Count(usage, after))
		}
		if strings.Contains(usage, "At most") || strings.Contains(usage, "at most that much.") {
			t.Error("the upper share is said as a fact")
		}
	}
}

// TestObserveTimeNoDataInAnUpgradedWindow: where older hours do not say, the
// part without data is the least it was.
func TestObserveTimeNoDataInAnUpgradedWindow(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	putPoolHours(s, withUnmeasured(oldPoolHours(s.clk.Now(), 48, 81920, 40960, 10240), 24, 24, 20480))
	containsAll(t, "the page", timeSection(t, observe(t, s, routeObserveTime), "pool-0"), "At least 25 % of the memory held in these hours has no data.")
}

// TestObserveTimeUnmeasured: memory without data makes a range or no share, is
// in its own band, and is named with its size, during an outage and after it.
// Only hours recorded before the column make limits, and only then the page
// explains them. Nothing is called active.
func TestObserveTimeUnmeasured(t *testing.T) {
	t.Parallel()
	const before = "Older hours do not say whether the GPU was measured"
	lost := observeServer(t)
	for i := range lost.invr.assignments {
		a := &lost.invr.assignments[i]
		a.Status.Conditions = a.Status.Conditions[:1]
		withUsage(a, v1alpha1.GPUReservationUsage{}, metav1.ConditionUnknown)
	}
	now := lost.clk.Now()
	for _, tt := range []struct {
		name  string
		s     testServer
		h     *v1alpha1.PoolHourly
		tiles map[string]string
		wants []string
		bad   []string
	}{
		{"during an outage", lost, withUnmeasured(halfIdle(now), 48, 24, 40960), map[string]string{"Held, not found idle (estimate)": "0 % to 25 %", "Idle share (estimate)": "50 % to 100 %"},
			[]string{"50 % of the memory held in these hours has no data.", "2 of 2 reservations held here now are not measured.",
				"100 % of the memory held in the last 24 hours has no data.", "Held, no data"}, []string{before, "at most", "at least", "of the memory held in the last 24 hours was found idle"}},
		{"after an outage", observeServer(t), withUnmeasured(halfIdle(now), 48, 12, 10240), map[string]string{"Held, not found idle (estimate)": "22 % to 25 %", "Idle share (estimate)": "50 % to 56 %"},
			[]string{"6 % of the memory held in these hours has no data.", "The idle share of the memory held in the last 24 hours is estimated at 0 % to 13 %: 0 % was found idle, the rest of the range had no data."}, []string{before, "at most", "not measured."}},
		{"all measured", observeServer(t), poolHours(now, 696, 81920, 40960, 10240), map[string]string{"Held, not found idle": "38 %", "Found idle": "25 %"},
			[]string{"25 % of the memory held in the last 24 hours was found idle."}, []string{before, "At least", "has no data"}},
		{"before the column", observeServer(t), oldPoolHours(now, 696, 81920, 40960, 10240), map[string]string{"Held, not found idle": "at most 38 %", "Found idle": "at least 25 %"},
			[]string{"At least 25 % of the memory held in the last 24 hours was found idle."}, []string{"Held, no data", "has no data"}},
		{"before the column, never idle", observeServer(t), oldPoolHours(now, 696, 81920, 40960, 0), map[string]string{"Held, not found idle": "at most 50 %", "Found idle": "no data"},
			[]string{"No idle memory was found in the last 24 hours."}, []string{"0 % of the memory held"}},
	} {
		putPoolHours(tt.s, tt.h)
		body := observe(t, tt.s, routeObserveTime)
		first := timeSection(t, body, "pool-0")
		wantTiles(t, section(t, body, "pool-0"), tt.tiles)
		containsAll(t, tt.name, first, tt.wants...)
		if old := strings.HasPrefix(tt.name, "before"); strings.Contains(body, before) != old {
			t.Errorf("%s: the sentence about older hours is there: %v, want %v", tt.name, !old, old)
		}
		if text := strings.ToLower(textOf(body)); strings.Contains(text, "active") {
			t.Errorf("%s: the page calls something active", tt.name)
		}
		for _, bad := range tt.bad {
			if strings.Contains(first, bad) {
				t.Errorf("%s: %q in %s", tt.name, bad, first)
			}
		}
	}
}

// TestCapacityChartUnmeasured: the memory held without a measurement is a band
// of its own, the bands still sum to the capacity, and its column says "–"
// where the history does not know. A day has the least and the most its idle
// share can be, only the least before the column, and none when over half of
// what it held has no data.
func TestCapacityChartUnmeasured(t *testing.T) {
	t.Parallel()
	now := billingNow
	// 96 hours: a day before the column, one measured, one with a quarter
	// without data, one without any reading.
	h := oldPoolHours(now, 96, 81920, 40960, 0)
	for i := range 72 {
		h.IdleMiB[i] = 10240
	}
	withUnmeasured(h, 72, 24, 40960)
	for i := 24; i < 48; i++ {
		h.Unmeasured.MemoryMiB[i] = 10240
	}
	capacity, idle, today := capacityCharts("0", "p", h, now)
	chart := html.UnescapeString(string(capacity.Chart))
	containsAll(t, "the chart", chart, `<path class="area-unmeasured"`, `<span class="key key-unmeasured"></span>Held, no data`,
		"Held, not found idle 0; Held and idle 0; Held, no data 40; Unavailable 0; Free 40; total 80.")
	rows := tableRows(t, string(capacity.Table), "Capacity, GB")
	if got := strings.Join(rows[0], "|"); got != "From|To|Capacity, GB|Held, not found idle, GB|Held and idle, GB|Held, no data, GB|Unavailable, GB|Free, GB" {
		t.Errorf("columns %q", got)
	}
	var cells []string
	for _, r := range rows[1:] {
		cells = append(cells, strings.Join(r[2:], "|"))
	}
	if got, want := strings.Join(cells, "; "), "80|30|10|–|0|40; 80|30|10|0|0|40; 80|20|10|10|0|40; 80|0|0|40|0|40"; got != want {
		t.Errorf("rows %q, want %q", got, want)
	}
	shares := tableRows(t, string(idle.Table), "Found idle, %")
	var days []string
	for _, r := range shares[1:] {
		days = append(days, strings.Join(r[2:], "-"))
	}
	// The days before the history, the four days, then the last with today.
	if got := strings.Join(days, "|"); got != "–-–|25-–|25-25|25-50|–-–" {
		t.Errorf("idle share of the days %q", got)
	}
	containsAll(t, "the idle chart", string(idle.Chart), `<path class="line-2"`, "Found idle or without data")
	containsAll(t, "the idle table", string(idle.Table), "at most that much, leaving out the hours just after an outage")
	if today != "100 % of the memory held in the last 24 hours has no data." {
		t.Errorf("the last day: %q", today)
	}

	// A history without the column keeps its chart as it was.
	plain, share, _ := capacityCharts("0", "p", oldPoolHours(now, 72, 81920, 40960, 10240), now)
	if s := string(plain.Chart + plain.Table + share.Chart + share.Table); strings.Contains(s, "no data") || strings.Contains(s, "unmeasured") || strings.Contains(s, "without data") {
		t.Error("a band of a figure the history does not have")
	}
}

// TestHistorySinceTheFirstDayOfTheChart: a history that fills the chart is not
// a young one, whatever the 30 days to this hour are; one that starts later is.
func TestHistorySinceTheFirstDayOfTheChart(t *testing.T) {
	t.Parallel()
	now := billingNow
	for hours, young := range map[int]bool{696: false, 695: false, 694: true} {
		c, _, _ := capacityCharts("0", "p", poolHours(now, hours, 81920, 0, 0), now)
		if got := strings.Contains(c.Note, "History since"); got != young {
			t.Errorf("%d hours to %s: young %v, want %v", hours, now, got, young)
		}
	}
}

// TestPoolsPageBusiestSlice: on Pools and cards the use of a card in slices is
// its busiest slice's, and that of a whole card the card's.
func TestPoolsPageBusiestSlice(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	putFigures(t, s, "pool-a", 0, 3*time.Minute, 30720, 73, 300, 62)
	putFigures(t, s, "pool-b", 0, 3*time.Minute, 40960, 88, 410, 70)
	body := html.UnescapeString(s.do(http.MethodGet, routeAdminPools, "root").Body.String())
	containsAll(t, "the page", body, "<figcaption>GPU use, busiest slice, %, last 24 hours (UTC)</figcaption>", "<figcaption>GPU use, %, last 24 hours (UTC)</figcaption>")
	if n := strings.Count(body, "<figcaption>GPU use, busiest slice"); n != 1 {
		t.Errorf("%d cards say busiest slice, want the one in slices", n)
	}
}

// renderObserveUnmeasuredPage adds a pool whose readings were lost for some
// days of the window, after an upgrade in it.
func renderObserveUnmeasuredPage(t *testing.T, pages map[string]string) {
	t.Helper()
	s := timeServer(t)
	h := poolHourly(s.clk.Now())
	h.Unmeasured = &v1alpha1.PoolUnmeasured{End: h.End, MemoryMiB: repeat(500, 0)}
	for i := range h.HeldMiB {
		if h.HeldMiB[i] == charts.NoReading {
			continue
		}
		h.HeldMiB[i] = int32(20480 + 10240*(i/24%4))
		h.IdleMiB[i] = int32(4096 * (i / 36 % 3))
		if i >= 400 && i < 520 {
			h.IdleMiB[i], h.Unmeasured.MemoryMiB[i-220] = 0, h.HeldMiB[i]
		}
		if i >= 640 && i < 670 {
			h.Unmeasured.MemoryMiB[i-220] = 10240
		}
	}
	s.kube.poolHistories["pool-a"].Spec.Hourly = h
	pages["root observe time unmeasured"] = s.do(http.MethodGet, routeObserveTime, "root").Body.String()
}
