package portal

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/teams"
)

func TestTeamKeys(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	ctx := context.Background()
	s.kube.params.Data[teams.ParamTeamLabel], s.kube.params.Data[teams.ParamOrgLabel] = "example.com/squad", "example.com/division"
	if got, err := s.srv.teamKeys(ctx); err != nil || got != (teams.Keys{Team: "example.com/squad", Org: "example.com/division"}) {
		t.Errorf("from the parameters: %+v %v", got, err)
	}
	s.kube.params.Data[teams.ParamTeamLabel] = "bad key!"
	if got, err := s.srv.teamKeys(ctx); err == nil {
		t.Errorf("an invalid key read as %+v", got)
	}
	s.kube.params = nil
	if got, err := s.srv.teamKeys(ctx); err == nil {
		t.Errorf("a missing ConfigMap read as %+v", got)
	}
	s.srv.cfg.PolicyParams = types.NamespacedName{}
	if got, err := s.srv.teamKeys(ctx); err != nil || got != (teams.Keys{Team: teams.DefaultTeamKey}) {
		t.Errorf("no parameters: %+v %v, want the default key", got, err)
	}
}

// TestNamespacesListByTeamKey: the namespaces offered are those that carry
// the team key with a non-empty value; the listing follows the key in force,
// and a cached answer for one key is not served for another.
func TestNamespacesListByTeamKey(t *testing.T) {
	t.Parallel()
	reader := &fakeReader{namespaces: []corev1.Namespace{
		namespace("a", teamed("vision")),
		namespace("b", map[string]string{teams.DefaultTeamKey: ""}),
		namespace("c", map[string]string{"example.com/squad": "speech"}),
		namespace("d", teamed("speech")),
		namespace("e", nil),
	}}
	sar := &fakeSAR{}
	for _, ns := range []string{"a", "b", "c", "d", "e"} {
		sar.rules = append(sar.rules, rule{"alice", "create", "", "pods", "", ns})
	}
	key := teams.DefaultTeamKey
	keys := func(context.Context) (teams.Keys, error) { return teams.Keys{Team: key}, nil }
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, time.Second, nil), keys, 2, time.Minute, time.Second, nil)
	names := func() []string {
		t.Helper()
		list, err := n.UserNamespaces(context.Background(), alice)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, ns := range list {
			out = append(out, ns.Name)
		}
		return out
	}
	if got := names(); !slices.Equal(got, []string{"a", "d"}) {
		t.Errorf("by the default key: %v, want [a d]", got)
	}
	key = "example.com/squad"
	if got := names(); !slices.Equal(got, []string{"c"}) {
		t.Errorf("by the new key: %v, want [c]", got)
	}
}

// TestNamespacesKeysUnreadable: without readable keys no namespace is
// offered: the listing fails instead of guessing.
func TestNamespacesKeysUnreadable(t *testing.T) {
	t.Parallel()
	reader, sar := fixture()
	broken := func(context.Context) (teams.Keys, error) { return teams.Keys{}, context.DeadlineExceeded }
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, time.Second, nil), broken, 2, time.Minute, time.Second, nil)
	if list, err := n.UserNamespaces(context.Background(), alice); err == nil {
		t.Errorf("unreadable keys listed %v", list)
	}
}

// TestAssignRefusedForTeamSwitchedOff: a team switched off by a GPUTeam
// takes no new assignment and no renewal; a release stays possible.
func TestAssignRefusedForTeamSwitchedOff(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	long := idleAssignment(s, "team-b", "long")
	s.kube.gpuTeams = []v1alpha1.GPUTeam{{ObjectMeta: metav1.ObjectMeta{Name: "team-b"}, Spec: v1alpha1.GPUTeamSpec{Team: "team-b", Enabled: false}}}

	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), textTeamDisabled("team-b")) {
		t.Errorf("assign: %d %s", rec.Code, rec.Body.String())
	}
	rec = s.postForm(t, "/namespaces/team-b/assignments/long/renew", "alice", renewForm(long, "2h"), true)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), textTeamDisabled("team-b")) {
		t.Errorf("renew: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.kube.created) != 0 || len(s.kube.patches) != 0 {
		t.Fatal("a refused write was made")
	}
	rec = s.postForm(t, "/namespaces/team-b/assignments/long/release", "alice", releaseForm(long), true)
	if rec.Code != http.StatusSeeOther {
		t.Errorf("release with the team off: %d %s", rec.Code, rec.Body.String())
	}
}

