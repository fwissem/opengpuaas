package portal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// waitingLifetimeRequest puts a Lifetime request of 20Gi on pool-a by alice in ns,
// waiting for an administrator, in the API.
func waitingLifetimeRequest(s testServer, ns, name string) *v1alpha1.GPUReservation {
	now := s.clk.Now()
	ga := reservedAssignment(ns, name, now.Add(-time.Hour), now.Add(23*time.Hour))
	ga.Status.Consumers = nil
	ga.Status.Team = ns
	ga.Spec.Kind = v1alpha1.KindLifetime
	ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionLifetime,
		Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonAwaitingApproval})
	s.kube.put(ga)
	return s.kube.get(ns, name)
}

// setLifetimeLimit sets the lifetime limit of pool-a in the inventory's
// catalog; "" removes it.
func setLifetimeLimit(s testServer, limit string) {
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	s.invr.gpuPools[0].Spec.LifetimeLimit = nil
	if limit != "" {
		q := resource.MustParse(limit)
		s.invr.gpuPools[0].Spec.LifetimeLimit = &q
	}
}

// activeLifetime adds an active Lifetime of memory on pool-a held by ns to the
// inventory's snapshot.
func activeLifetime(s testServer, ns, name, memory string) {
	s.teamHolds(ns, name, "pool-a", memory)
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	a := &s.invr.assignments[len(s.invr.assignments)-1]
	a.Spec.Kind = v1alpha1.KindLifetime
	a.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "someone"}
	a.Status.Conditions = append(a.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionLifetime,
		Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonLifetimeActive})
}

// decisionForm is the hidden fields of a decision on ga, and kv.
func decisionForm(ga *v1alpha1.GPUReservation, kv ...string) url.Values {
	v := url.Values{fieldUID: {string(ga.UID)}, formVersion: {ga.ResourceVersion}}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return v
}

func approvalRoutes(ns, name string) []string {
	return []string{
		"/admin/approvals/" + ns + "/" + name + "/approve",
		"/admin/approvals/" + ns + "/" + name + "/refuse",
		"/admin/assignments/" + ns + "/" + name + "/lifetime",
	}
}

func TestAdminApprovalsPageListsTheWaitingRequests(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.kube.namespaces["team-b"].Labels[teams.DefaultLevelKey] = "gold"
	setLifetimeLimit(s, "40Gi")
	req := waitingLifetimeRequest(s, "team-b", "wanted")
	idleAssignment(s, "team-b", "timed")
	decided := waitingLifetimeRequest(s, "team-b", "decided")
	decided.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "root", Reason: "no"}
	s.kube.put(decided)
	rec := s.do("GET", "/admin/approvals", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/approvals: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	text := textOf(mainContent(body))
	for _, want := range []string{"wanted", "Waiting for approval", "team-b", "gold", "alice", "40 GB left of 40 GB",
		"The end date stays until approval and space within the team’s Lifetime limit.",
		"Approval removes the end date once the reservation fits the team’s Lifetime limit. It still counts toward the team quota. Refusal keeps the end date. The requester sees your reason. Decisions are final. Undoing a decision requires deleting the reservation.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the queue lacks %q:\n%s", want, text)
		}
	}
	for _, want := range []string{`<span class="nowrap">team-b/wanted</span>`, "ends " + string(localTime(req.Status.ExpiresAt.Time)),
		"on " + string(localTime(req.CreationTimestamp.Time))} {
		if !strings.Contains(body, want) {
			t.Errorf("the queue lacks %q:\n%s", want, body)
		}
	}
	for _, not := range []string{"timed", "decided"} {
		if strings.Contains(body, `id="req-team-b-`+not+`"`) || formAction(body, "/admin/approvals/team-b/"+not+"/approve") {
			t.Errorf("the queue lists %s, which waits for no decision", not)
		}
	}
	f := formTo(t, body, "/admin/approvals/team-b/wanted/approve")
	if f.Fields.Get(fieldUID) != string(req.UID) || f.Fields.Get(formVersion) != req.ResourceVersion || f.Fields.Get(auth.CSRFFieldName) == "" {
		t.Errorf("the approve form sends %v", f.Fields)
	}
	if strings.Contains(f.HTML, "disabled") {
		t.Errorf("a request that fits cannot be approved: %s", f.HTML)
	}
	refuse := formTo(t, body, "/admin/approvals/team-b/wanted/refuse")
	if !strings.Contains(refuse.HTML, `name="reason"`) || !strings.Contains(refuse.HTML, "required") || !strings.Contains(refuse.HTML, `maxlength="200"`) {
		t.Errorf("the refuse form has no required reason of at most 200 characters: %s", refuse.HTML)
	}
	// Approvals is no menu entry (Home and the bell lead to it): the bell carries the count.
	if !strings.Contains(body, `<a class="bell" id="approvals-bell" href="/admin/approvals"><span class="nav-icon nav-icon-bell" aria-hidden="true"></span><span class="pf-v6-c-badge pf-m-unread">1</span>`) {
		t.Errorf("no bell with a count of 1:\n%s", body)
	}
}

// Decision 41: a request blocked by a lifetime limit of 0 offers the fix in
// one step. "Set a lifetime limit" opens the team's form on the pool with the
// request's size proposed and the save coming back to Approvals; a team with
// no GPUTeam gets the pool's form, whose limit applies to every team. A
// request that fits offers nothing.
func TestAdminApprovalsOffersToSetALifetimeLimit(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	setLifetimeLimit(s, "")
	waitingLifetimeRequest(s, "team-b", "wanted")
	s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-b", "team-b")}
	body := s.do(http.MethodGet, "/admin/approvals", "root").Body.String()
	f := formTo(t, body, "/admin/approvals/team-b/wanted/approve")
	const teamLink = `<a class="btn btn-secondary" href="/admin/teams/team-b?pool=pool-a&amp;lifetime=20&amp;back=approvals#lifetimeLimit-pool-a">Set a lifetime limit</a>`
	if !strings.Contains(f.HTML, "disabled") || !strings.Contains(f.HTML, teamLink) {
		t.Errorf("the approve form of a request blocked by limit 0 lacks the disabled button or the action:\n%s", f.HTML)
	}
	// The instruction once (decision 42): the Lifetime limit cell keeps the chip alone.
	if !strings.Contains(body, `<td><span class="label label-orange">limit 0</span></td>`) {
		t.Errorf("the Lifetime limit cell repeats the instruction:\n%s", textOf(mainContent(body)))
	}
	s.kube.gpuTeams = nil
	body = s.do(http.MethodGet, "/admin/approvals", "root").Body.String()
	const poolLink = `<a class="btn btn-secondary" href="/admin/pools?pool=pool-a&amp;lifetime=20&amp;back=approvals#lifetimeLimit-pool-a">Set a lifetime limit</a>`
	if f := formTo(t, body, "/admin/approvals/team-b/wanted/approve"); !strings.Contains(f.HTML, poolLink) {
		t.Errorf("without a GPUTeam the action does not open the pool's form:\n%s", f.HTML)
	}
	setLifetimeLimit(s, "40Gi")
	s.clk.Advance(InventoryCacheTTL) // the limits come from the cached inventory
	if body := s.do(http.MethodGet, "/admin/approvals", "root").Body.String(); strings.Contains(body, "Set a lifetime limit") {
		t.Error("a request that fits offers the action")
	}
}

