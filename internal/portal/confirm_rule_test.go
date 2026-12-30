package portal

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
)

// The rule of 5 Dec 2026 (docs/architecture.md, "Confirmation before a
// destructive action"): every action that frees, deletes, stops, refuses,
// revokes or switches something off goes through a confirmation first, which
// says what will happen and whether it can be undone. The test below reads
// every POST route from the router itself and holds each to it.

// nonDestructiveWrites are the POST routes that free, delete, stop, refuse,
// revoke or switch nothing off, each with the reason it is one.
var nonDestructiveWrites = map[string]string{
	noticePreview:         "reviews notification changes without writing",
	routeAssign:           "creates a reservation",
	routeExtend:           "lengthens a reservation by whole days",
	routeLifetime:         "asks for a Lifetime; the reservation runs on as Timed until it is decided",
	routeAdminApprove:     "grants a Lifetime",
	routeAdminLifetime:    "makes a Timed reservation Lifetime: it grants",
	routeAdminTeamPoolsOn: "switches the pools back on for a team",
}

// confirmedByPage are the destructive POST routes whose only form is on the
// GET page of the same path, so the POST itself is the confirmed step, each
// with its reason.
var confirmedByPage = map[string]string{
	routeSignOut:          "GET /sign-out is the page that asks; its form is the only one that posts here",
	routeAdminSettingsMIG: "GET /admin/settings/mig is the confirmation of the switch, with the acknowledgment Dynamic needs; its form is the only one that posts here",
}

// fieldProbe proves that a destructive route asks for a form field first:
// post sends a valid, reducing form without the field; the answer must carry
// mark with status code, and nothing is written.
type fieldProbe struct {
	field string
	code  int
	mark  string
	post  func(t *testing.T) (rec *httptest.ResponseRecorder, written bool)
}

// teamAServer is a write server whose team-a has a GPUTeam object; team-a
// holds 60Gi of pool-a (newAdminServer).
func teamAServer(t *testing.T, mutate ...func(*v1alpha1.GPUTeamSpec)) testServer {
	t.Helper()
	s := newWriteServer(t)
	s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-a", "team-a", mutate...)}
	return s
}