// TestReleaseWithoutTeam: a release stays possible after the namespace lost
// its team label.
func TestReleaseWithoutTeam(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	long := idleAssignment(s, "team-b", "long")
	s.kube.namespaces["team-b"].Labels = nil
	if rec := s.postForm(t, "/namespaces/team-b/assignments/long/release", "alice", releaseForm(long), true); rec.Code != http.StatusSeeOther {
		t.Errorf("release without a team: %d %s", rec.Code, rec.Body.String())
	}
}

// TestRefusalTexts pins the two team refusals: they name the key or the
// team and say who acts.
func TestRefusalTexts(t *testing.T) {
	t.Parallel()
	if got, want := textNoTeam("lab", "example.com/team"), "Namespace lab has no team (label example.com/team), so it cannot get GPUs. Ask your cluster administrator to set the label."; got != want {
		t.Errorf("textNoTeam = %q, want %q", got, want)
	}
	if got, want := textTeamDisabled("vision"), "Team vision is switched off by an administrator: it takes no new GPU and no renewal. Ask an administrator to switch it on."; got != want {
		t.Errorf("textTeamDisabled = %q, want %q", got, want)
	}
}

// TestNoOrganisationTextWithKeyOff: with the organisation key off (the
// default), no page names organisations.
func TestNoOrganisationTextWithKeyOff(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	gone := reservedAssignment("team-b", "moved", now.Add(-time.Hour), now.Add(5*time.Hour))
	gone.Status.Team = "team-x"
	gone.Status.Conditions = append(gone.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionTeamAccess, Status: "False",
		Reason: v1alpha1.ReasonTeamChanged, Message: "namespace team-b moved from team team-x to team team-b"})
	s.kube.put(gone)
	for _, p := range []struct{ path, user string }{
		{"/namespaces", "alice"}, {"/assign?namespace=team-b", "alice"}, {"/help", "alice"},
		{"/admin", "root"}, {"/admin/quotas?all=1", "root"},
	} {
		rec := s.do("GET", p.path, p.user)
		if rec.Code != 200 {
			t.Errorf("GET %s: %d", p.path, rec.Code)
			continue
		}
		body := strings.ToLower(rec.Body.String())
		for _, bad := range []string{"organisation", "organization"} {
			if strings.Contains(body, bad) {
				t.Errorf("GET %s names %q with the organisation key off", p.path, bad)
			}
		}
	}
}

// TestAdminTeamAccessColumn: an assignment moved to another team shows both
// teams and its end; Renew is hidden.
func TestAdminTeamAccessColumn(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	moved := reservedAssignment("team-b", "moved", now.Add(-time.Hour), now.Add(5*time.Hour))
	moved.Status.Team = "team-x"
	moved.Status.Conditions = append(moved.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionTeamAccess, Status: "False",
		Reason: v1alpha1.ReasonTeamChanged, Message: "moved"})
	s.kube.put(moved)
	body := s.do("GET", "/admin", "root").Body.String()
	for _, want := range []string{
		"moved from team team-x to team team-b, until " + moved.Status.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC"),
		"<code>oc label namespace team-b " + teams.DefaultTeamKey + "=team-x</code>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	if strings.Contains(body, `action="/admin/assignments/team-b/moved/renew"`) {
		t.Error("Renew offered for an assignment without team access")
	}
}

// TestAdminRenewTeamRefusals: the Admin view's Renew refuses as a user's
// renewal does (checkNamespace): no team 403, team switched off 403,
// unreadable key 503.
func TestAdminRenewTeamRefusals(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "first", now.Add(-time.Hour), now.Add(5*time.Hour)))
	path := "/admin/assignments/team-b/first/renew"

	s.kube.gpuTeams = []v1alpha1.GPUTeam{{ObjectMeta: metav1.ObjectMeta{Name: "team-b"}, Spec: v1alpha1.GPUTeamSpec{Team: "team-b", Enabled: false}}}
	if rec := s.adminPost(t, path, "root", renewForm(s.kube.get("team-b", "first"), "24h"), true); rec.Code != http.StatusForbidden ||
		!strings.Contains(rec.Body.String(), textTeamDisabled("team-b")) {
		t.Errorf("renew with the team off: %d %s", rec.Code, rec.Body.String())
	}
	s.kube.gpuTeams = nil
	s.kube.params = nil
	if rec := s.adminPost(t, path, "root", renewForm(s.kube.get("team-b", "first"), "24h"), true); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("renew with the key unreadable: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.kube.patches) != 0 {
		t.Fatalf("a refused renewal was written: %v", s.kube.patches)
	}
}

