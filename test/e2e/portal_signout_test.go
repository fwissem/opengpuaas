//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// portalSignOut is the portal's sign-out route, a write (POST, CSRF
	// token, origin).
	portalSignOut = "/sign-out"
	// csrfCookie is the portal's CSRF cookie.
	csrfCookie = "__Host-opengpuaas-csrf"
	// portalDeployment is the portal's Deployment.
	portalDeployment = "opengpuaas-portal"
)

// authorizeOutcome follows the OAuth server's answers to an authorization
// request at loc with c (cookies, no redirects followed), while they stay on
// the issuer, through the identity provider chooser. It reports whether the
// OAuth server sent the browser back to the portal by itself (a code issued
// without a login: its session was still valid), or else whether it showed
// a login form. Neither a code nor a URL query is logged.
func authorizeOutcome(t *testing.T, c *http.Client, oauth oauthServer, host string, loc *url.URL) (silent, loginForm bool) {
	t.Helper()
	for step := 0; step < 8; step++ {
		if loc.Scheme == "https" && loc.Host == host {
			return true, false
		}
		if !oauth.onIssuer(loc) {
			t.Fatalf("the authorization flow went to %s%s, neither the issuer nor the portal", loc.Host, loc.Path)
		}
		resp, err := c.Get(loc.String())
		if err != nil {
			t.Fatalf("GET %s%s: %v", loc.Host, loc.Path, err)
		}
		body := readBody(resp)
		switch {
		case resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusSeeOther:
			next, err := resp.Location()
			if err != nil {
				t.Fatalf("GET %s%s: %d without a Location", loc.Host, loc.Path, resp.StatusCode)
			}
			loc = next
		case resp.StatusCode == http.StatusOK:
			for _, f := range parseForms(body) {
				if slices.Contains(f.inputs, "password") {
					return false, true
				}
			}
			link := chooseProvider(t, loc, body, oauth)
			if link == nil {
				t.Fatalf("GET %s%s: a page that is neither a login form nor an identity provider choice", loc.Host, loc.Path)
			}
			loc = link
		default:
			t.Fatalf("GET %s%s: status %d", loc.Host, loc.Path, resp.StatusCode)
		}
	}
	t.Fatal("the authorization flow did not end")
	return false, false
}

