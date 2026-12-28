package portal

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

const (
	squadKey    = "example.com/squad"
	divisionKey = "example.com/division"
)

// labelNamespace sets labels on the namespace of the fake API, making it.
// It holds the fake's lock, as put and List do.
func labelNamespace(s testServer, name string, kv ...string) {
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	ns := s.kube.namespaces[name]
	if ns == nil {
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
		s.kube.namespaces[name] = ns
	}
	if ns.Labels == nil {
		ns.Labels = map[string]string{}
	}
	for i := 0; i+1 < len(kv); i += 2 {
		ns.Labels[kv[i]] = kv[i+1]
	}
}

// admittedIn puts a reserved assignment admitted in team.
func admittedIn(s testServer, ns, name, team string) {
	ga := reservedAssignment(ns, name, s.clk.Now().Add(-time.Hour), s.clk.Now().Add(23*time.Hour))
	ga.Status.Team = team
	s.kube.put(ga)
}

// previewFixture is the fake cluster of the preview tests. Under the default
// key: team-a, team-b, team-c are teams of their own, other and plain-ns have
// none. Under the candidate key squad (and division):
//   - team-a is in team alpha (moves),
//   - team-c has no squad (loses its team),
//   - other is in newteam (gains a team),
//   - team-b is still team-b, in organisation acme (organisation changes).
func previewFixture(t *testing.T) testServer {
	t.Helper()
	s := newAdminServer(t)
	labelNamespace(s, "team-a", squadKey, "alpha")
	labelNamespace(s, "other", squadKey, "newteam")
	labelNamespace(s, "team-b", squadKey, "team-b", divisionKey, "acme")
	admittedIn(s, "team-a", "res-a", "team-a")
	admittedIn(s, "team-b", "res-b", "team-b")
	admittedIn(s, "team-c", "res-c", "team-c")
	s.kube.gpuTeams = []v1alpha1.GPUTeam{
		{ObjectMeta: metav1.ObjectMeta{Name: "t-b"}, Spec: v1alpha1.GPUTeamSpec{Team: "team-b", Enabled: true}},
		{ObjectMeta: metav1.ObjectMeta{Name: "t-c"}, Spec: v1alpha1.GPUTeamSpec{Team: "team-c", Enabled: true}},
	}
	return s
}

func previewURL(team, org string) string {
	return "/admin/settings/preview?" + url.Values{"team": {team}, "org": {org}}.Encode()
}

// section returns the HTML of the section with this id, or fails.
func section(t *testing.T, body, id string) string {
	t.Helper()
	m := regexp.MustCompile(`(?s)<section[^>]* id="` + id + `".*?</section>`).FindString(body)
	if m == "" {
		t.Fatalf("no section %q in the page", id)
	}
	return html.UnescapeString(m)
}

