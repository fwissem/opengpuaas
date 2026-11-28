package portal

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/dra-gpu-portal/internal/auth"
)

// mainContent is the part of a page after its header, which holds the Sign
// out form on every page that shows a user.
func mainContent(body string) string {
	if _, after, ok := strings.Cut(body, `<main class="page">`); ok {
		return after
	}
	return body
}

var signOutForm = regexp.MustCompile(`<form method="post" action="/sign-out" class="inline-form sign-out">\s*<input type="hidden" name="csrf_token" value="([^"]*)">\s*<button type="submit" class="btn btn-secondary">Sign out</button>\s*</form>`)

// signOutToken returns the CSRF token of the page's Sign out form, which
// must be in the header, once.
func signOutToken(t *testing.T, what, body string) string {
	t.Helper()
	header, _, _ := strings.Cut(body, "</header>")
	m := signOutForm.FindAllStringSubmatch(header, -1)
	if len(m) != 1 || strings.Count(body, `action="/sign-out"`) != 1 {
		t.Fatalf("%s: %d Sign out forms in the header, want 1:\n%s", what, len(m), body)
	}
	if m[0][1] == "" {
		t.Fatalf("%s: the Sign out form has no CSRF token", what)
	}
	return m[0][1]
}

// csrfCookie returns the CSRF cookie a response sets, or nil.
func csrfCookie(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.CSRFCookieName {
			return c
		}
	}
	return nil
}

// signOut posts the Sign out form as user, from the public origin, with
// the cookie and token given, and the extra header pairs.
func signOut(s testServer, user string, cookie *http.Cookie, token, target string, extra ...string) *httptest.ResponseRecorder {
	form := url.Values{}
	if token != "" {
		form.Set(auth.CSRFFieldName, token)
	}
	if target == "" {
		target = routeSignOut
	}
	r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set(auth.DefaultTokenHeader, map[string]string{"alice": tokenAlice, "root": tokenRoot}[user])
	r.Header.Set(auth.DefaultUserHeader, user)
	r.Header.Set("Origin", testPublicURL)
	if cookie != nil {
		r.AddCookie(cookie)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		if extra[i+1] == "" {
			r.Header.Del(extra[i])
			continue
		}
		r.Header.Set(extra[i], extra[i+1])
	}
	return serve(s, r)
}

// TestSignOutOnEveryPage checks that every page that shows a user has the
// Sign out form in its header, with a CSRF token that the page's cookie
// verifies, and that a page that shows no user has none.
func TestSignOutOnEveryPage(t *testing.T) {
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), now.Add(23*time.Hour)))
	busy := s.kube.get("team-b", "busy")
	pages := []struct {
		what, user, path string
		// ownForms: the page has CSRF forms of its own.
		ownForms bool
	}{
		{"inventory", "alice", "/inventory", false},
		{"namespaces", "alice", "/namespaces", true},
		{"assign", "alice", "/assign", false},
		{"assign, namespace chosen", "alice", "/assign?namespace=team-b", true},
		{"confirm", "alice", "/namespaces/team-b/assignments/busy/release?uid=" + string(busy.UID), true},
		{"message", "alice", "/namespaces/team-b/assignments/busy/release?uid=00000000-0000-4000-8000-999999999999", false},
		{"admin", "root", "/admin", true},
		{"admin quotas", "root", "/admin/quotas", false},
		{"admin fragmentation", "root", "/admin/fragmentation", false},
		{"admin pools", "root", "/admin/pools", false},
		{"admin delete confirm", "root", "/admin/assignments/team-b/busy/delete?uid=" + string(busy.UID), true},
	}
	for _, p := range pages {
		rec := s.do(http.MethodGet, p.path, p.user)
		if rec.Code != http.StatusOK && rec.Code != http.StatusConflict {
			t.Errorf("%s: GET %s: %d", p.what, p.path, rec.Code)
			continue
		}
		body := rec.Body.String()
		if !strings.Contains(body, `<span class="user-name">`+p.user+`</span>`) {
			t.Errorf("%s: the page does not show %s", p.what, p.user)
			continue
		}
		tok := signOutToken(t, p.what, body)
		cookie := csrfCookie(rec)
		if cookie == nil {
			t.Errorf("%s: no CSRF cookie with the Sign out form", p.what)
			continue
		}
		if cookie.Value != tok {
			t.Errorf("%s: the Sign out form's token is not the cookie's", p.what)
		}
		// Every CSRF field of the page, its own forms' included, holds the
		// cookie's token: one cookie, one token.
		fields := csrfFieldRE.FindAllStringSubmatch(body, -1)
		for _, m := range fields {
			if m[1] != cookie.Value {
				t.Errorf("%s: a csrf_token field does not hold the cookie's token", p.what)
			}
		}
		if p.ownForms && len(fields) < 2 {
			t.Errorf("%s: %d CSRF fields, want the page's own forms' besides Sign out", p.what, len(fields))
		}
	}

	// A page whose cookie already holds a valid token keeps it.
	rec := s.do(http.MethodGet, "/inventory", "alice")
	c := csrfCookie(rec)
	r := httptest.NewRequest(http.MethodGet, "/namespaces", nil)
	r.Header.Set(auth.DefaultTokenHeader, tokenAlice)
	r.Header.Set(auth.DefaultUserHeader, "alice")
	r.AddCookie(c)
	rec = serve(s, r)
	if got := signOutToken(t, "namespaces with a cookie", rec.Body.String()); got != c.Value || csrfCookie(rec) != nil {
		t.Errorf("a valid token was replaced")
	}

	// The page of a refused identity shows no user and no form.
	strict := newStrictServer(t)
	r = httptest.NewRequest(http.MethodGet, "/inventory", nil)
	r.Header.Set(auth.DefaultTokenHeader, "refused-token")
	r.AddCookie(&http.Cookie{Name: reloginCookie, Value: "1"})
	rec = serve(strict, r)
	if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "/sign-out") {
		t.Errorf("relogin page: %d, holds a Sign out form: %v", rec.Code, strings.Contains(rec.Body.String(), "/sign-out"))
	}
}

