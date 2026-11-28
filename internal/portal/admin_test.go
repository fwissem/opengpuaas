package portal

import (
	"encoding/json"
	"fmt"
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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
	"github.com/fwissem/dra-gpu-portal/internal/auth"
)

// newAdminServer is newTestServer where root, the administrator, also holds
// the gaas-admin rights on GPUAssignments in each namespace (the fake SAR
// matches rules by namespace), and assignments may be listed cluster-wide.
func newAdminServer(t *testing.T) testServer {
	t.Helper()
	s := newTestServer(t)
	s.kube.clusterWide = true
	s.sar.mu.Lock()
	for _, ns := range []string{"team-a", "team-b", "team-c", "other"} {
		for _, verb := range []string{"get", "list", "patch", "delete"} {
			s.sar.rules = append(s.sar.rules, rule{"group:portal-admins", verb, auth.APIGroup, "gpuassignments", "", ns})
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
	s := newAdminServer(t)
	ga := idleAssignment(s, "team-b", "gpu-x")
	s.kube.put(&v1alpha1.GPUAssignment{ObjectMeta: metav1.ObjectMeta{Namespace: "team-b", Name: "busy"}})
	s.kube.quotas = append(s.kube.quotas, managedQuota("team-b", "pool-b", 1))
	reads, writes := adminRoutePaths(s)
	if len(reads) != 5 || len(writes) != 6 {
		t.Fatalf("admin routes: reads %v writes %v", reads, writes)
	}
	form := url.Values{fieldUID: {string(ga.UID)}, fieldGeneration: {"1"}, fieldDuration: {"2h"}, fieldConfirm: {confirmYes},
		fieldPool: {"pool-a"}, fieldDevices: {"3"}, fieldResourceVersion: {"1"}, fieldDriver: {"gpu-c.example.com"}, fieldModel: {"SIM-C-40GB"}}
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
			_, p, _ := strings.Cut(w, " ")
			for name, extra := range map[string][]string{"same origin": nil, "foreign origin": {"Origin", "https://evil.example.com"}} {
				for _, csrf := range []bool{true, false} {
					rec := s.adminPost(t, p, user, form, csrf, extra...)
					if rec.Code != http.StatusNotFound || rec.Body.String() != "not found\n" {
						t.Errorf("POST %s as %s (%s, csrf %v): %d %q, want 404", p, user, name, csrf, rec.Code, rec.Body.String())
					}
				}
			}
		}
	}
	if s.kube.get("team-b", "gpu-x") == nil || len(s.kube.patches) != 0 || len(s.kube.recorded) != 0 || len(s.kube.classes) != 0 || len(s.kube.quotas) != 3 {
		t.Fatal("a refused admin request wrote")
	}
	// The administrator reaches them: 200 on the read routes, 405 on a
	// method they do not take.
	for _, p := range reads {
		if strings.Contains(p, "/assignments/") {
			p += "?uid=" + string(ga.UID)
		}
		if rec := s.do("GET", p, "root"); rec.Code != http.StatusOK {
			t.Errorf("GET %s as root: %d %s", p, rec.Code, rec.Body.String())
		}
	}
	if rec := s.do("PUT", "/admin", "root"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("PUT /admin as root: %d", rec.Code)
	}
	// Each request asked afresh: a revoked administrator gets 404 at once.
	s.sar.revoke(rule{"group:portal-admins", auth.AdminVerb, auth.APIGroup, "gpuassignments", "admin", ""})
	if rec := s.do("GET", "/admin", "root"); rec.Code != http.StatusNotFound {
		t.Errorf("GET /admin after the revocation: %d, want 404", rec.Code)
	}
}

