package portal

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// poolHours are n hours of a pool up to now, all alike.
func poolHours(now time.Time, n int, capacity, held, idle int32) *v1alpha1.PoolHourly {
	return &v1alpha1.PoolHourly{StepSeconds: 3600, End: metav1.NewTime(now.Add(-time.Hour)),
		CapacityMiB: repeat(n, capacity), HeldMiB: repeat(n, held), IdleMiB: repeat(n, idle), UnavailableMiB: repeat(n, 0)}
}

// TestPoolTiles: the figures of the window from the hours recorded alone, and
// how many they are. Held memory nobody measured is recorded as active, so
// where that can be, the shares are limits, or not a figure.
func TestPoolTiles(t *testing.T) {
	t.Parallel()
	now := billingNow
	hours := func(n int, capacity, held, idle int32) *v1alpha1.PoolHourly {
		return poolHours(now, n, capacity, held, idle)
	}
	short := hours(48, 81920, 40960, 0)
	short.IdleMiB = short.IdleMiB[:24]
	stopped := hours(48, 81920, 40960, 0)
	stopped.End = metav1.NewTime(now.Add(-49 * time.Hour))
	old := hours(48, 81920, 40960, 0)
	old.End = metav1.NewTime(now.Add(-40 * day))
	gap := hours(4, 81920, 40960, 10240)
	gap.IdleMiB[1] = -1
	lost := hours(4, 81920, 40960, 10240)
	lost.CapacityMiB[2], lost.CapacityMiB[3] = 10240, 0 // a node lost, then the last one: held memory stays
	fast := hours(9, 81920, 40960, 10240)
	fast.StepSeconds, fast.End = 360, metav1.NewTime(now.Add(-6*time.Minute))
	measured := heldNow{Total: 2, Measured: 2}
	const (
		none      = "no data"
		noHour    = "no hour recorded in the last 30 days"
		noHistory = "no history yet"
		unread    = "the history cannot be read now"
		over      = "more was held than the cards had in every hour recorded"
		partly    = "not all measured now"
		newest    = "of 696 h; newest closed just now"
		noSign    = "no sign that what was held was measured"
	)
	mean := func(d string) string { return "of the pool's memory, mean of the " + d + " recorded" }
	of := func(d string) string { return "of the memory held in the " + d + " recorded" }
	for _, tt := range []struct {
		name                                         string
		h                                            *v1alpha1.PoolHourly
		why                                          string
		held                                         heldNow
		use, useNote, idle, idleNote, span, spanNote string
	}{
		{"recorded", hours(48, 81920, 40960, 10240), "", measured, "38 %", mean("48 h"), "25 %", of("48 h"), "48 h", newest},
		{"nothing held", hours(2, 81920, 0, 0), "", measured, "0 %", mean("2 h"), none, "nothing was held in the 2 h recorded", "2 h", newest},
		{"all idle", hours(2, 81920, 100, 100), "", measured, "0 %", mean("2 h"), "100 %", of("2 h"), "2 h", newest},
		{"little use", hours(2, 81920, 100, 0), "", measured, "under 1 %", mean("2 h"), "0 %", of("2 h"), "2 h", newest},
		{"a short column is a gap", short, "", measured, "50 %", mean("24 h"), "0 %", of("24 h"), "24 h", "of 696 h; newest closed 24 h ago"},
		{"a gap in the idle column", gap, "", measured, "38 %", mean("3 h"), "25 %", of("3 h"), "3 h", newest},
		{"the writer stopped", stopped, "", measured, "50 %", mean("48 h"), "0 %", of("48 h"), "48 h", "of 696 h; newest closed 2 d ago"},
		{"steps under an hour", fast, "", measured, "38 %", mean("54 min"), "25 %", of("54 min"), "54 min", newest},
		{"before the window", old, "", measured, none, noHour, none, noHour, none, noHour},
		{"no card, nothing held", hours(2, 0, 0, 0), "", measured, none, "the pool had no card", none, "nothing was held in the 2 h recorded", "2 h", newest},
		{"none", nil, "", measured, none, noHistory, none, noHistory, none, noHistory},
		{"unread", nil, unread, measured, none, unread, none, unread, none, unread},
		// Held memory outlives a lost node's cards: such an hour has no share.
		{"cards lost", lost, "", measured, "38 %", "of the pool's memory, mean of the 2 h counted", "25 %", "of the memory held in the 2 h counted", "4 h",
			newest + "; 2 h of them left out, with more held than the cards had"},
		{"only with cards lost", hours(3, 10240, 40960, 0), "", measured, none, over, none, over, "3 h", newest + "; all left out, with more held than the cards had"},
		// A slice that changes hands can be held twice for a moment: the hour is a full one.
		{"a little over the capacity", hours(3, 10000, 10100, 0), "", measured, "100 %", mean("3 h"), "0 %", of("3 h"), "3 h", newest},
		{"a little over, all idle", hours(3, 10000, 10100, 10100), "", measured, "0 %", mean("3 h"), "100 %", of("3 h"), "3 h", newest},
		{"clearly over the capacity", hours(3, 81920, 84000, 0), "", measured, none, over, none, over, "3 h", newest + "; all left out, with more held than the cards had"},
		// What nobody measures is never found idle.
		{"source lost", hours(48, 81920, 40960, 0), "", heldNow{Total: 2}, "at most 50 %", mean("48 h") + "; " + partly, none, partly, "48 h", newest},
		{"one not measured, idle found before", hours(48, 81920, 40960, 10240), "", heldNow{Total: 3, Measured: 2}, "at most 38 %", mean("48 h") + "; " + partly,
			"at least 25 %", of("48 h") + "; " + partly, "48 h", newest},
		{"nothing held now, no idle hour ever", hours(48, 81920, 40960, 0), "", heldNow{}, "at most 50 %", mean("48 h") + "; " + noSign, none, noSign, "48 h", newest},
		{"nothing held now, idle found before", hours(48, 81920, 40960, 10240), "", heldNow{}, "38 %", mean("48 h"), "25 %", of("48 h"), "48 h", newest},
		{"nothing held, now or before", hours(48, 81920, 0, 0), "", heldNow{}, "0 %", mean("48 h"), none, "nothing was held in the 48 h recorded", "48 h", newest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := poolTiles(tt.h, tt.why, tt.held, now)
			want := []tile{{Label: "Held, not found idle", Figure: tt.use, Note: tt.useNote}, {Label: "Idle share", Figure: tt.idle, Note: tt.idleNote},
				{Label: "Hours recorded", Figure: tt.span, Note: tt.spanNote}}
			if g, w := strings.ReplaceAll(fmt.Sprintf("%+v", got), nbsp, " "), fmt.Sprintf("%+v", want); g != w {
				t.Errorf("got  %s\nwant %s", g, w)
			}
		})
	}
}

