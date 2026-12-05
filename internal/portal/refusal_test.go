package portal

import (
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// wantRefusalPage checks that rec is the message page of a refusal: code,
// HTML, the sentence (escaped as the page shows it), a way back, the
// security headers, and no Admin marker.
func wantRefusalPage(t *testing.T, rec *httptest.ResponseRecorder, code int, sentence string) {
	t.Helper()
	body := rec.Body.String()
	if rec.Code != code {
		t.Fatalf("code %d, want %d; body %s", rec.Code, code, body)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type %q, want HTML; body %q", ct, body)
	}
	if !strings.Contains(body, html.EscapeString(sentence)) {
		t.Fatalf("the page lacks %q:\n%s", sentence, body)
	}
	if !strings.Contains(body, `<div class="page-header">`) || !strings.Contains(body, `role="alert"`) {
		t.Fatalf("not the message page:\n%s", body)
	}
	if !strings.Contains(body, "<p><a href=\"/") {
		t.Fatalf("no way back:\n%s", body)
	}
	if strings.Contains(body, `pf-m-blue`) {
		t.Fatalf("a refusal shows the Admin marker:\n%s", body)
	}
	checkSecurityHeaders(t, rec.Header())
	if c := rec.Result().Cookies(); len(c) != 0 {
		t.Fatalf("a refusal sets cookies: %v", c)
	}
}

// backLink is the href of the page's way back.
func backLink(rec *httptest.ResponseRecorder) string {
	_, after, ok := strings.Cut(rec.Body.String(), "<p><a href=\"")
	if !ok {
		return ""
	}
	href, _, _ := strings.Cut(after, "\"")
	return html.UnescapeString(href)
}

// isNotFoundPage tells whether rec is the portal's 404 page.
func isNotFoundPage(rec *httptest.ResponseRecorder) bool {
	body := rec.Body.String()
	return rec.Code == http.StatusNotFound && strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") &&
		strings.Contains(body, textNotFound) && strings.Contains(body, `<a href="/inventory">Back to the inventory</a>`)
}

// TestRefusalPages drives every refusal of a browser request through the
// router: the status code is the one the portal always gave, the body is
// the message page with its sentence and way back.
func TestRefusalPages(t *testing.T) {
	t.Parallel()
	timeout := apierrors.NewTimeoutError("the server was too slow", 1)
	for _, tt := range []struct {
		name  string
		form  bool
		setup func(s testServer)
		req   func(t *testing.T, s testServer) *httptest.ResponseRecorder
		code  int
		text  string
		back  string
	}{
		{name: "assign: no access in the namespace", code: 403, text: textNotAllowed("team-a"), back: "/assign?namespace=team-a",
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeAssign, "alice", assignForm("team-a", "pool-a", "20Gi", "1h", ""), true)
			}},
		{name: "assign: read-only namespace", code: 403, text: textNotAllowed("team-c"), back: "/assign?namespace=team-c",
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeAssign, "alice", assignForm("team-c", "pool-b", "20Gi", "1h", ""), true)
			}},
		{name: "assign: invalid namespace name", code: 403, text: textBadNamespace, back: routeAssign,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeAssign, "alice", assignForm("Team_<B>", "pool-a", "20Gi", "1h", ""), true)
			}},
		{name: "assign: no namespace", code: 403, text: textNoNamespace, back: routeAssign,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeAssign, "alice", assignForm("", "pool-a", "20Gi", "1h", ""), true)
			}},
		{name: "assign: namespace without a team", code: 403, text: textNoTeam("other", teams.DefaultTeamKey), back: "/assign?namespace=other",
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeAssign, "alice", assignForm("other", "pool-a", "20Gi", "1h", ""), true)
			}},
		{name: "assign: namespace gone", code: 403, text: textNoTeam("other", teams.DefaultTeamKey), back: "/assign?namespace=other",
			setup: func(s testServer) { delete(s.kube.namespaces, "other") },
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeAssign, "alice", assignForm("other", "pool-a", "20Gi", "1h", ""), true)
			}},
		{name: "assign: access review fails", code: 503, text: textUnavailable, back: "/assign?namespace=team-b",
			setup: func(s testServer) { s.sar.failNamespaces = []string{"team-b"} },
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true)
			}},
		{name: "assign: no CSRF token", code: 403, text: textStale, back: routeAssign,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), false)
			}},
		{name: "assign: token of another session", code: 403, text: textStale, back: routeAssign,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				cookie, tok := csrfFor(t, s, tokenMallory)
				form := assignForm("team-b", "pool-a", "20Gi", "1h", "")
				form.Set(auth.CSRFFieldName, tok)
				return s.postForm(t, routeAssign, "alice", form, false, "Cookie", cookie.String())
			}},
		{name: "assign: stale token", code: 403, text: textStale, back: "/assign?namespace=team-b",
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				cookie, _ := csrfFor(t, s, tokenAlice)
				form := assignForm("team-b", "pool-a", "20Gi", "1h", "")
				form.Set(auth.CSRFFieldName, "old.token")
				return s.postForm(t, routeAssign, "alice", form, false, "Cookie", cookie.String())
			}},
		{name: "assign: foreign origin", code: 403, text: textStale, back: routeAssign,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true, "Origin", "https://evil.example.com")
			}},
		{name: "assign: cross-site fetch", code: 403, text: textStale, back: routeAssign,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true, "Sec-Fetch-Site", "cross-site")
			}},
		{name: "assign: identity refused", code: 401, text: textSignInAgain, back: routeAssign,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), false, auth.DefaultTokenHeader, "sha256~unknown-0123456789")
			}},
		{name: "assign: identity unavailable", code: 503, text: textUnavailable, back: routeAssign,
			setup: func(s testServer) { s.tokens.err = errors.New("timeout") },
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), false)
			}},
		{name: "assign: create fails", code: 502, text: "The change could not be made: the cluster did not accept it. Try again", back: "/assign?namespace=team-b",
			setup: func(s testServer) { s.kube.createErr = errors.New("connection refused") },
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true)
			}},
		{name: "assign: create times out", code: 502, text: "The change could not be made: the cluster did not answer in time.", back: "/assign?namespace=team-b",
			setup: func(s testServer) { s.kube.createErr = timeout },
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true)
			}},
		{name: "assign: quota refusal of the cluster", form: true, code: 403, text: `exceeded quota: gpus, requested: pool-a=1, used: pool-a=2, limited: pool-a=2 <b>`,
			setup: func(s testServer) {
				s.kube.createErr = apierrors.NewForbidden(gaResource, "x", errors.New(`exceeded quota: gpus, requested: pool-a=1, used: pool-a=2, limited: pool-a=2 <b>`))
			},
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true)
			}},
		{name: "release: missing assignment", code: 404, text: textNotFound, back: routeInventory,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, "/namespaces/team-b/assignments/nope/release", "alice", nil, true)
			}},
		{name: "release: bad name", code: 404, text: textNotFound, back: routeInventory,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, "/namespaces/team-b/assignments/Bad_Name/release", "alice", nil, true)
			}},
		{name: "release: no access", code: 403, text: textNotAllowed("team-a"), back: routeNamespacesPage,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, "/namespaces/team-a/assignments/gpu-x/release", "alice", nil, true)
			}},
		{name: "release: delete fails", code: 502, text: "The change could not be made: the cluster reported an internal error.", back: routeNamespacesPage,
			setup: func(s testServer) {
				idleAssignment(s, "team-b", "gpu-x")
				s.kube.deleteErr = apierrors.NewInternalError(errors.New("etcd is down"))
			},
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, "/namespaces/team-b/assignments/gpu-x/release", "alice", releaseForm(s.kube.get("team-b", "gpu-x")), true)
			}},
		{name: "renew: no team any more", code: 403, text: textNoTeam("team-b", teams.DefaultTeamKey), back: routeNamespacesPage,
			setup: func(s testServer) {
				idleAssignment(s, "team-b", "gpu-x")
				s.kube.namespaces["team-b"].Labels = nil
			},
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, "/namespaces/team-b/assignments/gpu-x/renew", "alice", renewForm(s.kube.get("team-b", "gpu-x"), "2h"), true)
			}},
		{name: "renew: patch fails", code: 502, text: "The change could not be made: the cluster is busy.", back: routeNamespacesPage,
			setup: func(s testServer) {
				idleAssignment(s, "team-b", "gpu-x")
				s.kube.patchErr = apierrors.NewTooManyRequests("slow down", 1)
			},
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, "/namespaces/team-b/assignments/gpu-x/renew", "alice", renewForm(s.kube.get("team-b", "gpu-x"), "2h"), true)
			}},
		{name: "renew: gone before the patch", code: 404, text: textNotFound, back: routeInventory,
			setup: func(s testServer) {
				idleAssignment(s, "team-b", "gpu-x")
				s.kube.patchErr = apierrors.NewNotFound(gaResource, "gpu-x")
			},
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, "/namespaces/team-b/assignments/gpu-x/renew", "alice", renewForm(s.kube.get("team-b", "gpu-x"), "2h"), true)
			}},
		{name: "write rate limit", code: 429, text: textTooMany, back: routeNamespacesPage,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				for range WriteRateLimit {
					s.postForm(t, "/namespaces/team-b/assignments/nope/release", "alice", nil, true)
				}
				rec := s.postForm(t, "/namespaces/team-b/assignments/nope/release", "alice", nil, true)
				if rec.Header().Get("Retry-After") == "" {
					t.Error("no Retry-After")
				}
				return rec
			}},
		{name: "sign-out: stale token", code: 403, text: textStale, back: "/inventory",
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.postForm(t, routeSignOut, "alice", nil, false, "Referer", testPublicURL+"/inventory")
			}},
		{name: "page: method not taken", code: 405, text: "This address does not take that kind of request.", back: "/namespaces?x=1",
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.do(http.MethodPut, "/inventory", "alice", "Referer", testPublicURL+"/namespaces?x=1")
			}},
		{name: "page: Referer of another site is no way back", code: 405, text: "This address does not take that kind of request.", back: "/",
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.do(http.MethodPut, "/inventory", "alice", "Referer", "https://evil.example.com/namespaces")
			}},
		{name: "page: unknown path", code: 404, text: textNotFound, back: routeInventory,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.do(http.MethodGet, "/no-such-page", "alice")
			}},
		{name: "page: release confirmation of a hidden namespace", code: 404, text: textNotFound, back: routeInventory,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.do(http.MethodGet, "/namespaces/team-a/assignments/gpu-x/release", "alice")
			}},
		{name: "page: Admin view for a non-administrator", code: 404, text: textNotFound, back: routeInventory,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.do(http.MethodGet, routeAdminPools, "alice")
			}},
		{name: "page: admin check fails", code: 503, text: textUnavailable, back: "/",
			setup: func(s testServer) { s.sar.failNamespaces = []string{""} },
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.do(http.MethodGet, routeAdmin, "root")
			}},
		{name: "page: identity unavailable", code: 503, text: textUnavailable, back: "/",
			setup: func(s testServer) { s.tokens.err = errors.New("timeout") },
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.do(http.MethodGet, routeNamespacesPage, "alice")
			}},
		{name: "admin write: non-administrator", code: 404, text: textNotFound, back: routeInventory,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.adminPost(t, "/admin/assignments/team-b/gpu-x/delete", "alice", nil, true)
			}},
		{name: "admin write: stale token", code: 403, text: textStale, back: routeAdmin,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.adminPost(t, "/admin/assignments/team-b/gpu-x/delete", "root", nil, false)
			}},
		{name: "admin write: foreign origin", code: 403, text: textStale, back: routeAdmin,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.adminPost(t, "/admin/assignments/team-b/gpu-x/delete", "root", nil, true, "Origin", "https://evil.example.com")
			}},
		{name: "admin write: missing assignment", code: 404, text: textNotFound, back: routeInventory,
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.adminPost(t, "/admin/assignments/team-b/nope/delete", "root", nil, true)
			}},
		{name: "admin write: review fails", code: 503, text: textUnavailable, back: routeAdmin,
			setup: func(s testServer) { s.sar.failNamespaces = []string{"team-b"} },
			req: func(t *testing.T, s testServer) *httptest.ResponseRecorder {
				return s.adminPost(t, "/admin/assignments/team-b/gpu-x/delete", "root", nil, true)
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newAdminServer(t)
			if tt.setup != nil {
				// One goroutine: the fakes need no lock here.
				tt.setup(s)
			}
			rec := tt.req(t, s)
			if tt.form {
				// The Assign form again, the cluster's message above it,
				// filled for another try: the form is the way back.
				body := rec.Body.String()
				if rec.Code != tt.code || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") ||
					!strings.Contains(body, html.EscapeString(tt.text)) || !strings.Contains(body, `class="alert alert-danger"`) ||
					!strings.Contains(body, `name="csrf_token" value="`) || strings.Contains(body, `pf-m-blue`) {
					t.Fatalf("code %d, want %d and the form with %q:\n%s", rec.Code, tt.code, tt.text, body)
				}
				checkSecurityHeaders(t, rec.Header())
			} else {
				wantRefusalPage(t, rec, tt.code, tt.text)
			}
			if tt.back != "" {
				if got := backLink(rec); got != tt.back {
					t.Errorf("way back %q, want %q", got, tt.back)
				}
			}
			// Never a bare word: the page is a whole document.
			if b := strings.TrimSpace(rec.Body.String()); !strings.HasPrefix(b, "<!DOCTYPE html>") {
				t.Errorf("not a page: %q", b)
			}
			if strings.Contains(rec.Body.String(), "<b>") || strings.Contains(rec.Body.String(), "<B>") {
				t.Error("a value is not escaped")
			}
			for _, detail := range []string{"connection refused", "connection reset", "etcd", "slow down", "too slow"} {
				if strings.Contains(rec.Body.String(), detail) {
					t.Errorf("the page shows the internal detail %q", detail)
				}
			}
		})
	}
}

