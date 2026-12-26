package portal

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/auth"
)

// Tokens of strictReviewer, beside tokenAlice.
const (
	tokenWideScopes  = "sha256~wide-0123456789"
	tokenOtherClient = "sha256~other-client-0123456789"
	tokenNoObject    = "sha256~no-object-0123456789"
)

// strictReviewer authenticates tokenAlice and the tokens above as alice,
// tokenWideScopes with broader scopes than the portal's.
type strictReviewer struct{}

func (strictReviewer) Create(_ context.Context, tr *authenticationv1.TokenReview, _ metav1.CreateOptions) (*authenticationv1.TokenReview, error) {
	out := tr.DeepCopy()
	scopes := auth.ParseScopes(auth.DefaultRequiredScopes)
	switch tr.Spec.Token {
	case tokenAlice, tokenOtherClient, tokenNoObject:
	case tokenWideScopes:
		scopes = []string{"user:full"}
	default:
		return out, nil
	}
	out.Status.Authenticated = true
	out.Status.User = authenticationv1.UserInfo{Username: alice.User, Groups: alice.Groups,
		Extra: map[string]authenticationv1.ExtraValue{"scopes.authorization.openshift.io": scopes}}
	return out, nil
}

// tokenObjects holds the OAuthAccessToken objects of strictReviewer's
// tokens: tokenOtherClient's names another client, tokenNoObject has none.
type tokenObjects struct{}

func (tokenObjects) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	clients := map[string]string{tokenAlice: "opengpuaas", tokenWideScopes: "opengpuaas", tokenOtherClient: "console"}
	for tok, c := range clients {
		if name, _ := auth.AccessTokenObjectName(tok); name == key.Name {
			u := obj.(*unstructured.Unstructured)
			u.Object["clientName"] = c
			u.Object["userName"] = alice.User
			return nil
		}
	}
	return apierrors.NewNotFound(schema.GroupResource{Group: "oauth.openshift.io", Resource: "oauthaccesstokens"}, key.Name)
}

// newStrictServer is newTestServer with the OAuth client and scope checks
// of a deployed portal.
func newStrictServer(t *testing.T) testServer {
	t.Helper()
	s := newTestServer(t)
	s.srv.authn = auth.NewAuthenticator(strictReviewer{}, auth.AuthenticatorOptions{
		UserHeader: auth.DefaultUserHeader, CacheTTL: time.Minute, Timeout: time.Second,
		OAuthClient: "opengpuaas", Tokens: tokenObjects{}, Now: s.clk.Now})
	return s
}

// refusedRequests are page requests whose identity is refused, one per
// reason.
func refusedRequests() map[string]func() *http.Request {
	page := func(token, user string) func() *http.Request {
		return func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/inventory", nil)
			r.Header.Set("Accept", "text/html,application/xhtml+xml,*/*;q=0.8")
			if token != "" {
				r.Header.Set(auth.DefaultTokenHeader, token)
			}
			if user != "" {
				r.Header.Set(auth.DefaultUserHeader, user)
			}
			return r
		}
	}
	twice := func() *http.Request {
		r := page(tokenAlice, "alice")()
		r.Header.Add(auth.DefaultTokenHeader, tokenAlice)
		return r
	}
	return map[string]func() *http.Request{
		"no token":                 page("", "alice"),
		"token not authenticated":  page("sha256~unknown-0123456789", ""),
		"malformed token":          page("not a token", ""),
		"user header mismatch":     page(tokenAlice, "root"),
		"other scopes":             page(tokenWideScopes, "alice"),
		"another OAuth client":     page(tokenOtherClient, "alice"),
		"no access token object":   page(tokenNoObject, "alice"),
		"not an OpenShift token":   page("legacy-0123456789", "alice"),
		"token header given twice": twice,
	}
}

// reloginSetCookie returns the relogin cookie the response sets, or nil.
func reloginSetCookie(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == reloginCookie {
			return c
		}
	}
	return nil
}

// wantLocation fails unless the response's Location is exactly want, or
// absent when want is empty.
func wantLocation(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	got := rec.Header().Values("Location")
	if (want == "" && len(got) != 0) || (want != "" && (len(got) != 1 || got[0] != want)) {
		t.Fatalf("Location = %q, want %q", got, want)
	}
}

