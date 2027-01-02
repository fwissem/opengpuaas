//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const csrfField = "csrf_token"

// portalOrigin is the origin of the portal's pages: the Route's external
// URL, which the install step gives the portal as its public URL.
func portalOrigin(host string) string { return "https://" + host }

// browserHeaders are the headers a browser sends with a form posted from a
// page of the portal: Origin, the Route's external URL, and Referer, a page
// under it (the portal checks only its origin).
func browserHeaders(host, path string) http.Header {
	return http.Header{"Origin": {portalOrigin(host)}, "Referer": {portalOrigin(host) + path}}
}

// portalPost sends a form to the portal as a browser does, with Origin and
// Referer (browserHeaders), and returns the status, the Location header and
// the body.
func portalPost(c *http.Client, host, path string, form url.Values) (int, string, string, error) {
	return portalPostWith(c, host, path, form, browserHeaders(host, path))
}

// portalPostWith is portalPost with exactly the headers header besides the
// form's Content-Type.
func portalPostWith(c *http.Client, host, path string, form url.Values, header http.Header) (int, string, string, error) {
	req, err := http.NewRequest(http.MethodPost, "https://"+host+path, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, "", "", err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", "", err
	}
	body := readBody(resp)
	return resp.StatusCode, resp.Header.Get("Location"), body, nil
}

// pageForm returns the form of body that posts to action with a CSRF token,
// or fails. A page may have several forms with that action: the Assign page
// has a GET form (namespace and pool, no token) before the POST form.
func pageForm(t *testing.T, body, action string) htmlForm {
	t.Helper()
	var seen [][]string
	for _, f := range parseForms(body) {
		if f.action != action {
			continue
		}
		if f.fields.Get(csrfField) != "" {
			return f
		}
		// The input names only, never their values.
		seen = append(seen, f.inputs)
	}
	if len(seen) > 0 {
		t.Fatalf("no form posting to %s carries a CSRF token; forms with that action have the inputs %v", action, seen)
	}
	t.Fatalf("no form posts to %s", action)
	return htmlForm{}
}

// TestPortalAssignThroughRoute walks alice, with the edit role on her
// namespace, through Assign, My reservations, Extend and Release through the
// Route, as a browser without JavaScript: every POST carries the Origin and
// Referer of the Route's external URL, and the same form without them, or
// from another origin, is refused.
func TestPortalAssignThroughRoute(t *testing.T) {
	portalAssignScenario(t, "e2e-portal-assign", grantEdit)
}

// TestPortalAssignThroughRouteAsAdmin is TestPortalAssignThroughRoute for a
// user holding the default admin role, and no other, on the namespace: the
// same requests have the same outcomes.
func TestPortalAssignThroughRouteAsAdmin(t *testing.T) {
	portalAssignScenario(t, "e2e-portal-admin-role", grantAdmin)
}