// putPoolHours stores h as the only pool history, pool-a's.
func putPoolHours(s testServer, h *v1alpha1.PoolHourly) {
	s.kube.poolHistories = map[string]*v1alpha1.GPUPoolHistory{"pool-a": {ObjectMeta: metav1.ObjectMeta{Name: "pool-a"}, Spec: v1alpha1.GPUPoolHistorySpec{Hourly: h}}}
}

// timeSection is what a pool's section says, its tables aside.
func timeSection(t *testing.T, body, id string) string {
	t.Helper()
	return textOf(regexp.MustCompile(`(?s)<details.*?</details>`).ReplaceAllString(section(t, body, id), " "))
}

// TestObserveTimeUnmeasuredIsNotActive: when the readings stop, the controller
// finds nothing idle and records held memory as active. The page then gives
// limits or no figure, says how many reservations are not measured, and agrees
// with the chart beside it; the rule itself is always on the page.
func TestObserveTimeUnmeasuredIsNotActive(t *testing.T) {
	t.Parallel()
	const rule = "Hours when the GPU was not measured also count as active. This page cannot tell which hours those were, so the real idle share can be higher."
	lost := func() testServer {
		s := observeServer(t)
		for i := range s.invr.assignments {
			a := &s.invr.assignments[i]
			a.Status.Conditions = a.Status.Conditions[:1]
			withUsage(a, v1alpha1.GPUReservationUsage{}, metav1.ConditionUnknown)
		}
		return s
	}
	empty := observeServer(t)
	empty.invr.assignments = nil
	for _, tt := range []struct {
		name  string
		s     testServer
		idle  int32
		tiles map[string]string
		wants []string
	}{
		{"every reading lost", lost(), 0, map[string]string{"Held, not found idle": "at most 50 %", "Idle share": "no data"},
			[]string{"2 of 2 reservations held here now are not measured: their memory is drawn as active."}},
		{"lost after idle hours", lost(), 10240, map[string]string{"Held, not found idle": "at most 38 %", "Idle share": "at least 25 %"},
			[]string{"2 of 2 reservations held here now are not measured"}},
		{"nothing held now", empty, 0, map[string]string{"Held, not found idle": "at most 50 %", "Idle share": "no data"},
			[]string{"no sign that what was held was measured"}},
		{"measured", observeServer(t), 10240, map[string]string{"Held, not found idle": "38 %", "Idle share": "25 %"},
			[]string{"25 % of the memory held in the last 24 hours was idle."}},
	} {
		putPoolHours(tt.s, poolHours(tt.s.clk.Now(), 696, 81920, 40960, tt.idle))
		body := observe(t, tt.s, routeObserveTime)
		first := timeSection(t, body, "pool-0")
		wantTiles(t, section(t, body, "pool-0"), tt.tiles)
		containsAll(t, tt.name, first, tt.wants...)
		containsAll(t, tt.name, body, rule)
		if tt.name != "measured" && strings.Contains(first, "in the last 24 hours was idle") {
			t.Errorf("%s: an idle share of the last day", tt.name)
		}
	}
}

