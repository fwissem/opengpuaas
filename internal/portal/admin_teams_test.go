package portal

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// teamObject is a GPUTeam as the API holds it: with a resourceVersion and a
// generation. mutate changes its spec.
func teamObject(name, team string, mutate ...func(*v1alpha1.GPUTeamSpec)) v1alpha1.GPUTeam {
	gt := v1alpha1.GPUTeam{
		ObjectMeta: metav1.ObjectMeta{Name: name, ResourceVersion: "3", Generation: 1, UID: "00000000-0000-4000-8000-0000000000bb"},
		Spec:       v1alpha1.GPUTeamSpec{Team: team, Enabled: true},
	}
	for _, m := range mutate {
		m(&gt.Spec)
	}
	return gt
}

// teamSave is the form of a team's pool as a browser sends it for team at
// resourceVersion rv (an off box is absent).
func teamSave(rv string, kv ...string) url.Values {
	v := poolSave(rv, kv...)
	if v.Get("poolDefault") == "" {
		v.Set("poolDefault", "true") // the pools of the fixture are default, as the form says
	}
	return v
}

func TestAdminTeamsListShowsEveryTeam(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	q := resource.MustParse("40Gi")
	s.kube.gpuTeams = []v1alpha1.GPUTeam{
		teamObject("team-a", "team-a", func(sp *v1alpha1.GPUTeamSpec) { sp.Pools = []v1alpha1.TeamPool{{Pool: "pool-a", Quota: &q}} }),
		teamObject("team-b", "team-b", func(sp *v1alpha1.GPUTeamSpec) { sp.Enabled = false }),
		teamObject("ghost", "ghost"),
	}
	rec := s.do("GET", routeAdminTeamsNamespaces, "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/teams: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	row := func(team string) string {
		t.Helper()
		r := regexp.MustCompile(`(?s)<tr id="team-` + regexp.QuoteMeta(team) + `">.*?</tr>`).FindString(body)
		if r == "" {
			t.Fatalf("no row for team %s", team)
		}
		return textOf(r)
	}
	// team-a holds 60Gi of pool-a (three 20Gi reservations) against 40Gi.
	if r := row("team-a"); !strings.Contains(r, "Over quota") || !strings.Contains(r, "60 GB of 40 GB") || !strings.Contains(r, "team-a") {
		t.Errorf("team-a: %s", r)
	}
	if r := row("team-b"); !strings.Contains(r, "Switched off") || strings.Contains(r, "Pool defaults") {
		t.Errorf("team-b: %s", r)
	}
	if r := row("team-c"); !strings.Contains(r, "Pool defaults (no own settings)") || strings.Contains(r, "Over quota") || strings.Contains(r, "GPUTeam object") {
		t.Errorf("team-c: %s", r)
	}
	if r := row("ghost"); !strings.Contains(r, "No namespace") {
		t.Errorf("ghost: %s", r)
	}
	for _, want := range []string{
		"Team team-a is over its quota", "Team team-b is switched off", `href="/admin/teams/team-a"`,
		"Pools for the team", "Quota used of limit",
	} {
		if !strings.Contains(textOf(body)+body, want) {
			t.Errorf("the teams page lacks %q", want)
		}
	}
	// A team without an object or an overrun gets no warning.
	if strings.Contains(body, "Team team-c is") {
		t.Error("an alert names team-c")
	}
	for _, bad := range []string{"Production quota", "Organisation"} {
		if strings.Contains(strings.Replace(body, orgsOff, "", 1), bad) {
			t.Errorf("the teams page shows %q", bad)
		}
	}
}

// orgsOff is the one sentence that says organisations are off: no
// organisation column or field.
const orgsOff = " Organisations are off (no organisation label key is set)."

func TestAdminTeamsOrganisationOnlyWithTheKey(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	// The one sentence that says organisations are off (the namespaces part of
	// the page, asserted in admin_namespaces_test.go) is no organisation
	// column or field.
	if body := s.do("GET", routeAdminTeamsNamespaces, "root").Body.String(); strings.Contains(strings.Replace(body, orgsOff, "", 1), "rganisation") {
		t.Error("the page mentions organisations with the key off")
	}
	if body := s.do("GET", "/admin/teams/team-a", "root").Body.String(); strings.Contains(body, "rganisation") {
		t.Error("the team page mentions organisations with the key off")
	}
	s.kube.params.Data[teams.ParamOrgLabel] = divisionKey
	labelNamespace(s, "team-a", divisionKey, "div-1")
	body := s.do("GET", routeAdminTeamsNamespaces, "root").Body.String()
	if !strings.Contains(body, "Organisation") || !strings.Contains(body, "div-1") {
		t.Errorf("the organisation is not shown with the key on: %s", mainContent(body))
	}
	if body := s.do("GET", "/admin/teams/team-a", "root").Body.String(); !strings.Contains(body, "Organisation") || !strings.Contains(body, "div-1") {
		t.Error("the team page does not show the organisation with the key on")
	}
}

