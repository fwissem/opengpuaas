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

// postQuotaForm posts the form of /admin/quotas whose action is action, with
// the fields set replaced, and wants a redirect to wantLoc. The form carries
// the quota's resourceVersion, which the quota controller moves when the
// usage changes: on 409 it reads the page again and retries.
func postQuotaForm(t *testing.T, admin *http.Client, host, action string, set url.Values, wantLoc string) {
	t.Helper()
	poll(t, time.Minute, "POST "+action+" through /admin/quotas", func(context.Context) (bool, string) {
		code, _, b, err := portalDo(admin, http.MethodGet, host, "/admin/quotas", nil)
		if err != nil || code != http.StatusOK {
			return false, fmt.Sprintf("GET /admin/quotas: %d (%v)", code, err)
		}
		f, ok := findForm(string(b), action)
		if !ok {
			t.Fatalf("no form of /admin/quotas posts to %s", action)
		}
		for k, v := range set {
			f.fields[k] = v
		}
		code, loc, resp, err := portalPost(admin, host, action, f.fields)
		switch {
		case err != nil:
			return false, err.Error()
		case code == http.StatusConflict:
			return false, "the quota changed since the page was read"
		case code != http.StatusSeeOther || loc != wantLoc:
			t.Fatalf("POST %s: %d Location %q; body %.500s", action, code, loc, resp)
		}
		return true, ""
	})
}

