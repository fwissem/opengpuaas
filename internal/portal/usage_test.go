package portal

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// withUsage sets status.usage of ga to u and, unless idle is empty, the
// condition Idle with that status (the controller's reasons).
func withUsage(ga *v1alpha1.GPUReservation, u v1alpha1.GPUReservationUsage, idle metav1.ConditionStatus) *v1alpha1.GPUReservation {
	ga.Status.Usage = &u
	reason := map[metav1.ConditionStatus]string{
		metav1.ConditionTrue: v1alpha1.ReasonNoActivity, metav1.ConditionFalse: v1alpha1.ReasonActive, metav1.ConditionUnknown: v1alpha1.ReasonSourceUnavailable,
	}[idle]
	if idle != "" {
		ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionIdle, Status: idle, Reason: reason, Message: "the controller's words"})
	}
	return ga
}

// Decision 42: one statement about usage. No pod ever ran: "No pod uses this
// reservation yet, so there is nothing to measure." and no chip; a pod runs
// and no figure yet: the forecast of the first reading, and once that time
// has passed "Nothing has been measured yet; while usage cannot be measured,
// nothing is flagged or released."; figures stopped after figures existed:
// the "unknown since" chip and the last figures, as before. The Admin
// view's usage cell follows the same rules.
func TestUsageSaysOneThing(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	pods := []string{"pod-1"}
	put := func(name string, age time.Duration, consumers []string, u v1alpha1.GPUReservationUsage, idle metav1.ConditionStatus) {
		a := reservedAssignment("team-b", name, now.Add(-age), now.Add(23*time.Hour))
		a.Status.Consumers = consumers
		a.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-age))
		s.kube.put(withUsage(a, u, idle))
	}
	put("nopod", time.Hour, nil, v1alpha1.GPUReservationUsage{UnknownSince: at(s, -50*time.Minute)}, metav1.ConditionUnknown)
	put("fresh", time.Minute, pods, v1alpha1.GPUReservationUsage{UnknownSince: at(s, -time.Minute)}, metav1.ConditionUnknown)
	put("stale", 20*time.Minute, pods, v1alpha1.GPUReservationUsage{UnknownSince: at(s, -20*time.Minute)}, metav1.ConditionUnknown)
	put("ran", 3*time.Hour, nil, v1alpha1.GPUReservationUsage{LastActivity: at(s, -2*time.Hour), UnknownSince: at(s, -50*time.Minute)}, metav1.ConditionUnknown)
	put("active", 3*time.Hour, pods, v1alpha1.GPUReservationUsage{LastActivity: at(s, -5*time.Minute), PeakMemory: sliceOf("9Gi")}, metav1.ConditionFalse)
	body := namespacesBody(t, s)
	const nothing = "No pod uses this reservation yet, so there is nothing to measure."
	const stale = "Nothing measured yet. Nothing is released meanwhile."
	for name, tt := range map[string]struct{ want, lack []string }{
		"nopod":  {[]string{nothing}, []string{"Usage unknown", "nknown since", "No measurements yet", "Last known figures", stale}},
		"fresh":  {[]string{"No measurements yet. The first is expected within 6 min."}, []string{"Usage unknown", "Last known figures", nothing, stale}},
		"stale":  {[]string{stale}, []string{"expected", "Usage unknown", "Last known figures", nothing}},
		"ran":    {[]string{"Usage unknown since", "Last known figures"}, []string{nothing, stale}},
		"active": {nil, []string{"Usage unknown", nothing, stale, "No measurements yet"}},
	} {
		block := assignmentOf(t, body, "team-b", name)
		for _, w := range tt.want {
			if strings.Count(block, w) != 1 {
				t.Errorf("%s does not say once %q:\n%s", name, w, block)
			}
		}
		for _, not := range tt.lack {
			if strings.Contains(block, not) {
				t.Errorf("%s says %q:\n%s", name, not, block)
			}
		}
	}
	admin := s.do(http.MethodGet, "/admin", "root").Body.String()
	// The panel of a pod-less reservation says why there is no Reclaim now.
	const reclaim = "No pods use this reservation."
	for name, tt := range map[string]struct{ want, lack string }{
		"nopod": {"No pod yet", "Unknown since"}, "fresh": {"No figures yet", "Unknown since"}, "ran": {"Unknown since", "No pod yet"},
		"active": {"Reclaim now…", reclaim},
	} {
		if rows := adminRows(t, admin, "team-b/"+name); !strings.Contains(rows, tt.want) || strings.Contains(rows, tt.lack) {
			t.Errorf("the Admin view of %s lacks %q or says %q:\n%s", name, tt.want, tt.lack, rows)
		}
	}
	if rows := adminRows(t, admin, "team-b/nopod"); !strings.Contains(rows, reclaim) || !strings.Contains(rows, "Delete returns the GPU immediately.") || strings.Contains(rows, "Reclaim now…") {
		t.Errorf("the Admin view of a pod-less reservation does not explain Reclaim now:\n%s", rows)
	}
	// Nothing measured: "unknown", never "never" or a hint (decision 42).
	if rows := adminRows(t, admin, "team-b/nopod"); !strings.Contains(rows, "<dt>Last activity</dt><dd>unknown</dd>") || !strings.Contains(rows, "<dt>Suggested size</dt><dd>unknown</dd>") {
		t.Errorf("the Admin panel of an unmeasured reservation claims a measurement:\n%s", rows)
	}
	if strings.Contains(admin, "No device has reported usage") {
		t.Error("the Admin view says no device has a reading while a reservation is measured")
	}
}