func TestAdminTeamPageShowsTheFactsAndTheForms(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	labelNamespace(s, "team-c", teams.DefaultTeamKey, "team-a") // team-a has two namespaces
	rec := s.do("GET", "/admin/teams/team-a", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/teams/team-a: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"none: the pool defaults apply", "Trail of team team-a", "Switch every pool off", "Switch the pools back", "Use the pool defaults",
		"Switching off sets every listed pool to off. Switching back removes those settings. This replaces any grant on a non-default pool. Switching back does not restore overwritten grants.", "Blank / Pool quota per team (", "Whole card / Full memory. Whole GB / Maximum 1,048,576",
		"Active Lifetime reservations count toward the team quota. Blank / Pool Lifetime limit per team (",
		"A namespace limit cannot increase the team quota.",
		"Latest portal changes / Up to 20 / Stored on GPUTeam. See the portal and cluster audit logs for the full record.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the team page lacks %q", want)
		}
	}
	enabled := formTo(t, body, "/admin/teams/team-a/enabled")
	if enabled.Fields.Get("enabled") == "" || !enabled.Boxes["enabled"] || enabled.Fields.Get("resourceVersion") != "" {
		t.Errorf("the team form sends %v", enabled.Fields)
	}
	f := formTo(t, body, "/admin/teams/team-a/pools/pool-a")
	if f.Fields.Get("poolDefault") != "true" {
		t.Errorf("the form does not say which default the switch was drawn for: %v", f.Fields)
	}
	if !f.Boxes["access"] || f.Fields.Get("access") == "" || f.Fields.Get("csrf_token") == "" {
		t.Errorf("pool-a: a default pool is open for a team with no object: %v %v", f.Fields, f.Boxes)
	}
	// A cap field for each namespace of the team, and for no other.
	for _, ns := range []string{"team-a", "team-c"} {
		if !strings.Contains(f.HTML, `name="cap.`+ns+`"`) {
			t.Errorf("no cap field for %s", ns)
		}
	}
	if strings.Contains(f.HTML, `name="cap.team-b"`) || strings.Contains(f.HTML, `name="cap.other"`) {
		t.Error("a cap field for a namespace outside the team")
	}
	if !strings.Contains(f.HTML, `formaction="/admin/teams/team-a/pools/pool-a/reset"`) {
		t.Error("no reset button in the pool form")
	}
	for _, p := range []string{"/admin/teams/team-a/pools/pool-b", "/admin/teams/team-a/pools-off", "/admin/teams/team-a/pools-on"} {
		formTo(t, body, p)
	}
	if rec := s.do("GET", "/admin/teams/nobody", "root"); !isNotFoundPage(rec) {
		t.Errorf("a team that is no team: %d", rec.Code)
	}
}

func TestAdminTeamPageShowsAnObjectWithItsSettings(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	q, c := resource.MustParse("40Gi"), resource.MustParse("10Gi")
	s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-a", "team-a", func(sp *v1alpha1.GPUTeamSpec) {
		sp.Enabled = false
		sp.Pools = []v1alpha1.TeamPool{{Pool: "pool-a", Access: v1alpha1.PoolAccessOff, Quota: &q, NamespaceCaps: []v1alpha1.NamespaceCap{{Namespace: "team-a", Memory: c}}}}
	})}
	body := s.do("GET", "/admin/teams/team-a", "root").Body.String()
	f := formTo(t, body, "/admin/teams/team-a/pools/pool-a")
	if f.Fields.Get("access") != "" || f.Fields.Get("quota") != "40" || f.Fields.Get("cap.team-a") != "10" || f.Fields.Get("resourceVersion") != "3" {
		t.Errorf("the form of an object sends %v", f.Fields)
	}
	if formTo(t, body, "/admin/teams/team-a/enabled").Fields.Get("enabled") != "" {
		t.Error("the team switch is on for a team that is off")
	}
	if !strings.Contains(body, "This team is off. Pool settings apply again when you switch it on.") {
		t.Error("missing explanation for disabled team")
	}
	if !strings.Contains(body, "team-a</code>") {
		t.Error("the object's name is not shown")
	}
}

func TestAdminTeamFirstSaveCreatesTheGPUTeam(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave("", "access", "on", "quota", "40", "cap.team-a", "10"), true)
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/admin/teams/team-a") {
		t.Fatalf("first save: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if len(s.kube.writes) != 1 || s.kube.writes[0] != "create GPUTeam/team-a" {
		t.Fatalf("writes %v, want one create named after the team value", s.kube.writes)
	}
	got := s.kube.team("team-a")
	if got.Spec.Team != "team-a" || !got.Spec.Enabled || len(got.Spec.Pools) != 1 {
		t.Fatalf("created %+v", got.Spec)
	}
	p := got.Spec.Pools[0]
	if p.Pool != "pool-a" || p.Access != "" || p.Quota == nil || p.Quota.String() != "40Gi" || len(p.NamespaceCaps) != 1 ||
		p.NamespaceCaps[0].Namespace != "team-a" || p.NamespaceCaps[0].Memory.String() != "10Gi" {
		t.Errorf("pool entry %+v", p)
	}
	// The entry names the pool as the page does (decision 42).
	if trail := trailOf(got); len(trail) != 1 || trail[0].Generation != 1 || trail[0].By != "root" || !strings.HasPrefix(trail[0].What, "Pool SIM-A 80 GB for team team-a: ") {
		t.Errorf("trail %+v on an object at generation %d", trail, got.Generation)
	}
	if len(s.kube.recorded) != 1 || s.kube.recorded[0].InvolvedObject.Kind != "GPUTeam" || s.kube.recorded[0].Namespace != "default" ||
		s.kube.recorded[0].Reason != reasonAdminTeamSaved {
		t.Errorf("events %+v", s.kube.recorded)
	}
	// The second save updates the object the first one made.
	rec = s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave(got.ResourceVersion, "access", "on", "quota", "50"), true)
	if rec.Code != http.StatusSeeOther || len(s.kube.writes) != 2 || s.kube.writes[1] != "update GPUTeam/team-a" {
		t.Errorf("second save: %d, writes %v", rec.Code, s.kube.writes)
	}
	if got := s.kube.team("team-a"); got.Spec.Pools[0].Quota.String() != "50Gi" || len(trailOf(got)) != 2 || len(s.kube.gpuTeams) != 1 {
		t.Errorf("after the second save: %+v, %d objects", got.Spec, len(s.kube.gpuTeams))
	}
}