// TestRefusalCausesLogged: the page does not tell the causes of a stale
// form apart; the log does.
func TestRefusalCausesLogged(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), false)
	s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true, "Origin", "https://evil.example.com")
	for _, want := range []string{"csrf check failed", "csrf: missing", "cross-origin write refused"} {
		if !strings.Contains(s.logs.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, s.logs.String())
		}
	}
}

// TestNotFoundPagesIdentical: a 404 is the same page whether the object is
// missing, hidden from the user, or the path is no route at all.
func TestNotFoundPagesIdentical(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	idleAssignment(s, "team-a", "gpu-x")
	cookie, _ := csrfFor(t, s, tokenAlice)
	var first string
	for i, path := range []string{
		"/namespaces/team-b/assignments/missing/release?uid=x", // missing
		"/namespaces/team-a/assignments/gpu-x/release?uid=x",   // exists, hidden
		"/admin", // the Admin view, for a non-administrator
		"/admin/assignments/team-a/gpu-x/delete?uid=x",
		"/no-such-page", // no route
	} {
		rec := s.do(http.MethodGet, path, "alice", "Cookie", cookie.String())
		if !isNotFoundPage(rec) {
			t.Fatalf("%s: code %d, not the 404 page:\n%s", path, rec.Code, rec.Body.String())
		}
		checkSecurityHeaders(t, rec.Header())
		if i == 0 {
			first = rec.Body.String()
		} else if rec.Body.String() != first {
			t.Errorf("%s: another 404 page than for a missing object:\n%s\n---\n%s", path, rec.Body.String(), first)
		}
	}
}