// Decision 42: while the activity source itself is unavailable (every
// reservation holding a GPU is Unknown, as Settings judges it), a
// reservation whose figures stopped says why instead of "unknown since", and
// Admin > Reservations links to Settings under its table.
func TestUsageSaysWhenTheActivitySourceIsDown(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	since := now.Add(-50 * time.Minute).UTC()
	ran := reservedAssignment("team-b", "ran", now.Add(-3*time.Hour), now.Add(23*time.Hour))
	ran.Status.Consumers = nil
	s.kube.put(withUsage(ran, v1alpha1.GPUReservationUsage{LastActivity: at(s, -2*time.Hour), UnknownSince: ptr.To(metav1.NewTime(since))}, metav1.ConditionUnknown))
	s.invr.mu.Lock()
	for i := range s.invr.assignments {
		a := &s.invr.assignments[i]
		if a.Status.Phase == v1alpha1.PhaseReserved {
			a.Status.Usage = &v1alpha1.GPUReservationUsage{UnknownSince: ptr.To(metav1.NewTime(since))}
			a.Status.Conditions = append(a.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionIdle, Status: metav1.ConditionUnknown, Reason: v1alpha1.ReasonSourceUnavailable})
		}
	}
	s.invr.mu.Unlock()
	// Round 5: the portal cannot tell a failing source from one without a
	// reading, so it says what it knows.
	sentence := "No usage reading since " + since.Format(timeFormat) + ". Nothing is released meanwhile."
	block := assignmentOf(t, namespacesBody(t, s), "team-b", "ran")
	if strings.Count(block, timesMarked(sentence)) != 1 || strings.Contains(block, "Usage unknown since") || strings.Contains(block, "activity source") {
		t.Errorf("the reservation does not say once why usage is unknown:\n%s", block)
	}
	admin := s.do(http.MethodGet, "/admin", "root").Body.String()
	note := regexp.MustCompile(`<p class="muted table-note">No device has reported usage since <time[^<]*</time>\. Usage is unavailable\. See <a href="/admin/settings">Settings</a>\.</p>`)
	if !note.MatchString(admin) {
		t.Errorf("Admin > Reservations has no line about the readings:\n%s", mainContent(admin))
	}
	if !strings.Contains(admin, `<div class="tile"><dt>Idle</dt><dd class="tile-figure">not measured</dd><dd class="tile-note">no usage reading for any device</dd></div>`) {
		t.Errorf("the Idle tile claims a count while nothing is measured:\n%s", mainContent(admin))
	}
}

// at is a status time d from now.
func at(s testServer, d time.Duration) *metav1.Time {
	return ptr.To(metav1.NewTime(s.clk.Now().Add(d)))
}