func TestAdminTeamNameOfACreatedGPUTeam(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, value, want string
	}{
		{"a valid name is the name", "squad-1", "squad-1"},
		{"an upper case value gets a dotted hashed name", "Squad_Alpha", "squad-alpha." + hashOf("Squad_Alpha")},
		{"a dotted lower case value gets one too", "a.b", "a.b." + hashOf("a.b")},
		{"two values that differ in case do not collide", "SQUAD-1", "squad-1." + hashOf("SQUAD-1")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			labelNamespace(s, "team-c", teams.DefaultTeamKey, tt.value)
			rec := s.adminPost(t, "/admin/teams/"+url.PathEscape(tt.value)+"/pools/pool-a", "root", teamSave("", "access", "on", "quota", "5"), true)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
			}
			if len(s.kube.writes) != 1 || s.kube.writes[0] != "create GPUTeam/"+tt.want {
				t.Fatalf("writes %v, want a create of %s", s.kube.writes, tt.want)
			}
			if got := s.kube.team(tt.value); got == nil || got.Name != tt.want {
				t.Errorf("found by spec.team: %+v", got)
			}
		})
	}
}

// hashOf is the first 8 hex characters of the SHA-256 of value, as the design
// names the objects of values that are not a valid name.
func hashOf(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:8]
}

func TestAdminTeamIsFoundBySpecTeamNeverByName(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("some.other.name", "team-a")}
	rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave("3", "access", "on", "quota", "5"), true)
	if rec.Code != http.StatusSeeOther || len(s.kube.writes) != 1 || s.kube.writes[0] != "update GPUTeam/some.other.name" {
		t.Errorf("save: %d, writes %v, want an update of the object that names the team", rec.Code, s.kube.writes)
	}
	// An object named like a team but of another team is not that team's.
	s = newWriteServer(t)
	s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-a", "team-b")}
	rec = s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave("", "access", "on", "quota", "5"), true)
	if body := rec.Body.String(); rec.Code != http.StatusConflict || !strings.Contains(body, "another team") ||
		!strings.Contains(body, "cluster administrator must rename or remove") || strings.Contains(body, "reload the page") {
		t.Errorf("the name of the object clashes with another team's: %d %s, want 409 saying so", rec.Code, mainContent(body))
	}
}

func TestAdminTeamSaveRefusesBadValues(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, field, value string
		want               int
	}{
		{"negative quota", "quota", "-1", 422},
		{"garbage quota", "quota", "many", 422},
		{"fractional gigabytes", "quota", "2.5", 422},
		{"above one pebibyte", "quota", "1048577", 422},
		{"a negative cap", "cap.team-a", "-5", 422},
		{"a fractional cap", "cap.team-a", "0.5", 422},
		{"a cap above one pebibyte", "cap.team-a", "2000000", 422},
		{"a cap for a namespace outside the team", "cap.team-b", "5", 422},
		{"a cap for a namespace of nobody", "cap.nowhere", "5", 422},
		{"a cap for a name that is no namespace", "cap.A_B", "5", 422},
		{"a cap for a namespace without a team", "cap.other", "5", 422},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave("", "access", "on", tt.field, tt.value), true)
			if rec.Code != tt.want {
				t.Errorf("%s=%q: %d, want %d", tt.field, tt.value, rec.Code, tt.want)
			}
			if len(s.kube.writes) != 0 {
				t.Errorf("written: %v", s.kube.writes)
			}
		})
	}
}

func TestAdminTeamPoolMustBeListed(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	for _, p := range []string{"/admin/teams/team-a/pools/not-listed", "/admin/teams/team-a/pools/not-listed/reset", "/admin/teams/nobody/pools/pool-a",
		"/admin/teams/nobody/enabled", "/admin/teams/nobody/pools-off", "/admin/teams/nobody/pools-on"} {
		if rec := s.adminPost(t, p, "root", teamSave("", "access", "on", "quota", "5", "enabled", "on"), true); rec.Code != http.StatusNotFound {
			t.Errorf("POST %s: %d, want 404", p, rec.Code)
		}
	}
	if len(s.kube.writes) != 0 {
		t.Errorf("written: %v", s.kube.writes)
	}
}

func TestAdminTeamSaveRefusesAStaleResourceVersion(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-a", "team-a")}
	rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave("2", "access", "on", "quota", "5"), true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Changed since you looked") {
		t.Errorf("a stale resourceVersion: %d %s", rec.Code, rec.Body.String())
	}
	// The form of a team with no object, after an object was made meanwhile.
	if rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave("", "access", "on", "quota", "5"), true); rec.Code != http.StatusConflict {
		t.Errorf("an object appeared since the form: %d, want 409", rec.Code)
	}
	// An object that disappeared since the form.
	if rec := s.adminPost(t, "/admin/teams/team-b/pools/pool-a", "root", teamSave("3", "access", "on", "quota", "5"), true); rec.Code != http.StatusConflict {
		t.Errorf("an object vanished since the form: %d, want 409", rec.Code)
	}
	// The API's own conflict.
	s.kube.updateErr = apierrors.NewConflict(gpuTeamResource, "team-a", fmt.Errorf("the object has been modified"))
	if rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave("3", "access", "on", "quota", "5"), true); rec.Code != http.StatusConflict {
		t.Errorf("a conflict of the API: %d, want 409", rec.Code)
	}
	if len(s.kube.writes) != 0 {
		t.Errorf("written: %v", s.kube.writes)
	}
}

func TestAdminTeamWithSeveralObjectsIsNotWritten(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-a", "team-a"), teamObject("dup.1234", "team-a")}
	rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave("3", "access", "on", "quota", "5"), true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "More than one GPUTeam") || !strings.Contains(rec.Body.String(), "Multiple GPUTeam objects name this team. The portal leaves them unchanged. Remove duplicates with oc.") {
		t.Errorf("two objects for one team: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.kube.writes) != 0 {
		t.Errorf("written: %v", s.kube.writes)
	}
	if body := s.do("GET", "/admin/teams/team-a", "root").Body.String(); !strings.Contains(body, "More than one GPUTeam") {
		t.Error("the team page does not warn about the duplicate")
	}
}