var confirmedByField = map[string]fieldProbe{
	// A creation frees nothing, but its technical name is used for ever and it
	// makes every pool wait.
	routeAdminNewPool: {field: fieldConfirm, code: http.StatusOK, mark: `name="confirm" value="yes"`, post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s := newPoolSite(t)
		rec := s.adminPost(t, routeAdminNewPool, "root", newPoolForm(), true)
		return rec, len(poolWrites(s).calls) != 0
	}},
	routeAdminPoolNodes: {field: fieldConfirm, code: http.StatusOK, mark: `name="confirm" value="yes"`, post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s := poolNodesSite(t, "node-a", "node-b")
		rec := s.adminPost(t, nodesPath, "root", nodesForm("node-b"), true)
		return rec, len(poolWrites(s).calls) != 0
	}},
	routeAdminPoolDelete: {field: fieldConfirm, code: http.StatusOK, mark: `name="confirm" value="yes"`, post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s := poolDeleteSite(t)
		rec := s.adminPost(t, deletePath, "root", url.Values{}, true)
		return rec, len(poolWrites(s).calls) != 0
	}},
	noticeApply: {field: fieldConfirm, code: 422, mark: "Confirm the notification changes", post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s, f := noticeSettingsServer(t, true)
		rec := s.adminPost(t, noticeApply, "root", noticeSelection(), true)
		_, patches := f.calls()
		return rec, len(patches) != 0
	}},
	// A renewal sets any duration; the reducing variant is the shortening
	// (the others: confirm_variants_test.go).
	routeRenew:      {field: fieldConfirm, code: http.StatusOK, mark: `name="confirm" value="yes"`, post: renewPost(routeRenew, "alice", "1h")},
	routeAdminRenew: {field: fieldConfirm, code: http.StatusOK, mark: `name="confirm" value="yes"`, post: renewPost(routeAdminRenew, "root", "1h")},
	routeRelease: {field: fieldConfirm, code: http.StatusOK, mark: `name="confirm" value="yes"`, post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s := newTestServer(t)
		idle := idleAssignment(s, "team-b", "long")
		rec := s.postForm(t, "/namespaces/team-b/assignments/long/release", "alice", unconfirmed(releaseForm(idle)), true)
		return rec, len(s.kube.deleted) != 0
	}},
	routeAdminDelete: {field: fieldConfirm, code: http.StatusOK, mark: `name="confirm" value="yes"`, post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s := newAdminServer(t)
		idle := idleAssignment(s, "team-a", "idle")
		rec := s.adminPost(t, "/admin/assignments/team-a/idle/delete", "root", unconfirmed(releaseForm(idle)), true)
		return rec, len(s.kube.deleted) != 0
	}},
	routeAdminReclaim: {field: formReason, code: http.StatusUnprocessableEntity, mark: "Give the reason", post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s := newAdminServer(t)
		now := s.clk.Now()
		s.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), now.Add(5*time.Hour)))
		busy := s.kube.get("team-b", "busy")
		rec := s.adminPost(t, "/admin/assignments/team-b/busy/reclaim", "root", url.Values{fieldUID: {string(busy.UID)}, fieldConfirm: {confirmYes}}, true)
		return rec, len(s.kube.deleted) != 0 || s.kube.get("team-b", "busy").Annotations[v1alpha1.AnnotationReclaim] != ""
	}},
	routeAdminRefuse: {field: formReason, code: http.StatusUnprocessableEntity, mark: "reason", post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s := newWriteServer(t)
		ga := waitingLifetimeRequest(s, "team-b", "wanted")
		rec := s.adminPost(t, "/admin/approvals/team-b/wanted/refuse", "root", decisionForm(ga), true)
		return rec, s.kube.get("team-b", "wanted").Spec.Approval != nil
	}},
	routeAdminNamespace: {field: formConfirmMove, code: http.StatusOK, mark: `name="` + formConfirmMove + `"`, post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s, p := newLabelServer(t)
		s.kube.put(reservedAssignment("team-b", "held", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
		rec := s.adminPost(t, "/admin/namespaces/team-b", "root", labelForm("1", formTeam, "team-z", formLevel, "default"), true)
		return rec, len(p.made()) != 0
	}},
	routeAdminTeamEnabled: {field: fieldConfirm, code: http.StatusOK, mark: `name="confirm" value="yes"`, post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s := teamAServer(t)
		rec := s.adminPost(t, "/admin/teams/team-a/enabled", "root", unconfirmed(teamSave("3")), true)
		return rec, len(s.kube.writes) != 0
	}},
	routeAdminTeamPool: {field: fieldConfirm, code: http.StatusOK, mark: `name="confirm" value="yes"`, post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s := teamAServer(t)
		// The access box unchecked on a default pool: switched off.
		rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", unconfirmed(teamSave("3")), true)
		return rec, len(s.kube.writes) != 0
	}},
	routeAdminTeamPoolReset: {field: fieldConfirm, code: http.StatusOK, mark: `name="confirm" value="yes"`, post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		q := resource.MustParse("200Gi")
		s := teamAServer(t, func(sp *v1alpha1.GPUTeamSpec) { sp.Pools = []v1alpha1.TeamPool{{Pool: "pool-a", Quota: &q}} })
		// Back to the pool's 40Gi while the team holds 60Gi.
		q40 := resource.MustParse("40Gi")
		setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { sp.TeamQuota = &q40 })
		s.kube.gpuPools[0].Spec.TeamQuota = &q40 // the API object reductions reads
		rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a/reset", "root", unconfirmed(teamSave("3")), true)
		return rec, len(s.kube.writes) != 0
	}},
	routeAdminTeamPoolsOff: {field: fieldConfirm, code: http.StatusOK, mark: `name="confirm" value="yes"`, post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s := teamAServer(t)
		rec := s.adminPost(t, "/admin/teams/team-a/pools-off", "root", unconfirmed(teamSave("3")), true)
		return rec, len(s.kube.writes) != 0
	}},
	// Both ways change the node's GPU setup (F13): taking it out stops new
	// reservations there, bringing it back takes its whole GPUs from other
	// applications.
	routeAdminNode: {field: fieldConfirm, code: http.StatusOK, mark: `name="confirm" value="yes"`, post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s, f := newNodeServer(t)
		rec := s.adminPost(t, "/admin/nodes/node-a/managed", "root", unconfirmed(nodeForm("false", "true")), true)
		return rec, len(f.made()) != 0
	}},
	routeAdminPool: {field: fieldConfirm, code: http.StatusOK, mark: `name="confirm" value="yes"`, post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s := newWriteServer(t)
		// The enabled box unchecked: the pool is disabled.
		rec := s.adminPost(t, "/admin/pools/pool-a", "root", unconfirmed(poolSave("7", "default", "on")), true)
		return rec, len(s.kube.writes) != 0
	}},
}

