package portal

import (
	"html"
	"net/http"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// repeat is n copies of v.
func repeat(n int, v int32) []int32 {
	out := make([]int32, n)
	for i := range out {
		out[i] = v
	}
	return out
}

// usageSeries is a series whose newest slot starts at end.
func usageSeries(end time.Time, step time.Duration, mem, util []int32) *v1alpha1.UsageSeries {
	return &v1alpha1.UsageSeries{StepSeconds: int32(step / time.Second), End: metav1.NewTime(end), MemoryMiB: mem, UtilizationPercent: util}
}

// putHistory stores the usage history of the stored reservation ns/name
// (its UID) with the two series.
func putHistory(s testServer, ns, name string, fine, coarse *v1alpha1.UsageSeries) {
	ga := s.kube.get(ns, name)
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	if s.kube.histories == nil {
		s.kube.histories = map[string]*v1alpha1.GPUUsageHistory{}
	}
	s.kube.histories[ns+"/"+name] = &v1alpha1.GPUUsageHistory{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: v1alpha1.GPUUsageHistorySpec{Reservation: &v1alpha1.HistoryReservationRef{Name: name, UID: ga.UID},
			Pool: ga.Spec.Pool, Fine: fine, Coarse: coarse},
	}
}

// busyFixture is team-b/busy, a 20 GB slice the simulated source measured
// at 35 % and 9 GiB for 18 hours, then idle (0 %) for 6: flagged idle 4
// hours later (the default threshold), its release scheduled in 3 hours.
// The hourly series says 20 % and 4 GiB, to tell the two windows apart.
func busyFixture(s testServer) {
	now := s.clk.Now()
	ga := reservedAssignment("team-b", "busy", now.Add(-25*time.Hour), now.Add(47*time.Hour))
	s.kube.put(withUsage(ga, v1alpha1.GPUReservationUsage{
		PeakGPUPercent: ptr.To[int32](35), AverageGPUPercent: ptr.To[int32](26), PeakMemory: sliceOf("9Gi"),
		LastActivity: at(s, -6*time.Hour), IdleSince: at(s, -6*time.Hour), ReleaseAt: at(s, 3*time.Hour),
	}, metav1.ConditionTrue))
	fine := usageSeries(now.Add(-5*time.Minute), 5*time.Minute, repeat(288, 9216), append(repeat(216, 35), repeat(72, 0)...))
	coarse := usageSeries(now.Add(-time.Hour), time.Hour, repeat(336, 4096), repeat(336, 20))
	putHistory(s, "team-b", "busy", fine, coarse)
}

// TestNamespacesUsageCharts (decision 38): a reservation's detail shows its
// memory against the reserved size and its GPU use over the last 24 hours,
// the simulated source's values (peak 35 %, 9 GB), the 1 % line, the
// "flagged idle" mark at idle-since plus the threshold, the scheduled
// release, the figures beside them, the same numbers as a table, and a
// sparkline in its row; all server-rendered (no script).
func TestNamespacesUsageCharts(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	busyFixture(s)
	now := s.clk.Now()
	body := namespacesBody(t, s)
	block := assignmentOf(t, body, "team-b", "busy")
	containsAll(t, "the page", body, `<link rel="stylesheet" href="/static/charts.css">`)
	containsAll(t, "the block", html.UnescapeString(block),
		`<svg class="sparkline"`,
		`<figcaption>GPU memory used, GB, last 24 hours (UTC)</figcaption>`,
		`<figcaption>GPU use, %, last 24 hours (UTC)</figcaption>`,
		">GPU memory used by team-b/busy, against its reserved 20 GB</title>",
		">GPU use of team-b/busy</title>",
		// The window runs to the release; the figures in words.
		"GPU use, %, 31 Dec, 00:00 UTC to 1 Jan, 04:00 UTC: peak 35 at 31 Dec, 00:00 UTC, average 26.3 over 288 readings.",
		"GPU memory used, GB, 31 Dec, 00:00 UTC to 1 Jan, 04:00 UTC: peak 9 at",
		`<li><span class="key key-limit"></span>Reserved 20 GB</li>`,
		`<li><span class="key key-limit"></span>Below 1 % counts as no activity</li>`,
		// Idle since 18:00 plus the 4 h threshold.
		`<line class="mark" x1="353.4" y1="20" x2="353.4" y2="156"/>`,
		`<li><span class="key key-mark"></span>Flagged idle 22:00 UTC</li>`,
		`<line class="mark-release"`, `<li><span class="key key-release"></span>Release 03:00 UTC</li>`,
		`<rect class="ahead"`,
		// The figures beside the charts, since reserved.
		"<dt>Peak memory</dt><dd>9 GB <span class=\"muted\">of 20 GB</span></dd>",
		"<dt>Peak GPU use</dt><dd>35 % <span class=\"muted\">since reserved</span></dd>",
		"<dt>Average GPU use</dt><dd>26 % <span class=\"muted\">since reserved</span></dd>",
		"<dt>Last activity</dt><dd>"+string(localTime(now.Add(-6*time.Hour)))+"</dd>",
		// The same numbers as a table: one row per span of equal readings.
		`<details class="chart-table"><summary>Show as table</summary>`,
		`<th scope="col" class="num">GPU memory used, GB</th><th scope="col" class="num">GPU use, %</th>`,
		"<tr><td>"+string(localTime(now.Add(-24*time.Hour)))+"</td><td>"+string(localTime(now.Add(-6*time.Hour)))+`</td><td class="num">9</td><td class="num">35</td></tr>`,
		"<tr><td>"+string(localTime(now.Add(-6*time.Hour)))+"</td><td>"+string(localTime(now))+`</td><td class="num">9</td><td class="num">0</td></tr>`,
		// The switch, a link for each window.
		`<a href="/namespaces?range=14d#team-b%2fbusy">Last 14 days</a>`,
	)
	for _, lack := range []string{"GPU power", "No measurements yet"} {
		if strings.Contains(block, lack) {
			t.Errorf("the block has %q", lack)
		}
	}
	if n := strings.Count(block, `<figure class="chart">`); n != 2 {
		t.Errorf("%d charts, want memory and use", n)
	}
	// The usage lines no longer repeat what the figures say.
	if strings.Contains(block, "GPU use: peak 35 %") || strings.Contains(block, "last activity 6 h ago") {
		t.Errorf("the figures are said twice:\n%s", textOf(block))
	}
}

// TestNamespacesUsageRange: ?range=14d draws the hourly series over 14 days;
// any other value is refused.
func TestNamespacesUsageRange(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	busyFixture(s)
	rec := s.do(http.MethodGet, "/namespaces?range=14d", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("code %d", rec.Code)
	}
	block := html.UnescapeString(assignmentOf(t, rec.Body.String(), "team-b", "busy"))
	containsAll(t, "14 days", block,
		"<figcaption>GPU memory used, GB, last 14 days (UTC)</figcaption>",
		": peak 4 at", "average 20 over 336 readings",
		`<a aria-current="page" href="/namespaces?range=14d#team-b%2fbusy">Last 14 days</a>`,
		`<a href="/namespaces?range=24h#team-b%2fbusy">Last 24 hours</a>`,
	)
	for _, q := range []string{"?range=7d", "?range=", "?range=24h&range=14d", "?range=24H"} {
		if got := s.do(http.MethodGet, "/namespaces"+q, "alice"); got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "range=14d") {
			t.Errorf("%s: code %d", q, got.Code)
		}
	}
}