func TestRefusedPageRedirectsToSignOut(t *testing.T) {
	t.Parallel()
	s := newStrictServer(t)
	// The strict server accepts tokenAlice.
	if rec := s.do(http.MethodGet, "/inventory", "alice"); rec.Code != http.StatusOK {
		t.Fatalf("a valid token: code %d", rec.Code)
	}
	for name, req := range refusedRequests() {
		t.Run(name, func(t *testing.T) {
			// serial: one server with identity and relogin caches shared by the rows
			rec := serve(s, req())
			if rec.Code != http.StatusFound {
				t.Fatalf("code %d, want 302; body %q", rec.Code, rec.Body.String())
			}
			wantLocation(t, rec, signOutPath)
			c := reloginSetCookie(rec)
			if c == nil {
				t.Fatal("no relogin cookie set")
			}
			if c.Path != "/" || c.MaxAge != reloginMaxAge || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
				t.Fatalf("relogin cookie %+v", c)
			}
			checkSecurityHeaders(t, rec.Header())

			// The browser comes back, refused again, with the cookie: the
			// page, no redirect.
			r := req()
			r.AddCookie(&http.Cookie{Name: reloginCookie, Value: "1"})
			rec = serve(s, r)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("second refusal: code %d, want 401", rec.Code)
			}
			wantLocation(t, rec, "")
			body := rec.Body.String()
			for _, want := range []string{
				"Your OpenShift session could not be used for this portal (it may belong to an earlier installation or have expired).",
				`<a href="/oauth/sign_out">Sign in again</a>`,
			} {
				if !strings.Contains(body, want) {
					t.Fatalf("second refusal: page lacks %q:\n%s", want, body)
				}
			}
			if strings.Contains(noPortalScript(body), "<script") || strings.Contains(body, "alice") || strings.Contains(body, `pf-m-blue`) {
				t.Fatalf("second refusal: page holds a script or user data:\n%s", body)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
				t.Fatalf("second refusal: content type %q", ct)
			}
			if reloginSetCookie(rec) != nil {
				t.Fatal("second refusal: the cookie is set again")
			}
			checkSecurityHeaders(t, rec.Header())
		})
	}
	logs := s.logs.String()
	for _, tok := range []string{tokenAlice, tokenWideScopes, tokenOtherClient, tokenNoObject, "unknown-0123456789", "legacy-0123456789", "not a token"} {
		if strings.Contains(logs, tok) {
			t.Fatalf("log holds a token:\n%s", logs)
		}
	}
	for _, want := range []string{"sending the browser to sign out", "showing the sign-in page", "token issued to another OAuth client", "token scopes are not the required ones"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("log lacks %q:\n%s", want, logs)
		}
	}
}

func TestRefusedRequestKinds(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, tt := range []struct {
		name, method, path, accept string
		redirect                   bool
	}{
		{"root, browser", http.MethodGet, "/", "text/html,*/*;q=0.8", true},
		{"page, no Accept", http.MethodGet, "/namespaces", "", true},
		{"page, HEAD", http.MethodHead, "/inventory", "text/html", true},
		{"admin page", http.MethodGet, "/admin", "TEXT/HTML", true},
		{"page, JSON wanted", http.MethodGet, "/inventory", "application/json", false},
		{"API path, browser", http.MethodGet, "/api/v1/me", "text/html", false},
		{"API path, no Accept", http.MethodGet, "/api/v1/inventory", "", false},
		{"unknown API path", http.MethodGet, "/api/v2/x", "text/html", false},
		{"POST to a read route", http.MethodPost, "/inventory", "text/html", false},
		{"DELETE", http.MethodDelete, "/inventory", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// serial: one server with identity and relogin caches shared by the rows
			for _, cookie := range []bool{false, true} {
				r := httptest.NewRequest(tt.method, tt.path, nil)
				r.Header.Set(auth.DefaultTokenHeader, "sha256~unknown-0123456789")
				if tt.accept != "" {
					r.Header.Set("Accept", tt.accept)
				}
				if cookie {
					r.AddCookie(&http.Cookie{Name: reloginCookie, Value: "1"})
				}
				rec := serve(s, r)
				switch {
				case tt.redirect && !cookie:
					if rec.Code != http.StatusFound {
						t.Fatalf("code %d, want 302", rec.Code)
					}
					wantLocation(t, rec, signOutPath)
				case tt.redirect:
					if rec.Code != http.StatusUnauthorized || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
						t.Fatalf("with the cookie: code %d, type %q, want the HTML page", rec.Code, rec.Header().Get("Content-Type"))
					}
					wantLocation(t, rec, "")
				default:
					if strings.HasPrefix(tt.path, "/api/") {
						if rec.Code != http.StatusUnauthorized || rec.Body.String() != "unauthorized\n" {
							t.Fatalf("cookie %v: code %d body %q, want the plain 401", cookie, rec.Code, rec.Body.String())
						}
					} else {
						// Not an API path: the page that asks to reload.
						wantRefusalPage(t, rec, http.StatusUnauthorized, textSignInAgain)
					}
					wantLocation(t, rec, "")
					if reloginSetCookie(rec) != nil {
						t.Fatalf("cookie %v: relogin cookie set", cookie)
					}
				}
			}
		})
	}
}