// TestAPIRefusalsStayPlain: under /api/ the refusals keep their short
// plain bodies.
func TestAPIRefusalsStayPlain(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, tt := range []struct {
		name string
		rec  *httptest.ResponseRecorder
		code int
		body string
	}{
		{"hidden namespace", s.do(http.MethodGet, "/api/v1/namespaces/team-a/assignments", "alice"), 404, "not found\n"},
		{"unknown API path", s.do(http.MethodGet, "/api/v2/x", "alice"), 404, "not found\n"},
		{"API path, other method", s.do(http.MethodPost, "/api/v1/me", "alice"), 405, "method not allowed\n"},
		{"identity refused", s.do(http.MethodGet, "/api/v1/me", "", auth.DefaultTokenHeader, "sha256~unknown-0123456789"), 401, "unauthorized\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// serial: rows read prebuilt recorders; checks follow the loop
			if tt.rec.Code != tt.code || tt.rec.Body.String() != tt.body || !strings.HasPrefix(tt.rec.Header().Get("Content-Type"), "text/plain") {
				t.Fatalf("code %d type %q body %q, want %d %q", tt.rec.Code, tt.rec.Header().Get("Content-Type"), tt.rec.Body.String(), tt.code, tt.body)
			}
			checkSecurityHeaders(t, tt.rec.Header())
		})
	}
	// A fresh server: no identity cached.
	s = newTestServer(t)
	s.tokens.mu.Lock()
	s.tokens.err = errors.New("timeout")
	s.tokens.mu.Unlock()
	if rec := s.do(http.MethodGet, "/api/v1/inventory", "alice"); rec.Code != 503 || rec.Body.String() != "service unavailable\n" {
		t.Fatalf("identity unavailable on the API: %d %q", rec.Code, rec.Body.String())
	}
}

