//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The three policies whose literal variable teamLabel must agree with the
// policy parameters (preflight check 15, and the controller's own agreement
// checks, depend on all four).
var teamLabelPolicies = []string{"gpureservation-team-policy", "controller-restrictions-pods", "controller-restrictions-claims"}

// teamLabelState is the team label key as the four places hold it.
type teamLabelState struct {
	param    string
	literals map[string]string // policy name -> expression of the variable teamLabel
}

// readTeamLabel reads the four places.
func readTeamLabel(t *testing.T) teamLabelState {
	t.Helper()
	st := teamLabelState{param: teamKey(t), literals: map[string]string{}}
	for _, name := range teamLabelPolicies {
		var p admissionregistrationv1.ValidatingAdmissionPolicy
		if err := k8sClient.Get(opCtx(t), client.ObjectKey{Name: name}, &p); err != nil {
			t.Fatalf("read policy %s: %v", name, err)
		}
		i := teamLabelVariable(p.Spec.Variables)
		if i < 0 {
			t.Fatalf("policy %s has no variable teamLabel", name)
		}
		st.literals[name] = p.Spec.Variables[i].Expression
	}
	return st
}

func teamLabelVariable(vars []admissionregistrationv1.Variable) int {
	return slices.IndexFunc(vars, func(v admissionregistrationv1.Variable) bool { return v.Name == "teamLabel" })
}

// writeTeamLabel sets the parameter and the three literals, as the cluster
// administrator does, to repair a simulated cluster. It reports the first failure
// and goes on, so that it writes as many places as it can.
func writeTeamLabel(t *testing.T, st teamLabelState) error {
	t.Helper()
	var first error
	keep := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}
	cm := &corev1.ConfigMap{}
	cm.Namespace, cm.Name = policyNamespace, policyParams
	body := fmt.Sprintf(`{"data":{"teamLabel":%q}}`, st.param)
	keep(k8sClient.Patch(opCtx(t), cm, client.RawPatch(types.MergePatchType, []byte(body))))
	for name, expr := range st.literals {
		// A read and an update: the variables are a list, and the VAP
		// controller writes the status beside, so a conflict re-reads and
		// tries again (a gate saw the restore fail on one).
		keep(retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			var p admissionregistrationv1.ValidatingAdmissionPolicy
			if err := k8sClient.Get(opCtx(t), client.ObjectKey{Name: name}, &p); err != nil {
				return err
			}
			i := teamLabelVariable(p.Spec.Variables)
			if i < 0 {
				return fmt.Errorf("policy %s has no variable teamLabel", name)
			}
			p.Spec.Variables[i].Expression = expr
			return k8sClient.Update(opCtx(t), &p)
		}))
	}
	return first
}

// setTeamLiteral sets the variable teamLabel of a policy until the test ends, as the
// cluster administrator does; the policy's other variables stay as they are.
func setTeamLiteral(t *testing.T, policy, expression string) {
	t.Helper()
	obj := &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: policy}}
	if err := changeShared(k8sClient, atEnd(t), identified(t, obj), !card.real, func(live *unstructured.Unstructured) map[string]any {
		vars, _, _ := unstructured.NestedSlice(live.Object, "spec", "variables") // a copy
		for _, v := range vars {
			if m, ok := v.(map[string]any); ok && m["name"] == "teamLabel" {
				m["expression"] = expression
				return map[string]any{"spec": map[string]any{"variables": vars}}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("change the team label key: %v", err)
	}
}

// literalFor is the CEL literal of a key, as the policies write it.
func literalFor(key string) string { return `"` + key + `"` }

// restoreLeftoverTeamLabel puts the default key back in the four places when
// one still holds a candidate key: a run killed or timed out never ran its
// cleanup, and the cluster would otherwise keep a key no namespace carries,
// refusing every new reservation. It runs before the scenario reads the
// key to restore, which must not be the leftover. On a real card it writes nothing:
// what is left there is refused, as at the start of the run.
func restoreLeftoverTeamLabel(t *testing.T) {
	t.Helper()
	st := readTeamLabel(t)
	if card.real {
		if left := teamLabelLeft(st.param, st.literals); len(left) > 0 {
			t.Fatalf("the four places of the team label key do not agree on one of the cluster's: %v; nothing was changed", left)
		}
		return
	}
	left := strings.HasPrefix(st.param, candidateKeyPrefix)
	for _, expr := range st.literals {
		left = left || strings.Contains(expr, candidateKeyPrefix)
	}
	if !left {
		return
	}
	t.Logf("a candidate team label key was left by an earlier run (parameter %q); restoring the default %q", st.param, teams.DefaultTeamKey)
	def := teamLabelState{param: teams.DefaultTeamKey, literals: map[string]string{}}
	for _, name := range teamLabelPolicies {
		def.literals[name] = literalFor(teams.DefaultTeamKey)
	}
	if err := writeTeamLabel(t, def); err != nil {
		t.Fatalf("restore the default team label key: %v", err)
	}
}

// sectionOf returns the text of the section with this id of a portal page.
func sectionOf(t *testing.T, body, id string) string {
	t.Helper()
	m := regexp.MustCompile(`(?s)<section[^>]* id="` + id + `".*?</section>`).FindString(body)
	if m == "" {
		t.Fatalf("no section %q in the page", id)
	}
	return html.UnescapeString(m)
}

// teamObject creates a GPUTeam for a team value, deleted with the test. The
// object is named after the value: the CRD requires it when the value is a
// valid name, as the test's values are.
func teamObject(t *testing.T, team string) {
	t.Helper()
	own(t, &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: team}, Spec: v1alpha1.GPUTeamSpec{Team: team, Enabled: true}})
}