// TestEveryDestructiveWriteConfirms holds every POST route of the router to
// the rule: it is in nonDestructiveWrites with its reason, or its path has a
// GET route (the confirmation page the row links to), or a probe shows the
// handler asks for a field first and writes nothing without it.
func TestEveryDestructiveWriteConfirms(t *testing.T) {
	t.Parallel()
	s := newPoolSite(t) // with the routes of the managed pools too
	seen := map[string]bool{}
	for key := range s.srv.writes {
		method, route, _ := strings.Cut(key, " ")
		if method != http.MethodPost {
			t.Errorf("%s: every write of the portal is a POST", key)
		}
		seen[route] = true
		if reason, ok := nonDestructiveWrites[route]; ok {
			if reason == "" {
				t.Errorf("%s is listed as not destructive without a reason", route)
			}
			continue
		}
		if reason, ok := confirmedByPage[route]; ok {
			if _, get := s.srv.api[route]; !get || reason == "" {
				t.Errorf("%s is listed as confirmed by its page but has no GET route, or no reason", route)
			}
			continue
		}
		probe, ok := confirmedByField[route]
		if !ok {
			t.Errorf("POST %s frees, deletes, stops, refuses, revokes or switches something off and has no confirmation step: no field the handler requires (probe), and not a page whose only form posts here", route)
			continue
		}
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			rec, written := probe.post(t)
			if rec.Code != probe.code || !strings.Contains(rec.Body.String(), probe.mark) || written {
				t.Errorf("without %s: %d (want %d), mark %q present %v, written %v:\n%s",
					probe.field, rec.Code, probe.code, probe.mark, strings.Contains(rec.Body.String(), probe.mark), written, textOf(mainContent(rec.Body.String())))
			}
		})
	}
	for route := range nonDestructiveWrites {
		if !seen[route] {
			t.Errorf("%s is listed as not destructive but is no POST route", route)
		}
	}
	for route := range confirmedByField {
		if !seen[route] {
			t.Errorf("%s has a probe but is no POST route", route)
		}
	}
	for route := range confirmedByPage {
		if !seen[route] {
			t.Errorf("%s is listed as confirmed by its page but is no POST route", route)
		}
	}
}

// TestConfirmChangeSaysWhatHappensAndCarriesTheForm: the confirmation of a
// reducing change names its effects and whether it can be undone, carries
// the form back as hidden fields with confirm=yes, and leads back to the
// page; the confirmed form then writes.
func TestConfirmChangeSaysWhatHappensAndCarriesTheForm(t *testing.T) {
	t.Parallel()
	s := teamAServer(t)
	rec := s.adminPost(t, "/admin/teams/team-a/enabled", "root", unconfirmed(teamSave("3")), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("switch off: %d", rec.Code)
	}
	wantInOrder(t, "confirmation", mainContent(rec.Body.String()),
		`<h1>Switch team team-a off?</h1>`,
		`<div class="alert alert-warning" role="alert">`,
		"No new reservation and no renewal for team team-a in any pool.",
		"Running reservations are flagged. They continue until their end dates.",
		undoBySettingBack,
		`<form method="post" action="/admin/teams/team-a/enabled" class="inline-form confirm-actions">`,
		`<input type="hidden" name="resourceVersion" value="3">`,
		`<input type="hidden" name="confirm" value="yes">`,
		`<button type="submit" class="btn btn-danger">Switch off</button>`,
		`<a href="/admin/teams/team-a">Cancel</a>`,
	)
	if len(s.kube.writes) != 0 {
		t.Fatalf("written before the confirmation: %v", s.kube.writes)
	}
	if rec := s.adminPost(t, "/admin/teams/team-a/enabled", "root", teamSave("3"), true); rec.Code != http.StatusSeeOther || s.kube.team("team-a").Spec.Enabled {
		t.Errorf("confirmed switch off: %d, enabled %v", rec.Code, s.kube.team("team-a").Spec.Enabled)
	}
}

