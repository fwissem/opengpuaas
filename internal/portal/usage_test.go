package portal

import (
	"encoding/json"
	"html"
	"net/http"
	"regexp"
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

// at is a status time d from now.
func at(s testServer, d time.Duration) *metav1.Time {
	return ptr.To(metav1.NewTime(s.clk.Now().Add(d)))
}

// usageFixture puts in team-b one reservation per state of the usage
// figures, and returns the release dates of the two with a release scheduled.
func usageFixture(s testServer) (scheduled, awaiting time.Time) {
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

	idle := figures
	idle.LastActivity, idle.IdleSince = at(s, -6*time.Hour), at(s, -6*time.Hour)
	s.kube.put(withUsage(timed("idle"), idle, metav1.ConditionTrue))

	sched := idle
	sched.IdleSince, sched.ReleaseAt = at(s, -25*time.Hour), at(s, 23*time.Hour)
	s.kube.put(withUsage(timed("scheduled"), sched, metav1.ConditionTrue))

	unknown := figures
	unknown.UnknownSince = at(s, -95*time.Minute)
	s.kube.put(withUsage(timed("unknown"), unknown, metav1.ConditionUnknown))

	// Decision 28: a Lifetime request awaiting approval is Timed in every
	// respect, idle release included.
	pending := lifetimeRequest(s, "pending", nil, v1alpha1.ReasonAwaitingApproval)
	pendingUsage := sched
	pendingUsage.ReleaseAt = at(s, 22*time.Hour)
	s.kube.put(withUsage(pending, pendingUsage, metav1.ConditionTrue))

	lifetime := lifetimeRequest(s, "lifetime", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}, v1alpha1.ReasonLifetimeActive)
	s.kube.put(withUsage(lifetime, idle, metav1.ConditionTrue))

	whole := timed("whole")
	whole.Spec.Memory, whole.Spec.Cards = nil, ptr.To[int32](2)
	wholeUsage := figures
	wholeUsage.PeakMemory = sliceOf("133Gi")
	s.kube.put(withUsage(whole, wholeUsage, metav1.ConditionFalse))

	s.kube.put(timed("unmeasured"))
	return sched.ReleaseAt.UTC(), pendingUsage.ReleaseAt.UTC()
}