// rootLogin asks for the portal's root without a proxy session and returns
// the proxy's redirect to the OAuth server's authorization endpoint.
func rootLogin(t *testing.T, c *http.Client, oauth oauthServer, host string) *url.URL {
	t.Helper()
	wantLoginRedirect(t, c, oauth, host, "/", browserPage, "after the sign-out")
	_, h, _, err := portalDo(c, http.MethodGet, host, "/", browserPage)
	if err != nil {
		t.Fatal(err)
	}
	loc, err := url.Parse(h.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// TestPortalSignOut signs alice in, signs her out through the header's Sign
// out control as a browser does (the form's POST, then the proxy's sign-out
// it redirects to), and checks that the next page needs a login with the
// password, and that a copy of the proxy's session cookie taken before the
// sign-out no longer reaches the portal.
func TestPortalSignOut(t *testing.T) {
	password := userPassword(t)
	requireOnePortalReplica(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	portal := &url.URL{Scheme: "https", Host: host, Path: "/"}

	session := portalLogin(t, host, tr, oauth, testUser, password)
	code, _, body, err := portalDo(session, http.MethodGet, host, "/inventory", browserPage)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /inventory: %d (%v)", code, err)
	}
	// The header's Sign out is a link to the confirmation page (F5), never
	// the form: signing out ends something.
	if !strings.Contains(string(body), `<a href="`+portalSignOut+`" class="pf-v6-c-button pf-m-secondary pf-m-small">`) || strings.Contains(string(body), `action="`+portalSignOut+`"`) {
		t.Errorf("the header's Sign out is not a link to %s alone", portalSignOut)
	}
	// The confirmation page holds the form, with its CSRF token.
	code, _, confirm, err := portalDo(session, http.MethodGet, host, portalSignOut, browserPage)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET %s: %d (%v)", portalSignOut, code, err)
	}
	token := pageForm(t, string(confirm), portalSignOut).fields.Get(csrfField)

	form := url.Values{csrfField: {token}}.Encode()
	var answer string // the body of the last POST
	post := func(origin string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, "https://"+host+portalSignOut, strings.NewReader(form))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin)
		req.Header.Set("Accept", browserPage.Get("Accept"))
		resp, err := session.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", portalSignOut, err)
		}
		answer = readBody(resp)
		return resp
	}
	// A cross-site POST is refused, and signs nobody out.
	if resp := post("https://evil.example.com"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("POST %s from another origin: %d, want 403", portalSignOut, resp.StatusCode)
	}
	if code, _, _, err := portalDo(session, http.MethodGet, host, "/api/v1/me", nil); err != nil || code != http.StatusOK {
		t.Fatalf("after a refused sign-out, /api/v1/me answers %d (%v), want 200", code, err)
	}

	// A copy of the proxy's session cookie, as someone who took it would
	// keep it.
	var stolen *http.Cookie
	for _, c := range session.Jar.Cookies(portal) {
		if c.Name == proxyCookie {
			stolen = c
		}
	}
	if stolen == nil {
		t.Fatalf("no proxy session cookie %s after the login", proxyCookie)
	}

	// The Sign out form, as the browser sends it.
	resp := post("https://" + host)
	// A page that moves on to the proxy's sign-out, not a redirect: a
	// browser applies form-action 'self' to every redirect of the form's
	// navigation, and the proxy's chain ends at the OAuth server.
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Location") != "" ||
		!strings.Contains(answer, `<meta http-equiv="refresh" content="1;url=/oauth/sign_out">`) || !strings.Contains(answer, `<a href="/oauth/sign_out">`) {
		t.Fatalf("POST %s: %d to %q, want 200 with the Signed out page moving on to %s", portalSignOut, resp.StatusCode, resp.Header.Get("Location"), proxySignOut)
	}
	// The Signed out page shows the brand alone: no menu, no user name.
	for _, bad := range []string{"pf-v6-c-nav", `href="/namespaces"`, "user-name"} {
		if strings.Contains(answer, bad) {
			t.Errorf("POST %s: the Signed out page holds %q", portalSignOut, bad)
		}
	}
	for _, c := range session.Jar.Cookies(portal) {
		if c.Name == csrfCookie {
			t.Errorf("the CSRF cookie is still held after POST %s", portalSignOut)
		}
	}

	// The proxy's sign-out, where the portal sends the browser.
	code, h, _, err := portalDo(session, http.MethodGet, host, proxySignOut, browserPage)
	if err != nil {
		t.Fatalf("GET %s: %v", proxySignOut, err)
	}
	if loc := h.Get("Location"); code != http.StatusFound || (loc != "/" && loc != "https://"+host+"/") {
		t.Fatalf("GET %s: %d to %q, want 302 to /", proxySignOut, code, loc)
	}
	for _, c := range session.Jar.Cookies(portal) {
		if c.Name == proxyCookie {
			t.Errorf("the proxy's session cookie is still held after %s", proxySignOut)
		}
	}

	// The copied proxy cookie still opens the proxy (its session is a
	// stateless cookie), but the portal refuses the signed-out token: a page
	// goes through the relogin flow, the API answers 401. (One portal
	// replica: each holds its own list of signed-out tokens.)
	replay := noRedirect(tr, nil)
	cookieHeader := http.Header{"Cookie": {stolen.Name + "=" + stolen.Value}}
	if code, h, _, err := portalDo(replay, http.MethodGet, host, "/inventory", http.Header{"Cookie": cookieHeader["Cookie"], "Accept": browserPage["Accept"]}); err != nil || code != http.StatusFound || h.Get("Location") != proxySignOut {
		t.Errorf("the copied proxy cookie after the sign-out: GET /inventory %d to %q (%v), want 302 to %s", code, h.Get("Location"), err, proxySignOut)
	}
	if code, _, _, err := portalDo(replay, http.MethodGet, host, "/api/v1/me", cookieHeader); err != nil || code != http.StatusUnauthorized {
		t.Errorf("the copied proxy cookie after the sign-out: GET /api/v1/me %d (%v), want 401", code, err)
	}

	// The next page needs a login, and the OAuth server asks for the
	// password.
	if code, _, _, err := portalDo(session, http.MethodGet, host, "/api/v1/me", nil); err != nil || code != http.StatusFound {
		t.Errorf("after the sign-out, /api/v1/me answers %d (%v), want 302 to the login", code, err)
	}
	silent, loginForm := authorizeOutcome(t, session, oauth, host, rootLogin(t, session, oauth, host))
	if silent || !loginForm {
		t.Errorf("after the sign-out, the OAuth server signed %s in again without a password (silent %v, login form %v)", testUser, silent, loginForm)
	}
}

// TestPortalProxySignOutAsksForLogin: right after a login, while the OAuth
// server's own session still lasts, the proxy's sign-out alone is enough:
// following / shows the login form (the proxy asks with
// approval_prompt=force), never a code issued without a password. The
// portal's sign-out relies on this and does not end the OAuth server's
// session itself.
func TestPortalProxySignOutAsksForLogin(t *testing.T) {
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)

	session := portalLogin(t, host, tr, oauth, testUser, password)
	code, h, _, err := portalDo(session, http.MethodGet, host, proxySignOut, browserPage)
	if err != nil || code != http.StatusFound {
		t.Fatalf("GET %s: %d to %q (%v), want 302", proxySignOut, code, h.Get("Location"), err)
	}
	silent, loginForm := authorizeOutcome(t, session, oauth, host, rootLogin(t, session, oauth, host))
	if silent || !loginForm {
		t.Errorf("after the proxy's sign-out, the OAuth server signed %s in again without a password (silent %v, login form %v)", testUser, silent, loginForm)
	}
}

// requireOnePortalReplica fails a test that needs every request to reach
// the replica that signed the user out: each holds its own deny set.
func requireOnePortalReplica(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dep := &appsv1.Deployment{}
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: portalNamespace, Name: portalDeployment}, dep); err != nil {
		t.Fatalf("read Deployment %s/%s: %v", portalNamespace, portalDeployment, err)
	}
	if dep.Spec.Replicas != nil && *dep.Spec.Replicas > 1 {
		t.Fatalf("the portal Deployment has %d replicas: each holds its own list of signed-out tokens, so a refused token cannot be checked through the Route; scale it to 1 before the run (oc -n %s scale deployment/%s --replicas=1)", *dep.Spec.Replicas, portalNamespace, portalDeployment)
	}
}
