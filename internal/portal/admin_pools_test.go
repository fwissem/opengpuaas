package portal

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// poolSave is the form of the Pools page for pool-a at resourceVersion rv,
// the way a browser sends it: a checkbox that is off is absent.
func poolSave(rv string, kv ...string) url.Values {
	v := url.Values{"resourceVersion": {rv}}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return v
}

func TestAdminPoolsPageShowsTheEditForms(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuPools[0].Spec.DisplayName = "A100 big"
	s.kube.gpuPools[0].Spec.Default = false
	q := resource.MustParse("160Gi")
	s.kube.gpuPools[0].Spec.TeamQuota = &q
	s.kube.gpuPools = s.kube.gpuPools[:1] // pool-b has no GPUPool object yet
	rec := s.do("GET", "/admin/pools", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/pools: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"New pools are default", `href="/admin/settings"`, "160 GB", "no GPUPool object yet",
		"Card models without a pool", "Trail of pool",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the pools page lacks %q", want)
		}
	}
	f := formTo(t, body, "/admin/pools/pool-a")
	if f.Fields.Get("displayName") != "A100 big" || f.Fields.Get("teamQuota") != "160" || f.Fields.Get("resourceVersion") != "7" ||
		f.Fields.Get("enabled") == "" || f.Fields.Get("default") != "" || f.Fields.Get("csrf_token") == "" {
		t.Errorf("the form of pool-a sends %v", f.Fields)
	}
	if !f.Boxes["enabled"] || !f.Boxes["default"] {
		t.Errorf("the form has no switch for enabled and default: %v", f.Boxes)
	}
	for _, other := range pageForms(body) {
		if other.Action != "/admin/pools/pool-a" {
			t.Errorf("the page posts to %s: only the pools that have an object can be saved", other.Action)
		}
	}
	// No field for what the portal does not write (the mode it writes since
	// step 7e: TestAdminPoolsMode).
	for _, bad := range []string{"productionQuota", "priceWeight", "fullCardOnly"} {
		if strings.Contains(body, bad) {
			t.Errorf("the pools page offers %q", bad)
		}
	}
}

func TestAdminPoolsPageNamesTheNewPoolsSetting(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	if body := s.do("GET", "/admin/pools", "root").Body.String(); !strings.Contains(body, "New pools are default.") {
		t.Error("without the setting, new pools are default")
	}
	s.kube.params.Data[teams.ParamNewPoolsDefault] = "false"
	if body := s.do("GET", "/admin/pools", "root").Body.String(); !strings.Contains(body, "New pools are not default.") {
		t.Error("the setting false is not shown")
	}
}

func TestAdminPoolsSaveWritesTheSpecAndTheTrail(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "displayName", " Big A100 ", "enabled", "on", "teamQuota", "160"), true)
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/admin/pools") {
		t.Fatalf("save: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	got := s.kube.pool("pool-a")
	want := resource.MustParse("160Gi")
	if got.Spec.DisplayName != "Big A100" || !got.Spec.Enabled || got.Spec.Default || got.Spec.TeamQuota == nil || got.Spec.TeamQuota.Cmp(want) != 0 {
		t.Fatalf("spec after the save: %+v", got.Spec)
	}
	if got.Spec.DeviceClassName != "pool-a" {
		t.Errorf("the save changed the device class: %+v", got.Spec)
	}
	trail := trailOf(got)
	if len(trail) != 1 || trail[0].By != "root" || trail[0].Generation != got.Generation || !strings.Contains(trail[0].What, "team quota") {
		t.Fatalf("trail %+v, generation %d", trail, got.Generation)
	}
	if got.Generation != 2 {
		t.Errorf("generation %d, want 2: the spec changed", got.Generation)
	}
	if len(s.kube.writes) != 1 || s.kube.writes[0] != "update GPUPool/pool-a" {
		t.Errorf("writes %v, want one update of the GPUPool and nothing created or deleted", s.kube.writes)
	}
	// One Event on the cluster-scoped pool, in the application's namespace.
	if len(s.kube.recorded) != 1 {
		t.Fatalf("events %+v", s.kube.recorded)
	}
	e := s.kube.recorded[0]
	if e.Namespace != "default" || e.InvolvedObject.Kind != "GPUPool" || e.InvolvedObject.Name != "pool-a" || e.InvolvedObject.Namespace != "" ||
		e.Reason != reasonAdminPoolSaved || e.Type != corev1.EventTypeNormal || !strings.Contains(e.Message, "root") {
		t.Errorf("event %+v", e)
	}
	if !strings.Contains(s.logs.String(), `"msg":"admin write"`) || !strings.Contains(s.logs.String(), `"resource":"gpupools"`) {
		t.Errorf("no admin write line in the log: %s", s.logs.String())
	}
	// The page shows the trail entry and no warning about the oc.
	body := s.do("GET", "/admin/pools", "root").Body.String()
	if !strings.Contains(body, "team quota") || strings.Contains(body, "changed outside the portal") {
		t.Errorf("the page after the save: %s", mainContent(body))
	}
}