// TestChangesThatReduceNothingNeedNoConfirmation: a change that frees,
// stops or switches nothing off goes through at once: a team switched on, a
// quota raised, a pool enabled.
func TestChangesThatReduceNothingNeedNoConfirmation(t *testing.T) {
	t.Parallel()
	q := resource.MustParse("200Gi")
	s := teamAServer(t, func(sp *v1alpha1.GPUTeamSpec) {
		sp.Enabled = false
		sp.Pools = []v1alpha1.TeamPool{{Pool: "pool-a", Quota: &q}}
	})
	for name, post := range map[string]func() *httptest.ResponseRecorder{
		"team on": func() *httptest.ResponseRecorder {
			return s.adminPost(t, "/admin/teams/team-a/enabled", "root", unconfirmed(teamSave(s.kube.team("team-a").ResourceVersion, "enabled", "on")), true)
		},
		"quota raised": func() *httptest.ResponseRecorder {
			return s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", unconfirmed(teamSave(s.kube.team("team-a").ResourceVersion, "access", "on", "quota", "300")), true)
		},
		"pool stays enabled": func() *httptest.ResponseRecorder {
			return s.adminPost(t, "/admin/pools/pool-a", "root", unconfirmed(poolSave(s.kube.pool("pool-a").ResourceVersion, "enabled", "on", "default", "on", "teamQuota", "500")), true)
		},
	} {
		// serial: each write moves the resourceVersion the next one sends
		if rec := post(); rec.Code != http.StatusSeeOther {
			t.Errorf("%s: %d, want 303:\n%s", name, rec.Code, textOf(mainContent(rec.Body.String())))
		}
	}
}

// TestAnyQuotaLoweringIsConfirmed (decision 51): a team quota lowered, even
// far above what the team holds (200 to 100 GB, 60 GB held), asks first,
// says old and new and that nothing running is stopped; a raise does not.
func TestAnyQuotaLoweringIsConfirmed(t *testing.T) {
	t.Parallel()
	q := resource.MustParse("200Gi")
	s := teamAServer(t, func(sp *v1alpha1.GPUTeamSpec) { sp.Pools = []v1alpha1.TeamPool{{Pool: "pool-a", Quota: &q}} })
	rv := s.kube.team("team-a").ResourceVersion
	rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", unconfirmed(teamSave(rv, "access", "on", "quota", "100")), true)
	if rec.Code != http.StatusOK || len(s.kube.writes) != 0 {
		t.Fatalf("unconfirmed lowering: %d, writes %v:\n%s", rec.Code, s.kube.writes, textOf(mainContent(rec.Body.String())))
	}
	wantInOrder(t, "confirmation", mainContent(rec.Body.String()),
		"The quota of team team-a", "goes from 200 GB to 100 GB", "running reservations are not stopped", undoBySettingBack)
	if rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave(rv, "access", "on", "quota", "100"), true); rec.Code != http.StatusSeeOther {
		t.Errorf("confirmed lowering: %d", rec.Code)
	}
}

