package portal

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// assignmentOf returns the block of assignment ns/name on My reservations.
func assignmentOf(t *testing.T, body, ns, name string) string {
	t.Helper()
	start := strings.Index(body, `<div class="assignment" id="`+ns+"/"+name+`">`)
	if start < 0 {
		t.Fatalf("no assignment %s/%s", ns, name)
	}
	rest := body[start+1:]
	end := strings.Index(rest, `<div class="assignment" id=`)
	if s := strings.Index(rest, "</section>"); end < 0 || (s >= 0 && s < end) {
		end = s
	}
	return body[start : start+1+end]
}

// lifetimeRequest is a reservation of team-b of kind Lifetime with the
// decision d (nil: none yet) and, when reason is set, condition Lifetime with
// that reason (True for LifetimeActive).
func lifetimeRequest(s testServer, name string, d *v1alpha1.Approval, reason string) *v1alpha1.GPUReservation {
	now := s.clk.Now()
	ga := reservedAssignment("team-b", name, now.Add(-time.Hour), now.Add(23*time.Hour))
	ga.Spec.Kind, ga.Spec.Approval = v1alpha1.KindLifetime, d
	if reason != "" {
		st := metav1.ConditionFalse
		if reason == v1alpha1.ReasonLifetimeActive {
			st = metav1.ConditionTrue
			ga.Status.ExpiresAt = nil
		}
		ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionLifetime, Status: st, Reason: reason, Message: "the controller's words"})
	}
	return ga
}

// TestNamespacesLifetimeChips (7k5): each reservation shows its kind, a Timed
// one its end date; a Lifetime request shows the chip of its state, and the
// page never names the administrator who decided.
func TestNamespacesLifetimeChips(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	until := string(localTime(now.Add(23 * time.Hour)))
	s.kube.put(reservedAssignment("team-b", "timed", now.Add(-time.Hour), now.Add(23*time.Hour)))
	s.kube.put(lifetimeRequest(s, "requested", nil, v1alpha1.ReasonAwaitingApproval))
	s.kube.put(lifetimeRequest(s, "active", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "boss-admin"}, v1alpha1.ReasonLifetimeActive))
	s.kube.put(lifetimeRequest(s, "refused", &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "boss-admin", Reason: "no budget <b>now</b>"}, v1alpha1.ReasonApprovalRefused))
	s.kube.put(lifetimeRequest(s, "waiting", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "boss-admin"}, v1alpha1.ReasonOverLifetimeLimit))
	body := namespacesBody(t, s)
	if strings.Contains(body, "boss-admin") {
		t.Error("the user view names the administrator")
	}
	// Decision 42, now in the timeline of the History fold (proposal PR 6,
	// F15 a): the end date is the Ends step; one line under the timeline says
	// the state of a Lifetime request; an active Lifetime says "never
	// (Lifetime)" in its Ends step; no chip about the kind or the end is left.
	const ends = `Ends</span><span class="timeline-when">`
	const timed = `<span class="timeline-detail">Timed</span>`
	for name, tt := range map[string]struct{ want, lack []string }{
		// F9 wording M67: no kind name under the end ("Timed").
		"timed":     {[]string{ends + until}, []string{`">Lifetime`, "Runs as Timed", `<span class="label">Timed</span>`, timed}},
		"requested": {[]string{`<strong>Lifetime approval pending</strong>`, "Your timed reservation ends " + until + " unless an administrator approves.", ends + until}, []string{`<span class="label">Lifetime</span>`, `label-blue">Waiting for approval`, timed}},
		"active":    {[]string{ends + `never (Lifetime)</span>`}, []string{`<span class="label">Lifetime</span>`, `<dt>Expires</dt>`, timed}},
		// F15 b: a refused request is one grey note on the card, no red alert, no "refused" headline.
		"refused": {[]string{`<p class="card-note">Kept as a normal 1-day reservation (ends ` + until + `). Reason: no budget &lt;b&gt;now&lt;/b&gt;. To ask again, make a new reservation.</p>`, ends + until},
			[]string{`>Lifetime</span>`, "Keeps running as Timed", `role="alert"`, `<span class="label">Timed</span>`, "alert-danger", "Lifetime refused", timed}},
		"waiting": {[]string{`<p class="timeline-note"><strong>Lifetime approved: waiting for room</strong>`, "Ends " + until + " unless the team&#39;s Lifetime limit frees room first.", ends + until}, []string{`<span class="label">Lifetime</span>`, `label-orange">Approved`, "alert-warning", timed}},
	} {
		block := assignmentOf(t, body, "team-b", name)
		for _, w := range tt.want {
			if strings.Count(block, w) != 1 {
				t.Errorf("%s does not carry once %q:\n%s", name, w, block)
			}
		}
		for _, not := range tt.lack {
			if strings.Contains(block, not) {
				t.Errorf("%s carries %q:\n%s", name, not, block)
			}
		}
	}
}

// Decision 42: the status line is a sentence of the portal, never a reason
// code or a raw name: none for a Ready one, one line for a waiting one with
// the pool's display name, when the GPU is free for a releasing one, and
// "Waiting" with "Ends: set once it gets a GPU" for one not placed yet. A
// reservation in flight offers no pod snippet, no Extend and no Request
// Lifetime, a releasing one no Ends chip; while one is in flight the page
// refreshes itself every 5 s and says so.
func TestNamespacesStatusSentences(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "held", now.Add(-time.Hour), now.Add(23*time.Hour)))
	s.kube.put(waitingAssignment(s, "queued", 2, 3))
	releasing := reservedAssignment("team-b", "going", now.Add(-time.Hour), now.Add(23*time.Hour))
	releasing.Status.Phase, releasing.Status.Consumers = v1alpha1.PhaseReleasing, nil
	releasing.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: "False", Reason: v1alpha1.ReasonWaitingForClaimDeletion, Message: "claim going-gpu is being released"}}
	s.kube.put(releasing)
	pending := reservedAssignment("team-b", "fresh", now, now.Add(23*time.Hour))
	pending.Status = v1alpha1.GPUReservationStatus{}
	s.kube.put(pending)
	body := namespacesBody(t, s)
	const waits = "No 20" + nb + "GB slice is free for your dates. Your reservation is waiting. Waiting counts towards your reserved time."
	const later = "How to use it shows once it is Ready."
	for name, tt := range map[string]struct{ want, lack []string }{
		"held":   {[]string{"<summary>Use it in a pod</summary>", "/extend", "/lifetime"}, []string{"<dt>Status</dt>", "claim is reserved", "none yet", "not created yet", later}},
		"queued": {[]string{waits, later}, []string{"NoCapacity", "contact the administrator", "Waiting list", "<summary>Use it in a pod</summary>", "/extend", "/lifetime", "pool-b is full"}},
		"going":  {[]string{"The GPU is free for others in a moment."}, []string{"WaitingForClaimDeletion", "going-gpu is being", `Ends</span><span class="timeline-when"><time`, "<summary>Use it in a pod</summary>", "/extend", "/lifetime", later, "No GPU use yet"}},
		"fresh":  {[]string{`<span class="label label-blue">Waiting</span>`, `Ends</span><span class="timeline-when">set once it gets a GPU</span>`, later}, []string{"not set yet", "none yet", "not created yet", "<dt>Status</dt>", "<dt>Device</dt>", "<dt>Claim</dt>"}},
	} {
		block := assignmentOf(t, body, "team-b", name)
		for _, w := range tt.want {
			if strings.Count(block, w) != 1 {
				t.Errorf("%s does not carry once %q:\n%s", name, w, block)
			}
		}
		for _, not := range tt.lack {
			if strings.Contains(block, not) {
				t.Errorf("%s carries %q:\n%s", name, not, block)
			}
		}
	}
	// Decision 72: no meta refresh; the Refresh link names a URL that differs
	// each time and keeps the first in-flight row's anchor (round 5: a
	// refresh on a URL with a fragment only jumps to the anchor).
	checkLiveAlternative(t, body, `team-b%2f[a-z-]+`)
	settled := newTestServer(t)
	settled.kube.put(reservedAssignment("team-b", "held", now.Add(-time.Hour), now.Add(23*time.Hour)))
	if body := namespacesBody(t, settled); strings.Contains(body, `http-equiv="refresh"`) || strings.Contains(body, "data-live-pause") || strings.Contains(body, "does not refresh by itself") {
		t.Error("a page with every reservation settled carries the live note")
	}
}

// checkLiveAlternative asserts decision 72 on a My reservations body drawn
// while a reservation is in flight or waits: no http-equiv refresh (WCAG
// 2.2.1, axe meta-refresh), the plain Refresh link on the anchor URL with the
// sentence that the page does not refresh by itself, the Pause button the
// script reveals, and the polite live region that announces an update.
func checkLiveAlternative(t *testing.T, body, anchor string) {
	t.Helper()
	if strings.Contains(strings.ToLower(body), "http-equiv") {
		t.Errorf("My reservations carries an http-equiv header:\n%.600s", body)
	}
	if strings.Contains(body, "refreshes every") {
		t.Error("My reservations still says it refreshes every N s")
	}
	if strings.Count(body, "This page does not refresh by itself.") != 1 {
		t.Errorf("My reservations does not say once that it does not refresh by itself:\n%.600s", body)
	}
	link := regexp.MustCompile(`<a href="/namespaces\?live=\d+#` + anchor + `">Refresh</a>`)
	if len(link.FindAllString(body, -1)) != 1 {
		t.Errorf("My reservations lacks the Refresh link on the live URL once:\n%.600s", body)
	}
	if strings.Count(body, `<button type="button" class="btn btn-secondary" data-live-pause hidden>Pause updates</button>`) != 1 {
		t.Error("My reservations lacks the hidden Pause updates button")
	}
	if strings.Count(body, `id="live-status" role="status" aria-live="polite"`) != 1 {
		t.Error("My reservations lacks the polite live region")
	}
}

// quietRow is the row of namespace ns without a team on My reservations.
func quietRow(t *testing.T, body, ns string) string {
	t.Helper()
	row := regexp.MustCompile(`(?s)<section class="card card-quiet" id="` + ns + `">.*?</section>`).FindString(body)
	if row == "" {
		t.Fatalf("no quiet row for %s:\n%s", ns, mainContent(body))
	}
	return row
}

