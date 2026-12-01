package portal

import (
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// newAdminServer is newTestServer where root, the administrator, also holds
// the opengpuaas-admin rights on GPUReservations in each namespace (the fake SAR
// matches rules by namespace), and assignments may be listed cluster-wide.
func newAdminServer(t *testing.T) testServer {
	t.Helper()
	s := newTestServer(t)
	s.kube.clusterWide = true
	s.sar.mu.Lock()
	for _, ns := range []string{"team-a", "team-b", "team-c", "other"} {
		for _, verb := range []string{"get", "list", "patch", "delete"} {
			s.sar.rules = append(s.sar.rules, rule{"group:portal-admins", verb, auth.APIGroup, "gpureservations", "", ns})
		}
	}
	s.sar.mu.Unlock()
	return s
}

// adminRoutePaths returns a concrete path for every Admin view route of the
// server's tables, read routes and write routes, with their methods.
func adminRoutePaths(s testServer) (reads, writes []string) {
	fill := strings.NewReplacer("{namespace}", "team-b", "{name}", "gpu-x")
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
	s.kube.quotas = append(s.kube.quotas, managedQuota("team-b", "pool-b", 1))
	reads, writes := adminRoutePaths(s)
	if len(reads) != 7 || len(writes) != 5 {
		t.Fatalf("admin routes: reads %v writes %v", reads, writes)
	}
	form := url.Values{fieldUID: {string(ga.UID)}, fieldGeneration: {"1"}, fieldDuration: {"2h"}, fieldConfirm: {confirmYes},
		fieldPool: {"pool-a"}, fieldDevices: {"3"}, fieldResourceVersion: {"1"}}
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
	if s.kube.get("team-b", "gpu-x") == nil || len(s.kube.patches) != 0 || len(s.kube.recorded) != 0 || len(s.kube.quotas) != 3 ||
		len(s.kube.namespacePatches()) != 0 {
		t.Fatal("a refused admin request wrote")
	}
	// The administrator reaches them: 200 on the read routes, 405 on a
	// method they do not take.
	for _, p := range reads {
		if strings.Contains(p, "/assignments/") {
			p += "?uid=" + string(ga.UID)
		}
		if p == routeAdminSettingsPreview {
			p = previewURL(squadKey, "")
		}
		if rec := s.do("GET", p, "root"); rec.Code != http.StatusOK {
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
	if s.kube.get("team-b", "gpu-x") == nil || len(s.kube.patches) != 0 || len(s.kube.quotas) != 3 || len(s.kube.namespacePatches()) != 0 {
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
		`<th scope="row">team-a/first</th>`, `<th scope="row">team-b/second</th>`, `<th scope="row">other/opted-out</th>`,
		`&lt;b&gt;bob&lt;/b&gt;`, "card-0-part-1", "GPU-0", "Reserved: claim is reserved &lt;b&gt;x&lt;/b&gt;",
		`action="/admin/assignments/team-a/first/renew"`, `href="/admin/assignments/team-a/first/delete?uid=`,
		`action="/admin/assignments/team-b/second/delete"`, `name="csrf_token" value="`,
		"Reason59", "message &lt;i&gt;59&lt;/i&gt;", "Showing 4 of 4", `href="/admin" aria-current="page" class="pf-v6-c-nav__link pf-m-current"`,
		`class="subnav-current" aria-current="page">Assignments</a>`,
		`<th scope="col">Deleted on / pods stopped on</th>`, "<td>" + deleteAfter.UTC().Format("2006-01-02 15:04 UTC") + "</td>",
		"<td>pods stopped on " + stopAt.UTC().Format("2006-01-02 15:04 UTC") + "</td>",
		// The team access of an assignment that lost it, with its end, and the
		// cluster administrator's command.
		`<th scope="col">Team access</th>`, "no team label, until " + gone.Status.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC"),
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
		if o.FieldSelector != nil && o.FieldSelector.String() == "involvedObject.kind=GPUReservation" && o.Limit == eventPageSize {
			sawSelector = true
		}
	}
	if !sawSelector {
		t.Error("events are not listed with the involvedObject.kind field selector and a page size")
	}

	// Filters.
	body = s.do("GET", "/admin?namespace=team-b", "root").Body.String()
	if !strings.Contains(body, "team-b/second") || strings.Contains(body, "team-a/first</th>") || !strings.Contains(body, `<option value="team-b" selected>`) {
		t.Errorf("namespace filter:\n%s", body)
	}
	body = s.do("GET", "/admin?phase=Pending", "root").Body.String()
	if !strings.Contains(body, "team-b/second") || strings.Contains(body, "team-a/first</th>") || !strings.Contains(body, `<option value="Pending" selected>`) {
		t.Errorf("phase filter:\n%s", body)
	}
	body = s.do("GET", "/admin?phase=Pending&namespace=team-a", "root").Body.String()
	if !strings.Contains(body, "No assignment matches the filters.") {
		t.Errorf("combined filters:\n%s", body)
	}
	body = s.do("GET", "/admin?namespace=%3Cscript%3E&phase=Nope", "root").Body.String()
	if !strings.Contains(body, "The phase filter is not a phase") || !strings.Contains(body, "Showing 4 of 4") || strings.Contains(body, "<script>") {
		t.Errorf("bad filters:\n%s", body)
	}

	// A history that cannot be read leaves the assignments.
	// (after the cached read has aged out).
	s.clk.Advance(historyCacheTTL)
	s.kube.eventsErr = fmt.Errorf("forbidden")
	body = s.do("GET", "/admin", "root").Body.String()
	if !strings.Contains(body, "The history cannot be read now.") || !strings.Contains(body, "team-a/first") {
		t.Errorf("events failure:\n%s", body)
	}
}

func TestAdminHistoryCapped(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	for i := range eventPageSize + 1 {
		s.kube.events = append(s.kube.events, assignmentEvent("team-a", "x", "R", "m", now.Add(time.Duration(i)*time.Second)))
	}
	body := s.do("GET", "/admin", "root").Body.String()
	if !strings.Contains(body, "There are more events than the portal reads at once") {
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

func TestAdminRenew(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-a", "first", now.Add(-time.Hour), now.Add(5*time.Hour)))
	ga := s.kube.get("team-a", "first")
	path := "/admin/assignments/team-a/first/renew"

	rec := s.adminPost(t, path, "root", renewForm(ga, "200h"), true)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "exceeds the maximum of 168h") ||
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
		!strings.Contains(rec.Body.String(), textNoTeam("other", teams.DefaultTeamKey)) {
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
	rec = s.adminPost(t, busyPath, "root", releaseForm(busy), true)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, `action="/admin/assignments/team-b/busy/delete"`) || !strings.Contains(body, `name="confirm" value="yes"`) ||
		!strings.Contains(body, "pod-1") || !strings.Contains(body, `<a href="/admin#team-b/busy">Keep it</a>`) || !strings.Contains(body, "Delete it") || s.kube.get("team-b", "busy") == nil {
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

// managedQuota is a quota the portal manages for pool in ns.
func managedQuota(ns, pool string, n int64) corev1.ResourceQuota {
	q := quota(ns, managedQuotaName(pool), map[string]int64{pool: n}, map[string]int64{pool: 0})
	q.Labels = map[string]string{LabelManagedBy: ManagedByValue}
	q.UID = "00000000-0000-4000-8000-0000000000aa"
	q.ResourceVersion = "7"
	return q
}

func quotaForm(q *corev1.ResourceQuota, devices string) url.Values {
	return url.Values{fieldUID: {string(q.UID)}, fieldResourceVersion: {q.ResourceVersion}, fieldDevices: {devices}}
}

func (k *fakeKube) quota(ns, name string) *corev1.ResourceQuota {
	k.mu.Lock()
	defer k.mu.Unlock()
	if i := k.quotaIndex(ns, name); i >= 0 {
		return k.quotas[i].DeepCopy()
	}
	return nil
}

func TestAdminQuotasPage(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.kube.quotas = append(s.kube.quotas, managedQuota("team-c", "pool-a", 2))
	s.kube.namespaces["team-a"].Annotations = map[string]string{AnnotationMaxDuration: "72h"}
	s.kube.namespaces["evil"] = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "evil"}}
	rec := s.do("GET", "/admin/quotas", "root")
	if rec.Code != 200 {
		t.Fatalf("GET /admin/quotas: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<section class="card" id="team-a">`, `<section class="card" id="team-b">`, `<section class="card" id="team-c">`,
		// team-a: no quota, create forms for both pools; its own maximum.
		`action="/admin/quotas/team-a/create"`, `name="pool" value="pool-a"`, "Create gpu-pool-a", "Create gpu-pool-b",
		"Longest duration: 72h (annotation opengpuaas.io/max-duration=72h)",
		// team-b: a quota the portal does not manage, read-only.
		"<code>gpus</code>: 1 of 2",
		// team-c: the managed quota is editable.
		`action="/admin/quotas/team-c/gpu-pool-a/update"`, `action="/admin/quotas/team-c/gpu-pool-a/delete"`,
		`name="resourceVersion" value="7"`, `value="00000000-0000-4000-8000-0000000000aa"`,
		"2 other namespaces hidden", "at most 168h in the cluster",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the quotas page lacks %q", want)
		}
	}
	for _, bad := range []string{`id="other"`, `id="evil"`, `action="/admin/quotas/team-b/gpus/update"`, `action="/admin/quotas/team-b/gpus/delete"`} {
		if strings.Contains(body, bad) {
			t.Errorf("the quotas page holds %q", bad)
		}
	}
	body = s.do("GET", "/admin/quotas?all=1", "root").Body.String()
	if !strings.Contains(body, `<section class="card" id="other">`) || strings.Contains(body, `action="/admin/quotas/other/create"`) {
		t.Errorf("all namespaces: an opted-out namespace is missing or offered a quota")
	}
}

func TestAdminQuotaWrites(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.kube.quotas[0].UID, s.kube.quotas[0].ResourceVersion = "00000000-0000-4000-8000-0000000000cc", "3"
	// Create.
	rec := s.adminPost(t, "/admin/quotas/team-a/create", "root", url.Values{fieldPool: {"pool-a"}, fieldDevices: {"3"}}, true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/quotas#team-a" {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	q := s.kube.quota("team-a", "gpu-pool-a")
	if q == nil || q.Labels[LabelManagedBy] != ManagedByValue || q.Annotations[AnnotationPool] != "pool-a" || len(q.Spec.Hard) != 1 ||
		hardOf(q, "pool-a") != 3 || len(q.Spec.Scopes) != 0 {
		t.Fatalf("created %+v", q)
	}
	if len(s.kube.recorded) != 1 || s.kube.recorded[0].Reason != reasonAdminQuotaCreated || s.kube.recorded[0].InvolvedObject.Kind != "ResourceQuota" ||
		s.kube.recorded[0].Namespace != "team-a" {
		t.Errorf("events %+v", s.kube.recorded)
	}
	if l := auditLines(t, s); len(l) != 1 || l[0]["verb"] != "create" || l[0]["resource"] != "resourcequotas" || l[0]["object"] != "gpu-pool-a" {
		t.Errorf("audit %v", l)
	}
	for name, tt := range map[string]struct {
		path string
		form url.Values
		code int
		text string
	}{
		"again":            {"/admin/quotas/team-a/create", url.Values{fieldPool: {"pool-a"}, fieldDevices: {"1"}}, 409, "already has a quota named gpu-pool-a"},
		"no team":          {"/admin/quotas/other/create", url.Values{fieldPool: {"pool-a"}, fieldDevices: {"1"}}, 409, "Namespace other has no team"},
		"no namespace":     {"/admin/quotas/nowhere/create", url.Values{fieldPool: {"pool-a"}, fieldDevices: {"1"}}, 404, textNotFound},
		"bad namespace":    {"/admin/quotas/Bad_NS/create", url.Values{fieldPool: {"pool-a"}, fieldDevices: {"1"}}, 404, textNotFound},
		"unknown pool":     {"/admin/quotas/team-b/create", url.Values{fieldPool: {"<b>x</b>"}, fieldDevices: {"1"}}, 422, "Choose one of the pools"},
		"negative":         {"/admin/quotas/team-b/create", url.Values{fieldPool: {"pool-b"}, fieldDevices: {"-1"}}, 422, "from 0 to 10000"},
		"not a number":     {"/admin/quotas/team-b/create", url.Values{fieldPool: {"pool-b"}, fieldDevices: {"2Gi"}}, 422, "from 0 to 10000"},
		"too many":         {"/admin/quotas/team-b/create", url.Values{fieldPool: {"pool-b"}, fieldDevices: {"10001"}}, 422, "from 0 to 10000"},
		"update unmanaged": {"/admin/quotas/team-b/gpus/update", quotaForm(&s.kube.quotas[0], "5"), 403, "not one the portal manages"},
		"delete unmanaged": {"/admin/quotas/team-b/gpus/delete", quotaForm(&s.kube.quotas[0], ""), 403, "not one the portal manages"},
		"update stale":     {"/admin/quotas/team-a/gpu-pool-a/update", url.Values{fieldUID: {string(q.UID)}, fieldResourceVersion: {"0"}, fieldDevices: {"5"}}, 409, "changed since you looked"},
		"update other uid": {"/admin/quotas/team-a/gpu-pool-a/update", url.Values{fieldUID: {"00000000-0000-4000-8000-999999999999"}, fieldResourceVersion: {q.ResourceVersion}, fieldDevices: {"5"}}, 409, "changed since you looked"},
		"update no uid":    {"/admin/quotas/team-a/gpu-pool-a/update", url.Values{fieldDevices: {"5"}}, 422, "which version"},
		"update bad count": {"/admin/quotas/team-a/gpu-pool-a/update", quotaForm(q, "x"), 422, "from 0 to 10000"},
		"delete stale":     {"/admin/quotas/team-a/gpu-pool-a/delete", url.Values{fieldUID: {string(q.UID)}, fieldResourceVersion: {"0"}}, 409, "changed since you looked"},
		"update missing":   {"/admin/quotas/team-a/gpu-pool-b/update", quotaForm(q, "5"), 404, textNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			// serial: one server mutated by the rows, checked after them
			rec := s.adminPost(t, tt.path, "root", tt.form, true)
			if rec.Code != tt.code || !strings.Contains(rec.Body.String(), tt.text) || strings.Contains(rec.Body.String(), "<b>x") {
				t.Errorf("code %d, want %d with %q: %s", rec.Code, tt.code, tt.text, rec.Body.String())
			}
		})
	}
	if got := s.kube.quota("team-b", "gpus"); got == nil || hardOf(got, "pool-a") != 2 {
		t.Fatalf("the unmanaged quota changed: %+v", got)
	}
	if len(s.kube.quotaPatches) != 0 || len(s.kube.quotasDeleted) != 0 || hardOf(s.kube.quota("team-a", "gpu-pool-a"), "pool-a") != 3 {
		t.Fatal("a refused write changed a quota")
	}
	// A quota with the managed name but without the label is not the
	// portal's.
	fake := quota("team-c", "gpu-pool-b", map[string]int64{"pool-b": 1}, nil)
	fake.UID, fake.ResourceVersion = "00000000-0000-4000-8000-0000000000bb", "1"
	s.kube.quotas = append(s.kube.quotas, fake)
	if rec := s.adminPost(t, "/admin/quotas/team-c/gpu-pool-b/delete", "root", quotaForm(&fake, ""), true); rec.Code != http.StatusForbidden {
		t.Errorf("delete of an unlabelled quota: %d", rec.Code)
	}

	// Update, then delete, the managed one.
	rec = s.adminPost(t, "/admin/quotas/team-a/gpu-pool-a/update", "root", quotaForm(q, "5"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	q2 := s.kube.quota("team-a", "gpu-pool-a")
	if hardOf(q2, "pool-a") != 5 || len(s.kube.quotaPatches) != 1 || !strings.Contains(s.kube.quotaPatches[0], `"resourceVersion":"1"`) {
		t.Fatalf("updated %+v, patches %v", q2, s.kube.quotaPatches)
	}
	// The form of before the update is stale now.
	if rec := s.adminPost(t, "/admin/quotas/team-a/gpu-pool-a/delete", "root", quotaForm(q, ""), true); rec.Code != http.StatusConflict {
		t.Errorf("delete with the old version: %d", rec.Code)
	}
	rec = s.adminPost(t, "/admin/quotas/team-a/gpu-pool-a/delete", "root", quotaForm(q2, ""), true)
	if rec.Code != http.StatusSeeOther || s.kube.quota("team-a", "gpu-pool-a") != nil || len(s.kube.quotasDeleted) != 1 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	reasons := []string{}
	for _, e := range s.kube.recorded {
		reasons = append(reasons, e.Reason)
	}
	if strings.Join(reasons, ",") != "AdminQuotaCreated,AdminQuotaUpdated,AdminQuotaDeleted" {
		t.Errorf("events %v", reasons)
	}
}

func TestManagedQuotaName(t *testing.T) {
	t.Parallel()
	for pool, want := range map[string]string{
		"gpu-a.example.com": "gpu-gpu-a-example-com",
		"pool-a":            "gpu-pool-a",
	} {
		if got := managedQuotaName(pool); got != want {
			t.Errorf("managedQuotaName(%q) = %q, want %q", pool, got, want)
		}
	}
	long := strings.Repeat("a", 60) + ".example.com"
	got := managedQuotaName(long)
	if len(validation.IsDNS1123Label(got)) > 0 || !strings.HasPrefix(got, "gpu-aaa") || got == managedQuotaName(long+"x") {
		t.Errorf("managedQuotaName(long) = %q", got)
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
	for _, bad := range []string{"<h2>SIM-A-80GB", "SIM-Z", "sim-d.gpu-a.example.com", "name: evil", `<form method="post"`} {
		if strings.Contains(mainContent(body), bad) {
			t.Errorf("the pools page holds %q", bad)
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
	rec := s.do("GET", "/admin/fragmentation", "root")
	if rec.Code != 200 {
		t.Fatalf("GET /admin/fragmentation: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"2 partly used cards", "<code>team-a/frag-one</code>", "20Gi on SIM-A-80GB #1, 20 GB slice, 1 pod", "<code>card-0-part-0</code>", "<code>team-a/frag-two</code>",
		"<code>team-a/frag-three</code>", "no pod uses it", "Partly used", "20Gi &times;",
		"&lt;script&gt;", `class="subnav-current" aria-current="page">Fragmentation</a>`,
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
	if !regexp.MustCompile(`(?s)frag-other-pool</code> <span class="muted">20Gi on &lt;script&gt;alert\(1\)&lt;/script&gt; #1, 20 GB slice, 0 pods</span>.*?<details><summary>Raw device</summary><code>card-0-part-2`).MatchString(body) {
		t.Error("pool-b's assignment is not on its card")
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

// hardOf is the device count of pool in q.
func hardOf(q *corev1.ResourceQuota, pool string) int64 {
	v := q.Spec.Hard[quotaResourceName(pool)]
	return v.Value()
}

// adminPost is postForm after the write rate limit's window has passed.
func (s testServer) adminPost(t *testing.T, path, user string, values url.Values, withCSRF bool, extra ...string) *httptest.ResponseRecorder {
	t.Helper()
	s.clk.Advance(WriteRateWindow)
	return s.postForm(t, path, user, values, withCSRF, extra...)
}

func TestQuotaFence(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	if got := s.quotaFenceReason(); got != "" || s.kube.fenceProbes != 1 {
		t.Fatalf("the denied probe leaves writes disabled (%q) or was not made (%d)", got, s.kube.fenceProbes)
	}
	create := url.Values{fieldPool: {"pool-a"}, fieldDevices: {"1"}}
	for name, setup := range map[string]func(){
		"the policy admits the probe": func() { s.kube.fenceAdmits = true },
		"the probe fails":             func() { s.kube.fenceErr = errors.New("connection refused") },
		"RBAC refuses the probe": func() {
			s.kube.fenceErr = apierrors.NewForbidden(schema.GroupResource{Resource: "resourcequotas"}, "x", errors.New("cannot create resource"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			// serial: one server whose fence fakes the rows set
			s.kube.fenceAdmits, s.kube.fenceErr = false, nil
			setup()
			s.srv.CheckQuotaFence(t.Context())
			if s.quotaFenceReason() == "" {
				t.Fatal("quota writes stay enabled")
			}
			if !strings.Contains(s.logs.String(), `"level":"WARN","msg":"quota writes of the Admin view are disabled"`) {
				t.Error("no warning logged")
			}
			body := s.do("GET", "/admin/quotas", "root").Body.String()
			if !strings.Contains(body, "Quota writes are disabled:") || strings.Contains(body, `action="/admin/quotas/team-a/create"`) {
				t.Errorf("the quotas page offers writes:\n%s", body)
			}
			if rec := s.adminPost(t, "/admin/quotas/team-a/create", "root", create, true); rec.Code != http.StatusServiceUnavailable ||
				!strings.Contains(rec.Body.String(), "portal-quota-protection") {
				t.Errorf("create while disabled: %d %s", rec.Code, rec.Body.String())
			}
			s.kube.quotas = append(s.kube.quotas, managedQuota("team-c", "pool-a", 2))
			q := s.kube.quota("team-c", "gpu-pool-a")
			for _, p := range []string{"/admin/quotas/team-c/gpu-pool-a/update", "/admin/quotas/team-c/gpu-pool-a/delete"} {
				if rec := s.adminPost(t, p, "root", quotaForm(q, "3"), true); rec.Code != http.StatusServiceUnavailable {
					t.Errorf("%s while disabled: %d", p, rec.Code)
				}
			}
			if s.kube.quota("team-a", "gpu-pool-a") != nil || hardOf(s.kube.quota("team-c", "gpu-pool-a"), "pool-a") != 2 || len(s.kube.quotaPatches) != 0 {
				t.Error("a quota was written while disabled")
			}
			s.kube.quotas = s.kube.quotas[:len(s.kube.quotas)-1]
		})
	}
	// The next check that sees the denial enables them again.
	s.kube.fenceAdmits, s.kube.fenceErr = false, nil
	s.srv.CheckQuotaFence(t.Context())
	if rec := s.adminPost(t, "/admin/quotas/team-a/create", "root", create, true); rec.Code != http.StatusSeeOther {
		t.Errorf("create after a passing check: %d %s", rec.Code, rec.Body.String())
	}
	// A portal that does not know its namespace keeps them disabled.
	s.srv.cfg.Namespace = ""
	s.srv.CheckQuotaFence(t.Context())
	if !strings.Contains(s.quotaFenceReason(), "does not know its own namespace") {
		t.Errorf("reason %q", s.quotaFenceReason())
	}
}

func TestQuotaFenceBeforeTheFirstCheck(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	srv, err := NewServer(s.srv.cfg, s.srv.authn, s.srv.checker, s.srv.namespaces, s.srv.csrf, s.srv.inventory, s.kube, s.srv.log)
	if err != nil {
		t.Fatal(err)
	}
	if srv.quotaWritesDisabled() != fenceNotChecked {
		t.Errorf("before the first check: %q", srv.quotaWritesDisabled())
	}
}

func (s testServer) quotaFenceReason() string { return s.srv.quotaWritesDisabled() }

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
		"The history is best effort", "the source is claimed by the writer and can be forged", "The audit record is the portal's log.",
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
	for name, pools := range map[string]*string{"other pools": ptrTo("pool-a"), "no parameters": nil} {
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