// TestEveryLoweringOfASetLimitIsConfirmed (decision 51, security review M1):
// each limit lowered while the team holds less than the new figure (60 GB) asks
// first, naming old and new; clearing a lifetime limit is a lowering to 0 GB,
// not to "no limit".
func TestEveryLoweringOfASetLimitIsConfirmed(t *testing.T) {
	t.Parallel()
	q200 := resource.MustParse("200Gi")
	teamWith := func(e v1alpha1.TeamPool) testServer {
		return teamAServer(t, func(sp *v1alpha1.GPUTeamSpec) { sp.Pools = []v1alpha1.TeamPool{e} })
	}
	team := func(s testServer, kv ...string) *httptest.ResponseRecorder {
		return s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", unconfirmed(teamSave(s.kube.team("team-a").ResourceVersion, append([]string{"access", "on"}, kv...)...)), true)
	}
	pool := func(s testServer, kv ...string) *httptest.ResponseRecorder {
		return s.adminPost(t, "/admin/pools/pool-a", "root", unconfirmed(poolSave(s.kube.pool("pool-a").ResourceVersion, append([]string{"enabled", "on", "default", "on"}, kv...)...)), true)
	}
	poolWith := func(change func(*v1alpha1.GPUPoolSpec)) func() testServer {
		return func() testServer {
			s := newWriteServer(t)
			change(&s.kube.gpuPools[0].Spec)
			return s
		}
	}
	for _, tc := range []struct {
		name string
		srv  func() testServer
		post func(testServer) *httptest.ResponseRecorder
		want string
	}{
		{"pool quota per team", poolWith(func(sp *v1alpha1.GPUPoolSpec) { sp.TeamQuota = &q200 }),
			func(s testServer) *httptest.ResponseRecorder { return pool(s, "teamQuota", "100") }, "goes from 200 GB to 100 GB"},
		{"pool lifetime limit lowered", poolWith(func(sp *v1alpha1.GPUPoolSpec) { sp.LifetimeLimit = &q200 }),
			func(s testServer) *httptest.ResponseRecorder { return pool(s, "lifetimeLimit", "100") }, "goes from 200 GB to 100 GB"},
		{"pool lifetime limit cleared", poolWith(func(sp *v1alpha1.GPUPoolSpec) { sp.LifetimeLimit = &q200 }),
			func(s testServer) *httptest.ResponseRecorder { return pool(s, "lifetimeLimit", "") }, "goes from 200 GB to 0 GB"},
		{"team lifetime limit lowered", func() testServer { return teamWith(v1alpha1.TeamPool{Pool: "pool-a", LifetimeLimit: &q200}) },
			func(s testServer) *httptest.ResponseRecorder { return team(s, "lifetimeLimit", "100") }, "goes from 200 GB to 100 GB"},
		{"team lifetime override cleared, pool has none", func() testServer { return teamWith(v1alpha1.TeamPool{Pool: "pool-a", LifetimeLimit: &q200}) },
			func(s testServer) *httptest.ResponseRecorder { return team(s, "lifetimeLimit", "") }, "goes from 200 GB to 0 GB"},
		// The inventory cannot be read: the pool's own limits are still read
		// from the API, so what the entry leaves unset is not taken for 0 or
		// "no limit".
		{"team lifetime override set below the pool's, inventory unreadable", func() testServer {
			s := teamWith(v1alpha1.TeamPool{Pool: "pool-a"})
			s.kube.gpuPools[0].Spec.LifetimeLimit = &q200
			s.invr.listErr = errors.New("api down")
			return s
		}, func(s testServer) *httptest.ResponseRecorder { return team(s, "lifetimeLimit", "100") }, "goes from 200 GB to 100 GB"},
		{"team quota override cleared to the pool's, inventory unreadable", func() testServer {
			s := teamWith(v1alpha1.TeamPool{Pool: "pool-a", Quota: &q200})
			q40 := resource.MustParse("40Gi")
			s.kube.gpuPools[0].Spec.TeamQuota = &q40
			s.invr.listErr = errors.New("api down")
			return s
		}, func(s testServer) *httptest.ResponseRecorder { return team(s, "quota", "") }, "goes from 200 GB to 40 GB"},
		{"namespace cap", func() testServer {
			return teamWith(v1alpha1.TeamPool{Pool: "pool-a", NamespaceCaps: []v1alpha1.NamespaceCap{{Namespace: "team-a", Memory: q200}}})
		}, func(s testServer) *httptest.ResponseRecorder { return team(s, "cap.team-a", "100") }, "goes from 200 GB to 100 GB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.srv()
			rec := tc.post(s)
			body := textOf(mainContent(rec.Body.String()))
			if rec.Code != http.StatusOK || !strings.Contains(body, tc.want) || strings.Contains(body, "no limit") || len(s.kube.writes) != 0 {
				t.Errorf("%d, writes %v, want the confirmation with %q:\n%s", rec.Code, s.kube.writes, tc.want, body)
			}
		})
	}
}