// TestNamespacesUsageRangeOpensHistory (review M2 of F9 PR 2): a usage
// window link loads the page with the History fold of a card with charts
// open, so the charts asked for are in view; a plain load keeps it closed.
func TestNamespacesUsageRangeOpensHistory(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	busyFixture(s)
	for path, want := range map[string]string{
		"/namespaces?range=14d": `<details class="history" open>`,
		"/namespaces?range=24h": `<details class="history" open>`,
		"/namespaces":           `<details class="history">`,
	} {
		if block := assignmentOf(t, s.do(http.MethodGet, path, "alice").Body.String(), "team-b", "busy"); !strings.Contains(block, want) {
			t.Errorf("%s: the card lacks %s", path, want)
		}
	}
}

// TestNamespacesUsageChartsReadable: the portal reads the history of a
// reservation the page shows, never one of a namespace the user may not
// list reservations in, and lists no history.
func TestNamespacesUsageChartsReadable(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	busyFixture(s)
	now := s.clk.Now()
	fine := usageSeries(now.Add(-5*time.Minute), 5*time.Minute, repeat(288, 1024), repeat(288, 50))
	for _, ns := range []string{"other", "team-a"} {
		s.kube.put(reservedAssignment(ns, "theirs", now.Add(-time.Hour), now.Add(5*time.Hour)))
		putHistory(s, ns, "theirs", fine, nil)
	}
	body := namespacesBody(t, s)
	if strings.Count(body, `<figure class="chart">`) != 2 {
		t.Errorf("%d charts, want team-b/busy's two", strings.Count(body, `<figure class="chart">`))
	}
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	if got := strings.Join(s.kube.historyGets, " "); got != "team-b/busy" {
		t.Errorf("history Gets %q, want team-b/busy only", got)
	}
	for k := range s.kube.listKinds {
		if strings.Contains(k, "GPUUsageHistory") {
			t.Errorf("a list of histories: %s", k)
		}
	}
}