// Decision 44: a namespace without a team is listed after the ones with a
// team, as one quiet row: its name, the chip, the sentence with its link to
// the Help; no quota table, no Reserve action, no reservation section; the
// round 2 line about unlisted namespaces is gone. The Reserve form does not
// offer it and refuses a request for it with the same sentence.
func TestNamespacesListsANamespaceWithoutATeam(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := namespacesBody(t, s)
	wantInOrder(t, "namespaces", mainContent(body),
		`<section class="card" id="team-b">`, `<section class="card" id="team-c">`,
		`<section class="card card-quiet" id="other">`, `<h2>other</h2>`, `<span class="label">No team yet</span>`,
		textNoTeamYet, `href="/help#how-to-get-gpu-access"`)
	row := quietRow(t, body, "other")
	for _, no := range []string{`id="quota-other"`, "/assign?namespace=other", "Reservations", "Release", "<table"} {
		if strings.Contains(row, no) {
			t.Errorf("the quiet row has %q:\n%s", no, row)
		}
	}
	if strings.Contains(body, "Only namespaces with a team label are listed") {
		t.Error("the page still says that only labelled namespaces are listed")
	}
	if assign := s.do("GET", "/assign", "alice").Body.String(); strings.Contains(assign, `value="other"`) {
		t.Error("the Reserve form offers the namespace without a team")
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("other", "pool-a", "20Gi", "1h", ""), true)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), textNoTeamYet) {
		t.Errorf("a request for the namespace without a team: %d\n%s", rec.Code, textOf(mainContent(rec.Body.String())))
	}
}

// Decision 44: a user with no namespace with a team still gets the empty
// state, which now names the namespaces found without one.
func TestNamespacesEmptyStateNamesTheOnesWithoutATeam(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.sar.mu.Lock()
	s.sar.rules = append(s.sar.rules, rule{"mallory", "create", "", "pods", "", "other"}, rule{"mallory", "list", "", "pods", "", "plain"})
	s.sar.mu.Unlock()
	body := s.do("GET", "/namespaces", "mallory").Body.String()
	if !strings.Contains(body, "None of your namespaces has a team yet: other, plain") || strings.Contains(body, `<section class="card`) {
		t.Errorf("the empty state does not name the namespaces without a team:\n%s", textOf(mainContent(body)))
	}
}

// Decision 44: the page says when the cap of the listing cut the namespaces
// without a team.
func TestNamespacesSaysWhenTheCapWasHit(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	reader := s.srv.namespaces.reader.(*fakeReader)
	s.sar.mu.Lock()
	for i := range MaxReviewedNamespaces {
		name := fmt.Sprintf("sandbox-%03d", i)
		reader.namespaces = append(reader.namespaces, namespace(name, nil))
		s.sar.rules = append(s.sar.rules, rule{"alice", "create", "", "pods", "", name})
	}
	s.sar.mu.Unlock()
	want := fmt.Sprintf("Only %d namespaces were checked. One without a team may be missing.", MaxReviewedNamespaces)
	if body := namespacesBody(t, s); !strings.Contains(body, want) {
		t.Errorf("the page lacks %q:\n%s", want, textOf(mainContent(body)))
	}
}

// adminRows returns the row of reservation anchor on the Admin view and its
// detail panel.
func adminRows(t *testing.T, body, anchor string) string {
	t.Helper()
	start := strings.Index(body, `<tr id="`+anchor+`">`)
	if start < 0 {
		t.Fatalf("no row %s", anchor)
	}
	end := strings.Index(body[start:], "</dl></td></tr>")
	if end < 0 {
		t.Fatalf("no detail panel after %s", anchor)
	}
	return body[start : start+end]
}

// Decision 42: an approved Lifetime says its kind once (the chip), no
// duration, and "Expires: never"; nothing else about its end. The Admin view's
// row says never and its panel neither a duration nor a request state.
func TestApprovedLifetimeSaysItsEndOnce(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.kube.put(lifetimeRequest(s, "active", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "boss-admin"}, v1alpha1.ReasonLifetimeActive))
	block := assignmentOf(t, namespacesBody(t, s), "team-b", "active")
	if n := strings.Count(block, `never (Lifetime)</span>`); n != 1 {
		t.Errorf("the Lifetime chip shows %d times, want once:\n%s", n, block)
	}
	containsAll(t, "the approved Lifetime", block, `Ends</span><span class="timeline-when">never (Lifetime)</span>`)
	for _, not := range []string{"not set yet", "</time>, for ", "never expires"} {
		if strings.Contains(block, not) {
			t.Errorf("the approved Lifetime says %q:\n%s", not, block)
		}
	}
	rows := adminRows(t, s.do(http.MethodGet, "/admin", "root").Body.String(), "team-b/active")
	containsAll(t, "the Admin row", rows, `<td class="nowrap">never</td>`)
	// Neither a Duration nor a Renew: it never ends (decision 42).
	for _, not := range []string{"<dt>Duration</dt>", "<dt>Lifetime request</dt>", "not set yet", "/renew"} {
		if strings.Contains(rows, not) {
			t.Errorf("the Admin view says %q of an approved Lifetime:\n%s", not, rows)
		}
	}
}

// TestNamespacesShowOverCreationLimit (decision 32): the portal adds no check
// of its own; a reservation the controller refused for the churn limit shows
// the Failed chip and the condition's message on My reservations and in the
// API JSON.
func TestNamespacesShowOverCreationLimit(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	msg := "namespace team-b created 30 reservations in the last hour; the limit set by the administrator is 30 per hour; try again after 2026-12-03 15:08 UTC"
	ga := reservedAssignment("team-b", "churned", now, now.Add(time.Hour))
	ga.Status.Phase, ga.Status.Device, ga.Status.ClaimName, ga.Status.ExpiresAt, ga.Status.Consumers =
		v1alpha1.PhaseFailed, "", "", nil, nil
	ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse,
		Reason: v1alpha1.ReasonOverCreationLimit, Message: msg}}
	s.kube.put(ga)
	block := assignmentOf(t, namespacesBody(t, s), "team-b", "churned")
	// The message, never the reason code (decision 42).
	for _, w := range []string{`<span class="label label-red">Refused</span>`, timesMarked(msg)} {
		if !strings.Contains(block, w) {
			t.Errorf("My reservations lacks %q:\n%s", w, block)
		}
	}
	rec := s.do("GET", "/api/v1/namespaces/team-b/assignments", "alice")
	var got NamespaceView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Assignments) != 1 {
		t.Fatalf("GET the API: %d %v %s", rec.Code, err, rec.Body.String())
	}
	if a := got.Assignments[0]; a.Phase != "Failed" || a.Reason != v1alpha1.ReasonOverCreationLimit || a.Message != msg {
		t.Errorf("API assignment %+v", a)
	}
}

// TestNamespacesLifetimeColumn (7k5): the team's quota table shows, per pool,
// the active Lifetime reservations' memory of the team's lifetime limit.
func TestNamespacesLifetimeColumn(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { q := qty("40Gi"); sp.LifetimeLimit = &q })
	active := lifetimeRequest(s, "active", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}, v1alpha1.ReasonLifetimeActive)
	s.invr.mu.Lock()
	s.invr.assignments = append(s.invr.assignments, *active)
	s.invr.mu.Unlock()
	body := namespacesBody(t, s)
	// F9 wording M15: the Lifetime use and limit in columns of their own.
	if card := cardOf(t, body, "team-b"); !strings.Contains(card, `<th scope="col" class="num">Lifetime used</th><th scope="col" class="num">Lifetime limit</th>`) {
		t.Error("the quota table has no lifetime columns")
	}
	if row := quotaRow(t, body, "team-b", "pool-a"); !strings.Contains(row, `<td class="num">20`+nb+`GB</td>`+"\n        "+`<td class="num">40`+nb+`GB</td>`) {
		t.Errorf("pool-a: %s", textOf(row))
	}
	// A lifetime limit of 0 reads "none allowed" (decision 37), not "0 of 0".
	if row := textOf(quotaRow(t, body, "team-b", "pool-b")); !strings.Contains(row, "none allowed") {
		t.Errorf("pool-b: %s", row)
	}
}

// TestRenewProposalKeepsCurrentDuration (review Go M1): the Renew form never
// proposes less than the current spec.duration, so submitting it as it is
// never shortens a reservation (here a level without a default); when the
// level's maximum was lowered below the current duration, Renew is not
// offered and the page says why. (7k5: Extend replaces Renew on My
// namespaces; the Admin view keeps Renew, whose proposal is checked there.)
func TestRenewProposalKeepsCurrentDuration(t *testing.T) {
	t.Parallel()
	t.Run("no default", func(t *testing.T) {
		t.Parallel()
		s := newAdminServer(t)
		now := s.clk.Now()
		s.kube.mu.Lock()
		delete(s.kube.params.Data, "timedDefault.default")
		s.kube.mu.Unlock()
		s.kube.put(reservedAssignment("team-b", "long", now.Add(-time.Hour), now.Add(47*time.Hour))) // 48h
		body := s.do("GET", "/admin", "root").Body.String()
		if !strings.Contains(body, `action="/admin/assignments/team-b/long/renew"`) || !strings.Contains(body, `name="duration" value="2 days"`) {
			t.Errorf("the Renew form does not propose the current 48h as 2 days:\n%s", body)
		}
	})
	t.Run("maximum lowered", func(t *testing.T) {
		t.Parallel()
		s := newTestServer(t)
		now := s.clk.Now()
		s.kube.mu.Lock()
		s.kube.namespaces["team-b"].Labels[teams.DefaultLevelKey] = "gold" // at most 12h
		s.kube.mu.Unlock()
		s.kube.put(reservedAssignment("team-b", "over", now.Add(-time.Hour), now.Add(19*time.Hour))) // 20h
		body := s.do("GET", "/namespaces", "alice").Body.String()
		if strings.Contains(body, `action="/namespaces/team-b/assignments/over/extend"`) {
			t.Error("Extend is offered above the lowered maximum")
		}
		if want := "Your level&#39;s maximum was lowered. It keeps its end date; you cannot add days."; !strings.Contains(body, want) {
			t.Errorf("the page lacks %q:\n%s", want, body)
		}
	})
}

