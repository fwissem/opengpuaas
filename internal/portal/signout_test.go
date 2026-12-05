package portal

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/internal/auth"
)

// mainContent is the part of a page after its header, which holds the Sign
// out form on every page that shows a user.
func mainContent(body string) string {
	if _, after, ok := strings.Cut(body, `<main class="pf-v6-c-page__main" id="main" tabindex="-1">`); ok {
		return after
	}
	return body
}

// wantInOrder checks that body holds every string of wants, in that order.
func wantInOrder(t *testing.T, what, body string, wants ...string) {
	t.Helper()
	rest := body
	for _, w := range wants {
		_, after, ok := strings.Cut(rest, w)
		if !ok {
			t.Errorf("%s: lacks %q after the parts before it:\n%s", what, w, body)
			return
		}
		rest = after
	}
}

var signOutForm = regexp.MustCompile(`<form method="post" action="/sign-out" class="inline-form sign-out">\s*<input type="hidden" name="csrf_token" value="([^"]*)">\s*<button type="submit" class="pf-v6-c-button pf-m-secondary pf-m-small"><span class="pf-v6-c-button__text">Sign out</span></button>\s*</form>`)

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
	t.Parallel()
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
		{"assign, namespace and pool chosen", "alice", "/assign?namespace=team-b&pool=pool-a", true},
		{"confirm", "alice", "/namespaces/team-b/assignments/busy/release?uid=" + string(busy.UID), true},
		{"message", "alice", "/namespaces/team-b/assignments/busy/release?uid=00000000-0000-4000-8000-999999999999", false},
		{"admin", "root", "/admin", true},
		{"admin fragmentation", "root", "/admin/fragmentation", false},
		{"admin pools", "root", "/admin/pools", false},
		{"admin settings", "root", "/admin/settings", false},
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
	t.Parallel()
	s := newTestServer(t)
	page := s.do(http.MethodGet, "/inventory", "alice")
	cookie := csrfCookie(page)
	tok := signOutToken(t, "inventory", page.Body.String())
	rec := signOut(s, "alice", cookie, tok, routeSignOut+"?rd=https://evil.example.com/&then=//evil.example.com", "Referer", testPublicURL+"/inventory?rd=https://evil.example.com/")
	// A page, not a redirect: the form's navigation must not be redirected
	// out of the origin (form-action 'self' applies to every redirect).
	body := rec.Body.String()
	if rec.Code != http.StatusOK || rec.Header().Get("Location") != "" {
		t.Fatalf("POST /sign-out: %d to %q, want 200 with the Signed out page", rec.Code, rec.Header().Values("Location"))
	}
	for _, want := range []string{"<h1>Signed out</h1>", `<meta http-equiv="refresh" content="1;url=/oauth/sign_out">`, `<a href="/oauth/sign_out">Continue</a>`, "On a shared computer, close the browser",
		"You are signed out of the portal and are being signed out of the cluster's login; press Continue if nothing happens."} {
		if !strings.Contains(body, want) {
			t.Errorf("the Signed out page lacks %q:\n%s", want, body)
		}
	}
	for _, bad := range []string{"evil", `action="/sign-out"`, `<span class="user-name">alice`} {
		if strings.Contains(body, bad) {
			t.Errorf("the Signed out page holds %q", bad)
		}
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
	t.Parallel()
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
	t.Parallel()
	s := newTestServerPublicURL(t, "")
	rec := s.do(http.MethodGet, "/inventory", "alice")
	header, _, _ := strings.Cut(rec.Body.String(), "</header>")
	if !strings.Contains(header, `<a href="/sign-out" class="pf-v6-c-button pf-m-secondary pf-m-small">`) || strings.Contains(header, `action="/sign-out"`) {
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

// TestSignOutPage: GET /sign-out, the header's link of a page without a
// CSRF token, shows the POST form with the cookie's token, and signs nobody
// out by itself.
func TestSignOutPage(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	rec := s.do(http.MethodGet, routeSignOut+"?rd=https://evil.example.com/", "alice")
	body := rec.Body.String()
	if rec.Code != http.StatusOK || rec.Header().Get("Location") != "" || !strings.Contains(body, "<h1>Sign out</h1>") {
		t.Fatalf("GET /sign-out: %d to %q\n%s", rec.Code, rec.Header().Get("Location"), body)
	}
	checkSecurityHeaders(t, rec.Header())
	cookie := csrfCookie(rec)
	if cookie == nil {
		t.Fatal("GET /sign-out sets no CSRF cookie")
	}
	main := mainContent(body)
	if !strings.Contains(main, `<form method="post" action="/sign-out"`) || !strings.Contains(main, `name="csrf_token" value="`+cookie.Value+`"`) || strings.Contains(body, "evil") {
		t.Errorf("GET /sign-out: the page lacks the POST form with the cookie's token:\n%s", main)
	}
	if strings.Contains(body, "http-equiv") {
		t.Error("GET /sign-out moves on by itself")
	}
	if rec := s.do(http.MethodGet, "/api/v1/me", "alice"); rec.Code != http.StatusOK {
		t.Errorf("GET /sign-out revoked the token: %d", rec.Code)
	}
	// Its form signs out.
	if rec := signOut(s, "alice", cookie, cookie.Value, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<h1>Signed out</h1>") {
		t.Errorf("the page's form: %d", rec.Code)
	}
	checkRevoked(t, s, "alice")
}

// TestSignOutOnRefusedWritePage: the message page of a refused write shows
// the Sign out form with the token of the cookie the request carried; a
// page rendered without a token links to GET /sign-out instead of showing
// an empty form.
func TestSignOutOnRefusedWritePage(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	idle := idleAssignment(s, "team-b", "gpu-x")
	form := releaseForm(idle)
	form.Set("uid", "00000000-0000-4000-8000-999999999999")
	cookie, tok := csrfFor(t, s, tokenAlice)
	form.Set(auth.CSRFFieldName, tok)
	r := httptest.NewRequest(http.MethodPost, "/namespaces/team-b/assignments/gpu-x/release", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set(auth.DefaultTokenHeader, tokenAlice)
	r.Header.Set("Origin", testPublicURL)
	r.AddCookie(cookie)
	rec := serve(s, r)
	if rec.Code != http.StatusConflict {
		t.Fatalf("a release of another version: %d", rec.Code)
	}
	if got := signOutToken(t, "refused release", rec.Body.String()); got != cookie.Value {
		t.Error("the refused write's page carries another token than the request's cookie")
	}

	// A page without a token (no identity in the request's context).
	page := httptest.NewRecorder()
	s.srv.renderStatus(page, httptest.NewRequest(http.MethodPost, "/x", nil), http.StatusConflict, "message", pageData{User: "alice", Message: &messagePage{Title: "t", Text: "x", Back: routeInventory}})
	header, _, _ := strings.Cut(page.Body.String(), "</header>")
	if !strings.Contains(header, `<a href="/sign-out" class="pf-v6-c-button pf-m-secondary pf-m-small">`) || strings.Contains(header, `<form`) {
		t.Errorf("a page without a token:\n%s", header)
	}
}

// TestSignOutNotRecorded (F13): a sign-out the deny list refuses (the user
// holds auth.MaxRevokedPerUser live entries) answers 503 saying the user is
// still signed in, keeps the cookies, logs the error, and the token stays
// accepted; it does not show "Signed out".
func TestSignOutNotRecorded(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	post := func(token string) *httptest.ResponseRecorder {
		s.clk.Advance(time.Second) // within alice's 60 writes a minute
		cookie, tok := csrfFor(t, s, token)
		r := httptest.NewRequest(http.MethodPost, routeSignOut, strings.NewReader(url.Values{auth.CSRFFieldName: {tok}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set(auth.DefaultTokenHeader, token)
		r.Header.Set("Origin", testPublicURL)
		r.AddCookie(cookie)
		return serve(s, r)
	}
	for i := range auth.MaxRevokedPerUser {
		if rec := post(fmt.Sprint(tokenAlice, "-", i)); rec.Code != http.StatusOK {
			t.Fatalf("sign-out %d: %d", i, rec.Code)
		}
	}
	last := fmt.Sprint(tokenAlice, "-", auth.MaxRevokedPerUser)
	rec := post(last)
	body := rec.Body.String()
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(body, "still signed in") || strings.Contains(body, "<h1>Signed out</h1>") {
		t.Errorf("a sign-out the list refuses: %d\n%s", rec.Code, body)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Errorf("a sign-out not recorded clears cookies: %v", rec.Result().Cookies())
	}
	if !strings.Contains(body, "Sign out again in a minute") || strings.Contains(body, "close the browser") {
		t.Errorf("the refusal's advice:\n%s", body)
	}
	logs := s.logs.String()
	if strings.Count(logs, `"msg":"signing out: the token could not be revoked"`) != 1 || strings.Contains(logs, "sign-out failed with 503") {
		t.Errorf("the refusal is not logged exactly once:\n%s", logs)
	}
	r := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	r.Header.Set(auth.DefaultTokenHeader, last)
	if rec := serve(s, r); rec.Code != http.StatusOK {
		t.Errorf("the token whose sign-out was refused: %d, want still accepted", rec.Code)
	}
}

// TestSignOutRefusedCountedAndLogged: every refused sign-out counts in
// opengpuaas_portal_signouts_refused_total by reason; a full list, which
// refuses every sign-out, is logged at most once a minute, a user's full
// share every time. Not parallel: it reads the package's counters.
func TestSignOutRefusedCountedAndLogged(t *testing.T) {
	s := newTestServer(t)
	list, user := signOutsRefused.WithLabelValues("list"), signOutsRefused.WithLabelValues("user")
	listBefore, userBefore := counter(t, list), counter(t, user)
	full := fmt.Errorf("signing out user alice: %w", auth.ErrRevokedListFull)
	for range 3 {
		s.srv.signOutRefused("alice", full)
	}
	s.clk.Advance(61 * time.Second)
	s.srv.signOutRefused("alice", full)
	s.srv.signOutRefused("bob", fmt.Errorf("signing out user bob: %w", auth.ErrRevokedUserFull))
	if got := counter(t, list) - listBefore; got != 4 {
		t.Errorf("list refusals counted %v, want 4", got)
	}
	if got := counter(t, user) - userBefore; got != 1 {
		t.Errorf("user refusals counted %v, want 1", got)
	}
	logs := s.logs.String()
	if n := strings.Count(logs, `"reason":"list"`); n != 2 {
		t.Errorf("a full list logged %d times over 61 s, want 2 (at most once a minute):\n%s", n, logs)
	}
	if n := strings.Count(logs, `"reason":"user"`); n != 1 {
		t.Errorf("a user's full share logged %d times, want 1", n)
	}
}

// TestSignOutUnavailableIsLogged: a sign-out that fails with 503 (the token
// review failed) says so in the log, and signs nobody out.
func TestSignOutUnavailableIsLogged(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	page := s.do(http.MethodGet, "/inventory", "alice")
	cookie, tok := csrfCookie(page), signOutToken(t, "inventory", page.Body.String())
	s.tokens.mu.Lock()
	s.tokens.err = errTest
	s.tokens.mu.Unlock()
	if rec := signOut(s, "alice", cookie, tok, ""); rec.Code != http.StatusServiceUnavailable || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("POST /sign-out with the API down: %d, cookies %v", rec.Code, rec.Result().Cookies())
	}
	if n := strings.Count(s.logs.String(), `"msg":"sign-out failed with 503: the user stays signed in"`); n != 1 {
		t.Errorf("the failed sign-out logged %d times, want once:\n%s", n, s.logs.String())
	}
}