// TestClearingMaintenanceIsConfirmed: Clear on a card in maintenance asks
// first, saying that the card takes reservations again; confirmed, it clears.
func TestClearingMaintenanceIsConfirmed(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	rv := s.kube.pool("pool-a").ResourceVersion
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(rv, "action", "set-maintenance", "maintenanceTarget", "card:GPU-0", "maintenanceFrom", "2026-12-10T09:00"), true); rec.Code != http.StatusSeeOther {
		t.Fatalf("set: %d %s", rec.Code, textOf(mainContent(rec.Body.String())))
	}
	rv = s.kube.pool("pool-a").ResourceVersion
	clearForm := poolSave(rv, "action", "clear-maintenance", "maintenanceCard", "GPU-0")
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", unconfirmed(clearForm), true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "The card takes reservations again") || len(s.kube.pool("pool-a").Spec.Maintenance) != 1 {
		t.Fatalf("unconfirmed clear: %d, maintenance %+v", rec.Code, s.kube.pool("pool-a").Spec.Maintenance)
	}
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(rv, "action", "clear-maintenance", "maintenanceCard", "GPU-0"), true); rec.Code != http.StatusSeeOther || len(s.kube.pool("pool-a").Spec.Maintenance) != 0 {
		t.Errorf("confirmed clear: %d, maintenance %+v", rec.Code, s.kube.pool("pool-a").Spec.Maintenance)
	}
}

// TestPoolNoLongerOpenToEveryTeamIsConfirmed (code review 2): a pool
// switched from "default" (open to every team) to a level or grant only
// loses the teams without a grant: the save confirms first.
func TestPoolNoLongerOpenToEveryTeamIsConfirmed(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", unconfirmed(poolSave("7", "enabled", "on", "serviceLevel", serviceGrant)), true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "no longer open to every team") || len(s.kube.writes) != 0 {
		t.Fatalf("unconfirmed: %d, writes %v:\n%s", rec.Code, s.kube.writes, textOf(mainContent(rec.Body.String())))
	}
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "serviceLevel", serviceGrant), true); rec.Code != http.StatusSeeOther || s.kube.pool("pool-a").Spec.OpenToEveryTeam(false) {
		t.Errorf("confirmed: %d, default %v", rec.Code, s.kube.pool("pool-a").Spec.Default)
	}
}

// TestNamespaceCapBelowWhatItHoldsIsConfirmed (code review 3): a cap lowered
// below what that namespace holds in the pool is a lowered quota; a cap
// above it is not.
func TestNamespaceCapBelowWhatItHoldsIsConfirmed(t *testing.T) {
	t.Parallel()
	s := teamAServer(t)
	// Namespace team-a holds 60Gi of pool-a.
	rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", unconfirmed(teamSave("3", "access", "on", "cap.team-a", "10")), true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cap of team-a") || len(s.kube.writes) != 0 {
		t.Fatalf("a cap below what is held, unconfirmed: %d, writes %v:\n%s", rec.Code, s.kube.writes, textOf(mainContent(rec.Body.String())))
	}
	if rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", unconfirmed(teamSave("3", "access", "on", "cap.team-a", "100")), true); rec.Code != http.StatusSeeOther {
		t.Errorf("a cap above what is held: %d, want 303:\n%s", rec.Code, textOf(mainContent(rec.Body.String())))
	}
}

// TestReleaseRetriesWhenOnlyTheStatusMoved (code review 6): a status write
// between the confirmation page and the click (the usage figures) does not
// bring the page back when the pods are the same: the delete is retried on
// the current version.
func TestReleaseRetriesWhenOnlyTheStatusMoved(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), now.Add(5*time.Hour)))
	busy := s.kube.get("team-b", "busy")
	path := "/namespaces/team-b/assignments/busy/release"
	page := formTo(t, s.do("GET", path+"?uid="+string(busy.UID), "alice").Body.String(), path)
	moved := s.kube.get("team-b", "busy")
	moved.ResourceVersion = "9"
	s.kube.put(moved)
	if rec := s.postForm(t, path, "alice", page.Fields, true); rec.Code != http.StatusSeeOther || len(s.kube.deleted) != 1 {
		t.Fatalf("release after a status write: %d, deleted %d:\n%s", rec.Code, len(s.kube.deleted), textOf(mainContent(rec.Body.String())))
	}
}