// TestNamespacesPageReadsOncePerRequest: the API calls of My reservations do
// not grow with the number of the user's namespaces, and every namespace is
// still shown with its assignments.
func TestNamespacesPageReadsOncePerRequest(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	const extra = 30
	s.sar.mu.Lock()
	reader := s.srv.namespaces.reader.(*fakeReader)
	reader.mu.Lock()
	for i := range extra {
		ns := fmt.Sprintf("many-%02d", i)
		reader.namespaces = append(reader.namespaces, namespace(ns, teamed(ns)))
		s.kube.mu.Lock()
		s.kube.namespaces[ns] = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: teamed(ns)}}
		s.kube.mu.Unlock()
		s.sar.rules = append(s.sar.rules,
			rule{"alice", "list", "", "pods", "", ns},
			rule{"alice", "list", "opengpuaas.io", "gpureservations", "", ns})
		s.kube.put(reservedAssignment(ns, "mine", now.Add(-time.Hour), now.Add(5*time.Hour)))
	}
	reader.mu.Unlock()
	s.sar.mu.Unlock()
	// The maximum of a namespace's level is read from the namespace object
	// (its level label) and the policy parameters (the annotation of 0.1 is
	// gone: decision 25).
	s.kube.mu.Lock()
	s.kube.namespaces["many-00"].Labels[teams.DefaultLevelKey] = "gold"
	s.kube.params.Data["timedDefault.gold"], s.kube.params.Data["timedMaximum.gold"] = "90m", "90m"
	s.kube.mu.Unlock()

	// The keys and the user's namespaces are cached across requests: warm
	// them, so that the counts are those of one request.
	if rec := s.do("GET", "/namespaces", "alice"); rec.Code != http.StatusOK {
		t.Fatalf("GET /namespaces: %d %s", rec.Code, rec.Body.String())
	}
	lists0, gets0 := s.kube.apiCalls()
	params0 := s.kube.paramReads()
	s.kube.mu.Lock()
	histories0 := len(s.kube.historyGets)
	s.kube.mu.Unlock()
	rec := s.do("GET", "/namespaces", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /namespaces: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for i := range extra {
		for _, want := range []string{fmt.Sprintf(`<section class="card" id="many-%02d">`, i), fmt.Sprintf(`id="many-%02d/mine"`, i)} {
			if !strings.Contains(body, want) {
				t.Fatalf("page lacks %q", want)
			}
		}
	}
	// team-b is writable and has a team: the page shows both.
	if !strings.Contains(body, `id="team-b"`) || !strings.Contains(body, `id="quota-team-b"`) {
		t.Error("the page lost team-b or its quota")
	}
	if !strings.Contains(body, `<span class="label">Up to 1h30m</span>`) {
		t.Error("the page lost the namespace's own maximum duration")
	}
	s.kube.mu.Lock()
	for _, o := range s.kube.listOpts[lists0:] {
		if o.LabelSelector != nil {
			t.Errorf("a list filtered by label %v: the annotations of the user's namespaces must not depend on it", o.LabelSelector)
		}
	}
	s.kube.mu.Unlock()
	lists1, gets1 := s.kube.apiCalls()
	s.kube.mu.Lock()
	histories := len(s.kube.historyGets) - histories0
	s.kube.mu.Unlock()
	// One list of the namespaces, one of the assignments, one of the GPUTeams.
	if lists := lists1 - lists0; lists > 3 {
		t.Errorf("GET /namespaces made %d lists for %d namespaces, want at most 3", lists, extra+2)
	}
	// The usage histories are one Get per reservation shown that holds a
	// GPU, bounded by historyGetMax (TestNamespacesUsageChartsBounded); the
	// rest is one Get, whatever the namespaces.
	if histories > historyGetMax {
		t.Errorf("GET /namespaces read %d usage histories, want at most %d", histories, historyGetMax)
	}
	if gets := gets1 - gets0 - histories; gets > 1 {
		t.Errorf("GET /namespaces made %d gets for %d namespaces, want at most 1 (the policy parameters)", gets, extra+2)
	}
	if n := s.kube.paramReads() - params0; n != 1 {
		t.Errorf("GET /namespaces read the policy parameters %d times, want 1", n)
	}
}

// TestNamespacesShowWholeCards: a reservation of whole cards shows its card
// count where a slice shows its size, on the page and in the API.
func TestNamespacesShowWholeCards(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	ga := reservedAssignment("team-b", "two-cards", now.Add(-time.Hour), now.Add(5*time.Hour))
	two := int32(2)
	ga.Spec.Memory, ga.Spec.Cards = nil, &two
	s.kube.put(ga)
	body := s.do("GET", "/namespaces", "alice").Body.String()
	if !regexp.MustCompile(`<p class="card-line">[^<]*2 whole cards`).MatchString(body) {
		t.Errorf("the page does not show the cards:\n%s", mainContent(body))
	}
	api := s.do("GET", "/api/v1/namespaces/team-b/assignments", "alice").Body.String()
	if !strings.Contains(api, `"cards":2`) {
		t.Errorf("the API does not give the cards: %s", api)
	}
}

// TestNamespacesPageFewNamespaces: a user with few namespaces costs one get
// of each namespace and one list of its assignments, not the cluster-wide
// lists, and one list of the GPUTeams; the single-namespace API costs one
// namespace.
func TestNamespacesPageFewNamespaces(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, path := range []string{"/namespaces", "/api/v1/namespaces/team-b/assignments"} {
		if rec := s.do("GET", path, "alice"); rec.Code != http.StatusOK { // warms the caches
			t.Fatalf("GET %s: %d", path, rec.Code)
		}
	}
	for _, tc := range []struct {
		path        string
		lists, gets int
	}{
		// alice has team-b and team-c, and may list the assignments of both:
		// the namespaces (and "other", without a team: its quiet row lists
		// what it still holds, decision 44) and the policy parameters, an
		// assignment list each and the list of the GPUTeams.
		{"/namespaces", 3, 4},
		// The namespace, the policy parameters; its assignments.
		{"/api/v1/namespaces/team-b/assignments", 1, 2},
	} {
		lists0, gets0 := s.kube.apiCalls()
		if rec := s.do("GET", tc.path, "alice"); rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", tc.path, rec.Code)
		}
		lists1, gets1 := s.kube.apiCalls()
		if lists, gets := lists1-lists0, gets1-gets0; lists != tc.lists || gets != tc.gets {
			t.Errorf("GET %s made %d lists and %d gets, want %d and %d", tc.path, lists, gets, tc.lists, tc.gets)
		}
	}
}

// addUserNamespaces gives alice n more namespaces, each with a team and
// an assignment "res-NN"; alice may list the assignments in all but the
// first.
func addUserNamespaces(s testServer, n int) (names []string) {
	now := s.clk.Now()
	s.sar.mu.Lock()
	defer s.sar.mu.Unlock()
	reader := s.srv.namespaces.reader.(*fakeReader)
	reader.mu.Lock()
	defer reader.mu.Unlock()
	for i := range n {
		ns := fmt.Sprintf("tt-%02d", i)
		names = append(names, ns)
		reader.namespaces = append(reader.namespaces, namespace(ns, teamed(ns)))
		s.kube.mu.Lock()
		s.kube.namespaces[ns] = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: teamed(ns)}}
		s.kube.mu.Unlock()
		s.sar.rules = append(s.sar.rules, rule{"alice", "list", "", "pods", "", ns})
		if i > 0 {
			s.sar.rules = append(s.sar.rules, rule{"alice", "list", "opengpuaas.io", "gpureservations", "", ns})
		}
		s.kube.put(reservedAssignment(ns, fmt.Sprintf("res-%02d", i), now.Add(-time.Hour), now.Add(5*time.Hour)))
	}
	return names
}

// TestNamespacesPageListFailures: a failed assignment list shows its problem
// on the namespaces whose
// assignments the user may list only, and a namespace whose assignments the
// user may not list shows none of them; with few namespaces and with many.
func TestNamespacesPageListFailures(t *testing.T) {
	t.Parallel()
	const (
		assignmentsProblem = "The reservations of this namespace cannot be read now."
	)
	for _, extra := range []int{2, 10} {
		for _, tc := range []struct {
			name                    string
			reservedErr             error
			wantAssignmentsProblems int
		}{
			// team-b and team-c, and the extra ones; the first extra one is
			// not listable.
			{name: "no failure"},
			{name: "assignment list fails", reservedErr: errors.New("assignment boom"), wantAssignmentsProblems: extra + 1},
		} {
			t.Run(fmt.Sprintf("%d namespaces, %s", extra, tc.name), func(t *testing.T) {
				t.Parallel()
				s := newTestServer(t)
				addUserNamespaces(s, extra)
				s.kube.mu.Lock()
				s.kube.reservationsListErr = tc.reservedErr
				s.kube.mu.Unlock()
				rec := s.do("GET", "/namespaces", "alice")
				if rec.Code != http.StatusOK {
					t.Fatalf("GET /namespaces: %d", rec.Code)
				}
				body := rec.Body.String()
				if n := strings.Count(body, assignmentsProblem); n != tc.wantAssignmentsProblems {
					t.Errorf("%d assignment problems, want %d", n, tc.wantAssignmentsProblems)
				}
				if strings.Contains(body, "tt-00/res-00") {
					t.Error("the assignment of a namespace the user may not list is shown")
				}
				if tc.reservedErr == nil && !strings.Contains(body, `id="tt-01/res-01"`) {
					t.Error("the assignment of a listable namespace is missing")
				}
			})
		}
	}
}

// TestNamespacesPageIsRateLimited (audit P-9): the page makes up to 32 usage
// history reads and two reads for each namespace, so past
// NamespacesReadRateLimit loads in a minute an identity gets 429 with
// Retry-After, another identity does not, and the limit refills.
func TestNamespacesPageIsRateLimited(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for i := range NamespacesReadRateLimit {
		if rec := s.do("GET", "/namespaces", "alice"); rec.Code != http.StatusOK {
			t.Fatalf("load %d: %d", i, rec.Code)
		}
	}
	rec := s.do("GET", "/namespaces", "alice")
	after := rec.Header().Get("Retry-After")
	if rec.Code != http.StatusTooManyRequests || after == "" {
		t.Errorf("load %d: %d, want 429 with Retry-After", NamespacesReadRateLimit+1, rec.Code)
	}
	// The header and the words agree: one token comes back after that long.
	if want := "Too many reloads. Wait " + after + " seconds and try again."; !strings.Contains(textOf(mainContent(rec.Body.String())), want) {
		t.Errorf("Retry-After %q, the page says:\n%s\nwant %q", after, textOf(mainContent(rec.Body.String())), want)
	}
	if rec := s.do("GET", "/namespaces", "root"); rec.Code != http.StatusOK {
		t.Errorf("another identity: %d", rec.Code)
	}
	s.clk.Advance(time.Minute)
	if rec := s.do("GET", "/namespaces", "alice"); rec.Code != http.StatusOK {
		t.Errorf("a minute later: %d", rec.Code)
	}
}

// TestNamespacesPageManyReadsAreShared: above namespaceGetMax the
// cluster-wide lists are reused for a short while by every page, so two loads
// make one set of lists; a write, or the end of the time, drops them.
func TestNamespacesPageManyReadsAreShared(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	addUserNamespaces(s, namespaceGetMax+2)
	load := func() int {
		t.Helper()
		lists0, _ := s.kube.apiCalls()
		if rec := s.do("GET", "/namespaces", "alice"); rec.Code != http.StatusOK {
			t.Fatalf("GET /namespaces: %d", rec.Code)
		}
		lists1, _ := s.kube.apiCalls()
		return lists1 - lists0
	}
	// 3, and the billing records of this month and the last for Past
	// reservations (step 11g), kept by the billing month cache.
	if n := load(); n != 5 {
		t.Fatalf("the first load made %d lists, want 5", n)
	}
	// The list of the GPUTeams is the one read of each page.
	if n := load(); n != 1 {
		t.Errorf("a second load within the time made %d lists, want 1", n)
	}
	s.clk.Advance(s.srv.cfg.SARCacheTTL + time.Second)
	if n := load(); n != 3 {
		t.Errorf("a load after the time made %d lists, want 3", n)
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20480Mi", "2h", "fresh-gpu"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /assign: %d %s", rec.Code, rec.Body.String())
	}
	if n := load(); n != 3 {
		t.Errorf("a load after a write made %d lists, want 3", n)
	}
	if body := s.do("GET", "/namespaces", "alice").Body.String(); !strings.Contains(body, `id="team-b/fresh-gpu"`) {
		t.Error("the page does not show the assignment just made")
	}
}