// TestManyUnusedReservationsInOneWarning: over three, the top of My
// reservations has one warning that links to each, not one banner for each.
func TestManyUnusedReservationsInOneWarning(t *testing.T) {
	t.Parallel()
	for _, count := range []int{3, 4, 30} {
		s := newTestServer(t)
		now := s.clk.Now()
		for i := range count {
			ga := reservedAssignment("team-b", fmt.Sprintf("unused-%02d", i), now.Add(-9*time.Hour), now.Add(time.Hour))
			s.kube.put(withUsage(ga, v1alpha1.GPUReservationUsage{IdleSince: at(s, -6*time.Hour), SampledAt: at(s, 0)}, metav1.ConditionTrue))
		}
		body := s.do("GET", "/namespaces", "alice").Body.String()
		one := fmt.Sprintf("%d reservations have a GPU with no use seen. Release those you no longer need:", count)
		if strings.Contains(body, one) != (count > 3) {
			t.Errorf("%d unused: one warning for all %t", count, strings.Contains(body, one))
		}
		want := 2 * count // at the top and in the row
		if count > 3 {
			want = count
		}
		if got := strings.Count(body, "No GPU use seen since"); got != want {
			t.Errorf("%d unused: %d banners, want %d", count, got, want)
		}
	}
}

// usageFixture puts in team-b one reservation per state of the usage
// figures; two have a stray release date.
func usageFixture(s testServer) {
	now := s.clk.Now()
	timed := func(name string) *v1alpha1.GPUReservation {
		return reservedAssignment("team-b", name, now.Add(-time.Hour), now.Add(71*time.Hour))
	}
	figures := v1alpha1.GPUReservationUsage{
		PeakGPUPercent: ptr.To[int32](35), AverageGPUPercent: ptr.To[int32](6),
		PeakMemory: sliceOf("9856Mi"), SuggestedSize: sliceOf("20Gi"), LastActivity: at(s, -2*time.Hour),
	}
	active := timed("active")
	active.Spec.Memory = sliceOf("80Gi")
	s.kube.put(withUsage(active, figures, metav1.ConditionFalse))

	// O9: the controller never writes a hint before activity; the page
	// shows none even if one were there.
	s.kube.put(withUsage(timed("fresh"), v1alpha1.GPUReservationUsage{SuggestedSize: sliceOf("10Gi")}, metav1.ConditionFalse))

	// Memory held, never computed (O3: not activity): the peak shows, the
	// hint does not (O9).
	s.kube.put(withUsage(timed("held"), v1alpha1.GPUReservationUsage{
		PeakGPUPercent: ptr.To[int32](0), AverageGPUPercent: ptr.To[int32](0), PeakMemory: sliceOf("12Gi"), SuggestedSize: sliceOf("20Gi"),
	}, metav1.ConditionFalse))

	idle := figures
	idle.LastActivity, idle.IdleSince = at(s, -6*time.Hour), at(s, -6*time.Hour)
	s.kube.put(withUsage(timed("idle"), idle, metav1.ConditionTrue))

	sched := idle
	sched.IdleSince, sched.ReleaseAt = at(s, -25*time.Hour), at(s, 23*time.Hour)
	s.kube.put(withUsage(timed("scheduled"), sched, metav1.ConditionTrue))

	unknown := figures
	unknown.UnknownSince = at(s, -95*time.Minute)
	s.kube.put(withUsage(timed("unknown"), unknown, metav1.ConditionUnknown))

	pending := lifetimeRequest(s, "pending", nil, v1alpha1.ReasonAwaitingApproval)
	pendingUsage := sched
	pendingUsage.ReleaseAt = at(s, 22*time.Hour)
	s.kube.put(withUsage(pending, pendingUsage, metav1.ConditionTrue))

	lifetime := lifetimeRequest(s, "lifetime", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}, v1alpha1.ReasonLifetimeActive)
	// Idle longer than "idle": the State sort puts it first among the idle.
	lifetimeUsage := idle
	lifetimeUsage.IdleSince = at(s, -8*time.Hour)
	s.kube.put(withUsage(lifetime, lifetimeUsage, metav1.ConditionTrue))

	whole := timed("whole")
	whole.Spec.Memory, whole.Spec.Cards = nil, ptr.To[int32](2)
	wholeUsage := figures
	wholeUsage.PeakMemory = sliceOf("133Gi")
	s.kube.put(withUsage(whole, wholeUsage, metav1.ConditionFalse))

	s.kube.put(timed("unmeasured"))
}