// The forms the action opens (decision 41): the lifetime-limit field of the
// named pool proposes the size and a hidden field brings the save back to
// Approvals; the prefill is taken whole or not at all, only for a listed pool,
// a size the pool offers and the fixed return target; the save with it
// answers with Approvals, any other return value with the page as always.
func TestLifetimeLimitFormPrefilledFromApprovals(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-b", "team-b")}
	const query = "pool=pool-a&lifetime=20&back=approvals"
	body := s.do(http.MethodGet, "/admin/teams/team-b?"+query, "root").Body.String()
	f := formTo(t, body, "/admin/teams/team-b/pools/pool-a")
	if f.Fields.Get(formLifetimeLimit) != "20" || f.Fields.Get("back") != "approvals" || !strings.Contains(f.HTML, " autofocus") || !strings.Contains(f.HTML, "back to Approvals") {
		t.Errorf("the team form is not prefilled for Approvals: %v\n%s", f.Fields, f.HTML)
	}
	if other := formTo(t, body, "/admin/teams/team-b/pools/pool-b"); other.Fields.Get(formLifetimeLimit) != "" || other.Fields.Get("back") != "" {
		t.Errorf("another pool's form is prefilled: %v", other.Fields)
	}
	// A lifetime limit is a quota, not a request size (security delta review
	// of round 7): any whole-GB value is proposed, so the "short" link's
	// total (limit + needed - left) prefills the form too.
	short := formTo(t, s.do(http.MethodGet, "/admin/pools?pool=pool-a&lifetime=40&back=approvals", "root").Body.String(), "/admin/pools/pool-a")
	if short.Fields.Get(formLifetimeLimit) != "40" || short.Fields.Get("back") != "approvals" || !strings.Contains(short.HTML, `name="back"`) {
		t.Errorf("the short link does not prefill the pool form: %v", short.Fields)
	}
	for _, bad := range []string{"pool=pool-a&lifetime=0&back=approvals", "pool=pool-a&lifetime=20Gi&back=approvals",
		"pool=nope&lifetime=20&back=approvals", "pool=pool-a&lifetime=20&back=https://evil.example/", "pool=pool-a&lifetime=20"} {
		body := s.do(http.MethodGet, "/admin/teams/team-b?"+bad, "root").Body.String()
		if f := formTo(t, body, "/admin/teams/team-b/pools/pool-a"); f.Fields.Get(formLifetimeLimit) != "" || f.Fields.Get("back") != "" {
			t.Errorf("%s prefilled the form: %v", bad, f.Fields)
		}
	}
	rec := s.adminPost(t, "/admin/teams/team-b/pools/pool-a", "root", teamSave("3", "access", "on", formLifetimeLimit, "20", "back", "approvals"), true)
	got := s.kube.team("team-b")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != routeAdminApprovals || got == nil || len(got.Spec.Pools) != 1 || gbField(got.Spec.Pools[0].LifetimeLimit) != "20" {
		t.Fatalf("the save from Approvals: %d to %q, team %+v", rec.Code, rec.Header().Get("Location"), got)
	}
	rec = s.adminPost(t, "/admin/teams/team-b/pools/pool-a", "root", teamSave(got.ResourceVersion, "access", "on", formLifetimeLimit, "30", "back", "/admin"), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/teams/team-b" {
		t.Errorf("a save with another return value: %d to %q, want the team's page", rec.Code, rec.Header().Get("Location"))
	}
	// The pool's form, for a team without a GPUTeam.
	body = s.do(http.MethodGet, "/admin/pools?"+query, "root").Body.String()
	pf := formTo(t, body, "/admin/pools/pool-a")
	if pf.Fields.Get(formLifetimeLimit) != "20" || pf.Fields.Get("back") != "approvals" || !strings.Contains(pf.HTML, " autofocus") ||
		!strings.Contains(pf.HTML, "every team") || !strings.Contains(pf.HTML, "back to Approvals") {
		t.Errorf("the pool form is not prefilled for Approvals: %v\n%s", pf.Fields, pf.HTML)
	}
	if other := formTo(t, body, "/admin/pools/pool-b"); other.Fields.Get(formLifetimeLimit) != "" || other.Fields.Get("back") != "" {
		t.Errorf("another pool's form is prefilled: %v", other.Fields)
	}
	rec = s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", formLifetimeLimit, "20", "back", "approvals"), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != routeAdminApprovals || gbField(s.kube.pool("pool-a").Spec.LifetimeLimit) != "20" {
		t.Errorf("the pool save from Approvals: %d to %q, limit %v", rec.Code, rec.Header().Get("Location"), s.kube.pool("pool-a").Spec.LifetimeLimit)
	}
	// A normal user: not found, as on every Admin route.
	for _, path := range []string{"/admin/teams/team-b?" + query, "/admin/pools?" + query} {
		if rec := s.do(http.MethodGet, path, "alice"); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s by a user: %d, want 404", path, rec.Code)
		}
	}
}

func TestAdminApprovalsApproveDisabledWhenItDoesNotFit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, limit string
		active      string
		want        []string
	}{
		// The instruction once, with its action (decision 42): no second pair of links in the Lifetime limit cell.
		{"no limit set", "", "", []string{"The lifetime limit of team team-b on", "is 0", "Set a lifetime limit", "back=approvals#lifetimeLimit-pool-a"}},
		{"limit 0", "0", "", []string{"is 0"}},
		// Round 5: the action proposes the total needed, 30 + 20 - 10 GB.
		{"short", "30Gi", "20Gi", []string{"10 GB left of 30 GB", "20 GB needed", "Set a lifetime limit", "lifetime=40&amp;back=approvals"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newAdminServer(t)
			setLifetimeLimit(s, tc.limit)
			if tc.active != "" {
				activeLifetime(s, "team-b", "running", tc.active)
			}
			waitingLifetimeRequest(s, "team-b", "wanted")
			body := s.do("GET", "/admin/approvals", "root").Body.String()
			f := formTo(t, body, "/admin/approvals/team-b/wanted/approve")
			m := regexp.MustCompile(`<button[^>]*disabled[^>]*aria-describedby="([^"]+)"`).FindStringSubmatch(f.HTML)
			if m == nil {
				t.Fatalf("Approve is not disabled with a reason: %s", f.HTML)
			}
			if !strings.Contains(body, `id="`+m[1]+`"`) {
				t.Errorf("aria-describedby names %s, which the page lacks", m[1])
			}
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Errorf("the page lacks %q", want)
				}
			}
			// Refuse stays available.
			if strings.Contains(formTo(t, body, "/admin/approvals/team-b/wanted/refuse").HTML, "disabled") {
				t.Error("Refuse is disabled")
			}
		})
	}
}

func TestAdminApprovalsQueueIsBounded(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for i := range approvalsCap + 5 {
		waitingLifetimeRequest(s, "team-b", fmt.Sprintf("req-%03d", i))
	}
	body := s.do("GET", "/admin/approvals", "root").Body.String()
	if n := strings.Count(body, `/approve"`); n != approvalsCap {
		t.Errorf("%d rows, want %d", n, approvalsCap)
	}
	if !strings.Contains(body, fmt.Sprintf("Oldest first / %d of %d. Decide on these requests to see more.", approvalsCap, approvalsCap+5)) {
		t.Error("a capped queue is not reported")
	}
}