// TestAssignReadsPolicyParametersOnce: a write that shows the form again or
// creates the assignment reads the parameters, the namespace and the GPUTeams
// once: the fresh team check and the form share what it read.
func TestAssignReadsPolicyParametersOnce(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	params0 := s.kube.paramReads()
	_, gets0 := s.kube.apiCalls()
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20480Mi", "2h", "my-gpu"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /assign: %d %s", rec.Code, rec.Body.String())
	}
	if n := s.kube.paramReads() - params0; n != 1 {
		t.Errorf("POST /assign read the policy parameters %d times, want 1", n)
	}
	// The parameters, the namespace and the pool, for its price: no other Get.
	if _, gets1 := s.kube.apiCalls(); gets1-gets0 != 3 {
		t.Errorf("POST /assign made %d gets, want 3", gets1-gets0)
	}
	s.kube.mu.Lock()
	teamLists := s.kube.listKinds["*v1alpha1.GPUTeamList/"]
	s.kube.mu.Unlock()
	if teamLists != 1 {
		t.Errorf("POST /assign listed the GPUTeams %d times, want 1", teamLists)
	}
}

// TestEndsInChip (step 10a, decision 37): the time left is said with the end
// date only while Reserved with less than 3 days left ("Ends <date>, in
// 2 d 4 h" on My reservations, nothing more in the Admin table), and becomes an
// amber chip "in 6 min" on both when less than 25 % of the reservation's own
// span is left; no "Ends in" chip any more (each fact once); a New
// or Pending reservation is never "expiring". The API's expiring keeps its
// one-hour window but is false unless Reserved.
func TestEndsInChip(t *testing.T) {
	t.Parallel()
	const name = "res"
	tests := []struct {
		name             string
		phase            v1alpha1.GPUReservationPhase
		created, expires time.Duration // from now
		chip             string        // the time left, "" for none
		soon             bool          // said as an amber chip
		apiExpiring      bool
		releasing        bool // released by its user: DeletionTimestamp set
		lifetime         bool // an active Lifetime, with no expiresAt
	}{
		{name: "new 30 min reservation pending", phase: v1alpha1.PhasePending, expires: 30 * time.Minute},
		{name: "new 30 min reservation without a phase", phase: "", expires: 30 * time.Minute},
		{name: "reserved with 2 days left", phase: v1alpha1.PhaseReserved, created: -24 * time.Hour, expires: 52 * time.Hour,
			chip: "2 d 4 h"},
		{name: "reserved new 2 hour reservation", phase: v1alpha1.PhaseReserved, created: -time.Minute, expires: 119 * time.Minute,
			chip: "1 h 59 min"},
		{name: "reserved with 10 percent of a 1 hour span left", phase: v1alpha1.PhaseReserved, created: -54 * time.Minute, expires: 6 * time.Minute,
			chip: "6 min", soon: true, apiExpiring: true},
		{name: "reserved with 30 min of a 10 hour span left", phase: v1alpha1.PhaseReserved, created: -570 * time.Minute, expires: 30 * time.Minute,
			chip: "30 min", soon: true, apiExpiring: true},
		{name: "reserved with a third of its span left", phase: v1alpha1.PhaseReserved, created: -time.Hour, expires: 30 * time.Minute,
			chip: "30 min", apiExpiring: true},
		{name: "reserved with 5 days left", phase: v1alpha1.PhaseReserved, created: -time.Hour, expires: 5 * 24 * time.Hour},
		// The API's expiring follows the phase only (O3).
		{name: "reserved and being released", phase: v1alpha1.PhaseReserved, created: -time.Hour, expires: 30 * time.Minute,
			releasing: true, apiExpiring: true},
		{name: "reserved past its expiry", phase: v1alpha1.PhaseReserved, created: -2 * time.Hour, expires: -time.Minute},
		{name: "active lifetime", phase: v1alpha1.PhaseReserved, created: -time.Hour, expires: 30 * time.Minute, lifetime: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newAdminServer(t)
			now := s.clk.Now()
			ga := reservedAssignment("team-b", name, now.Add(tt.created), now.Add(tt.expires))
			ga.Status.Phase = tt.phase
			if tt.releasing {
				ga.DeletionTimestamp = &metav1.Time{Time: now}
				ga.Finalizers = []string{"opengpuaas.io/release"}
			}
			if tt.lifetime {
				ga.Spec.Kind, ga.Spec.Approval = v1alpha1.KindLifetime, &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}
				ga.Status.ExpiresAt = nil
				ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionLifetime, Status: metav1.ConditionTrue,
					Reason: v1alpha1.ReasonLifetimeActive, Message: "active"})
			}
			s.kube.put(ga)

			page := assignmentOf(t, s.do("GET", "/namespaces", "alice").Body.String(), "team-b", name)
			admin := s.do("GET", "/admin", "root").Body.String()
			start := strings.Index(admin, `<tr id="team-b/`+name+`">`)
			if start < 0 {
				t.Fatal("no row on the Admin page")
			}
			row := admin[start:]
			end := strings.Index(row, "</tr>")
			if end < 0 {
				t.Fatal("the Admin row has no end")
			}
			row = row[:end]
			amber := `<span class="label label-yellow">in ` + tt.chip + `</span>`
			for where, html := range map[string]string{"My reservations": page, "Admin": row} {
				if strings.Contains(html, "expiring") || strings.Contains(html, "Ends in") {
					t.Errorf("%s shows \"expiring\" or an \"Ends in\" chip", where)
				}
			}
			// Admin keeps its amber chip; My reservations turns the Ends step
			// amber and says the time left in it, as a step, not a chip.
			if tt.soon != strings.Contains(row, amber) {
				t.Errorf("Admin: the amber chip %s shown %v, want %v", amber, !tt.soon, tt.soon)
			}
			if strings.Contains(page, amber) {
				t.Errorf("My reservations shows the chip %s, not a step", amber)
			}
			if warned := strings.Contains(page, "timeline-warn"); warned != tt.soon {
				t.Errorf("My reservations turns a step amber: %v, want %v", warned, tt.soon)
			}
			if said := strings.Contains(page, ", in "+tt.chip+"</span>"); said != (tt.chip != "") {
				t.Errorf("My reservations says the time left %q: %v", tt.chip, said)
			}

			rec := s.do("GET", "/api/v1/namespaces/team-b/assignments", "alice")
			var got NamespaceView
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Assignments) != 1 {
				t.Fatalf("API: %v %s", err, rec.Body.String())
			}
			if got.Assignments[0].Expiring != tt.apiExpiring {
				t.Errorf("API expiring = %t, want %t", got.Assignments[0].Expiring, tt.apiExpiring)
			}
		})
	}
}

// TestStatusChip (step 10d): the title row of each reservation on My
// namespaces carries one status chip, its word and colour from the phase, the
// queue and the deletion; an expired one is the red "Expired" of 10a,
// capitalised like the others (decision 37). A
// Lifetime request awaiting approval shows its phase like any Timed one
// (decision 28). The API is unchanged.
func TestStatusChip(t *testing.T) {
	t.Parallel()
	const name = "res"
	chip := func(icon, class, word string) string {
		return `<span class="status status-` + icon + `"><span class="` + class + `">` + word + `</span></span>`
	}
	tests := []struct {
		name     string
		phase    v1alpha1.GPUReservationPhase
		reason   string // of the Reserved condition
		expires  time.Duration
		deleting bool
		request  bool // a Lifetime request awaiting approval
		expected string
	}{
		{name: "no phase yet", expected: chip("in-progress", "label label-blue", "Waiting")},
		{name: "pending", phase: v1alpha1.PhasePending, reason: v1alpha1.ReasonWaitingForAllocation, expected: chip("in-progress", "label label-blue", "Waiting")},
		{name: "queued", phase: v1alpha1.PhasePending, reason: v1alpha1.ReasonQueued, expected: chip("in-progress", "label label-blue", "Waiting")},
		{name: "reserved", phase: v1alpha1.PhaseReserved, expected: chip("ok", "label label-green", "Ready")},
		{name: "releasing", phase: v1alpha1.PhaseReleasing, expected: chip("in-progress", "label", "Releasing")},
		{name: "reserved and being released", phase: v1alpha1.PhaseReserved, deleting: true, expected: chip("in-progress", "label", "Releasing")},
		{name: "expired", phase: v1alpha1.PhaseExpired, expires: -2 * time.Hour, expected: chip("error-circle-o", "label label-red", "Ending")},
		{name: "reserved past its expiry", phase: v1alpha1.PhaseReserved, expires: -time.Minute, expected: chip("error-circle-o", "label label-red", "Ending")},
		// F9 wording (owner's rule): Refused for a request the controller
		// denied, Failed for a real failure (a name conflict).
		{name: "refused", phase: v1alpha1.PhaseFailed, reason: v1alpha1.ReasonRejected, expected: chip("warning-triangle", "label label-red", "Refused")},
		{name: "refused over quota", phase: v1alpha1.PhaseFailed, reason: v1alpha1.ReasonOverQuota, expected: chip("warning-triangle", "label label-red", "Refused")},
		{name: "failed on a name conflict", phase: v1alpha1.PhaseFailed, reason: v1alpha1.ReasonNameConflict, expected: chip("warning-triangle", "label label-red", "Failed")},
		{name: "lifetime request awaiting approval", phase: v1alpha1.PhaseReserved, request: true, expected: chip("ok", "label label-green", "Ready")},
		{name: "lifetime request awaiting approval pending", phase: v1alpha1.PhasePending, request: true, expected: chip("in-progress", "label label-blue", "Waiting")},
		// The order: releasing, failed, expired, queued.
		{name: "failed and being released", phase: v1alpha1.PhaseFailed, reason: v1alpha1.ReasonRejected, deleting: true, expected: chip("in-progress", "label", "Releasing")},
		{name: "refused past its expiry", phase: v1alpha1.PhaseFailed, reason: v1alpha1.ReasonRejected, expires: -time.Minute, expected: chip("warning-triangle", "label label-red", "Refused")},
		{name: "queued without a phase", reason: v1alpha1.ReasonQueued, expected: chip("in-progress", "label label-blue", "Waiting")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			now := s.clk.Now()
			expires := cmp.Or(tt.expires, 5*time.Hour)
			ga := reservedAssignment("team-b", name, now.Add(-3*time.Hour), now.Add(expires))
			if tt.request {
				ga = lifetimeRequest(s, name, nil, v1alpha1.ReasonAwaitingApproval)
			}
			ga.Status.Phase = tt.phase
			if tt.reason != "" {
				ga.Status.Conditions[0].Status, ga.Status.Conditions[0].Reason = metav1.ConditionFalse, tt.reason
			}
			if tt.deleting {
				ga.DeletionTimestamp = &metav1.Time{Time: now}
				ga.Finalizers = []string{"opengpuaas.io/release"}
			}
			s.kube.put(ga)

			block := assignmentOf(t, s.do("GET", "/namespaces", "alice").Body.String(), "team-b", name)
			if !strings.Contains(block, tt.expected) {
				t.Errorf("lacks %s:\n%s", tt.expected, block)
			}
			if n := strings.Count(block, `<span class="status `); n != 1 {
				t.Errorf("%d status chips, want 1", n)
			}
			rest := strings.Replace(block, tt.expected, "", 1)
			for _, old := range []string{"being released</span>", `<span class="label label-blue">` + string(tt.phase) + `</span>`} {
				if tt.phase != "" && strings.Contains(rest, old) {
					t.Errorf("the old label %s is still there", old)
				}
			}

			var api struct {
				Assignments []map[string]any `json:"assignments"`
			}
			rec := s.do("GET", "/api/v1/namespaces/team-b/assignments", "alice")
			if err := json.Unmarshal(rec.Body.Bytes(), &api); err != nil || len(api.Assignments) != 1 {
				t.Fatalf("API: %v %s", err, rec.Body.String())
			}
			if _, ok := api.Assignments[0]["name"]; !ok {
				t.Fatalf("the API reservation has no name: %v", api.Assignments[0])
			}
			for _, key := range []string{"Status", "StatusClass", "StatusIcon"} {
				if _, ok := api.Assignments[0][key]; ok {
					t.Errorf("the API carries the page's %s: %v", key, api.Assignments[0])
				}
			}
		})
	}
}