var csrfFieldRE = regexp.MustCompile(`name="csrf_token" value="([^"]*)"`)

// checkRevoked checks that the token of user is refused everywhere after
// the sign-out (a page goes through the relogin flow), and that root's is
// not.
func checkRevoked(t *testing.T, s testServer, user string) {
	t.Helper()
	page := s.do(http.MethodGet, "/inventory", user, "Accept", "text/html")
	if page.Code != http.StatusFound || page.Header().Get("Location") != signOutPath || reloginSetCookie(page) == nil {
		t.Errorf("a page after the sign-out: %d to %q, want 302 to %s with the relogin cookie", page.Code, page.Header().Get("Location"), signOutPath)
	}
	if rec := s.do(http.MethodGet, "/api/v1/me", user); rec.Code != http.StatusUnauthorized {
		t.Errorf("the API after the sign-out: %d, want 401", rec.Code)
	}
	if rec := s.postForm(t, routeAssign, user, assignForm("team-b", "pool-a", "20Gi", "2h", "after-sign-out"), false); rec.Code != http.StatusUnauthorized {
		t.Errorf("a write after the sign-out: %d, want 401", rec.Code)
	}
	if rec := s.do(http.MethodGet, "/api/v1/me", "root"); rec.Code != http.StatusOK {
		t.Errorf("another user's token after the sign-out: %d, want 200", rec.Code)
	}
}

// TestSignOut: the portal's cookies are cleared, the token is revoked, and
// the browser is sent to the proxy's sign-out, whatever the request carries.
func TestSignOut(t *testing.T) {
	s := newTestServer(t)
	page := s.do(http.MethodGet, "/inventory", "alice")
	cookie := csrfCookie(page)
	tok := signOutToken(t, "inventory", page.Body.String())
	rec := signOut(s, "alice", cookie, tok, routeSignOut+"?rd=https://evil.example.com/&then=//evil.example.com", "Referer", testPublicURL+"/inventory?rd=https://evil.example.com/")
	if rec.Code != http.StatusSeeOther || len(rec.Header().Values("Location")) != 1 || rec.Header().Get("Location") != signOutPath {
		t.Fatalf("POST /sign-out: %d to %q, want 303 to %s", rec.Code, rec.Header().Values("Location"), signOutPath)
	}
	checkSecurityHeaders(t, rec.Header())
	checkSignOutCookies(t, rec)
	if !strings.Contains(s.logs.String(), `"msg":"signed out","user":"alice"`) {
		t.Errorf("the sign-out is not logged:\n%s", s.logs.String())
	}
	checkRevoked(t, s, "alice")
}