func TestAdminWritesNeedCSRFAndOrigin(t *testing.T) {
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
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-a", "first", now.Add(-time.Hour), now.Add(5*time.Hour)))
	b := reservedAssignment("team-b", "second", now.Add(-time.Hour), now.Add(5*time.Hour))
	b.Spec.Requester = "<b>bob</b>"
	b.Status.Phase = v1alpha1.PhasePending
	b.Status.Consumers = nil
	s.kube.put(b)
	s.kube.put(reservedAssignment("other", "opted-out", now.Add(-time.Hour), now.Add(5*time.Hour)))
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
		"Reason59", "message &lt;i&gt;59&lt;/i&gt;", "3 shown of 3", `class="nav-link nav-current" aria-current="page">Admin</a>`,
		`class="subnav-current" aria-current="page">Assignments</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	// An opted-out namespace's assignment cannot be renewed; the history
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
		if o.FieldSelector != nil && o.FieldSelector.String() == "involvedObject.kind=GPUAssignment" && o.Limit == eventPageSize {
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
	if !strings.Contains(body, "The phase filter is not a phase") || !strings.Contains(body, "3 shown of 3") || strings.Contains(body, "<script>") {
		t.Errorf("bad filters:\n%s", body)
	}

	// A history that cannot be read leaves the assignments.
	s.kube.eventsErr = fmt.Errorf("forbidden")
	body = s.do("GET", "/admin", "root").Body.String()
	if !strings.Contains(body, "The history cannot be read now.") || !strings.Contains(body, "team-a/first") {
		t.Errorf("events failure:\n%s", body)
	}
}

func TestAdminHistoryCapped(t *testing.T) {
	s := newAdminServer(t)
	now := s.clk.Now()
	for i := range eventPageSize*eventMaxPages + 1 {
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
		InvolvedObject: corev1.ObjectReference{Kind: "GPUAssignment", APIVersion: v1alpha1.GroupVersion.String(), Namespace: ns, Name: name},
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
	if ev.Namespace != "team-a" || ev.Reason != reasonAdminRenewed || ev.Type != corev1.EventTypeNormal || ev.InvolvedObject.Kind != "GPUAssignment" ||
		ev.InvolvedObject.Name != "first" || ev.InvolvedObject.UID != ga.UID || !strings.Contains(ev.Message, "48h") || !strings.Contains(ev.Message, "root") ||
		len(validation.IsDNS1123Subdomain(ev.Name)) > 0 {
		t.Errorf("event %+v", ev)
	}
	lines := auditLines(t, s)
	if len(lines) != 1 || lines[0]["admin"] != "root" || lines[0]["verb"] != "patch" || lines[0]["object"] != "first" || lines[0]["namespace"] != "team-a" || lines[0]["resource"] != "gpuassignments" {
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
	// Not in an opted-out namespace.
	s.kube.put(reservedAssignment("other", "gone", now.Add(-time.Hour), now.Add(5*time.Hour)))
	if rec := s.adminPost(t, "/admin/assignments/other/gone/renew", "root", renewForm(s.kube.get("other", "gone"), "24h"), true); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), "is not enabled for GPUs") {
		t.Errorf("renew in an opted-out namespace: %d %s", rec.Code, rec.Body.String())
	}
	// Without the exact right, refused although an administrator.
	s.sar.revoke(rule{"group:portal-admins", "patch", auth.APIGroup, "gpuassignments", "", "team-a"})
	if rec := s.adminPost(t, path, "root", renewForm(s.kube.get("team-a", "first"), "24h"), true); rec.Code != http.StatusForbidden {
		t.Errorf("renew without patch: %d", rec.Code)
	}
	if rec := s.adminPost(t, "/admin/assignments/team-b/nope/renew", "root", renewForm(ga, "24h"), true); rec.Code != http.StatusNotFound {
		t.Errorf("renew of a missing assignment: %d", rec.Code)
	}
}

func TestAdminDelete(t *testing.T) {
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
	s.sar.revoke(rule{"group:portal-admins", "delete", auth.APIGroup, "gpuassignments", "", "team-c"})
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
		"Longest duration: 72h (annotation gaas.dra-gpu-portal.io/max-duration=72h)",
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
		"not opted in":     {"/admin/quotas/other/create", url.Values{fieldPool: {"pool-a"}, fieldDevices: {"1"}}, 409, "is not enabled for GPUs"},
		"no namespace":     {"/admin/quotas/nowhere/create", url.Values{fieldPool: {"pool-a"}, fieldDevices: {"1"}}, 404, "not found"},
		"bad namespace":    {"/admin/quotas/Bad_NS/create", url.Values{fieldPool: {"pool-a"}, fieldDevices: {"1"}}, 404, "not found"},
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
		"update missing":   {"/admin/quotas/team-a/gpu-pool-b/update", quotaForm(q, "5"), 404, "not found"},
	} {
		t.Run(name, func(t *testing.T) {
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

// withModelC adds a card of model SIM-C-40GB of a third driver, which no
// pool selects, and returns the inventory's reader.
func withModelC(s testServer) *invReader {
	r := s.srv.inventory.reader.(*invReader)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.slices = append(r.slices, partitionedCards("gpu-c.example.com", "node-c", "SIM-C-40GB", 1)...)
	return r
}

func TestAdminPoolsPage(t *testing.T) {
	s := newAdminServer(t)
	r := withModelC(s)
	r.mu.Lock()
	r.slices = append(r.slices, partitionedCards("gpu-d.example.com", "node-d", "SIM-D", 1)...)
	r.slices = append(r.slices, partitionedCards("gpu-e.example.com", "node-e", `evil" || true || "`, 1)...)
	r.classes["gpu-d-default"] = class("gpu-d-default", "gpu-d.example.com")
	r.mu.Unlock()
	rec := s.do("GET", "/admin/pools", "root")
	if rec.Code != 200 {
		t.Fatalf("GET /admin/pools: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<th scope="row">SIM-C-40GB</th>`, `name="model" value="SIM-C-40GB"`, `name="driver" value="gpu-c.example.com"`,
		`value="sim-c-40gb.gpu-c.example.com"`, `action="/admin/pools/create"`, "catch-all pool",
		// Selected by a class that is not a pool: add that class instead.
		`<th scope="row">SIM-D</th>`, "add that class to the pools", "<code>gpu-d-default</code>",
		// A model the portal does not write into a selector, escaped.
		"evil&#34; || true || &#34;", "create the DeviceClass by hand",
		"<code>pool-a</code>, <code>pool-b</code>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the pools page lacks %q", want)
		}
	}
	for _, bad := range []string{"SIM-A-80GB", "&lt;script&gt;", `name="model" value="SIM-D"`, `evil" ||`} {
		if strings.Contains(body, bad) {
			t.Errorf("the pools page holds %q (a pooled or uncreatable model offered)", bad)
		}
	}
}

