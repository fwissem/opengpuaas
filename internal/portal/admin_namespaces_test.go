package portal

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// fakePatcher stands for the API server behind the administrator's own
// token: it records each patch and answers err.
type fakePatcher struct {
	mu    sync.Mutex
	calls []patchCall
	err   error
}

type patchCall struct{ token, name, body string }

func (p *fakePatcher) patch(_ context.Context, token, name string, body []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, patchCall{token, name, string(body)})
	return p.err
}

func (p *fakePatcher) made() []patchCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]patchCall(nil), p.calls...)
}

// newLabelServer is an administrator's server where root may also patch
// namespaces (a cluster administrator: the fresh review per namespace and
// the cached cluster-wide one), team-a and team-b are at level default, and
// a kube-system namespace exists.
func newLabelServer(t *testing.T) (testServer, *fakePatcher) {
	t.Helper()
	s := newAdminServer(t)
	s.kube.mu.Lock()
	for _, n := range []string{"team-a", "team-b"} {
		s.kube.namespaces[n].Labels[teams.DefaultLevelKey] = "default"
	}
	s.kube.namespaces["kube-system"] = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", ResourceVersion: "1",
		Labels: teamed("platform")}}
	s.kube.mu.Unlock()
	s.sar.mu.Lock()
	s.sar.rules = append(s.sar.rules, rule{"group:portal-admins", "patch", "", "namespaces", "", ""})
	for _, n := range []string{"team-a", "team-b", "team-c", "other", "kube-system", "nowhere"} {
		s.sar.rules = append(s.sar.rules, rule{"group:portal-admins", "patch", "", "namespaces", "", n})
	}
	s.sar.mu.Unlock()
	p := &fakePatcher{}
	s.srv.SetNamespacePatcher(p.patch)
	return s, p
}

func labelForm(rv string, kv ...string) url.Values {
	v := url.Values{formVersion: {rv}}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return v
}