// TestNamespacesUsageChartsBounded: one Get per reservation shown, at most
// historyGetMax per page; the rows past it keep their figures, without a
// chart.
func TestNamespacesUsageChartsBounded(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	fine := usageSeries(now.Add(-5*time.Minute), 5*time.Minute, repeat(288, 1024), repeat(288, 50))
	for i := range historyGetMax + 8 {
		name := "r" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		s.kube.put(withUsage(reservedAssignment("team-b", name, now.Add(-time.Hour), now.Add(5*time.Hour)),
			v1alpha1.GPUReservationUsage{PeakGPUPercent: ptr.To[int32](50), AverageGPUPercent: ptr.To[int32](50)}, metav1.ConditionFalse))
		putHistory(s, "team-b", name, fine, nil)
	}
	body := namespacesBody(t, s)
	if n := strings.Count(body, `<svg class="sparkline"`); n != historyGetMax {
		t.Errorf("%d sparklines, want %d", n, historyGetMax)
	}
	if n := strings.Count(body, `<span class="label">Peak use 50 %</span>`); n != 8 {
		t.Errorf("%d rows past the bound keep their figures, want 8", n)
	}
	s.kube.mu.Lock()
	gets := len(s.kube.historyGets)
	s.kube.mu.Unlock()
	if gets != historyGetMax {
		t.Errorf("%d history Gets, want %d", gets, historyGetMax)
	}
	if !strings.Contains(s.logs.String(), "usage histories") {
		t.Errorf("the bound is not logged:\n%s", s.logs.String())
	}
}

// TestNamespacesUsageChartsEmpty: without a reading, when the first is
// expected. Without a history object yet (a fresh reservation, before the
// controller's first poll: no usage published yet), "within" the longest
// fine step plus the writer's lag; with one, at the close of the object's
// current slot plus the writer's lag, to the minute; a history with readings
// only outside the window says so; a pending reservation reads no history.
func TestNamespacesUsageChartsEmpty(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.clk.Advance(150 * time.Second) // 00:02:30
	now := s.clk.Now()
	measured := v1alpha1.GPUReservationUsage{PeakGPUPercent: ptr.To[int32](0), AverageGPUPercent: ptr.To[int32](0)}
	put := func(name string, u *v1alpha1.GPUReservationUsage) {
		ga := reservedAssignment("team-b", name, now.Add(-time.Minute), now.Add(5*time.Hour))
		ga.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-time.Minute))
		if u != nil {
			withUsage(ga, *u, metav1.ConditionFalse)
		}
		s.kube.put(ga)
	}
	put("fresh", nil)
	put("gaps", &measured)
	putHistory(s, "team-b", "gaps", usageSeries(now.Add(-150*time.Second), 5*time.Minute, repeat(3, -1), repeat(3, -1)), nil)
	put("gaps30", &measured)
	putHistory(s, "team-b", "gaps30", usageSeries(now.Add(-30*time.Second), 30*time.Second, repeat(3, -1), repeat(3, -1)), nil)
	put("renamed", &measured)
	putHistory(s, "team-b", "renamed", usageSeries(now.Add(-150*time.Second), 5*time.Minute, repeat(3, 1024), repeat(3, 9)), nil)
	s.kube.mu.Lock()
	s.kube.histories["team-b/renamed"].Spec.Reservation.UID = "another-reservation"
	s.kube.mu.Unlock()
	put("stale", &measured)
	putHistory(s, "team-b", "stale", usageSeries(now.Add(-30*time.Hour), 5*time.Minute, repeat(12, 1024), repeat(12, 40)), nil)
	pending := reservedAssignment("team-b", "pending", now.Add(-time.Minute), now.Add(5*time.Hour))
	pending.Status.Phase = v1alpha1.PhasePending
	s.kube.put(pending)

	body := namespacesBody(t, s)
	for name, want := range map[string]string{
		"fresh":   "No measurements yet. The first is expected within 6 min.",
		"renamed": "No measurements yet. The first is expected within 6 min.",
		"gaps":    timesMarked("No measurements yet. The first is expected at 2026-01-01 00:06 UTC."),
		"gaps30":  timesMarked("No measurements yet. The first is expected at 2026-01-01 00:04 UTC."),
		"stale":   "No measurement in the last 24 hours.",
	} {
		block := assignmentOf(t, body, "team-b", name)
		if !strings.Contains(block, want) || strings.Contains(block, "<svg") {
			t.Errorf("%s lacks the empty state %q (or has a chart or a sparkline):\n%s", name, want, block)
		}
	}
	if block := assignmentOf(t, body, "team-b", "pending"); strings.Contains(block, "usage-charts") {
		t.Errorf("a pending reservation has a usage block:\n%s", block)
	}
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	for _, k := range s.kube.historyGets {
		if k == "team-b/pending" {
			t.Error("the history of a pending reservation was read")
		}
	}
}