func TestAdminPoolsSaveRefusesBadValues(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		field string
		value string
	}{
		{"negative quota", "teamQuota", "-1"},
		{"garbage quota", "teamQuota", "lots"},
		{"fractional gigabytes", "teamQuota", "1.5"},
		{"a unit", "teamQuota", "40Gi"},
		{"an exponent", "teamQuota", "1e3"},
		{"above one pebibyte", "teamQuota", "1048577"},
		{"far above it", "teamQuota", "99999999999999999999999"},
		{"a sign", "teamQuota", "+5"},
		{"a display name of 65 characters", "displayName", strings.Repeat("a", 65)},
		{"a control character", "displayName", "a\x00b"},
		{"a new line", "displayName", "a\nb"},
		{"a zero width space", "displayName", "a\u200bb"},
		{"a right to left override", "displayName", "a\u202eb"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", tt.field, tt.value), true)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("%s=%q: %d, want 422", tt.field, tt.value, rec.Code)
			}
			if len(s.kube.writes) != 0 {
				t.Errorf("a refused value was written: %v", s.kube.writes)
			}
		})
	}
}

// TestAdminPoolsMode: the form offers the mode with the count of the
// reservations that keep their devices; a save writes it and says so in the
// trail; a mode that does not exist is refused; a form without the field
// keeps the mode.
func TestAdminPoolsMode(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	now := s.clk.Now()
	held := reservedAssignment("team-b", "held", now.Add(-time.Hour), now.Add(time.Hour))
	s.kube.put(held)
	body := s.do("GET", "/admin/pools", "root").Body.String()
	for _, want := range []string{`<select id="mode-pool-a" name="mode">`, `<option value="Sliced" selected>`, `<option value="WholeCard">`,
		"1 reservation on this pool keeps its devices; new requests follow the new mode."} {
		if !strings.Contains(body, want) {
			t.Errorf("the pools page lacks %q", want)
		}
	}
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "default", "on", "mode", "WholeCard"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save of the mode: %d %s", rec.Code, mainContent(rec.Body.String()))
	}
	got := s.kube.pool("pool-a")
	if got.Spec.Mode != v1alpha1.PoolModeWholeCard {
		t.Errorf("mode after the save %q, want WholeCard", got.Spec.Mode)
	}
	if trail := trailOf(got); len(trail) != 1 || !strings.Contains(trail[0].What, "mode WholeCard (was Sliced)") {
		t.Errorf("trail %+v", trail)
	}
	rec = s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(got.ResourceVersion, "enabled", "on", "default", "on"), true)
	if rec.Code != http.StatusSeeOther || s.kube.pool("pool-a").Spec.Mode != v1alpha1.PoolModeWholeCard {
		t.Errorf("a form without the mode: %d, mode %q; want it kept", rec.Code, s.kube.pool("pool-a").Spec.Mode)
	}
	writes := len(s.kube.writes)
	rec = s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(s.kube.pool("pool-a").ResourceVersion, "enabled", "on", "mode", "Shared"), true)
	if rec.Code != http.StatusUnprocessableEntity || len(s.kube.writes) != writes {
		t.Errorf("mode Shared: %d, writes %v; want 422 and nothing written", rec.Code, s.kube.writes)
	}
}

func TestAdminPoolsSaveAcceptsTheEdges(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	for _, v := range []string{"1048576", "0", "40"} {
		rv := s.kube.pool("pool-a").ResourceVersion
		if rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(rv, "enabled", "on", "teamQuota", v), true); rec.Code != http.StatusSeeOther {
			t.Errorf("teamQuota=%q: %d, want 303", v, rec.Code)
		}
	}
	// Whole gigabytes are written as Gi.
	if q := s.kube.pool("pool-a").Spec.TeamQuota; q == nil || q.String() != "40Gi" {
		t.Errorf("40 stored as %v, want 40Gi", q)
	}
	// Zero is a limit: the pool is open and nothing fits.
	s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(s.kube.pool("pool-a").ResourceVersion, "enabled", "on", "teamQuota", "0"), true)
	if q := s.kube.pool("pool-a").Spec.TeamQuota; q == nil || !q.IsZero() {
		t.Errorf("teamQuota 0 stored as %v", q)
	}
	// Empty is no limit.
	s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(s.kube.pool("pool-a").ResourceVersion, "enabled", "on", "teamQuota", ""), true)
	if q := s.kube.pool("pool-a").Spec.TeamQuota; q != nil {
		t.Errorf("an empty quota left %v: empty means no limit", q)
	}
	name := strings.Repeat("é", 64)
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(s.kube.pool("pool-a").ResourceVersion, "enabled", "on", "displayName", name), true); rec.Code != http.StatusSeeOther {
		t.Errorf("a display name of 64 characters: %d", rec.Code)
	}
}

