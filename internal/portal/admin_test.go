package portal

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/portal/ui"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// newAdminServer is newTestServer where root, the administrator, also holds
// the opengpuaas-admin rights on GPUReservations in each namespace (the fake SAR
// matches rules by namespace), and assignments may be listed cluster-wide.
func newAdminServer(t *testing.T) testServer {
	t.Helper()
	s := newTestServer(t)
	s.sar.mu.Lock()
	for _, ns := range []string{"team-a", "team-b", "team-c", "other"} {
		for _, verb := range []string{"get", "list", "patch", "update", "delete"} {
			s.sar.rules = append(s.sar.rules, rule{"group:portal-admins", verb, auth.APIGroup, "gpureservations", "", ns})
		}
	}
	s.sar.mu.Unlock()
	return s
}

// firstCardKey is the address of the first card of the inventory, for the
// Observe page of one card.
func firstCardKey(s testServer) string {
	v, err := s.srv.inventory.View(context.Background(), false)
	if err != nil {
		return ""
	}
	return cardKeyOf(v.Pools[0].Name, v.Pools[0].Cards[0].card)
}

// adminRoutePaths returns a concrete path for every Admin view route of the
// server's tables, read routes and write routes, with their methods.
func adminRoutePaths(s testServer) (reads, writes []string) {
	fill := strings.NewReplacer("{namespace}", "team-b", "{name}", "gpu-x", "{team}", "team-b", "{pool}", "pool-a", "{node}", "node-a", "{card}", firstCardKey(s))
	for p := range s.srv.api {
		if isAdminPath(p) {
			reads = append(reads, fill.Replace(p))
		}
	}
	for k := range s.srv.writes {
		m, p, _ := strings.Cut(k, " ")
		if isAdminPath(p) {
			writes = append(writes, m+" "+fill.Replace(p))
		}
	}
	return reads, writes
}

func TestAdminRoutesAreNotFoundForOthers(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	ga := idleAssignment(s, "team-b", "gpu-x")
	s.kube.put(&v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "team-b", Name: "busy"}})
	reads, writes := adminRoutePaths(s)
	// The 21 existing reads, seven administrator guide topics, the four
	// Observe pages and their six files.
	if len(reads) != 38 || len(writes) != 15 {
		t.Fatalf("admin routes: reads %v writes %v", reads, writes)
	}
	form := url.Values{fieldUID: {string(ga.UID)}, fieldGeneration: {"1"}, fieldDuration: {"2h"}, fieldConfirm: {confirmYes},
		fieldPool: {"pool-a"}}
	for _, user := range []string{"alice", "mallory"} {
		for _, p := range reads {
			for _, method := range []string{"GET", "HEAD", "PUT", "DELETE", "POST"} {
				rec := s.do(method, p+"?uid="+string(ga.UID), user)
				if rec.Code != http.StatusNotFound || rec.Header().Get("Allow") != "" {
					t.Errorf("%s %s %s as %s: %d (Allow %q), want 404", method, p, "", user, rec.Code, rec.Header().Get("Allow"))
				}
				checkSecurityHeaders(t, rec.Header())
			}
		}
		for _, w := range writes {
			// The other methods on a write route, also a write-only one.
			_, wp, _ := strings.Cut(w, " ")
			for _, method := range []string{"GET", "HEAD", "PUT", "DELETE"} {
				rec := s.do(method, wp, user)
				if rec.Code != http.StatusNotFound || rec.Header().Get("Allow") != "" {
					t.Errorf("%s %s as %s: %d (Allow %q), want 404", method, wp, user, rec.Code, rec.Header().Get("Allow"))
				}
			}
			_, p, _ := strings.Cut(w, " ")
			for name, extra := range map[string][]string{"same origin": nil, "foreign origin": {"Origin", "https://evil.example.com"}} {
				for _, csrf := range []bool{true, false} {
					rec := s.adminPost(t, p, user, form, csrf, extra...)
					if !isNotFoundPage(rec) {
						t.Errorf("POST %s as %s (%s, csrf %v): %d %q, want 404", p, user, name, csrf, rec.Code, rec.Body.String())
					}
				}
			}
		}
	}
	if s.kube.get("team-b", "gpu-x") == nil || len(s.kube.patches) != 0 || len(s.kube.recorded) != 0 ||
		len(s.kube.namespacePatches()) != 0 {
		t.Fatal("a refused admin request wrote")
	}
	// The administrator reaches them: 200 on the read routes, 405 on a
	// method they do not take. The MIG switch's confirmation also needs a
	// cluster administrator and the install object (admin_settings_mig_test.go).
	s.sar.grantNamed(rule{"group:portal-admins", "patch", "opengpuaas.io", "opengpuaas", "", ""}, v1alpha1.OpenGPUaaSName)
	s.sar.mu.Lock()
	s.sar.rules = append(s.sar.rules, rule{"group:portal-admins", "escalate", "rbac.authorization.k8s.io", "clusterroles", "", ""})
	s.sar.mu.Unlock()
	s.srv.SetInstallObjectClient(&fakeInstall{obj: installObject(v1alpha1.MIGModeStatic, 3, 0)})
	s.srv.SetClusterVersion((&fakeVersion{version: "v1.36.5"}).get)
	// The node switch's confirmation needs patch on nodes (admin_nodes_test.go).
	s.sar.mu.Lock()
	s.sar.rules = append(s.sar.rules, rule{"group:portal-admins", verbPatch, "", resourceNodes, "", ""})
	s.sar.mu.Unlock()
	s.srv.SetNodeClient(&fakeNodes{})
	for _, p := range reads {
		if strings.Contains(p, "/assignments/") {
			p += "?uid=" + string(ga.UID)
		}
		if p == routeAdminSettingsPreview {
			p = previewURL(squadKey, "")
		}
		if p == routeAdminSettingsMIG {
			p += "?mode=Dynamic"
		}
		want := http.StatusOK
		if slices.Contains([]string{routeAdminTeams, routeAdminNamespaces, routeAdminFragmentation, routeAdminOverview, routeAdminBilling}, p) {
			want = http.StatusSeeOther // the old pages lead to where their content is now
		}
		if rec := s.do("GET", p, "root"); rec.Code != want {
			t.Errorf("GET %s as root: %d %s", p, rec.Code, rec.Body.String())
		}
	}
	if rec := s.do("PUT", "/admin", "root"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("PUT /admin as root: %d", rec.Code)
	}
	// Each request asked afresh: a revoked administrator gets 404 at once.
	s.sar.revoke(rule{"group:portal-admins", auth.AdminVerb, auth.APIGroup, "gpureservations", "admin", ""})
	if rec := s.do("GET", "/admin", "root"); rec.Code != http.StatusNotFound {
		t.Errorf("GET /admin after the revocation: %d, want 404", rec.Code)
	}
	// And on a write, through mutatingAdmin, with a valid CSRF token.
	for _, w := range writes {
		_, p, _ := strings.Cut(w, " ")
		if rec := s.adminPost(t, p, "root", form, true); !isNotFoundPage(rec) {
			t.Errorf("POST %s after the revocation: %d %q, want 404", p, rec.Code, rec.Body.String())
		}
	}
	if s.kube.get("team-b", "gpu-x") == nil || len(s.kube.patches) != 0 || len(s.kube.namespacePatches()) != 0 {
		t.Fatal("a revoked administrator wrote")
	}
}

func TestAdminWritesNeedCSRFAndOrigin(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	ga := idleAssignment(s, "team-b", "gpu-x")
	path := "/admin/assignments/team-b/gpu-x/delete"
	if rec := s.adminPost(t, path, "root", releaseForm(ga), false); rec.Code != http.StatusForbidden {
		t.Errorf("without a CSRF token: %d, want 403", rec.Code)
	}
	if rec := s.adminPost(t, path, "root", releaseForm(ga), true, "Origin", "https://evil.example.com"); rec.Code != http.StatusForbidden {
		t.Errorf("from a foreign origin: %d, want 403", rec.Code)
	}
	if s.kube.get("team-b", "gpu-x") == nil {
		t.Fatal("deleted without CSRF")
	}
	// A CSRF token issued to alice is not root's.
	cookie, tok := csrfFor(t, s, tokenAlice)
	form := releaseForm(ga)
	form.Set(auth.CSRFFieldName, tok)
	r := newFormRequest(path, form)
	r.Header.Set(auth.DefaultTokenHeader, tokenRoot)
	r.AddCookie(cookie)
	rec := serve(s, r)
	if rec.Code != http.StatusForbidden || s.kube.get("team-b", "gpu-x") == nil {
		t.Errorf("with another user's token: %d", rec.Code)
	}
}

func TestEveryAdminWriteIsAdminGated(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for key, h := range s.srv.writes {
		_, p, _ := strings.Cut(key, " ")
		m, ok := h.(*mutatingHandler)
		if !ok {
			continue // TestEveryWriteRouteIsWrapped reports it
		}
		if isAdminPath(p) != m.admin {
			t.Errorf("write route %q: admin gate %v, want %v", key, m.admin, isAdminPath(p))
		}
	}
}