func TestAdminTeamResetEmptiesTheEntryAndKeepsTheObject(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	q := resource.MustParse("40Gi")
	other := resource.MustParse("7Gi")
	s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-a", "team-a", func(sp *v1alpha1.GPUTeamSpec) {
		sp.Pools = []v1alpha1.TeamPool{{Pool: "pool-a", Access: v1alpha1.PoolAccessOff, Quota: &q}, {Pool: "pool-b", Quota: &other}}
	})}
	rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a/reset", "root", teamSave("3"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("reset: %d %s", rec.Code, rec.Body.String())
	}
	got := s.kube.team("team-a")
	if got == nil || len(got.Spec.Pools) != 1 || got.Spec.Pools[0].Pool != "pool-b" || !got.Spec.Enabled {
		t.Fatalf("after the reset: %+v", got)
	}
	if len(s.kube.writes) != 1 || s.kube.writes[0] != "update GPUTeam/team-a" || len(trailOf(got)) != 1 {
		t.Errorf("writes %v, trail %+v", s.kube.writes, trailOf(got))
	}
	// A reset of an entry that is not there, or of a team with no object, writes and creates nothing.
	if rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a/reset", "root", teamSave(got.ResourceVersion), true); rec.Code != http.StatusSeeOther {
		t.Errorf("a reset of nothing: %d", rec.Code)
	}
	if rec := s.adminPost(t, "/admin/teams/team-c/pools/pool-a/reset", "root", teamSave(""), true); rec.Code != http.StatusSeeOther {
		t.Errorf("a reset for a team with no object: %d", rec.Code)
	}
	if len(s.kube.writes) != 1 {
		t.Errorf("writes %v: a reset of nothing must write nothing and create no object", s.kube.writes)
	}
}

func TestAdminTeamCapsAreSavedAndRemoved(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	labelNamespace(s, "team-c", teams.DefaultTeamKey, "team-a")
	rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave("", "access", "on", "cap.team-a", "5", "cap.team-c", "7"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	got := s.kube.team("team-a")
	if len(got.Spec.Pools[0].NamespaceCaps) != 2 {
		t.Fatalf("caps %+v", got.Spec.Pools[0].NamespaceCaps)
	}
	// An empty field removes that cap; the other stays.
	rec = s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave(got.ResourceVersion, "access", "on", "cap.team-a", "", "cap.team-c", "7"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("second save: %d", rec.Code)
	}
	caps := s.kube.team("team-a").Spec.Pools[0].NamespaceCaps
	if len(caps) != 1 || caps[0].Namespace != "team-c" {
		t.Errorf("caps after removing one: %+v", caps)
	}
}

// TestAdminTeamLifetimeLimitOverride: the team's lifetime limit in a pool is
// written, shown, and removed by an empty field (it follows the pool again).
func TestAdminTeamLifetimeLimitOverride(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	q := resource.MustParse("40Gi")
	s.kube.gpuPools[0].Spec.LifetimeLimit = &q
	body := s.do("GET", "/admin/teams/team-a", "root").Body.String()
	f := formTo(t, body, "/admin/teams/team-a/pools/pool-a")
	if !strings.Contains(f.HTML, `name="lifetimeLimit"`) || f.Fields.Get("lifetimeLimit") != "" {
		t.Fatalf("the pool form has no empty lifetime limit field: %s", f.HTML)
	}
	rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave("", "access", "on", "lifetimeLimit", "60"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	got := s.kube.team("team-a")
	if l := got.Spec.Pools[0].LifetimeLimit; l == nil || l.String() != "60Gi" || !strings.Contains(trailOf(got)[0].What, "lifetime limit 60 GB") {
		t.Fatalf("entry %+v trail %+v", got.Spec.Pools[0], trailOf(got))
	}
	body = s.do("GET", "/admin/teams/team-a", "root").Body.String()
	if formTo(t, body, "/admin/teams/team-a/pools/pool-a").Fields.Get("lifetimeLimit") != "60" {
		t.Error("the saved override is not shown")
	}
	for _, v := range []string{"-1", "lots", "1.5", "60Gi"} {
		if rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave(got.ResourceVersion, "access", "on", "lifetimeLimit", v), true); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("lifetimeLimit=%q: %d, want 422", v, rec.Code)
		}
	}
	// Empty follows the pool: the entry that says nothing else goes.
	rec = s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave(got.ResourceVersion, "access", "on", "lifetimeLimit", ""), true)
	if rec.Code != http.StatusSeeOther || len(s.kube.team("team-a").Spec.Pools) != 0 {
		t.Errorf("an empty override: %d, pools %+v", rec.Code, s.kube.team("team-a").Spec.Pools)
	}
}