// gpuTeamNamespaces polls until the GPUTeam lists exactly these namespaces.
func gpuTeamNamespaces(t *testing.T, name string, want ...string) {
	t.Helper()
	want = slices.Clone(want)
	slices.Sort(want)
	poll(t, 2*time.Minute, "GPUTeam "+name+" lists "+strings.Join(want, ","), func(ctx context.Context) (bool, string) {
		var got v1alpha1.GPUTeam
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &got); err != nil {
			return false, err.Error()
		}
		return slices.Equal(got.Status.Namespaces, want) && int(got.Status.NamespaceCount) == len(want), "status " + strings.Join(got.Status.Namespaces, ",")
	})
}

// TestTeamLabelKeyChange: the Settings preview is right for two namespaces of
// one team and one reservation; then, as the cluster administrator, the key
// is changed in the parameters and in the three CEL literals. GPUTeam status
// follows, the reservation stays Reserved and turns TeamAccess=False, and the
// cleanup restores the four values, so a failing scenario leaves the cluster
// as it was.
func TestTeamLabelKeyChange(t *testing.T) {
	requireChange(t, "teamLabel")
	requireAssignmentAPI(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)

	restoreLeftoverTeamLabel(t)
	suffix := strings.TrimPrefix(newTestNamespace(t, "kc"), "kc-")
	team := "e2e-kc-" + suffix
	one, two := newTestNamespace(t, "kc-one"), newTestNamespace(t, "kc-two")
	joinTeam(t, one, team)
	joinTeam(t, two, team)
	grantEdit(t, one)
	teamObject(t, team)

	ga := newAssignment(one, "keychange")
	ga.Spec.Requester = testUser
	if err := userClient(t).Create(opCtx(t), ga); err != nil {
		t.Fatalf("create a GPUReservation as %s: %v", testUser, err)
	}
	t.Cleanup(func() { deleteAssignment(t, ga) })
	waitForAssignment(t, ga, 3*time.Minute, "phase Reserved, TeamAccess=True", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && teamAccess(g, metav1.ConditionTrue, v1alpha1.ReasonTeamMember) && g.Status.Team == team
	})
	gpuTeamNamespaces(t, team, one, two)

	// The candidate key puts the two namespaces in two other teams.
	candidate := candidateKeyPrefix + suffix
	alpha, beta := "alpha-"+suffix, "beta-"+suffix
	labelNS(t, one, map[string]string{candidate: alpha})
	labelNS(t, two, map[string]string{candidate: beta})
	teamObject(t, alpha)

	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)
	path := "/admin/settings/preview?team=" + candidate + "&org="
	var body string
	poll(t, 2*time.Minute, "the preview under "+candidate, func(context.Context) (bool, string) {
		code, _, b, err := portalDo(admin, http.MethodGet, host, path, nil)
		body = string(b)
		return err == nil && code == http.StatusOK && strings.Contains(body, one), fmt.Sprintf("status %d %v", code, err)
	})
	moved := sectionOf(t, body, "moved")
	for _, want := range []string{one, two, team, alpha, beta} {
		if !strings.Contains(moved, want) {
			t.Errorf("the namespaces that change team lack %q: %s", want, moved)
		}
	}
	for _, id := range []string{"lost", "gained", "org-change"} {
		if s := sectionOf(t, body, id); strings.Contains(s, one) || strings.Contains(s, two) {
			t.Errorf("section %s holds a namespace that only changes team: %s", id, s)
		}
	}
	// Under the candidate key exactly the two namespaces have a team.
	if effect := sectionOf(t, body, "effect"); !regexp.MustCompile(`<dt>Teams with a namespace</dt>\s*<dd>2</dd>`).MatchString(effect) ||
		!regexp.MustCompile(`<dt>Namespaces with a team</dt>\s*<dd>2</dd>`).MatchString(effect) {
		t.Errorf("the counts under the candidate key are not 2 teams and 2 namespaces: %s", effect)
	}
	if orphans := sectionOf(t, body, "orphans"); !strings.Contains(orphans, team) || strings.Contains(orphans, alpha) {
		t.Errorf("the GPUTeam that would match nothing: %s", orphans)
	}
	if flagged := sectionOf(t, body, "flagged"); !strings.Contains(flagged, one) || !strings.Contains(flagged, ga.Name) ||
		!strings.Contains(flagged, v1alpha1.ReasonTeamChanged) || strings.Contains(flagged, two) {
		t.Errorf("the reservations that would lose team access: %s", flagged)
	}
	if text := html.UnescapeString(body); !strings.Contains(text, `oc patch opengpuaas cluster --type merge -p '{"spec":{"teamLabel":"`+candidate+`","organisationLabel":""}}'`) ||
		!strings.Contains(text, "teamLabel: "+candidate) {
		t.Error("the preview does not end with the exact change")
	}

	// Registered before the first mutation, so it runs after what puts each of the
	// four values back: whatever fails below, the reservation recovers.
	t.Cleanup(func() {
		waitForAssignment(t, ga, 3*time.Minute, "TeamAccess=True again after the restore", func(g *v1alpha1.GPUReservation) bool {
			return teamAccess(g, metav1.ConditionTrue, v1alpha1.ReasonTeamMember)
		})
		gpuTeamNamespaces(t, team, one, two)
	})
	setParam(t, "teamLabel", candidate)
	for _, name := range teamLabelPolicies {
		setTeamLiteral(t, name, literalFor(candidate))
	}

	gpuTeamNamespaces(t, team)
	gpuTeamNamespaces(t, alpha, one)
	got := waitForAssignment(t, ga, 3*time.Minute, "TeamAccess=False after the key change", func(g *v1alpha1.GPUReservation) bool {
		return teamAccess(g, metav1.ConditionFalse, v1alpha1.ReasonTeamChanged) || teamAccess(g, metav1.ConditionFalse, v1alpha1.ReasonNoTeamLabel)
	})
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Team != team {
		t.Errorf("after the key change: phase=%s team=%q, want Reserved and team %q kept", got.Status.Phase, got.Status.Team, team)
	}
}

