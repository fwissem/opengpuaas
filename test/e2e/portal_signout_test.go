//go:build e2e

package e2e

import (
	"html"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	// portalSignOut is the portal's sign-out route, a write (POST, CSRF
	// token, origin).
	portalSignOut = "/sign-out"
	// csrfCookie is the portal's CSRF cookie.
	csrfCookie = "__Host-gaas-csrf"
)

var signOutPageRE = regexp.MustCompile(`id="signout" data-logout="([^"]*)"`)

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
// out control as a browser does (the form's POST, then the sign-out page's
// POST to the OAuth server's logout endpoint, then the proxy's sign-out),
// and checks that the next page needs a login: the proxy sends the browser
// to the OAuth server, which shows its login form instead of issuing a code
// at once.
func TestPortalSignOut(t *testing.T) {
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	portal := &url.URL{Scheme: "https", Host: host, Path: "/"}
	issuer := &url.URL{Scheme: "https", Host: oauth.host, Path: "/"}

	session := portalLogin(t, host, tr, oauth, testUser, password)
	code, _, body, err := portalDo(session, http.MethodGet, host, "/inventory", browserPage)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /inventory: %d (%v)", code, err)
	}
	// The header's Sign out form, with its CSRF token.
	token := pageForm(t, string(body), portalSignOut).fields.Get(csrfField)

	// A cross-site POST is refused, and signs nobody out.
	form := url.Values{csrfField: {token}}.Encode()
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
		return resp
	}
	resp := post("https://evil.example.com")
	_ = readBody(resp)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("POST %s from another origin: %d, want 403", portalSignOut, resp.StatusCode)
	}
	if code, _, _, err := portalDo(session, http.MethodGet, host, "/api/v1/me", nil); err != nil || code != http.StatusOK {
		t.Fatalf("after a refused sign-out, /api/v1/me answers %d (%v), want 200", code, err)
	}

	// The Sign out form, as the browser sends it.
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
	resp = post("https://" + host)
	page := readBody(resp)
	for _, c := range session.Jar.Cookies(portal) {
		if c.Name == csrfCookie {
			t.Errorf("the CSRF cookie is still held after POST %s", portalSignOut)
		}
	}
	switch {
	case resp.StatusCode == http.StatusOK:
		lm := signOutPageRE.FindStringSubmatch(page)
		if lm == nil {
			t.Fatalf("POST %s: 200 without the sign-out page", portalSignOut)
		}
		if lm[1] == "" {
			t.Fatalf("the sign-out page has no OAuth logout URL: the portal has not found it (see its log), so the OAuth server's session is not ended")
		}
		logout, err := url.Parse(html.UnescapeString(lm[1]))
		if err != nil || !oauth.onIssuer(logout) || logout.Path != "/logout" || logout.RawQuery != "" {
			t.Fatalf("the sign-out page posts to %q, want https://%s/logout", lm[1], oauth.host)
		}
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "connect-src 'self' https://"+oauth.host+";") || !strings.Contains(csp, "form-action 'self'") {
			t.Errorf("the sign-out page's policy %q does not admit exactly the OAuth server for connections", csp)
		}
		// What static/signout.js does: POST to the logout endpoint with the
		// browser's cookies for the OAuth server, the answer unread.
		req, err := http.NewRequest(http.MethodPost, logout.String(), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", "https://"+host)
		req.Header.Set("Sec-Fetch-Site", "same-site")
		req.Header.Set("Sec-Fetch-Mode", "no-cors")
		lresp, err := session.Do(req)
		if err != nil {
			t.Fatalf("POST %s/logout: %v", oauth.host, err)
		}
		_ = readBody(lresp)
		var held []string
		for _, c := range session.Jar.Cookies(issuer) {
			held = append(held, c.Name)
		}
		t.Logf("the OAuth server's logout answered %d; cookies still held for the issuer: %v", lresp.StatusCode, held)
		if lresp.StatusCode >= 400 {
			t.Errorf("POST %s/logout: status %d", oauth.host, lresp.StatusCode)
		}
	default:
		t.Fatalf("POST %s: %d to %q, want 200 with the sign-out page", portalSignOut, resp.StatusCode, resp.Header.Get("Location"))
	}

	// The proxy's sign-out, where the page goes next.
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

	// The next page needs a login, and the OAuth server asks for it.
	if code, _, _, err := portalDo(session, http.MethodGet, host, "/api/v1/me", nil); err != nil || code != http.StatusFound {
		t.Errorf("after the sign-out, /api/v1/me answers %d (%v), want 302 to the login", code, err)
	}
	silent, loginForm := authorizeOutcome(t, session, oauth, host, rootLogin(t, session, oauth, host))
	if silent || !loginForm {
		t.Errorf("after the sign-out, the OAuth server signed %s in again without a password (silent %v, login form %v)", testUser, silent, loginForm)
	}
}

// TestPortalProxySignOutAlone records why the portal's sign-out also ends
// the OAuth server's session: right after a login, the proxy's sign-out
// alone leaves that session, and the OAuth server issues a code for the
// next authorization request without a password (for its
// sessionMaxAgeSeconds). It logs what it sees and fails only if the flow
// itself breaks.
func TestPortalProxySignOutAlone(t *testing.T) {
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
	t.Logf("after the proxy's sign-out alone: code issued without a login %v, login form %v", silent, loginForm)
}