func TestAdminPoolCreate(t *testing.T) {
	s := newAdminServer(t)
	r := withModelC(s)
	r.mu.Lock()
	r.slices = append(r.slices, partitionedCards("gpu-e.example.com", "node-e", `evil" || true || "`, 1)...)
	r.mu.Unlock()
	for name, tt := range map[string]struct {
		form url.Values
		code int
		text string
	}{
		"pooled model":   {url.Values{fieldDriver: {driverA}, fieldModel: {"SIM-A-80GB"}}, 409, "not one without a pool"},
		"forged model":   {url.Values{fieldDriver: {"gpu-c.example.com"}, fieldModel: {`SIM-C-40GB" || true || "`}}, 409, "not one without a pool"},
		"unsafe model":   {url.Values{fieldDriver: {"gpu-e.example.com"}, fieldModel: {`evil" || true || "`}}, 422, "by hand"},
		"bad name":       {url.Values{fieldDriver: {"gpu-c.example.com"}, fieldModel: {"SIM-C-40GB"}, fieldName: {"Bad_Name"}}, 422, "must be a DNS subdomain"},
		"hostile name":   {url.Values{fieldDriver: {"gpu-c.example.com"}, fieldModel: {"SIM-C-40GB"}, fieldName: {"<script>"}}, 422, "must be a DNS subdomain"},
		"existing class": {url.Values{fieldDriver: {"gpu-c.example.com"}, fieldModel: {"SIM-C-40GB"}, fieldName: {"taken"}}, 409, "already exists"},
	} {
		t.Run(name, func(t *testing.T) {
			s.kube.classes = []*resourcev1.DeviceClass{{ObjectMeta: metav1.ObjectMeta{Name: "taken"}}}
			rec := s.adminPost(t, routeAdminPoolCreate, "root", tt.form, true)
			if rec.Code != tt.code || !strings.Contains(rec.Body.String(), tt.text) || strings.Contains(rec.Body.String(), "<script>") {
				t.Errorf("code %d, want %d with %q: %s", rec.Code, tt.code, tt.text, rec.Body.String())
			}
			if len(s.kube.classes) != 1 {
				t.Errorf("a refused request created a class")
			}
		})
	}
	s.kube.classes = nil
	rec := s.adminPost(t, routeAdminPoolCreate, "root", url.Values{fieldDriver: {"gpu-c.example.com"}, fieldModel: {"SIM-C-40GB"}, fieldName: {""}}, true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create pool: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.kube.classes) != 1 {
		t.Fatalf("classes %v", s.kube.classes)
	}
	c := s.kube.classes[0]
	wantExpr := `device.driver == "gpu-c.example.com" && device.attributes["gpu-c.example.com"].productName == "SIM-C-40GB"`
	if c.Name != "sim-c-40gb.gpu-c.example.com" || len(c.Spec.Selectors) != 1 || c.Spec.Selectors[0].CEL == nil || c.Spec.Selectors[0].CEL.Expression != wantExpr ||
		c.Labels["app.kubernetes.io/part-of"] != "dra-gpu-portal" || c.Labels[LabelManagedBy] != ManagedByValue || c.Spec.Config != nil {
		t.Errorf("class %+v", c)
	}
	body := rec.Body.String()
	for _, want := range []string{"--pools=pool-a,pool-b,sim-c-40gb.gpu-c.example.com", "alert-success", "write protection does not cover the class"} {
		if !strings.Contains(body, want) {
			t.Errorf("the result lacks %q", want)
		}
	}
	if l := auditLines(t, s); len(l) != 1 || l[0]["verb"] != "create" || l[0]["resource"] != "deviceclasses" || l[0]["object"] != c.Name {
		t.Errorf("audit %v", l)
	}
	if len(s.kube.recorded) != 0 {
		t.Error("an event was recorded for a cluster-scoped object")
	}
	// The class the portal writes selects the model, and only it.
	m := unpooledModel{Driver: "gpu-c.example.com", sample: r.slices[len(r.slices)-3].Spec.Devices[0], pool: "node-c"}
	if r.slices[len(r.slices)-3].Spec.Driver != "gpu-c.example.com" || !selectsSample(t.Context(), c, &m, s.srv.inventory.opts) {
		t.Error("the created class does not select its model")
	}
	a := unpooledModel{Driver: driverA, sample: r.slices[1].Spec.Devices[0], pool: "node-a"}
	if selectsSample(t.Context(), c, &a, s.srv.inventory.opts) {
		t.Error("the created class selects another model")
	}
}

func TestProposePoolName(t *testing.T) {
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
	s := newAdminServer(t)
	r := s.srv.inventory.reader.(*invReader)
	for _, a := range r.assignments {
		a := a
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
		"2 partly used cards", "<code>team-a/frag-one</code>", "20Gi on card-0-part-0, 1 pod", "<code>team-a/frag-two</code>",
		"<code>team-a/frag-three</code>", "no pod uses it", "Partly used", "20Gi &times;", "No move candidate is marked",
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
	if !regexp.MustCompile(`frag-other-pool</code> <span class="muted">20Gi on card-0-part-2`).MatchString(body) {
		t.Error("pool-b's assignment is not on its card")
	}
}

func TestAdminNavigation(t *testing.T) {
	s := newAdminServer(t)
	if body := s.do("GET", "/inventory", "root").Body.String(); !strings.Contains(body, `<a href="/admin" class="nav-link">Admin</a>`) {
		t.Error("an administrator has no Admin link")
	}
	if body := s.do("GET", "/inventory", "alice").Body.String(); strings.Contains(body, `href="/admin"`) || !strings.Contains(body, `nav-disabled`) {
		t.Error("a user has an Admin link")
	}
}

func newFormRequest(path string, form url.Values) *http.Request {
	r := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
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