// TestTeammatesNotShown (F9 wording, owner Q5: the teammates table is gone):
// alice edits ns1 of a team; on My reservations its card names the team, and
// nothing of ns2 of the team, which she has no role in: neither its name nor
// its reservation.
func TestTeammatesNotShown(t *testing.T) {
	requireAssignmentAPI(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)

	suffix := strings.TrimPrefix(newTestNamespace(t, "tm"), "tm-")
	team := "e2e-tm-" + suffix
	one, two := newTestNamespace(t, "tm-one"), newTestNamespace(t, "tm-two")
	joinTeam(t, one, team)
	joinTeam(t, two, team)
	grantEdit(t, one)

	secret := "teammate-secret-" + suffix
	ga := newAssignment(two, secret)
	createAssignment(t, ga)
	waitForAssignment(t, ga, 3*time.Minute, "phase Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Device != ""
	})

	session := portalLogin(t, host, tr, oauth, testUser, password)
	chip := `<span class="label">Team ` + team + `</span>`
	var body string
	poll(t, 2*time.Minute, "My reservations names the team of "+one, func(context.Context) (bool, string) {
		code, _, b, err := portalDo(session, http.MethodGet, host, "/namespaces", nil)
		body = string(b)
		return err == nil && code == http.StatusOK && strings.Contains(body, chip), fmt.Sprintf("status %d %v", code, err)
	})
	if strings.Contains(body, secret) {
		t.Errorf("My reservations shows the name %s of a reservation in a teammate's namespace", secret)
	}
	// The name as a whole word, so another name that contains it does not
	// count (review L4).
	if regexp.MustCompile(`(^|[^a-z0-9-])` + regexp.QuoteMeta(two) + `($|[^a-z0-9-])`).MatchString(body) {
		t.Errorf("My reservations shows %s, a teammate's namespace alice has no role in", two)
	}
}