// TestFailedOffersRequestAgain: a Failed reservation carries one "Request
// again" link to the request form, pre-filled from it with the query
// parameters the form already reads (namespace, pool, size or cards, days);
// no other state offers it.
func TestFailedOffersRequestAgain(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	failed := reservedAssignment("team-b", "failed", now.Add(-time.Hour), now.Add(71*time.Hour))
	failed.Status.Phase = v1alpha1.PhaseFailed
	s.kube.put(failed)
	s.kube.put(reservedAssignment("team-b", "fine", now.Add(-time.Hour), now.Add(71*time.Hour)))
	body := namespacesBody(t, s)

	const link = `<a href="/assign?days=3&amp;namespace=team-b&amp;pool=pool-a&amp;size=20Gi">Request again</a>`
	if block := assignmentOf(t, body, "team-b", "failed"); strings.Count(block, link) != 1 {
		t.Errorf("the failed reservation lacks once %s:\n%s", link, block)
	}
	if block := assignmentOf(t, body, "team-b", "fine"); strings.Contains(block, "Request again") {
		t.Errorf("a reservation that did not fail offers Request again:\n%s", block)
	}

	// The form reads every parameter of the link.
	form := s.do("GET", "/assign?days=3&namespace=team-b&pool=pool-a&size=20Gi", "alice").Body.String()
	for _, want := range []string{`name="namespace" value="team-b"`, `<option value="pool-a/20Gi" selected>`, `name="days" value="3"`} {
		if !strings.Contains(form, want) {
			t.Errorf("the form opened by Request again lacks %s:\n%s", want, mainContent(form))
		}
	}
}

// userWords are the words of the administrator's vocabulary that the pages a
// user acts on do not use: the request form and My reservations (the wording
// proposal, section 3). F9 wording Q1: one word per thing, "pool", never
// "GPU type"; a level is named where the user must ask for one. Raw names,
// shown under "Technical details", are not words.
var userWords = regexp.MustCompile(`(?i)\b(GPU types?|MIG|quota|cap|team label|service level)\b`)

// accessLevel is the one use of "level" the user pages keep: the name of the
// namespace's service level, "access level", beside "GPU access withdrawn".
var accessLevel = regexp.MustCompile(`(?i)access level`)

// TestUserPagesUseNoAdminWords: the request form, in every state it shows a
// pool, and My reservations say pool, access level and limit, never GPU type,
// MIG, quota, service level or team label.
func TestUserPagesUseNoAdminWords(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	levelPool(s) // pool-b opens at a higher level than team-b has
	setTeamPool(s, func(_ *v1alpha1.GPUTeamSpec, p *v1alpha1.TeamPool) {
		p.NamespaceCaps = []v1alpha1.NamespaceCap{{Namespace: "team-b", Memory: qty("30Gi")}}
	}) // a namespace cap shows
	now := s.clk.Now()
	failed := reservedAssignment("team-b", "failed", now.Add(-time.Hour), now.Add(71*time.Hour))
	failed.Status.Phase = v1alpha1.PhaseFailed
	s.kube.put(failed)
	for _, path := range []string{"/assign?namespace=team-b", "/assign?namespace=team-b&pool=pool-a", "/assign?namespace=team-b&pool=pool-b", "/assign?namespace=team-b&pool=pool-a&reserved=failed&joined=yes", "/namespaces"} {
		text := textOf(mainContent(s.do("GET", path, "alice").Body.String()))
		text = accessLevel.ReplaceAllString(regexp.MustCompile(`pool-[a-z0-9]+`).ReplaceAllString(text, ""), "")
		if w := userWords.FindString(text); w != "" {
			t.Errorf("%s says %q:\n%s", path, w, text)
		}
	}
}

// TestFreeingNamesThePodsHoldingIt: a reservation being released says Freeing
// the GPU and names the pods that still use it.
func TestFreeingNamesThePodsHoldingIt(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	going := reservedAssignment("team-b", "going", now.Add(-time.Hour), now.Add(23*time.Hour))
	going.Status.Phase = v1alpha1.PhaseReleasing
	s.kube.put(going)
	block := textOf(assignmentOf(t, namespacesBody(t, s), "team-b", "going"))
	if want := "The GPU is free once these pods stop: pod-1, pod-2."; !strings.Contains(block, want) {
		t.Errorf("the row lacks %q:\n%s", want, block)
	}
}

// TestAssignmentTitleRow (step 10d): the title row reads name (monospace),
// status chip, kind, Lifetime chip, the end date with the time left (decision
// 37: said once), usage.
func TestAssignmentTitleRow(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	usageFixture(s)
	block := assignmentOf(t, namespacesBody(t, s), "team-b", "pending")
	row, _, ok := strings.Cut(block, "</div>")
	if !ok {
		t.Fatalf("no title row:\n%s", block)
	}
	// One chip in the title row (the status word); the kind, the Lifetime
	// request, the end and the idle state moved into the timeline and the line
	// under it (proposal PR 6).
	if n := strings.Count(row, `<span class="label`); n != 1 {
		t.Errorf("%d chips in the title row, want the status chip only:\n%s", n, row)
	}
	last := -1
	for _, part := range []string{
		`<h4 class="reservation-name">pending</h4>`,
		`<span class="status status-ok"><span class="label label-green">Ready</span></span>`,
		`<ol class="timeline"`,
		`<span class="timeline-detail">Idle for 25 h</span>`,
		`<strong>Lifetime approval pending</strong>`,
	} {
		i := strings.Index(block, part)
		if i <= last {
			t.Fatalf("%s at %d, want after %d in the block:\n%s", part, i, last, block)
		}
		last = i
	}
}

// TestPodSnippetCopy (step 10d): "Use it in a pod" names its snippet by id
// and carries a Copy button, hidden until portal.js shows it.
func TestPodSnippetCopy(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "long", now.Add(-time.Hour), now.Add(23*time.Hour)))
	block := assignmentOf(t, s.do("GET", "/namespaces", "alice").Body.String(), "team-b", "long")
	for _, want := range []string{
		`<pre class="snippet" id="pod-team-b/long" tabindex="0">`,
		`<button type="button" class="btn btn-link" data-copy="pod-team-b/long" hidden>Copy</button>`,
	} {
		if !strings.Contains(block, want) {
			t.Errorf("lacks %s:\n%s", want, block)
		}
	}
}

func TestLeftText(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		left     time.Duration
		expected string
	}{
		{name: "under a minute", left: 59 * time.Second, expected: "< 1 min"},
		{name: "minutes", left: 6*time.Minute + 30*time.Second, expected: "6 min"},
		{name: "just under an hour", left: time.Hour - time.Second, expected: "59 min"},
		{name: "one hour", left: time.Hour, expected: "1 h"},
		{name: "hours and minutes", left: 119 * time.Minute, expected: "1 h 59 min"},
		{name: "just under a day", left: day - time.Second, expected: "23 h 59 min"},
		{name: "one day", left: day, expected: "1 d"},
		{name: "two days", left: 2 * day, expected: "2 d"},
		{name: "days and hours", left: 52 * time.Hour, expected: "2 d 4 h"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := leftText(tt.left); got != tt.expected {
				t.Errorf("leftText(%s) = %q, want %q", tt.left, got, tt.expected)
			}
		})
	}
}

// paramReads counts the reads of the policy parameters so far.
func (k *fakeKube) paramReads() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.paramGets
}

// TestNamespacesNoReservationEmptyState (decision 34): a namespace without
// a reservation shows an empty state with the old line as its title; its
// action reserves a GPU there only where the user can deploy.
func TestNamespacesNoReservationEmptyState(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/namespaces", "alice").Body.String()
	teamB, teamC, ok := strings.Cut(body, `<section class="card" id="team-c">`)
	if !ok {
		t.Fatalf("no card for team-c:\n%s", body)
	}
	title := `<h4 class="pf-v6-c-empty-state__title-text">No reservations yet</h4>`
	wantInOrder(t, "team-b, writable", teamB, `<section class="card" id="team-b">`, title,
		`<p>Your reservations in team-b show here.</p>`,
		`<a class="btn btn-primary" href="/assign?namespace=team-b">Reserve a GPU</a>`)
	wantInOrder(t, "team-c, read only", teamC, title,
		`<p>Your reservations in team-c show here.</p>`)
	if strings.Contains(teamC, "btn-primary") || strings.Contains(body, `<p class="muted">No reservation in this namespace.</p>`) {
		t.Error("the read-only namespace offers an action, or the old line stays")
	}
	// The tests (unit and e2e) cut a namespace's card at its first </section>.
	if strings.Contains(body, `<section class="pf-v6-c-empty-state">`) {
		t.Error("a section inside a namespace's card ends the card for the tests that cut it")
	}
	// One action per view: the empty state's button replaces the title's link.
	if strings.Contains(teamB, "Reserve here") {
		t.Error("team-b without a reservation shows both the title link and the empty state's button")
	}
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), now.Add(5*time.Hour)))
	if body := s.do("GET", "/namespaces", "alice").Body.String(); !strings.Contains(body, `<a href="/assign?namespace=team-b">Reserve here</a>`) {
		t.Error("team-b with a reservation lost the title link Reserve here")
	}
}