func TestAdminPoolsSaveRefusesAStaleResourceVersion(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("6", "enabled", "on", "teamQuota", "40"), true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Changed since you looked") {
		t.Errorf("a stale resourceVersion: %d %s", rec.Code, rec.Body.String())
	}
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("", "enabled", "on", "teamQuota", "40"), true); rec.Code != http.StatusConflict {
		t.Errorf("no resourceVersion: %d, want 409", rec.Code)
	}
	if len(s.kube.writes) != 0 {
		t.Errorf("written: %v", s.kube.writes)
	}
	// The API's own conflict, between the read and the write, says the same.
	s.kube.updateErr = apierrors.NewConflict(gpuPoolResource, "pool-a", fmt.Errorf("the object has been modified"))
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "teamQuota", "40"), true); rec.Code != http.StatusConflict {
		t.Errorf("a conflict of the API: %d, want 409", rec.Code)
	}
}

func TestAdminPoolsSaveRefusesAPoolThatIsNotListed(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuPools = append(s.kube.gpuPools, poolObject("not-listed"))
	for _, name := range []string{"not-listed", "nope", "pool-c"} {
		if rec := s.adminPost(t, "/admin/pools/"+name, "root", poolSave("7", "enabled", "on"), true); rec.Code != http.StatusNotFound {
			t.Errorf("POST /admin/pools/%s: %d, want 404", name, rec.Code)
		}
	}
	// A listed pool without an object is not created by the portal.
	s.kube.gpuPools = s.kube.gpuPools[:1]
	if rec := s.adminPost(t, "/admin/pools/pool-b", "root", poolSave("", "enabled", "on"), true); rec.Code != http.StatusNotFound {
		t.Errorf("a listed pool with no object: %d, want 404", rec.Code)
	}
	if len(s.kube.writes) != 0 {
		t.Errorf("written: %v", s.kube.writes)
	}
}

func TestAdminPoolsSaveWithoutChangeWritesNothing(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "default", "on"), true)
	if rec.Code != http.StatusSeeOther || len(s.kube.writes) != 0 || len(s.kube.recorded) != 0 {
		t.Errorf("a save of the values it shows: %d, writes %v, events %d", rec.Code, s.kube.writes, len(s.kube.recorded))
	}
}

func TestAdminPoolsCRDRefusalIs422(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.updateErr = apierrors.NewInvalid(v1alpha1.GroupVersion.WithKind("GPUPool").GroupKind(), "pool-a",
		field.ErrorList{field.Invalid(field.NewPath("spec", "teamQuota"), "x", "teamQuota must be a non-negative quantity")})
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "teamQuota", "40"), true)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "non-negative") {
		t.Errorf("a refusal of the CRD: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdminPoolsEachWriteAppendsOneTrailEntryAndKeepsTwenty(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	for i := range 25 {
		rv := s.kube.pool("pool-a").ResourceVersion
		rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(rv, "enabled", "on", "teamQuota", fmt.Sprint(10+i)), true)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("save %d: %d %s", i, rec.Code, rec.Body.String())
		}
		if want := min(i+1, trailKeep); len(trailOf(s.kube.pool("pool-a"))) != want {
			t.Fatalf("after save %d: %d entries, want %d", i, len(trailOf(s.kube.pool("pool-a"))), want)
		}
	}
	got := s.kube.pool("pool-a")
	entries := trailOf(got)
	if entries[len(entries)-1].Generation != got.Generation || entries[0].Generation != got.Generation-trailKeep+1 {
		t.Errorf("generations %d..%d of an object at %d", entries[0].Generation, entries[len(entries)-1].Generation, got.Generation)
	}
}

func TestAdminPoolsShowAnEditMadeWithOc(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "teamQuota", "40"), true)
	if strings.Contains(s.do("GET", "/admin/pools", "root").Body.String(), "changed outside the portal") {
		t.Fatal("a pool the portal wrote last is shown as changed outside it")
	}
	// An oc edit moves the generation and leaves the trail where it was.
	s.kube.mu.Lock()
	s.kube.gpuPools[0].Generation++
	s.kube.mu.Unlock()
	body := s.do("GET", "/admin/pools", "root").Body.String()
	want := "changed outside the portal since " + s.clk.Now().UTC().Format(timeFormat)
	if !strings.Contains(body, want) {
		t.Errorf("the page lacks %q: %s", want, mainContent(body))
	}
}