func TestSettingsPageShowsKeysAndCounts(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	labelNamespace(s, "kube-system") // a system namespace: counted apart, never listed (decision 42)
	rec := s.do("GET", "/admin/settings", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/settings: %d %s", rec.Code, rec.Body.String())
	}
	body := html.UnescapeString(rec.Body.String())
	for _, want := range []string{teams.DefaultTeamKey, "organisations: off"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	// team-a, team-b, team-c are one team each; other has an empty value.
	for label, n := range map[string]string{"Teams with a namespace": "3", "Namespaces with a team": "3", "Namespaces without a team": "1 (plus 1 system namespace, never listed)"} {
		if !regexp.MustCompile(`<dt>` + label + `</dt>\s*<dd>` + regexp.QuoteMeta(n) + `</dd>`).MatchString(body) {
			t.Errorf("no %q = %s in %s", label, n, body)
		}
	}
	for _, want := range []string{`href="/admin/settings"`, `action="/admin/settings/preview"`, `name="team"`, `name="org"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
}

func TestSettingsPageShowsOrganisationKey(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.kube.params.Data[teams.ParamOrgLabel] = divisionKey
	body := html.UnescapeString(s.do("GET", "/admin/settings", "root").Body.String())
	if !strings.Contains(body, divisionKey) || strings.Contains(body, "organisations: off") {
		t.Errorf("the organisation key in force is not shown: %s", body)
	}
}

func TestSettingsIsAdminOnly(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for _, user := range []string{"alice", "mallory"} {
		for _, p := range []string{"/admin/settings", previewURL(squadKey, "")} {
			if rec := s.do("GET", p, user); rec.Code != http.StatusNotFound {
				t.Errorf("GET %s as %s: %d, want 404", p, user, rec.Code)
			}
		}
	}
	if body := s.do("GET", "/inventory", "alice").Body.String(); strings.Contains(body, `/admin/settings`) {
		t.Error("a user's page links to the Settings page")
	}
	if body := s.do("GET", "/admin/pools", "root").Body.String(); !strings.Contains(body, `href="/admin/settings"`) {
		t.Error("the Admin navigation has no Settings entry")
	}
}

func TestSettingsPreviewTables(t *testing.T) {
	t.Parallel()
	s := previewFixture(t)
	rec := s.do("GET", previewURL(squadKey, divisionKey), "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for id, tc := range map[string]struct{ want, notWant []string }{
		"moved":      {[]string{"team-a", "alpha"}, []string{"team-b", "team-c", "other"}},
		"lost":       {[]string{"team-c"}, []string{"team-a", "team-b", "other"}},
		"gained":     {[]string{"other", "newteam"}, []string{"team-a", "team-b", "team-c"}},
		"org-change": {[]string{"team-b", "team-b / acme"}, []string{"team-a", "team-c", "other"}},
	} {
		sec := section(t, body, id)
		for _, w := range tc.want {
			if !strings.Contains(sec, w) {
				t.Errorf("section %s lacks %q: %s", id, w, sec)
			}
		}
		for _, w := range tc.notWant {
			if strings.Contains(sec, w) {
				t.Errorf("section %s holds %q: %s", id, w, sec)
			}
		}
	}
	// GPUTeam t-c (team-c) would match no namespace; t-b (team-b) still does.
	orphans := section(t, body, "orphans")
	if !strings.Contains(orphans, "t-c") || strings.Contains(orphans, "t-b") {
		t.Errorf("GPUTeams matching no namespace: %s", orphans)
	}
	// res-a (team-a -> alpha) and res-c (team-c -> none) would turn
	// TeamAccess False; res-b stays in team-b.
	flagged := section(t, body, "flagged")
	for _, want := range []string{"res-a", "TeamChanged", "res-c", "NoTeamLabel"} {
		if !strings.Contains(flagged, want) {
			t.Errorf("flagged reservations lack %q: %s", want, flagged)
		}
	}
	if strings.Contains(flagged, "res-b") {
		t.Errorf("res-b is flagged though its team stays: %s", flagged)
	}
	// The exact change, for the operator install and for a Kustomize overlay.
	text := html.UnescapeString(body)
	patch := `oc patch opengpuaas cluster --type merge -p '{"spec":{"teamLabel":"example.com/squad","organisationLabel":"example.com/division"}}'`
	for _, want := range []string{patch, "teamLabel: example.com/squad", "organisationLabel: example.com/division"} {
		if !strings.Contains(text, want) {
			t.Errorf("the page lacks the change %q", want)
		}
	}
	if len(s.kube.patches) != 0 || len(s.kube.created) != 0 || len(s.kube.namespacePatches()) != 0 {
		t.Error("the preview wrote")
	}
}

func TestSettingsPreviewOrganisationOffCommand(t *testing.T) {
	t.Parallel()
	s := previewFixture(t)
	text := html.UnescapeString(s.do("GET", previewURL(squadKey, ""), "root").Body.String())
	patch := `oc patch opengpuaas cluster --type merge -p '{"spec":{"teamLabel":"example.com/squad","organisationLabel":""}}'`
	if !strings.Contains(text, patch) || !strings.Contains(text, "teamLabel: example.com/squad") {
		t.Errorf("the change with organisations off is not shown: %s", text)
	}
	if strings.Contains(text, "organisationLabel: example.com") {
		t.Error("an overlay line for an organisation key that is off")
	}
}

func TestSettingsPreviewRefusesInvalidKeys(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	tests := map[string]struct{ team, org, reason string }{
		"not a label key":   {"bad key!", "", "is not a label key"},
		"no team key":       {"", "", "is required"},
		"same key twice":    {squadKey, squadKey, "must differ"},
		"reserved prefix":   {"kubernetes.io/team", "", "reserves"},
		"bad organisation":  {squadKey, "not ok!", "organisation label"},
		"team key too long": {strings.Repeat("a", 300), "", "is not a label key"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			rec := s.do("GET", previewURL(tc.team, tc.org), "root")
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", rec.Code, rec.Body.String())
			}
			if body := html.UnescapeString(rec.Body.String()); !strings.Contains(body, tc.reason) || strings.Contains(body, `id="moved"`) {
				t.Errorf("the page does not say why (%q) or shows a preview: %s", tc.reason, body)
			}
		})
	}
}

func TestSettingsPreviewRowsAreBounded(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for i := range settingsRowCap + 1 {
		labelNamespace(s, fmt.Sprintf("bulk-%03d", i), squadKey, "bulk")
	}
	body := s.do("GET", previewURL(squadKey, ""), "root").Body.String()
	gained := section(t, body, "gained")
	if got := strings.Count(gained, "bulk-"); got != settingsRowCap {
		t.Errorf("%d rows, want %d", got, settingsRowCap)
	}
	if !strings.Contains(gained, "bulk-499") || strings.Contains(gained, "bulk-500") {
		t.Error("the rows are not the first 500 by name")
	}
	if !strings.Contains(gained, "Showing the first 500 of 501") {
		t.Errorf("the full count is not shown: %s", gained[:min(len(gained), 400)])
	}
}

// TestSettingsHasNoApplyControl: decision 19, the portal never writes its own
// configuration: the pages hold no form that writes, and no Apply, Save or
// Confirm button.
func TestSettingsHasNoApplyControl(t *testing.T) {
	t.Parallel()
	s := previewFixture(t)
	forms := regexp.MustCompile(`(?i)<form[^>]*>`)
	buttons := regexp.MustCompile(`(?is)<button[^>]*>(.*?)</button>`)
	for _, p := range []string{"/admin/settings", previewURL(squadKey, divisionKey)} {
		body := s.do("GET", p, "root").Body.String()
		for _, f := range forms.FindAllString(body, -1) {
			// The header's Sign out form is the only form that posts.
			if strings.Contains(f, "/sign-out") {
				continue
			}
			if !strings.Contains(strings.ToLower(f), `method="get"`) || !strings.Contains(f, "/admin/settings") {
				t.Errorf("%s: unexpected form %s", p, f)
			}
		}
		for _, b := range buttons.FindAllStringSubmatch(body, -1) {
			if text := strings.TrimSpace(b[1]); regexp.MustCompile(`(?i)apply|save|confirm`).MatchString(text) {
				t.Errorf("%s: a %q button", p, text)
			}
		}
	}
	// And no write route under /admin/settings.
	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		if rec := s.do(method, "/admin/settings", "root"); rec.Code != http.StatusMethodNotAllowed && rec.Code != http.StatusNotFound {
			t.Errorf("%s /admin/settings: %d", method, rec.Code)
		}
	}
}

func TestSettingsKeysUnreadableIs503(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.kube.params = nil
	for _, p := range []string{"/admin/settings", previewURL(squadKey, "")} {
		if rec := s.do("GET", p, "root"); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("GET %s with no parameters: %d, want 503", p, rec.Code)
		}
	}
}

// failList makes every list of the type of list fail with err.
func (s testServer) failList(list client.ObjectList, err error) {
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	if s.kube.listErrs == nil {
		s.kube.listErrs = map[string]error{}
	}
	s.kube.listErrs[fmt.Sprintf("%T", list)] = err
}

// TestSettingsPreviewReadFailures: a GPUTeam or GPUReservation list that
// fails is a 503 and no preview; a cluster that does not serve GPUTeam has
// none, and the preview still shows.
func TestSettingsPreviewReadFailures(t *testing.T) {
	t.Parallel()
	boom := errors.New("the API server is down")
	noMatch := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "opengpuaas.io", Kind: "GPUTeam"}}
	for _, tc := range []struct {
		name string
		list client.ObjectList
		err  error
		code int
	}{
		{"GPUTeam list fails", &v1alpha1.GPUTeamList{}, boom, http.StatusServiceUnavailable},
		{"GPUTeam kind not served", &v1alpha1.GPUTeamList{}, noMatch, http.StatusOK},
		{"GPUReservation list fails", &v1alpha1.GPUReservationList{}, boom, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := previewFixture(t)
			s.failList(tc.list, tc.err)
			rec := s.do("GET", previewURL(squadKey, ""), "root")
			if rec.Code != tc.code {
				t.Fatalf("status %d, want %d", rec.Code, tc.code)
			}
			if tc.code != http.StatusOK && strings.Contains(rec.Body.String(), "API server is down") {
				t.Error("the page shows the error of the read")
			}
			if tc.code == http.StatusOK && !strings.Contains(rec.Body.String(), `id="moved"`) {
				t.Error("no preview after a kind that is not served")
			}
		})
	}
}

// TestSettingsPreviewFlagsOnlyLiveReservations: a finished reservation (Expired,
// Failed) is not one that keeps running to its expiry, so it is not listed.
func TestSettingsPreviewFlagsOnlyLiveReservations(t *testing.T) {
	t.Parallel()
	s := previewFixture(t)
	for name, phase := range map[string]v1alpha1.GPUReservationPhase{"res-expired": v1alpha1.PhaseExpired, "res-failed": v1alpha1.PhaseFailed} {
		ga := reservedAssignment("team-a", name, s.clk.Now().Add(-time.Hour), s.clk.Now().Add(23*time.Hour))
		ga.Status.Team, ga.Status.Phase = "team-a", phase
		s.kube.put(ga)
	}
	flagged := section(t, s.do("GET", previewURL(squadKey, ""), "root").Body.String(), "flagged")
	if !strings.Contains(flagged, "res-a") {
		t.Errorf("the reserved reservation is not listed: %s", flagged)
	}
	for _, name := range []string{"res-expired", "res-failed"} {
		if strings.Contains(flagged, name) {
			t.Errorf("the finished reservation %s is listed: %s", name, flagged)
		}
	}
}

// TestSettingsPreviewOrphansAreOnlyTheChange: a GPUTeam that matches no
// namespace today is not an effect of the new keys, so it is not listed.
func TestSettingsPreviewOrphansAreOnlyTheChange(t *testing.T) {
	t.Parallel()
	s := previewFixture(t)
	s.kube.mu.Lock()
	s.kube.gpuTeams = append(s.kube.gpuTeams, v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: "t-nobody"}, Spec: v1alpha1.GPUTeamSpec{Team: "nobody", Enabled: true}})
	s.kube.mu.Unlock()
	orphans := section(t, s.do("GET", previewURL(squadKey, ""), "root").Body.String(), "orphans")
	if !strings.Contains(orphans, "t-c") {
		t.Errorf("the GPUTeam that loses its namespace is not listed: %s", orphans)
	}
	if strings.Contains(orphans, "t-nobody") {
		t.Errorf("a GPUTeam that already matches nothing is listed: %s", orphans)
	}
}

// TestSettingsListsNamespaceMetadataOnly: the pages read the labels of the
// namespaces and nothing else of them.
func TestSettingsListsNamespaceMetadataOnly(t *testing.T) {
	t.Parallel()
	s := previewFixture(t)
	for _, p := range []string{"/admin/settings", previewURL(squadKey, "")} {
		if rec := s.do("GET", p, "root"); rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", p, rec.Code)
		}
	}
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	if n := s.kube.listKinds["*v1.NamespaceList/"]; n != 0 {
		t.Errorf("%d lists of whole Namespace objects, want metadata only", n)
	}
	if n := s.kube.listKinds["*v1.PartialObjectMetadataList/"]; n != 2 {
		t.Errorf("%d metadata lists of namespaces for two pages, want 2", n)
	}
}

// TestSettingsShowsNewPoolsDefaultAndPostsNothing: the page shows the setting
// "new pools are default" read only with the command and the overlay line a
// cluster administrator applies (decision 19: the portal never writes its own
// configuration), and no page of Settings has a form that POSTs.
func TestSettingsShowsNewPoolsDefaultAndPostsNothing(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	body := html.UnescapeString(s.do("GET", "/admin/settings", "root").Body.String())
	for _, want := range []string{
		"New pools are default",
		`oc patch opengpuaas cluster --type merge -p '{"spec":{"newPoolsDefault":false}}'`,
		`newPoolsDefault: "false"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the settings page lacks %q", want)
		}
	}
	s.kube.params.Data[teams.ParamNewPoolsDefault] = "false"
	body = html.UnescapeString(s.do("GET", "/admin/settings", "root").Body.String())
	for _, want := range []string{
		"New pools are not default",
		`oc patch opengpuaas cluster --type merge -p '{"spec":{"newPoolsDefault":true}}'`,
		`newPoolsDefault: "true"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("with the setting false, the settings page lacks %q", want)
		}
	}
	// No form posts anywhere on the page or on its preview.
	for _, p := range []string{"/admin/settings", previewURL(squadKey, "")} {
		if forms := pageForms(s.do("GET", p, "root").Body.String()); len(forms) != 0 {
			t.Errorf("%s has %d form(s) that POST, the first to %s", p, len(forms), forms[0].Action)
		}
	}
	for _, p := range []string{"/admin/settings", "/admin/settings/preview"} {
		if rec := s.adminPost(t, p, "root", url.Values{"newPoolsDefault": {"false"}}, true); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: %d, want 405", p, rec.Code)
		}
	}
	if len(s.kube.writes) != 0 || len(s.kube.patches) != 0 {
		t.Errorf("the settings page wrote: %v %v", s.kube.writes, s.kube.patches)
	}
}

// TestSettingsDoesNotOfferToFlipAnUnknownSetting: when the policy parameters
// are not configured the current value is unknown, so the page shows no
// command that sets the other value.
func TestSettingsDoesNotOfferToFlipAnUnknownSetting(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.srv.cfg.PolicyParams = types.NamespacedName{}
	body := html.UnescapeString(s.do("GET", "/admin/settings", "root").Body.String())
	if strings.Contains(body, `"newPoolsDefault"`) || strings.Contains(body, `newPoolsDefault: "`) {
		t.Error("the page shows a command that sets newPoolsDefault though its value is unknown")
	}
	if !strings.Contains(body, "cannot be read now") {
		t.Error("the page does not say the setting cannot be read")
	}
}