// TestAdminReservationsWaitingForYou (F9 Q5 answer B): the Lifetime requests
// waiting for a decision head the Reservations page in a strip "Waiting for
// you", above the tiles and whatever the filters, with the forms of Approvals:
// the same routes and fields, so the same handlers and confirmation pages.
func TestAdminReservationsWaitingForYou(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	setLifetimeLimit(s, "40Gi")
	req := waitingLifetimeRequest(s, "team-b", "wanted")
	idleAssignment(s, "team-b", "timed")
	decided := waitingLifetimeRequest(s, "team-b", "decided")
	decided.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "root", Reason: "no"}
	s.kube.put(decided)
	rec := s.do(http.MethodGet, "/admin?namespace=team-a", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	wantInOrder(t, "Reservations", mainContent(body),
		"<h1>Reservations</h1>",
		`<section class="card" id="waiting-for-you">`, "<h2>Waiting for you</h2>", "1 Lifetime request",
		`<tr id="req-team-b-wanted">`, `<dl class="tiles">`, `<form method="get" action="/admin" class="filters">`)
	for _, want := range []string{"40 GB left of 40 GB", "alice"} {
		if !strings.Contains(textOf(mainContent(body)), want) {
			t.Errorf("the strip lacks %q", want)
		}
	}
	f := formTo(t, body, "/admin/approvals/team-b/wanted/approve")
	if f.Fields.Get(fieldUID) != string(req.UID) || f.Fields.Get(formVersion) != req.ResourceVersion || f.Fields.Get(auth.CSRFFieldName) == "" {
		t.Errorf("the strip's approve form sends %v", f.Fields)
	}
	if strings.Contains(f.HTML, "disabled") {
		t.Errorf("a request that fits cannot be approved from the strip: %s", f.HTML)
	}
	refuse := formTo(t, body, "/admin/approvals/team-b/wanted/refuse")
	if !strings.Contains(refuse.HTML, `name="reason"`) || !strings.Contains(refuse.HTML, "required") || refuse.Fields.Get(fieldUID) != string(req.UID) {
		t.Errorf("the strip's refuse form differs from Approvals': %s", refuse.HTML)
	}
	for _, not := range []string{"timed", "decided"} {
		if formAction(body, "/admin/approvals/team-b/"+not+"/approve") {
			t.Errorf("the strip lists %s, which waits for no decision", not)
		}
	}
	// The bell stays (Q5).
	if !strings.Contains(body, `<a class="bell" id="approvals-bell" href="/admin/approvals">`) {
		t.Error("no bell on Reservations")
	}
}

// TestAdminReservationsNoStripWhenNothingWaits: no request waiting, no strip.
func TestAdminReservationsNoStripWhenNothingWaits(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	idleAssignment(s, "team-b", "timed")
	body := s.do(http.MethodGet, "/admin", "root").Body.String()
	if strings.Contains(body, "waiting-for-you") || strings.Contains(body, "Waiting for you") {
		t.Errorf("a strip with nothing waiting:\n%s", mainContent(body))
	}
}

// TestAdminReservationsStripIsShort: the strip lists the oldest
// approvalsStripCap requests and leads to Approvals for the others.
func TestAdminReservationsStripIsShort(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for i := range approvalsStripCap + 2 {
		waitingLifetimeRequest(s, "team-b", fmt.Sprintf("req-%03d", i))
	}
	body := s.do(http.MethodGet, "/admin", "root").Body.String()
	if n := strings.Count(body, `/approve"`); n != approvalsStripCap {
		t.Errorf("%d rows in the strip, want %d", n, approvalsStripCap)
	}
	if formAction(body, fmt.Sprintf("/admin/approvals/team-b/req-%03d/approve", approvalsStripCap)) {
		t.Error("the strip lists a newer request instead of the oldest")
	}
	text := textOf(mainContent(body))
	if want := fmt.Sprintf("%d Lifetime requests", approvalsStripCap+2); !strings.Contains(text, want) {
		t.Errorf("the strip lacks %q", want)
	}
	if !strings.Contains(mainContent(body), `<a href="/admin/approvals">See all requests on Approvals</a>`) {
		t.Error("a capped strip does not lead to Approvals")
	}
}

// TestAdminReservationsStripWhenTeamsAreUnreadable: the strip's rows need
// the teams; unreadable, the strip says so and leads to Approvals, and the
// reservations still show.
func TestAdminReservationsStripWhenTeamsAreUnreadable(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	waitingLifetimeRequest(s, "team-b", "wanted")
	s.failList(&v1alpha1.GPUTeamList{}, errors.New("the API is down"))
	rec := s.do(http.MethodGet, "/admin", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin with the teams unreadable: %d", rec.Code)
	}
	main := mainContent(rec.Body.String())
	wantInOrder(t, "Reservations", main, "<h2>Waiting for you</h2>", "The requests cannot be shown here now.",
		`<a href="/admin/approvals">Open Approvals</a>`, `id="team-b/wanted"`)
	if formAction(rec.Body.String(), "/admin/approvals/team-b/wanted/approve") {
		t.Error("the strip offers a decision it cannot check")
	}
}

func TestAdminApproveWritesTheDecisionAndTheTrailInOneUpdate(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	setLifetimeLimit(s, "40Gi")
	ga := waitingLifetimeRequest(s, "team-b", "wanted")
	rec := s.adminPost(t, "/admin/approvals/team-b/wanted/approve", "root", decisionForm(ga), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != routeAdminApprovals {
		t.Fatalf("approve: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	got := s.kube.get("team-b", "wanted")
	if got.Spec.Approval == nil || got.Spec.Approval.Decision != v1alpha1.DecisionApproved || got.Spec.Approval.By != "root" ||
		got.Spec.Approval.Reason != "" || got.Spec.Kind != v1alpha1.KindLifetime {
		t.Fatalf("spec after the approval: %+v", got.Spec)
	}
	trail := trailOf(got)
	if len(trail) != 1 || trail[0].By != "root" || !strings.Contains(trail[0].What, "Approved Lifetime for team-b/wanted") ||
		trail[0].Generation != got.Generation {
		t.Errorf("trail %+v (generation %d)", trail, got.Generation)
	}
	if len(s.kube.writes) != 1 || s.kube.writes[0] != "update GPUReservation/team-b/wanted" || len(s.kube.patches) != 0 {
		t.Errorf("writes %v patches %v, want one update", s.kube.writes, s.kube.patches)
	}
	if len(s.kube.recorded) != 1 || s.kube.recorded[0].Reason != reasonAdminLifetimeApproved || s.kube.recorded[0].Namespace != "team-b" ||
		s.kube.recorded[0].Type != corev1.EventTypeNormal || !strings.Contains(s.kube.recorded[0].Message, "root") {
		t.Errorf("events %+v", s.kube.recorded)
	}
	if !strings.Contains(s.logs.String(), `"msg":"admin write"`) || !strings.Contains(s.logs.String(), `"resource":"gpureservations"`) {
		t.Error("no admin write line in the log")
	}
	if flash := flashTexts["lifetime-approved"]; flash == "" {
		t.Error("no toast for an approval")
	}
}

// TestAdminRefuseFormSaysItIsFinal (review L3): the Refuse form says the
// decision cannot be undone, as the answer to a second decision does.
func TestAdminRefuseFormSaysItIsFinal(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	waitingLifetimeRequest(s, "team-b", "wanted")
	if page := textOf(mainContent(s.do("GET", "/admin/approvals", "root").Body.String())); !strings.Contains(page, "the refusal is final") {
		t.Errorf("the Refuse form does not say the refusal is final:\n%s", page)
	}
}

func TestAdminRefuseWritesTheReason(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	ga := waitingLifetimeRequest(s, "team-b", "wanted")
	rec := s.adminPost(t, "/admin/approvals/team-b/wanted/refuse", "root", decisionForm(ga, formReason, "  no room this quarter "), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("refuse: %d %s", rec.Code, rec.Body.String())
	}
	got := s.kube.get("team-b", "wanted").Spec.Approval
	if got == nil || got.Decision != v1alpha1.DecisionRefused || got.By != "root" || got.Reason != "no room this quarter" {
		t.Fatalf("approval %+v", got)
	}
	// The trail carries the typed reason (decision 42), not a field name.
	if tr := trailOf(s.kube.get("team-b", "wanted")); len(tr) != 1 || len(s.kube.writes) != 1 || tr[0].What != "Refused Lifetime for team-b/wanted: no room this quarter" {
		t.Errorf("writes %v, trail %+v", s.kube.writes, tr)
	}
	// The toast of a refusal is neutral, not a green success (decision 42).
	page := s.do(http.MethodGet, "/admin/approvals", "root", "Cookie", flashCookie+"=lifetime-refused").Body.String()
	if !strings.Contains(page, `<div class="pf-v6-c-alert pf-m-inline pf-m-info" role="status" data-toast>`) || !strings.Contains(page, `<span class="pf-v6-screen-reader">Info alert: </span>Lifetime refused.`) || strings.Contains(page, "pf-m-success") {
		t.Errorf("the refusal toast is not a neutral info alert:\n%s", mainContent(page))
	}
}

func TestAdminRefuseNeedsAPlainReason(t *testing.T) {
	t.Parallel()
	for name, reason := range map[string]string{
		"none": "", "blank": "   ", "a control character": "a\x00b", "a new line": "a\nb", "a right to left override": "a\u202eb",
		"a zero width space": "a\u200bb", "201 characters": strings.Repeat("é", 201),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newAdminServer(t)
			ga := waitingLifetimeRequest(s, "team-b", "wanted")
			rec := s.adminPost(t, "/admin/approvals/team-b/wanted/refuse", "root", decisionForm(ga, formReason, reason), true)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("reason %q: %d, want 422", reason, rec.Code)
			}
			if len(s.kube.writes) != 0 {
				t.Errorf("written: %v", s.kube.writes)
			}
		})
	}
}