// Decision 72 (replaces decision 42's 30 s meta refresh): a reservation on a
// waiting list can wait for days; the page carries no meta refresh, only the
// Refresh link, the sentence and the Pause button.
func TestNamespacesWaitingHasNoMetaRefresh(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.kube.put(waitingAssignment(s, "queued", 2, 3))
	checkLiveAlternative(t, namespacesBody(t, s), `team-b%2fqueued`)
}

// Decision 50: a request waiting for its pool's driver to publish again
// recovers by itself; the page shows the live alternative, no meta refresh
// (decision 72).
func TestNamespacesNoDevicePublishedHasNoMetaRefresh(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	held := reservedAssignment("team-b", "node-down", now.Add(-time.Hour), now.Add(23*time.Hour))
	held.Status.Phase, held.Status.Consumers, held.Status.Device = v1alpha1.PhasePending, nil, ""
	held.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse,
		Reason: v1alpha1.ReasonNoDevicePublished, Message: "pool pool-b publishes no device right now"}}
	s.kube.put(held)
	checkLiveAlternative(t, namespacesBody(t, s), `team-b%2fnode-down`)
}

// Code review of decision 42: a Pending request that waits for an
// administrator (an unknown size, a mode mismatch, a pool nobody opened) is
// not in flight: the page does not refresh itself for ever, and the row
// does not promise an end "once it is placed".
func TestNamespacesDoNotRefreshForARequestHeldForAnAdministrator(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	held := reservedAssignment("team-b", "held-up", now.Add(-time.Hour), now.Add(23*time.Hour))
	held.Status.Phase, held.Status.Consumers, held.Status.Device = v1alpha1.PhasePending, nil, ""
	held.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse,
		Reason: v1alpha1.ReasonUnknownSize, Message: "no device of the pool has 20Gi"}}
	s.kube.put(held)
	body := namespacesBody(t, s)
	if strings.Contains(body, "http-equiv") || strings.Contains(body, "does not refresh by itself") || strings.Contains(body, "data-live-pause") {
		t.Error("a request held for an administrator carries the live note")
	}
	if block := assignmentOf(t, body, "team-b", "held-up"); strings.Contains(block, "set once it gets a GPU") {
		t.Errorf("the row promises a placement:\n%s", block)
	}
}

// Code review of decision 42: with less than a whole day left to the level's
// maximum, Extend is not offered and the row says why; the extension
// endpoint answers the same sentence.
func TestExtendSaysWhenLessThanADayIsLeft(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	now := s.clk.Now()
	nearly := reservedAssignment("team-b", "nearly", now.Add(-time.Hour), now.Add(149*time.Hour)) // 150 h of the 7-day maximum
	s.kube.put(nearly)
	const why = "Less than a day left to add (maximum 7 days)."
	block := assignmentOf(t, namespacesBody(t, s), "team-b", "nearly")
	if strings.Contains(block, "/extend") || !strings.Contains(block, why) || strings.Contains(block, "At the maximum") {
		t.Errorf("the row offers Extend, or does not say that less than a day is left:\n%s", block)
	}
	rec := s.postForm(t, "/namespaces/team-b/assignments/nearly/extend", "alice", extendForm(s.kube.get("team-b", "nearly"), "1"), true)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(html.UnescapeString(rec.Body.String()), why) {
		t.Errorf("extend by a day: %d %s", rec.Code, textOf(rec.Body.String()))
	}
}

// Round 5 of decision 42: a refusal is final; the row says so and offers
// no new request, while its end date stays (line 3 of the card, F15 b).
func TestNamespacesRefusedLifetimeIsFinal(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.kube.put(lifetimeRequest(s, "refused", &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "boss", Reason: "ask again in January"}, v1alpha1.ReasonApprovalRefused))
	block := assignmentOf(t, namespacesBody(t, s), "team-b", "refused")
	if !strings.Contains(block, "Reason: ask again in January. To ask again, make a new reservation.") ||
		strings.Contains(block, "/lifetime") || !regexp.MustCompile(`<p class="card-when"><time[^>]*>[^<]*</time> to <time`).MatchString(block) {
		t.Errorf("the refused row does not say the refusal is final, offers a request, or lost its end:\n%s", block)
	}
}

// Round 5 of decision 42: a device that is a whole card by the catalog's
// rule reads "1 whole card" on line 2 of the card (Pool and slice on Admin).
func TestWholeCardDeviceReadsCard(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	card := reservedAssignment("team-b", "whole", now.Add(-time.Hour), now.Add(23*time.Hour))
	card.Spec.Memory = sliceOf("80Gi")
	s.kube.put(card)
	if block := assignmentOf(t, namespacesBody(t, s), "team-b", "whole"); !regexp.MustCompile(`<p class="card-line">[^<]*1 whole card`).MatchString(block) || strings.Contains(block, "80"+nb+"GB slice") {
		t.Errorf("My reservations does not call the device a card:\n%s", block)
	}
	if row := adminMainRow(t, s.do(http.MethodGet, "/admin", "root").Body.String(), "team-b/whole"); !strings.Contains(row, `<td class="nowrap">SIM-A 80`+nb+`GB, 1 card</td>`) {
		t.Errorf("Admin does not call the device a card:\n%s", row)
	}
}

// Round 5 of decision 42: "Reserved <size>" and "No GPU use yet." are said
// on a Reserved row with or without figures, never on a Releasing one (F9
// wording M72: the size in a chip).
func TestReservedLineOnlyWhilePlaced(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "plain", now.Add(-time.Hour), now.Add(23*time.Hour)))
	going := reservedAssignment("team-b", "going", now.Add(-time.Hour), now.Add(23*time.Hour))
	going.Status.Phase = v1alpha1.PhaseReleasing
	s.kube.put(withUsage(going, v1alpha1.GPUReservationUsage{}, metav1.ConditionFalse))
	body := namespacesBody(t, s)
	const line = `<p><span class="label">Reserved 20 GB</span> No GPU use yet.</p>`
	if block := assignmentOf(t, body, "team-b", "plain"); !strings.Contains(block, line) {
		t.Errorf("a Reserved row without figures lacks %q:\n%s", line, block)
	}
	if block := assignmentOf(t, body, "team-b", "going"); strings.Contains(block, "Reserved 20") {
		t.Errorf("a Releasing row says %q:\n%s", line, block)
	}
}

// Round 5 of decision 42: the quota table says "0 GB" for a quota used up.
func TestQuotaRemainingZeroHasAUnit(t *testing.T) {
	t.Parallel()
	limit := resource.MustParse("40Gi")
	p := poolStanding{Access: pools.Access{Pool: "pool-a", Limit: &limit}, Used: resource.MustParse("40Gi")}
	if v := p.view("team-b"); v.Remaining != "0Gi" {
		t.Errorf("Remaining %q, want 0Gi", v.Remaining)
	}
}

// Round 8 of decision 42: an idle Timed row says when its release is
// expected while the controller has not published the date yet (it does so
// a lead before): idle since plus the release delay of the Settings.
func TestIdleRowSaysTheExpectedRelease(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	idle := reservedAssignment("team-b", "dozing", now.Add(-2*time.Hour), now.Add(70*time.Hour))
	s.kube.put(withUsage(idle, v1alpha1.GPUReservationUsage{IdleSince: at(s, -time.Hour)}, metav1.ConditionTrue))
	block := assignmentOf(t, namespacesBody(t, s), "team-b", "dozing")
	want := timesMarked("Release expected at " + now.Add(47*time.Hour).UTC().Format(timeFormat) + " unless the GPU is used.")
	if !strings.Contains(block, want) {
		t.Errorf("the idle row lacks %q:\n%s", want, block)
	}
	s.kube.mu.Lock()
	s.kube.params.Data[usage.ParamIdleRelease] = "Off"
	s.kube.mu.Unlock()
	if block := assignmentOf(t, namespacesBody(t, s), "team-b", "dozing"); strings.Contains(block, "Release expected") {
		t.Errorf("the idle row expects a release while the release is off:\n%s", block)
	}
}

// Decision 44, code review 13: a namespace that lost its team while holding
// reservations lists them in its quiet row, each with its status and
// Release only: no extend, no Lifetime, no quota.
func TestNamespaceWithoutATeamListsItsReservationsWithReleaseOnly(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.sar.mu.Lock()
	for _, verb := range []string{"list", "get", "delete"} {
		s.sar.rules = append(s.sar.rules, rule{"alice", verb, auth.APIGroup, "gpureservations", "", "other"})
	}
	s.sar.mu.Unlock()
	now := s.clk.Now()
	s.kube.put(reservedAssignment("other", "left", now.Add(-time.Hour), now.Add(5*time.Hour)))
	left := s.kube.get("other", "left")
	row := quietRow(t, namespacesBody(t, s), "other")
	wantInOrder(t, "quiet row", row, `<span class="label">No team yet</span>`, "left", "Ready",
		`href="/namespaces/other/assignments/left/release?uid=`+string(left.UID)+`"`)
	for _, no := range []string{`id="quota-other"`, "/extend", "/lifetime", "/assign?namespace=other", "<table"} {
		if strings.Contains(row, no) {
			t.Errorf("the quiet row has %q:\n%s", no, row)
		}
	}
	if rec := s.postForm(t, "/namespaces/other/assignments/left/release", "alice", releaseForm(left), true); rec.Code != http.StatusSeeOther || len(s.kube.deleted) != 1 {
		t.Errorf("release in the namespace without a team: %d, deleted %d", rec.Code, len(s.kube.deleted))
	}
}