// TestPortalAdminPages walks gpu-admin, bound to opengpuaas-admin for the time of
// the test, through the Admin view as a browser without JavaScript, every
// write through the Route with the browser's Origin and Referer: alice's
// assignment is listed; a quota created through the page gives a fresh
// namespace access to a pool, which alice then uses through the API; the
// administrator renews that assignment and edits the quota; an assignment
// is deleted through the page; the pools page lists the models without a
// pool; the quota is deleted through the page. As alice, every Admin view
// route is 404.
func TestPortalAdminPages(t *testing.T) {
	requireAssignmentAPI(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	pool := firstPool()
	alice := userClient(t)

	// alice's assignment, through the API, in a namespace with a quota.
	mine := newTestNamespace(t, "e2e-portal-admin")
	labelTeam(t, mine)
	grantEdit(t, mine)
	grantPool(t, mine, pool)
	ga := newAssignment(mine, "admin-view")
	createAs(t, alice, ga)
	waitForAssignment(t, ga, 3*time.Minute, "alice's assignment Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})

	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)

	// The assignments page lists it, with its delete form.
	row := `<th scope="row">` + mine + "/" + ga.Name + `</th>`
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

	// A quota for a fresh namespace with a team, through the page.
	fresh := newTestNamespace(t, "e2e-portal-quota")
	labelTeam(t, fresh)
	grantEdit(t, fresh)
	createPath := "/admin/quotas/" + fresh + "/create"
	code, _, page, err := portalDo(admin, http.MethodGet, host, "/admin/quotas", nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /admin/quotas: %d (%v)", code, err)
	}
	// The quota fence check passed on this install: the writes are enabled.
	if strings.Contains(string(page), "Quota writes are disabled") {
		t.Fatalf("/admin/quotas: quota writes are disabled; the portal's fence check failed (see its log)")
	}
	form := adminForm(t, string(page), createPath, "pool", pool)
	form.fields.Set("devices", "1")
	code, loc, resp, err := portalPost(admin, host, createPath, form.fields)
	if err != nil || code != http.StatusSeeOther || loc != "/admin/quotas#"+fresh {
		t.Fatalf("POST %s: %d Location %q (%v); body %.500s", createPath, code, loc, err, resp)
	}
	quotaName := "gpu-" + strings.ReplaceAll(pool, ".", "-")
	res := corev1.ResourceName(pool + ".deviceclass.resource.k8s.io/devices")
	poll(t, time.Minute, "the portal's quota in "+fresh+" has status.hard", func(ctx context.Context) (bool, string) {
		var q corev1.ResourceQuota
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: fresh, Name: quotaName}, &q); err != nil {
			return false, err.Error()
		}
		if q.Labels["app.kubernetes.io/managed-by"] != "opengpuaas" {
			t.Fatalf("quota %s/%s labels %v", fresh, quotaName, q.Labels)
		}
		_, ok := q.Status.Hard[res]
		return ok, fmt.Sprintf("hard=%v", q.Status.Hard)
	})
	// alice may now assign there through the API.
	there := newAssignment(fresh, "after-quota")
	createAs(t, alice, there)
	waitForAssignment(t, there, 3*time.Minute, "alice's assignment in "+fresh+" Reserved", func(g *v1alpha1.GPUReservation) bool {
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
	waitForAssignment(t, there, time.Minute, "expiresAt of "+there.Name+" moved to creation + 2h", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(g.CreationTimestamp.Add(2*time.Hour)) && g.Status.Phase == v1alpha1.PhaseReserved
	})

	// Edit the quota through the page.
	updatePath := "/admin/quotas/" + fresh + "/" + quotaName + "/update"
	postQuotaForm(t, admin, host, updatePath, url.Values{"devices": {"2"}}, "/admin/quotas#"+fresh)
	poll(t, time.Minute, "the quota of "+fresh+" holds 2 devices", func(ctx context.Context) (bool, string) {
		var q corev1.ResourceQuota
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: fresh, Name: quotaName}, &q); err != nil {
			return false, err.Error()
		}
		v := q.Spec.Hard[res]
		return v.Value() == 2, fmt.Sprintf("hard=%v", q.Spec.Hard)
	})

	// Delete alice's first assignment through the page (no pod uses it:
	// no confirmation).
	deletePath := "/admin/assignments/" + mine + "/" + ga.Name + "/delete"
	code, _, page, err = portalDo(admin, http.MethodGet, host, "/admin?namespace="+url.QueryEscape(mine), nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /admin: %d (%v)", code, err)
	}
	del := adminForm(t, string(page), deletePath, "", "")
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

	// The fragmentation and pools pages.
	if code, _, _, err := portalDo(admin, http.MethodGet, host, "/admin/fragmentation", nil); err != nil || code != http.StatusOK {
		t.Errorf("GET /admin/fragmentation: %d (%v)", code, err)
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
	default:
		t.Errorf("/admin/pools lists neither models without a pool nor says that every model has one")
	}
	// No write but the header's Sign out, which every page has.
	for _, f := range parseForms(string(page)) {
		if f.method == "post" && f.action != portalSignOut {
			t.Errorf("/admin/pools offers a write to %s: the portal creates no DeviceClass", f.action)
		}
	}

	// Delete the quota through the page.
	quotaDeletePath := "/admin/quotas/" + fresh + "/" + quotaName + "/delete"
	postQuotaForm(t, admin, host, quotaDeletePath, nil, "/admin/quotas#"+fresh)
	poll(t, time.Minute, "the quota of "+fresh+" is gone", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKey{Namespace: fresh, Name: quotaName}, &corev1.ResourceQuota{})
		return apierrors.IsNotFound(err), fmt.Sprintf("get: %v", err)
	})

	// As alice, every Admin view route is 404, read and write.
	session := portalLogin(t, host, tr, oauth, testUser, password)
	for _, p := range []string{"/admin", "/admin/quotas", "/admin/fragmentation", "/admin/pools", "/admin/assignments/" + fresh + "/" + there.Name + "/delete?uid=x"} {
		if code, _, _, err := portalDo(session, http.MethodGet, host, p, nil); err != nil || code != http.StatusNotFound {
			t.Errorf("GET %s as %s: %d (%v), want 404", p, testUser, code, err)
		}
	}
	for _, p := range []string{
		"/admin/assignments/" + fresh + "/" + there.Name + "/renew", "/admin/assignments/" + fresh + "/" + there.Name + "/delete",
		"/admin/quotas/" + fresh + "/create", "/admin/quotas/" + fresh + "/" + quotaName + "/update",
		"/admin/quotas/" + fresh + "/" + quotaName + "/delete",
	} {
		if code, _, _, err := portalPost(session, host, p, url.Values{csrfField: {"forged"}, "uid": {"x"}}); err != nil || code != http.StatusNotFound {
			t.Errorf("POST %s as %s: %d (%v), want 404", p, testUser, code, err)
		}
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