func TestAdminTeamAccessSwitchIsTheTriStateOfThePool(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		poolDefault bool
		before      v1alpha1.PoolAccess
		checked     bool
		want        v1alpha1.PoolAccess
	}{
		{"default pool, box off: switched off for the team", true, "", false, v1alpha1.PoolAccessOff},
		{"default pool, box on: follows the pool", true, v1alpha1.PoolAccessOff, true, ""},
		{"not default, box on: granted", false, "", true, v1alpha1.PoolAccessOn},
		{"not default, box off: follows the pool", false, v1alpha1.PoolAccessOn, false, ""},
		{"not default, switched off stays off", false, v1alpha1.PoolAccessOff, false, v1alpha1.PoolAccessOff},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			q := resource.MustParse("9Gi") // keeps the entry when its access is empty
			setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { sp.Default = new(tt.poolDefault) })
			s.kube.gpuPools[0].Spec.Default = new(tt.poolDefault)
			s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-a", "team-a", func(sp *v1alpha1.GPUTeamSpec) {
				sp.Pools = []v1alpha1.TeamPool{{Pool: "pool-a", Access: tt.before, Quota: &q}}
			})}
			form := teamSave("3", "quota", "9", "poolDefault", fmt.Sprint(tt.poolDefault))
			if tt.checked {
				form.Set("access", "on")
			}
			rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", form, true)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
			}
			if got := s.kube.team("team-a").Spec.Pools[0].Access; got != tt.want {
				t.Errorf("access %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAdminTeamEnabledSwitch(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	// Off for a team with no object creates it, switched off.
	rec := s.adminPost(t, "/admin/teams/team-a/enabled", "root", teamSave(""), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("switch off: %d %s", rec.Code, rec.Body.String())
	}
	got := s.kube.team("team-a")
	if got == nil || got.Spec.Enabled || len(s.kube.writes) != 1 || !strings.Contains(trailOf(got)[0].What, "off") {
		t.Fatalf("after the switch: %+v, writes %v", got, s.kube.writes)
	}
	rec = s.adminPost(t, "/admin/teams/team-a/enabled", "root", teamSave(got.ResourceVersion, "enabled", "on"), true)
	if rec.Code != http.StatusSeeOther || !s.kube.team("team-a").Spec.Enabled || len(trailOf(s.kube.team("team-a"))) != 2 {
		t.Errorf("switch on: %d, %+v", rec.Code, s.kube.team("team-a"))
	}
	// On for a team with no object is what it already is: no object is created.
	if rec := s.adminPost(t, "/admin/teams/team-c/enabled", "root", teamSave("", "enabled", "on"), true); rec.Code != http.StatusSeeOther || s.kube.team("team-c") != nil {
		t.Errorf("switching on a team with no object: %d, object %v", rec.Code, s.kube.team("team-c"))
	}
}

func TestAdminTeamPoolsOffAndBack(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	q := resource.MustParse("40Gi")
	granted := v1alpha1.PoolAccessOn
	s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-a", "team-a", func(sp *v1alpha1.GPUTeamSpec) {
		sp.Pools = []v1alpha1.TeamPool{{Pool: "pool-a", Quota: &q}, {Pool: "pool-b", Access: granted}}
	})}
	rec := s.adminPost(t, "/admin/teams/team-a/pools-off", "root", teamSave("3"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("pools off: %d %s", rec.Code, rec.Body.String())
	}
	got := s.kube.team("team-a")
	if len(got.Spec.Pools) != 2 || got.Spec.Pools[0].Access != v1alpha1.PoolAccessOff || got.Spec.Pools[1].Access != v1alpha1.PoolAccessOff ||
		got.Spec.Pools[0].Quota == nil || !got.Spec.Enabled {
		t.Fatalf("after pools-off: %+v", got.Spec)
	}
	rec = s.adminPost(t, "/admin/teams/team-a/pools-on", "root", teamSave(got.ResourceVersion), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("pools on: %d", rec.Code)
	}
	back := s.kube.team("team-a")
	// The Off values go; the quota stays; an entry left empty goes.
	if len(back.Spec.Pools) != 1 || back.Spec.Pools[0].Pool != "pool-a" || back.Spec.Pools[0].Access != "" || back.Spec.Pools[0].Quota == nil {
		t.Errorf("after pools-on: %+v", back.Spec.Pools)
	}
	if len(trailOf(back)) != 2 {
		t.Errorf("trail %+v", trailOf(back))
	}
	// A team with no object has nothing to switch back.
	before := len(s.kube.writes)
	if rec := s.adminPost(t, "/admin/teams/team-c/pools-on", "root", teamSave(""), true); rec.Code != http.StatusSeeOther || len(s.kube.writes) != before {
		t.Errorf("pools-on for a team with no object: %d, writes %v", rec.Code, s.kube.writes)
	}
}

func TestAdminTeamEachWriteAppendsOneTrailEntryAndKeepsTwenty(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	rv := ""
	for i := range 25 {
		rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave(rv, "access", "on", "quota", fmt.Sprint(10+i)), true)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("save %d: %d %s", i, rec.Code, rec.Body.String())
		}
		got := s.kube.team("team-a")
		rv = got.ResourceVersion
		if want := min(i+1, trailKeep); len(trailOf(got)) != want {
			t.Fatalf("after save %d: %d entries, want %d", i, len(trailOf(got)), want)
		}
	}
	got := s.kube.team("team-a")
	entries := trailOf(got)
	if entries[len(entries)-1].Generation != got.Generation {
		t.Errorf("the last entry is at generation %d of an object at %d", entries[len(entries)-1].Generation, got.Generation)
	}
	if !strings.Contains(s.do("GET", "/admin/teams/team-a", "root").Body.String(), "Pool SIM-A 80 GB for team team-a") {
		t.Error("the team page shows no trail")
	}
}

func TestAdminTeamShowsAnEditMadeWithOc(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave("", "access", "on", "quota", "40"), true)
	if strings.Contains(s.do("GET", "/admin/teams/team-a", "root").Body.String(), "Settings changed after the last portal edit") {
		t.Fatal("a team the portal wrote last is shown as changed outside it")
	}
	s.kube.mu.Lock()
	s.kube.gpuTeams[0].Generation++
	s.kube.mu.Unlock()
	want := timesMarked("Settings changed after the last portal edit (" + s.clk.Now().UTC().Format(timeFormat) + "). Current settings are shown.")
	if body := s.do("GET", "/admin/teams/team-a", "root").Body.String(); !strings.Contains(body, want) {
		t.Errorf("the team page lacks %q", want)
	}
}

func TestAdminTeamWriteWithoutChangeWritesNothing(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave("", "access", "on"), true)
	if rec.Code != http.StatusSeeOther || len(s.kube.writes) != 0 || len(s.kube.recorded) != 0 {
		t.Errorf("a save of the defaults: %d, writes %v, events %d", rec.Code, s.kube.writes, len(s.kube.recorded))
	}
}

func TestAdminTeamAuditsEveryWrite(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.adminPost(t, "/admin/teams/team-a/enabled", "root", teamSave(""), true)
	lines := auditLines(t, s)
	if len(lines) != 1 || lines[0]["admin"] != "root" || lines[0]["resource"] != "gputeams" || lines[0]["verb"] != "create" || lines[0]["object"] != "team-a" {
		t.Errorf("audit lines %+v", lines)
	}
	if e := s.kube.recorded; len(e) != 1 || e[0].Type != corev1.EventTypeNormal || e[0].Source.Component != eventComponent {
		t.Errorf("events %+v", e)
	}
}