// TestAdminDecisionsRefuseTheUnfit: each refusal of a decision or a direct
// switch, and nothing written.
func TestAdminDecisionsRefuseTheUnfit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(s testServer, ga *v1alpha1.GPUReservation) url.Values
		paths []string
		code  int
		text  string
	}{
		// The object was replaced since the page: the stale answer that release
		// and reclaim give, not a 404 that hides why.
		{"another object of that name", func(_ testServer, ga *v1alpha1.GPUReservation) url.Values {
			f := decisionForm(ga)
			f.Set(fieldUID, "00000000-0000-4000-8000-999999999999")
			return f
		}, []string{"approve", "refuse", "lifetime"}, http.StatusConflict, "Changed since you looked"},
		{"no such object", func(s testServer, ga *v1alpha1.GPUReservation) url.Values {
			f := decisionForm(ga)
			delete(s.kube.assignments, ga.Namespace+"/"+ga.Name)
			return f
		}, []string{"approve", "refuse", "lifetime"}, http.StatusNotFound, ""},
		{"a stale resourceVersion", func(_ testServer, ga *v1alpha1.GPUReservation) url.Values {
			f := decisionForm(ga)
			f.Set(formVersion, "0")
			return f
		}, []string{"approve", "refuse", "lifetime"}, http.StatusConflict, "Changed since you looked"},
		{"decided already", func(s testServer, ga *v1alpha1.GPUReservation) url.Values {
			ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "other", Reason: "no"}
			s.kube.put(ga)
			return decisionForm(s.kube.get(ga.Namespace, ga.Name))
		}, []string{"approve", "refuse"}, http.StatusConflict, "It is final. Undoing it requires deleting the reservation."},
		{"not a Lifetime request", func(s testServer, ga *v1alpha1.GPUReservation) url.Values {
			ga.Spec.Kind = v1alpha1.KindTimed
			s.kube.put(ga)
			return decisionForm(s.kube.get(ga.Namespace, ga.Name))
		}, []string{"approve", "refuse"}, http.StatusConflict, "not a Lifetime request"},
		{"a Lifetime request is not switched directly", func(_ testServer, ga *v1alpha1.GPUReservation) url.Values {
			return decisionForm(ga)
		}, []string{"lifetime"}, http.StatusConflict, "not a Timed reservation"},
		{"the administrator's own request", func(s testServer, ga *v1alpha1.GPUReservation) url.Values {
			ga.Spec.Requester = "root"
			s.kube.put(ga)
			return decisionForm(s.kube.get(ga.Namespace, ga.Name))
		}, []string{"approve", "refuse"}, http.StatusForbidden, "You requested this reservation. Another administrator must decide."},
		{"over the lifetime limit", func(s testServer, ga *v1alpha1.GPUReservation) url.Values {
			setLifetimeLimit(s, "30Gi")
			activeLifetime(s, "team-b", "running", "20Gi")
			return decisionForm(ga)
		}, []string{"approve"}, http.StatusConflict, "No room in the lifetime limit"},
		{"a conflict of the API", func(s testServer, ga *v1alpha1.GPUReservation) url.Values {
			s.kube.updateErr = apierrors.NewConflict(gaResource, ga.Name, fmt.Errorf("the object has been modified"))
			return decisionForm(ga)
		}, []string{"approve", "refuse"}, http.StatusConflict, "Changed since you looked"},
	} {
		for _, p := range tc.paths {
			t.Run(tc.name+" "+p, func(t *testing.T) {
				t.Parallel()
				s := newAdminServer(t)
				setLifetimeLimit(s, "40Gi")
				ga := waitingLifetimeRequest(s, "team-b", "wanted")
				if p == "lifetime" && tc.name != "a Lifetime request is not switched directly" {
					ga.Spec.Kind = v1alpha1.KindTimed
					ga.Status.Conditions = ga.Status.Conditions[:1]
					s.kube.put(ga)
					ga = s.kube.get("team-b", "wanted")
				}
				form := tc.setup(s, ga)
				form.Set(formReason, "a reason")
				path := "/admin/approvals/team-b/wanted/" + p
				if p == "lifetime" {
					path = "/admin/assignments/team-b/wanted/lifetime"
				}
				rec := s.adminPost(t, path, "root", form, true)
				if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.text) {
					t.Errorf("POST %s: %d, want %d with %q: %s", path, rec.Code, tc.code, tc.text, mainContent(rec.Body.String()))
				}
				if len(s.kube.writes) != 0 || len(s.kube.recorded) != 0 {
					t.Errorf("a refused decision wrote %v, events %d", s.kube.writes, len(s.kube.recorded))
				}
			})
		}
	}
}