func TestSettingsReadsThePolicyParametersOnce(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	before := s.kube.paramGets
	if rec := s.do("GET", "/admin/settings", "root"); rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/settings: %d", rec.Code)
	}
	if n := s.kube.paramGets - before; n != 1 {
		t.Errorf("the page read the policy parameters %d times, want 1", n)
	}
}

// TestSettingsShowsTheServiceLevels: the level key and the levels in order,
// each with its Timed durations and namespace count, the commands that change
// them, a link to the Namespaces page, and no form that writes.
func TestSettingsShowsTheServiceLevels(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for k, v := range map[string]string{"timedDefault.default": "72h", "timedMaximum.default": "720h",
		"timedDefault.gold": "24h", "timedMaximum.gold": "360h"} {
		s.kube.params.Data[k] = v
	}
	labelNamespace(s, "team-b", teams.DefaultLevelKey, "gold")
	labelNamespace(s, "team-c", teams.DefaultLevelKey, "gold")
	labelNamespace(s, "team-a", teams.DefaultLevelKey, "default")
	body := s.do("GET", "/admin/settings", "root").Body.String()
	levels := section(t, body, "levels")
	rows := regexp.MustCompile(`(?s)<tr><th scope="row">(.*?)</tr>`).FindAllStringSubmatch(levels, -1)
	// Durations a person reads in days when they are whole days (decision 37).
	want := []string{"default 3 days 30 days 1", "gold 1 day 15 days 2", "premium not configured not configured 0"}
	if len(rows) != len(want) {
		t.Fatalf("level rows %d, want %d: %s", len(rows), len(want), levels)
	}
	for i, r := range rows {
		if got := textOf("<th>" + r[1]); got != want[i] {
			t.Errorf("row %d: %q, want %q", i, got, want[i])
		}
	}
	for _, w := range []string{
		teams.DefaultLevelKey,
		`oc patch opengpuaas cluster --type merge -p '{"spec":{"levelLabel":"opengpuaas.io/level"}}'`,
		`oc patch opengpuaas cluster --type merge -p '{"spec":{"levels":[{"name":"default","timedDefault":"72h","timedMaximum":"720h"},{"name":"gold","timedDefault":"24h","timedMaximum":"360h"},{"name":"premium"}]}}'`,
		"levels: default,gold,premium", "timedDefault.gold: 24h", "timedMaximum.gold: 360h",
	} {
		if !strings.Contains(levels, w) {
			t.Errorf("the levels lack %q:\n%s", w, levels)
		}
	}
	for _, f := range pageForms(body) {
		t.Errorf("the Settings page posts to %s: it saves nothing", f.Action)
	}
}