// checkSignOutCookies checks that rec clears the CSRF cookie and the
// relogin cookie, with the attributes their __Host- prefix requires.
func checkSignOutCookies(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	cleared := map[string]bool{}
	for _, c := range rec.Result().Cookies() {
		if c.MaxAge >= 0 || (c.Name == auth.CSRFCookieName && c.Value != "") || c.Path != "/" || !c.Secure || !c.HttpOnly || c.Domain != "" {
			t.Errorf("cookie %s not cleared: %+v", c.Name, c)
		}
		cleared[c.Name] = true
	}
	if !cleared[auth.CSRFCookieName] || !cleared[reloginCookie] || len(cleared) != 2 {
		t.Errorf("cookies cleared %v, want %s and %s", cleared, auth.CSRFCookieName, reloginCookie)
	}
}

// TestSignOutRefusals: the sign-out is a write; without the CSRF token, from
// another origin, marked cross-site, or without a session, it is refused,
// clears nothing and revokes nothing.
func TestSignOutRefusals(t *testing.T) {
	s := newTestServer(t)
	page := s.do(http.MethodGet, "/inventory", "alice")
	cookie := csrfCookie(page)
	tok := signOutToken(t, "inventory", page.Body.String())
	rootPage := s.do(http.MethodGet, "/inventory", "root")
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"no token":          signOut(s, "alice", cookie, "", ""),
		"no cookie":         signOut(s, "alice", nil, tok, ""),
		"another's token":   signOut(s, "alice", csrfCookie(rootPage), signOutToken(t, "root", rootPage.Body.String()), ""),
		"another origin":    signOut(s, "alice", cookie, tok, "", "Origin", "https://evil.example.com"),
		"no origin":         signOut(s, "alice", cookie, tok, "", "Origin", ""),
		"cross-site":        signOut(s, "alice", cookie, tok, "", "Sec-Fetch-Site", "cross-site"),
		"no session":        signOut(s, "nobody", cookie, tok, ""),
		"proxy prefix path": signOut(s, "alice", cookie, tok, "/sign-out/"),
	} {
		if rec.Code == http.StatusOK || rec.Code == http.StatusSeeOther {
			t.Errorf("%s: %d, want a refusal", name, rec.Code)
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Errorf("%s: cookies set: %v", name, rec.Result().Cookies())
		}
	}
	if rec := s.do(http.MethodGet, "/api/v1/me", "alice"); rec.Code != http.StatusOK {
		t.Errorf("a refused sign-out revoked the token: %d", rec.Code)
	}
}

// TestSignOutLinkWhileWritesDisabled: without the public URL every write is
// refused, POST /sign-out too, so the header links to GET /sign-out: the
// same redirect, which clears and revokes nothing.
func TestSignOutLinkWhileWritesDisabled(t *testing.T) {
	s := newTestServerPublicURL(t, "")
	rec := s.do(http.MethodGet, "/inventory", "alice")
	header, _, _ := strings.Cut(rec.Body.String(), "</header>")
	if !strings.Contains(header, `<a href="/sign-out" class="sign-out">Sign out</a>`) || strings.Contains(header, `action="/sign-out"`) {
		t.Errorf("header without a public URL:\n%s", header)
	}
	rec = s.do(http.MethodGet, routeSignOut+"?rd=https://evil.example.com/", "alice")
	if rec.Code != http.StatusSeeOther || len(rec.Header().Values("Location")) != 1 || rec.Header().Get("Location") != signOutPath {
		t.Errorf("GET /sign-out: %d to %q, want 303 to %s", rec.Code, rec.Header().Values("Location"), signOutPath)
	}
	checkSecurityHeaders(t, rec.Header())
	if len(rec.Result().Cookies()) != 0 {
		t.Errorf("GET /sign-out set or cleared cookies: %v", rec.Result().Cookies())
	}
	if rec := s.do(http.MethodGet, "/api/v1/me", "alice"); rec.Code != http.StatusOK {
		t.Errorf("GET /sign-out revoked the token: %d", rec.Code)
	}
	// GET and HEAD redirect, POST signs out; nothing else.
	if rec := s.do(http.MethodPut, routeSignOut, "alice"); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD, POST" {
		t.Errorf("PUT /sign-out: %d, Allow %q", rec.Code, rec.Header().Get("Allow"))
	}
}
