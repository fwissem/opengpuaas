//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// annotationTrail is the annotation of the administrators' writes through the
// portal (docs/architecture.md, the trail).
const annotationTrail = "opengpuaas.io/trail"

// portalManager is the portal in an object's managedFields: its program's name.
const portalManager = "portal"

// trailOf reads the trail of an object: the entries the portal appended,
// oldest first.
func trailOf(t *testing.T, obj client.Object) []trailEntry {
	t.Helper()
	entries, err := readTrail(obj.GetAnnotations()[annotationTrail])
	if err != nil {
		t.Fatalf("the trail of %s: %v", obj.GetName(), err)
	}
	return entries
}

// suiteAdmin reports whether user is an administrator of the suite: the one of the
// scenarios, or one of the journeys' (workflowIdentities).
func suiteAdmin(user string) bool {
	return user == adminTestUser || strings.HasPrefix(user, adminTestUser+"-")
}

// restorePool restores the spec of the GPUPool and removes the portal's trail
// when the test ends: the pool is shared by every test. On a real card it does so
// only when nobody but the suite and its administrators changed the pool since.
func restorePool(t *testing.T, pool string) {
	t.Helper()
	parts := func(live *unstructured.Unstructured) map[string]any {
		trail := map[string]any{}
		if raw, ok := live.GetAnnotations()[annotationTrail]; ok {
			trail[annotationTrail] = raw
		}
		return map[string]any{"spec": live.Object["spec"], "metadata": map[string]any{"annotations": trail}}
	}
	ours := func(live, before *unstructured.Unstructured) error {
		if !card.real {
			return nil
		}
		return errors.Join(onlyWriters(live, before, portalManager, filepath.Base(os.Args[0])),
			trailOnlyOf(live.GetAnnotations()[annotationTrail], before.GetAnnotations()[annotationTrail], suiteAdmin))
	}
	if err := keepShared(k8sClient, atEnd(t), identified(t, &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: pool}}), parts, ours); err != nil {
		t.Fatal(err)
	}
}

// portalSave loads the page at path as the administrator, takes the form that
// posts to action, sets the fields (a checkbox is sent as "on" or left out:
// the e2e page reader skips checkboxes), posts it as a browser does and
// wants the redirect to wantLocation.
func portalSave(t *testing.T, admin *http.Client, host, path, action string, set url.Values, checked []string, wantLocation string) {
	t.Helper()
	code, _, body, err := portalDo(admin, http.MethodGet, host, path, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET %s: %d (%v)", path, code, err)
	}
	form := pageForm(t, string(body), action)
	for k, v := range set {
		form.fields[k] = v
	}
	for _, name := range checked {
		form.fields.Set(name, "on")
	}
	code, loc, resp, err := portalPost(admin, host, action, form.fields)
	if err == nil && code == http.StatusOK {
		// A change that reduces something is confirmed first (the rule of 5
		// Dec 2026): the page holds the same form with confirm=yes.
		confirm := pageForm(t, resp, action)
		if confirm.fields.Get("confirm") != "yes" || !strings.Contains(resp, "Cancel") {
			t.Fatalf("POST %s answered a page without the confirmation form; body %.500s", action, resp)
		}
		t.Logf("POST %s asked for confirmation: %s", action, strings.TrimSpace(textOfHTML(regexp.MustCompile(`(?s)<div class="alert[^"]*"[^>]*>.*?</div>`).FindString(resp))))
		code, loc, resp, err = portalPost(admin, host, action, confirm.fields)
	}
	if err != nil || code != http.StatusSeeOther || !strings.HasPrefix(loc, wantLocation) {
		t.Fatalf("POST %s: %d Location %q (%v); body %.500s", action, code, loc, err, resp)
	}
}