// TestAdminTeamDisabledHint: for a team switched off the Admin view says to
// switch its GPUTeam on, not to label the namespace.
func TestAdminTeamDisabledHint(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	off := reservedAssignment("team-b", "off", now.Add(-time.Hour), now.Add(5*time.Hour))
	off.Status.Team = "team-b"
	off.Status.Conditions = append(off.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionTeamAccess, Status: "False",
		Reason: v1alpha1.ReasonTeamDisabled, Message: "off"})
	s.kube.put(off)
	body := s.do("GET", "/admin", "root").Body.String()
	if !strings.Contains(body, "switches the GPUTeam of team team-b on") {
		t.Error("no GPUTeam hint for a team switched off")
	}
	if strings.Contains(body, "oc label namespace team-b") {
		t.Error("a label hint for a team switched off")
	}
}

// TestAdminPageReadsParamsOnce: the Admin view reads the policy parameters
// once per request, for the keys and the maximum durations alike.
func TestAdminPageReadsParamsOnce(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-a", "first", now.Add(-time.Hour), now.Add(5*time.Hour)))
	s.kube.mu.Lock()
	s.kube.paramGets = 0
	s.kube.mu.Unlock()
	if rec := s.do("GET", "/admin", "root"); rec.Code != http.StatusOK {
		t.Fatalf("GET /admin: %d", rec.Code)
	}
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	if s.kube.paramGets != 1 {
		t.Errorf("the parameters were read %d times", s.kube.paramGets)
	}
}

// TestServerGivesNamespacesItsKeys: a namespace finder made without keys
// gets the server's, read from the policy parameters.
func TestServerGivesNamespacesItsKeys(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	reader := &fakeReader{namespaces: []corev1.Namespace{
		namespace("a", teamed("vision")),
		namespace("c", map[string]string{"example.com/squad": "speech"}),
	}}
	sar := &fakeSAR{rules: []rule{{"alice", "create", "", "pods", "", "a"}, {"alice", "create", "", "pods", "", "c"}}}
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, time.Second, nil), nil, 2, time.Minute, time.Second, nil)
	s.kube.params.Data[teams.ParamTeamLabel] = "example.com/squad"
	if _, err := NewServer(s.srv.cfg, s.srv.authn, s.srv.checker, n, s.srv.csrf, s.srv.inventory, s.kube, s.srv.log); err != nil {
		t.Fatal(err)
	}
	list, err := n.UserNamespaces(context.Background(), alice)
	if err != nil || len(list) != 1 || list[0].Name != "c" {
		t.Errorf("listed %v %v, want [c]", list, err)
	}
}

// TestNamespacesCachedThroughKeyReadError: a cached listing is still served
// when the keys cannot be read a moment later; a fresh listing is not.
func TestNamespacesCachedThroughKeyReadError(t *testing.T) {
	t.Parallel()
	reader, sar := fixture()
	var broken bool
	keys := func(context.Context) (teams.Keys, error) {
		if broken {
			return teams.Keys{}, context.DeadlineExceeded
		}
		return teams.Keys{Team: teams.DefaultTeamKey}, nil
	}
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, time.Second, nil), keys, 2, time.Minute, time.Second, nil)
	first, err := n.UserNamespaces(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	broken = true
	if got, err := n.UserNamespaces(context.Background(), alice); err != nil || !slices.Equal(got, first) {
		t.Errorf("cached listing with the keys unreadable: %v %v, want %v", got, err, first)
	}
	if _, err := n.UserNamespacesFresh(context.Background(), alice); !errors.Is(err, ErrIncomplete) {
		t.Errorf("fresh listing with the keys unreadable: %v", err)
	}
}

