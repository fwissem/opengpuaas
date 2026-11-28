//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

const csrfField = "csrf_token"

// portalPost sends a form to the portal as a browser does (no Origin header
// from this client: the CSRF token decides) and returns the status, the
// Location header and the body.
func portalPost(c *http.Client, host, path string, form url.Values) (int, string, string, error) {
	req, err := http.NewRequest(http.MethodPost, "https://"+host+path, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, "", "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", "", err
	}
	body := readBody(resp)
	return resp.StatusCode, resp.Header.Get("Location"), body, nil
}

// pageForm returns the form of body that posts to action, or fails.
func pageForm(t *testing.T, body, action string) htmlForm {
	t.Helper()
	for _, f := range parseForms(body) {
		if f.action == action {
			if f.fields.Get(csrfField) == "" {
				t.Fatalf("the form posting to %s carries no CSRF token", action)
			}
			return f
		}
	}
	t.Fatalf("no form posts to %s", action)
	return htmlForm{}
}

// TestPortalAssignThroughRoute walks alice through Assign, My namespaces,
// Renew and Release through the Route, as a browser without JavaScript.
func TestPortalAssignThroughRoute(t *testing.T) {
	requireAssignmentAPI(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)

	pool := firstPool()
	noQuota := ""
	for _, p := range paramPools(t, policyParameters(t)) {
		if p != pool {
			noQuota = p
			break
		}
	}
	mine := newTestNamespace(t, "e2e-portal-assign")
	optInOnly(t, mine)
	grantEdit(t, mine)
	grantPool(t, mine, pool)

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
		return code == http.StatusOK && strings.Contains(body, `<option value="`+mine+`" selected>`) && strings.Contains(body, `method="post" action="/assign"`),
			fmt.Sprintf("status %d", code)
	})
	if !strings.Contains(body, `value="`+pool+`" checked>`) {
		t.Errorf("pool %s is not offered as chosen", pool)
	}
	if noQuota != "" && (!strings.Contains(body, `value="`+noQuota+`" disabled>`) || !strings.Contains(body, v1alpha1.ReasonNoPoolAccess)) {
		t.Errorf("pool %s, without quota in %s, is not disabled with %s", noQuota, mine, v1alpha1.ReasonNoPoolAccess)
	}
	form := pageForm(t, body, "/assign")

	// A forged CSRF token is refused.
	forged := url.Values{}
	for k, v := range form.fields {
		forged[k] = v
	}
	forged.Set(csrfField, "forged")
	forged.Set("size", "20Gi")
	forged.Set("duration", "1h")
	if code, _, _, err := portalPost(session, host, "/assign", forged); err != nil || code != http.StatusForbidden {
		t.Fatalf("POST /assign with a forged CSRF token: %d (%v), want 403", code, err)
	}

	// The request, with the token of the form.
	name := "portal-" + mine[len(mine)-8:]
	form.fields.Set("size", "20Gi")
	form.fields.Set("duration", "1h")
	form.fields.Set("name", name)
	ga := &v1alpha1.GPUAssignment{}
	ga.Namespace, ga.Name = mine, name
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, ga); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete assignment %s: %v", name, err)
		}
	})
	code, loc, resp, err := portalPost(session, host, "/assign", form.fields)
	if err != nil || code != http.StatusSeeOther || loc != "/namespaces#"+mine+"/"+name {
		t.Fatalf("POST /assign: %d Location %q (%v); body %.500s", code, loc, err, resp)
	}
	reserved := waitForAssignment(t, ga, 3*time.Minute, "the portal's assignment Reserved", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Device != "" && g.Status.ExpiresAt != nil
	})
	if reserved.Spec.Requester != testUser || reserved.Labels["app.kubernetes.io/managed-by"] != "dra-gpu-portal" ||
		reserved.Annotations["gaas.dra-gpu-portal.io/requested-by"] != testUser {
		t.Errorf("the assignment does not record its requester: spec %+v labels %v annotations %v", reserved.Spec, reserved.Labels, reserved.Annotations)
	}

	// My namespaces lists it with its device and the claim.
	code, _, page, err := portalDo(session, http.MethodGet, host, "/namespaces", nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /namespaces: %d (%v)", code, err)
	}
	for _, want := range []string{`id="` + mine + "/" + name + `"`, reserved.Status.Device, reserved.Status.ClaimName} {
		if !strings.Contains(string(page), want) {
			t.Errorf("My namespaces lacks %q", want)
		}
	}

	// Renew through the page: the controller moves expiresAt.
	renewPath := "/namespaces/" + mine + "/assignments/" + name + "/renew"
	// The form carries the resourceVersion the page showed; a status write
	// of the controller in between makes it stale (409), and the page is
	// read again, as a user would.
	poll(t, time.Minute, "renewal through the page accepted", func(context.Context) (bool, string) {
		code, _, cur, err := portalDo(session, http.MethodGet, host, "/namespaces", nil)
		if err != nil || code != http.StatusOK {
			return false, fmt.Sprintf("GET /namespaces: %d (%v)", code, err)
		}
		renew := pageForm(t, string(cur), renewPath)
		if renew.fields.Get("resourceVersion") == "" {
			t.Fatal("the renew form carries no resourceVersion")
		}
		renew.fields.Set("duration", "3h")
		code, loc, resp, err := portalPost(session, host, renewPath, renew.fields)
		if err == nil && code == http.StatusConflict {
			return false, "409, the page was stale"
		}
		if err != nil || code != http.StatusSeeOther || loc != "/namespaces#"+mine+"/"+name {
			t.Fatalf("POST renew: %d Location %q (%v); body %.500s", code, loc, err, resp)
		}
		return true, ""
	})
	// A renewal with the version of the first page, now stale, is refused.
	stale := pageForm(t, string(page), renewPath)
	stale.fields.Set("duration", "4h")
	if code, _, _, err := portalPost(session, host, renewPath, stale.fields); err != nil || code != http.StatusConflict {
		t.Errorf("POST renew with a stale resourceVersion: %d (%v), want 409", code, err)
	}
	want := reserved.CreationTimestamp.Add(3 * time.Hour)
	waitForAssignment(t, ga, time.Minute, "expiresAt moved to creation + 3h", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(want) && g.Status.Phase == v1alpha1.PhaseReserved
	})

	// Release through the page: a forged token first, then the page's.
	releasePath := "/namespaces/" + mine + "/assignments/" + name + "/release"
	release := pageForm(t, string(page), releasePath)
	if code, _, _, err := portalPost(session, host, releasePath, url.Values{csrfField: {"forged"}}); err != nil || code != http.StatusForbidden {
		t.Fatalf("POST release with a forged CSRF token: %d (%v), want 403", code, err)
	}
	if code, loc, resp, err := portalPost(session, host, releasePath, release.fields); err != nil || code != http.StatusSeeOther || loc != "/namespaces#"+mine+"/"+name {
		t.Fatalf("POST release: %d Location %q (%v); body %.500s", code, loc, err, resp)
	}
	poll(t, 2*time.Minute, "the released assignment is gone", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUAssignment{})
		return apierrors.IsNotFound(err), fmt.Sprintf("get: %v", err)
	})
}