// TestNamespacesUsageNotMeasured: "not measured" only when the cluster
// measures nothing: no reservation the page read carries usage although one
// has held its GPU longer than the longest activity interval.
func TestNamespacesUsageNotMeasured(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	old := reservedAssignment("team-b", "old", now.Add(-2*time.Hour), now.Add(5*time.Hour))
	old.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-time.Hour))
	s.kube.put(old)
	fresh := reservedAssignment("team-b", "fresh", now.Add(-time.Minute), now.Add(5*time.Hour))
	fresh.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-time.Minute))
	s.kube.put(fresh)
	body := namespacesBody(t, s)
	for _, name := range []string{"old", "fresh"} {
		if block := assignmentOf(t, body, "team-b", name); !strings.Contains(block, "Usage is not measured on this cluster.") {
			t.Errorf("%s:\n%s", name, block)
		}
	}
	// Alone, a reservation younger than the longest interval is no evidence.
	y := newTestServer(t)
	y.kube.put(fresh)
	if block := assignmentOf(t, namespacesBody(t, y), "team-b", "fresh"); !strings.Contains(block, "No measurements yet") {
		t.Errorf("a fresh reservation alone:\n%s", block)
	}
}

// TestNamespacesUsageChartsShortStep: at a fine step under 5 minutes (30 s:
// the fine ring holds 2.4 hours), the 24-hour window takes the fine ring
// where it reaches, rolled up to 5 minutes, and the hourly ring before it;
// the sparkline the same.
func TestNamespacesUsageChartsShortStep(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	s.kube.put(withUsage(reservedAssignment("team-b", "quick", now.Add(-30*time.Hour), now.Add(40*time.Hour)),
		v1alpha1.GPUReservationUsage{PeakGPUPercent: ptr.To[int32](60), AverageGPUPercent: ptr.To[int32](25)}, metav1.ConditionFalse))
	fine := usageSeries(now.Add(-30*time.Second), 30*time.Second, repeat(288, 2048), repeat(288, 60))
	coarse := usageSeries(now.Add(-time.Hour), time.Hour, repeat(336, 1024), repeat(336, 20))
	putHistory(s, "team-b", "quick", fine, coarse)
	block := html.UnescapeString(assignmentOf(t, namespacesBody(t, s), "team-b", "quick"))
	containsAll(t, "30 s step", block,
		// 29 slots of 5 minutes from the fine ring (2 h 24 min), 259 hourly before.
		"GPU use, %, 31 Dec, 00:00 UTC to 1 Jan, 00:00 UTC: peak 60 at 31 Dec, 21:35 UTC, average 24 over 288 readings.",
		"GPU memory used, GB, 31 Dec, 00:00 UTC to 1 Jan, 00:00 UTC: peak 2 at",
		`<svg class="sparkline"`,
		`<td class="num">1</td><td class="num">20</td></tr>`,
		`<td class="num">2</td><td class="num">60</td></tr>`,
		"(hourly before ",
	)
}