// TestSettingsPreviewReportsLevelMoves: a candidate level key moves the
// levels of the namespaces, in a table of its own, and the commands name it.
func TestSettingsPreviewReportsLevelMoves(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	labelNamespace(s, "team-b", teams.DefaultLevelKey, "default", "example.com/tier", "gold")
	labelNamespace(s, "team-c", teams.DefaultLevelKey, "gold", "example.com/tier", "gold")
	u := "/admin/settings/preview?" + url.Values{"team": {teams.DefaultTeamKey}, "org": {""}, "level": {"example.com/tier"}}.Encode()
	body := s.do("GET", u, "root").Body.String()
	moved := section(t, body, "level-change")
	if !strings.Contains(moved, "team-b") || !strings.Contains(moved, "gold") || strings.Contains(moved, "team-c") {
		t.Errorf("the level moves: %s", moved)
	}
	if strings.Contains(section(t, body, "org-change"), "team-b") {
		t.Error("a level move is listed as an organisation change")
	}
	text := html.UnescapeString(body)
	for _, w := range []string{`"levelLabel":"example.com/tier"`, "levelLabel: example.com/tier"} {
		if !strings.Contains(text, w) {
			t.Errorf("the change lacks %q", w)
		}
	}
	// Without a level in the query the key in force stays: no level moves.
	body = s.do("GET", previewURL(teams.DefaultTeamKey, ""), "root").Body.String()
	if strings.Contains(section(t, body, "level-change"), "team-b") || strings.Contains(section(t, body, "apply"), "levelLabel") {
		t.Error("a preview without a level key moves levels")
	}
}

