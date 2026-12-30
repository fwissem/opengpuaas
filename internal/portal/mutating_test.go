package portal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/internal/auth"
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
	s.srv.writes["POST "+testWritePath] = s.srv.mutating(func(w http.ResponseWriter, _ *http.Request, id auth.Identity, fresh FreshChecker) {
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
	r.Header.Set("Origin", testPublicURL)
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
	t.Parallel()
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
	if list, err := p.fresh.UserNamespacesFresh(context.Background(), p.id); err != nil || len(list) != 3 {
		t.Errorf("UserNamespacesFresh = %+v, %v", list, err)
	}
	if ok, _ := p.fresh.IsAdminFresh(context.Background(), p.id); ok {
		t.Error("alice is not an admin")
	}
}

func TestMutatingRouteRefusals(t *testing.T) {
	t.Parallel()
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
			// serial: rows read prebuilt recorders; checks follow the loop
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
	s.tokens.err = errors.New("synthetic-review-detail")
	s.tokens.mu.Unlock()
	if rec := postWrite(s, tokenAlice, cookie, tok, ""); rec.Code != http.StatusServiceUnavailable || p.called {
		t.Fatalf("write during a review outage: %d", rec.Code)
	}
	if strings.Contains(s.logs.String(), "synthetic-review-detail") {
		t.Fatal("authentication refusal logged external error details")
	}
	if !strings.Contains(s.logs.String(), "identity unavailable") {
		t.Fatal("missing authentication outage category")
	}
}

func TestMutatingBodyLimit(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cookie, tok := csrfFor(t, s, tokenAlice)
	var readErr error
	s.srv.writes["POST "+testWritePath] = s.srv.mutating(func(_ http.ResponseWriter, r *http.Request, _ auth.Identity, _ FreshChecker) {
		_, readErr = io.Copy(io.Discard, r.Body)
	})
	r := httptest.NewRequest("POST", testWritePath, strings.NewReader(strings.Repeat("a", MaxWriteBodyBytes+1)))
	r.Header.Set(auth.DefaultTokenHeader, tokenAlice)
	r.Header.Set(auth.CSRFHeaderName, tok)
	r.Header.Set("Origin", testPublicURL)
	r.AddCookie(cookie)
	s.handler.ServeHTTP(httptest.NewRecorder(), r)
	var maxErr *http.MaxBytesError
	if !errors.As(readErr, &maxErr) {
		t.Fatalf("body not limited to %d bytes: %v", MaxWriteBodyBytes, readErr)
	}
}

// TestWriteBurstIsLimitedBeforeTheTokenReview (F7): a burst of writes with
// one token costs at most tokenWriteRateLimit fresh token reviews, on a
// route whose handler applies no limit of its own (as sign-out); the rest
// are 429 before any review.
func TestWriteBurstIsLimitedBeforeTheTokenReview(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cookie, tok := csrfFor(t, s, tokenAlice)
	s.srv.writes["POST "+testWritePath] = s.srv.mutating(func(w http.ResponseWriter, _ *http.Request, _ auth.Identity, _ FreshChecker) {
		w.WriteHeader(http.StatusNoContent)
	})
	before := s.tokens.calls
	codes := map[int]int{}
	for range 100 {
		r := httptest.NewRequest("POST", testWritePath, nil)
		r.Header.Set(auth.DefaultTokenHeader, tokenAlice)
		r.Header.Set(auth.CSRFHeaderName, tok)
		r.Header.Set("Origin", testPublicURL)
		r.AddCookie(cookie)
		rec := httptest.NewRecorder()
		s.handler.ServeHTTP(rec, r)
		codes[rec.Code]++
	}
	if got := s.tokens.calls - before; got > 60 {
		t.Errorf("%d token reviews for 100 writes with one token, want at most 60", got)
	}
	if codes[http.StatusTooManyRequests] == 0 || codes[http.StatusNoContent] == 0 {
		t.Errorf("answers %v, want writes then 429", codes)
	}
}

// TestMultipartWriteIsRefused: no page posts multipart, so a multipart body,
// which the field cap's ParseForm does not read, is refused with 415 before
// any handler parses it.
func TestMultipartWriteIsRefused(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cookie, tok := csrfFor(t, s, tokenAlice)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range map[string]string{auth.CSRFFieldName: tok, fieldNamespace: "team-b", fieldPool: "pool-a", fieldSize: "20Gi",
		fieldDuration: "1h", fieldName: strings.Repeat("a", 900<<10)} {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", routeAssign, &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.Header.Set(auth.DefaultTokenHeader, tokenAlice)
	r.Header.Set("Origin", testPublicURL)
	r.AddCookie(cookie)
	if rec := serve(s, r); rec.Code != http.StatusUnsupportedMediaType || len(s.kube.created) != 0 {
		t.Errorf("a multipart write with a 900 KB field: %d, want 415", rec.Code)
	}
}

// writeAs posts to testWritePath with token, its CSRF cookie and token, from
// origin.
func writeAs(s testServer, token string, cookie *http.Cookie, csrf, origin string) int {
	r := httptest.NewRequest("POST", testWritePath, nil)
	r.Header.Set(auth.DefaultTokenHeader, token)
	if cookie != nil {
		r.Header.Set(auth.CSRFHeaderName, csrf)
		r.AddCookie(cookie)
	}
	r.Header.Set("Origin", origin)
	return serve(s, r).Code
}

// TestCrossOriginWritesDoNotDrainTheLimit: forged cross-origin admin writes
// carrying the victim's token (the proxy forwards it) are counted apart, so
// the victim's own writes are not refused.
func TestCrossOriginWritesDoNotDrainTheLimit(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cookie, tok := csrfFor(t, s, tokenRoot)
	s.srv.writes["POST "+testWritePath] = s.srv.mutatingAdmin(func(w http.ResponseWriter, _ *http.Request, _ auth.Identity, _ FreshChecker) {
		w.WriteHeader(http.StatusNoContent)
	})
	// Refused (403), and past 60 a minute limited in their own count (429).
	for range 100 {
		if code := writeAs(s, tokenRoot, cookie, tok, "https://evil.example.com"); code != http.StatusForbidden && code != http.StatusTooManyRequests {
			t.Fatalf("a cross-origin write: %d, want 403 or 429", code)
		}
	}
	if code := writeAs(s, tokenRoot, cookie, tok, testPublicURL); code != http.StatusNoContent {
		t.Errorf("root's own write after 100 forged ones: %d, want 204", code)
	}
}

// TestUnknownTokensDoNotEvictKnownBuckets: 10,001 requests with tokens never
// reviewed do not evict the bucket of a user whose identity is known, so
// they neither reset nor lose it.
func TestUnknownTokensDoNotEvictKnownBuckets(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cookie, tok := csrfFor(t, s, tokenAlice)
	s.srv.writes["POST "+testWritePath] = s.srv.mutating(func(w http.ResponseWriter, _ *http.Request, _ auth.Identity, _ FreshChecker) {
		w.WriteHeader(http.StatusNoContent)
	})
	for range TokenWriteRateLimit {
		writeAs(s, tokenAlice, cookie, tok, testPublicURL)
	}
	if code := writeAs(s, tokenAlice, cookie, tok, testPublicURL); code != http.StatusTooManyRequests {
		t.Fatalf("alice past her limit: %d, want 429", code)
	}
	for i := range 10_001 {
		s.clk.Advance(time.Microsecond) // alice's bucket is the oldest; 10 ms refill nothing
		writeAs(s, fmt.Sprint("sha256~junk-", i), nil, "", testPublicURL)
	}
	if code := writeAs(s, tokenAlice, cookie, tok, testPublicURL); code != http.StatusTooManyRequests {
		t.Errorf("alice after 10,001 unknown tokens: %d, want still 429 (her bucket kept)", code)
	}
}

// TestUnknownTokenReviewsAreBoundedTogether: tokens without a cached
// identity share one bucket of UnknownTokenReviewRateLimit reviews a minute
// for the whole portal, so 1,000 made-up tokens cost at most that many
// reviews; alice, whose identity is cached, still writes.
func TestUnknownTokenReviewsAreBoundedTogether(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cookie, tok := csrfFor(t, s, tokenAlice)
	s.srv.writes["POST "+testWritePath] = s.srv.mutating(func(w http.ResponseWriter, _ *http.Request, _ auth.Identity, _ FreshChecker) {
		w.WriteHeader(http.StatusNoContent)
	})
	before := s.tokens.calls
	for i := range 1000 {
		writeAs(s, fmt.Sprint("sha256~junk-", i), nil, "", testPublicURL)
	}
	if got := s.tokens.calls - before; got > 300 {
		t.Errorf("%d token reviews for 1,000 made-up tokens in a minute, want at most 300", got)
	}
	if code := writeAs(s, tokenAlice, cookie, tok, testPublicURL); code != http.StatusNoContent {
		t.Errorf("alice after the flood: %d, want 204", code)
	}
}

// TestUnparsableWriteFormIs400: a form the write guard cannot parse (a body
// over MaxWriteBodyBytes) is refused there with 400: Go's ParseForm keeps
// its first result, so a handler parsing again would not see the error.
func TestUnparsableWriteFormIs400(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cookie, tok := csrfFor(t, s, tokenRoot)
	s.srv.writes["POST "+testWritePath] = s.srv.mutatingAdmin(func(w http.ResponseWriter, r *http.Request, _ auth.Identity, _ FreshChecker) {
		if err := r.ParseForm(); err != nil { // as the admin handlers do
			s.srv.refuseBadForm(w, r)
			return
		}
		s.srv.refuseNotFound(w, r)
	})
	r := httptest.NewRequest("POST", testWritePath, strings.NewReader("a="+strings.Repeat("b", MaxWriteBodyBytes)))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set(auth.DefaultTokenHeader, tokenRoot)
	r.Header.Set(auth.CSRFHeaderName, tok)
	r.Header.Set("Origin", testPublicURL)
	r.AddCookie(cookie)
	if rec := serve(s, r); rec.Code != http.StatusBadRequest {
		t.Errorf("a body over the limit: %d, want 400", rec.Code)
	}
}

func TestMethodsOnWritePath(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	s := newPoolSite(t) // with the routes of the managed pools too
	for _, want := range []string{"POST " + routeAssign, "POST " + routeRelease, "POST " + routeRenew, "POST " + routeExtend, "POST " + routeLifetime,
		"POST " + routeAdminRenew, "POST " + routeAdminDelete, "POST " + routeAdminNewPool, "POST " + routeAdminPoolNodes, "POST " + routeAdminPoolDelete} {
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

// TestRefusedWriteLogsIdentity checks that a cross-origin or unauthenticated
// write is logged with who it claims to be: the authenticated user on an
// admin route, a header count and a token hash prefix on a
// user route, and never the token itself.
func TestRefusedWriteLogsIdentity(t *testing.T) {
	t.Parallel()
	const secret = tokenAlice
	wantHash := auth.TokenKey(secret)[:8]

	for _, tt := range []struct {
		name    string
		admin   bool
		token   string
		claimed string
		origin  string
		bearer  bool              // the token travels as "Authorization: Bearer"
		dupUser bool              // the user header is given twice
		want    map[string]string // attribute -> value; "" means absent
	}{
		{"user route, cross-origin", false, secret, "alice", "https://evil.example", false, false,
			map[string]string{"claimedUser": "", "claimedUserCount": "1", "tokenHash": wantHash, "user": ""}},
		{"user route, no token", false, "", "mallory", testPublicURL, false, false,
			map[string]string{"claimedUser": "", "claimedUserCount": "1", "tokenHash": ""}},
		{"user route, hostile value", false, secret, "a\nb\x1b[31m" + strings.Repeat("x", 100), "https://evil.example", false, false,
			map[string]string{"claimedUser": "", "claimedUserCount": "1", "tokenHash": wantHash}},
		{"user route, bearer fallback", false, "", "alice", "https://evil.example", true, false,
			map[string]string{"claimedUser": "", "claimedUserCount": "1", "tokenHash": wantHash}},
		{"user route, user header twice", false, secret, "alice", "https://evil.example", false, true,
			map[string]string{"claimedUser": "", "claimedUserCount": "2"}},
		{"user route, bidi override", false, secret, "ali\xe2\x80\xaece\xe2\x80\x8b", "https://evil.example", false, false,
			map[string]string{"claimedUser": "", "claimedUserCount": "1"}},
		{"user route, character straddling the limit", false, secret, strings.Repeat("x", 63) + "\xc3\xa9y", "https://evil.example", false, false,
			map[string]string{"claimedUser": "", "claimedUserCount": "1"}},
		{"admin route, cross-origin", true, tokenRoot, "root", "https://evil.example", false, false,
			map[string]string{"user": "root", "claimedUser": "", "tokenHash": ""}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			h := func(w http.ResponseWriter, _ *http.Request, _ auth.Identity, _ FreshChecker) {
				w.WriteHeader(http.StatusNoContent)
			}
			if tt.admin {
				s.srv.writes["POST "+testWritePath] = s.srv.mutatingAdmin(h)
			} else {
				s.srv.writes["POST "+testWritePath] = s.srv.mutating(h)
			}
			r := httptest.NewRequest("POST", testWritePath, strings.NewReader(""))
			r.Header.Set("Origin", tt.origin)
			r.Header.Set(auth.DefaultUserHeader, tt.claimed)
			if tt.dupUser {
				r.Header.Add(auth.DefaultUserHeader, "bob")
			}
			switch {
			case tt.bearer:
				s.srv.cfg.AcceptBearer = true
				r.Header.Set("Authorization", "Bearer "+secret)
			case tt.token != "":
				r.Header.Set(auth.DefaultTokenHeader, tt.token)
			}
			r.AddCookie(&http.Cookie{Name: "_oauth2_proxy", Value: "cookie-secret"})
			s.handler.ServeHTTP(httptest.NewRecorder(), r)

			out := s.logs.String()
			for _, banned := range []string{tt.token, secret, "cookie-secret"} {
				if banned != "" && strings.Contains(out, banned) {
					t.Fatal("refusal log contains sensitive data")
				}
			}
			var rec map[string]any
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				var m map[string]any
				if json.Unmarshal([]byte(line), &m) == nil && m["path"] == testWritePath && m["msg"] != "request" {
					rec = m
				}
			}
			if rec == nil {
				t.Fatal("no refusal logged")
			}
			for attr, want := range tt.want {
				got, present := rec[attr].(string)
				if f, ok := rec[attr].(float64); ok {
					got, present = strconv.Itoa(int(f)), true
				}
				if _, exists := rec[attr]; want == "" && exists {
					t.Errorf("%s should be absent", attr)
				} else if want != "" && (!present || got != want) {
					t.Errorf("%s = %q, want %q", attr, got, want)
				}
			}
		})
	}
}