// TestAdminDecisionsRefuseOthers: 404 to a user (whatever the Origin and the
// CSRF token), 403 to an administrator without the CSRF token or from
// another origin, and nothing written.
func TestAdminDecisionsRefuseOthers(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	setLifetimeLimit(s, "40Gi")
	ga := waitingLifetimeRequest(s, "team-b", "wanted")
	form := decisionForm(ga, formReason, "a reason")
	for _, p := range approvalRoutes("team-b", "wanted") {
		for _, user := range []string{"alice", "mallory"} {
			for _, csrf := range []bool{true, false} {
				if rec := s.adminPost(t, p, user, form, csrf); !isNotFoundPage(rec) {
					t.Errorf("POST %s as %s (csrf %v): %d, want 404", p, user, csrf, rec.Code)
				}
			}
		}
		if rec := s.do("GET", "/admin/approvals", "alice"); !isNotFoundPage(rec) {
			t.Errorf("GET /admin/approvals as alice: %d, want 404", rec.Code)
		}
		if rec := s.adminPost(t, p, "root", form, false); rec.Code != http.StatusForbidden {
			t.Errorf("POST %s without a CSRF token: %d, want 403", p, rec.Code)
		}
		if rec := s.adminPost(t, p, "root", form, true, "Origin", "https://evil.example.com"); rec.Code != http.StatusForbidden {
			t.Errorf("POST %s from a foreign origin: %d, want 403", p, rec.Code)
		}
		cookie, tok := csrfFor(t, s, tokenAlice)
		other := decisionForm(ga, formReason, "a reason", auth.CSRFFieldName, tok)
		r := httptest.NewRequest("POST", p, strings.NewReader(other.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set(auth.DefaultTokenHeader, tokenRoot)
		r.Header.Set("Origin", testPublicURL)
		r.AddCookie(cookie)
		rec := httptest.NewRecorder()
		s.handler.ServeHTTP(rec, r)
		if rec.Code != http.StatusForbidden {
			t.Errorf("POST %s with another user's CSRF token: %d, want 403", p, rec.Code)
		}
	}
	if len(s.kube.writes) != 0 || len(s.kube.recorded) != 0 {
		t.Fatalf("a refused request wrote: %v", s.kube.writes)
	}
}

func TestAdminMakeLifetimeWritesKindAndApprovalTogether(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	setLifetimeLimit(s, "40Gi")
	ga := idleAssignment(s, "team-b", "plain")
	// The Admin reservations table offers the switch on a Timed row, through a confirmation.
	body := s.do("GET", "/admin", "root").Body.String()
	link := "/admin/assignments/team-b/plain/lifetime?uid=" + string(ga.UID)
	if !strings.Contains(body, `href="`+link+`"`) || !strings.Contains(body, "Make Lifetime") {
		t.Fatalf("the reservations table has no Make Lifetime link for a Timed row")
	}
	confirm := s.do("GET", link, "root")
	if confirm.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", link, confirm.Code, confirm.Body.String())
	}
	if !strings.Contains(confirm.Body.String(), "Lifetime reservations never expire. Inactivity never releases them. They count toward the pool’s Lifetime limit for this team and its quota. The decision is final. Undoing it requires deleting the reservation. The reservation history records your name.") {
		t.Error("missing Lifetime consequences on the confirmation page")
	}
	f := formTo(t, confirm.Body.String(), "/admin/assignments/team-b/plain/lifetime")
	if f.Fields.Get(fieldUID) != string(ga.UID) || f.Fields.Get(formVersion) != ga.ResourceVersion {
		t.Errorf("the confirmation sends %v", f.Fields)
	}
	if len(s.kube.writes) != 0 {
		t.Fatalf("the confirmation wrote %v", s.kube.writes)
	}
	rec := s.adminPost(t, "/admin/assignments/team-b/plain/lifetime", "root", f.Fields, true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("make lifetime: %d %s", rec.Code, rec.Body.String())
	}
	got := s.kube.get("team-b", "plain")
	if got.Spec.Kind != v1alpha1.KindLifetime || got.Spec.Approval == nil || got.Spec.Approval.Decision != v1alpha1.DecisionApproved ||
		got.Spec.Approval.By != "root" {
		t.Fatalf("spec after the switch: %+v", got.Spec)
	}
	if len(s.kube.writes) != 1 || len(trailOf(got)) != 1 || !strings.Contains(trailOf(got)[0].What, "set directly") {
		t.Errorf("writes %v trail %+v", s.kube.writes, trailOf(got))
	}
	if len(s.kube.recorded) != 1 || s.kube.recorded[0].Reason != reasonAdminLifetimeSet {
		t.Errorf("events %+v", s.kube.recorded)
	}
	// A Lifetime row offers no switch.
	if strings.Contains(s.do("GET", "/admin", "root").Body.String(), "/admin/assignments/team-b/plain/lifetime") {
		t.Error("a Lifetime row still offers Make Lifetime")
	}
}

func TestAdminMakeLifetimeRefusesTheAdministratorsOwnReservation(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	setLifetimeLimit(s, "40Gi")
	ga := idleAssignment(s, "team-b", "mine")
	ga.Spec.Requester = "root"
	s.kube.put(ga)
	ga = s.kube.get("team-b", "mine")
	confirm := s.do("GET", "/admin/assignments/team-b/mine/lifetime?uid="+string(ga.UID), "root").Body.String()
	if f := formTo(t, confirm, "/admin/assignments/team-b/mine/lifetime"); !strings.Contains(f.HTML, "disabled") {
		t.Errorf("the confirmation of an own reservation is not disabled: %s", f.HTML)
	}
	rec := s.adminPost(t, "/admin/assignments/team-b/mine/lifetime", "root", decisionForm(ga), true)
	if rec.Code != http.StatusForbidden || len(s.kube.writes) != 0 {
		t.Errorf("own reservation: %d, writes %v", rec.Code, s.kube.writes)
	}
}

// TestAdminLifetimeRefusedWhenDeviceNotPublished (decision 26, O8): a
// reservation whose slice the driver no longer publishes is never made a
// Lifetime, which would count the gone slice for ever. The queue's Approve
// and the direct switch's confirmation are disabled with the condition's
// words; a POST of either is refused (409) and writes nothing; Refuse stays.
func TestAdminLifetimeRefusedWhenDeviceNotPublished(t *testing.T) {
	t.Parallel()
	const gone = "the slice SIM-A-80GB #1, 20 GB slice is no longer published by the driver"
	notPublished := func(s testServer, ga *v1alpha1.GPUReservation) *v1alpha1.GPUReservation {
		ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionDevicePublished,
			Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonDeviceNotPublished, Message: gone})
		s.kube.put(ga)
		return s.kube.get(ga.Namespace, ga.Name)
	}
	t.Run("approve", func(t *testing.T) {
		t.Parallel()
		s := newAdminServer(t)
		setLifetimeLimit(s, "40Gi")
		ga := notPublished(s, waitingLifetimeRequest(s, "team-b", "wanted"))
		body := s.do("GET", "/admin/approvals", "root").Body.String()
		if f := formTo(t, body, "/admin/approvals/team-b/wanted/approve"); !strings.Contains(f.HTML, "disabled") {
			t.Errorf("Approve is not disabled: %s", f.HTML)
		}
		if !strings.Contains(body, gone) {
			t.Error("the queue does not say why")
		}
		if strings.Contains(formTo(t, body, "/admin/approvals/team-b/wanted/refuse").HTML, "disabled") {
			t.Error("Refuse is disabled")
		}
		rec := s.adminPost(t, "/admin/approvals/team-b/wanted/approve", "root", decisionForm(ga), true)
		if got := textOf(rec.Body.String()); rec.Code != http.StatusConflict || !strings.Contains(got, gone) || len(s.kube.writes) != 0 {
			t.Errorf("approve: %d %s, writes %v", rec.Code, got, s.kube.writes)
		}
	})
	t.Run("direct switch", func(t *testing.T) {
		t.Parallel()
		s := newAdminServer(t)
		setLifetimeLimit(s, "40Gi")
		ga := notPublished(s, idleAssignment(s, "team-b", "plain"))
		confirm := s.do("GET", "/admin/assignments/team-b/plain/lifetime?uid="+string(ga.UID), "root").Body.String()
		if f := formTo(t, confirm, "/admin/assignments/team-b/plain/lifetime"); !strings.Contains(f.HTML, "disabled") {
			t.Errorf("the confirmation is not disabled: %s", f.HTML)
		}
		if !strings.Contains(confirm, gone) {
			t.Error("the confirmation does not say why")
		}
		rec := s.adminPost(t, "/admin/assignments/team-b/plain/lifetime", "root", decisionForm(ga), true)
		if got := textOf(rec.Body.String()); rec.Code != http.StatusConflict || !strings.Contains(got, gone) || len(s.kube.writes) != 0 {
			t.Errorf("make lifetime: %d %s, writes %v", rec.Code, got, s.kube.writes)
		}
	})
}

