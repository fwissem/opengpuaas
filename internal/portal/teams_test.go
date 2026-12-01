package portal

import (
	"context"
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
	params := types.NamespacedName{Namespace: "opengpuaas", Name: "opengpuaas-policy-params"}
	k := newFakeKube()
	if got, err := TeamKeys(k, types.NamespacedName{})(context.Background()); err != nil || got != (teams.Keys{Team: teams.DefaultTeamKey}) {
		t.Errorf("no parameters: %+v %v, want the default key", got, err)
	}
	k.params.Data[teams.ParamTeamLabel], k.params.Data[teams.ParamOrgLabel] = "example.com/squad", "example.com/division"
	if got, err := TeamKeys(k, params)(context.Background()); err != nil || got != (teams.Keys{Team: "example.com/squad", Org: "example.com/division"}) {
		t.Errorf("from the parameters: %+v %v", got, err)
	}
	k.params.Data[teams.ParamTeamLabel] = "bad key!"
	if got, err := TeamKeys(k, params)(context.Background()); err == nil {
		t.Errorf("an invalid key read as %+v", got)
	}
	k.params = nil
	if got, err := TeamKeys(k, params)(context.Background()); err == nil {
		t.Errorf("a missing ConfigMap read as %+v", got)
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
