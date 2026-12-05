package portal

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The rule of 5 Dec 2026 (docs/architecture.md, "Confirmation before a
// destructive action"): every action that frees, deletes, stops, refuses,
// revokes or switches something off goes through a confirmation first, which
// says what will happen and whether it can be undone. The test below reads
// every POST route from the router itself and holds each to it.

// nonDestructiveWrites are the POST routes that free, delete, stop, refuse,
// revoke or switch nothing off, each with the reason it is one.
var nonDestructiveWrites = map[string]string{
	routeAssign:           "creates a reservation",
	routeRenew:            "lengthens a reservation",
	routeExtend:           "lengthens a reservation by whole days",
	routeLifetime:         "asks for a Lifetime; the reservation runs on as Timed until it is decided",
	routeAdminRenew:       "lengthens a reservation",
	routeAdminApprove:     "grants a Lifetime",
	routeAdminLifetime:    "makes a Timed reservation Lifetime: it grants",
	routeAdminTeamPoolsOn: "switches the pools back on for a team",
}

// fieldProbe proves that a destructive route without a GET confirmation page
// asks for a form field first: post sends a valid, reducing form without the
// field; the answer must carry mark with status code, and nothing is written.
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
		setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { q := resource.MustParse("40Gi"); sp.TeamQuota = &q })
		rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a/reset", "root", unconfirmed(teamSave("3")), true)
		return rec, len(s.kube.writes) != 0
	}},
	routeAdminTeamPoolsOff: {field: fieldConfirm, code: http.StatusOK, mark: `name="confirm" value="yes"`, post: func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s := teamAServer(t)
		rec := s.adminPost(t, "/admin/teams/team-a/pools-off", "root", unconfirmed(teamSave("3")), true)
		return rec, len(s.kube.writes) != 0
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
	s := newTestServer(t)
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
		if _, ok := s.srv.api[route]; ok {
			// GET on the path: the confirmation page (release, delete,
			// reclaim, the MIG switch, sign out).
			continue
		}
		probe, ok := confirmedByField[route]
		if !ok {
			t.Errorf("POST %s frees, deletes, stops, refuses, revokes or switches something off and has no confirmation step: no GET page on its path, no field the handler requires", route)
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
		"Its running reservations are flagged and keep running to their end; none is stopped.",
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
// quota raised or lowered while above what the team holds, a pool enabled.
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
		"quota lowered above what is held (60Gi)": func() *httptest.ResponseRecorder {
			return s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", unconfirmed(teamSave(s.kube.team("team-a").ResourceVersion, "access", "on", "quota", "100")), true)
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
	clear := poolSave(rv, "action", "clear-maintenance", "maintenanceCard", "GPU-0")
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", unconfirmed(clear), true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "The card takes reservations again") || len(s.kube.pool("pool-a").Spec.Maintenance) != 1 {
		t.Fatalf("unconfirmed clear: %d, maintenance %+v", rec.Code, s.kube.pool("pool-a").Spec.Maintenance)
	}
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(rv, "action", "clear-maintenance", "maintenanceCard", "GPU-0"), true); rec.Code != http.StatusSeeOther || len(s.kube.pool("pool-a").Spec.Maintenance) != 0 {
		t.Errorf("confirmed clear: %d, maintenance %+v", rec.Code, s.kube.pool("pool-a").Spec.Maintenance)
	}
}