// TestAdminLifetimeHeldOnACardInMaintenance (Part B): an endless
// reservation would run past any maintenance date, so a request on a card in
// maintenance is shown held like a gone slice: Approve disabled with the
// reason, a POST refused (409) and nothing written; Refuse stays.
func TestAdminLifetimeHeldOnACardInMaintenance(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	setLifetimeLimit(s, "40Gi")
	from := s.clk.Now().Add(72 * time.Hour)
	s.invr.mu.Lock()
	s.invr.gpuPools[0].Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-0", From: metav1.NewTime(from)}}
	s.invr.mu.Unlock()
	ga := waitingLifetimeRequest(s, "team-b", "wanted")
	ga.Status.ResourcePool = "node-a"
	s.kube.put(ga)
	ga = s.kube.get(ga.Namespace, ga.Name)
	const why = "its card is in maintenance from"
	body := s.do("GET", "/admin/approvals", "root").Body.String()
	if f := formTo(t, body, "/admin/approvals/team-b/wanted/approve"); !strings.Contains(f.HTML, "disabled") {
		t.Errorf("Approve is not disabled: %s", f.HTML)
	}
	if !strings.Contains(body, why) {
		t.Error("the queue does not say why")
	}
	if strings.Contains(formTo(t, body, "/admin/approvals/team-b/wanted/refuse").HTML, "disabled") {
		t.Error("Refuse is disabled")
	}
	rec := s.adminPost(t, "/admin/approvals/team-b/wanted/approve", "root", decisionForm(ga), true)
	if got := textOf(rec.Body.String()); rec.Code != http.StatusConflict || !strings.Contains(got, why) || len(s.kube.writes) != 0 {
		t.Errorf("approve: %d %s, writes %v", rec.Code, got, s.kube.writes)
	}
}

func TestApprovalsLinkOnlyForAdministrators(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	waitingLifetimeRequest(s, "team-b", "wanted")
	for _, p := range []string{"/inventory", "/namespaces", "/assign", "/help"} {
		if body := s.do("GET", p, "alice").Body.String(); strings.Contains(body, "/admin/approvals") || strings.Contains(body, "Approvals") {
			t.Errorf("%s shows alice an Approvals link", p)
		}
	}
	for _, p := range []string{"/admin", "/admin/pools", "/admin/teams-namespaces", "/admin/settings", "/admin/usage"} {
		if body := s.do("GET", p, "root").Body.String(); !strings.Contains(body, `<a class="bell" id="approvals-bell" href="/admin/approvals">`) {
			t.Errorf("%s has no bell leading to Approvals", p)
		}
	}
}

// TestAdminDecisionsRefuseAnEmptyRequester (security M1, decision a): a
// reservation that names no requester may be the administrator's own, so no
// administrator decides on it through the portal.
func TestAdminDecisionsRefuseAnEmptyRequester(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	setLifetimeLimit(s, "40Gi")
	req := waitingLifetimeRequest(s, "team-b", "anon")
	req.Spec.Requester = ""
	s.kube.put(req)
	req = s.kube.get("team-b", "anon")
	timed := idleAssignment(s, "team-b", "plain")
	timed.Spec.Requester = ""
	s.kube.put(timed)
	timed = s.kube.get("team-b", "plain")
	body := s.do("GET", "/admin/approvals", "root").Body.String()
	for _, a := range []string{"approve", "refuse"} {
		if f := formTo(t, body, "/admin/approvals/team-b/anon/"+a); !strings.Contains(f.HTML, "disabled") {
			t.Errorf("%s is offered on a request with no requester: %s", a, f.HTML)
		}
	}
	confirm := s.do("GET", "/admin/assignments/team-b/plain/lifetime?uid="+string(timed.UID), "root").Body.String()
	if f := formTo(t, confirm, "/admin/assignments/team-b/plain/lifetime"); !strings.Contains(f.HTML, "disabled") {
		t.Errorf("the switch is offered on a reservation with no requester: %s", f.HTML)
	}
	for p, ga := range map[string]*v1alpha1.GPUReservation{
		"/admin/approvals/team-b/anon/approve": req, "/admin/approvals/team-b/anon/refuse": req,
		"/admin/assignments/team-b/plain/lifetime": timed,
	} {
		if rec := s.adminPost(t, p, "root", decisionForm(ga, formReason, "a reason"), true); rec.Code != http.StatusForbidden ||
			!strings.Contains(rec.Body.String(), "or with spec.requester set to the user name of who creates it") {
			t.Errorf("POST %s: %d, want 403 with the way forward", p, rec.Code)
		}
	}
	if len(s.kube.writes) != 0 {
		t.Errorf("written: %v", s.kube.writes)
	}
}

// TestOwnRequestWordsAreThePolicys: an administrator reads the same sentence
// on the portal and with oc, where gpureservation-static-policy (rule f3)
// refuses a decision on his own request or on one that names no requester.
func TestOwnRequestWordsAreThePolicys(t *testing.T) {
	t.Parallel()
	policy, err := os.ReadFile("../../deploy/base/policies/gpureservation-static-policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, requester := range []string{"", "root"} {
		text := ownText(&v1alpha1.GPUReservation{Spec: v1alpha1.GPUReservationSpec{Requester: requester}})
		if !strings.Contains(string(policy), `"`+text+`"`) {
			t.Errorf("the policy does not say %q", text)
		}
	}
	// The table "The same from the portal, the API and Git" is written in
	// another change and says so until the two meet.
	guide, err := os.ReadFile("../../docs/admin/reference.md")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(guide), "The portal lets nobody decide his own request") {
		t.Error("docs/admin/reference.md says that only the portal refuses a decision on one's own request: the policy does too (rule f3)")
	}
}

// endExpired makes ga Expired with the deletion date deleteAfter and the
// Expired reason, as the controller writes it.
func endExpired(ga *v1alpha1.GPUReservation, deleteAfter time.Time, reason string) {
	ga.Status.Phase = v1alpha1.PhaseExpired
	ga.Status.DeleteAfter = &metav1.Time{Time: deleteAfter}
	ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionExpired,
		Status: metav1.ConditionTrue, Reason: reason})
}

// closeRequest ends ga past its Expired grace, or released for inactivity,
// with its request closed (decision 77).
func closeRequest(ga *v1alpha1.GPUReservation, now time.Time, reason string) {
	endExpired(ga, now.Add(-time.Minute), reason)
	for i := range ga.Status.Conditions {
		if ga.Status.Conditions[i].Type == v1alpha1.ConditionLifetime {
			ga.Status.Conditions[i].Reason = v1alpha1.ReasonRequestClosed
		}
	}
}