// TestHeldIn: the reservations that hold a GPU of the pool and could have been
// measured. One that waits holds nothing; one being released is on its way
// out; one that the controller may not have polled yet is no evidence.
func TestHeldIn(t *testing.T) {
	t.Parallel()
	now := billingNow
	hold := func(idle metav1.ConditionStatus, change func(*v1alpha1.GPUReservation)) v1alpha1.GPUReservation {
		a := observedHold("team-a", "r", "pool-a", "node-a", "gpu-0", "20Gi", now, idle)
		if change != nil {
			change(&a)
		}
		return a
	}
	reservedAgo := func(d time.Duration) func(*v1alpha1.GPUReservation) {
		return func(a *v1alpha1.GPUReservation) {
			a.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-d))
		}
	}
	for _, tt := range []struct {
		name string
		a    v1alpha1.GPUReservation
		want heldNow
	}{
		{"active", hold(metav1.ConditionFalse, nil), heldNow{Total: 1, Measured: 1}},
		{"idle", hold(metav1.ConditionTrue, nil), heldNow{Total: 1, Measured: 1}},
		{"readings lost", hold(metav1.ConditionUnknown, nil), heldNow{Total: 1}},
		{"never measured", hold("", nil), heldNow{Total: 1}},
		{"expired, not measured", hold("", func(a *v1alpha1.GPUReservation) { a.Status.Phase = v1alpha1.PhaseExpired }), heldNow{Total: 1}},
		{"another pool", hold("", func(a *v1alpha1.GPUReservation) { a.Spec.Pool = "pool-b" }), heldNow{}},
		{"waiting, holds nothing", hold("", func(a *v1alpha1.GPUReservation) {
			a.Status = v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhasePending}
		}), heldNow{}},
		{"being released", hold(metav1.ConditionUnknown, func(a *v1alpha1.GPUReservation) { a.Status.Phase = v1alpha1.PhaseReleasing }), heldNow{}},
		{"20 seconds old", hold("", reservedAgo(20*time.Second)), heldNow{}},
		{"young and measured", hold(metav1.ConditionFalse, reservedAgo(time.Minute)), heldNow{Total: 1, Measured: 1}},
		{"past the longest interval", hold("", reservedAgo(maxActivityInterval+time.Second)), heldNow{Total: 1}},
	} {
		if got := heldIn("pool-a", []v1alpha1.GPUReservation{tt.a}, false, now); got != tt.want {
			t.Errorf("%s: %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

// TestObserveTimeNothingDrawnAsActive: the line about unmeasured reservations
// is about the chart: a pool without one does not have it.
func TestObserveTimeNothingDrawnAsActive(t *testing.T) {
	t.Parallel()
	s := observeServer(t) // team-c holds pool-b's card, unmeasured; no history
	if got := timeSection(t, observe(t, s, routeObserveTime), "pool-1"); strings.Contains(got, "drawn as active") {
		t.Errorf("no chart, and yet: %s", got)
	}
}

// TestObserveTimeGapIsNotNothing: hours that were not recorded are said to be
// that, never that nothing was held, in the tiles and beside the charts.
func TestObserveTimeGapIsNotNothing(t *testing.T) {
	t.Parallel()
	s := timeServer(t)
	now := s.clk.Now()
	h := poolHours(now, 2, 81920, 0, 0)
	h.End = metav1.NewTime(now.Add(-72 * time.Hour))
	putPoolHours(s, h)
	first := timeSection(t, observe(t, s, routeObserveTime), "pool-0")
	containsAll(t, "two hours", first, "nothing was held in the 2 h recorded", "Nothing was held in the hours recorded.", "No hour was recorded in the last 24 hours.")
	if strings.Contains(first, "held in the last 30 days") {
		t.Errorf("a gap is said to be nothing held: %s", first)
	}

	// The tiles and the charts start on the same day.
	h = poolHours(now, 5, 81920, 40960, 0)
	h.End = metav1.NewTime(now.Add(-29*day - 2*time.Hour))
	putPoolHours(s, h)
	body := observe(t, s, routeObserveTime)
	containsAll(t, "before the window", timeSection(t, body, "pool-0"), "no hour recorded in the last 30 days", "No hour was recorded in the last 30 days.")
	if strings.Contains(section(t, body, "pool-0"), `id="capacity-0-t"`) {
		t.Error("an empty frame is drawn")
	}
}

// TestCardOverTimeHourlyMeans: an hour's mean hides a few minutes of work, so
// the 14 days speak of hours by their mean, never of no activity.
func TestCardOverTimeHourlyMeans(t *testing.T) {
	t.Parallel()
	now := billingNow
	use := repeat(288, 0)
	for i := 0; i < len(use); i += 12 {
		use[i] = 5
	}
	fine := usageSeries(now.Add(-5*time.Minute), 5*time.Minute, repeat(288, 1024), use)
	h := cardHistoryRead{spec: &v1alpha1.GPUUsageHistorySpec{Fine: fine, Coarse: usageSeries(now.Add(-time.Hour), time.Hour, repeat(24, 1024), repeat(24, 0))}}
	long := cardTimeText(cardOverTime(timeCard(t, true), h, range14d, now))
	containsAll(t, "14 days", long, "100 % of the hours had a mean under 1 %, which can hide short work.")
	if strings.Contains(long, "no GPU activity") {
		t.Error("hours of short work are called no activity")
	}
	containsAll(t, "24 hours", cardTimeText(cardOverTime(timeCard(t, true), h, range24h, now)), "no GPU activity (under 1 %) in 92 % of that time.")

	// The age is the window's own; a source gone off keeps the older charts.
	h = cardHistoryRead{off: true, spec: &v1alpha1.GPUUsageHistorySpec{Fine: fine, Coarse: usageSeries(now.Add(-4*time.Hour), time.Hour, repeat(24, 1024), repeat(24, 0))}}
	if got := cardOverTime(timeCard(t, true), h, range14d, now); got.Age != "Newest reading 3 h ago." || len(got.Charts.Charts) != 2 {
		t.Errorf("age %q, %d charts", got.Age, len(got.Charts.Charts))
	}
}

// TestObserveTimeTeams: each pool has its own teams' hours; a team is escaped,
// "no team" is one; every team of the window can be chosen; hours in a pool no
// longer offered are said; the age is that of the oldest count.
func TestObserveTimeTeams(t *testing.T) {
	t.Parallel()
	s := timeServer(t)
	mem, _ := s.srv.billing.(*billing.Memory)
	start := time.Date(2026, 1, 11, 0, 0, 0, 0, time.UTC)
	other, gone := billed("p1", "ns", "team-d", 10, start, 3, nil), billed("p2", "ns", "team-e", 10, start, 3, nil)
	other.Pool, gone.Pool = "pool-b", "pool-gone"
	putRecords(t, mem, other, gone, billed("p3", "ns", `<img src=x>`, 1, start, 1, nil), billed("p4", "ns", "", 2, start, 1, nil))
	body := observe(t, s, routeObserveTime)
	rowsOf := func(id string) string {
		_, after, _ := strings.Cut(body, `id="`+id+`"`)
		raw, _, _ := strings.Cut(after, "</section>")
		var out []string
		for _, r := range tableRows(t, raw, "Share of the pool")[1:] {
			out = append(out, strings.ReplaceAll(strings.Join(r, "|"), nbsp, " "))
		}
		return strings.Join(out, "; ")
	}
	const want = "team-c|240.000000|57 %; team-b|100.000000|24 %; team-a|80.000000|19 %; no team|2.000000|under 1 %; <img src=x>|1.000000|under 1 %"
	if got := rowsOf("pool-0"); got != want {
		t.Errorf("pool-a: %s", got)
	}
	if got := rowsOf("pool-1"); got != "team-d|30.000000|100 %" {
		t.Errorf("pool-b: %s", got)
	}
	if strings.Contains(body, "<img") {
		t.Error("a team name is not escaped")
	}
	containsAll(t, "the page", body, `<option value="team-c">`, `<option value="team-d">`, "The hours of 1 pool no longer offered are not on this page")

	// The past month's count is kept for ten minutes, this month's for one.
	s.clk.Advance(5 * time.Minute)
	containsAll(t, "a cached month", observe(t, s, routeObserveTime), "counted 5 min ago")

	s.srv.billing = nil
	off := observe(t, s, routeObserveTime+"?team=team-c")
	if strings.Contains(off, "show team-c alone") {
		t.Error("the page speaks of lines it does not have")
	}
	containsAll(t, "billing off", off, "Without the billing records the team chooses no pool")
}

// TestObserveTimeRequest: the model chooses pools, a bad page number is said,
// a note about the cards only where they choose, and a history that cannot be
// read is not one that does not exist yet.
func TestObserveTimeRequest(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	pools := func(body string) int { return strings.Count(body, `<section class="card" id="pool-`) }
	if n := pools(observe(t, s, routeObserveTime+"?model=SIM-A-80GB")); n != 1 {
		t.Errorf("%d pools of the model, want 1", n)
	}
	if body := observe(t, s, routeObserveTime+"?page=x"); pools(body) != 2 || !strings.Contains(body, "The page number is not valid and is ignored.") {
		t.Error("a page number that is none is not said")
	}
	s.kube.poolHistoryErr = errors.New("the API is down")
	body := observe(t, s, routeObserveTime)
	containsAll(t, "unread", body, "the history cannot be read now", "The history of this pool cannot be read now.")
	if strings.Contains(body, "no history yet") {
		t.Error("a history that cannot be read is called none")
	}

	s = observeServer(t)
	delete(s.invr.classes, "pool-b")
	const note = "is not in these figures"
	if strings.Contains(observe(t, s, routeObserveTime), note) || !strings.Contains(observe(t, s, routeObserveTime+"?node=node-a"), note) {
		t.Error("the note about cards that cannot be shown belongs to the node and model filters")
	}

	s = observeServer(t)
	outside(s, "node-c", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-c", Phase: v1alpha1.NodePhaseUnmanaged})
	containsAll(t, "a node outside", observe(t, s, routeObserveTime+"?node=node-c"), "A node outside OpenGPUaaS is in no pool")
}
