package portal

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/fwissem/dra-gpu-portal/internal/auth"
)

const testWritePath = "/api/v1/test-write"

// writeProbe records what a handler registered through mutating saw.
type writeProbe struct {
	called bool
	id     auth.Identity
	fresh  FreshChecker
}

// withWriteRoute registers a fake POST route through mutating.
func withWriteRoute(s testServer) *writeProbe {
	p := &writeProbe{}
	s.srv.writes["POST "+testWritePath] = s.srv.mutating(func(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
		p.called, p.id, p.fresh = true, id, fresh

		w.WriteHeader(http.StatusNoContent)
	})
	return p
}

// csrfFor returns a cookie and token issued to the identity of token.
func csrfFor(t *testing.T, s testServer, token string) (*http.Cookie, string) {
	t.Helper()
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set(auth.DefaultTokenHeader, token)
	id, err := s.srv.authn.Authenticate(r)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	tok, err := s.srv.csrf.Issue(rec, id)
	if err != nil {
		t.Fatal(err)
	}
	return rec.Result().Cookies()[0], tok
}

func postWrite(s testServer, token string, cookie *http.Cookie, csrf, body string) *httptest.ResponseRecorder {
	form := url.Values{}
	if csrf != "" {
		form.Set(auth.CSRFFieldName, csrf)
	}
	payload := form.Encode() + body
	r := httptest.NewRequest("POST", testWritePath, strings.NewReader(payload))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if token != "" {
		r.Header.Set(auth.DefaultTokenHeader, token)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, r)
	return rec
}

func TestMutatingRoute(t *testing.T) {
	s := newTestServer(t)
	p := withWriteRoute(s)
	cookie, tok := csrfFor(t, s, tokenAlice)

	rec := postWrite(s, tokenAlice, cookie, tok, "")
	if rec.Code != http.StatusNoContent || !p.called || p.id.User != "alice" {
		t.Fatalf("code %d, called %v, user %q", rec.Code, p.called, p.id.User)
	}
	checkSecurityHeaders(t, rec.Header())

	// The handler sees only the fresh methods.
	if _, ok := p.fresh.(interface {
		Can(context.Context, auth.Identity, string, string, string, string, string) (bool, error)
	}); ok {
		t.Error("cached Can reachable from a write handler")
	}
	if _, ok := p.fresh.(interface {
		CanCreatePods(context.Context, auth.Identity, string) (bool, error)
	}); ok {
		t.Error("cached CanCreatePods reachable from a write handler")
	}
	if _, ok := p.fresh.(interface {
		IsAdmin(context.Context, auth.Identity) (bool, error)
	}); ok {
		t.Error("cached IsAdmin reachable from a write handler")
	}
	if _, ok := p.fresh.(interface {
		UserNamespaces(context.Context, auth.Identity) ([]Namespace, error)
	}); ok {
		t.Error("cached UserNamespaces reachable from a write handler")
	}
	// The fresh view works.
	if ok, err := p.fresh.CanCreatePodsFresh(context.Background(), p.id, "team-b"); !ok || err != nil {
		t.Errorf("CanCreatePodsFresh = %v, %v", ok, err)
	}
	if list, err := p.fresh.UserNamespacesFresh(context.Background(), p.id); err != nil || len(list) != 2 {
		t.Errorf("UserNamespacesFresh = %+v, %v", list, err)
	}
	if ok, _ := p.fresh.IsAdminFresh(context.Background(), p.id); ok {
		t.Error("alice is not an admin")
	}
}

func TestMutatingRouteRefusals(t *testing.T) {
	s := newTestServer(t)
	p := withWriteRoute(s)
	cookie, tok := csrfFor(t, s, tokenAlice)
	_, rootTok := csrfFor(t, s, tokenRoot)
	rootCookie, _ := csrfFor(t, s, tokenRoot)

	for name, tt := range map[string]struct {
		rec  *httptest.ResponseRecorder
		code int
	}{
		"missing CSRF token":        {postWrite(s, tokenAlice, cookie, "", ""), http.StatusForbidden},
		"missing CSRF cookie":       {postWrite(s, tokenAlice, nil, tok, ""), http.StatusForbidden},
		"another user's CSRF token": {postWrite(s, tokenAlice, rootCookie, rootTok, ""), http.StatusForbidden},
		"no identity":               {postWrite(s, "", cookie, tok, ""), http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			if tt.rec.Code != tt.code {
				t.Fatalf("code = %d, want %d", tt.rec.Code, tt.code)
			}
			checkSecurityHeaders(t, tt.rec.Header())
		})
	}
	if p.called {
		t.Fatal("handler reached by a refused request")
	}

	// A token revoked after being cached is refused on writes at once.
	if rec := s.do("GET", "/api/v1/me", "alice"); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	s.tokens.mu.Lock()
	s.tokens.revoked[tokenAlice] = true
	s.tokens.mu.Unlock()
	if rec := s.do("GET", "/api/v1/me", "alice"); rec.Code != 200 {
		t.Fatal("read route should still use the cached identity")
	}
	if rec := postWrite(s, tokenAlice, cookie, tok, ""); rec.Code != http.StatusUnauthorized || p.called {
		t.Fatalf("write with a revoked token: %d", rec.Code)
	}

	// A failing token review is 503.
	s.tokens.mu.Lock()
	s.tokens.revoked[tokenAlice] = false
	s.tokens.err = errors.New("api down")
	s.tokens.mu.Unlock()
	if rec := postWrite(s, tokenAlice, cookie, tok, ""); rec.Code != http.StatusServiceUnavailable || p.called {
		t.Fatalf("write during a review outage: %d", rec.Code)
	}
}