// TestAdminQuotasKeysUnreadable: when the team label key cannot be read the
// quotas page says so, shows every namespace with its team unknown (not "No
// team"), and offers no label hint.
func TestAdminQuotasKeysUnreadable(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.kube.params = nil
	body := s.do("GET", "/admin/quotas", "root").Body.String()
	for _, want := range []string{"The team label key cannot be read now", "Team unknown", "Every namespace is shown", `id="team-a"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	for _, bad := range []string{"No team", "oc label namespace"} {
		if strings.Contains(body, bad) {
			t.Errorf("the page shows %q with the key unreadable", bad)
		}
	}
}

// TestRenewRefusedAfterTeamChanged: a user's Renew of an assignment moved to
// another (enabled) team gets the portal's refusal, as the Admin view's
// does, not a write the API refuses.
func TestRenewRefusedAfterTeamChanged(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	moved := reservedAssignment("team-b", "moved", now.Add(-time.Hour), now.Add(5*time.Hour))
	moved.Status.Consumers = nil
	moved.Status.Team = "team-x"
	moved.Status.Conditions = append(moved.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionTeamAccess, Status: "False",
		Reason: v1alpha1.ReasonTeamChanged, Message: "moved"})
	s.kube.put(moved)
	rec := s.postForm(t, "/namespaces/team-b/assignments/moved/renew", "alice", renewForm(s.kube.get("team-b", "moved"), "24h"), true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "lost its GPU access (moved from team team-x to another team)") {
		t.Errorf("renew after a move: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.kube.patches) != 0 {
		t.Fatalf("a refused renewal was written: %v", s.kube.patches)
	}
}

// TestAdminProblemsAdd: an unreadable key adds its message to a bad filter's,
// it does not replace it.
func TestAdminProblemsAdd(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.kube.params = nil
	body := s.do("GET", "/admin?phase=Bogus", "root").Body.String()
	for _, want := range []string{"The phase filter is not a phase; it is ignored.", "The team label key cannot be read now"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
}

// TestNamespacesKeysReadOncePerTTL: the server's keys for the namespace
// listings are read once per access cache TTL, so a cached listing costs no
// read of the policy parameters.
func TestNamespacesKeysReadOncePerTTL(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	reader := &fakeReader{namespaces: []corev1.Namespace{namespace("a", teamed("vision"))}}
	sar := &fakeSAR{rules: []rule{{"alice", "create", "", "pods", "", "a"}}}
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, time.Second, nil), nil, 2, time.Minute, time.Second, nil)
	if _, err := NewServer(s.srv.cfg, s.srv.authn, s.srv.checker, n, s.srv.csrf, s.srv.inventory, s.kube, s.srv.log); err != nil {
		t.Fatal(err)
	}
	s.kube.mu.Lock()
	s.kube.paramGets = 0
	s.kube.mu.Unlock()
	for range 3 {
		if _, err := n.UserNamespaces(context.Background(), alice); err != nil {
			t.Fatal(err)
		}
	}
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	if s.kube.paramGets != 1 {
		t.Errorf("three listings read the parameters %d times, want once", s.kube.paramGets)
	}
}

// TestTeamAccessUnknownNotice: while the team access cannot be checked
// (TeamAccess Unknown), Renew is hidden and a short notice says why.
func TestTeamAccessUnknownNotice(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	held := reservedAssignment("team-b", "held", now.Add(-time.Hour), now.Add(5*time.Hour))
	held.Status.Conditions = append(held.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionTeamAccess, Status: "Unknown",
		Reason: v1alpha1.ReasonSettingsUnreadable, Message: "unreadable"})
	s.kube.put(held)
	body := s.do("GET", "/namespaces", "alice").Body.String()
	if !strings.Contains(body, "team access cannot be checked now; renewal held") {
		t.Error("no notice for a team access that cannot be checked")
	}
	if strings.Contains(body, `action="/namespaces/team-b/assignments/held/renew"`) {
		t.Error("Renew offered while the team access cannot be checked")
	}
}

// TestNamespacesWithoutKeys: a finder made without keys and not given the
// server's lists nothing: an error wrapping ErrIncomplete, not a panic.
func TestNamespacesWithoutKeys(t *testing.T) {
	t.Parallel()
	reader, sar := fixture()
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, time.Second, nil), nil, 2, time.Minute, time.Second, nil)
	if list, err := n.UserNamespaces(context.Background(), alice); !errors.Is(err, ErrIncomplete) {
		t.Errorf("listed %v %v without keys, want ErrIncomplete", list, err)
	}
}