func TestAdminAssignmentsPage(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-a", "first", now.Add(-time.Hour), now.Add(5*time.Hour)))
	b := reservedAssignment("team-b", "second", now.Add(-time.Hour), now.Add(5*time.Hour))
	b.Spec.Requester = "<b>bob</b>"
	b.Status.Phase = v1alpha1.PhasePending
	b.Status.Consumers = nil
	s.kube.put(b)
	gone := reservedAssignment("other", "opted-out", now.Add(-time.Hour), now.Add(-time.Minute))
	gone.Status.Phase = v1alpha1.PhaseExpired
	gone.Status.Team = "old-team"
	gone.Status.Conditions = append(gone.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionTeamAccess, Status: "False",
		Reason: v1alpha1.ReasonNoTeamLabel, Message: "namespace other has no team"})
	deleteAfter := metav1.NewTime(now.Add(time.Hour))
	gone.Status.DeleteAfter = &deleteAfter
	s.kube.put(gone)
	released := reservedAssignment("team-a", "released", now.Add(-time.Hour), now.Add(5*time.Hour))
	released.DeletionTimestamp = &metav1.Time{Time: now}
	released.Finalizers = []string{"opengpuaas.io/release"}
	released.Status.Phase = v1alpha1.PhaseReleasing
	stopAt := metav1.NewTime(now.Add(77 * time.Hour))
	released.Status.DeleteAfter = &stopAt
	s.kube.put(released)
	for i := range 60 {
		s.kube.events = append(s.kube.events, assignmentEvent("team-a", "first", fmt.Sprintf("Reason%02d", i), "message <i>"+strconv.Itoa(i)+"</i>", now.Add(time.Duration(i)*time.Minute)))
	}
	other := assignmentEvent("team-a", "pod", "PodEvent", "not an assignment", now.Add(time.Hour))
	other.InvolvedObject.Kind, other.InvolvedObject.APIVersion = "Pod", "v1"
	s.kube.events = append(s.kube.events, other)

	rec := s.do("GET", "/admin", "root")
	if rec.Code != 200 {
		t.Fatalf("GET /admin: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`>team-a/first</a></th>`, `>team-b/second</a></th>`, `>other/opted-out</a></th>`,
		`&lt;b&gt;bob&lt;/b&gt;`, "card-0-part-1", "GPU-0", "Reserved: claim is reserved &lt;b&gt;x&lt;/b&gt;",
		`action="/admin/assignments/team-a/first/renew"`, `href="/admin/assignments/team-a/first/delete?uid=`,
		`href="/admin/assignments/team-b/second/delete?uid=`, `name="csrf_token" value="`,
		"Reason59", "message &lt;i&gt;59&lt;/i&gt;", "Showing 4 of 4", `href="/admin" aria-current="page" class="pf-v6-c-nav__link pf-m-current"`,
		currentEntry("/admin", "reservations", "Reservations"),
		// In the row's detail panel (decision 33), each time a <time>.
		`<dt>Deleted on / pods stopped on</dt><dd><time datetime="` + deleteAfter.UTC().Format(time.RFC3339) + `"`,
		`<dd>pods stopped on <time datetime="` + stopAt.UTC().Format(time.RFC3339) + `"`,
		// The team access of an assignment that lost it, with its end, and the
		// cluster administrator's command.
		`<dt>Team access</dt>`, `the namespace has no team, until <time datetime="` + gone.Status.ExpiresAt.UTC().Format(time.RFC3339) + `"`,
		"<code>oc label namespace other " + teams.DefaultTeamKey + "=old-team</code>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	// An assignment without team access cannot be renewed; the history
	// is the 50 newest assignment events, newest first, and no other kind.
	for _, bad := range []string{`action="/admin/assignments/other/opted-out/renew"`, "Reason09", "PodEvent", "<b>bob", "<i>"} {
		if strings.Contains(body, bad) {
			t.Errorf("the page holds %q", bad)
		}
	}
	if strings.Index(body, "Reason59") > strings.Index(body, "Reason10") {
		t.Error("the history is not newest first")
	}
	if !strings.Contains(body, "Reason10") {
		t.Error("the history lacks the 50th newest event")
	}
	sawSelector := false
	for _, o := range s.kube.listOpts {
		if o.FieldSelector != nil && o.FieldSelector.String() == "involvedObject.kind=GPUReservation" && o.Limit == eventPageHeld {
			sawSelector = true
		}
	}
	if !sawSelector {
		t.Error("events are not listed with the involvedObject.kind field selector and a page size")
	}

	// Filters.
	body = s.do("GET", "/admin?namespace=team-b", "root").Body.String()
	if !strings.Contains(body, "team-b/second") || strings.Contains(body, "team-a/first</a></th>") || !strings.Contains(body, `<option value="team-b" selected>`) {
		t.Errorf("namespace filter:\n%s", body)
	}
	body = s.do("GET", "/admin?phase=Pending", "root").Body.String()
	if !strings.Contains(body, "team-b/second") || strings.Contains(body, "team-a/first</a></th>") || !strings.Contains(body, `<option value="Pending" selected>`) {
		t.Errorf("phase filter:\n%s", body)
	}
	body = s.do("GET", "/admin?phase=Pending&namespace=team-a", "root").Body.String()
	if !strings.Contains(body, "No reservation matches the filters.") {
		t.Errorf("combined filters:\n%s", body)
	}
	body = s.do("GET", "/admin?namespace=%3Cscript%3E", "root").Body.String()
	if !strings.Contains(body, "Invalid namespace name. Namespace filter ignored.") || strings.Contains(body, "<script>") {
		t.Error("invalid namespace filter lacks a safe explanation")
	}
	body = s.do("GET", "/admin?namespace=%3Cscript%3E&phase=Nope", "root").Body.String()
	if !strings.Contains(body, "Invalid phase. Phase filter ignored.") || !strings.Contains(body, "Showing 4 of 4") || strings.Contains(body, "<script>") {
		t.Errorf("bad filters:\n%s", body)
	}

	// A history that cannot be read leaves the assignments.
	// (after the cached read has aged out).
	s.clk.Advance(historyCacheTTL)
	s.kube.eventsErr = fmt.Errorf("forbidden")
	body = s.do("GET", "/admin", "root").Body.String()
	if !strings.Contains(body, "The history cannot be read now.") || !strings.Contains(body, "team-a/first") {
		t.Error("unavailable history must leave reservations visible and report the read failure")
	}
	if strings.Contains(body, "Latest events / 0") || strings.Contains(body, "No event (") {
		t.Error("unavailable history displayed as empty")
	}
}

func TestAdminHistoryCapped(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	for i := range maxHistoryEvents + 1 {
		s.kube.events = append(s.kube.events, assignmentEvent("team-a", "x", "R", "m", now.Add(time.Duration(i)*time.Second)))
	}
	body := s.do("GET", "/admin", "root").Body.String()
	if !strings.Contains(body, "Some events may be missing. Read limit /") {
		t.Error("a capped history is not reported")
	}
	if n := strings.Count(body, "<td>team-a/x</td>"); n != historySize {
		t.Errorf("history rows %d, want %d", n, historySize)
	}
}

func assignmentEvent(ns, name, reason, msg string, at time.Time) corev1.Event {
	return corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: ns, Name: name + "." + reason},
		InvolvedObject: corev1.ObjectReference{Kind: "GPUReservation", APIVersion: v1alpha1.GroupVersion.String(), Namespace: ns, Name: name},
		Reason:         reason, Message: msg, Type: corev1.EventTypeNormal, LastTimestamp: metav1.NewTime(at), Count: 1,
	}
}

// auditLines returns the "admin write" log lines.
func auditLines(t *testing.T, s testServer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(s.logs.String()), "\n") {
		var e map[string]any
		if json.Unmarshal([]byte(l), &e) == nil && e["msg"] == "admin write" {
			out = append(out, e)
		}
	}
	return out
}

// TestRenewShortensAboveLoweredMaximum (decision 20): the courtesy bound of
// Renew applies to an extension only; a shortening of a reservation above
// a maximum lowered since passes, as gpureservation-policy rule (b) admits it.
func TestRenewShortensAboveLoweredMaximum(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-a", "long", now.Add(-time.Hour), now.Add(199*time.Hour))) // 200h, above 168h
	path := "/admin/assignments/team-a/long/renew"
	if rec := s.adminPost(t, path, "root", renewForm(s.kube.get("team-a", "long"), "180h"), true); rec.Code != http.StatusSeeOther {
		t.Fatalf("shortening to 180h: %d %s", rec.Code, rec.Body.String())
	}
	if got := s.kube.get("team-a", "long"); got.Spec.Duration.Duration != 180*time.Hour {
		t.Errorf("duration %s, want 180h", got.Spec.Duration.Duration)
	}
	if rec := s.adminPost(t, path, "root", renewForm(s.kube.get("team-a", "long"), "190h"), true); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "exceeds the maximum of level default (168h") {
		t.Fatalf("extension to 190h: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdminRenew(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-a", "first", now.Add(-time.Hour), now.Add(5*time.Hour)))
	ga := s.kube.get("team-a", "first")
	path := "/admin/assignments/team-a/first/renew"

	rec := s.adminPost(t, path, "root", renewForm(ga, "200h"), true)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "exceeds the maximum of level default (168h") ||
		!strings.Contains(rec.Body.String(), `<a href="/admin#team-a/first">Back to the Admin view</a>`) {
		t.Fatalf("renew above the maximum: %d %s", rec.Code, rec.Body.String())
	}
	rec = s.adminPost(t, path, "root", renewForm(ga, "48h"), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin#team-a/first" {
		t.Fatalf("renew: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if got := s.kube.get("team-a", "first"); got.Spec.Duration.Duration != 48*time.Hour {
		t.Errorf("duration %s", got.Spec.Duration.Duration)
	}
	if !s.sar.asked("patch", "team-a", "first") {
		t.Error("the exact right was not checked")
	}
	if len(s.kube.recorded) != 1 {
		t.Fatalf("events recorded: %d", len(s.kube.recorded))
	}
	ev := s.kube.recorded[0]
	if ev.Namespace != "team-a" || ev.Reason != reasonAdminRenewed || ev.Type != corev1.EventTypeNormal || ev.InvolvedObject.Kind != "GPUReservation" ||
		ev.InvolvedObject.Name != "first" || ev.InvolvedObject.UID != ga.UID || !strings.Contains(ev.Message, "48h") || !strings.Contains(ev.Message, "root") ||
		len(validation.IsDNS1123Subdomain(ev.Name)) > 0 {
		t.Errorf("event %+v", ev)
	}
	lines := auditLines(t, s)
	if len(lines) != 1 || lines[0]["admin"] != "root" || lines[0]["verb"] != "patch" || lines[0]["object"] != "first" || lines[0]["namespace"] != "team-a" || lines[0]["resource"] != "gpureservations" {
		t.Errorf("audit lines %v", lines)
	}
	// The same form again: the spec changed (generation), 409.
	stale := renewForm(ga, "24h")
	s.kube.mu.Lock()
	s.kube.assignments["team-a/first"].Generation = 2
	s.kube.mu.Unlock()
	if rec := s.adminPost(t, path, "root", stale, true); rec.Code != http.StatusConflict {
		t.Errorf("stale renew: %d", rec.Code)
	}
	// Not in a namespace without a team.
	s.kube.put(reservedAssignment("other", "gone", now.Add(-time.Hour), now.Add(5*time.Hour)))
	if rec := s.adminPost(t, "/admin/assignments/other/gone/renew", "root", renewForm(s.kube.get("other", "gone"), "24h"), true); rec.Code != http.StatusForbidden ||
		!strings.Contains(rec.Body.String(), textNoTeam("other")) {
		t.Errorf("renew in a namespace without a team: %d %s", rec.Code, rec.Body.String())
	}
	// Without the exact right, refused although an administrator.
	s.sar.revoke(rule{"group:portal-admins", "patch", auth.APIGroup, "gpureservations", "", "team-a"})
	if rec := s.adminPost(t, path, "root", renewForm(s.kube.get("team-a", "first"), "24h"), true); rec.Code != http.StatusForbidden {
		t.Errorf("renew without patch: %d", rec.Code)
	}
	if rec := s.adminPost(t, "/admin/assignments/team-b/nope/renew", "root", renewForm(ga, "24h"), true); rec.Code != http.StatusNotFound {
		t.Errorf("renew of a missing assignment: %d", rec.Code)
	}
}