// TestRequestAgainOnlyWhereTheFormTakesARequest: no link in a namespace the
// user only views, none in one without an access level (as "Assign a GPU
// here"), cards= for a request of whole cards.
func TestRequestAgainOnlyWhereTheFormTakesARequest(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	fail := func(ns, name string) *v1alpha1.GPUReservation {
		ga := reservedAssignment(ns, name, now.Add(-time.Hour), now.Add(71*time.Hour))
		ga.Status.Phase = v1alpha1.PhaseFailed
		return ga
	}
	cards := fail("team-b", "cards")
	two := int32(2)
	cards.Spec.Memory, cards.Spec.Cards = nil, &two
	s.kube.put(cards)
	s.kube.put(fail("team-c", "viewed"))
	body := namespacesBody(t, s)
	if block := assignmentOf(t, body, "team-b", "cards"); !strings.Contains(block, `<a href="/assign?cards=2&amp;days=3&amp;namespace=team-b&amp;pool=pool-a">Request again</a>`) {
		t.Errorf("whole cards: no Request again with cards=:\n%s", block)
	}
	if block := assignmentOf(t, body, "team-c", "viewed"); strings.Contains(block, "Request again") {
		t.Errorf("a namespace the user only views offers Request again:\n%s", block)
	}
	setLevel(s, "team-b", "")
	if block := assignmentOf(t, namespacesBody(t, s), "team-b", "cards"); strings.Contains(block, "Request again") {
		t.Errorf("a namespace without an access level offers Request again:\n%s", block)
	}
}

// TestWaitingRequestKeepsTheRenewalAndAnUnknownShape: a request held by a
// closed GPU type says the controller's facts in the user's words, with the
// renewal the controller holds back and the GPU type by its title, in the
// banner and in the Status line; a message of an unknown shape is shown as the
// controller wrote it, its pool by its title (decision 92).
func TestWaitingRequestKeepsTheRenewalAndAnUnknownShape(t *testing.T) {
	t.Parallel()
	const at = "2026-01-02T03:04:05Z"
	for _, tc := range []struct{ name, msg, want string }{
		{"known", fmt.Sprintf(pools.NotGrantedMessage, "pool-a", "team-b") + "; the request waits until an administrator grants it or marks it default" +
			"; renewal pending: spec.duration asks for an expiry at " + at + ", applied once the rule allows it",
			"Your team has no access to pool SIM-A 80 GB. It waits until an administrator gives access. " +
				"The new end 2 Jan 03:04 UTC applies once the rule allows it."}, // the page writes times as it shows them
		{"unknown", "pool pool-a has a problem nobody foresaw", "pool SIM-A 80 GB has a problem nobody foresaw"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			now := s.clk.Now()
			ga := reservedAssignment("team-b", "waiting", now, now.Add(time.Hour))
			ga.Status.Phase, ga.Status.Device, ga.Status.Team, ga.Status.ExpiresAt, ga.Status.Consumers = v1alpha1.PhasePending, "", "team-b", nil, nil
			ga.Status.Conditions = []metav1.Condition{
				{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonPoolNotOpen, Message: tc.msg},
				{Type: v1alpha1.ConditionPoolAccess, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonNotGranted, Message: tc.msg},
			}
			s.kube.put(ga)
			block := textOf(assignmentOf(t, namespacesBody(t, s), "team-b", "waiting"))
			// The banner and the Status line each carry it.
			if n := strings.Count(block, tc.want); n != 2 {
				t.Errorf("%d times %q, want 2:\n%s", n, tc.want, block)
			}
			if strings.Contains(block, "not open to this namespace") {
				t.Errorf("a cause the controller did not state:\n%s", block)
			}
		})
	}
}

// TestWaitingRequestWithoutAMessageSaysItFromTheReason: a request held by a
// closed GPU type whose condition has no message still gets its banner, from
// the reason, with the GPU type by its title.
func TestWaitingRequestWithoutAMessageSaysItFromTheReason(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, reason, want string }{
		{"switched off", v1alpha1.ReasonSwitchedOff,
			"Pool SIM-A 80 GB is switched off for your team. It waits until an administrator switches it on."},
		{"not granted", v1alpha1.ReasonNotGranted,
			"Your team has no access to pool SIM-A 80 GB. It waits until an administrator gives access."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			now := s.clk.Now()
			ga := reservedAssignment("team-b", "waiting", now, now.Add(time.Hour))
			ga.Status.Phase, ga.Status.Device, ga.Status.Team, ga.Status.ExpiresAt, ga.Status.Consumers = v1alpha1.PhasePending, "", "team-b", nil, nil
			ga.Status.Conditions = []metav1.Condition{
				{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonPoolNotOpen},
				{Type: v1alpha1.ConditionPoolAccess, Status: metav1.ConditionFalse, Reason: tc.reason},
			}
			s.kube.put(ga)
			if block := textOf(assignmentOf(t, namespacesBody(t, s), "team-b", "waiting")); !strings.Contains(block, tc.want) {
				t.Errorf("no banner %q:\n%s", tc.want, block)
			}
		})
	}
}

// timelineSteps reads the status timeline out of a reservation's block: one
// "Name|current|text" per step, in order. current is "now" for the step marked
// aria-current="step". Text is the inline text after the date.
func timelineSteps(t *testing.T, block string) []string {
	t.Helper()
	list := regexp.MustCompile(`(?s)<ol class="timeline"[^>]*>(.*?)</ol>`).FindStringSubmatch(block)
	if list == nil {
		t.Fatalf("no timeline:\n%s", block)
	}
	step := regexp.MustCompile(`<li class="timeline-step[^"]*"( aria-current="step")?><span class="timeline-name">([^<]*)</span><span class="timeline-when">(?:<time[^>]*>[^<]*</time>)?(?:, )?([^<]*)(?:<time[^>]*>[^<]*</time>)?</span>`)
	var out []string
	for _, m := range step.FindAllStringSubmatch(list[1], -1) {
		cur := ""
		if m[1] != "" {
			cur = "now"
		}
		out = append(out, m[2]+"|"+cur+"|"+m[3])
	}
	return out
}

// TestTimelinePerReservation (proposal PR 6): each reservation on My
// namespaces shows one ordered timeline, Requested, Waiting, GPU held, Ends,
// with the current step marked aria-current="step", and the facts the old
// chips gave (place in the list, time left, Lifetime never ends, the end of a
// reservation not placed yet) in its steps. No script: an <ol> of text. The
// Waiting step shows only while it waits or when it waited (F15 a): "held"
// waited a minute, the others that hold or held their GPU never said so.
func TestTimelinePerReservation(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	held := reservedAssignment("team-b", "held", now.Add(-time.Hour), now.Add(23*time.Hour))
	held.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-59 * time.Minute))
	s.kube.put(held)
	s.kube.put(reservedAssignment("team-b", "soon", now.Add(-time.Hour), now.Add(6*time.Minute)))
	s.kube.put(waitingAssignment(s, "queued", 2, 3))
	fresh := reservedAssignment("team-b", "fresh", now, now.Add(23*time.Hour))
	fresh.Status = v1alpha1.GPUReservationStatus{}
	s.kube.put(fresh)
	over := reservedAssignment("team-b", "over", now.Add(-48*time.Hour), now.Add(-time.Hour))
	over.Status.Phase = v1alpha1.PhaseExpired
	s.kube.put(over)
	going := reservedAssignment("team-b", "going", now.Add(-time.Hour), now.Add(23*time.Hour))
	going.Status.Phase = v1alpha1.PhaseReleasing
	s.kube.put(going)
	failed := reservedAssignment("team-b", "failed", now.Add(-time.Hour), now.Add(23*time.Hour))
	failed.Status.Phase = v1alpha1.PhaseFailed
	s.kube.put(failed)
	s.kube.put(lifetimeRequest(s, "forever", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "boss-admin"}, v1alpha1.ReasonLifetimeActive))
	body := namespacesBody(t, s)

	all := []string{"Requested", "Waiting", "GPU held", "Ends"}
	noWait := []string{"Requested", "GPU held", "Ends"}
	tests := []struct {
		name  string
		now   string // the current step
		text  map[string]string
		steps []string
	}{
		{"held", "GPU held", map[string]string{"Ends": "in 23 h", "Waiting": "Waited 1 min, started "}, all},
		{"soon", "GPU held", map[string]string{"Ends": "in 6 min"}, noWait},
		{"queued", "Waiting", map[string]string{"Waiting": "place 2 of 3"}, all},
		{"fresh", "Waiting", map[string]string{"Ends": "set once it gets a GPU"}, all},
		{"over", "Ends", map[string]string{"Ends": "time is over"}, noWait},
		{"going", "Ends", map[string]string{"Ends": "releasing"}, noWait},
		{"failed", "Requested", nil, noWait},
		{"forever", "GPU held", map[string]string{"Ends": "never (Lifetime)"}, noWait},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := assignmentOf(t, body, "team-b", tt.name)
			steps := timelineSteps(t, block)
			names := tt.steps
			if len(steps) != len(names) {
				t.Fatalf("%d steps, want %d: %v\n%s", len(steps), len(names), steps, block)
			}
			if n := strings.Count(block, `aria-current="step"`); n != 1 {
				t.Errorf("%d steps marked current, want 1", n)
			}
			for i, step := range steps {
				parts := strings.SplitN(step, "|", 3)
				name, cur, text := parts[0], parts[1], parts[2]
				if name != names[i] {
					t.Errorf("step %d is %q, want %q", i, name, names[i])
				}
				if (cur == "now") != (name == tt.now) {
					t.Errorf("step %q current=%q, the current step is %q", name, cur, tt.now)
				}
				if want := tt.text[name]; want != "" && text != want {
					t.Errorf("step %q says %q, want %q", name, text, want)
				}
			}
		})
	}
	// The soon-to-end and the held-since dates; the amber step.
	// Line 3 of the card warns the same (F15 a).
	if block := assignmentOf(t, body, "team-b", "soon"); !strings.Contains(block, `timeline-warn`) || !strings.Contains(block, `<span class="ends-in ends-soon">in 6 min</span></p>`) {
		t.Errorf("a reservation with a quarter of its span left is not warned:\n%s", block)
	}
	if block := assignmentOf(t, body, "team-b", "held"); strings.Contains(block, `timeline-warn`) || strings.Contains(block, "ends-soon") || !strings.Contains(block, "timeline-done") {
		t.Errorf("a reservation with time left is warned, or marks no done step:\n%s", block)
	}
}