// TestReleaseNotRetriedWhenAnotherPodTookThePlace (audit P-7): one pod ends
// and another starts between the page and the click, so the count of pods is
// the same but a pod is not the one the page named: the page comes back with
// the new pod and nothing is deleted.
func TestReleaseNotRetriedWhenAnotherPodTookThePlace(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), now.Add(5*time.Hour)))
	busy := s.kube.get("team-b", "busy")
	path := "/namespaces/team-b/assignments/busy/release"
	page := formTo(t, s.do("GET", path+"?uid="+string(busy.UID), "alice").Body.String(), path)
	swapped := s.kube.get("team-b", "busy")
	swapped.ResourceVersion = "9"
	swapped.Status.Consumers = []string{"pod-1", "replacement-pod"}
	s.kube.put(swapped)
	rec := s.postForm(t, path, "alice", page.Fields, true)
	if rec.Code != http.StatusOK || len(s.kube.deleted) != 0 || !strings.Contains(rec.Body.String(), "replacement-pod") {
		t.Fatalf("release after a pod was replaced: %d, deleted %d:\n%s", rec.Code, len(s.kube.deleted), textOf(mainContent(rec.Body.String())))
	}
}

// TestConfirmPageWordsFollowWhatIsHeld (code review 8): without a pod the
// page does not speak of pods; a reservation that holds no device is
// deleted, not freed.
func TestConfirmPageWordsFollowWhatIsHeld(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	failed := reservedAssignment("team-b", "failed", now.Add(-time.Hour), now.Add(5*time.Hour))
	failed.Status.Phase, failed.Status.Device, failed.Status.Consumers = v1alpha1.PhaseFailed, "", nil
	s.kube.put(failed)
	body := s.do("GET", "/admin/assignments/team-b/failed/delete?uid="+string(s.kube.get("team-b", "failed").UID), "root").Body.String()
	if !strings.Contains(body, "The reservation is deleted; this cannot be undone.") || strings.Contains(body, "pods using the claim") || strings.Contains(body, "freed at once") {
		t.Errorf("the words of a reservation without a device:\n%s", textOf(mainContent(body)))
	}
}

// TestDeleteWithPodsSaysWhenTheGPUIsFreed (decision 51): the delete page of
// a reservation pods use says the pods keep the GPU until they stop, when the
// controller stops them (the default release stop delay after the release,
// as the controller computes it, decision 65) and, for an administrator,
// points to Reclaim now; the user's page says the same without the link.
func TestDeleteWithPodsSaysWhenTheGPUIsFreed(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	expires := now.Add(5 * time.Hour)
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), expires))
	uid := string(s.kube.get("team-b", "busy").UID)
	stop := controller.ReleaseStopAt(s.kube.get("team-b", "busy"), controller.DefaultReleaseStopDelay, now)
	for _, tc := range []struct{ path, user, reclaim string }{
		{"/admin/assignments/team-b/busy/delete?uid=" + uid, "root", `href="/admin/assignments/team-b/busy/reclaim?uid=` + uid + `"`},
		{"/namespaces/team-b/assignments/busy/release?uid=" + uid, "alice", ""},
	} {
		body := textOf(mainContent(s.do("GET", tc.path, tc.user).Body.String()))
		if !strings.Contains(body, "They keep it until they stop.") || !strings.Contains(body, "This cannot be undone.") || !strings.Contains(s.do("GET", tc.path, tc.user).Body.String(), `datetime="`+stop.UTC().Format(time.RFC3339)+`"`) {
			t.Errorf("%s: no word on when the GPU is freed (want %s):\n%s", tc.path, stop, body)
		}
		raw := s.do("GET", tc.path, tc.user).Body.String()
		if has := strings.Contains(raw, "/reclaim?uid="); has != (tc.reclaim != "") || (tc.reclaim != "" && !strings.Contains(raw, tc.reclaim)) {
			t.Errorf("%s: Reclaim now link present %v, want %v", tc.path, has, tc.reclaim != "")
		}
	}
}