// TestNamespacesUsage (design §4): each row shows the controller's figures,
// the hint when there is one, the idle or unknown label and, while it is
// idle, the warning. A stored release date shows nowhere.
func TestNamespacesUsage(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	usageFixture(s)
	now := s.clk.Now()
	when := func(d time.Duration) string { return now.Add(d).UTC().Format(timeFormat) }
	banner := func(idleSince time.Duration) string {
		return "No GPU use seen since " + when(idleSince) + ". Release the reservation if you no longer need it."
	}
	body := namespacesBody(t, s)
	if strings.Contains(body, "will be released") || strings.Contains(body, "released for inactivity") || strings.Contains(body, "unless a pod uses") {
		t.Error("the page promises a release for inactivity")
	}
	// F9 wording M72, M73: the sizes and the use in chips, the hint after them.
	const use = `<span class="label">Peak use 35 %</span> <span class="label">Average use 6 %</span>`
	tests := []struct {
		name       string
		want, lack []string
	}{
		{name: "active", want: []string{`Reserved 80 GB</span> <span class="label">Peak 9.6 GB</span> A 20 GB slice would fit.`, use, "last activity 2 h ago"},
			lack: []string{"Idle for", "Usage unknown", "No GPU use seen"}},
		{name: "fresh", want: []string{`Reserved 20 GB</span> No GPU use yet.`}, lack: []string{"would fit", "Idle for", "last activity"}},
		{name: "held", want: []string{`Reserved 20 GB</span> <span class="label">Peak 12 GB</span> No GPU use yet.`}, lack: []string{"would fit", "last activity"}},
		{name: "idle", want: []string{`<span class="timeline-detail">Idle for 6 h</span>`, "last activity 6 h ago", banner(-6 * time.Hour)}},
		{name: "scheduled", want: []string{`<span class="timeline-detail">Idle for 25 h</span>`,
			// An amber warning, not a red alert (decision 37).
			`<div class="alert alert-warning" role="status">` + banner(-25*time.Hour) + `</div>`}},
		{name: "unknown", want: []string{`<span class="timeline-detail">Usage unknown since ` + when(-95*time.Minute) + `</span>`, use},
			lack: []string{"Idle for", "No GPU use seen"}},
		{name: "pending", want: []string{"Lifetime approval pending", `<span class="timeline-detail">Idle for 25 h</span>`, banner(-25 * time.Hour)}},
		{name: "lifetime", want: []string{`<span class="timeline-detail">Idle for 8 h</span>`, banner(-8 * time.Hour)}},
		{name: "whole", want: []string{`Reserved 2 whole cards</span> <span class="label">Peak 133 GB across the cards</span>`, use},
			lack: []string{"would fit"}},
		// Round 5: the reserved size is said on a placed row even before any figures.
		{name: "unmeasured", want: []string{`Reserved 20 GB</span> No GPU use yet.`}, lack: []string{"Peak use", "Idle for", "Usage unknown", "last activity"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			block := assignmentOf(t, body, "team-b", tt.name)
			for _, w := range tt.want {
				if w = timesMarked(w); !strings.Contains(html.UnescapeString(block), w) {
					t.Errorf("lacks %q:\n%s", w, block)
				}
			}
			for _, l := range tt.lack {
				if strings.Contains(html.UnescapeString(block), l) {
					t.Errorf("has %q:\n%s", l, block)
				}
			}
			if strings.Contains(block, "Keep") || strings.Contains(block, "keep") {
				t.Errorf("a keep control (O11):\n%s", block)
			}
		})
	}
	t.Run("banner at the top", func(t *testing.T) {
		t.Parallel()
		top := html.UnescapeString(body[:strings.Index(body, `<section class="card"`)])
		// html/template encodes the slash; browsers decode the fragment.
		for _, w := range []string{"reservations have a GPU with no use seen", `<a href="#team-b%2fscheduled">team-b/scheduled</a>`,
			`<a href="#team-b%2fpending">team-b/pending</a>`} {
			if !strings.Contains(top, w) {
				t.Errorf("the top of the page lacks %q:\n%s", w, top)
			}
		}
	})
}