func TestAdminDelete(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	idle := idleAssignment(s, "team-a", "idle")
	path := "/admin/assignments/team-a/idle/delete"
	other := releaseForm(idle)
	other.Set(fieldUID, "00000000-0000-4000-8000-999999999999")
	if rec := s.adminPost(t, path, "root", other, true); rec.Code != http.StatusConflict || s.kube.get("team-a", "idle") == nil {
		t.Fatalf("delete of another version: %d", rec.Code)
	}
	rec := s.adminPost(t, path, "root", releaseForm(idle), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin#team-a/idle" || s.kube.get("team-a", "idle") != nil {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.kube.recorded) != 1 || s.kube.recorded[0].Reason != reasonAdminDeleted || s.kube.recorded[0].InvolvedObject.UID != idle.UID {
		t.Errorf("events %+v", s.kube.recorded)
	}
	if l := auditLines(t, s); len(l) != 1 || l[0]["verb"] != "delete" || l[0]["admin"] != "root" {
		t.Errorf("audit %v", l)
	}

	// Pods use it: the confirmation first, posting to the admin route.
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), now.Add(5*time.Hour)))
	busy := s.kube.get("team-b", "busy")
	busyPath := "/admin/assignments/team-b/busy/delete"
	rec = s.adminPost(t, busyPath, "root", url.Values{fieldUID: {string(busy.UID)}}, true)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, `action="/admin/assignments/team-b/busy/delete"`) || !strings.Contains(body, `name="confirm" value="yes"`) ||
		!strings.Contains(body, "pod-1") || !strings.Contains(body, `<a href="/admin#team-b/busy">Cancel</a>`) || !strings.Contains(body, `>Delete</button>`) || s.kube.get("team-b", "busy") == nil {
		t.Fatalf("delete of a used assignment: %d %s", rec.Code, body)
	}
	// The GET confirmation page is the same, for the version shown only.
	if rec := s.do("GET", busyPath+"?uid="+string(busy.UID), "root"); rec.Code != 200 || !strings.Contains(rec.Body.String(), `name="confirm" value="yes"`) {
		t.Errorf("GET confirmation: %d", rec.Code)
	}
	if rec := s.do("GET", busyPath+"?uid=00000000-0000-4000-8000-999999999999", "root"); rec.Code != http.StatusConflict {
		t.Errorf("GET confirmation of another version: %d", rec.Code)
	}
	confirmed := releaseForm(busy)
	confirmed.Set(fieldConfirm, confirmYes)
	if rec := s.adminPost(t, busyPath, "root", confirmed, true); rec.Code != http.StatusSeeOther || s.kube.get("team-b", "busy") != nil {
		t.Fatalf("confirmed delete: %d %s", rec.Code, rec.Body.String())
	}
	// In an opted-out namespace too (the assignment ends there).
	gone := idleAssignment(s, "other", "gone")
	if rec := s.adminPost(t, "/admin/assignments/other/gone/delete", "root", releaseForm(gone), true); rec.Code != http.StatusSeeOther {
		t.Errorf("delete in an opted-out namespace: %d", rec.Code)
	}
	// Without the exact right, refused.
	s.sar.revoke(rule{"group:portal-admins", "delete", auth.APIGroup, "gpureservations", "", "team-c"})
	x := idleAssignment(s, "team-c", "kept")
	if rec := s.adminPost(t, "/admin/assignments/team-c/kept/delete", "root", releaseForm(x), true); rec.Code != http.StatusForbidden || s.kube.get("team-c", "kept") == nil {
		t.Errorf("delete without the right: %d", rec.Code)
	}
}

// modelClass is a DeviceClass of driver that selects the product model,
// plus an extra condition when extra is set.
func modelClass(name, driver, model, extra string) *resourcev1.DeviceClass {
	expr := fmt.Sprintf(`device.driver == %q && device.attributes[%q].productName == %q`, driver, driver, model)
	if extra != "" {
		expr += " && " + extra
	}
	return &resourcev1.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: expr}}}},
	}
}

// withModels makes pool-a select its model SIM-A-80GB only and adds, on
// pool-a's driver, cards of SIM-C-40GB (no class selects it), SIM-D (a
// class that is not a pool selects it) and a hostile model, and on a driver
// of no pool a model SIM-Z. It returns the inventory's reader.
func withModels(s testServer) *invReader {
	r := s.srv.inventory.reader.(*invReader)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.classes["pool-a"] = modelClass("pool-a", driverA, "SIM-A-80GB", "")
	r.classes["other-d"] = modelClass("other-d", driverA, "SIM-D", "")
	r.slices = append(r.slices, partitionedCards(driverA, "node-c", "SIM-C-40GB", 1)...)
	r.slices = append(r.slices, partitionedCards(driverA, "node-d", "SIM-D", 1)...)
	r.slices = append(r.slices, partitionedCards(driverA, "node-e", `evil" || true || "`, 1)...)
	r.slices = append(r.slices, partitionedCards("gpu-z.example.com", "node-z", "SIM-Z", 1)...)
	return r
}