// portalAssignScenario is the Assign, Extend and Release walk of alice
// through the Route in a fresh namespace where grant gives her a role.
func portalAssignScenario(t *testing.T, prefix string, grant func(*testing.T, string)) {
	t.Helper()
	requireAssignmentAPI(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)

	pool := firstPool()
	mine := newTestNamespace(t, prefix)
	labelTeam(t, mine)
	grant(t, mine)

	session := portalLogin(t, host, tr, oauth, testUser, password)

	// The Assign form, once the access reviews and namespace lists cached
	// before the role binding have expired.
	formPath := "/assign?namespace=" + url.QueryEscape(mine) + "&pool=" + url.QueryEscape(pool)
	var body string
	poll(t, 2*time.Minute, "the Assign form offers "+mine+" and pool "+pool, func(context.Context) (bool, string) {
		code, _, b, err := portalDo(session, http.MethodGet, host, formPath, nil)
		if err != nil {
			return false, err.Error()
		}
		body = string(b)
		return code == http.StatusOK && strings.Contains(body, `<input type="hidden" name="namespace" value="`+mine+`">`) && strings.Contains(body, `method="post" action="/assign"`),
			fmt.Sprintf("status %d", code)
	})
	// The one list of every pool (F9 PR 3): the pool the link names has its row selected.
	if !regexp.MustCompile(`<option value="` + regexp.QuoteMeta(pool) + `/[^"]+" selected>`).MatchString(body) {
		t.Errorf("pool %s is not offered as chosen", pool)
	}
	form := pageForm(t, body, "/assign")

	// A forged CSRF token is refused.
	forged := url.Values{}
	for k, v := range form.fields {
		forged[k] = v
	}
	forged.Set(csrfField, "forged")
	forged.Set("pick", pool+"/"+card.first.slice)
	forged.Set("duration", "1h")
	// The refusal is a page that says why and leads back to the form.
	code, _, refused, err := portalPost(session, host, "/assign", forged)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("POST /assign with a forged CSRF token: %d (%v), want 403", code, err)
	}
	for _, want := range []string{"<!DOCTYPE html>", "Reload the page and try again.", `<p><a href="/assign`} {
		if !strings.Contains(refused, want) {
			t.Errorf("the refusal of a forged CSRF token lacks %q; body %.500s", want, refused)
		}
	}

	// The request, with the token of the form.
	name := "portal-" + mine[len(mine)-8:]
	form.fields.Set("pick", pool+"/"+card.first.slice) // the row of the one list (a select: the form reader takes inputs only)
	form.fields.Set("duration", "1h")
	form.fields.Set("name", name)
	ga := &v1alpha1.GPUReservation{}
	ga.Namespace, ga.Name = mine, name
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, ga); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete assignment %s: %v", name, err)
		}
	})
	// The same valid form, as no browser sends it: without Origin and
	// Referer, or from another origin, it is refused before any write.
	for what, header := range map[string]http.Header{
		"without Origin and Referer": nil,
		"from another origin":        {"Origin": {"https://evil.example.com"}, "Referer": {"https://evil.example.com/"}},
		"from the Route over http":   {"Origin": {"http://" + host}},
	} {
		if code, _, _, err := portalPostWith(session, host, "/assign", form.fields, header); err != nil || code != http.StatusForbidden {
			t.Fatalf("POST /assign %s: %d (%v), want 403", what, code, err)
		}
	}
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a refused POST /assign created %s: %v", name, err)
	}
	code, loc, resp, err := portalPost(session, host, "/assign", form.fields)
	back, perr := url.Parse(loc)
	if err != nil || perr != nil || code != http.StatusSeeOther || back.Path != "/assign" || back.Query().Get("namespace") != mine || back.Query().Get("reserved") != name {
		t.Fatalf("POST /assign: %d Location %q (%v); body %.500s", code, loc, err, resp)
	}
	reserved := waitForAssignment(t, ga, 3*time.Minute, "the portal's assignment Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Device != "" && g.Status.ExpiresAt != nil
	})
	if reserved.Spec.Requester != testUser || reserved.Labels["app.kubernetes.io/managed-by"] != "opengpuaas" ||
		reserved.Annotations["opengpuaas.io/requested-by"] != testUser {
		t.Errorf("the assignment does not record its requester: spec %+v labels %v annotations %v", reserved.Spec, reserved.Labels, reserved.Annotations)
	}

	// My reservations lists it with its device and the claim.
	code, _, page, err := portalDo(session, http.MethodGet, host, "/namespaces", nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /namespaces: %d (%v)", code, err)
	}
	for _, want := range []string{`id="` + mine + "/" + name + `"`, reserved.Status.Device, reserved.Status.ClaimName} {
		if !strings.Contains(string(page), want) {
			t.Errorf("My reservations lacks %q", want)
		}
	}

	// Extend through the page (7k5: Extend replaces Renew): one day more,
	// and the controller moves expiresAt.
	renewPath := "/namespaces/" + mine + "/assignments/" + name + "/extend"
	// The form carries the UID and the generation the page showed; the
	// controller's status writes since change neither.
	renew := pageForm(t, string(page), renewPath)
	if renew.fields.Get("uid") == "" || renew.fields.Get("generation") == "" {
		t.Fatal("the extend form carries no uid or generation")
	}
	renew.fields.Set("days", "1")
	if code, loc, resp, err := portalPost(session, host, renewPath, renew.fields); err != nil || code != http.StatusSeeOther || loc != "/namespaces#"+mine+"/"+name {
		t.Fatalf("POST extend: %d Location %q (%v); body %.500s", code, loc, err, resp)
	}
	// The extension moved the generation: the same form is now stale.
	if code, _, _, err := portalPost(session, host, renewPath, renew.fields); err != nil || code != http.StatusConflict {
		t.Errorf("POST extend with a stale generation: %d (%v), want 409", code, err)
	}
	want := heldDurationAnchor(t, reserved).Add(25 * time.Hour)
	waitForAssignment(t, ga, time.Minute, "expiresAt moved to duration start + 1h + 1 day", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(want) && g.Status.Phase == v1alpha1.PhaseReserved
	})

	// Release through the page (decision 45: every release is confirmed):
	// the row links to the confirmation, which holds the form; a forged
	// token first, then the page's.
	releasePath := "/namespaces/" + mine + "/assignments/" + name + "/release"
	confirmPath := releasePath + "?uid=" + string(reserved.UID)
	if !strings.Contains(string(page), `href="`+confirmPath+`"`) {
		t.Fatalf("My reservations does not link to the release confirmation %s", confirmPath)
	}
	code, _, confirm, err := portalDo(session, http.MethodGet, host, confirmPath, nil)
	// "...; this cannot be undone." or, with pods, "This cannot be undone." (F9 wording M88).
	if err != nil || code != http.StatusOK || !strings.Contains(strings.ToLower(string(confirm)), "this cannot be undone") {
		t.Fatalf("GET %s: %d (%v)", confirmPath, code, err)
	}
	release := pageForm(t, string(confirm), releasePath)
	if release.fields.Get("confirm") != "yes" {
		t.Fatal("the confirmation form carries no confirm=yes")
	}
	if code, _, _, err := portalPost(session, host, releasePath, url.Values{csrfField: {"forged"}}); err != nil || code != http.StatusForbidden {
		t.Fatalf("POST release with a forged CSRF token: %d (%v), want 403", code, err)
	}
	if code, loc, resp, err := portalPost(session, host, releasePath, release.fields); err != nil || code != http.StatusSeeOther || loc != "/namespaces#"+mine+"/"+name {
		t.Fatalf("POST release: %d Location %q (%v); body %.500s", code, loc, err, resp)
	}
	poll(t, 2*time.Minute, "the released assignment is gone", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{})
		return apierrors.IsNotFound(err), fmt.Sprintf("get: %v", err)
	})
}