// TestAddDaysOnTheCard (proposal PR 7, F15 a): the card's action is one small
// "Add days" form, with line 3 (the dates) and outside the History fold, that
// posts to the extend route with 1 day proposed and the page's own maximum as
// its bound. Extending reduces nothing, so one click does it (no
// confirmation page), and My reservations then shows the later end in place.
func TestAddDaysOnTheCard(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	long := idleAssignment(s, "team-b", "long") // 24h of level default's 168h
	block := assignmentOf(t, namespacesBody(t, s), "team-b", "long")
	card, _ := cardParts(t, block)
	_, after, ok := strings.Cut(card, `<p class="card-when">`)
	if !ok {
		t.Fatalf("no line 3:\n%s", card)
	}
	form := regexp.MustCompile(`(?s)<form method="post" action="/namespaces/team-b/assignments/long/extend" class="inline-form add-days">.*?</form>`).FindString(after)
	if form == "" {
		t.Fatalf("no Add days form with line 3:\n%s", after)
	}
	for _, want := range []string{`>Days to add</label>`, `name="days" value="1" min="1" max="6"`, `>Add days</button>`, `name="uid"`, `name="generation"`, `name="csrf_token"`} {
		if !strings.Contains(form, want) {
			t.Errorf("the Add days form lacks %q:\n%s", want, form)
		}
	}
	if strings.Contains(block, ">Extend</button>") || strings.Count(block, "/extend") != 1 {
		t.Errorf("the reservation keeps a second way to extend:\n%s", block)
	}
	rec := s.postForm(t, "/namespaces/team-b/assignments/long/extend", "alice", extendForm(long, "1"), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/namespaces#team-b/long" || !strings.Contains(rec.Header().Get("Set-Cookie"), flashCookie) {
		t.Fatalf("Add days: %d, Location %q, no confirmation step expected: %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	// The controller moves status.expiresAt; what the portal itself shows at
	// once is the room left: a day less to add.
	if got := assignmentOf(t, namespacesBody(t, s), "team-b", "long"); !strings.Contains(got, `max="5"`) {
		t.Errorf("after one day the form does not stop at 5:\n%s", got)
	}
}

// TestTimelineKeepsFactsOnAnyStep: the idle fact stays whatever the current
// step is (an Ending reservation keeps its Idle line), no kind name sits
// under the end (F9 wording M67: "Timed" is gone), the list is a list for
// assistive technology, and a completed step says so in words, not only in
// colour.
func TestTimelineKeepsFactsOnAnyStep(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	over := reservedAssignment("team-b", "overidle", now.Add(-48*time.Hour), now.Add(-time.Hour))
	over.Status.Phase = v1alpha1.PhaseExpired
	s.kube.put(withUsage(over, v1alpha1.GPUReservationUsage{IdleSince: at(s, -time.Hour)}, metav1.ConditionTrue))
	s.kube.put(reservedAssignment("team-b", "held", now.Add(-time.Hour), now.Add(23*time.Hour)))
	body := namespacesBody(t, s)
	ending := assignmentOf(t, body, "team-b", "overidle")
	for _, want := range []string{`<li class="timeline-step timeline-current" aria-current="step"><span class="timeline-name">Ends</span>`, `<span class="timeline-detail">Idle for `} {
		if !strings.Contains(ending, want) {
			t.Errorf("an Ending, idle reservation lacks %q:\n%s", want, ending)
		}
	}
	held := assignmentOf(t, body, "team-b", "held")
	for _, want := range []string{`<ol class="timeline" role="list"`, `<span class="visually-hidden"> (done)</span>`} {
		if !strings.Contains(held, want) {
			t.Errorf("a held reservation lacks %q:\n%s", want, held)
		}
	}
	if strings.Contains(ending+held, ">Timed<") {
		t.Error("a timeline names the kind Timed")
	}
}

// Final campaign, S-A F2: an ended (expired) reservation that was idle
// neither promises a release for inactivity nor offers Request Lifetime;
// Release stays, it frees the slice from the team's quota early.
func TestEndedIdleRowOffersNoIdleReleaseNorLifetime(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	ended := reservedAssignment("team-b", "ended", now.Add(-48*time.Hour), now.Add(-time.Hour))
	ended.Status.Phase = v1alpha1.PhaseExpired
	deleteAfter := metav1.NewTime(now.Add(71 * time.Hour))
	ended.Status.DeleteAfter = &deleteAfter
	s.kube.put(withUsage(ended, v1alpha1.GPUReservationUsage{IdleSince: at(s, -3*time.Hour)}, metav1.ConditionTrue))
	block := assignmentOf(t, namespacesBody(t, s), "team-b", "ended")
	for _, no := range []string{"Release expected", "/lifetime"} {
		if strings.Contains(block, no) {
			t.Errorf("an ended reservation's row shows %q:\n%s", no, block)
		}
	}
	if !strings.Contains(block, "/assignments/ended/release?uid=") {
		t.Errorf("an ended reservation's row lost its Release link:\n%s", block)
	}
}

// cardParts splits a reservation's block on My reservations at its History
// fold: the card itself (the three lines, its notes and actions) and the fold.
func cardParts(t *testing.T, block string) (card, history string) {
	t.Helper()
	card, history, ok := strings.Cut(block, `<details class="history"`)
	// The summary says History, and names the card for a screen reader (review L2).
	if !ok || !regexp.MustCompile(`^( open)?><summary>History<span class="visually-hidden"> of [^<]+</span></summary>`).MatchString(history) {
		t.Fatalf("no History fold:\n%s", block)
	}
	return card, history
}

// TestReservationCardThreeLines (F9 PR 2, F15 a and b): a reservation reads
// in three lines: its name and ONE status word, the GPU type, size and pool,
// then its dates with the actions Add days and Release. The timeline, the
// usage, the facts, the Lifetime chips and Request Lifetime sit in one History
// fold (no script). "Waiting" shows only while it waits, with its place, or
// when it really waited ("Waited 2 h, started ..."). A refused Lifetime is a
// small grey note, never a red alert or a "refused" headline.
func TestReservationCardThreeLines(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	setPoolSpec(s, "pool-b", func(sp *v1alpha1.GPUPoolSpec) { sp.DisplayName = "Training" })
	now := s.clk.Now()
	held := reservedAssignment("team-b", "held", now.Add(-time.Hour), now.Add(23*time.Hour))
	held.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-time.Hour))
	s.kube.put(held)
	waited := reservedAssignment("team-b", "waited", now.Add(-3*time.Hour), now.Add(21*time.Hour))
	waited.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-time.Hour))
	s.kube.put(waited)
	s.kube.put(waitingAssignment(s, "queued", 2, 3))
	s.kube.put(lifetimeRequest(s, "kept", &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "boss-admin", Reason: "no budget <b>now</b>"}, v1alpha1.ReasonApprovalRefused))
	body := namespacesBody(t, s)

	const line2 = `<p class="card-line">`
	const line3 = `<p class="card-when">`
	tests := []struct {
		name string
		word string   // the one status label of line 1
		card []string // in the card, outside the fold
		fold []string // in the History fold
		lack []string // anywhere in the block
	}{
		{
			name: "held", word: `<span class="label label-green">Ready</span>`,
			card: []string{line2 + "SIM-A 80" + nb + "GB - 20" + nb + "GB slice</p>", line3 + string(localTime(now.Add(-time.Hour))) + " to " + string(localTime(now.Add(23*time.Hour))),
				`>Add days</button>`, "/assignments/held/release?uid="},
			fold: []string{`<ol class="timeline"`, ">Request Lifetime</button>", "No end date once an administrator approves.", "<dt>Pods using it</dt>"},
			lack: []string{`<span class="timeline-name">Waiting</span>`, "Waited"},
		},
		{
			name: "waited", word: `<span class="label label-green">Ready</span>`,
			card: []string{line3 + string(localTime(now.Add(-time.Hour))) + " to "},
			fold: []string{`<span class="timeline-name">Waiting</span><span class="timeline-when">Waited 2 h, started ` + string(localTime(now.Add(-time.Hour)))},
		},
		{
			name: "queued", word: `<span class="label label-blue">Waiting, place 2</span>`,
			// pool-b's model is markup in the fixture: the line escapes it.
			card: []string{line2 + "&lt;script&gt;alert(1)&lt;/script&gt; - 20" + nb + "GB slice - Pool: Training</p>", "No 20" + nb + "GB slice is free for your dates."},
			fold: []string{`<li class="timeline-step timeline-current" aria-current="step"><span class="timeline-name">Waiting</span>`},
		},
		{
			name: "kept", word: `<span class="label label-green">Ready</span>`,
			card: []string{`<p class="card-note">Kept as a normal 1-day reservation (ends ` + string(localTime(now.Add(23*time.Hour))) + `). Reason: no budget &lt;b&gt;now&lt;/b&gt;. To ask again, make a new reservation.</p>`},
			lack: []string{"alert-danger", "label-red", "efused"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := assignmentOf(t, body, "team-b", tt.name)
			card, fold := cardParts(t, block)
			title := regexp.MustCompile(`(?s)<div class="card-title">.*?</div>`).FindString(card)
			if !strings.Contains(title, tt.word) || strings.Count(title, `class="label`) != 1 {
				t.Errorf("line 1 is not the name and the one status word %q:\n%s", tt.word, title)
			}
			for _, want := range tt.card {
				if !strings.Contains(card, want) {
					t.Errorf("the card lacks %q:\n%s", want, card)
				}
			}
			for _, want := range tt.fold {
				if !strings.Contains(fold, want) {
					t.Errorf("the History fold lacks %q:\n%s", want, fold)
				}
			}
			for _, not := range tt.lack {
				if strings.Contains(block, not) {
					t.Errorf("the block carries %q:\n%s", not, block)
				}
			}
		})
	}
}

// TestRefusedNote: the grey note of a refused Lifetime says the days only
// for whole days, the end only when it is set, the reason only when given.
func TestRefusedNote(t *testing.T) {
	t.Parallel()
	const again = " To ask again, make a new reservation."
	tests := []struct {
		name     string
		d        *metav1.Duration
		ends     string
		reason   string
		expected string
	}{
		{name: "whole days", d: &metav1.Duration{Duration: 3 * day}, ends: "2026-01-04 09:00 UTC", reason: "no room",
			expected: "Kept as a normal 3-day reservation (ends 2026-01-04 09:00 UTC). Reason: no room." + again},
		{name: "hours", d: &metav1.Duration{Duration: 36 * time.Hour}, ends: "2026-01-04 09:00 UTC", reason: "no room",
			expected: "Kept as a normal reservation (ends 2026-01-04 09:00 UTC). Reason: no room." + again},
		{name: "no end yet, no reason", d: nil, expected: "Kept as a normal reservation." + again},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := refusedNote(tt.d, tt.ends, tt.reason); got != tt.expected {
				t.Errorf("refusedNote = %q, want %q", got, tt.expected)
			}
		})
	}
}

// TestCardWhenReleasedBeforeHeld (review L1 of F9 PR 2): a request released
// before it ever held its GPU reads "Requested <date>" on line 3, never
// "From <date>", which would say it held one.
func TestCardWhenReleasedBeforeHeld(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	ga := reservedAssignment("team-b", "cancelled", now.Add(-time.Hour), now.Add(23*time.Hour))
	ga.Status = v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReleasing}
	s.kube.put(ga)
	card, _ := cardParts(t, assignmentOf(t, namespacesBody(t, s), "team-b", "cancelled"))
	if want := `<p class="card-when">Requested ` + string(localTime(now.Add(-time.Hour))) + `</p>`; !strings.Contains(card, want) {
		t.Errorf("line 3 is not %s:\n%s", want, card)
	}
}