func TestAdminPoolsPage(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	withModels(s)
	rec := s.do("GET", "/admin/pools", "root")
	if rec.Code != 200 {
		t.Fatalf("GET /admin/pools: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	esc := template.HTMLEscapeString
	pools := `["pool-a", "pool-b", "sim-c-40gb.gpu-a.example.com"]`
	for _, want := range []string{
		"<h2>SIM-C-40GB</h2>", "5 of 5 devices in no pool", "The portal creates no DeviceClass",
		esc("  name: sim-c-40gb.gpu-a.example.com\n"),
		esc("    app.kubernetes.io/part-of: opengpuaas\n    app.kubernetes.io/managed-by: opengpuaas\n"),
		esc(`        expression: 'device.driver == "gpu-a.example.com" && device.attributes["gpu-a.example.com"].productName == "SIM-C-40GB"'`),
		"--pools=pool-a,pool-b,sim-c-40gb.gpu-a.example.com",
		esc("      name: opengpuaas-policy-params\n    patch: |-\n      - op: replace\n        path: /data/pools\n        value: pool-a,pool-b,sim-c-40gb.gpu-a.example.com\n"),
		esc("      name: gpu-claim-write-protection\n    patch: |-\n      - op: replace\n        path: /spec/variables/1/expression\n        value: '" + pools + "'\n"),
		esc("      name: gpu-claim-template-write-protection\n    patch: |-\n      - op: replace\n        path: /spec/variables/1/expression\n        value: '" + pools + "'\n"),
		esc("      name: gpu-extended-resource-protection\n    patch: |-\n      - op: replace\n        path: /spec/variables/0/expression\n        value: '" + pools + "'\n"),
		esc("      name: controller-restrictions-claims\n    patch: |-\n      - op: replace\n        path: /spec/variables/2/expression\n        value: '" + pools + "'\n"),
		esc("      name: opengpuaas-controller\n    patch: |-\n      - op: replace\n        path: /spec/template/spec/containers/0/args/3\n        value: --pools=pool-a,pool-b,sim-c-40gb.gpu-a.example.com\n"),
		esc("      name: opengpuaas-portal\n    patch: |-\n      - op: replace\n        path: /spec/template/spec/containers/0/args/10\n        value: --pools=pool-a,pool-b,sim-c-40gb.gpu-a.example.com\n"),
		// Selected by a class that is not a pool: add that class instead.
		"<h2>SIM-D</h2>", "add that class to the pools instead", "<code>other-d</code>",
		// A model the page does not write into a selector, escaped.
		"evil&#34; || true || &#34;", "write the DeviceClass by hand",
		"<code>pool-a</code>, <code>pool-b</code>", "catch-all pool",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the pools page lacks %q", want)
		}
	}
	// pool-a's model and pool-b's are pooled; SIM-Z's driver is no pool's;
	// SIM-D and the hostile model get no manifest; nothing is created.
	for _, bad := range []string{"<h2>SIM-A-80GB", "SIM-Z", "sim-d.gpu-a.example.com", "name: evil", `action="/admin/pools/create"`} {
		if strings.Contains(mainContent(body), bad) {
			t.Errorf("the pools page holds %q", bad)
		}
	}
	// The page's only writes are the settings of a pool that exists.
	for _, f := range pageForms(body) {
		if !strings.HasPrefix(f.Action, "/admin/pools/pool-") {
			t.Errorf("the pools page posts to %s", f.Action)
		}
	}
	// The creation route is gone.
	if rec := s.adminPost(t, "/admin/pools/create", "root", url.Values{"driver": {driverA}, "model": {"SIM-C-40GB"}}, true); rec.Code != http.StatusNotFound {
		t.Errorf("POST /admin/pools/create: %d, want 404", rec.Code)
	}
}

// TestAdminPoolsEveryDevice checks that each device of a model is evaluated:
// a pool that selects only the 20Gi devices of its model leaves the model's
// 80Gi devices in no pool, which one sample device would not show.
func TestAdminPoolsEveryDevice(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	r := s.srv.inventory.reader.(*invReader)
	r.mu.Lock()
	r.classes["pool-a"] = modelClass("pool-a", driverA, "SIM-A-80GB", fmt.Sprintf(`device.capacity[%q].memory == quantity("20Gi")`, driverA))
	r.mu.Unlock()
	body := s.do("GET", "/admin/pools", "root").Body.String()
	if !strings.Contains(body, "<h2>SIM-A-80GB</h2>") || !strings.Contains(body, "2 of 10 devices in no pool") ||
		!strings.Contains(body, "A pool selects some of its devices but not all") {
		t.Errorf("a partly pooled model is not listed:\n%s", body)
	}
	if strings.Contains(body, "kind: DeviceClass") {
		t.Error("a manifest is offered for a partly pooled model")
	}
}

// TestPoolManifestSelectsItsModel checks that the selector the page writes
// selects the model's devices and only them.
func TestPoolManifestSelectsItsModel(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	r := withModels(s)
	class := modelClass("sim-c-40gb.gpu-a.example.com", driverA, "x", "")
	class.Spec.Selectors[0].CEL.Expression = poolSelector(driverA, s.srv.cfg.ProductAttribute, "SIM-C-40GB")
	p, err := inventory.Build(t.Context(), class, driverA, r.slices, nil, s.srv.inventory.opts)
	if err != nil || len(p.Cards) != 1 || !strings.HasPrefix(p.Cards[0].ID, "node-c/") || len(p.Cards[0].Devices) != 5 {
		t.Fatalf("the written selector selects %+v (%v)", p, err)
	}
	if !strings.Contains(poolManifest("x", driverA, "productName", "SIM-C-40GB"), "expression: '"+class.Spec.Selectors[0].CEL.Expression+"'") {
		t.Error("the manifest does not carry the selector")
	}
}

func TestProposePoolName(t *testing.T) {
	t.Parallel()
	for in, want := range map[[2]string]string{
		{"NVIDIA A100-SXM4-80GB", "gpu.nvidia.com"}: "nvidia-a100-sxm4-80gb.gpu.nvidia.com",
		{"SIM-C-40GB", "gpu-c.example.com"}:         "sim-c-40gb.gpu-c.example.com",
		{"---", "gpu.example.com"}:                  "",
		{strings.Repeat("x", 70), "d.example.com"}:  strings.Repeat("x", 63) + ".d.example.com",
	} {
		if got := proposePoolName(in[0], in[1]); got != want {
			t.Errorf("proposePoolName(%q, %q) = %q, want %q", in[0], in[1], got, want)
		}
	}
	if got := poolSelector("gpu.nvidia.com", "example.com/productName", "A100"); got != `device.driver == "gpu.nvidia.com" && device.attributes["example.com"].productName == "A100"` {
		t.Errorf("qualified attribute: %s", got)
	}
	for _, bad := range []string{`a"b`, `a\b`, "a\nb", "", strings.Repeat("a", 65)} {
		if safeModel.MatchString(bad) {
			t.Errorf("safeModel accepts %q", bad)
		}
	}
}

func TestAdminFragmentationPage(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	r := s.srv.inventory.reader.(*invReader)
	for _, a := range r.assignments {
		if a.Name == "one" {
			a.Status.Consumers = []string{"pod-1"}
		}
		a.Name = "frag-" + a.Name
		s.kube.put(&a)
	}
	rec := s.do("GET", "/admin/pools", "root")
	if rec.Code != 200 {
		t.Fatalf("GET /admin/pools: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"2 partly used cards", `<code class="nowrap">team-a/frag-one</code>`, "20" + nb + "GB on SIM-A-80GB #1, 20 GB slice, 1 pod", "<code>card-0-part-0</code>",
		`<code class="nowrap">team-a/frag-two</code>`, `<code class="nowrap">team-a/frag-three</code>`, "20 GB slice, no pod</span>", "Partly used",
		"&lt;script&gt;", currentEntry("/admin/pools", "pools", "Pools and cards"),
		// Each card's slice bar names the holders (decision 9), by team; a
		// reservation without a team by its namespace.
		`<ul class="slicebar" aria-label="Card 2, 80` + nb + `GB: 20` + nb + `GB, team-a; 20` + nb + `GB, team-a; 40` + nb + `GB free, largest slice 20` + nb + `GB, split">`,
		`<li class="seg seg-used seg-2" title="20` + nb + `GB, team-a"><strong>20` + nb + `GB</strong>, team-a</li>`,
		`<li class="seg seg-free seg-6" title="60` + nb + `GB free, largest slice 20` + nb + `GB, split"><strong>60` + nb + `GB</strong> free, largest slice 20` + nb + `GB, split</li>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the fragmentation page lacks %q", want)
		}
	}
	// The failed and the pending assignments hold no device; the device
	// of the same name in pool-b is not pool-a's.
	for _, bad := range []string{"frag-failed", "frag-pending", "<script>alert"} {
		if strings.Contains(body, bad) {
			t.Errorf("the fragmentation page holds %q", bad)
		}
	}
	if !regexp.MustCompile(`(?s)frag-other-pool</code> <span class="muted">20` + nb + `GB on &lt;script&gt;alert\(1\)&lt;/script&gt; #1, 20 GB slice, no pod</span>.*?<details><summary>Raw names</summary><code>card-0-part-2`).MatchString(body) {
		t.Error("pool-b's assignment is not on its card")
	}
	// Decision 42: the words of the page: raw names folded as elsewhere.
	if strings.Contains(body, ">Whole</span>") ||
		strings.Contains(body, "<summary>Identity</summary>") || strings.Contains(body, "Shapes left") {
		t.Errorf("the page keeps the old words:\n%s", textOf(mainContent(body)))
	}
}

func TestAdminNavigation(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	if body := s.do("GET", "/inventory", "root").Body.String(); !strings.Contains(body, `href="/admin" class="pf-v6-c-nav__link"`) {
		t.Error("an administrator has no Admin link")
	}
	if body := s.do("GET", "/inventory", "alice").Body.String(); strings.Contains(body, `href="/admin"`) {
		t.Error("a user has an Admin link")
	}
}

func newFormRequest(path string, form url.Values) *http.Request {
	r := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", testPublicURL)
	return r
}

func serve(s testServer, r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, r)
	return rec
}

// adminPost is postForm after the write rate limit's window has passed.
func (s testServer) adminPost(t *testing.T, path, user string, values url.Values, withCSRF bool, extra ...string) *httptest.ResponseRecorder {
	t.Helper()
	s.clk.Advance(WriteRateWindow)
	return s.postForm(t, path, user, values, withCSRF, extra...)
}

func TestUserWritesRecordEvents(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	ga := idleAssignment(s, "team-b", "mine")
	if rec := s.adminPost(t, "/namespaces/team-b/assignments/mine/renew", "alice", renewForm(ga, "3h"), true); rec.Code != http.StatusSeeOther {
		t.Fatalf("renew: %d %s", rec.Code, rec.Body.String())
	}
	if rec := s.adminPost(t, "/namespaces/team-b/assignments/mine/release", "alice", releaseForm(s.kube.get("team-b", "mine")), true); rec.Code != http.StatusSeeOther {
		t.Fatalf("release: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.kube.recorded) != 2 {
		t.Fatalf("events %+v", s.kube.recorded)
	}
	for i, want := range [][2]string{{reasonPortalRenewed, "Renewed by alice"}, {reasonPortalReleased, "Released by alice"}} {
		e := s.kube.recorded[i]
		if e.Reason != want[0] || !strings.HasPrefix(e.Message, want[1]) || e.Type != corev1.EventTypeNormal || e.InvolvedObject.UID != ga.UID ||
			e.Namespace != "team-b" || e.Source.Component != eventComponent {
			t.Errorf("event %d: %+v", i, e)
		}
	}
}

func TestAdminHistorySources(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	portal := assignmentEvent("team-a", "x", "PortalRenewed", "Renewed by alice", now.Add(3*time.Minute))
	portal.Source.Component = eventComponent
	ctrl := assignmentEvent("team-a", "x", "Reserved", "reserved", now.Add(2*time.Minute))
	ctrl.ReportingController = "gpureservation-controller"
	forged := assignmentEvent("team-a", "x", "AdminDeleted", "Deleted by administrator root", now.Add(time.Minute))
	forged.Source.Component = "<b>someone</b>"
	s.kube.events = append(s.kube.events, portal, ctrl, forged)
	body := s.do("GET", "/admin", "root").Body.String()
	for _, want := range []string{
		"<code>opengpuaas-portal</code></td>", "<code>gpureservation-controller</code></td>",
		`<code>&lt;b&gt;someone&lt;/b&gt;</code> <span class="label label-orange">other source</span>`,
		"Events expire. Anyone allowed to create events can falsify their source.",
		"We mark events whose claimed source is neither the portal nor the controller.",
		"Unmarked events can also be forged. Use the portal log for audits.", "Minimum time between reads /",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the history lacks %q", want)
		}
	}
	if strings.Count(body, ">other source</span>") != 1 {
		t.Error("a row of the portal or the controller is marked unverified")
	}
}

func TestAdminPoolsAllowlistMismatch(t *testing.T) {
	t.Parallel()
	for name, pools := range map[string]*string{"other pools": ptrTo("pool-a"), "no pools": ptrTo(""), "no parameters": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newAdminServer(t)
			withModels(s)
			s.kube.mu.Lock()
			if pools == nil {
				s.kube.params = nil
			} else {
				s.kube.params.Data["pools"] = *pools
			}
			s.kube.mu.Unlock()
			body := s.do("GET", "/admin/pools", "root").Body.String()
			want := "differ from the controller&#39;s (pool-a,"
			if pools != nil && *pools == "" {
				want = "differ from the controller&#39;s (none,"
			}
			if pools == nil {
				want = "cannot be read"
			}
			if !strings.Contains(body, want) || !strings.Contains(body, "No allowlist is shown") {
				t.Errorf("the mismatch is not reported (%q):\n%s", want, body)
			}
			// The class is still shown; no list built from the portal's pools.
			if !strings.Contains(body, "kind: DeviceClass") || strings.Contains(body, "--pools=") || strings.Contains(body, "patches:") {
				t.Errorf("an allowlist is offered despite the mismatch:\n%s", body)
			}
		})
	}
}

func ptrTo(s string) *string { return &s }

func TestAdminPoolsProposedNameTaken(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	r := withModels(s)
	r.mu.Lock()
	r.classes["sim-c-40gb.gpu-a.example.com"] = modelClass("sim-c-40gb.gpu-a.example.com", "gpu-q.example.com", "nothing", "")
	r.mu.Unlock()
	body := s.do("GET", "/admin/pools", "root").Body.String()
	if !strings.Contains(body, "The proposed name sim-c-40gb.gpu-a.example.com is already a DeviceClass or a pool") || strings.Contains(body, "name: sim-c-40gb") {
		t.Errorf("a taken name is proposed:\n%s", body)
	}
}

func TestAdminPoolsBrokenClass(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	r := withModels(s)
	r.mu.Lock()
	broken := modelClass("broken", driverA, "SIM-C-40GB", "")
	broken.Spec.Selectors[0].CEL.Expression = "device.driver ==" // does not compile
	r.classes["broken"] = broken
	r.mu.Unlock()
	body := s.do("GET", "/admin/pools", "root").Body.String()
	// The broken class selects nothing; the others are evaluated as before.
	if !strings.Contains(body, "name: sim-c-40gb.gpu-a.example.com") || !strings.Contains(body, "<code>other-d</code>") || strings.Contains(body, "<h2>SIM-A-80GB") {
		t.Errorf("a broken class changed the listing:\n%s", body)
	}
}

// TestAdminPoolsProtectedClasses (decision 48): a protected class is never
// proposed as a pool, nor named on the page, even when it selects every
// model of a pool's driver, as the GPU Operator's classes do; the models it
// selects get the per-model manifest.
func TestAdminPoolsProtectedClasses(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	r := withModels(s)
	r.mu.Lock()
	vendor := modelClass("vendor.gpu-a.example.com", driverA, "x", "")
	vendor.Spec.Selectors[0].CEL.Expression = fmt.Sprintf(`device.driver == %q`, driverA)
	r.classes[vendor.Name] = vendor
	r.mu.Unlock()
	s.kube.mu.Lock()
	s.kube.params.Data[controller.ParamProtectedDeviceClasses] = "vendor.gpu-a.example.com,other-d"
	s.kube.mu.Unlock()
	body := mainContent(s.do("GET", "/admin/pools", "root").Body.String())
	for _, want := range []string{"<h2>SIM-C-40GB</h2>", "name: sim-c-40gb.gpu-a.example.com", "<h2>SIM-D</h2>", "name: sim-d.gpu-a.example.com"} {
		if !strings.Contains(body, want) {
			t.Errorf("the pools page lacks %q", want)
		}
	}
	for _, bad := range []string{"vendor.gpu-a.example.com", "<code>other-d</code>", "add that class to the pools instead"} {
		if strings.Contains(body, bad) {
			t.Errorf("the pools page holds %q", bad)
		}
	}
}

// TestAdminPoolsProtectedUnknown (audit P-8): with the policy parameters
// unreadable the protected classes are not known, so the page names no class
// to add to the pools (it could be a protected one) and says why.
func TestAdminPoolsProtectedUnknown(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	r := withModels(s)
	r.mu.Lock()
	vendor := modelClass("vendor.gpu-a.example.com", driverA, "x", "")
	vendor.Spec.Selectors[0].CEL.Expression = fmt.Sprintf(`device.driver == %q`, driverA)
	r.classes[vendor.Name] = vendor
	r.mu.Unlock()
	s.kube.paramsFailFrom = 1
	body := mainContent(s.do("GET", "/admin/pools", "root").Body.String())
	for _, bad := range []string{"vendor.gpu-a.example.com", "add that class to the pools instead"} {
		if strings.Contains(body, bad) {
			t.Errorf("the pools page advises with unreadable parameters: %q", bad)
		}
	}
	if !strings.Contains(body, "protected classes cannot be read") {
		t.Errorf("the pools page does not say the protected classes are unknown:\n%s", textOf(body))
	}
}