// TestSettingsPreviewOrganisationAndLevelBothMove (L13): a namespace whose
// organisation and level both change is in both tables.
func TestSettingsPreviewOrganisationAndLevelBothMove(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	labelNamespace(s, "team-b", teams.DefaultLevelKey, "default", "example.com/tier", "gold", divisionKey, "acme")
	u := "/admin/settings/preview?" + url.Values{"team": {teams.DefaultTeamKey}, "org": {divisionKey}, "level": {"example.com/tier"}}.Encode()
	body := s.do("GET", u, "root").Body.String()
	for _, id := range []string{"org-change", "level-change"} {
		if !strings.Contains(section(t, body, id), "team-b") {
			t.Errorf("team-b is not in %s", id)
		}
	}
}

// TestSettingsLevelsOverlayWithTheLevelKeyOff (L3): with no level key the
// overlay line is levelLabel: "", as the preview writes it.
func TestSettingsLevelsOverlayWithTheLevelKeyOff(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	delete(s.kube.params.Data, teams.ParamLevelLabel)
	levels := section(t, s.do("GET", "/admin/settings", "root").Body.String(), "levels")
	if !strings.Contains(levels, `levelLabel: ""`) {
		t.Errorf("the overlay with the level key off:\n%s", levels)
	}
}

// TestSettingsShowsMIGModeAndTPWording (decision 26, design section 5): the
// Settings page shows the MIG mode in force beside what the pools' drivers
// publish, read only, with the command and the overlay lines of the mode in
// force; Dynamic carries the Technology Preview wording word for word; a
// detection that differs names the pools held back.
func TestSettingsShowsMIGModeAndTPWording(t *testing.T) {
	t.Parallel()
	const tp = "Dynamic MIG: Technology Preview, not for production; needs OpenShift 5.0 or Kubernetes 1.36 or later and the driver's alpha DynamicMIG gate"
	const held = "pool pool-a: the cluster is set to Static MIG but the driver publishes dynamic MIG devices; no new reservation on this pool until " +
		"an administrator aligns the setting or the driver. Reservations already running are not affected."
	for _, tc := range []struct {
		name         string
		params       map[string]string
		detected     string
		mismatch     string
		want, absent []string
	}{
		{
			name: "static by default", detected: v1alpha1.MIGModeStatic,
			want: []string{
				"MIG mode: Static (detected: Static)",
				`oc patch opengpuaas cluster --type merge -p '{"spec":{"mig":{"mode":"Static"}}}'`,
				"migMode: Static\nmigTechnologyPreviewAcknowledged: \"false\"",
				tp, // the card says what Dynamic means whatever the mode (round 6)
			},
			absent: []string{held},
		},
		{
			name:     "dynamic: the Technology Preview wording",
			params:   map[string]string{"migMode": "Dynamic", "migTechnologyPreviewAcknowledged": "true"},
			detected: v1alpha1.MIGModeDynamic,
			want: []string{
				"MIG mode: Dynamic (detected: Dynamic)", tp,
				`oc patch opengpuaas cluster --type merge -p '{"spec":{"mig":{"mode":"Dynamic","technologyPreviewAcknowledged":true}}}'`,
				"migMode: Dynamic\nmigTechnologyPreviewAcknowledged: \"true\"",
			},
		},
		{
			name: "detected differs: the pools held back", detected: v1alpha1.MIGModeDynamic, mismatch: held,
			want: []string{"MIG mode: Static (detected: Dynamic)", held, tp},
		},
		{
			name:     "dynamic without the acknowledgment is static",
			params:   map[string]string{"migMode": "Dynamic"},
			detected: v1alpha1.MIGModeStatic,
			want:     []string{"MIG mode: Static (detected: Static)", "Static applies", tp},
		},
		{
			name:   "no pool has reported yet",
			want:   []string{"MIG mode: Static (detected: nothing yet)", tp},
			absent: []string{held},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			for k, v := range tc.params {
				s.kube.params.Data[k] = v
			}
			for i := range s.kube.gpuPools {
				s.kube.gpuPools[i].Status.MIGMode = tc.detected
			}
			if tc.mismatch != "" {
				s.kube.gpuPools[0].Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionMIGModeMismatch,
					Status: metav1.ConditionTrue, Reason: v1alpha1.MIGReasonSettingStatic, Message: tc.mismatch}}
			}
			body := s.do("GET", "/admin/settings", "root").Body.String()
			mig := section(t, body, "mig")
			for _, w := range tc.want {
				if !strings.Contains(mig, w) {
					t.Errorf("the MIG mode lacks %q:\n%s", w, mig)
				}
			}
			for _, w := range tc.absent {
				if strings.Contains(mig, w) {
					t.Errorf("the MIG mode shows %q:\n%s", w, mig)
				}
			}
			if forms := pageForms(body); len(forms) != 0 {
				t.Errorf("the Settings page posts to %s: it saves nothing", forms[0].Action)
			}
		})
	}
	t.Run("unreadable parameters: no mode and no command", func(t *testing.T) {
		t.Parallel()
		s := newAdminServer(t)
		s.srv.cfg.PolicyParams = types.NamespacedName{}
		mig := section(t, s.do("GET", "/admin/settings", "root").Body.String(), "mig")
		if strings.Contains(mig, "oc patch") || strings.Contains(mig, "migMode:") || !strings.Contains(mig, "cannot be read now") {
			t.Errorf("the MIG mode with the parameters unknown:\n%s", mig)
		}
	})
	t.Run("unreadable pools: the mode in force, the detected one not known", func(t *testing.T) {
		t.Parallel()
		s := newWriteServer(t)
		s.failList(&v1alpha1.GPUPoolList{}, errors.New("etcd is down"))
		rec := s.do("GET", "/admin/settings", "root")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /admin/settings: %d", rec.Code)
		}
		mig := section(t, rec.Body.String(), "mig")
		if !strings.Contains(mig, "MIG mode: Static (detected: not known now)") || strings.Contains(mig, "etcd") {
			t.Errorf("the MIG mode with the pools unreadable:\n%s", mig)
		}
	})
}

