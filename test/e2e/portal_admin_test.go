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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// adminForm returns the form of body that posts to action with a CSRF token
// and whose field name has the value value (several forms of a page may
// post to one action, one per pool), or fails.
func adminForm(t *testing.T, body, action, name, value string) htmlForm {
	t.Helper()
	for _, f := range parseForms(body) {
		if f.action == action && f.fields.Get(csrfField) != "" && (name == "" || f.fields.Get(name) == value) {
			return f
		}
	}
	t.Fatalf("no form posts to %s with %s=%s", action, name, value)
	return htmlForm{}
}

// findForm returns the form of body that posts to action with a CSRF token.
func findForm(body, action string) (htmlForm, bool) {
	for _, f := range parseForms(body) {
		if f.action == action && f.fields.Get(csrfField) != "" {
			return f, true
		}
	}
	return htmlForm{}, false
}

// observeCardLink is the address of a card on the Observe pages.
var observeCardLink = regexp.MustCompile(`href="(/admin/observe/cards/card-[0-9a-f]{16})"`)

// TestPortalAdminPages walks gpu-admin, bound to opengpuaas-admin for the time of
// the test, through the Admin view as a browser without JavaScript, every
// write through the Route with the browser's Origin and Referer: alice's
// assignment is listed; the administrator renews a second one and deletes the
// first through the page; the teams, pools and settings pages load (their
// writes are TestPortalAdminTeamsAndPools); the pools page lists the models
// without a pool; the Observe pages show the cards the driver publishes. As alice, every Admin view route and write is 404 and her
// pages carry no Admin link; /admin/quotas, gone with the 0.1 namespace
// quotas (step 6c), is 404 for the administrator too.
func TestPortalAdminPages(t *testing.T) {
	requireAssignmentAPI(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	alice := userClient(t)

	// alice's assignment, through the API, in a namespace with a team.
	mine := newTestNamespace(t, "e2e-portal-admin")
	labelTeam(t, mine)
	grantEdit(t, mine)
	ga := newAssignment(mine, "admin-view")
	createAs(t, alice, ga)
	waitForAssignment(t, ga, 3*time.Minute, "alice's assignment Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})

	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)

	// The reservations page lists it (the name opens its detail panel),
	// with its delete form.
	row := `">` + mine + "/" + ga.Name + `</a></th>`
	var body string
	poll(t, 2*time.Minute, "/admin lists "+mine+"/"+ga.Name, func(context.Context) (bool, string) {
		code, _, b, err := portalDo(admin, http.MethodGet, host, "/admin", nil)
		if err != nil {
			return false, err.Error()
		}
		body = string(b)
		return code == http.StatusOK && strings.Contains(body, row), fmt.Sprintf("status %d", code)
	})
	if !strings.Contains(body, "History") {
		t.Error("/admin shows no history")
	}

	// A second assignment of alice's, to renew through the page.
	fresh := mine
	there := newAssignment(fresh, "second")
	createAs(t, alice, there)
	held := waitForAssignment(t, there, 3*time.Minute, "alice's second assignment Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})

	// Renew it through the page: the controller moves expiresAt.
	renewPath := "/admin/assignments/" + fresh + "/" + there.Name + "/renew"
	var renew htmlForm
	poll(t, 2*time.Minute, "/admin offers to renew "+fresh+"/"+there.Name, func(context.Context) (bool, string) {
		code, _, b, err := portalDo(admin, http.MethodGet, host, "/admin?namespace="+url.QueryEscape(fresh), nil)
		if err != nil {
			return false, err.Error()
		}
		f, ok := findForm(string(b), renewPath)
		renew = f
		return code == http.StatusOK && ok, fmt.Sprintf("status %d", code)
	})
	renew.fields.Set("duration", "2h")
	if code, loc, resp, err := portalPost(admin, host, renewPath, renew.fields); err != nil || code != http.StatusSeeOther || loc != "/admin#"+fresh+"/"+there.Name {
		t.Fatalf("POST %s: %d Location %q (%v); body %.500s", renewPath, code, loc, err, resp)
	}
	want := heldDurationAnchor(t, held).Add(2 * time.Hour)
	waitForAssignment(t, there, time.Minute, "expiresAt of "+there.Name+" moved to duration start + 2h", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(want) && g.Status.Phase == v1alpha1.PhaseReserved
	})

	// Delete alice's first assignment through the page (decision 45: no
	// pod uses it, and the confirmation page is still asked first).
	deletePath := "/admin/assignments/" + mine + "/" + ga.Name + "/delete"
	code, _, page, err := portalDo(admin, http.MethodGet, host, "/admin?namespace="+url.QueryEscape(mine), nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /admin: %d (%v)", code, err)
	}
	confirmPath := deletePath + "?uid=" + string(ga.UID)
	if !strings.Contains(string(page), `href="`+confirmPath+`"`) {
		t.Fatalf("/admin does not link to the delete confirmation %s", confirmPath)
	}
	code, _, confirm, err := portalDo(admin, http.MethodGet, host, confirmPath, nil)
	// "...; this cannot be undone." or, with pods, "This cannot be undone." (F9 wording M88).
	if err != nil || code != http.StatusOK || !strings.Contains(strings.ToLower(string(confirm)), "this cannot be undone") {
		t.Fatalf("GET %s: %d (%v)", confirmPath, code, err)
	}
	del := adminForm(t, string(confirm), deletePath, "confirm", "yes")
	if del.fields.Get("uid") == "" {
		t.Fatal("the delete form carries no uid")
	}
	if code, loc, resp, err := portalPost(admin, host, deletePath, del.fields); err != nil || code != http.StatusSeeOther || loc != "/admin#"+mine+"/"+ga.Name {
		t.Fatalf("POST %s: %d Location %q (%v); body %.500s", deletePath, code, loc, err, resp)
	}
	poll(t, 2*time.Minute, "the deleted assignment is gone", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{})
		return apierrors.IsNotFound(err), fmt.Sprintf("get: %v", err)
	})

	// The old pages lead to where their content is now (the client reports
	// redirects, it does not follow them).
	for old, want := range map[string]string{
		"/admin/fragmentation":         "/admin/observe/cards",
		"/admin/overview":              "/admin/observe/time",
		"/admin/billing":               "/admin/usage#report",
		"/admin/billing?month=2026-01": "/admin/usage?month=2026-01#report",
		"/admin/teams":                 "/admin/teams-namespaces#teams",
		"/admin/namespaces":            "/admin/teams-namespaces#namespaces",
	} {
		if code, hdr, _, err := portalDo(admin, http.MethodGet, host, old, nil); err != nil || code != http.StatusSeeOther || hdr.Get("Location") != want {
			t.Errorf("GET %s: %d %q (%v), want 303 to %s", old, code, hdr.Get("Location"), err, want)
		}
	}
	code, _, page, err = portalDo(admin, http.MethodGet, host, "/admin/pools", nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /admin/pools: %d (%v)", code, err)
	}
	switch p := string(page); {
	case strings.Contains(p, "Every card model has a pool."):
		t.Log("/admin/pools: every card model has a pool")
	case strings.Contains(p, "devices in no pool"):
		for _, m := range regexp.MustCompile(`<h2>([^<]*)</h2>`).FindAllStringSubmatch(p, -1) {
			t.Logf("/admin/pools lists model %q without a pool", html.UnescapeString(m[1]))
		}
	// An installation by the operator, which can have managed pools.
	case strings.Contains(p, `id="free-models"`), strings.Contains(p, "Every card that names its model is in a pool, or on a node outside OpenGPUaaS."):
		t.Log("/admin/pools: the card models without a pool are listed, or there is none")
	default:
		t.Errorf("/admin/pools lists neither models without a pool nor says that every model has one")
	}
	// The only writes are the settings of a pool that has an object (and the
	// header's Sign out, which every page has): the portal creates no
	// DeviceClass and no GPUPool.
	for _, f := range parseForms(string(page)) {
		if f.method == "post" && f.action != portalSignOut && !strings.HasPrefix(f.action, "/admin/pools/") {
			t.Errorf("/admin/pools offers a write to %s: the portal creates no DeviceClass", f.action)
		}
	}
	for _, p := range []string{"/admin/teams-namespaces", "/admin/teams/" + url.PathEscape(testTeamOf(t, mine)), "/admin/settings"} {
		if code, _, _, err := portalDo(admin, http.MethodGet, host, p, nil); err != nil || code != http.StatusOK {
			t.Errorf("GET %s as the administrator: %d (%v)", p, code, err)
		}
	}
	// The Observe pages, read only: the Overview, the cards of alice's pool,
	// as many as the driver publishes, and one of them.
	if code, _, b, err := portalDo(admin, http.MethodGet, host, "/admin/observe", nil); err != nil || code != http.StatusOK || !strings.Contains(string(b), "<h1>Fleet overview</h1>") {
		t.Errorf("GET /admin/observe as the administrator: %d (%v), want the Fleet overview", code, err)
	}
	cardPage := "/admin/observe/cards/card-0000000000000000"
	poll(t, time.Minute, "/admin/observe/cards counts the cards of "+there.Spec.Pool, func(ctx context.Context) (bool, string) {
		cards, err := gpuPoolCardCount(ctx, there.Spec.Pool)
		if err != nil {
			return false, err.Error()
		}
		code, _, b, err := portalDo(admin, http.MethodGet, host, "/admin/observe/cards?pool="+url.QueryEscape(there.Spec.Pool), nil)
		if err != nil {
			return false, err.Error()
		}
		if m := observeCardLink.FindStringSubmatch(string(b)); m != nil {
			cardPage = m[1]
		}
		want := fmt.Sprintf("<h2>Cards 1 to %d of %d</h2>", min(cards, 64), cards)
		return code == http.StatusOK && cards > 0 && strings.Contains(string(b), want), fmt.Sprintf("status %d, the driver publishes %d cards", code, cards)
	})
	if code, _, b, err := portalDo(admin, http.MethodGet, host, cardPage, nil); err != nil || code != http.StatusOK || !strings.Contains(string(b), "Driver and health") {
		t.Errorf("GET %s as the administrator: %d (%v), want the card's page", cardPage, code, err)
	}
	// The Problems page reads everything it needs with the portal's own
	// rights (what it cannot read is a line above the table), and each table
	// is a file.
	if code, _, b, err := portalDo(admin, http.MethodGet, host, "/admin/observe/problems", nil); err != nil || code != http.StatusOK ||
		!strings.Contains(string(b), "<h1>Problems</h1>") || strings.Contains(string(b), "cannot be read now") {
		t.Errorf("GET /admin/observe/problems as the administrator: %d (%v), want the list with nothing unread", code, err)
	}
	if code, _, b, err := portalDo(admin, http.MethodGet, host, "/admin/observe/time", nil); err != nil || code != http.StatusOK ||
		!strings.Contains(string(b), "<h1>Over time</h1>") || strings.Contains(string(b), "cannot be read now") {
		t.Errorf("GET /admin/observe/time as the administrator: %d (%v), want the pools with nothing unread", code, err)
	}
	for _, p := range []string{"/admin/observe/models.csv", "/admin/observe/cards.csv", "/admin/observe/problems.csv", cardPage + "/slices.csv", cardPage + "/events.csv",
		"/admin/observe/time/hours.csv", "/admin/observe/time/days.csv", "/admin/observe/time/teams.csv", cardPage + "/usage.csv"} {
		code, hdr, b, err := portalDo(admin, http.MethodGet, host, p, nil)
		if err != nil || code != http.StatusOK || hdr.Get("Content-Type") != "text/csv; charset=utf-8" || len(b) == 0 {
			t.Errorf("GET %s as the administrator: %d %q, %d bytes (%v), want a CSV file", p, code, hdr.Get("Content-Type"), len(b), err)
		}
	}
	// Settings writes nothing: no form posts anywhere on it.
	if code, _, settings, err := portalDo(admin, http.MethodGet, host, "/admin/settings", nil); err == nil && code == http.StatusOK {
		for _, f := range parseForms(string(settings)) {
			if f.method == "post" && f.action != portalSignOut {
				t.Errorf("/admin/settings offers a write to %s", f.action)
			}
		}
	}

	// As alice, every Admin view route is 404, read and write.
	session := portalLogin(t, host, tr, oauth, testUser, password)
	for _, p := range []string{"/admin", "/admin/home", "/admin/fragmentation", "/admin/overview", "/admin/billing", "/admin/usage", "/admin/observe", "/admin/observe/cards", cardPage, "/admin/observe/problems", "/admin/observe/time", "/admin/observe/cards.csv", "/admin/observe/problems.csv", cardPage + "/events.csv", "/admin/pools", "/admin/teams", "/admin/teams-namespaces", "/admin/namespaces", "/admin/teams/" + url.PathEscape(testTeamOf(t, mine)), "/admin/settings", "/admin/guide",
		"/admin/assignments/" + fresh + "/" + there.Name + "/delete?uid=x"} {
		if code, _, _, err := portalDo(session, http.MethodGet, host, p, nil); err != nil || code != http.StatusNotFound {
			t.Errorf("GET %s as %s: %d (%v), want 404", p, testUser, code, err)
		}
	}
	for _, p := range []string{
		"/admin/assignments/" + fresh + "/" + there.Name + "/renew", "/admin/assignments/" + fresh + "/" + there.Name + "/delete",
		"/admin/pools/" + firstPool(), "/admin/settings",
		"/admin/teams/" + url.PathEscape(testTeamOf(t, mine)) + "/enabled",
		"/admin/teams/" + url.PathEscape(testTeamOf(t, mine)) + "/pools/" + firstPool(),
		"/admin/teams/" + url.PathEscape(testTeamOf(t, mine)) + "/pools/" + firstPool() + "/reset",
		"/admin/teams/" + url.PathEscape(testTeamOf(t, mine)) + "/pools-off",
		"/admin/teams/" + url.PathEscape(testTeamOf(t, mine)) + "/pools-on",
	} {
		if code, _, _, err := portalPost(session, host, p, url.Values{csrfField: {"forged"}, "uid": {"x"}}); err != nil || code != http.StatusNotFound {
			t.Errorf("POST %s as %s: %d (%v), want 404", p, testUser, code, err)
		}
	}
	// Her own pages have no Admin link.
	for _, p := range []string{"/inventory", "/namespaces", "/assign", "/help"} {
		code, _, b, err := portalDo(session, http.MethodGet, host, p, nil)
		if err != nil || code != http.StatusOK || strings.Contains(string(b), `href="/admin`) {
			t.Errorf("GET %s as %s: %d (%v), want 200 and no link to /admin", p, testUser, code, err)
		}
	}
	// The administrator has no quota page any more.
	if code, _, _, err := portalDo(admin, http.MethodGet, host, "/admin/quotas", nil); err != nil || code != http.StatusNotFound {
		t.Errorf("GET /admin/quotas as the administrator: %d (%v), want 404", code, err)
	}
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(there), &v1alpha1.GPUReservation{}); err != nil {
		t.Errorf("alice's refused admin writes changed %s: %v", there.Name, err)
	}
}

// createAs creates ga with c (a user's client), deleted at the end.
func createAs(t *testing.T, c client.Client, ga *v1alpha1.GPUReservation) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.Create(ctx, ga); err != nil {
		t.Fatalf("create assignment %s/%s as %s: %v", ga.Namespace, ga.Name, testUser, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, ga); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete assignment %s: %v", ga.Name, err)
		}
	})
}

// testTeamOf is the team value of the namespace ns, which labelTeam set.
func testTeamOf(t *testing.T, ns string) string {
	t.Helper()
	var n corev1.Namespace
	if err := k8sClient.Get(opCtx(t), client.ObjectKey{Name: ns}, &n); err != nil {
		t.Fatalf("get namespace %s: %v", ns, err)
	}
	team := n.Labels[teamKey(t)]
	if team == "" {
		t.Fatalf("namespace %s has no team label %s", ns, teamKey(t))
	}
	return team
}