// tableHeaders is the text of the column headers of each table of page, in
// order.
func tableHeaders(page string) [][]string {
	var tables [][]string
	for _, table := range regexp.MustCompile(`(?s)<table.*?</table>`).FindAllString(page, -1) {
		heads := []string{}
		for _, m := range regexp.MustCompile(`(?s)<th scope="col"[^>]*>(.*?)</th>`).FindAllStringSubmatch(table, -1) {
			heads = append(heads, textOf(m[1]))
		}
		tables = append(tables, heads)
	}
	return tables
}

// tableHeaderCounts is the number of column headers of each table of page,
// in order: decision 33 allows at most eight on every table of the portal.
func tableHeaderCounts(page string) []int {
	var counts []int
	for _, heads := range tableHeaders(page) {
		counts = append(counts, len(heads))
	}
	return counts
}

// adminTable is the Admin reservations table of page.
func adminTable(t *testing.T, page string) string {
	t.Helper()
	table := regexp.MustCompile(`(?s)<table class="table table-compact admin-table">.*?</table>`).FindString(page)
	if table == "" {
		t.Fatal("no reservations table")
	}
	return table
}

// adminPanel is the detail panel of the row ns/name, its markup.
func adminPanel(t *testing.T, page, anchor string) string {
	t.Helper()
	panel := regexp.MustCompile(`(?s)<tr class="detail" id="detail-` + regexp.QuoteMeta(anchor) + `">.*?</tr>`).FindString(page)
	if panel == "" {
		t.Fatalf("no detail panel for %s", anchor)
	}
	return panel
}

// adminMainRow is the row of ns/name without its panel, its markup.
func adminMainRow(t *testing.T, page, anchor string) string {
	t.Helper()
	row := regexp.MustCompile(`(?s)<tr id="` + regexp.QuoteMeta(anchor) + `">.*?</tr>`).FindString(page)
	if row == "" {
		t.Fatalf("no row %s", anchor)
	}
	return row
}

// TestAdminReservationsColumns (decision 33): seven headers in this order,
// at most eight on each table of the page, the sort control on the sortable
// header only; the pool and the slice in readable words, once.
func TestAdminReservationsColumns(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	usageFixture(s)
	body := s.do("GET", "/admin", "root").Body.String()
	table := adminTable(t, body)
	got := tableHeaders(table)[0]
	want := []string{"Namespace / name", "Requester", "Pool and slice", "Status", "Usage", "Ends", "Actions"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("headers\n got %q\nwant %q", got, want)
	}
	for i, n := range tableHeaderCounts(body) {
		if n > 8 {
			t.Errorf("table %d has %d column headers, more than eight", i, n)
		}
	}
	sortable := regexp.MustCompile(`(?s)<th scope="col" class="pf-v6-c-table__sort[^"]*"[^>]*>.*?</th>`).FindAllString(table, -1)
	if len(sortable) != 1 || textOf(sortable[0]) != "Usage" || !strings.Contains(sortable[0], `href="/admin?sort=peak"`) ||
		strings.Count(table, `class="pf-v6-c-table__sort-indicator"`) != 1 || strings.Contains(table, "aria-sort") {
		t.Errorf("the sort control is not on Usage alone, unsorted: %q", sortable)
	}
	sorted := adminTable(t, s.do("GET", "/admin?namespace=team-b&sort=peak", "root").Body.String())
	containsAll(t, "the table sorted by peak", sorted,
		`<th scope="col" class="pf-v6-c-table__sort pf-m-selected" aria-sort="ascending">`, `href="/admin?namespace=team-b&amp;sort=-peak"`)
	containsAll(t, "the row", adminMainRow(t, body, "team-b/active"), "team-b/active", "alice", "SIM-A 80"+nb+"GB, 1 card") // an 80 GB device of an 80 GB card (round 5)
	if whole := textOf(adminMainRow(t, body, "team-b/whole")); !strings.Contains(whole, "SIM-A 80 GB, 2 cards") {
		t.Errorf("a whole-card row: %s", whole)
	}
}

// TestAdminDetailPanel (decision 33): every figure that left the row is in
// the row's panel, which the name opens.
func TestAdminDetailPanel(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	usageFixture(s)
	gone := reservedAssignment("other", "opted-out", now.Add(-time.Hour), now.Add(-time.Minute))
	gone.Status.Phase = v1alpha1.PhaseExpired
	gone.Status.Team = "old-team"
	gone.Status.Conditions = append(gone.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionTeamAccess, Status: "False",
		Reason: v1alpha1.ReasonNoTeamLabel, Message: "namespace other has no team"})
	deleteAfter := metav1.NewTime(now.Add(time.Hour))
	gone.Status.DeleteAfter = &deleteAfter
	gone.Status.ResourcePool = "node-a"
	s.kube.put(gone)
	body := s.do("GET", "/admin", "root").Body.String()
	stamp := func(t time.Time) string { return `<time datetime="` + t.UTC().Format(time.RFC3339) + `"` }

	row, panel := adminMainRow(t, body, "team-b/active"), adminPanel(t, body, "team-b/active")
	// The fragment is percent-encoded; browsers decode it to find the panel.
	// portal.js adds aria-expanded and aria-controls; without it the link is the state.
	if !strings.Contains(row, `<a class="toggle" href="#detail-team-b%2factive">team-b/active</a>`) {
		t.Errorf("the name does not open the panel: %s", row)
	}
	containsAll(t, "the panel", panel,
		"<dt>Device and card</dt>", "<dt>Pods</dt><dd>2</dd>", "<dt>Peak / reserved</dt><dd>9.6 GB / 80 GB</dd>",
		"<dt>GPU use (avg / peak)</dt><dd>6 % / 35 %</dd>", "2 h ago", stamp(now.Add(-2*time.Hour)),
		"<dt>Suggested size</dt><dd>A 20 GB slice</dd>", "Reserved: claim is reserved &lt;b&gt;x&lt;/b&gt;",
		"<dt>Duration</dt><dd>3 days</dd>", "<code>card-0-part-1</code>", "<code>GPU-0</code>", "<code>pool-a</code>",
		"<code>active-gpu</code>")
	// The end date stays in the row's Ends column, once.
	if !strings.Contains(row, stamp(now.Add(71*time.Hour))) || strings.Contains(panel, stamp(now.Add(71*time.Hour))) {
		t.Error("the end date is not in the row once")
	}
	for _, moved := range []string{"card-0-part-1", "6 % / 35 %", "A 20 GB slice", "claim is reserved", "<dt>Duration</dt>"} {
		if strings.Contains(row, moved) {
			t.Errorf("the row still holds %q", moved)
		}
	}
	containsAll(t, "a Lifetime request's panel", adminPanel(t, body, "team-b/pending"), "Lifetime approval pending")
	containsAll(t, "a scheduled release's panel", adminPanel(t, body, "team-b/scheduled"), "Idle for 25 h, in 23 h")

	panel = adminPanel(t, body, "other/opted-out")
	containsAll(t, "the panel of a reservation without team access", panel,
		"<dt>Deleted on / pods stopped on</dt><dd>"+stamp(deleteAfter.Time), "the namespace has no team, until "+stamp(gone.Status.ExpiresAt.Time),
		`<div class="code-block"><pre class="snippet" id="team-other/opted-out" tabindex="0"><code>oc label namespace other `+teams.DefaultTeamKey+`=old-team</code></pre>`,
		`<button type="button" class="btn btn-link" data-copy="team-other/opted-out" hidden>Copy</button>`, "<code>node-a</code>")
	if strings.Contains(adminMainRow(t, body, "other/opted-out"), "oc label") {
		t.Error("the team access command is still in the row")
	}
}

// TestAdminProblem (decision 33): the warning chip names the worst problem,
// no team label > no level > mode mismatch > team over quota > release
// scheduled > idle; none for a reservation without one.
func TestAdminProblem(t *testing.T) {
	t.Parallel()
	cond := func(typ, status, reason string) metav1.Condition {
		return metav1.Condition{Type: typ, Status: metav1.ConditionStatus(status), Reason: reason, Message: "the controller's words"}
	}
	var (
		noTeam   = cond(v1alpha1.ConditionTeamAccess, "False", v1alpha1.ReasonNoTeamLabel)
		teamOff  = cond(v1alpha1.ConditionTeamAccess, "False", v1alpha1.ReasonTeamDisabled)
		noLevel  = cond(v1alpha1.ConditionPoolAccess, "False", v1alpha1.ReasonNoLevel)
		refused  = cond(v1alpha1.ConditionReserved, "False", v1alpha1.ReasonNoLevel)
		mismatch = cond(v1alpha1.ConditionReserved, "False", v1alpha1.ReasonMIGModeMismatch)
		poolMode = cond(v1alpha1.ConditionReserved, "False", v1alpha1.ReasonPoolModeMismatch)
		overCap  = cond(v1alpha1.ConditionWithinQuota, "False", v1alpha1.ReasonOverQuota)
		sick     = cond(v1alpha1.ConditionCardHealthy, "False", v1alpha1.ReasonCardMemoryErrors)
		healed   = cond(v1alpha1.ConditionCardHealthy, "True", v1alpha1.ReasonCardRecovered)
		away     = cond(v1alpha1.ConditionMaintenance, "True", v1alpha1.ReasonMaintenanceInProgress)
		soon     = cond(v1alpha1.ConditionMaintenance, "True", v1alpha1.ReasonMaintenanceScheduled)
		back     = cond(v1alpha1.ConditionMaintenance, "False", v1alpha1.ReasonMaintenanceCleared)
	)
	for _, tc := range []struct {
		condition metav1.Condition
		want      string
	}{
		{sick, "The driver reports an unhealthy card. " + sick.Message + "."},
		{away, "Still running on a card under maintenance. " + away.Message + "."},
		{soon, "Card maintenance starts before this reservation ends. " + soon.Message + "."},
		{overCap, "Renewal blocked. The team exceeds its quota in this pool."},
		{cond(v1alpha1.ConditionWithinQuota, "False", v1alpha1.ReasonOverNamespaceCap), "Renewal blocked. The namespace exceeds its limit in this pool."},
	} {
		ga := &v1alpha1.GPUReservation{Status: v1alpha1.GPUReservationStatus{Conditions: []metav1.Condition{tc.condition}}}
		if _, why := adminProblem(ga, &AssignmentView{}); why != tc.want {
			t.Errorf("wrong explanation for %s", tc.condition.Reason)
		}
	}
	idle := &UsageView{State: usageIdle, Label: "Idle for 6 h"}
	release := &UsageView{State: usageIdle, Label: "Idle for 25 h", ReleaseIn: "23 h"}
	tests := []struct {
		name  string
		conds []metav1.Condition
		usage *UsageView
		want  string
	}{
		{name: "none", want: ""},
		{name: "active", usage: &UsageView{State: usageActive}, want: ""},
		{name: "idle", usage: idle, want: "Idle"},
		{name: "release over idle", usage: release, want: "Release scheduled"},
		{name: "quota over release", conds: []metav1.Condition{overCap}, usage: release, want: "Over quota"},
		{name: "mismatch over quota", conds: []metav1.Condition{mismatch, overCap}, usage: release, want: "Mode mismatch"},
		{name: "pool mode mismatch", conds: []metav1.Condition{poolMode}, want: "Mode mismatch"},
		{name: "no level over mismatch", conds: []metav1.Condition{mismatch, noLevel, overCap}, usage: idle, want: "No level"},
		{name: "no level refused", conds: []metav1.Condition{refused}, want: "No level"},
		{name: "no team label over all", conds: []metav1.Condition{noTeam, mismatch, noLevel, overCap}, usage: release, want: "No team label"},
		{name: "team switched off", conds: []metav1.Condition{teamOff, overCap}, want: "No team access"},
		// Card health comes right after the level (Part B).
		{name: "card unhealthy over mismatch", conds: []metav1.Condition{sick, mismatch, overCap}, usage: release, want: "Card unhealthy"},
		{name: "no level over card unhealthy", conds: []metav1.Condition{sick, noLevel}, want: "No level"},
		{name: "a recovered card is no problem", conds: []metav1.Condition{healed}, want: ""},
		// Maintenance comes after card health, in progress before scheduled.
		{name: "card unhealthy over maintenance", conds: []metav1.Condition{away, sick}, want: "Card unhealthy"},
		{name: "in maintenance over mismatch", conds: []metav1.Condition{away, mismatch, overCap}, usage: release, want: "In maintenance"},
		{name: "maintenance scheduled over mismatch", conds: []metav1.Condition{soon, mismatch}, want: "Maintenance scheduled"},
		{name: "no level over maintenance", conds: []metav1.Condition{away, noLevel}, want: "No level"},
		{name: "a cleared maintenance is no problem", conds: []metav1.Condition{back}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ga := &v1alpha1.GPUReservation{Status: v1alpha1.GPUReservationStatus{Conditions: tt.conds, Team: "team-a"}}
			v := &AssignmentView{Usage: tt.usage, AccessWithdrawn: accessWithdrawn(ga, "")}
			if c := meta.FindStatusCondition(tt.conds, v1alpha1.ConditionTeamAccess); c != nil {
				v.AccessReason = c.Reason
			}
			word, why := adminProblem(ga, v)
			if word != tt.want || (word != "") != (why != "") {
				t.Errorf("adminProblem = %q, %q; want %q with an explanation", word, why, tt.want)
			}
		})
	}
}