// poolEvent is an event of the Pools or Teams page about a cluster-scoped
// object, in namespace ns.
func poolEvent(ns, kind, name, reason string, source string, at time.Time) corev1.Event {
	return corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: ns, Name: name + "." + reason},
		InvolvedObject: corev1.ObjectReference{Kind: kind, APIVersion: v1alpha1.GroupVersion.String(), Name: name},
		Reason:         reason, Message: "by root", Type: corev1.EventTypeNormal, LastTimestamp: metav1.NewTime(at), Count: 1,
		Source: corev1.EventSource{Component: source},
	}
}

// TestAdminHistoryReadsPoolAndTeamEvents: the events of a GPUPool and a
// GPUTeam live in the default namespace (the API server refuses one of a
// cluster-scoped object elsewhere), and the history lists them with the
// assignments' events; a forged one from another source is marked, one
// in another namespace is not read.
func TestAdminHistoryReadsPoolAndTeamEvents(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	now := s.clk.Now()
	s.kube.events = []corev1.Event{
		poolEvent("default", "GPUPool", "pool-a", "AdminPoolSaved", eventComponent, now),
		poolEvent("default", "GPUTeam", "team-a", "AdminTeamSaved", "someone", now.Add(time.Second)),
		poolEvent("opengpuaas", "GPUPool", "pool-b", "ElsewhereReason", eventComponent, now.Add(2*time.Second)),
	}
	body := s.do("GET", "/admin", "root").Body.String()
	for _, want := range []string{"GPUPool pool-a", "AdminPoolSaved", "GPUTeam team-a", "AdminTeamSaved", "other source"} {
		if !strings.Contains(body, want) {
			t.Errorf("the history lacks %q", want)
		}
	}
	if strings.Contains(body, "ElsewhereReason") {
		t.Error("the history reads events of a cluster-scoped object outside the default namespace")
	}
}

// TestAdminEventOfAClusterScopedObjectIsValid: the fake refuses what the API
// server refuses, so the event of a pool save is in default, naming no namespace.
func TestAdminEventOfAClusterScopedObjectIsValid(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "teamQuota", "5"), true)
	if len(s.kube.recorded) != 1 || s.kube.recorded[0].Namespace != "default" || s.kube.recorded[0].InvolvedObject.Namespace != "" {
		t.Fatalf("events %+v", s.kube.recorded)
	}
	ev := s.kube.recorded[0].DeepCopy()
	ev.Namespace = "opengpuaas"
	if err := s.kube.Create(t.Context(), ev); err == nil {
		t.Error("the fake accepts an event of a cluster-scoped object in another namespace")
	}
}

func TestAdminPoolsPageSaysWhenTheNewPoolsSettingIsUnknown(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.paramsFailFrom = 1
	rec := s.do("GET", "/admin/pools", "root")
	body := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(body, "New pools are default") || strings.Contains(body, "New pools are not default") ||
		!strings.Contains(body, "cannot be read now") {
		t.Errorf("with the policy parameters unreadable: %d, the page must not state the setting", rec.Code)
	}
}

// TestAdminPoolSaveWithoutChangeKeepsTheAnchor: both outcomes of a save lead
// back to the card of the pool.
func TestAdminPoolSaveWithoutChangeKeepsTheAnchor(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "default", "on"), true)
	if loc := rec.Header().Get("Location"); loc != "/admin/pools#pool-pool-a" {
		t.Errorf("no change leads to %q, want /admin/pools#pool-pool-a", loc)
	}
	rec = s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "teamQuota", "5"), true)
	if loc := rec.Header().Get("Location"); loc != "/admin/pools#pool-pool-a" {
		t.Errorf("a save leads to %q, want /admin/pools#pool-pool-a", loc)
	}
}

// A pool whose SharingSafe condition is False gets an alert with the
// condition's message; a pool that is safe, or has no judgement yet, gets none.
func TestAdminPoolsPageAlertsOnUnsafeSharing(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	const msg = "the DeviceClass pool-a carries a device configuration (time-slicing or MPS, for instance)"
	s.kube.gpuPools[0].Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.PoolConditionSharingSafe, Status: metav1.ConditionFalse, Reason: v1alpha1.PoolReasonDriverConfig, Message: msg,
	}}
	s.kube.gpuPools[1].Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.PoolConditionSharingSafe, Status: metav1.ConditionTrue, Reason: v1alpha1.PoolReasonSharingSafe,
	}}
	body := s.do("GET", "/admin/pools", "root").Body.String()
	if !strings.Contains(body, msg) || !strings.Contains(body, "Sharing is not safe") {
		t.Errorf("no alert for the unsafe pool-a:\n%s", body)
	}
	if n := strings.Count(body, "Sharing is not safe"); n != 1 {
		t.Errorf("%d sharing alerts, want one (pool-b is safe)", n)
	}

	s.kube.gpuPools[0].Status.Conditions = nil
	if body := s.do("GET", "/admin/pools", "root").Body.String(); strings.Contains(body, "Sharing is not safe") {
		t.Error("an alert without a condition")
	}
}