func TestMutatingBodyLimit(t *testing.T) {
	s := newTestServer(t)
	cookie, tok := csrfFor(t, s, tokenAlice)
	var readErr error
	s.srv.writes["POST "+testWritePath] = s.srv.mutating(func(_ http.ResponseWriter, r *http.Request, _ auth.Identity, _ FreshChecker) {
		_, readErr = io.Copy(io.Discard, r.Body)
	})
	r := httptest.NewRequest("POST", testWritePath, strings.NewReader(strings.Repeat("a", MaxWriteBodyBytes+1)))
	r.Header.Set(auth.DefaultTokenHeader, tokenAlice)
	r.Header.Set(auth.CSRFHeaderName, tok)
	r.AddCookie(cookie)
	s.handler.ServeHTTP(httptest.NewRecorder(), r)
	var maxErr *http.MaxBytesError
	if !errors.As(readErr, &maxErr) {
		t.Fatalf("body not limited to %d bytes: %v", MaxWriteBodyBytes, readErr)
	}
}

func TestMethodsOnWritePath(t *testing.T) {
	s := newTestServer(t)
	withWriteRoute(s)
	rec := s.do("GET", testWritePath, "alice")
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
		t.Fatalf("GET on a write path: %d, Allow %q", rec.Code, rec.Header().Get("Allow"))
	}
	rec = s.do("PUT", "/api/v1/me", "alice")
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("PUT on a read path: %d, Allow %q", rec.Code, rec.Header().Get("Allow"))
	}
}

// TestEveryWriteRouteIsWrapped checks the route table: every non-GET route
// goes through mutating, and the form routes are there.
func TestEveryWriteRouteIsWrapped(t *testing.T) {
	s := newTestServer(t)
	for _, want := range []string{"POST " + routeAssign, "POST " + routeRelease, "POST " + routeRenew,
		"POST " + routeAdminRenew, "POST " + routeAdminDelete, "POST " + routeAdminQuotaCreate, "POST " + routeAdminQuotaUpdate,
		"POST " + routeAdminQuotaDelete, "POST " + routeAdminPoolCreate} {
		if _, ok := s.srv.writes[want]; !ok {
			t.Errorf("write route %q is missing", want)
		}
	}
	for key, h := range s.srv.writes {
		method, path, ok := strings.Cut(key, " ")
		if !ok || method == http.MethodGet || method == http.MethodHead || !strings.HasPrefix(path, "/") {
			t.Errorf("write route %q: want \"METHOD /path\" with a method other than GET or HEAD", key)
		}
		if _, ok := h.(*mutatingHandler); !ok {
			t.Errorf("write route %q is not registered through mutating", key)
		}
	}
	for path := range s.srv.api {
		if _, ok := s.srv.writes["POST "+path]; ok {
			t.Logf("path %s has both read and write routes", path)
		}
	}
	// The check itself catches an unwrapped route.
	s.srv.writes["POST /api/v1/bad"] = http.NotFoundHandler()
	if _, ok := s.srv.writes["POST /api/v1/bad"].(*mutatingHandler); ok {
		t.Fatal("an unwrapped handler passed the check")
	}
}

func TestMutatingRouteOrigin(t *testing.T) {
	s := newTestServer(t)
	p := withWriteRoute(s)
	cookie, tok := csrfFor(t, s, tokenAlice)
	post := func(origin, host, forwardedHost string) int {
		form := url.Values{auth.CSRFFieldName: {tok}}
		r := httptest.NewRequest("POST", testWritePath, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set(auth.DefaultTokenHeader, tokenAlice)
		r.AddCookie(cookie)
		r.Host = host
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if forwardedHost != "" {
			r.Header.Set("X-Forwarded-Host", forwardedHost)
		}
		rec := httptest.NewRecorder()
		s.handler.ServeHTTP(rec, r)
		return rec.Code
	}
	for _, tt := range []struct {
		name, origin, host, forwarded string
		ok                            bool
	}{
		{"no Origin", "", "portal.example.com", "", true},
		{"same host", "https://portal.example.com", "portal.example.com", "", true},
		{"same host, default port", "https://portal.example.com:443", "portal.example.com", "", true},
		{"same host, case", "https://Portal.Example.com", "portal.example.com", "", true},
		{"forwarded host ignored", "https://portal.example.com", "10.0.0.1:8443", "portal.example.com", false},
		{"same host, forwarded host ignored", "https://portal.example.com", "portal.example.com", "evil.example.com", true},
		{"foreign origin", "https://evil.example.com", "portal.example.com", "", false},
		{"foreign origin, forged forwarded host", "https://evil.example.com", "portal.example.com", "evil.example.com", false},
		{"sibling route", "https://other.apps.example.com", "portal.apps.example.com", "", false},
		{"other port", "https://portal.example.com:8443", "portal.example.com", "", false},
		{"null origin", "null", "portal.example.com", "", false},
		{"not a URL", "https://%zz", "portal.example.com", "", false},
		{"other scheme", "ftp://portal.example.com", "portal.example.com", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p.called = false
			code := post(tt.origin, tt.host, tt.forwarded)
			if tt.ok && (code != http.StatusNoContent || !p.called) {
				t.Fatalf("code %d, called %v; want the write to go through", code, p.called)
			}
			if !tt.ok && (code != http.StatusForbidden || p.called) {
				t.Fatalf("code %d, called %v; want 403 before the handler", code, p.called)
			}
		})
	}
}