// TestAdminStatusCell (decisions 33 and 37): one phase chip and at most one
// warning chip, the worst; the end is said in the Ends column only.
func TestAdminStatusCell(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	usageFixture(s)
	short := reservedAssignment("team-b", "short", now.Add(-time.Hour), now.Add(time.Hour))
	short.Status.Conditions = append(short.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionWithinQuota, Status: "False",
		Reason: v1alpha1.ReasonOverQuota, Message: "over"})
	s.kube.put(withUsage(short, v1alpha1.GPUReservationUsage{IdleSince: at(s, -25*time.Hour), ReleaseAt: at(s, 23*time.Hour)}, metav1.ConditionTrue))
	body := s.do("GET", "/admin", "root").Body.String()
	if !strings.Contains(adminPanel(t, body, "team-b/scheduled"), "No GPU activity. Using the GPU cancels the release scheduled under Usage state.") {
		t.Error("scheduled release lacks cancellation guidance")
	}
	tests := []struct {
		anchor, text string
		warning      bool
	}{
		{anchor: "team-b/short", text: "Ready Over quota", warning: true},
		{anchor: "team-b/scheduled", text: "Ready Release scheduled", warning: true},
		{anchor: "team-b/idle", text: "Ready Idle", warning: true},
		{anchor: "team-b/active", text: "Ready"},
	}
	for _, tt := range tests {
		c := regexp.MustCompile(`(?s)<td class="status-cell">.*?</td>`).FindString(adminMainRow(t, body, tt.anchor))
		if n := strings.Count(c, `<span class="status status-`); n != 1 {
			t.Errorf("%s: %d phase chips", tt.anchor, n)
		}
		if n := strings.Count(c, `<span class="label label-orange">`); n != map[bool]int{true: 1, false: 0}[tt.warning] {
			t.Errorf("%s: %d warning chips", tt.anchor, n)
		}
		if got := textOf(c); got != tt.text {
			t.Errorf("%s: status cell %q, want %q", tt.anchor, got, tt.text)
		}
	}
}

// TestAdminActionsMenu (decision 33): one menu per row, listing the actions
// that apply, each still a form with the CSRF token or a link to its
// confirmation page; a row with none has no menu.
func TestAdminActionsMenu(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "used", now.Add(-time.Hour), now.Add(5*time.Hour)))
	idleAssignment(s, "team-b", "free")
	failed := reservedAssignment("team-b", "failed", now.Add(-time.Hour), now.Add(5*time.Hour))
	failed.Status.Phase, failed.Status.Consumers = v1alpha1.PhaseFailed, nil
	s.kube.put(failed)
	released := reservedAssignment("team-b", "released", now.Add(-time.Hour), now.Add(5*time.Hour))
	released.DeletionTimestamp = &metav1.Time{Time: now}
	released.Finalizers = []string{"opengpuaas.io/release"}
	s.kube.put(released)
	s.kube.put(lifetimeRequest(s, "waiting", nil, v1alpha1.ReasonAwaitingApproval))
	body := s.do("GET", "/admin", "root").Body.String()
	for _, name := range []string{"free", "used", "failed"} {
		panel := adminPanel(t, body, "team-b/"+name)
		if strings.Contains(panel, "Delete returns the GPU immediately.") != (name == "free") ||
			strings.Contains(panel, "No pods use this reservation.") != (name != "used") {
			t.Errorf("incorrect delete guidance for %s", name)
		}
	}
	actions := func(menu, anchor string) []string {
		var out []string
		for name, mark := range map[string]string{
			"Renew":                `action="/admin/assignments/` + anchor + `/renew"`,
			"Make Lifetime":        `href="/admin/assignments/` + anchor + `/lifetime?uid=`,
			"Approve or refuse":    `href="/admin/approvals#req-` + strings.Replace(anchor, "/", "-", 1) + `"`,
			"Delete, one step":     `action="/admin/assignments/` + anchor + `/delete"`, // none since decision 45
			"Delete, confirmation": `href="/admin/assignments/` + anchor + `/delete?uid=`,
			"Reclaim now":          `href="/admin/assignments/` + anchor + `/reclaim?uid=`,
		} {
			if strings.Contains(menu, mark) {
				out = append(out, name)
			}
		}
		slices.Sort(out)
		return out
	}
	for anchor, want := range map[string][]string{
		"team-b/used":     {"Delete, confirmation", "Make Lifetime", "Reclaim now", "Renew"},
		"team-b/free":     {"Delete, confirmation", "Make Lifetime", "Renew"},
		"team-b/failed":   {"Delete, confirmation"},
		"team-b/released": {"Reclaim now"},
		"team-b/waiting":  {"Approve or refuse", "Delete, confirmation", "Reclaim now", "Renew"},
	} {
		row := adminMainRow(t, body, anchor)
		menus := regexp.MustCompile(`(?s)<details class="kebab">.*?</details>`).FindAllString(row, -1)
		if want == nil {
			if len(menus) != 0 || strings.Contains(row, "/admin/assignments/") {
				t.Errorf("%s offers actions: %s", anchor, row)
			}
			continue
		}
		if len(menus) != 1 {
			t.Errorf("%s: %d menus", anchor, len(menus))
			continue
		}
		if got := actions(menus[0], anchor); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: actions %v, want %v", anchor, got, want)
		}
		for _, form := range regexp.MustCompile(`(?s)<form .*?</form>`).FindAllString(menus[0], -1) {
			if !regexp.MustCompile(`<input type="hidden" name="csrf_token" value="[^"]+">`).MatchString(form) {
				t.Errorf("%s: a form without the CSRF token: %s", anchor, form)
			}
		}
		if strings.Contains(strings.Replace(row, menus[0], "", 1), "/admin/assignments/") {
			t.Errorf("%s: an action outside the menu", anchor)
		}
	}
}

// TestAdminTimes (decision 33): every absolute time of the page is a <time>
// with its RFC 3339 UTC value and the UTC text as its title; none is left as
// text outside one.
func TestAdminTimes(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	usageFixture(s)
	gone := reservedAssignment("other", "opted-out", now.Add(-time.Hour), now.Add(-time.Minute))
	gone.Status.Phase = v1alpha1.PhaseExpired
	gone.Status.Team = "old-team"
	gone.Status.Conditions = append(gone.Status.Conditions,
		metav1.Condition{Type: v1alpha1.ConditionTeamAccess, Status: "False", Reason: v1alpha1.ReasonNoTeamLabel, Message: "no team"},
		metav1.Condition{Type: v1alpha1.ConditionWithinQuota, Status: "False", Reason: v1alpha1.ReasonOverQuota, Message: "over"})
	deleteAfter := metav1.NewTime(now.Add(time.Hour))
	gone.Status.DeleteAfter = &deleteAfter
	s.kube.put(gone)
	s.kube.events = append(s.kube.events, assignmentEvent("team-b", "active", "Reserved", "reserved", now.Add(-time.Minute)))
	body := mainContent(s.do("GET", "/admin", "root").Body.String())
	if n := checkTimes(t, "/admin", body); n < 10 {
		t.Fatalf("%d <time> on the page", n)
	}
	history := regexp.MustCompile(`(?s)<h2>History</h2>.*?</table>`).FindString(body)
	containsAll(t, "the history", history, `<th scope="col">When</th>`, `<td><time datetime="`+now.Add(-time.Minute).UTC().Format(time.RFC3339)+`"`)
}

// checkTimes checks that every absolute time of page is a well-formed
// <time>: its RFC 3339 UTC value, the UTC text as its title and as its text
// (portal.js rewrites the text); none is left as text outside one. It
// returns the number of <time>.
func checkTimes(t *testing.T, what, page string) int {
	t.Helper()
	times := regexp.MustCompile(`<time datetime="([^"]*)" title="([^"]*)">([^<]*)</time>`).FindAllStringSubmatch(page, -1)
	if strings.Count(page, "<time") != len(times) {
		t.Errorf("%s: %d well-formed <time> of %d", what, len(times), strings.Count(page, "<time"))
	}
	for _, m := range times {
		at, err := time.Parse(time.RFC3339, m[1])
		if err != nil || !strings.HasSuffix(m[1], "Z") || m[2] != at.Format("2006-01-02 15:04 UTC") || m[3] != at.Format("2 Jan 15:04 UTC") {
			t.Errorf("%s: a <time> with %q, title %q, text %q", what, m[1], m[2], m[3])
		}
	}
	rest := regexp.MustCompile(`(?s)<time .*?</time>|<[^>]*>`).ReplaceAllString(page, " ")
	if m := regexp.MustCompile(`\d{4}-\d\d-\d\d[ T]\d\d:\d\d|\d{1,2} [A-Z][a-z]{2} \d\d:\d\d`).FindString(rest); m != "" {
		t.Errorf("%s: a time outside <time>: %q", what, m)
	}
	return len(times)
}