func TestAdminNamespacesPageListsEveryNamespace(t *testing.T) {
	t.Parallel()
	s, _ := newLabelServer(t)
	s.kube.put(reservedAssignment("team-b", "held", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
	rec := s.do("GET", routeAdminTeamsNamespaces, "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, ns := range []string{"team-a", "team-b", "team-c", "other"} {
		if !strings.Contains(body, `id="ns-`+ns+`"`) {
			t.Errorf("no row for %s", ns)
		}
	}
	if strings.Contains(body, "kube-system") {
		t.Error("a system namespace is listed")
	}
	if strings.Contains(body, "<th scope=\"col\">Organisation</th>") || !strings.Contains(body, "Organisations are off (no organisation label key is set).") || strings.Contains(body, "its team, organisation and") {
		t.Error("the organisation column shows, or the page promises organisations, while the organisation key is off")
	}
	// Round 5: the intro no longer repeats what the banner and the rows say.
	if strings.Contains(body, "The portal itself cannot change a namespace") {
		t.Error("the intro repeats that labels cannot be changed")
	}
	for _, level := range []string{"default", "gold"} { // the fixture's levels
		if !strings.Contains(body, `<option value="`+level+`"`) {
			t.Errorf("the level select lacks %s", level)
		}
	}
	row := regexp1(t, body, `(?s)<tr id="ns-team-b">.*?</tr>`)
	if !strings.Contains(row, `<td class="num">1</td>`) || strings.Contains(row, "disabled") {
		t.Errorf("team-b's row: want one reservation held and an enabled form: %s", row)
	}
	if !strings.Contains(body, `href="/admin/teams-namespaces"`) {
		t.Error("no Teams and namespaces tab")
	}

	// With an organisation key, the column shows.
	s.kube.mu.Lock()
	s.kube.params.Data[teams.ParamOrgLabel] = "opengpuaas.io/organisation"
	s.kube.mu.Unlock()
	if body := s.do("GET", routeAdminTeamsNamespaces, "root").Body.String(); !strings.Contains(body, "<th scope=\"col\">Organisation</th>") {
		t.Error("no organisation column with the key set")
	}
}

// TestAdminNamespaceUnconfiguredLevelIsKept: a namespace whose level is not
// configured (a removed level, a typo with oc) shows that value selected, so
// a save of the team alone sends no level and does not drop it to the first.
func TestAdminNamespaceUnconfiguredLevelIsKept(t *testing.T) {
	t.Parallel()
	s, p := newLabelServer(t)
	s.kube.mu.Lock()
	s.kube.namespaces["team-a"].Labels[teams.DefaultLevelKey] = "gold2"
	s.kube.mu.Unlock()
	row := regexp1(t, s.do("GET", routeAdminTeamsNamespaces, "root").Body.String(), `(?s)<tr id="ns-team-a">.*?</tr>`)
	if !strings.Contains(row, `<option value="gold2" selected>gold2 (not configured)</option>`) {
		t.Fatalf("team-a's level select does not keep gold2: %s", row)
	}
	if rec := s.adminPost(t, "/admin/namespaces/team-a", "root", labelForm("1", formTeam, "team-z", formLevel, "gold2"), true); rec.Code != http.StatusSeeOther {
		t.Fatalf("team-only save: %d %s", rec.Code, rec.Body.String())
	}
	if body := p.made()[0].body; strings.Contains(body, teams.DefaultLevelKey) {
		t.Errorf("a team-only save sent the level: %s", body)
	}
}

// TestAdminNamespaceLevelWithoutTeam: a namespace with no team gets a level
// without inventing a team: the team field is not required, and an empty
// team that was empty is no change.
func TestAdminNamespaceLevelWithoutTeam(t *testing.T) {
	t.Parallel()
	s, p := newLabelServer(t)
	row := regexp1(t, s.do("GET", routeAdminTeamsNamespaces, "root").Body.String(), `(?s)<tr id="ns-other">.*?</tr>`)
	if strings.Contains(row, "required") {
		t.Errorf("the team field of a namespace without a team is required: %s", row)
	}
	if rec := s.adminPost(t, "/admin/namespaces/other", "root", labelForm("1", formTeam, "", formLevel, "gold"), true); rec.Code != http.StatusSeeOther {
		t.Fatalf("level save without a team: %d %s", rec.Code, rec.Body.String())
	}
	if body := p.made()[0].body; strings.Contains(body, teams.DefaultTeamKey) || !strings.Contains(body, `"`+teams.DefaultLevelKey+`":"gold"`) {
		t.Errorf("patch %s, want the level only", body)
	}
}

// TestAdminNamespacesFormsPerNamespaceRight: an administrator whose patch
// right comes from a RoleBinding in one namespace gets that row's form, and
// only that one.
func TestAdminNamespacesFormsPerNamespaceRight(t *testing.T) {
	t.Parallel()
	s, _ := newLabelServer(t)
	s.sar.mu.Lock()
	var kept []rule
	for _, r := range s.sar.rules {
		if r.resource != "namespaces" || r.namespace == "team-a" {
			kept = append(kept, r)
		}
	}
	s.sar.rules = kept
	s.sar.mu.Unlock()
	body := s.do("GET", routeAdminTeamsNamespaces, "root").Body.String()
	if row := regexp1(t, body, `(?s)<tr id="ns-team-a">.*?</tr>`); strings.Contains(row, "disabled") {
		t.Errorf("team-a, where root may patch, has a disabled form: %s", row)
	}
	if row := regexp1(t, body, `(?s)<tr id="ns-team-b">.*?</tr>`); !strings.Contains(row, "disabled") {
		t.Errorf("team-b, where root may not patch, has a live form: %s", row)
	}
}

// TestKeysOfReadsTheLevelKey: one parser of the parameters' label keys,
// the level key included, for the listings and the Namespaces page.
func TestKeysOfReadsTheLevelKey(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	k, err := s.srv.keysOf(map[string]string{teams.ParamTeamLabel: "example.com/squad", teams.ParamLevelLabel: "gpu"}, nil)
	if err != nil || k.Level != "gpu" || k.Team != "example.com/squad" {
		t.Errorf("keysOf = %+v, %v; want the team and level keys", k, err)
	}
	if _, err := s.srv.keysOf(map[string]string{teams.ParamTeamLabel: "example.com/squad", teams.ParamLevelLabel: "example.com/squad"}, nil); err == nil {
		t.Error("a level key equal to the team key is accepted")
	}
	s.srv.cfg.PolicyParams.Name = ""
	if k, err := s.srv.keysOf(nil, nil); err != nil || k.Level != teams.DefaultLevelKey {
		t.Errorf("keysOf without parameters = %+v, %v; want the default level key", k, err)
	}
}

// TestNamespaceLabelFenceGauge: every read of the fence (the page, a save)
// sets opengpuaas_namespace_label_fence_present, so a deleted fence shows on
// the metrics; the page then says so and draws no live form.
func TestNamespaceLabelFenceGauge(t *testing.T) {
	// serial: fenceGauge is a package gauge
	s, _ := newLabelServer(t)
	gauge := func() float64 {
		t.Helper()
		var m dto.Metric
		if err := fenceGauge.Write(&m); err != nil {
			t.Fatal(err)
		}
		return m.GetGauge().GetValue()
	}
	if rec := s.do("GET", routeAdminTeamsNamespaces, "root"); rec.Code != http.StatusOK || gauge() != 1 {
		t.Fatalf("fence present: %d, gauge %v, want 200 and 1", rec.Code, gauge())
	}
	s.kube.mu.Lock()
	s.kube.fenceMissing = true
	s.kube.mu.Unlock()
	rec := s.do("GET", routeAdminTeamsNamespaces, "root")
	body := rec.Body.String()
	if rec.Code != http.StatusOK || gauge() != 0 || !strings.Contains(body, fencePolicy) {
		t.Fatalf("fence missing: %d, gauge %v, want 200, 0 and a warning naming %s", rec.Code, gauge(), fencePolicy)
	}
	if row := regexp1(t, body, `(?s)<tr id="ns-team-a">.*?</tr>`); !strings.Contains(row, "disabled") {
		t.Errorf("a live form while the fence is missing: %s", row)
	}
}

// fenceSeries gathers the portal's metrics and returns the value of the fence
// gauge, and whether it is served at all.
func fenceSeries(t *testing.T) (float64, bool) {
	t.Helper()
	reg := prometheus.NewRegistry()
	if err := RegisterMetrics(reg); err != nil {
		t.Fatal(err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == "opengpuaas_namespace_label_fence_present" && len(f.GetMetric()) == 1 {
			return f.GetMetric()[0].GetGauge().GetValue(), true
		}
	}
	return 0, false
}

// TestFenceGaugeServedOnlyAfterARead (C3-15): a portal that has not read the
// fence yet serves no series, so the alert on 0 cannot fire after a rollout;
// WatchFence reads it at start and then on a timer.
func TestFenceGaugeServedOnlyAfterARead(t *testing.T) {
	// serial: fenceGauge is a package gauge
	s, _ := newLabelServer(t)
	fenceGauge.read.Store(false)
	if v, ok := fenceSeries(t); ok {
		t.Fatalf("a fresh portal serves the fence gauge (%v), want no series before the first read", v)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { s.srv.WatchFence(ctx, time.Hour); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if v, ok := fenceSeries(t); ok {
			if v != 1 {
				t.Fatalf("fence gauge = %v after the first read of a present fence, want 1", v)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("WatchFence did not read the fence at start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

// TestFenceGaugeFirstReadIsNeverZero: a scrape during the first read of a
// present fence sees no series or 1, never the 0 that says the fence is gone.
func TestFenceGaugeFirstReadIsNeverZero(t *testing.T) {
	// serial: fenceGauge is a package gauge
	s, _ := newLabelServer(t)
	series := make(chan prometheus.Metric, 1)
	for range 3000 {
		fenceGauge.read.Store(false)
		fenceGauge.Gauge.Set(0) // as at a fresh start, so that a flag set before the value shows
		done := make(chan error, 1)
		go func() { done <- s.srv.fencePresent(t.Context()) }()
		for deadline := time.Now().Add(5 * time.Second); len(series) == 0; { // a tight loop: the gap was a few instructions wide
			fenceGauge.Collect(series)
			if len(series) == 0 && time.Now().After(deadline) {
				t.Fatal("no series 5 s after the read of a present fence began")
			}
		}
		var m dto.Metric
		if err := (<-series).Write(&m); err != nil {
			t.Fatal(err)
		}
		if v := m.GetGauge().GetValue(); v != 1 {
			t.Fatalf("a scrape during the first read of a present fence serves %v, want no series or 1", v)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestAdminNamespacesReadOnlyWithoutPatch(t *testing.T) {
	t.Parallel()
	s, _ := newLabelServer(t)
	s.sar.mu.Lock()
	s.sar.rules = s.sar.rules[:0:0]
	s.sar.rules = append(s.sar.rules, rule{"group:portal-admins", "administer", "opengpuaas.io", "gpureservations", "admin", ""})
	s.sar.mu.Unlock()
	body := s.do("GET", routeAdminTeamsNamespaces, "root").Body.String()
	row := regexp1(t, body, `(?s)<tr id="ns-team-a">.*?</tr>`)
	if !strings.Contains(row, "disabled") || !strings.Contains(row, "You cannot change this namespace. Ask a cluster administrator.") {
		t.Errorf("team-a's form is not disabled, or the row does not say whom to ask, for an administrator who cannot patch namespaces: %s", row)
	}
	if !strings.Contains(body, "oc label namespace") {
		t.Error("the read-only page does not show the oc command")
	}
}

func TestAdminNamespaceSave(t *testing.T) {
	t.Parallel()
	s, p := newLabelServer(t)
	rec := s.adminPost(t, "/admin/namespaces/team-a", "root",
		labelForm("1", formTeam, "team-a", formLevel, "gold"), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/namespaces" {
		t.Fatalf("save: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	calls := p.made()
	if len(calls) != 1 {
		t.Fatalf("patches %+v, want one", calls)
	}
	at := s.clk.Now().UTC().Format(time.RFC3339)
	want := `{"metadata":{"annotations":{"opengpuaas.io/trail":"[{\"at\":\"` + at +
		`\",\"by\":\"root\",\"what\":\"level default → gold\",\"generation\":0}]"},` +
		`"labels":{"opengpuaas.io/level":"gold"},"resourceVersion":"1"}}`
	if c := calls[0]; c.token != tokenRoot || c.name != "team-a" || c.body != want {
		t.Errorf("patch %+v\nwant the administrator's token, team-a and exactly\n%s", c, want)
	}
	// Nothing through the portal's own client.
	if len(s.kube.namespacePatches()) != 0 {
		t.Errorf("the portal's ServiceAccount patched a namespace: %v", s.kube.namespacePatches())
	}
	ev := s.kube.recorded
	if len(ev) != 1 || ev[0].Namespace != "default" || ev[0].Reason != reasonAdminNamespaceLabelled ||
		ev[0].InvolvedObject.Kind != "Namespace" || ev[0].InvolvedObject.Name != "team-a" || !strings.Contains(ev[0].Message, "root") {
		t.Errorf("events %+v", ev)
	}
	lines := auditLines(t, s)
	if len(lines) != 1 || lines[0]["admin"] != "root" || lines[0]["verb"] != "patch" || lines[0]["resource"] != "namespaces" ||
		lines[0]["object"] != "team-a" {
		t.Errorf("audit lines %+v", lines)
	}
	for _, l := range strings.Split(s.logs.String(), "\n") {
		if strings.Contains(l, tokenRoot) {
			t.Fatalf("a log line holds the token: %s", l)
		}
	}
}

func TestAdminNamespaceSaveSendsOnlyTheChangedKeys(t *testing.T) {
	t.Parallel()
	s, p := newLabelServer(t)
	s.kube.mu.Lock()
	s.kube.params.Data[teams.ParamOrgLabel] = "opengpuaas.io/organisation"
	s.kube.namespaces["team-a"].Labels["opengpuaas.io/organisation"] = "div-a"
	s.kube.mu.Unlock()
	// The team changes, the level stays, the organisation is cleared.
	rec := s.adminPost(t, "/admin/namespaces/team-a", "root",
		labelForm("1", formTeam, "team-z", formOrganisation, "", formLevel, "default"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Metadata struct {
			Labels          map[string]*string `json:"labels"`
			ResourceVersion string             `json:"resourceVersion"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(p.made()[0].body), &body); err != nil {
		t.Fatal(err)
	}
	l := body.Metadata.Labels
	if len(l) != 2 || l[teams.DefaultTeamKey] == nil || *l[teams.DefaultTeamKey] != "team-z" || l["opengpuaas.io/organisation"] != nil {
		t.Errorf("labels %v, want the team set and the organisation removed (null), nothing else", body.Metadata.Labels)
	}
	if _, ok := l["opengpuaas.io/organisation"]; !ok {
		t.Error("the organisation removal is not in the patch")
	}

	// Nothing changed: no write.
	rec = s.adminPost(t, "/admin/namespaces/team-b", "root", labelForm("1", formTeam, "team-b", formLevel, "default"), true)
	if rec.Code != http.StatusSeeOther || len(p.made()) != 1 {
		t.Errorf("unchanged save: %d, %d patches", rec.Code, len(p.made()))
	}
}

func TestAdminNamespaceSaveRefusals(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		setup func(s testServer, p *fakePatcher)
		path  string
		form  url.Values
		code  int
		text  string
	}{
		{name: "fresh review denied", setup: func(s testServer, _ *fakePatcher) {
			s.sar.mu.Lock()
			defer s.sar.mu.Unlock()
			for i, r := range s.sar.rules {
				if r.resource == "namespaces" && r.namespace == "team-a" {
					s.sar.rules = append(s.sar.rules[:i], s.sar.rules[i+1:]...)
					break
				}
			}
		}, form: labelForm("1", formTeam, "team-a", formLevel, "gold"), code: http.StatusForbidden, text: "patch"},
		{name: "stale resourceVersion", form: labelForm("0", formTeam, "team-a", formLevel, "gold"), code: http.StatusConflict, text: changedTitle},
		{name: "unknown level", form: labelForm("1", formTeam, "team-a", formLevel, "platinum"), code: http.StatusUnprocessableEntity, text: "platinum"},
		{name: "invalid team value", form: labelForm("1", formTeam, "bad value!", formLevel, "default"), code: http.StatusUnprocessableEntity, text: "team"},
		{name: "team removed", form: labelForm("1", formTeam, "", formLevel, "default"), code: http.StatusUnprocessableEntity, text: "oc"},
		{name: "level removed", form: labelForm("1", formTeam, "team-a", formLevel, ""), code: http.StatusUnprocessableEntity, text: "oc"},
		{name: "organisation key not configured", form: labelForm("1", formTeam, "team-a", formLevel, "default", formOrganisation, "div-a"),
			code: http.StatusUnprocessableEntity, text: "organisation"},
		{name: "system namespace", path: "/admin/namespaces/kube-system", form: labelForm("1", formTeam, "x", formLevel, "default"), code: http.StatusNotFound},
		{name: "unknown namespace", path: "/admin/namespaces/nowhere", form: labelForm("1", formTeam, "x", formLevel, "default"), code: http.StatusNotFound},
		{name: "fence missing", setup: func(s testServer, _ *fakePatcher) {
			s.kube.mu.Lock()
			s.kube.fenceMissing = true
			s.kube.mu.Unlock()
		}, form: labelForm("1", formTeam, "team-a", formLevel, "gold"), code: http.StatusServiceUnavailable},
		{name: "API unauthorized (the session's token expired)", setup: func(_ testServer, p *fakePatcher) {
			p.err = apierrors.NewUnauthorized("Unauthorized")
		}, form: labelForm("1", formTeam, "team-a", formLevel, "gold"), code: http.StatusUnauthorized, text: textSignInAgain},
		{name: "fence binding names another policy", setup: func(s testServer, _ *fakePatcher) {
			s.kube.mu.Lock()
			s.kube.fenceBinding.Spec.PolicyName = "something-else"
			s.kube.mu.Unlock()
		}, form: labelForm("1", formTeam, "team-a", formLevel, "gold"), code: http.StatusServiceUnavailable},
		{name: "fence binding only warns", setup: func(s testServer, _ *fakePatcher) {
			s.kube.mu.Lock()
			s.kube.fenceBinding.Spec.ValidationActions = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Warn}
			s.kube.mu.Unlock()
		}, form: labelForm("1", formTeam, "team-a", formLevel, "gold"), code: http.StatusServiceUnavailable},
		{name: "fence policy no longer matches namespace updates", setup: func(s testServer, _ *fakePatcher) {
			s.kube.mu.Lock()
			s.kube.fence.Spec.MatchConstraints.ResourceRules[0].Resources = []string{"pods"}
			s.kube.mu.Unlock()
		}, form: labelForm("1", formTeam, "team-a", formLevel, "gold"), code: http.StatusServiceUnavailable},
		{name: "API conflict", setup: func(_ testServer, p *fakePatcher) {
			p.err = apierrors.NewConflict(schema.GroupResource{Resource: "namespaces"}, "team-a", errors.New("the object has been modified"))
		}, form: labelForm("1", formTeam, "team-a", formLevel, "gold"), code: http.StatusConflict, text: changedTitle},
		{name: "API forbidden (scope or fence)", setup: func(_ testServer, p *fakePatcher) {
			p.err = apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, "team-a", errors.New("scopes do not allow it"))
		}, form: labelForm("1", formTeam, "team-a", formLevel, "gold"), code: http.StatusForbidden, text: "refused"},
		{name: "API invalid (fence)", setup: func(_ testServer, p *fakePatcher) {
			p.err = apierrors.NewInvalid(schema.GroupKind{Kind: "Namespace"}, "team-a", nil)
		}, form: labelForm("1", formTeam, "team-a", formLevel, "gold"), code: http.StatusUnprocessableEntity},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, p := newLabelServer(t)
			if tt.setup != nil {
				tt.setup(s, p)
			}
			path := tt.path
			if path == "" {
				path = "/admin/namespaces/team-a"
			}
			rec := s.adminPost(t, path, "root", tt.form, true)
			if rec.Code != tt.code || !strings.Contains(rec.Body.String(), tt.text) {
				t.Fatalf("%d %s, want %d with %q", rec.Code, rec.Body.String(), tt.code, tt.text)
			}
			if p.err == nil && len(p.made()) != 0 {
				t.Errorf("refused, yet patched: %+v", p.made())
			}
			// The administrator's token is never in a refusal or a log line.
			if strings.Contains(rec.Body.String(), tokenRoot) || strings.Contains(s.logs.String(), tokenRoot) {
				t.Error("the token is in the refusal page or the log")
			}
			if len(s.kube.recorded) != 0 {
				t.Errorf("refused, yet recorded %+v", s.kube.recorded)
			}
		})
	}
}

func TestAdminNamespacesNotFoundForOthersAndGuarded(t *testing.T) {
	t.Parallel()
	s, p := newLabelServer(t)
	form := labelForm("1", formTeam, "team-a", formLevel, "gold")
	for _, user := range []string{"alice", "mallory"} {
		if rec := s.do("GET", "/admin/namespaces", user); rec.Code != http.StatusNotFound {
			t.Errorf("GET as %s: %d", user, rec.Code)
		}
		if rec := s.adminPost(t, "/admin/namespaces/team-a", user, form, true); rec.Code != http.StatusNotFound {
			t.Errorf("POST as %s: %d", user, rec.Code)
		}
		confirmed := labelForm("1", formTeam, "team-z", formLevel, "gold", formConfirmMove, confirmYes)
		if rec := s.adminPost(t, "/admin/namespaces/team-a", user, confirmed, true); rec.Code != http.StatusNotFound {
			t.Errorf("confirmed POST as %s: %d", user, rec.Code)
		}
	}
	if rec := s.adminPost(t, "/admin/namespaces/team-a", "root", form, false); rec.Code != http.StatusForbidden {
		t.Errorf("without the CSRF token: %d", rec.Code)
	}
	if rec := s.adminPost(t, "/admin/namespaces/team-a", "root", form, true, "Origin", "https://evil.example.com"); rec.Code != http.StatusForbidden {
		t.Errorf("from another origin: %d", rec.Code)
	}
	if len(p.made()) != 0 {
		t.Errorf("patched: %+v", p.made())
	}
}

func TestAdminNamespaceTeamMoveNeedsConfirmation(t *testing.T) {
	t.Parallel()
	s, p := newLabelServer(t)
	s.kube.put(reservedAssignment("team-b", "held", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
	form := labelForm("1", formTeam, "team-z", formLevel, "default")
	rec := s.adminPost(t, "/admin/namespaces/team-b", "root", form, true)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Move namespace team-b from team-b to team-z. Affected requests and reservations / 1 running reservation.") ||
		!strings.Contains(body, "Renewal requires the namespace to return to its original team.") || strings.Contains(body, "Waiting requests do not transfer.") || !strings.Contains(body, `name="`+formConfirmMove+`"`) {
		t.Fatalf("unconfirmed move: %d %s", rec.Code, body)
	}
	if len(p.made()) != 0 {
		t.Fatal("an unconfirmed move was written")
	}
	// The level alone moves no reservation: no confirmation.
	if rec := s.adminPost(t, "/admin/namespaces/team-b", "root", labelForm("1", formTeam, "team-b", formLevel, "gold"), true); rec.Code != http.StatusSeeOther {
		t.Fatalf("level change: %d %s", rec.Code, rec.Body.String())
	}
	form.Set(formConfirmMove, confirmYes)
	if rec := s.adminPost(t, "/admin/namespaces/team-b", "root", form, true); rec.Code != http.StatusSeeOther || len(p.made()) != 2 {
		t.Fatalf("confirmed move: %d, %d patches", rec.Code, len(p.made()))
	}
}

// TestAdminNamespaceTeamMoveCountsWaitingRequests (review L4): a request
// that waits for its GPU waits for the old team once the namespace moved
// ("request a new one"), so the confirmation counts it too, and a namespace
// with only waiting requests is confirmed as well.
func TestAdminNamespaceTeamMoveCountsWaitingRequests(t *testing.T) {
	t.Parallel()
	s, p := newLabelServer(t)
	now := s.clk.Now()
	waiting := reservedAssignment("team-b", "waiting", now.Add(-time.Hour), now.Add(time.Hour))
	waiting.Status.Phase, waiting.Status.Device, waiting.Status.Consumers = v1alpha1.PhasePending, "", nil
	s.kube.put(waiting)
	rec := s.adminPost(t, "/admin/namespaces/team-b", "root", labelForm("1", formTeam, "team-z", formLevel, "default"), true)
	if body := textOf(mainContent(rec.Body.String())); rec.Code != http.StatusOK || !strings.Contains(body, "Move namespace team-b from team-b to team-z. Affected requests and reservations / 1 waiting request.") ||
		!strings.Contains(body, "Waiting requests do not transfer. Return the namespace to its original team and request again.") {
		t.Fatalf("a move with a waiting request: %d %s", rec.Code, body)
	}
	if len(p.made()) != 0 {
		t.Fatal("an unconfirmed move was written")
	}
	s.kube.put(reservedAssignment("team-b", "held", now.Add(-time.Hour), now.Add(time.Hour)))
	rec = s.adminPost(t, "/admin/namespaces/team-b", "root", labelForm("1", formTeam, "team-z", formLevel, "default"), true)
	if body := textOf(mainContent(rec.Body.String())); !strings.Contains(body, "Move namespace team-b from team-b to team-z. Affected requests and reservations / 1 running reservation and 1 waiting request.") {
		t.Errorf("a move with both: %s", body)
	}
}

// TestUserNamespacePatcherSendsTheUserToken: the per-request client carries
// the administrator's token, never the ServiceAccount's (neither its token
// nor its token file), and no impersonation.
// TestUserNamespacePatcherRefusesNoToken: without a token the anonymous
// client would send the patch unauthenticated; it sends nothing.
func TestUserNamespacePatcherRefusesNoToken(t *testing.T) {
	t.Parallel()
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer srv.Close()
	if err := UserNamespacePatcher(&rest.Config{Host: srv.URL})(t.Context(), "", "team-a", []byte(`{}`)); err == nil || called {
		t.Errorf("an empty token: err %v, request sent %v; want an error and no request", err, called)
	}
}

// TestAdminNamespaceMissingFieldIsNoChange: a form without the team or the
// level field leaves that label as it is; only an empty field sent is a
// (refused) removal.
func TestAdminNamespaceMissingFieldIsNoChange(t *testing.T) {
	t.Parallel()
	s, p := newLabelServer(t)
	if rec := s.adminPost(t, "/admin/namespaces/team-a", "root", labelForm("1", formLevel, "gold"), true); rec.Code != http.StatusSeeOther {
		t.Fatalf("level only, no team field: %d %s", rec.Code, rec.Body.String())
	}
	if rec := s.adminPost(t, "/admin/namespaces/team-b", "root", labelForm("1", formTeam, "team-z", formConfirmMove, confirmYes), true); rec.Code != http.StatusSeeOther {
		t.Fatalf("team only, no level field: %d %s", rec.Code, rec.Body.String())
	}
	for _, c := range p.made() {
		if strings.Contains(c.body, "null") {
			t.Errorf("a missing field removed a label: %s", c.body)
		}
	}
}

func TestUserNamespacePatcherSendsTheUserToken(t *testing.T) {
	t.Parallel()
	var got *http.Request
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got, gotBody = r.Clone(r.Context()), string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"team-a"}}`))
	}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("sa-file-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := &rest.Config{Host: srv.URL, BearerToken: "sa-token", BearerTokenFile: file,
		Impersonate: rest.ImpersonationConfig{UserName: "someone"}}
	patch := UserNamespacePatcher(base)
	if err := patch(t.Context(), "user-token", "team-a", []byte(`{"metadata":{}}`)); err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("no request")
	}
	if a := got.Header.Get("Authorization"); a != "Bearer user-token" {
		t.Errorf("Authorization %q, want the user's token", a)
	}
	if got.Method != http.MethodPatch || got.URL.Path != "/api/v1/namespaces/team-a" ||
		got.Header.Get("Content-Type") != "application/merge-patch+json" || gotBody != `{"metadata":{}}` {
		t.Errorf("%s %s %q %q", got.Method, got.URL.Path, got.Header.Get("Content-Type"), gotBody)
	}
	if got.Header.Get("Impersonate-User") != "" {
		t.Error("the request impersonates")
	}
}

// regexp1 returns the first match of expr in s, failing when there is none.
func regexp1(t *testing.T, s, expr string) string {
	t.Helper()
	m := regexp.MustCompile(expr).FindString(s)
	if m == "" {
		t.Fatalf("no match for %s", expr)
	}
	return m
}

// Round 6 of decision 42: removing a team or a level is done with oc by
// design; the page says so before the save (the sentence under the form,
// the Team input that refuses an empty value, the Level label), the banner
// says the right in plain words, and a refused save keeps Namespaces as
// the current section.
func TestAdminNamespacesSayRemovalIsWithOC(t *testing.T) {
	t.Parallel()
	s, _ := newLabelServer(t)
	body := s.do(http.MethodGet, routeAdminTeamsNamespaces, "root").Body.String()
	for _, want := range []string{
		"To remove a team or a level, a cluster administrator uses oc (<code>oc label namespace NAME KEY-</code>).",
		`name="team" value="team-a" list="known-teams" maxlength="63" size="12" placeholder="team name" required title="To remove the team, a cluster administrator uses oc (oc label namespace NAME KEY-); the portal sets or changes it.">`,
		`<label for="level-team-a">Level of team-a (removal with oc)</label>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q:\n%s", want, textOf(mainContent(body)))
		}
	}
	if strings.Contains(body, "needs patch on namespaces") {
		t.Error("the page names the API verb alone")
	}
	version := s.kube.namespaces["team-a"].ResourceVersion
	rec := s.adminPost(t, routeAdminNamespaces+"/team-a", "root", url.Values{formVersion: {version}, formTeam: {""}, formLevel: {"default"}}, true)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `<a href="/admin/teams-namespaces" aria-current="page"`) ||
		!strings.Contains(rec.Body.String(), "is done with oc by a cluster administrator") {
		t.Errorf("a save with an empty team: %d, current section or sentence missing:\n%s", rec.Code, textOf(mainContent(rec.Body.String())))
	}
}

// Round 8 of decision 42: when a label was removed or changed with oc after a
// portal change, the row says so instead of contradicting its trail line.
func TestAdminNamespacesSayChangedOutsideThePortal(t *testing.T) {
	t.Parallel()
	s, _ := newLabelServer(t)
	s.kube.mu.Lock()
	ns := s.kube.namespaces["team-a"]
	ns.Annotations = map[string]string{annotationTrail: `[{"at":"2026-01-01T00:00:00Z","by":"carol","what":"team none → team-a; level none → gold","generation":0}]`}
	s.kube.mu.Unlock()
	body := s.do(http.MethodGet, routeAdminTeamsNamespaces, "root").Body.String()
	row := regexp1(t, body, `(?s)<tr id="ns-team-a">.*?</tr>`)
	if !strings.Contains(row, `changed outside the portal since <time datetime="2026-01-01T00:00:00Z"`) {
		t.Errorf("the row whose level differs from its trail does not say so:\n%s", row)
	}
	s.kube.mu.Lock()
	ns.Annotations[annotationTrail] = `[{"at":"2026-01-01T00:00:00Z","by":"carol","what":"team none → team-a; level none → default","generation":0}]`
	s.kube.mu.Unlock()
	if row := regexp1(t, s.do(http.MethodGet, routeAdminTeamsNamespaces, "root").Body.String(), `(?s)<tr id="ns-team-a">.*?</tr>`); strings.Contains(row, "changed outside the portal") {
		t.Errorf("a row whose labels match its trail says it changed outside:\n%s", row)
	}
}

// TestLabelEditNamesNoLevelsWhenNoneAreConfigured (C3-4, decision 58): the
// refusal of an unknown level never ends on an empty list.
func TestLabelEditNamesNoLevelsWhenNoneAreConfigured(t *testing.T) {
	t.Parallel()
	_, msg := readLabelEdit(teams.Keys{Level: "tier"}, teams.Levels{}, map[string]string{}, url.Values{formLevel: {"gold"}})
	if !strings.Contains(msg, "configured levels (none)") {
		t.Errorf("message = %q", msg)
	}
}

// TestNamespaceRowsExplainDisabledControls (F18): for an administrator
// without the patch right on a namespace, the row says why Team, Level and
// Save are off, and the controls point at that sentence through the fieldset.
func TestNamespaceRowsExplainDisabledControls(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t) // no patch right on namespaces
	body := s.do(http.MethodGet, routeAdminTeamsNamespaces, "root").Body.String()
	if !strings.Contains(body, `<fieldset disabled aria-describedby="ro-team-a">`) || !strings.Contains(body, `<p class="muted" id="ro-team-a">You cannot change this namespace. Ask a cluster administrator.`) ||
		strings.Count(body, `aria-describedby="ro-team-a"`) != 1 {
		t.Errorf("a namespace row without the patch right does not explain its disabled controls:\n%s", body)
	}
	// A writable row says nothing of the kind.
	w, _ := newLabelServer(t)
	if body := w.do(http.MethodGet, routeAdminTeamsNamespaces, "root").Body.String(); strings.Contains(body, `id="ro-team-a"`) {
		t.Error("a writable namespace row shows the reason")
	}
}