func TestAdminTeamsPagesAreNotFoundForUsers(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	for _, user := range []string{"alice", "mallory"} {
		for _, p := range []string{"/admin/teams", "/admin/teams/team-a", "/admin/pools", "/admin/settings"} {
			for _, method := range []string{"GET", "HEAD", "PUT", "DELETE", "POST"} {
				if rec := s.do(method, p, user); rec.Code != http.StatusNotFound {
					t.Errorf("%s %s as %s: %d, want 404", method, p, user, rec.Code)
				}
			}
		}
	}
	for _, p := range []string{"/inventory", "/namespaces", "/assign?namespace=team-b", "/help"} {
		body := s.do("GET", p, "alice").Body.String()
		if strings.Contains(body, `/admin`) || strings.Contains(body, ">Admin<") {
			t.Errorf("alice's page %s has an Admin link", p)
		}
	}
	// The administrator's pages do.
	if body := s.do("GET", "/inventory", "root").Body.String(); !strings.Contains(body, `href="/admin"`) {
		t.Error("the administrator has no Admin link")
	}
}

func TestAdminNavListsItsEntries(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	body := s.do("GET", routeAdminTeamsNamespaces, "root").Body.String()
	nav := regexp.MustCompile(`(?s)<section class="pf-v6-c-nav__section" aria-labelledby="nav-admin">.*?</section>`).FindString(body)
	var got []string
	for _, m := range regexp.MustCompile(`class="pf-v6-c-nav__link[^"]*"><span class="nav-icon [^"]*" aria-hidden="true"></span><span class="nav-label">([A-Za-z ()]+?)</span> ?(?:<span class="pf-v6-c-badge[^"]*">.*?</span></span>)?</a>`).FindAllStringSubmatch(nav, -1) {
		got = append(got, m[1])
	}
	want := []string{"Home", "Reservations", "Teams and namespaces", "Pools and cards", "Observe", "Usage and billing", "Settings"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("admin tabs %v, want %v", got, want)
	}
	if !strings.Contains(nav, currentEntry("/admin/teams-namespaces", "teams", "Teams and namespaces")) {
		t.Errorf("Teams is not the current entry: %s", nav)
	}
}

// TestAdminTeamAccessRefusesAPoolWhoseDefaultFlipped: the access switch means
// "not switched off" on a default pool and "granted" on another, so a pool
// that was made default or not after the form was drawn must not turn the
// same box into the opposite write: the save is refused with 409.
func TestAdminTeamAccessRefusesAPoolWhoseDefaultFlipped(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	body := s.do("GET", "/admin/teams/team-a", "root").Body.String()
	f := formTo(t, body, "/admin/teams/team-a/pools/pool-a")
	// An administrator unmarks the pool as default between the render and the save.
	s.kube.mu.Lock()
	s.kube.gpuPools[0].Spec.Default = new(false)
	s.kube.mu.Unlock()
	setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { sp.Default = new(false) })
	form := f.Fields
	form.Set("access", "on")
	form.Set("quota", "5")
	rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", form, true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Changed since you looked") {
		t.Errorf("a save for a pool whose default flipped: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.kube.writes) != 0 {
		t.Errorf("written: %v", s.kube.writes)
	}
	// A form without the field is as stale.
	form.Del("poolDefault")
	if rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", form, true); rec.Code != http.StatusConflict {
		t.Errorf("a form without poolDefault: %d, want 409", rec.Code)
	}
	// A page drawn after the flip says false, and saves (confirmed: the
	// quota goes below what the team holds).
	form.Set("poolDefault", "false")
	form.Set(fieldConfirm, confirmYes)
	if rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", form, true); rec.Code != http.StatusSeeOther {
		t.Errorf("a save for the default the form was drawn for: %d %s", rec.Code, rec.Body.String())
	}
	if got := s.kube.team("team-a").Spec.Pools[0].Access; got != v1alpha1.PoolAccessOn {
		t.Errorf("access %q, want On: granted on a pool that is not default", got)
	}
}

// TestAdminTeamsListIsBounded: with more teams than the page shows, only the
// first rows are built and the alerts stay few, however many teams are off.
func TestAdminTeamsListIsBounded(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	for i := range settingsRowCap + 1 {
		name := fmt.Sprintf("off-%04d", i)
		s.kube.gpuTeams = append(s.kube.gpuTeams, teamObject(name, name, func(sp *v1alpha1.GPUTeamSpec) { sp.Enabled = false }))
	}
	body := s.do("GET", routeAdminTeamsNamespaces, "root").Body.String()
	if n := strings.Count(body, `<tr id="team-`); n != settingsRowCap {
		t.Errorf("%d rows, want the first %d", n, settingsRowCap)
	}
	if !strings.Contains(body, fmt.Sprintf("Showing the first %d of %d", settingsRowCap, settingsRowCap+1+3)) {
		t.Errorf("the page does not say it is capped")
	}
	if n := strings.Count(body, `alert alert-warning`); n > maxTeamAlerts+1 || !strings.Contains(body, "more teams") {
		t.Errorf("%d warnings, want at most %d and a line for the rest", n, maxTeamAlerts+1)
	}
}