// TestAssignmentsAPIUsage: the API gives the usage of the reservations of the
// user's own namespaces, none for a reservation without figures, and nothing
// of a namespace the user has no access to.
func TestAssignmentsAPIUsage(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	usageFixture(s)
	s.kube.put(withUsage(reservedAssignment("team-a", "hidden-one", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(5*time.Hour)),
		v1alpha1.GPUReservationUsage{PeakMemory: sliceOf("1Gi")}, metav1.ConditionTrue))
	rec := s.do("GET", "/api/v1/namespaces/team-b/assignments", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	var got NamespaceView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	byName := map[string]AssignmentView{}
	for _, a := range got.Assignments {
		byName[a.Name] = a
	}
	u := byName["scheduled"].Usage
	if u == nil || u.State != "Idle" || u.PeakMemory != "9856Mi" ||
		u.SuggestedSize != "20Gi" || *u.PeakGPUPercent != 35 || *u.AverageGPUPercent != 6 || u.IdleSince == nil {
		t.Errorf("scheduled usage %+v", u)
	}
	if u := byName["unknown"].Usage; u == nil || u.State != "Unknown" || u.UnknownSince == nil {
		t.Errorf("unknown usage %+v", u)
	}
	if u := byName["unmeasured"].Usage; u != nil {
		t.Errorf("a reservation without figures has usage %+v", u)
	}
	if strings.Contains(rec.Body.String(), "Idle for") || strings.Contains(rec.Body.String(), "would fit") ||
		strings.Contains(rec.Body.String(), "releaseAt") {
		t.Error("the API carries the page's sentences or a release date")
	}
	rec = s.do("GET", "/api/v1/namespaces/team-a/assignments", "alice")
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "usage") || strings.Contains(rec.Body.String(), "hidden-one") {
		t.Errorf("another namespace: %d %s", rec.Code, rec.Body.String())
	}
}

// adminRowIDs are the anchors of the Admin table's rows, in order.
func adminRowIDs(body string) []string {
	var ids []string
	for _, m := range regexp.MustCompile(`<tr id="(team-[a-z]/[a-z0-9-]+)">`).FindAllStringSubmatch(body, -1) {
		ids = append(ids, m[1])
	}
	return ids
}

// adminRow is the row of ns/name in the Admin table with its detail panel,
// their text.
func adminRow(t *testing.T, body, anchor string) string {
	t.Helper()
	a := regexp.QuoteMeta(anchor)
	row := regexp.MustCompile(`(?s)<tr id="` + a + `">.*?</tr>\s*<tr class="detail" id="detail-` + a + `">.*?</tr>`).FindString(body)
	if row == "" {
		t.Fatalf("no row %s", anchor)
	}
	return textOf(row)
}

// TestAdminUsageColumns (design §4, decision 33): the Admin table's Usage
// cell shows the state and the peak over the reserved size; the row's panel
// the GPU use, the last activity and the suggested size, from the status
// only.
func TestAdminUsageColumns(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	usageFixture(s)
	rec := s.do("GET", "/admin", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin: %d", rec.Code)
	}
	body := rec.Body.String()
	now := s.clk.Now()
	short := func(t time.Time) string { return t.UTC().Format("2 Jan 15:04 UTC") }
	for name, want := range map[string]string{
		"active": "Active 9.6 GB / 80 GB", "idle": "Idle since " + short(now.Add(-6*time.Hour)) + " 9.6 GB / 20 GB",
		"scheduled": "Idle since " + short(now.Add(-25*time.Hour)) + " 9.6 GB / 20 GB", "unknown": "Unknown since " + short(now.Add(-95*time.Minute)) + " 9.6 GB / 20 GB",
		"fresh": "Active", "unmeasured": "Not measured",
	} {
		c := regexp.MustCompile(`(?s)<td class="usage-cell">.*?</td>`).FindString(adminMainRow(t, body, "team-b/"+name))
		if got := textOf(c); got != want {
			t.Errorf("%s: usage cell %q, want %q", name, got, want)
		}
	}
	tests := []struct {
		name string
		want []string
	}{
		{name: "active", want: []string{"9.6 GB / 80 GB", "6 % / 35 %", "2 h ago", "Active", "A 20 GB slice"}},
		{name: "fresh", want: []string{"never", "Active", "No hint before any activity"}},
		{name: "held", want: []string{"12 GB / 20 GB", "0 % / 0 %", "never", "No hint before any activity"}},
		{name: "idle", want: []string{"Idle for 6 h", "6 h ago", "A 20 GB slice"}},
		{name: "scheduled", want: []string{"Idle since " + short(now.Add(-25*time.Hour)), "Idle for 25 h"}},
		{name: "unknown", want: []string{"Unknown since " + short(now.Add(-95*time.Minute))}},
		{name: "pending", want: []string{"Idle for 25 h"}},
		{name: "lifetime", want: []string{"Idle for 8 h"}},
		{name: "whole", want: []string{"133 GB / 2 whole cards", "Whole cards: not resized"}},
		{name: "unmeasured", want: []string{"Not measured"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			row := adminRow(t, body, "team-b/"+tt.name)
			for _, w := range tt.want {
				if !strings.Contains(row, w) {
					t.Errorf("lacks %q: %s", w, row)
				}
			}
		})
	}
}