// TestAdminDecisionsInTheExpiredGrace (decision 77): an Expired reservation
// in its grace is still activated by the controller once approved, so the
// portal queues its request and takes an approval, a refusal or the direct
// switch on it.
func TestAdminDecisionsInTheExpiredGrace(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	setLifetimeLimit(s, "40Gi")
	grace := s.clk.Now().Add(time.Hour)
	for _, name := range []string{"approved", "refused"} {
		ga := waitingLifetimeRequest(s, "team-b", name)
		endExpired(ga, grace, v1alpha1.ReasonDurationElapsed)
		s.kube.put(ga)
	}
	ta := idleAssignment(s, "team-b", "timed")
	endExpired(ta, grace, v1alpha1.ReasonDurationElapsed)
	s.kube.put(ta)

	body := s.do("GET", "/admin/approvals", "root").Body.String()
	for _, name := range []string{"approved", "refused"} {
		if !formAction(body, "/admin/approvals/team-b/"+name+"/approve") {
			t.Errorf("the queue does not offer %s, in its Expired grace:\n%s", name, mainContent(body))
		}
	}
	if !strings.Contains(s.do("GET", "/admin", "root").Body.String(), "Make Lifetime") {
		t.Error("the reservations page offers no switch on a reservation in its Expired grace")
	}
	for p, form := range map[string]url.Values{
		"/admin/approvals/team-b/approved/approve": decisionForm(s.kube.get("team-b", "approved")),
		"/admin/approvals/team-b/refused/refuse":   decisionForm(s.kube.get("team-b", "refused"), formReason, "no"),
		"/admin/assignments/team-b/timed/lifetime": decisionForm(s.kube.get("team-b", "timed")),
	} {
		if rec := s.adminPost(t, p, "root", form, true); rec.Code != http.StatusSeeOther {
			t.Errorf("POST %s in the Expired grace: %d, want 303: %s", p, rec.Code, mainContent(rec.Body.String()))
		}
	}
	for name, want := range map[string]v1alpha1.ApprovalDecision{
		"approved": v1alpha1.DecisionApproved, "refused": v1alpha1.DecisionRefused, "timed": v1alpha1.DecisionApproved,
	} {
		if a := s.kube.get("team-b", name).Spec.Approval; a == nil || a.Decision != want {
			t.Errorf("%s: approval %+v, want %s", name, a, want)
		}
	}
}

// TestAdminEndedReservationsAreNotDecided: a reservation past its Expired
// grace or released for inactivity (its request closed, decision 77),
// failed or released is not queued, not counted and not decided.
func TestAdminEndedReservationsAreNotDecided(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	setLifetimeLimit(s, "40Gi")
	now := s.clk.Now()
	ended := map[string]func(*v1alpha1.GPUReservation){
		"gone":    func(g *v1alpha1.GPUReservation) { closeRequest(g, now, v1alpha1.ReasonDurationElapsed) },
		"idle":    func(g *v1alpha1.GPUReservation) { closeRequest(g, now, v1alpha1.ReasonIdleReleased) },
		"broken":  func(g *v1alpha1.GPUReservation) { g.Status.Phase = v1alpha1.PhaseFailed },
		"leaving": func(g *v1alpha1.GPUReservation) { g.Status.Phase = v1alpha1.PhaseReleasing },
	}
	for name, end := range ended {
		ga := waitingLifetimeRequest(s, "team-b", name)
		end(ga)
		s.kube.put(ga)
		ta := idleAssignment(s, "team-b", "timed-"+name)
		end(ta)
		s.kube.put(ta)
	}
	if body := s.do("GET", "/admin/approvals", "root").Body.String(); !strings.Contains(body, "No Lifetime request is waiting") ||
		strings.Contains(body, `class="pf-v6-c-badge`) {
		t.Errorf("ended requests are queued or counted:\n%s", mainContent(body))
	}
	admin := s.do("GET", "/admin", "root").Body.String()
	if strings.Contains(admin, `class="pf-v6-c-badge`) || strings.Contains(admin, "Make Lifetime") {
		t.Error("the reservations page counts an ended request or offers the switch on an ended reservation")
	}
	for name := range ended {
		ga := s.kube.get("team-b", name)
		ta := s.kube.get("team-b", "timed-"+name)
		for p, g := range map[string]*v1alpha1.GPUReservation{
			"/admin/approvals/team-b/" + name + "/approve": ga, "/admin/approvals/team-b/" + name + "/refuse": ga,
			"/admin/assignments/team-b/timed-" + name + "/lifetime": ta,
		} {
			rec := s.adminPost(t, p, "root", decisionForm(g, formReason, "a reason"), true)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "This reservation has ended. No decision is needed.") {
				t.Errorf("POST %s: %d, want 409 has ended", p, rec.Code)
			}
		}
	}
	if len(s.kube.writes) != 0 {
		t.Errorf("written: %v", s.kube.writes)
	}
}

// TestAdminApprovalsWhenThePoolsAreUnreadable: the lifetime limits come from
// the GPUPools; unreadable, the page says so and an approval answers 503.
func TestAdminApprovalsWhenThePoolsAreUnreadable(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.invr.poolsErr = fmt.Errorf("the GPUPools cannot be listed")
	ga := waitingLifetimeRequest(s, "team-b", "wanted")
	body := s.do("GET", "/admin/approvals", "root").Body.String()
	if !strings.Contains(body, "The lifetime limit cannot be read now") || strings.Contains(body, "is 0") {
		t.Errorf("unreadable pools read as a limit of 0:\n%s", mainContent(body))
	}
	if rec := s.adminPost(t, "/admin/approvals/team-b/wanted/approve", "root", decisionForm(ga), true); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("approve with the pools unreadable: %d, want 503", rec.Code)
	}
	if len(s.kube.writes) != 0 {
		t.Errorf("written: %v", s.kube.writes)
	}
}

// TestAdminCourtesyRefusalNamesItsReason: each reason the portal's figure
// gives has its own title.
func TestAdminCourtesyRefusalNamesItsReason(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, title string
		setup       func(s testServer, ga *v1alpha1.GPUReservation)
	}{
		{"no team now", "No team", func(s testServer, _ *v1alpha1.GPUReservation) {
			delete(s.kube.namespaces["team-b"].Labels, teams.DefaultTeamKey)
		}},
		{"pool not listed", "Pool not listed", func(s testServer, ga *v1alpha1.GPUReservation) {
			ga.Spec.Pool = "pool-z"
			s.kube.put(ga)
		}},
		{"no room", "No room in the lifetime limit", func(s testServer, _ *v1alpha1.GPUReservation) { setLifetimeLimit(s, "") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newAdminServer(t)
			setLifetimeLimit(s, "40Gi")
			ga := waitingLifetimeRequest(s, "team-b", "wanted")
			tc.setup(s, ga)
			ga = s.kube.get("team-b", "wanted")
			rec := s.adminPost(t, "/admin/approvals/team-b/wanted/approve", "root", decisionForm(ga), true)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "<h1>"+tc.title+"</h1>") {
				t.Errorf("%d, want 409 titled %q: %s", rec.Code, tc.title, mainContent(rec.Body.String()))
			}
		})
	}
}

// TestAdminMakeLifetimeStaleLeadsBackToTheReservations (L2): a moved
// reservation on the switch's route leads back to the Admin view.
func TestAdminMakeLifetimeStaleLeadsBackToTheReservations(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	ga := idleAssignment(s, "team-b", "plain")
	form := decisionForm(ga)
	form.Set(formVersion, "0")
	rec := s.adminPost(t, "/admin/assignments/team-b/plain/lifetime", "root", form, true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `<a href="/admin#team-b/plain">`) {
		t.Errorf("%d: %s", rec.Code, mainContent(rec.Body.String()))
	}
}