// TestAdminWritesReportEveryFailureOfTheWritePath: the one write path answers
// 404 for an object deleted between the read and the write, 502 with one log
// line and none of the error's text for any other failure, 409 that says an
// object appeared (not that it changed) for AlreadyExists, and 422 for a team
// value that no valid object name can be made of.
func TestAdminWritesReportEveryFailureOfTheWritePath(t *testing.T) {
	t.Parallel()
	save := func(s testServer, team string) *httptest.ResponseRecorder {
		return s.adminPost(t, "/admin/teams/"+team+"/pools/pool-a", "root", teamSave("", "access", "on", "quota", "5"), true)
	}
	t.Run("deleted between the read and the write", func(t *testing.T) {
		t.Parallel()
		s := newWriteServer(t)
		s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-a", "team-a")}
		s.kube.updateErr = apierrors.NewNotFound(gpuTeamResource, "team-a")
		if rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", teamSave("3", "access", "on", "quota", "5"), true); !isNotFoundPage(rec) {
			t.Errorf("an object deleted meanwhile: %d, want the 404 page", rec.Code)
		}
	})
	t.Run("another failure", func(t *testing.T) {
		t.Parallel()
		s := newWriteServer(t)
		s.kube.updateErr = errors.New("etcd member 10.1.2.3 lost quorum")
		rec := save(s, "team-a")
		if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "10.1.2.3") {
			t.Errorf("a failed write: %d, want 502 without the error's text: %s", rec.Code, mainContent(rec.Body.String()))
		}
		if n := strings.Count(s.logs.String(), `"msg":"admin write not confirmed: it may have been made"`); n != 1 {
			t.Errorf("%d log lines for the failure, want 1", n)
		}
	})
	// The portal's own ServiceAccount refused by the cluster is the portal's
	// failure, not the administrator's: 502, the detail (which names the
	// ServiceAccount and its RBAC) only in the log.
	saRefusal := apierrors.NewForbidden(gpuTeamResource, "team-a",
		errors.New(`User "system:serviceaccount:opengpuaas:opengpuaas-portal" cannot update resource`))
	t.Run("the ServiceAccount refused, team", func(t *testing.T) {
		t.Parallel()
		s := newWriteServer(t)
		s.kube.updateErr = saRefusal
		rec := save(s, "team-a")
		if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "serviceaccount") {
			t.Errorf("a Forbidden of the portal's write: %d, want 502 without the API's text: %s", rec.Code, mainContent(rec.Body.String()))
		}
	})
	t.Run("the ServiceAccount refused, pool", func(t *testing.T) {
		t.Parallel()
		s := newWriteServer(t)
		s.kube.updateErr = saRefusal
		rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "displayName", "Big", "enabled", "on"), true)
		if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "serviceaccount") {
			t.Errorf("a Forbidden of the portal's write: %d, want 502 without the API's text: %s", rec.Code, mainContent(rec.Body.String()))
		}
	})
	t.Run("an object appeared", func(t *testing.T) {
		t.Parallel()
		s := newWriteServer(t)
		s.kube.updateErr = apierrors.NewAlreadyExists(gpuTeamResource, "team-a")
		rec := save(s, "team-a")
		body := rec.Body.String()
		if rec.Code != http.StatusConflict || strings.Contains(body, "Changed since you looked") || !strings.Contains(body, "appeared") {
			t.Errorf("AlreadyExists: %d %s", rec.Code, mainContent(body))
		}
	})
	t.Run("a team value without a valid name", func(t *testing.T) {
		t.Parallel()
		s := newWriteServer(t)
		labelNamespace(s, "team-c", teams.DefaultTeamKey, "a..b")
		if rec := save(s, "a..b"); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("team a..b: %d, want 422", rec.Code)
		}
		if len(s.kube.writes) != 0 {
			t.Errorf("written: %v", s.kube.writes)
		}
	})
}

// TestAdminQuotaNotInWholeGBIsShownExactlyAndKept: a quota set with oc in
// units the page does not write (1536Mi) is shown as it is in the form. Saved
// back unchanged it is kept, so a save of something else (the display name,
// the access) goes through; a changed value that is not whole GB is refused.
func TestAdminQuotaNotInWholeGBIsShownExactlyAndKept(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	q := resource.MustParse("1536Mi")
	cp := resource.MustParse("512Mi")
	s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-a", "team-a", func(sp *v1alpha1.GPUTeamSpec) {
		sp.Pools = []v1alpha1.TeamPool{{Pool: "pool-a", Quota: &q, NamespaceCaps: []v1alpha1.NamespaceCap{{Namespace: "team-a", Memory: cp}}}}
	})}
	s.kube.gpuPools[0].Spec.TeamQuota = &q
	f := formTo(t, s.do("GET", "/admin/teams/team-a", "root").Body.String(), "/admin/teams/team-a/pools/pool-a")
	if f.Fields.Get("quota") != "1536Mi" || f.Fields.Get("cap.team-a") != "512Mi" {
		t.Fatalf("the fields show %q and %q, want 1536Mi and 512Mi", f.Fields.Get("quota"), f.Fields.Get("cap.team-a"))
	}
	// Unchanged: nothing is written, nothing is refused.
	if rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", f.Fields, true); rec.Code != http.StatusSeeOther || len(s.kube.writes) != 0 {
		t.Errorf("saving the shown values back: %d, writes %v", rec.Code, s.kube.writes)
	}
	// Only the access changes: the quota and the cap stay.
	off := url.Values{}
	for k, v := range f.Fields {
		off[k] = v
	}
	off.Del("access")
	off.Set(fieldConfirm, confirmYes) // switching off is confirmed (the rule of 5 Dec 2026)
	if rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", off, true); rec.Code != http.StatusSeeOther {
		t.Fatalf("switching the pool off with the quota untouched: %d %s", rec.Code, mainContent(rec.Body.String()))
	}
	got := s.kube.team("team-a").Spec.Pools[0]
	if got.Access != v1alpha1.PoolAccessOff || got.Quota == nil || got.Quota.Cmp(q) != 0 || got.NamespaceCaps[0].Memory.Cmp(cp) != 0 {
		t.Errorf("after the switch: %+v, want the quota and the cap kept", got)
	}
	// A changed value that is not whole GB is refused.
	bad := url.Values{}
	for k, v := range f.Fields {
		bad[k] = v
	}
	bad.Set("resourceVersion", s.kube.team("team-a").ResourceVersion)
	bad.Set("quota", "1600Mi")
	if rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", bad, true); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("a changed quota of 1600Mi: %d, want 422", rec.Code)
	}
	// The pool page: a save of the display name alone keeps the quota set with oc.
	pf := formTo(t, s.do("GET", "/admin/pools", "root").Body.String(), "/admin/pools/pool-a")
	if pf.Fields.Get("teamQuota") != "1536Mi" {
		t.Fatalf("the pool quota field shows %q, want 1536Mi", pf.Fields.Get("teamQuota"))
	}
	pf.Fields.Set("displayName", "Renamed")
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", pf.Fields, true); rec.Code != http.StatusSeeOther {
		t.Fatalf("a save of the display name alone: %d %s", rec.Code, mainContent(rec.Body.String()))
	}
	if sp := s.kube.pool("pool-a").Spec; sp.DisplayName != "Renamed" || sp.TeamQuota == nil || sp.TeamQuota.Cmp(q) != 0 {
		t.Errorf("pool spec after the rename: %+v, want the quota kept", sp)
	}
	pf.Fields.Set("resourceVersion", s.kube.pool("pool-a").ResourceVersion)
	pf.Fields.Set("teamQuota", "1600Mi")
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", pf.Fields, true); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("a changed pool quota of 1600Mi: %d, want 422", rec.Code)
	}
}