// TestReservationsWording (decision 33): no text a person reads says
// "assignment": the visible text of every template and the portal's
// strings, except API, route and log names and the exceptions named here.
func TestReservationsWording(t *testing.T) {
	t.Parallel()
	// The one page another step rewrites: the user manual replaces
	// help.html (decision 31, step 10i).
	exceptTemplates := map[string]bool{"help.html": true}
	// The inventory's own error, logged and never shown: the page says the
	// inventory cannot be read.
	exceptStrings := map[string]bool{"list assignments: %w": true}
	files, err := filepath.Glob("ui/templates/*.html")
	if err != nil || len(files) == 0 {
		t.Fatalf("templates: %v %v", files, err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		text := regexp.MustCompile(`(?s)\{\{.*?\}\}|<[^>]*>`).ReplaceAllString(string(b), " ")
		if strings.Contains(strings.ToLower(text), "assignment") && !exceptTemplates[filepath.Base(f)] {
			t.Errorf("%s: %q", f, regexp.MustCompile(`(?i)[^.>]*assignment[^.<]*`).FindString(text))
		}
	}
	fset := token.NewFileSet()
	pkgs, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range pkgs {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		skip := map[*ast.BasicLit]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Field:
				skip[n.Tag] = true
			case *ast.CallExpr:
				// Log lines (x.log.Info, ...): what an operator reads with the
				// API's names. Errors are checked: some reach a page.
				sel, ok := n.Fun.(*ast.SelectorExpr)
				if !ok {
					break
				}
				logger, isLog := sel.X.(*ast.SelectorExpr)
				if isLog && logger.Sel.Name == "log" && slices.Contains([]string{"Debug", "Info", "Warn", "Error"}, sel.Sel.Name) {
					for _, a := range n.Args {
						if lit, ok := a.(*ast.BasicLit); ok {
							skip[lit] = true
						}
					}
				}
			case *ast.BasicLit:
				s, err := strconv.Unquote(n.Value)
				// A route, or an API or JSON name ("assignments", "assignmentsHidden").
				routeOrName := strings.HasPrefix(s, "/") || regexp.MustCompile(`^[a-z][A-Za-z]*$`).MatchString(s)
				if n.Kind == token.STRING && err == nil && !skip[n] && !routeOrName && !exceptStrings[s] && strings.Contains(strings.ToLower(s), "assignment") {
					t.Errorf("%s: %q", fset.Position(n.Pos()), s)
				}
			}
			return true
		})
	}
}

// The Admin Reservations page opens on four tiles (decision 34): counts
// over every reservation the page lists, before the filters, and the cards
// of the inventory it reads anyway.
func TestAdminReservationsTiles(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	at := func(ns, name string, phase v1alpha1.GPUReservationPhase) *v1alpha1.GPUReservation {
		a := reservedAssignment(ns, name, now.Add(-time.Hour), now.Add(5*time.Hour))
		a.Status.Phase = phase
		return a
	}
	idleCond := metav1.Condition{Type: v1alpha1.ConditionIdle, Status: metav1.ConditionTrue, Reason: "NoActivity"}
	idleAt := func(ns, name string, phase v1alpha1.GPUReservationPhase) *v1alpha1.GPUReservation {
		a := at(ns, name, phase)
		a.Status.Conditions = append(a.Status.Conditions, idleCond)
		return a
	}
	s.kube.put(at("team-a", "first", v1alpha1.PhaseReserved))
	s.kube.put(idleAt("team-b", "idle", v1alpha1.PhaseReserved))
	waitingLifetimeRequest(s, "team-b", "wanted")
	s.kube.put(at("team-c", "pending", v1alpha1.PhasePending))
	s.kube.put(waitingAssignment(s, "queued", 1, 1)) // on the waiting list: "waiting", not "pending" (decision 42)
	// Idle but not a running reservation: in its expiry grace, being
	// released, or Reserved and already deleted. None counts as idle.
	s.kube.put(idleAt("team-c", "old", v1alpha1.PhaseExpired))
	s.kube.put(idleAt("team-c", "leaving", v1alpha1.PhaseReleasing))
	deleting := idleAt("team-c", "deleting", v1alpha1.PhaseReserved)
	deleting.DeletionTimestamp = &metav1.Time{Time: now}
	s.kube.put(deleting)
	// Not reconciled yet: no phase, counted as other so the note adds up.
	s.kube.put(at("team-c", "fresh", ""))
	want := `<dl class="tiles">` +
		`<div class="tile"><dt>Reservations</dt><dd class="tile-figure">9</dd><dd class="tile-note">4 ready to use, 2 waiting, 1 ending, 1 freeing the GPU, 1 other</dd></div>` +
		`<div class="tile"><dt>Waiting for approval</dt><dd class="tile-figure">1</dd><dd class="tile-note">Lifetime requests; see Approvals</dd></div>` +
		`<div class="tile"><dt>Idle</dt><dd class="tile-figure">1</dd><dd class="tile-note">ready to use, no GPU activity</dd></div>` +
		`<div class="tile"><dt>Cards</dt><dd class="tile-figure">3</dd><dd class="tile-note">in 2 pools</dd></div>` +
		`</dl>`
	// The filters narrow the table, not the tiles.
	for _, path := range []string{"/admin", "/admin?namespace=team-a"} {
		body := mainContent(s.do(http.MethodGet, path, "root").Body.String())
		if !strings.Contains(body, want) {
			t.Errorf("%s lacks the tiles %s:\n%s", path, want, body)
		}
		wantInOrder(t, path, body, "<h1>Reservations</h1>", `<dl class="tiles">`, "<h2>Reservations</h2>", "<h2>History</h2>")
	}
}

// Each Admin page's h1 is its section's name (the Administration group of
// the side menu says where the page is); the <title> is the page's own
// name, cased as the user pages' (decision 42).
func TestAdminPageHeadings(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	for _, tc := range []struct{ path, h1, title string }{
		{"/admin/home", "Administration", "Home"},
		{"/admin", "Reservations", "Reservations"},
		{"/admin/teams-namespaces", "Teams and namespaces", "Teams and namespaces"},
		{"/admin/teams/team-a", "Team team-a", "Team team-a"},
		{"/admin/pools", "Pools and cards", "Pools and cards"},
		{"/admin/settings", "Settings", "Settings"},
		{"/admin/approvals", "Approvals", "Approvals"},
		{"/admin/usage", "Usage and billing", "Usage and billing"},
		{"/admin/past", "Past reservations", "Past reservations"},
		{"/admin/guide", "Guide", "Guide"},
	} {
		body := s.do(http.MethodGet, tc.path, "root").Body.String()
		if !strings.Contains(body, "<h1>"+tc.h1+"</h1>") || strings.Count(body, "<h1") != 1 {
			t.Errorf("%s: want one h1 %q:\n%s", tc.path, tc.h1, mainContent(body))
		}
		if tc.title != "" && !strings.Contains(body, "<title>"+tc.title+" - OpenGPUaaS</title>") {
			t.Errorf("%s: the title is not %q", tc.path, tc.title)
		}
		if strings.Contains(body, "pf-v6-c-tabs") || strings.Contains(body, `class="tiles"`) != (tc.path == "/admin") {
			t.Errorf("%s: tabs, or tiles off the landing page", tc.path)
		}
	}
}

// The Admin bars of Fragmentation (and Pools, through the same builder) give
// each held slice its team's colour (FNV-1a of the name, decision 37) and
// name, and mark an idle holder, in words too; two reservations of one team
// share the colour.
func TestAdminFragmentationTeamColours(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	r := s.srv.inventory.reader.(*invReader)
	for _, a := range r.assignments {
		switch a.Name {
		case "one", "three":
			a.Status.Team = "team-b"
		case "two":
			a.Status.Team = "team-a"
		}
		if a.Name == "three" {
			a.Status.Conditions = append(a.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionIdle, Status: metav1.ConditionTrue, Reason: "NoActivity"})
		}
		a.Name = "frag-" + a.Name
		s.kube.put(&a)
	}
	body := s.do(http.MethodGet, "/admin/pools", "root").Body.String()
	for _, want := range []string{
		`<li class="seg seg-used seg-2 team-4" title="20` + nb + `GB, team-b"><strong>20` + nb + `GB</strong>, team-b</li>`,
		`<li class="seg seg-used seg-2 team-7" title="20` + nb + `GB, team-a"><strong>20` + nb + `GB</strong>, team-a</li>`,
		`<li class="seg seg-used seg-2 team-4 seg-idle" title="20` + nb + `GB, team-b, idle"><strong>20` + nb + `GB</strong>, team-b, idle</li>`,
		`aria-label="Card 2, 80` + nb + `GB: 20` + nb + `GB, team-a; 20` + nb + `GB, team-b, idle; 40` + nb + `GB free`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the fragmentation page lacks %q", want)
		}
	}
}