// TestSettingsShowsDecision85: the billing pause on a sick card (Billing
// block) and where durations count from (New reservations block) are
// read-only lines with the command that changes them. Legacy missing keys
// and invalid values fall back to Off and Creation, independent of the
// installation defaults shown alongside the active values.
func TestSettingsShowsDecision85(t *testing.T) {
	t.Parallel()
	defaultText := map[string]string{
		"billing":      "0.3 default: On.",
		"reservations": "0.3 default: From first reservation.",
	}
	for _, tc := range []struct {
		name, pause, from     string
		wantBilling, wantRsvn []string
	}{
		{name: "explicit overrides", pause: "false", from: "Creation",
			wantBilling: []string{"<h3>Billing pause: Off</h3>",
				`{"spec":{"billing":{"pauseWhileCardUnhealthy":false}}}`},
			wantRsvn: []string{"Durations count from the creation", `{"spec":{"reservations":{"durationFrom":"Creation"}}}`}},
		{name: "missing legacy keys", wantBilling: []string{"<h3>Billing pause: Off</h3>",
			`{"spec":{"billing":{"pauseWhileCardUnhealthy":false}}}`},
			wantRsvn: []string{"Durations count from the creation", `{"spec":{"reservations":{"durationFrom":"Creation"}}}`}},
		{name: "on", pause: "true", from: "Reserved", wantBilling: []string{"<h3>Billing pause: On</h3>",
			`{"spec":{"billing":{"pauseWhileCardUnhealthy":true}}}`},
			wantRsvn: []string{"Durations count from the first reservation", `{"spec":{"reservations":{"durationFrom":"Reserved"}}}`}},
		{name: "invalid", pause: "yes", from: "reserved", wantBilling: []string{`billingPauseWhileCardUnhealthy is "yes"`,
			"<h3>Billing pause: Off</h3>", `{"spec":{"billing":{"pauseWhileCardUnhealthy":false}}}`},
			wantRsvn: []string{`reservationDurationFrom is "reserved"`, "Durations count from the creation", `{"spec":{"reservations":{"durationFrom":"Creation"}}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newAdminServer(t)
			if tc.pause != "" {
				s.kube.params.Data["billingPauseWhileCardUnhealthy"], s.kube.params.Data["reservationDurationFrom"] = tc.pause, tc.from
			} else {
				delete(s.kube.params.Data, "billingPauseWhileCardUnhealthy")
				delete(s.kube.params.Data, "reservationDurationFrom")
			}
			body := s.do("GET", "/admin/settings", "root").Body.String()
			rsvn := section(t, body, "reservations")
			active := ""
			switch tc.from {
			case "", "Creation":
				active = "From creation"
			case "Reserved":
				active = "From first reservation"
			}
			for _, label := range []string{"From creation", "From first reservation"} {
				if strings.Contains(rsvn, label+` <span class="label">Active</span>`) != (label == active) {
					t.Errorf("incorrect active duration marker for %q", label)
				}
			}
			bill := section(t, body, "billing")
			for id, wants := range map[string][]string{
				"reservations": {
					"While waiting, the deadline remains creation time plus duration.",
					"Reservations that already held a GPU keep their end dates.",
					"With Creation or a missing duration key, waiting counts toward duration.",
				},
				"billing": {
					"A missing pause key uses Off.",
					"A fault already present and dated at or before the start of the hold does not pause billing.",
					"The reservation keeps its card and end date.",
					"Of several whole cards only the unhealthy ones are not billed.",
					"A newly detected fault during the hold can pause billing even in its first recorded second.",
					"Turning On during a fault can pause billing from the fault or a later billing split.",
					"Billing continues during unhealthy periods for holds that have not already paused.",
					"A hold that has paused resumes on recovery and can pause again on a later fault even while Off.",
					"CardUnhealthy",
				},
			} {
				for _, want := range wants {
					if !strings.Contains(section(t, body, id), want) {
						t.Errorf("%s help lacks %q", id, want)
					}
				}
			}
			if strings.Contains(body, "at the next minor release") ||
				strings.Contains(rsvn, "Default: From creation.") ||
				strings.Contains(bill, "Default: Off.") ||
				strings.Contains(bill, "The time on an unhealthy card is billed") {
				t.Error("duration or billing help contains stale or overbroad wording")
			}
			for id, want := range map[string][]string{"billing": tc.wantBilling, "reservations": tc.wantRsvn} {
				block := section(t, body, id)
				if tc.name == "invalid" {
					const warning = "the controller keeps its last valid value. The current setting is unknown here. The line and command below show the legacy fallback. The 0.3 installation default is listed separately."
					if !strings.Contains(block, warning) || strings.Contains(block, "the line below shows the default") {
						t.Errorf("%s must distinguish the legacy example from the unknown active value and the installation default", id)
					}
				}
				if !strings.Contains(block, defaultText[id]) || strings.Contains(block, "next minor release") {
					t.Errorf("%s must distinguish the active setting from the 0.3 default", id)
				}
				for _, w := range want {
					if !strings.Contains(block, w) {
						t.Errorf("%s lacks %q:\n%s", id, w, block)
					}
				}
			}
		})
	}
}

// TestSettingsShowsCreationLimit (decision 32): the churn limit is one
// read-only line with the command that changes it; an invalid value is the
// problem and the line shows the default.
func TestSettingsShowsCreationLimit(t *testing.T) {
	t.Parallel()
	patch := func(n string) string {
		return `oc patch opengpuaas cluster --type merge -p '{"spec":{"reservations":{"creationsPerHour":` + n + `}}}'`
	}
	for _, tc := range []struct {
		name, value string
		want        []string
	}{
		{name: "missing is the default", want: []string{"New reservations: at most 30 per namespace per rolling hour", patch("30")}},
		{name: "a value", value: "3", want: []string{"New reservations: at most 3 per namespace per rolling hour", patch("3")}},
		{name: "zero", value: "0", want: []string{"New reservations: no limit", patch("0")}},
		{name: "invalid", value: "5000", want: []string{`reservationCreationsPerHour is "5000"`,
			"the controller keeps its last valid value", "at most 30 per namespace"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newAdminServer(t)
			if tc.value != "" {
				s.kube.params.Data["reservationCreationsPerHour"] = tc.value
			}
			body := s.do("GET", "/admin/settings", "root").Body.String()
			block := section(t, body, "reservations")
			for _, w := range tc.want {
				if !strings.Contains(block, w) {
					t.Errorf("lacks %q:\n%s", w, block)
				}
			}
			if strings.Contains(block, "<form") || strings.Contains(block, "<input") {
				t.Errorf("the creation limit is not read-only:\n%s", block)
			}
		})
	}
	t.Run("unreadable parameters", func(t *testing.T) {
		t.Parallel()
		s := newAdminServer(t)
		s.srv.cfg.PolicyParams = types.NamespacedName{}
		block := section(t, s.do("GET", "/admin/settings", "root").Body.String(), "reservations")
		if strings.Contains(block, "oc patch") || !strings.Contains(block, "cannot be read now") {
			t.Errorf("the creation limit with the parameters unknown:\n%s", block)
		}
	})
}

// A single quote in a value cannot end the quoted argument of the command
// the page shows, and the patch still holds the same value.
func TestOcPatchKeepsAQuoteInsideItsArgument(t *testing.T) {
	const value = "a'; echo b; 'c"
	cmd := ocPatch(map[string]string{"k": value})
	arg, ok := strings.CutPrefix(cmd, "oc patch opengpuaas cluster --type merge -p '")
	arg, end := strings.CutSuffix(arg, "'")
	if !ok || !end || strings.Contains(arg, "'") {
		t.Fatalf("the argument is not one quoted text: %s", cmd)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(arg), &got); err != nil || got["k"] != value {
		t.Errorf("patch %s holds %q, %v; want %q", arg, got["k"], err, value)
	}
}