// TestNamespacesUsage (design §4): each row shows the controller's figures,
// the hint when there is one, the idle or unknown label and, when a release
// is scheduled, the warning; no keep button anywhere.
func TestNamespacesUsage(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	scheduled, awaiting := usageFixture(s)
	now := s.clk.Now()
	when := func(d time.Duration) string { return now.Add(d).UTC().Format(timeFormat) }
	banner := func(idleSince time.Duration, releaseAt time.Time, in string) string {
		return "No GPU activity since " + when(idleSince) + ". This reservation will be released at " + releaseAt.Format(timeFormat) +
			" (in " + in + ") unless its GPU is used. You can reserve again afterwards."
	}
	body := namespacesBody(t, s)
	never := "Lifetime reservations are never released for inactivity"
	tests := []struct {
		name       string
		want, lack []string
	}{
		{name: "active", want: []string{"Reserved 80 GB, peak 9.6 GB: a 20 GB slice would fit", "GPU use: peak 35 %, average 6 %", "last activity 2 h ago"},
			lack: []string{"Idle for", "Usage unknown", "will be released"}},
		{name: "fresh", want: []string{"Reserved 20 GB, no GPU activity yet"}, lack: []string{"would fit", "Idle for", "last activity"}},
		{name: "idle", want: []string{`<span class="label label-yellow">Idle for 6 h</span>`, "last activity 6 h ago"},
			lack: []string{"will be released", never}},
		{name: "scheduled", want: []string{`<span class="label label-yellow">Idle for 25 h</span>`,
			`<div class="alert alert-danger" role="alert">` + banner(-25*time.Hour, scheduled, "23 h") + `</div>`}, lack: []string{never}},
		{name: "unknown", want: []string{`<span class="label">Usage unknown since ` + when(-95*time.Minute) + `</span>`, "GPU use: peak 35 %, average 6 %"},
			lack: []string{"Idle for"}},
		{name: "pending", want: []string{"Lifetime requested", `<span class="label label-yellow">Idle for 25 h</span>`, banner(-25*time.Hour, awaiting, "22 h")},
			lack: []string{never}},
		{name: "lifetime", want: []string{`<span class="label label-yellow">Idle for 6 h</span>`, never}, lack: []string{"will be released"}},
		{name: "whole", want: []string{"Reserved 2 whole cards, peak 133 GB across the cards", "GPU use: peak 35 %, average 6 %"},
			lack: []string{"would fit"}},
		{name: "unmeasured", lack: []string{"GPU use", "Reserved 20 GB", "Idle for", "Usage unknown", "last activity"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			block := assignmentOf(t, body, "team-b", tt.name)
			for _, w := range tt.want {
				if !strings.Contains(html.UnescapeString(block), w) {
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
		for _, w := range []string{banner(-25*time.Hour, scheduled, "23 h"), banner(-25*time.Hour, awaiting, "22 h"),
			// html/template encodes the slash; browsers decode the fragment.
			`href="#team-b%2fscheduled"`, `href="#team-b%2fpending"`} {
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
	scheduled, _ := usageFixture(s)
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
	if u == nil || u.State != "Idle" || u.ReleaseAt == nil || !u.ReleaseAt.Equal(scheduled) || u.PeakMemory != "9856Mi" ||
		u.SuggestedSize != "20Gi" || *u.PeakGPUPercent != 35 || *u.AverageGPUPercent != 6 || u.IdleSince == nil {
		t.Errorf("scheduled usage %+v", u)
	}
	if u := byName["unknown"].Usage; u == nil || u.State != "Unknown" || u.UnknownSince == nil {
		t.Errorf("unknown usage %+v", u)
	}
	if u := byName["unmeasured"].Usage; u != nil {
		t.Errorf("a reservation without figures has usage %+v", u)
	}
	if strings.Contains(rec.Body.String(), "Idle for") || strings.Contains(rec.Body.String(), "would fit") {
		t.Error("the API carries the page's sentences")
	}
	rec = s.do("GET", "/api/v1/namespaces/team-a/assignments", "alice")
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "usage") || strings.Contains(rec.Body.String(), "hidden-one") {
		t.Errorf("another namespace: %d %s", rec.Code, rec.Body.String())
	}
}

// adminRowIDs are the anchors of the Admin table's rows, in order.
func adminRowIDs(body string) []string {
	var ids []string
	for _, m := range regexp.MustCompile(`<tr id="(team-[a-z]/[a-z-]+)">`).FindAllStringSubmatch(body, -1) {
		ids = append(ids, m[1])
	}
	return ids
}

// adminRow is the row of ns/name in the Admin table, its text.
func adminRow(t *testing.T, body, anchor string) string {
	t.Helper()
	row := regexp.MustCompile(`(?s)<tr id="` + regexp.QuoteMeta(anchor) + `">.*?</tr>`).FindString(body)
	if row == "" {
		t.Fatalf("no row %s", anchor)
	}
	return textOf(row)
}

// TestAdminUsageColumns (design §4): the Admin table shows Peak / reserved,
// GPU use, Last activity, State and Suggested size, from the status only.
func TestAdminUsageColumns(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	scheduled, _ := usageFixture(s)
	rec := s.do("GET", "/admin", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin: %d", rec.Code)
	}
	body := rec.Body.String()
	for _, col := range []string{"Peak / reserved", "GPU use (avg / peak)", "Last activity", "State", "Suggested size"} {
		if !strings.Contains(body, ">"+col+"</a>") {
			t.Errorf("no sortable column %q", col)
		}
	}
	now := s.clk.Now()
	tests := []struct {
		name string
		want []string
	}{
		{name: "active", want: []string{"9.6 GB / 80 GB", "6 % / 35 %", "2 h ago", "Active", "A 20 GB slice"}},
		{name: "fresh", want: []string{"never", "Active", "No hint before any activity"}},
		{name: "idle", want: []string{"Idle for 6 h", "6 h ago", "A 20 GB slice"}},
		{name: "scheduled", want: []string{"Release at " + scheduled.Format(timeFormat), "Idle for 25 h, in 23 h"}},
		{name: "unknown", want: []string{"Unknown since " + now.Add(-95*time.Minute).UTC().Format(timeFormat)}},
		{name: "pending", want: []string{"Release at "}},
		{name: "lifetime", want: []string{"Idle for 6 h", "Never released"}},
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
		{name: "default by name", query: "", want: []string{"active", "fresh", "idle", "lifetime", "pending", "scheduled", "unknown", "unmeasured", "whole"}},
		{name: "state", query: "?sort=state", want: []string{"active", "fresh", "whole", "idle", "lifetime", "pending", "scheduled", "unknown", "unmeasured"}},
		{name: "state reversed", query: "?sort=-state", want: []string{"unknown", "scheduled", "pending", "idle", "lifetime", "active", "fresh", "whole", "unmeasured"}},
		{name: "peak of reserved", query: "?sort=peak", want: []string{"active", "idle", "lifetime", "pending", "scheduled", "unknown", "fresh", "unmeasured", "whole"}},
		{name: "last activity", query: "?sort=activity", want: []string{"idle", "lifetime", "pending", "scheduled", "active", "unknown", "whole", "fresh", "unmeasured"}},
		{name: "suggested", query: "?sort=suggested", want: []string{"active", "idle", "lifetime", "pending", "scheduled", "unknown", "fresh", "unmeasured", "whole"}},
		{name: "use", query: "?sort=use", want: []string{"active", "idle", "lifetime", "pending", "scheduled", "unknown", "whole", "fresh", "unmeasured"}},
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
		body := s.do("GET", "/admin?namespace=team-b&sort=state", "root").Body.String()
		for _, w := range []string{`href="/admin?namespace=team-b&amp;sort=peak"`, `href="/admin?namespace=team-b&amp;sort=-state"`, `aria-sort="ascending"`} {
			if !strings.Contains(body, w) {
				t.Errorf("lacks %s", w)
			}
		}
	})
	t.Run("unknown sort", func(t *testing.T) {
		t.Parallel()
		body := s.do("GET", "/admin?sort=bogus", "root").Body.String()
		if !strings.Contains(body, "The sort is not a column; it is ignored.") || adminRowIDs(body)[0] != "team-b/active" {
			t.Errorf("an unknown sort: %v", adminRowIDs(body))
		}
	})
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
			"Automatic release of idle Timed reservations: On, after 48h, warning 24h before", patch(`{"release":"Off","releaseDelay":"48h"}`),
			"Activity source: Not known yet: no reservation holds a GPU"}},
		{name: "release off", params: map[string]string{usage.ParamIdleThreshold: "1m", usage.ParamIdleRelease: "Off", usage.ParamIdleReleaseDelay: "4m"},
			want: []string{"Idle after 1m without GPU activity", "Automatic release of idle Timed reservations: Off", patch(`{"release":"On","releaseDelay":"4m"}`)},
			lack: []string{"warning"}},
		{name: "delay below the threshold", params: map[string]string{usage.ParamIdleThreshold: "6h", usage.ParamIdleReleaseDelay: "2h"},
			want: []string{"On, after 6h, warning 3h before"}},
		{name: "no source", setup: func(s testServer) {
			s.kube.put(reservedAssignment("team-b", "plain", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
		}, want: []string{"Activity source: None: nothing is measured, so nothing is flagged or released"}},
		{name: "source available", setup: func(s testServer) { usageFixture(s) },
			want: []string{"Activity source: Configured on the controller: available"}},
		{name: "source unavailable", setup: func(s testServer) {
			for _, name := range []string{"a", "b"} {
				ga := reservedAssignment("team-b", name, s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour))
				since := map[string]time.Duration{"a": -time.Hour, "b": -2 * time.Hour}[name]
				s.kube.put(withUsage(ga, v1alpha1.GPUReservationUsage{UnknownSince: at(s, since)}, metav1.ConditionUnknown))
			}
		}, want: []string{"Activity source: Configured on the controller: unavailable since " + newFakeClock().Now().Add(-2*time.Hour).Format(timeFormat)}},
		{name: "invalid value", params: map[string]string{usage.ParamIdleReleaseDelay: "1s"},
			want: []string{"idleReleaseDelay is \"1s\"", "the controller keeps its last valid value"}},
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
			for _, w := range tt.want {
				if !strings.Contains(idle, w) {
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