// pageContent renders the content of page with data, as the server would
// inside the shell.
func pageContent(t *testing.T, page string, data pageData) string {
	t.Helper()
	pages, err := parsePages(ui.Templates())
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := pages[page].ExecuteTemplate(&b, "content", data); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// Every Admin page that can be empty says so with PatternFly's empty state:
// its title, one sentence and, where there is one, the next step.
func TestAdminEmptyStates(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	emptyBody := func(path string) string { return mainContent(s.do(http.MethodGet, path, "root").Body.String()) }
	for _, tc := range []struct {
		name string
		body string
		want []string
		not  []string
	}{
		{
			name: "reservations: the empty state alone, titled with the words the load test reads",
			body: emptyBody("/admin"),
			want: []string{`<h3 class="pf-v6-c-empty-state__title-text">No reservations yet</h3>`,
				"<p>Reservations appear here when a team reserves a GPU.</p>", `<a class="btn btn-primary" href="/inventory">See the free GPUs</a>`,
				"Latest events / 0 /", "No event (events are kept for a limited time by the cluster).",
				`<dt>Reservations</dt><dd class="tile-figure">0</dd><dd class="tile-note">none yet</dd>`},
			not: []string{"admin-table", "No reservation.</td>"},
		},
		{
			name: "reservations filtered: the row alone",
			body: func() string {
				o := newAdminServer(t)
				o.kube.put(reservedAssignment("team-b", "other", o.clk.Now().Add(-time.Hour), o.clk.Now().Add(time.Hour)))
				return mainContent(o.do(http.MethodGet, "/admin?namespace=team-a", "root").Body.String())
			}(),
			want: []string{"No reservation matches the filters."},
			not:  []string{"pf-v6-c-empty-state"},
		},
		{
			name: "approvals",
			body: emptyBody("/admin/approvals"),
			want: []string{`<h3 class="pf-v6-c-empty-state__title-text">No Lifetime request is waiting</h3>`,
				"<p>Requests from the teams wait here for a decision; a Timed reservation can also be made Lifetime directly from the Reservations page.</p>",
				`<a class="btn btn-primary" href="/admin">See the reservations</a>`},
			not: []string{"<table"},
		},
		{
			name: "past reservations",
			body: emptyBody("/admin/past"),
			want: []string{`<h3 class="pf-v6-c-empty-state__title-text">No reservation ended in this period</h3>`,
				"<p>None ended in 2026-01 (UTC); pick another month above.</p>"},
			not: []string{"<table", "pf-v6-c-empty-state__actions"},
		},
		{
			name: "past reservations filtered: the table and its row",
			body: emptyBody("/admin/past?team=team-b"),
			want: []string{"No reservation matches the filters."},
			not:  []string{"pf-v6-c-empty-state"},
		},
		{
			name: "namespaces: the empty state alone, titled with the row's old words",
			body: pageContent(t, "admin_teams_namespaces", pageData{AdminTN: &adminTeamsNamespacesPage{NS: &adminNamespacesPage{}}}),
			want: []string{`<h3 class="pf-v6-c-empty-state__title-text">No namespace.</h3>`,
				"<p>Every namespace of the cluster but the system ones shows here, to be given its team and service level.</p>",
				`<a class="btn btn-primary" href="/admin/guide">Open the guide</a>`},
			not: []string{"<table", "No namespace.</td>"},
		},
		{
			name: "teams",
			body: pageContent(t, "admin_teams_namespaces", pageData{AdminTN: &adminTeamsNamespacesPage{Teams: &adminTeamsPage{}}}),
			want: []string{`<h3 class="pf-v6-c-empty-state__title-text">No team yet</h3>`,
				"<p>No team: no namespace carries the team label, and no GPUTeam exists.</p>",
				`<a class="btn btn-primary" href="/admin/guide">Open the guide</a>`},
			not: []string{"<table"},
		},
		{
			name: "pools",
			body: pageContent(t, "admin_pools", pageData{AdminP: &adminPoolsPage{}}),
			want: []string{`<h3 class="pf-v6-c-empty-state__title-text">No GPU pool yet</h3>`,
				"<p>A cluster administrator adds the pools with their DeviceClasses; each shows here with its cards.</p>",
				`<a class="btn btn-primary" href="/admin/guide">Open the guide</a>`},
			not: []string{`id="pool-list"`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, want := range tc.want {
				if !strings.Contains(tc.body, want) {
					t.Errorf("lacks %q:\n%s", want, tc.body)
				}
			}
			for _, bad := range tc.not {
				if strings.Contains(tc.body, bad) {
					t.Errorf("holds %q:\n%s", bad, tc.body)
				}
			}
		})
	}
}

// Decision 42: the Renew form proposes the duration in days and accepts
// days, as every other duration a reader meets.
func TestAdminRenewInDays(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	ga := reservedAssignment("team-b", "used", now.Add(-time.Hour), now.Add(5*time.Hour))
	s.kube.put(ga)
	row := adminMainRow(t, s.do("GET", "/admin", "root").Body.String(), "team-b/used")
	if !regexp.MustCompile(`New duration from creation: <input type="text" name="duration" value="\d+ days?"`).MatchString(row) {
		t.Errorf("the Renew form is not in days:\n%s", row)
	}
	rec := s.adminPost(t, "/admin/assignments/team-b/used/renew", "root", renewForm(s.kube.get("team-b", "used"), "5 days"), true)
	if rec.Code != http.StatusSeeOther || s.kube.get("team-b", "used").Spec.Duration.Duration != 5*day {
		t.Errorf("renew with 5 days: %d, duration %v", rec.Code, s.kube.get("team-b", "used").Spec.Duration)
	}
}

// Round 5 of decision 42: an active Lifetime is named on Reservations, in
// the row (the Kind chip) and in the detail ("approved by <user>"); a
// refused and a pending request keep their chips.
func TestAdminNamesLifetimeInThreeStates(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.kube.put(lifetimeRequest(s, "forever", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "boss-admin"}, v1alpha1.ReasonLifetimeActive))
	s.kube.put(lifetimeRequest(s, "refused", &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "boss-admin", Reason: "no room"}, v1alpha1.ReasonApprovalRefused))
	s.kube.put(lifetimeRequest(s, "wanted", nil, v1alpha1.ReasonAwaitingApproval))
	body := s.do(http.MethodGet, "/admin", "root").Body.String()
	if row := adminMainRow(t, body, "team-b/forever"); !strings.Contains(row, `<span class="label">Lifetime</span>`) {
		t.Errorf("the row of an active Lifetime has no Lifetime chip:\n%s", row)
	}
	for anchor, want := range map[string]string{
		"team-b/forever": "<dt>Lifetime</dt><dd>approved by boss-admin</dd>",
		// F15 b: a refusal is a decision, not an alarm: no red.
		"team-b/refused": `<dt>Lifetime request</dt><dd><span class="label">Lifetime refused: no room</span>`,
		"team-b/wanted":  `<dt>Lifetime request</dt><dd><span class="label label-blue">Lifetime approval pending</span>`,
	} {
		if panel := adminPanel(t, body, anchor); !strings.Contains(panel, want) {
			t.Errorf("%s: the panel lacks %q:\n%s", anchor, want, panel)
		}
	}
	if row := adminMainRow(t, body, "team-b/refused"); strings.Contains(row, `<span class="label">Lifetime</span>`) {
		t.Error("a refused request carries the Lifetime chip")
	}
}

// Round 6 of decision 42: a Releasing row shows neither the Idle chips nor
// an end date; the detail says the idle fact once (Usage state) beside the
// row's chip; a reservation without a requester says it was created with oc.
func TestAdminReleasingRowAndOnceSaidIdle(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	usageFixture(s)
	going := reservedAssignment("team-b", "going", now.Add(-time.Hour), now.Add(71*time.Hour))
	going.DeletionTimestamp = &metav1.Time{Time: now}
	going.Finalizers = []string{"opengpuaas.io/release"}
	going.Status.DeleteAfter = &metav1.Time{Time: now.Add(-time.Minute)}
	going.Spec.Requester = ""
	s.kube.put(withUsage(going, v1alpha1.GPUReservationUsage{IdleSince: at(s, -25*time.Hour), ReleaseAt: at(s, 23*time.Hour)}, metav1.ConditionTrue))
	body := s.do(http.MethodGet, "/admin", "root").Body.String()
	row := adminMainRow(t, body, "team-b/going")
	if c := textOf(regexp.MustCompile(`(?s)<td class="status-cell">.*?</td>`).FindString(row)); c != "Releasing" {
		t.Errorf("the status cell of a releasing row reads %q, want Releasing alone", c)
	}
	if strings.Contains(row, "Idle") || !strings.Contains(row, `<td class="nowrap"><span class="muted">-</span></td>`) ||
		!strings.Contains(row, `<td class="nowrap"><span class="muted">(created with oc)</span></td>`) {
		t.Errorf("a releasing row keeps an Idle chip or an end, or hides who created it:\n%s", row)
	}
	if panel := adminPanel(t, body, "team-b/idle"); strings.Contains(panel, "<dt>Problem</dt>") || !strings.Contains(panel, "<dt>Usage state</dt>") {
		t.Errorf("the idle fact is said twice in the panel:\n%s", panel)
	}
	block := assignmentOf(t, namespacesBody(t, s), "team-b", "going")
	if !strings.Contains(block, "Your pods are stopping. The GPU becomes free once they stop.") || strings.Contains(block, "They are stopped on") || !strings.Contains(block, "<dt>Pods</dt><dd>being stopped now</dd>") ||
		!strings.Contains(block, `<dt>Requested by</dt><dd><span class="muted">(created outside the portal)</span></dd>`) {
		t.Errorf("the releasing row does not say the pods are being stopped now:\n%s", block)
	}
}

// Round 7 of decision 42: the History lists the install object's events
// too (the MIG switches), labelled Install.
func TestAdminHistoryShowsTheMIGSwitches(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	ev := corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "cluster.1", Namespace: metav1.NamespaceDefault},
		InvolvedObject: corev1.ObjectReference{Kind: "OpenGPUaaS", APIVersion: v1alpha1.GroupVersion.String(), Name: "cluster", Namespace: metav1.NamespaceDefault},
		Reason:         reasonAdminMIGModeChanged, Message: "MIG mode Static → Dynamic (Technology Preview acknowledged) (by root)",
		Type: corev1.EventTypeNormal, LastTimestamp: metav1.NewTime(now.Add(-time.Minute)), Count: 1,
	}
	ev.Source.Component = eventComponent
	s.kube.events = append(s.kube.events, ev)
	body := s.do("GET", "/admin", "root").Body.String()
	if !strings.Contains(body, "<td>Install</td>") || !strings.Contains(body, "MIG mode Static → Dynamic (Technology Preview acknowledged) (by root)") {
		t.Errorf("the history lacks the switch:\n%s", regexp.MustCompile(`(?s)<h2>History</h2>.*?</table>`).FindString(body))
	}
}

// TestAdminGetOfAnUnknownPostOnlyObjectIs404 (C3-12, decision 60): a GET of
// the POST-only page of a pool or a namespace that does not exist is 404,
// like /admin/teams/nope, never 405; a known one keeps its 405.
func TestAdminGetOfAnUnknownPostOnlyObjectIs404(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for path, want := range map[string]int{
		"/admin/pools/nope.example.com": http.StatusNotFound,
		"/admin/namespaces/nope":        http.StatusNotFound,
		"/admin/pools/pool-a":           http.StatusMethodNotAllowed,
		"/admin/namespaces/team-b":      http.StatusMethodNotAllowed,
	} {
		if rec := s.do("GET", path, "root"); rec.Code != want {
			t.Errorf("GET %s: %d, want %d", path, rec.Code, want)
		}
	}
}

// TestAdminConfirmWithoutUID (F17): an Admin confirmation link opened without
// ?uid shows the confirmation of the current version, not a 409.
func TestAdminConfirmWithoutUID(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), now.Add(23*time.Hour)))
	busy := s.kube.get("team-b", "busy")
	rec := s.do("GET", "/admin/assignments/team-b/busy/delete", "root")
	if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, `name="uid" value="`+string(busy.UID)+`"`) {
		t.Errorf("admin delete without uid: %d %s", rec.Code, body)
	}
}

// TestAdminRenewRefusedValueKeepsTheForm (F22): a duration without a unit is
// refused (a bare number is not guessed as days or minutes), and the refusal
// keeps the person on the form with the typed value, a hint that names the
// unit, and the way back.
func TestAdminRenewRefusedValueKeepsTheForm(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-a", "first", now.Add(-time.Hour), now.Add(5*time.Hour)))
	ga := s.kube.get("team-a", "first")
	path := "/admin/assignments/team-a/first/renew"
	for _, typed := range []string{"1", "abc"} {
		rec := s.adminPost(t, path, "root", renewForm(ga, typed), true)
		body := rec.Body.String()
		for _, want := range []string{
			"enter a positive duration", `<a href="/admin#team-a/first">Back to the Admin view</a>`,
			`<form method="post" action="` + path + `"`, `name="duration" value="` + typed + `"`, `aria-describedby="renew-hint"`,
			`id="renew-hint"`, "add a unit", `name="uid" value="` + string(ga.UID) + `"`, `name="csrf_token" value="`, "autofocus",
		} {
			if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(body, want) {
				t.Errorf("renew with %q: %d, lacks %q: %s", typed, rec.Code, want, body)
			}
		}
	}
	if got := s.kube.get("team-a", "first"); got.Spec.Duration.Duration != ga.Spec.Duration.Duration {
		t.Errorf("a refused renew changed the duration to %s", got.Spec.Duration.Duration)
	}
}
