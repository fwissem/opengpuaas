//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// textOfHTML is the text of an HTML fragment, white space collapsed.
func textOfHTML(fragment string) string {
	text := regexp.MustCompile(`<[^>]*>`).ReplaceAllString(fragment, " ")
	return strings.Join(strings.Fields(html.UnescapeString(text)), " ")
}

// TestPortalShowsTeamQuota checks that alice, through the portal, sees what
// her team may still hold: a team quota of 40Gi on the first pool with 20Gi
// reserved shows 20Gi remaining on My reservations and on the Assign form, and
// the second pool, switched off for her team, is listed but cannot be chosen.
func TestPortalShowsTeamQuota(t *testing.T) {
	requireAssignmentAPI(t)
	pools := paramPools(t, policyParameters(t))
	// The one pool of a real card is first open to her team, then switched off
	// for it.
	need := min(2, len(card.pools()))
	if len(pools) < need {
		t.Fatalf("needs %d pools, the policies allow %v", need, pools)
	}
	open, off := pools[0], pools[need-1]
	limit := card.first.times(2)
	limitGB, sliceGB := gbLabel(limit), gbLabel(card.first.slice)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	alice := userClient(t)

	team := newTeam(t, "e2e-portal-team")
	mine := newTestNamespace(t, "e2e-portal-quota")
	labelTeam(t, mine, team)
	grantEdit(t, mine)
	switchedOff := v1alpha1.TeamPool{Pool: off, Access: v1alpha1.PoolAccessOff}
	teamPools := []v1alpha1.TeamPool{quotaPool(open, limit)}
	if off != open {
		teamPools = append(teamPools, switchedOff)
	}
	setTeamPools(t, team, teamPools...)

	ga := newAssignment(mine, "holds-20gi")
	createAs(t, alice, ga)
	waitForAssignment(t, ga, 3*time.Minute, "alice's assignment Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})

	session := portalLogin(t, host, tr, oauth, testUser, password)
	row := func(body, pool string) string {
		return textOfHTML(regexp.MustCompile(`(?s)<tr id="quota-` + regexp.QuoteMeta(mine+"-"+pool) + `">.*?</tr>`).FindString(body))
	}

	// My reservations, once the access reviews and listings cached before the
	// role binding have expired and the portal's snapshot has the assignment.
	var page string
	poll(t, 3*time.Minute, "My reservations shows "+sliceGB+" remaining of the team's "+limitGB+" in "+open, func(context.Context) (bool, string) {
		code, _, b, err := portalDo(session, http.MethodGet, host, "/namespaces", nil)
		if err != nil {
			return false, err.Error()
		}
		page = string(b)
		r := row(page, open)
		// Sizes in GB on the page (decision 37), a no-break space before GB.
		// An open pool says no access words; its Left cell is a figure (F9 wording M18).
		return code == http.StatusOK && !strings.Contains(r, "Switched off") && strings.Contains(textOfHTML(r), limitGB) && strings.Contains(textOfHTML(r), sliceGB),
			fmt.Sprintf("status %d, row %q", code, r)
	})
	if off != open {
		if r := row(page, off); !strings.Contains(r, "Switched off for your team") {
			t.Errorf("the switched-off pool %s on My reservations: %q", off, r)
		}
	}
	if text := textOfHTML(page); !strings.Contains(text, "Team "+team) || !strings.Contains(text, "Team limit") {
		t.Errorf("My reservations does not show the quota of team %s", team)
	}

	// The Assign form's one list (F9 PR 3): the open pool's rows with what is
	// left as a chip, the other one greyed row offering nothing.
	assignForm := func() string {
		code, _, b, err := portalDo(session, http.MethodGet, host, "/assign?namespace="+url.QueryEscape(mine), nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("GET /assign: %d (%v)", code, err)
		}
		return string(b)
	}
	form := assignForm()
	offered := func(pool string) bool {
		return regexp.MustCompile(`<option value="` + regexp.QuoteMeta(pool) + `/[^"]+"( selected)?>`).MatchString(form)
	}
	if !offered(open) {
		t.Errorf("the open pool %s is not selectable", open)
	}
	if !strings.Contains(textOfHTML(form), sliceGB+" left of "+limitGB) {
		t.Errorf("the Assign form does not show the remaining quota; text %.600s", textOfHTML(form))
	}
	if off == open {
		setTeamPools(t, team, switchedOff)
		poll(t, 3*time.Minute, "My reservations shows "+off+" switched off", func(context.Context) (bool, string) {
			code, _, b, err := portalDo(session, http.MethodGet, host, "/namespaces", nil)
			r := row(string(b), off)
			return err == nil && code == http.StatusOK && strings.Contains(r, "Switched off for your team"), fmt.Sprintf("status %d (%v), row %q", code, err, r)
		})
		form = assignForm()
	}
	if offered(off) || !strings.Contains(textOfHTML(form), " - Switched off for your team") {
		t.Errorf("the switched-off pool %s is selectable or not greyed; text %.600s", off, textOfHTML(form))
	}
}

// TestPortalHasNoQuotaWrite proves the portal's ServiceAccount holds no right
// to write a ResourceQuota (the 0.1 Admin view did, behind an admission
// policy): a SubjectAccessReview for every write verb is denied, cluster-wide
// and in a namespace, while its reads of GPUTeams (the control) are allowed,
// and an impersonated dry-run create gets an RBAC refusal.
func TestPortalHasNoQuotaWrite(t *testing.T) {
	t.Parallel()
	portalSA := policyParameters(t)["portalServiceAccount"]
	if portalSA == "" {
		t.Fatal("the policy parameters name no portalServiceAccount")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	review := func(verb, resource, group, namespace string) *authorizationv1.SubjectAccessReview {
		t.Helper()
		sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   portalSA,
			Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + portalNamespace, "system:authenticated"},
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Verb: verb, Resource: resource, Group: group, Namespace: namespace,
			},
		}}
		if err := k8sClient.Create(ctx, sar); err != nil {
			t.Fatalf("SubjectAccessReview %s %s: %v", verb, resource, err)
		}
		return sar
	}
	if !review("list", "gputeams", v1alpha1.GroupVersion.Group, "").Status.Allowed {
		t.Fatal("the portal may not read GPUTeams; the denials below would prove nothing")
	}
	ns := newTestNamespace(t, "e2e-portal-noquota")
	for _, namespace := range []string{"", ns, portalNamespace} {
		for _, verb := range []string{"create", "update", "patch", "delete", "deletecollection"} {
			if sar := review(verb, "resourcequotas", "", namespace); sar.Status.Allowed {
				t.Errorf("the portal may %s resourcequotas in %q: %s", verb, namespace, sar.Status.Reason)
			}
		}
	}
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "portal-probe", Namespace: ns},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceLimitsCPU: resource.MustParse("1")}},
	}
	wantRefusal(t, "as the portal, a dry-run create of a ResourceQuota",
		clientAs(t, portalSA).Create(ctx, quota, client.DryRunAll),
		refusal{messages: []string{`User "` + portalSA + `" cannot create resource "resourcequotas"`}})
}