// TestExportableSkipsNamespacesWithoutATeam (code review 12): a namespace
// without a team has no team report, so the billing export reviews none.
func TestExportableSkipsNamespacesWithoutATeam(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.sar.mu.Lock()
	s.sar.rules = append(s.sar.rules, rule{"alice", "list", auth.APIGroup, "gpureservations", "", "other"})
	s.sar.mu.Unlock()
	c := billingCaller{id: alice, listed: []Namespace{{Name: "team-b", Writable: true}, {Name: "other", Writable: true, NoTeam: true}}}
	got, err := s.srv.exportable(httptest.NewRequest(http.MethodGet, "/billing", nil), c)
	if err != nil || !got["team-b"] || got["other"] {
		t.Errorf("exportable = %v, %v; want team-b only", got, err)
	}
	if s.sar.asked("list", "other", "") {
		t.Error("an access review was made for the namespace without a team")
	}
}

// TestReleasePageSaysTheStopDateAndTheQuota (C3-2, decisions 58 and 65): the
// Release and Delete page of a reservation pods use gives the stop date
// computed from the release stop delay the portal was given (the
// controller's --release-stop-delay), not from the grace period nor a guess
// at the default, and says the slice stays counted in the team's quota until
// the pods stop. Without a pod the GPU is freed at once and the page speaks
// of neither pods nor quota.
func TestReleasePageSaysTheStopDateAndTheQuota(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.srv.cfg.ExpiryGrace = 24 * time.Hour
	s.srv.cfg.ReleaseStopDelay = 20 * time.Minute
	now := s.clk.Now()
	expires := now.Add(5 * time.Hour)
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), expires))
	idle := reservedAssignment("team-b", "idle", now.Add(-time.Hour), expires)
	idle.Status.Consumers = nil
	s.kube.put(idle)
	stop := controller.ReleaseStopAt(s.kube.get("team-b", "busy"), 20*time.Minute, now)
	for _, tc := range []struct{ path, user string }{
		{"/admin/assignments/team-b/busy/delete", "root"},
		{"/namespaces/team-b/assignments/busy/release", "alice"},
	} {
		uid := string(s.kube.get("team-b", "busy").UID)
		raw := s.do("GET", tc.path+"?uid="+uid, tc.user).Body.String()
		body := textOf(mainContent(raw))
		if !strings.Contains(raw, `datetime="`+stop.UTC().Format(time.RFC3339)+`"`) ||
			!strings.Contains(body, "It counts in your team's limit until then.") ||
			!strings.Contains(body, "(20 minutes after the release, if you confirm now)") ||
			strings.Contains(body, "grace period") || strings.Contains(body, "three days") || strings.Contains(body, "about") || strings.Contains(body, "is the default") {
			t.Errorf("%s: want the stop date %s from the configured release delay and the quota sentence:\n%s", tc.path, stop, body)
		}
	}
	for _, tc := range []struct{ path, user string }{
		{"/admin/assignments/team-b/idle/delete", "root"},
		{"/namespaces/team-b/assignments/idle/release", "alice"},
	} {
		body := textOf(mainContent(s.do("GET", tc.path+"?uid="+string(s.kube.get("team-b", "idle").UID), tc.user).Body.String()))
		if !strings.Contains(body, "The GPU is freed at once") || strings.Contains(body, "pods") && !strings.Contains(body, "No pod uses it now") || strings.Contains(body, "quota") {
			t.Errorf("%s: a reservation no pod uses:\n%s", tc.path, body)
		}
	}
}

// TestReleasePageWithoutDelaySaysAtOnce: with --release-stop-delay 0 the
// controller stops the pods as soon as the release is confirmed, so the page
// has no delay clause.
func TestReleasePageWithoutDelaySaysAtOnce(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.srv.cfg.ReleaseStopDelay = 0
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), now.Add(5*time.Hour)))
	uid := string(s.kube.get("team-b", "busy").UID)
	body := textOf(mainContent(s.do("GET", "/namespaces/team-b/assignments/busy/release?uid="+uid, "alice").Body.String()))
	if !strings.Contains(body, "It counts in your team's limit until then.") || !strings.Contains(body, "as soon as you confirm") ||
		strings.Contains(body, "after the release") || strings.Contains(body, "grace period") || strings.Contains(body, "0s") {
		t.Errorf("a zero delay:\n%s", body)
	}
}