// TestAdminApprovalsPageLoadBounded: the queue's API calls do not grow with
// its rows: the reservations, the namespaces, the GPUTeams and the
// parameters.
func TestAdminApprovalsPageLoadBounded(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	setLifetimeLimit(s, "400Gi")
	for i := range 60 {
		ns := fmt.Sprintf("load-%02d", i)
		labelNamespace(s, ns, teams.DefaultTeamKey, ns)
		for j := range 5 {
			waitingLifetimeRequest(s, ns, fmt.Sprintf("req-%d", j))
		}
	}
	lists0, gets0 := s.kube.apiCalls()
	rec := s.do("GET", "/admin/approvals", "root")
	if rec.Code != http.StatusOK || strings.Count(rec.Body.String(), `/approve"`) != approvalsCap {
		t.Fatalf("GET /admin/approvals: %d, %d rows", rec.Code, strings.Count(rec.Body.String(), `/approve"`))
	}
	if lists, gets := s.kube.apiCalls(); lists-lists0 > 3 || gets-gets0 > 2 {
		t.Errorf("the queue made %d lists and %d gets", lists-lists0, gets-gets0)
	}
}

// formAction tells whether body has a POST form to action.
func formAction(body, action string) bool {
	for _, f := range pageForms(body) {
		if f.Action == action {
			return true
		}
	}
	return false
}

// Security review of decision 41: the prefill trims the query values before
// they reach the form.
func TestLimitPrefillTrimsTheQuery(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	r := httptest.NewRequest(http.MethodGet, "/admin/teams/team-b?pool=+pool-a+&lifetime=+20+&back=approvals", nil)
	pool, size, ok := limitPrefill(r, s.srv.catalog(t.Context()))
	if !ok || pool != "pool-a" || size != "20" {
		t.Errorf("limitPrefill = %q, %q, %v; want pool-a, 20, true", pool, size, ok)
	}
}

// Code review of decision 41: a request of a size that is not a whole number
// of GB (set with oc) proposes the next whole GB, so the prefill, and the
// return to Approvals with it, are never lost.
func TestLimitPrefillLinkProposesWholeGB(t *testing.T) {
	t.Parallel()
	size := resource.MustParse("2560Mi")
	link := limitPrefillLink(&teamData{}, "team-b", "pool-a", &size)
	if want := "/admin/pools?pool=pool-a&lifetime=3&back=approvals#lifetimeLimit-pool-a"; link != want {
		t.Errorf("link %q, want %q", link, want)
	}
}

// Code review of decision 41: while the reservations cannot be listed, the
// count of 0 is kept for the cache's lifetime, so an outage costs one list
// per lifetime, not one per page.
func TestApprovalsWaitingCachesTheOutage(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.failList(&v1alpha1.GPUReservationList{}, errors.New("the API is down"))
	lists0, _ := s.kube.apiCalls()
	for range 3 {
		if n := s.srv.approvalsWaiting(t.Context()); n != 0 {
			t.Errorf("waiting = %d while the list fails", n)
		}
	}
	if lists, _ := s.kube.apiCalls(); lists-lists0 != 1 {
		t.Errorf("%d lists for three counts during an outage, want 1", lists-lists0)
	}
}

// TestApprovalsWaitingSharesOneList (review L5): pages that find the count
// stale at the same moment share one list of the reservations.
func TestApprovalsWaitingSharesOneList(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	waitingLifetimeRequest(s, "team-b", "wanted")
	s.clk.Advance(approvalsWaitingTTL)
	synctest.Test(t, func(t *testing.T) {
		var entered atomic.Int32
		release := make(chan struct{})
		s.kube.onList = func() {
			entered.Add(1)
			<-release
		}
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() { s.srv.approvalsWaiting(t.Context()) })
		}
		synctest.Wait() // every caller is blocked: one in the list, four waiting for it
		close(release)
		wg.Wait()
		if n := entered.Load(); n != 1 {
			t.Errorf("%d lists for five simultaneous counts, want 1", n)
		}
	})
}

// TestApprovalsWaitingSurvivesTheFirstCallersCancel (review L1): the shared
// list does not run on the first caller's context, so a page that is closed
// while it waits does not make every administrator page show no badge.
func TestApprovalsWaitingSurvivesTheFirstCallersCancel(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	waitingLifetimeRequest(s, "team-b", "wanted")
	s.clk.Advance(approvalsWaitingTTL)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	s.kube.onList = func() {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int)
	go func() { done <- s.srv.approvalsWaiting(ctx) }()
	<-entered
	cancel()
	close(release)
	if got := <-done; got != 1 {
		t.Errorf("the count after the first caller left = %d, want 1", got)
	}
	if got := s.srv.approvalsWaiting(t.Context()); got != 1 {
		t.Errorf("the count kept = %d, want 1", got)
	}
}

// TestApprovalsWaitingDoesNotKeepATimeout (review L1): a list that ends with
// a context error says nothing about the cluster, so no 0 is kept for the
// next pages.
func TestApprovalsWaitingDoesNotKeepATimeout(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	waitingLifetimeRequest(s, "team-b", "wanted")
	s.clk.Advance(approvalsWaitingTTL)
	s.failList(&v1alpha1.GPUReservationList{}, context.DeadlineExceeded)
	if got := s.srv.approvalsWaiting(t.Context()); got != 0 {
		t.Errorf("the count while the list times out = %d, want 0", got)
	}
	s.failList(&v1alpha1.GPUReservationList{}, nil)
	if got := s.srv.approvalsWaiting(t.Context()); got != 1 {
		t.Errorf("the count after it = %d, want 1 (a timeout was kept)", got)
	}
}

// Round 8 of decision 42: a lifetime-limit save that returns to Approvals
// reads the limit fresh there, so the row is enabled at once instead of
// "limit 0" for the inventory cache's lifetime.
func TestApprovalsReadsTheLimitFreshAfterASave(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	setLifetimeLimit(s, "")
	waitingLifetimeRequest(s, "team-b", "wanted")
	body := s.do(http.MethodGet, "/admin/approvals", "root").Body.String()
	if f := formTo(t, body, "/admin/approvals/team-b/wanted/approve"); !strings.Contains(f.HTML, "disabled") {
		t.Fatalf("Approve is enabled with a limit of 0:\n%s", f.HTML)
	}
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(s.kube.pool("pool-a").ResourceVersion, "enabled", "on", formLifetimeLimit, "40", "back", "approvals"), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != routeAdminApprovals {
		t.Fatalf("the save from Approvals: %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	setLifetimeLimit(s, "40Gi")        // the cluster has the saved limit; the cached view (5 s) still says 0
	s.clk.Advance(inventoryMinRefresh) // the save's round trip: a refresh is honoured, the cache alone is not over
	body = s.do(http.MethodGet, "/admin/approvals", "root", "Cookie", flashCookie+"=pool-saved").Body.String()
	if f := formTo(t, body, "/admin/approvals/team-b/wanted/approve"); strings.Contains(f.HTML, "disabled") || strings.Contains(body, "limit 0") {
		t.Errorf("Approvals still shows the old limit right after the save:\n%s", textOf(mainContent(body)))
	}
}

// TestAdminApprovalsQueueSaysWhenNoRequesterIsRecorded: a request created
// with oc has no requester; the queue says so in the words of the other
// pages instead of a bare "-".
func TestAdminApprovalsQueueSaysWhenNoRequesterIsRecorded(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	setLifetimeLimit(s, "40Gi")
	req := waitingLifetimeRequest(s, "team-b", "anon")
	req.Spec.Requester = ""
	s.kube.put(req)
	body := s.do("GET", "/admin/approvals", "root").Body.String()
	if !strings.Contains(body, `<span class="muted">(created with oc)</span>`) {
		t.Errorf("the queue does not say that no requester is recorded:\n%s", body)
	}
}