// TestAdminTeamPoolSaveThatChangesNothingVisibleWritesNothing: an entry oc
// left with no access, quota or caps, and an On on a default pool (shown as
// checked, as an entry that follows the default would be), are saved as they
// are shown without a write, a trail entry or an event.
func TestAdminTeamPoolSaveThatChangesNothingVisibleWritesNothing(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		pool v1alpha1.TeamPool
	}{
		{"an empty entry", v1alpha1.TeamPool{Pool: "pool-a"}},
		{"On on a default pool", v1alpha1.TeamPool{Pool: "pool-a", Access: v1alpha1.PoolAccessOn}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-a", "team-a", func(sp *v1alpha1.GPUTeamSpec) {
				sp.Pools = []v1alpha1.TeamPool{tt.pool}
			})}
			f := formTo(t, s.do("GET", "/admin/teams/team-a", "root").Body.String(), "/admin/teams/team-a/pools/pool-a")
			rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", f.Fields, true)
			if rec.Code != http.StatusSeeOther || len(s.kube.writes) != 0 || len(s.kube.recorded) != 0 {
				t.Errorf("a save of what is shown: %d, writes %v, events %d", rec.Code, s.kube.writes, len(s.kube.recorded))
			}
		})
	}
}

// TestAdminTeamSaveWithCapsInAnotherOrderWritesNothing: oc may leave a
// pool's caps in any order; a save of the values the page shows compares them
// canonically and writes nothing.
func TestAdminTeamSaveWithCapsInAnotherOrderWritesNothing(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	labelNamespace(s, "team-c", teams.DefaultTeamKey, "team-a")
	five, seven := resource.MustParse("5Gi"), resource.MustParse("7Gi")
	s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-a", "team-a", func(sp *v1alpha1.GPUTeamSpec) {
		sp.Pools = []v1alpha1.TeamPool{{Pool: "pool-a", NamespaceCaps: []v1alpha1.NamespaceCap{
			{Namespace: "team-c", Memory: seven}, {Namespace: "team-a", Memory: five}}}}
	})}
	f := formTo(t, s.do("GET", "/admin/teams/team-a", "root").Body.String(), "/admin/teams/team-a/pools/pool-a")
	rec := s.adminPost(t, "/admin/teams/team-a/pools/pool-a", "root", f.Fields, true)
	if rec.Code != http.StatusSeeOther || len(s.kube.writes) != 0 {
		t.Errorf("a save of what the page shows: %d, writes %v", rec.Code, s.kube.writes)
	}
}

// TestAdminTeamPoolFormKeepsTheOverridesBehindOneSwitch: the lifetime limit
// override and the per-namespace caps sit in one native details of a pool's
// form; the access switch, the quota override and the buttons stay in sight.
// The details is closed while the team has neither and open when it has one,
// or when the form was opened from Approvals.
func TestAdminTeamPoolFormKeepsTheOverridesBehindOneSwitch(t *testing.T) {
	t.Parallel()
	limit, capQ := resource.MustParse("60Gi"), resource.MustParse("10Gi")
	for _, tc := range []struct {
		name  string
		pool  v1alpha1.TeamPool
		query string
		open  bool
	}{
		{name: "no override", pool: v1alpha1.TeamPool{Pool: "pool-a"}},
		{name: "a lifetime override", pool: v1alpha1.TeamPool{Pool: "pool-a", LifetimeLimit: &limit}, open: true},
		{name: "a cap", pool: v1alpha1.TeamPool{Pool: "pool-a", NamespaceCaps: []v1alpha1.NamespaceCap{{Namespace: "team-a", Memory: capQ}}}, open: true},
		{name: "opened from approvals", pool: v1alpha1.TeamPool{Pool: "pool-a"}, query: "?pool=pool-a&lifetime=40&back=approvals", open: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-a", "team-a", func(sp *v1alpha1.GPUTeamSpec) {
				sp.Pools = []v1alpha1.TeamPool{tc.pool}
			})}
			body := s.do("GET", "/admin/teams/team-a"+tc.query, "root").Body.String()
			f := formTo(t, body, "/admin/teams/team-a/pools/pool-a")
			blocks := advancedBlocks(f.HTML)
			if len(blocks) != 1 {
				t.Fatalf("the pool form holds %d advanced blocks, want 1:\n%s", len(blocks), f.HTML)
			}
			adv := blocks[0]
			if !strings.Contains(adv, "<summary>Advanced settings</summary>") {
				t.Errorf("the block has no Advanced settings summary: %.200s", adv)
			}
			for _, in := range []string{`name="lifetimeLimit"`, `name="cap.team-a"`} {
				if !strings.Contains(adv, in) {
					t.Errorf("the advanced block lacks %s", in)
				}
			}
			outside := strings.Replace(f.HTML, adv, "", 1)
			for _, in := range []string{`name="access"`, `name="quota"`, `name="csrf_token"`, `formaction="/admin/teams/team-a/pools/pool-a/reset"`} {
				if !strings.Contains(outside, in) {
					t.Errorf("%s is hidden in the advanced block", in)
				}
			}
			if got := advancedOpen(adv); got != tc.open {
				t.Errorf("open = %v, want %v", got, tc.open)
			}
		})
	}
}