// TestAdminUsageSort: each new column sorts the table, before the 200-row
// cap; a second click reverses it; rows without figures stay last; the links
// keep the filters; an unknown sort is ignored and said so.
func TestAdminUsageSort(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	usageFixture(s)
	tests := []struct {
		name, query string
		want        []string
	}{
		{name: "default by name", query: "", want: []string{"active", "fresh", "held", "idle", "lifetime", "pending", "scheduled", "unknown", "unmeasured", "whole"}},
		// Idle longest first: 25 h, lifetime (8 h), idle (6 h).
		{name: "state", query: "?sort=state", want: []string{"active", "fresh", "held", "whole", "pending", "scheduled", "lifetime", "idle", "unknown", "unmeasured"}},
		{name: "state reversed", query: "?sort=-state", want: []string{"unknown", "idle", "lifetime", "pending", "scheduled", "active", "fresh", "held", "whole", "unmeasured"}},
		// held shows its peak (M1), so it sorts by it.
		{name: "peak of reserved", query: "?sort=peak", want: []string{"active", "idle", "lifetime", "pending", "scheduled", "unknown", "held", "fresh", "unmeasured", "whole"}},
		{name: "last activity", query: "?sort=activity", want: []string{"idle", "lifetime", "pending", "scheduled", "active", "unknown", "whole", "fresh", "held", "unmeasured"}},
		{name: "suggested", query: "?sort=suggested", want: []string{"active", "idle", "lifetime", "pending", "scheduled", "unknown", "fresh", "held", "unmeasured", "whole"}},
		{name: "use", query: "?sort=use", want: []string{"held", "active", "idle", "lifetime", "pending", "scheduled", "unknown", "whole", "fresh", "unmeasured"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := adminRowIDs(s.do("GET", "/admin"+tt.query, "root").Body.String())
			want := make([]string, len(tt.want))
			for i, n := range tt.want {
				want[i] = "team-b/" + n
			}
			if strings.Join(got, " ") != strings.Join(want, " ") {
				t.Errorf("order\n got %v\nwant %v", got, want)
			}
		})
	}
	t.Run("links keep the filters and reverse", func(t *testing.T) {
		t.Parallel()
		// The Usage header sorts by peak (decision 33); the other sorts stay
		// reachable by their URL.
		body := s.do("GET", "/admin?namespace=team-b&sort=state", "root").Body.String()
		if !strings.Contains(body, `href="/admin?namespace=team-b&amp;sort=peak"`) || strings.Contains(body, "aria-sort") {
			t.Error("the Usage header loses the filters or marks a sort it does not show")
		}
		body = s.do("GET", "/admin?namespace=team-b&sort=peak", "root").Body.String()
		for _, w := range []string{`href="/admin?namespace=team-b&amp;sort=-peak"`, `aria-sort="ascending"`} {
			if !strings.Contains(body, w) {
				t.Errorf("lacks %s", w)
			}
		}
		body = s.do("GET", "/admin?namespace=team-b&sort=-peak", "root").Body.String()
		if !strings.Contains(body, `href="/admin?namespace=team-b&amp;sort=peak"`) || !strings.Contains(body, `aria-sort="descending"`) {
			t.Error("the reversed sort does not say so or does not reverse again")
		}
	})
	t.Run("unknown sort", func(t *testing.T) {
		t.Parallel()
		body := s.do("GET", "/admin?sort=bogus", "root").Body.String()
		ids := adminRowIDs(body)
		if !strings.Contains(body, "The sort is not a column; it is ignored.") || len(ids) == 0 || ids[0] != "team-b/active" {
			t.Errorf("an unknown sort: %v", ids)
		}
	})
}