// TestNamespacesUsageChartsWindowRules: a slot counts in a window when it
// overlaps it (the chart's rule), and power is drawn only with a reading in
// the window.
func TestNamespacesUsageChartsWindowRules(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	u := v1alpha1.GPUReservationUsage{PeakGPUPercent: ptr.To[int32](5), AverageGPUPercent: ptr.To[int32](5)}
	s.kube.put(withUsage(reservedAssignment("team-b", "edge", now.Add(-20*24*time.Hour), now.Add(5*time.Hour)), u, metav1.ConditionFalse))
	// One hourly slot that starts before the 14 days and ends inside them.
	putHistory(s, "team-b", "edge", nil, usageSeries(now.Add(-14*24*time.Hour-30*time.Minute), time.Hour, []int32{1024}, []int32{5}))
	whole := reservedAssignment("team-b", "whole", now.Add(-3*24*time.Hour), now.Add(5*time.Hour))
	whole.Spec.Memory, whole.Spec.Cards = nil, ptr.To[int32](1)
	s.kube.put(withUsage(whole, u, metav1.ConditionFalse))
	// Power only in the slots older than 24 hours, use in the newer ones.
	fine := usageSeries(now.Add(-23*time.Hour), 5*time.Minute, repeat(288, 1024), append(repeat(12, -1), repeat(276, 5)...))
	fine.PowerWatts = append(repeat(12, 300), repeat(276, -1)...)
	putHistory(s, "team-b", "whole", fine, nil)

	edge := assignmentOf(t, s.do(http.MethodGet, "/namespaces?range=14d", "alice").Body.String(), "team-b", "edge")
	if !strings.Contains(edge, `<figure class="chart">`) {
		t.Errorf("a slot overlapping the window is not drawn:\n%s", edge)
	}
	block := assignmentOf(t, namespacesBody(t, s), "team-b", "whole")
	if !strings.Contains(block, "GPU use, %, last 24 hours") || strings.Contains(block, "GPU power draw") {
		t.Errorf("power without a reading in the window, or no use chart:\n%s", block)
	}
}

// TestNamespacesUsageChartsConcurrent: the history Gets of a page overlap,
// at most historyGetConcurrency at once.
func TestNamespacesUsageChartsConcurrent(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	fine := usageSeries(now.Add(-5*time.Minute), 5*time.Minute, repeat(288, 1024), repeat(288, 50))
	for i := range 12 {
		name := "c" + string(rune('a'+i))
		s.kube.put(withUsage(reservedAssignment("team-b", name, now.Add(-time.Hour), now.Add(5*time.Hour)),
			v1alpha1.GPUReservationUsage{PeakGPUPercent: ptr.To[int32](50), AverageGPUPercent: ptr.To[int32](50)}, metav1.ConditionFalse))
		putHistory(s, "team-b", name, fine, nil)
	}
	s.kube.mu.Lock()
	s.kube.historyPause = 20 * time.Millisecond
	s.kube.mu.Unlock()
	body := namespacesBody(t, s)
	if n := strings.Count(body, `<svg class="sparkline"`); n != 12 {
		t.Errorf("%d sparklines, want 12", n)
	}
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	if m := s.kube.historyMaxInFlight; m < 2 || m > historyGetConcurrency {
		t.Errorf("%d Gets at once, want 2 to %d", m, historyGetConcurrency)
	}
}

// TestNamespacesUsageChartsUnreadable: a failed read says so and keeps the
// page.
func TestNamespacesUsageChartsUnreadable(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	busyFixture(s)
	s.kube.historyErr = errTest
	block := assignmentOf(t, namespacesBody(t, s), "team-b", "busy")
	if !strings.Contains(block, "The usage history cannot be read now.") || strings.Contains(block, "<svg") {
		t.Errorf("block:\n%s", block)
	}
}

// TestNamespacesUsageChartsPower: a whole-card reservation also draws its
// power when the source gives it, against the cards' memory; a slice never
// (TestNamespacesUsageCharts).
func TestNamespacesUsageChartsPower(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	ga := reservedAssignment("team-b", "whole", now.Add(-time.Hour), now.Add(47*time.Hour))
	ga.Spec.Memory, ga.Spec.Cards = nil, ptr.To[int32](2)
	s.kube.put(withUsage(ga, v1alpha1.GPUReservationUsage{PeakGPUPercent: ptr.To[int32](90), AverageGPUPercent: ptr.To[int32](80)}, metav1.ConditionFalse))
	fine := usageSeries(now.Add(-5*time.Minute), 5*time.Minute, repeat(12, 81920), repeat(12, 90))
	fine.PowerWatts = append(repeat(11, 600), -1)
	putHistory(s, "team-b", "whole", fine, nil)
	block := html.UnescapeString(assignmentOf(t, namespacesBody(t, s), "team-b", "whole"))
	containsAll(t, "whole cards", block,
		"<figcaption>GPU power draw, W, last 24 hours (UTC)</figcaption>",
		"GPU power draw, W, 31 Dec, 00:00 UTC to 1 Jan, 00:00 UTC: peak 600 at",
		`<th scope="col" class="num">GPU power draw, W</th>`,
		"</span>Reserved 2 whole cards, 160 GB</li>",
	)
}