func TestRefusedWriteUnchanged(t *testing.T) {
	t.Parallel()
	// A write keeps its own guard: a refused identity is a 401 (here after
	// the origin check), the page that asks to reload, never a redirect.
	s := newTestServer(t)
	for _, cookie := range []bool{false, true} {
		r := httptest.NewRequest(http.MethodPost, routeAssign, strings.NewReader("namespace=team-b"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Accept", "text/html")
		r.Header.Set("Origin", s.srv.publicOrigin)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set(auth.DefaultTokenHeader, "sha256~unknown-0123456789")
		if cookie {
			r.AddCookie(&http.Cookie{Name: reloginCookie, Value: "1"})
		}
		rec := serve(s, r)
		wantRefusalPage(t, rec, http.StatusUnauthorized, textSignInAgain)
		wantLocation(t, rec, "")
		if reloginSetCookie(rec) != nil {
			t.Fatalf("cookie %v: relogin cookie set", cookie)
		}
	}
}

func TestUnavailableIdentityPageIs503(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.tokens.mu.Lock()
	s.tokens.err = errors.New("synthetic-upstream-detail")
	s.tokens.mu.Unlock()
	for _, cookie := range []bool{false, true} {
		r := httptest.NewRequest(http.MethodGet, "/inventory", nil)
		r.Header.Set("Accept", "text/html")
		r.Header.Set(auth.DefaultTokenHeader, tokenAlice)
		if cookie {
			r.AddCookie(&http.Cookie{Name: reloginCookie, Value: "1"})
		}
		rec := serve(s, r)
		wantRefusalPage(t, rec, http.StatusServiceUnavailable, textUnavailable)
		wantLocation(t, rec, "")
		if reloginSetCookie(rec) != nil {
			t.Fatalf("cookie %v: relogin cookie touched", cookie)
		}
	}
	if strings.Contains(s.logs.String(), "synthetic-upstream-detail") {
		t.Fatal("page refusal logged external error details")
	}
}

// failingTokenObjects fails every read of an OAuthAccessToken object, as a
// timeout or an overloaded API server would.
type failingTokenObjects struct{}

func (failingTokenObjects) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return apierrors.NewTimeoutError("the server was too slow", 1)
}

// TestTokenObjectFailureIsNotARefusal: a failed read of the token's record is
// an outage, so a page answers 503 and the user's session is not signed out.
func TestTokenObjectFailureIsNotARefusal(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.srv.authn = auth.NewAuthenticator(strictReviewer{}, auth.AuthenticatorOptions{
		UserHeader: auth.DefaultUserHeader, CacheTTL: time.Minute, Timeout: time.Second,
		OAuthClient: "opengpuaas", Tokens: failingTokenObjects{}, Now: s.clk.Now})
	r := httptest.NewRequest(http.MethodGet, "/inventory", nil)
	r.Header.Set("Accept", "text/html")
	r.Header.Set(auth.DefaultTokenHeader, tokenAlice)
	r.Header.Set(auth.DefaultUserHeader, "alice")
	rec := serve(s, r)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code %d, want 503", rec.Code)
	}
	wantLocation(t, rec, "")
	if reloginSetCookie(rec) != nil {
		t.Fatal("relogin cookie set on an outage")
	}
}

func TestAcceptedIdentityClearsRelogin(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, path := range []string{"/inventory", "/api/v1/me"} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set(auth.DefaultTokenHeader, tokenAlice)
		r.Header.Set(auth.DefaultUserHeader, "alice")
		r.AddCookie(&http.Cookie{Name: reloginCookie, Value: "1"})
		rec := serve(s, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: code %d", path, rec.Code)
		}
		c := reloginSetCookie(rec)
		if c == nil || c.MaxAge >= 0 || c.Path != "/" || !c.Secure || !c.HttpOnly {
			t.Fatalf("%s: relogin cookie not cleared: %+v", path, c)
		}
	}
	// Without the cookie, it is not set (the page sets no cookie at all: the
	// Sign out link needs no CSRF token).
	if rec := s.do(http.MethodGet, "/inventory", "alice"); reloginSetCookie(rec) != nil || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("cookies set without a relogin cookie: %v", rec.Result().Cookies())
	}
}

func TestStaticNeedsNoIdentity(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	r := httptest.NewRequest(http.MethodGet, "/static/portal.css", nil)
	r.Header.Set(auth.DefaultTokenHeader, "sha256~unknown-0123456789")
	r.Header.Set("Accept", "text/html")
	rec := serve(s, r)
	if rec.Code != http.StatusOK || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("static: code %d cookies %v", rec.Code, rec.Result().Cookies())
	}
	wantLocation(t, rec, "")
}

func TestReloginIgnoresRedirectParameters(t *testing.T) {
	t.Parallel()
	// No value of the request reaches the Location: no open redirect.
	s := newTestServer(t)
	for _, target := range []string{"/inventory?rd=https://evil.example.com", "/namespaces?next=//evil.example.com", "/assign?rd=%2F%2Fevil.example.com"} {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.Header.Set("Accept", "text/html")
		r.Header.Set("X-Forwarded-Host", "evil.example.com")
		r.Header.Set("Referer", "https://evil.example.com/")
		rec := serve(s, r)
		if rec.Code != http.StatusFound {
			t.Fatalf("%s: code %d", target, rec.Code)
		}
		wantLocation(t, rec, signOutPath)
	}
}