// TestAdminUsageSortBeforeCap: with more rows than the cap, the sort picks
// the rows shown; the cap warning names the order, and the Filter form keeps
// the sort.
func TestAdminUsageSortBeforeCap(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	for i := range adminTableCap + 5 {
		s.kube.put(reservedAssignment("team-b", fmt.Sprintf("a-%03d", i), now.Add(-time.Hour), now.Add(time.Hour)))
	}
	// Last by name, first by State: shown only when the sort runs first.
	s.kube.put(withUsage(reservedAssignment("team-b", "zz-active", now.Add(-time.Hour), now.Add(time.Hour)),
		v1alpha1.GPUReservationUsage{LastActivity: at(s, -time.Minute)}, metav1.ConditionFalse))

	byName := s.do("GET", "/admin", "root").Body.String()
	if ids := adminRowIDs(byName); len(ids) != adminTableCap || slices.Contains(ids, "team-b/zz-active") {
		t.Errorf("by name: %d rows, zz-active shown %v", len(ids), slices.Contains(ids, "team-b/zz-active"))
	}
	if !strings.Contains(byName, fmt.Sprintf("First %d reservations / namespace and name. Use filters to narrow the list.", adminTableCap)) {
		t.Error("the cap warning does not name the order by name")
	}
	sorted := s.do("GET", "/admin?sort=state", "root").Body.String()
	if ids := adminRowIDs(sorted); len(ids) != adminTableCap || ids[0] != "team-b/zz-active" {
		t.Errorf("by state: %d rows, first %v", len(ids), ids[:min(len(ids), 1)])
	}
	for _, w := range []string{fmt.Sprintf("First %d reservations / State. Use filters to narrow the list.", adminTableCap),
		`<input type="hidden" name="sort" value="state">`} {
		if !strings.Contains(sorted, w) {
			t.Errorf("sorted page lacks %s", w)
		}
	}
}

// TestNamespacesUsageEdges: an ended row (expired, or being released) gets
// no warning of an unused GPU; Unknown without a date; zero
// times in the status show no date (L6).
func TestNamespacesUsageEdges(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	scheduled := v1alpha1.GPUReservationUsage{IdleSince: at(s, -25*time.Hour), ReleaseAt: at(s, time.Hour), LastActivity: at(s, -25*time.Hour)}
	expired := reservedAssignment("team-b", "expired", now.Add(-2*time.Hour), now.Add(-time.Hour))
	expired.Status.Phase = v1alpha1.PhaseExpired
	s.kube.put(withUsage(expired, scheduled, metav1.ConditionTrue))
	deleting := reservedAssignment("team-b", "deleting", now.Add(-2*time.Hour), now.Add(time.Hour))
	deleting.DeletionTimestamp = &metav1.Time{Time: now}
	s.kube.put(withUsage(deleting, scheduled, metav1.ConditionTrue))
	// Figures stopped (decision 42: the chip shows once figures existed).
	s.kube.put(withUsage(reservedAssignment("team-b", "nodate", now.Add(-time.Hour), now.Add(time.Hour)),
		v1alpha1.GPUReservationUsage{LastActivity: at(s, -30*time.Minute)}, metav1.ConditionUnknown))
	zero := &metav1.Time{}
	s.kube.put(withUsage(reservedAssignment("team-b", "zero", now.Add(-time.Hour), now.Add(time.Hour)),
		v1alpha1.GPUReservationUsage{IdleSince: zero, ReleaseAt: zero, LastActivity: zero, UnknownSince: zero}, metav1.ConditionTrue))
	body := namespacesBody(t, s)
	for _, name := range []string{"expired", "deleting"} {
		if block := assignmentOf(t, body, "team-b", name); strings.Contains(block, "No GPU use seen") {
			t.Errorf("an ended row is warned:\n%s", block)
		}
	}
	if block := assignmentOf(t, body, "team-b", "nodate"); !strings.Contains(block, `<span class="timeline-detail">Usage unknown</span>`) {
		t.Errorf("unknown without a date:\n%s", block)
	}
	block := assignmentOf(t, body, "team-b", "zero")
	if !strings.Contains(block, `<span class="timeline-detail">Idle</span>`) || strings.Contains(block, "0001") ||
		strings.Contains(block, "106751") || strings.Contains(block, "last activity") {
		t.Errorf("zero times:\n%s", block)
	}
}