// TestPortalAdminTeamsAndPools walks gpu-admin, bound to opengpuaas-admin for
// the time of the test, through the Pools and Teams pages as a browser without
// JavaScript: on the Pools page the quota per team of the first pool is set to
// two slices (40 GB); on the team's page the team's own quota becomes one slice
// (20 GB) and one of its two namespaces is capped at half of it; the pool is switched off for the team and
// on again. Each change is in the spec of the GPUPool or the GPUTeam and in its
// trail, which the page shows, and a reservation over the new limit is refused
// by the controller.
func TestPortalAdminTeamsAndPools(t *testing.T) {
	requireAssignmentAPI(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	pool := firstPool()
	// The forms take whole GB: the GB of two slices, of one slice, and about
	// half a slice, which no request fits in (40, 20 and 10 on the simulated
	// pool).
	twoGB, oneGB := card.first.wholeGB(2), card.first.wholeGB(1)
	halfGB := (oneGB + 1) / 2
	form := func(gb int64) []string { return []string{strconv.FormatInt(gb, 10)} }
	gib := func(gb int64) resource.Quantity { return *resource.NewQuantity(gb<<30, resource.BinarySI) }
	team := newTeam(t, "e2e-ptp")
	nss := teamNamespaces(t, team, 2)
	restorePool(t, pool)
	// The portal creates the team's object on the first save; the cluster
	// administrator removes it, the portal never deletes one.
	atEnd(t)(func() error {
		return deleteIf(k8sClient, &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: team}}, func(live metav1.Object) bool {
			trail := live.GetAnnotations()[annotationTrail]
			return !card.real || trail != "" && trailOnlyOf(trail, "", suiteAdmin) == nil
		})
	})

	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)

	// The Pools page: the quota per team of the first pool is two slices.
	var gp v1alpha1.GPUPool
	if err := k8sClient.Get(opCtx(t), client.ObjectKey{Name: pool}, &gp); err != nil {
		t.Fatal(err)
	}
	var checked []string
	if gp.Spec.SwitchedOn(false) {
		checked = append(checked, "enabled")
	}
	if gp.Spec.OpenToEveryTeam(false) {
		checked = append(checked, "default")
	}
	portalSave(t, admin, host, "/admin/pools", "/admin/pools/"+pool, url.Values{"teamQuota": form(twoGB)}, checked, "/admin/pools")
	poll(t, time.Minute, fmt.Sprintf("the GPUPool %s has teamQuota %dGi and a trail entry of %s", pool, twoGB, adminTestUser), func(ctx context.Context) (bool, string) {
		var cur v1alpha1.GPUPool
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: pool}, &cur); err != nil {
			return false, err.Error()
		}
		entries := trailOf(t, &cur)
		last := ""
		if len(entries) > 0 {
			last = entries[len(entries)-1].By + ": " + entries[len(entries)-1].What
		}
		want := gib(twoGB)
		return cur.Spec.TeamQuota != nil && cur.Spec.TeamQuota.Cmp(want) == 0 && strings.HasPrefix(last, adminTestUser+": ") &&
			strings.Contains(last, "team quota"), "teamQuota " + fmt.Sprint(cur.Spec.TeamQuota) + ", last trail entry " + last
	})
	waitForEvent(t, "GPUPool", pool, "AdminPoolSaved")
	if code, _, page, err := portalDo(admin, http.MethodGet, host, "/admin/pools", nil); err != nil || code != http.StatusOK || !strings.Contains(string(page), fmt.Sprintf("team quota %d GB", twoGB)) {
		t.Errorf("the Pools page does not show the change in its trail: %d (%v)", code, err)
	}

	// The team within its two slices: one reservation is Reserved.
	reserved(t, newAssignment(nss[1], "within"))

	// The Teams page: one slice for the team and a cap of half of one on its first namespace.
	teamPath := "/admin/teams/" + url.PathEscape(team)
	action := teamPath + "/pools/" + pool
	portalSave(t, admin, host, teamPath, action, url.Values{"quota": form(oneGB), "cap." + nss[0]: form(halfGB)}, []string{"access"}, teamPath)
	getTeam := func(ctx context.Context) (*v1alpha1.GPUTeam, error) {
		var list v1alpha1.GPUTeamList
		if err := k8sClient.List(ctx, &list); err != nil {
			return nil, err
		}
		for i := range list.Items {
			if list.Items[i].Spec.Team == team {
				return &list.Items[i], nil
			}
		}
		return nil, fmt.Errorf("no GPUTeam names team %s", team)
	}
	poll(t, time.Minute, fmt.Sprintf("the GPUTeam of %s has quota %dGi, a cap of %dGi on %s and a trail entry", team, oneGB, halfGB, nss[0]), func(ctx context.Context) (bool, string) {
		gt, err := getTeam(ctx)
		if err != nil {
			return false, err.Error()
		}
		if len(gt.Spec.Pools) != 1 || gt.Spec.Pools[0].Pool != pool || gt.Spec.Pools[0].Quota == nil || len(gt.Spec.Pools[0].NamespaceCaps) != 1 {
			return false, fmt.Sprintf("spec %+v", gt.Spec)
		}
		p := gt.Spec.Pools[0]
		q, c := gib(oneGB), gib(halfGB)
		return p.Quota.Cmp(q) == 0 && p.NamespaceCaps[0].Namespace == nss[0] && p.NamespaceCaps[0].Memory.Cmp(c) == 0 &&
			len(trailOf(t, gt)) == 1 && gt.Name == team, fmt.Sprintf("spec %+v trail %q", gt.Spec, gt.Annotations[annotationTrail])
	})
	waitForEvent(t, "GPUTeam", team, "AdminTeamSaved")
	if code, _, page, err := portalDo(admin, http.MethodGet, host, teamPath, nil); err != nil || code != http.StatusOK || !strings.Contains(string(page), "Trail of team "+team) ||
		!strings.Contains(textOfHTML(string(page)), adminTestUser) {
		t.Errorf("the team page does not show its trail: %d (%v)", code, err)
	}

	// A reservation over the new limit is refused: the team holds its one slice.
	over := newAssignment(nss[0], "over")
	createAssignment(t, over)
	waitForAssignment(t, over, 2*time.Minute, "the reservation over the team's new limit Failed OverQuota", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed && condition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonOverQuota)
	})

	// The pool switched off for the team, and back on: the access switch of a
	// default pool is "not switched off".
	portalSave(t, admin, host, teamPath, action, url.Values{"quota": form(oneGB), "cap." + nss[0]: form(halfGB)}, nil, teamPath)
	poll(t, time.Minute, "the pool is Off for team "+team, func(ctx context.Context) (bool, string) {
		gt, err := getTeam(ctx)
		if err != nil {
			return false, err.Error()
		}
		// A default pool is switched off by Off; a pool that is not a default one has no Off to write.
		off := len(gt.Spec.Pools) == 1 && gt.Spec.Pools[0].Access == v1alpha1.PoolAccessOff
		return off || !gp.Spec.OpenToEveryTeam(false), fmt.Sprintf("spec %+v", gt.Spec)
	})
	portalSave(t, admin, host, teamPath, action, url.Values{"quota": form(oneGB), "cap." + nss[0]: form(halfGB)}, []string{"access"}, teamPath)
	poll(t, time.Minute, "the pool is back on for team "+team+", with a trail of three entries", func(ctx context.Context) (bool, string) {
		gt, err := getTeam(ctx)
		if err != nil {
			return false, err.Error()
		}
		on := len(gt.Spec.Pools) == 1 && gt.Spec.Pools[0].Access != v1alpha1.PoolAccessOff
		return on && len(trailOf(t, gt)) >= 2, fmt.Sprintf("spec %+v trail %q", gt.Spec, gt.Annotations[annotationTrail])
	})
}