// TestRefusalHelpers covers the refusals no fake can provoke through the
// router (a failing random source or template), on a page and on the API.
func TestRefusalHelpers(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, tt := range []struct {
		name   string
		refuse func(w http.ResponseWriter, r *http.Request)
		code   int
		text   string
		plain  string
	}{
		{"internal", s.srv.refuseInternal, 500, textInternal, "internal error\n"},
		{"unavailable", s.srv.refuseUnavailable, 503, textUnavailable, "service unavailable\n"},
		{"write failed", func(w http.ResponseWriter, r *http.Request) {
			s.srv.refuseWriteFailed(w, r, "the quota could not be written", apierrors.NewServiceUnavailable("down"))
		}, 502, "The change could not be made: the cluster's API is not available.", "the quota could not be written\n"},
		{"no team", func(w http.ResponseWriter, r *http.Request) { s.srv.refuseNoTeam(w, r, "team-x", "k") }, 403, textNoTeam("team-x", "k"), "forbidden\n"},
		{"team off", func(w http.ResponseWriter, r *http.Request) { s.srv.refuseTeamDisabled(w, r, "vision") }, 403, textTeamDisabled("vision"), "forbidden\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// serial: one server and its log buffer shared by the rows
			rec := httptest.NewRecorder()
			securityHeaders(http.HandlerFunc(tt.refuse)).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/namespaces", nil))
			wantRefusalPage(t, rec, tt.code, tt.text)
			if got := backLink(rec); got != "/" {
				t.Errorf("way back %q, want /", got)
			}
			rec = httptest.NewRecorder()
			tt.refuse(rec, httptest.NewRequest(http.MethodGet, "/api/v1/namespaces", nil))
			if rec.Code != tt.code || rec.Body.String() != tt.plain {
				t.Fatalf("API: %d %q", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestMessagePageLook: the message page sits in a narrow column; its alert
// is the success or the danger one by kind, with the same text, then the
// code block and the way back.
func TestMessagePageLook(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, tt := range []struct {
		name  string
		done  bool
		alert string
	}{
		{name: "refusal", alert: `<div class="alert alert-danger" role="alert">x &amp; y</div>`},
		{name: "success", done: true, alert: `<div class="alert alert-success" role="status">x &amp; y</div>`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			msg := &messagePage{
				Title:    "Done or not",
				Text:     "x & y",
				Done:     tt.done,
				Code:     "kubectl get pods",
				Back:     routeInventory,
				BackText: "Back to the inventory",
			}
			rec := httptest.NewRecorder()
			s.srv.renderStatus(
				rec,
				httptest.NewRequest(http.MethodGet, "/x", nil),
				http.StatusOK,
				"message",
				pageData{User: "alice", Message: msg},
			)
			wantInOrder(t, tt.name, mainContent(rec.Body.String()),
				`<div class="narrow">`,
				`<div class="page-header">`,
				`<h1>Done or not</h1>`,
				tt.alert,
				`<pre class="snippet" tabindex="0">kubectl get pods</pre>`,
				`<p><a href="/inventory">Back to the inventory</a></p>`,
			)
		})
	}
}