// TestSettingsIdleLines (design §3.4, §4; decision 19): the idle settings
// are read-only lines, each with the command that changes it; the activity
// source is judged from what the controller published on the reservations.
func TestSettingsIdleLines(t *testing.T) {
	t.Parallel()
	patch := func(json string) string {
		return `oc patch opengpuaas cluster --type merge -p '{"spec":{"idle":` + json + `}}'`
	}
	tests := []struct {
		name   string
		params map[string]string
		setup  func(s testServer)
		want   []string
		lack   []string
	}{
		{name: "defaults, no reservation", want: []string{"Idle after 4h without GPU activity", patch(`{"threshold":"4h"}`),
			"Automatic release of unused GPUs: Off, whatever the settings say", "Automatic idle release is off.", patch(`{"release":"Off"}`),
			"Activity source: Not known yet: no reservation holds a GPU"}, lack: []string{"is warned a lead before its release", `"releaseDelay"`}},
		{name: "release On stored", params: map[string]string{usage.ParamIdleThreshold: "1m", usage.ParamIdleRelease: "On", usage.ParamIdleReleaseDelay: "4m"},
			want: []string{"Idle after 1m without GPU activity", "Automatic release of unused GPUs: Off, whatever the settings say", "Automatic idle release is off.", patch(`{"release":"Off"}`)},
			lack: []string{"is warned a lead before its release", `"release":"On"`}},
		{name: "no source", setup: func(s testServer) {
			s.kube.put(reservedAssignment("team-b", "plain", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
		}, want: []string{"Activity source: None: nothing is measured, so nothing is flagged"}},
		{name: "source available", setup: func(s testServer) { usageFixture(s) },
			want: []string{"Activity source: Configured on the controller: available"}},
		{name: "source unavailable", setup: func(s testServer) {
			for _, name := range []string{"a", "b"} {
				ga := reservedAssignment("team-b", name, s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour))
				since := map[string]time.Duration{"a": -time.Hour, "b": -2 * time.Hour}[name]
				s.kube.put(withUsage(ga, v1alpha1.GPUReservationUsage{UnknownSince: at(s, since)}, metav1.ConditionUnknown))
			}
		}, want: []string{"Activity source: Configured on the controller; no device has had a reading since " + newFakeClock().Now().Add(-2*time.Hour).Format(timeFormat) + " (the oldest reservation without one)"}},
		{name: "invalid value", params: map[string]string{usage.ParamIdleThreshold: "1s"},
			want: []string{"idleThreshold is \"1s\"", "the controller keeps its last valid value"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newAdminServer(t)
			for k, v := range tt.params {
				s.kube.params.Data[k] = v
			}
			if tt.setup != nil {
				tt.setup(s)
			}
			rec := s.do("GET", "/admin/settings", "root")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET: %d", rec.Code)
			}
			idle := section(t, rec.Body.String(), "idle")
			if !strings.Contains(idle, "Unknown usage triggers neither idle flags nor idle releases.") {
				t.Error("missing the effect of unknown usage on idle policy")
			}
			for _, w := range tt.want {
				if w = timesMarked(w); !strings.Contains(idle, w) {
					t.Errorf("lacks %q:\n%s", w, idle)
				}
			}
			for _, l := range tt.lack {
				if strings.Contains(idle, l) {
					t.Errorf("has %q:\n%s", l, idle)
				}
			}
			if strings.Contains(idle, "<form") || strings.Contains(idle, "<input") {
				t.Errorf("the idle settings are not read-only:\n%s", idle)
			}
		})
	}
}

// TestSpanText: the spans the usage lines and the charts say, seconds under
// a minute (a history's step can be 30 s).
func TestSpanText(t *testing.T) {
	t.Parallel()
	for d, want := range map[time.Duration]string{
		30 * time.Second: "30 s", 5 * time.Minute: "5 min", time.Hour: "1 h", 6 * time.Minute: "6 min", 3 * day: "3 d",
	} {
		if got := spanText(d); got != want {
			t.Errorf("spanText(%s) = %q, want %q", d, got, want)
		}
	}
}