// TestPortalCannotDeleteTeamsOrCreatePools proves the portal's ServiceAccount
// holds exactly the rights of the Pools and Teams pages and no more: it may
// update GPUPools and create and update GPUTeams (the
// controls), but a SubjectAccessReview denies it delete on GPUTeams, create
// and delete on GPUPools, patch on both, and update and patch on both status subresources.
func TestPortalCannotDeleteTeamsOrCreatePools(t *testing.T) {
	t.Parallel()
	portalSA := policyParameters(t)["portalServiceAccount"]
	if portalSA == "" {
		t.Fatal("the policy parameters name no portalServiceAccount")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	review := func(verb, resource, subresource string) *authorizationv1.SubjectAccessReview {
		t.Helper()
		sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   portalSA,
			Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + portalNamespace, "system:authenticated"},
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Verb: verb, Group: v1alpha1.GroupVersion.Group, Resource: resource, Subresource: subresource,
			},
		}}
		if err := k8sClient.Create(ctx, sar); err != nil {
			t.Fatalf("SubjectAccessReview %s %s/%s: %v", verb, resource, subresource, err)
		}
		return sar
	}
	for _, c := range []struct{ verb, resource string }{
		{"get", "gpupools"}, {"list", "gpupools"}, {"update", "gpupools"},
		{"get", "gputeams"}, {"list", "gputeams"}, {"create", "gputeams"}, {"update", "gputeams"},
	} {
		if sar := review(c.verb, c.resource, ""); !sar.Status.Allowed {
			t.Fatalf("the portal may not %s %s; the denials below would prove nothing: %s", c.verb, c.resource, sar.Status.Reason)
		}
	}
	for _, c := range []struct{ verb, resource, subresource string }{
		{"patch", "gputeams", ""},
		{"patch", "gpupools", ""},
		{"delete", "gputeams", ""},
		{"deletecollection", "gputeams", ""},
		{"create", "gpupools", ""},
		{"delete", "gpupools", ""},
		{"deletecollection", "gpupools", ""},
		{"update", "gputeams", "status"},
		{"patch", "gputeams", "status"},
		{"update", "gpupools", "status"},
		{"patch", "gpupools", "status"},
	} {
		if sar := review(c.verb, c.resource, c.subresource); sar.Status.Allowed {
			t.Errorf("the portal may %s %s/%s: %s", c.verb, c.resource, c.subresource, sar.Status.Reason)
		}
	}
}

// waitForEvent waits for the event the portal records on a cluster-scoped
// object after a write. The API server accepts it only in the default
// namespace (the unit tests' fake enforces the same rule), so this is the
// check that the event exists on a real cluster.
func waitForEvent(t *testing.T, kind, name, reason string) {
	t.Helper()
	poll(t, time.Minute, "an event "+reason+" on "+kind+" "+name+" in the default namespace", func(ctx context.Context) (bool, string) {
		var list corev1.EventList
		if err := k8sClient.List(ctx, &list, client.InNamespace(metav1.NamespaceDefault)); err != nil {
			return false, err.Error()
		}
		for _, e := range list.Items {
			if e.InvolvedObject.Kind == kind && e.InvolvedObject.Name == name && e.Reason == reason && e.InvolvedObject.Namespace == "" {
				return true, ""
			}
		}
		return false, fmt.Sprintf("%d events in default, none of them", len(list.Items))
	})
}
