package portal

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/fwissem/opengpuaas/internal/auth"
)

type testServer struct {
	handler http.Handler
	srv     *Server
	tokens  *fakeTokens
	sar     *fakeSAR
	logs    *bytes.Buffer
	clk     *fakeClock
	kube    *fakeKube
	// invr is the cluster behind the inventory (newInvReader).
	invr *invReader
}

func newTestServer(t *testing.T) testServer {
	t.Helper()
	reader, sar := fixture()
	cfg := testConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	clk := newFakeClock()
	checker := auth.NewChecker(sar, cfg.SARCacheTTL, cfg.RequestTimeout, clk.Now)
	tokens := &fakeTokens{revoked: map[string]bool{}}
	authn := auth.NewAuthenticator(tokens, auth.AuthenticatorOptions{TokenHeader: cfg.TokenHeader, UserHeader: cfg.UserHeader, CacheTTL: cfg.IdentityCacheTTL, Timeout: cfg.RequestTimeout, Now: clk.Now})
	ns := NewNamespaces(reader, checker, nil, cfg.NamespaceConcurrency, cfg.SARCacheTTL, cfg.RequestTimeout, clk.Now)
	logs := &bytes.Buffer{}
	csrf, err := auth.NewCSRF()
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewJSONHandler(logs, nil))
	invr := newInvReader()
	inv := NewInventory(invr, cfg, log, clk.Now)
	kube := newFakeKube()
	srv, err := NewServer(cfg, authn, checker, ns, csrf, inv, kube, log)
	if err != nil {
		t.Fatal(err)
	}
	srv.now = clk.Now
	return testServer{handler: srv.Handler(), srv: srv, tokens: tokens, sar: sar, logs: logs, clk: clk, kube: kube, invr: invr}
}

func (s testServer) do(method, path, user string, extra ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	// As the proxy does: the user's token, and the user name beside it.
	if user != "" {
		r.Header.Set(auth.DefaultTokenHeader, map[string]string{"alice": tokenAlice, "root": tokenRoot, "mallory": tokenMallory}[user])
		r.Header.Set(auth.DefaultUserHeader, user)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		r.Header.Add(extra[i], extra[i+1])
	}
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, r)
	return rec
}

func checkSecurityHeaders(t *testing.T, h http.Header) {
	t.Helper()
	want := map[string]string{
		"Content-Security-Policy": wantCSP,
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "same-origin",
		"Cache-Control":           "no-store",
	}
	for k, v := range want {
		if got := h.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
}

func TestRoutes(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	tests := []struct {
		name, method, path, user string
		extra                    []string
		code                     int
		contentType              string
	}{
		{name: "me", method: "GET", path: "/api/v1/me", user: "alice", code: 200, contentType: "application/json; charset=utf-8"},
		{name: "namespaces", method: "GET", path: "/api/v1/namespaces", user: "alice", code: 200, contentType: "application/json; charset=utf-8"},
		{name: "head", method: "HEAD", path: "/api/v1/me", user: "alice", code: 200},
		{name: "no identity", method: "GET", path: "/api/v1/me", code: 401},
		{name: "duplicate identity", method: "GET", path: "/api/v1/me", user: "alice", extra: []string{auth.DefaultUserHeader, "root"}, code: 401},
		{name: "unknown api path needs identity first", method: "GET", path: "/api/v1/nope", code: 401},
		{name: "unknown api path", method: "GET", path: "/api/v1/nope", user: "alice", code: 404},
		{name: "unknown path", method: "GET", path: "/nope", user: "alice", code: 404},
		{name: "root needs identity", method: "GET", path: "/", code: 302}, // to sign out: relogin_test.go
		{name: "root redirects to the inventory", method: "GET", path: "/", user: "alice", code: 303},
		{name: "inventory page", method: "GET", path: "/inventory", user: "alice", code: 200, contentType: "text/html; charset=utf-8"},
		{name: "inventory page needs identity", method: "GET", path: "/inventory", code: 302},
		{name: "inventory api", method: "GET", path: "/api/v1/inventory", user: "alice", code: 200, contentType: "application/json; charset=utf-8"},
		{name: "inventory api needs identity", method: "GET", path: "/api/v1/inventory", code: 401},
		{name: "inventory post", method: "POST", path: "/inventory", user: "alice", code: 405},
		{name: "post", method: "POST", path: "/api/v1/me", user: "alice", code: 405},
		{name: "delete", method: "DELETE", path: "/api/v1/namespaces", user: "alice", code: 405},
		{name: "metrics not on the user listener", method: "GET", path: "/metrics", code: 404},
		{name: "health not on the user listener", method: "GET", path: "/healthz", code: 404},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// serial: one server with caches, clock and log buffer shared by the rows
			rec := s.do(tt.method, tt.path, tt.user, tt.extra...)
			if rec.Code != tt.code {
				t.Fatalf("code = %d, want %d (body %q)", rec.Code, tt.code, rec.Body.String())
			}
			checkSecurityHeaders(t, rec.Header())
			if tt.contentType != "" && rec.Header().Get("Content-Type") != tt.contentType {
				t.Errorf("Content-Type = %q", rec.Header().Get("Content-Type"))
			}
			if tt.code == 405 && rec.Header().Get("Allow") != "GET, HEAD" {
				t.Errorf("Allow = %q", rec.Header().Get("Allow"))
			}
		})
	}
}

// TestLongPathIsCheap (F12): a 100 kB path, with or without /api/, is 404
// without being split once per route pattern (tens of megabytes before the
// guard). Not parallel: it reads the process's allocation counter.
func TestLongPathIsCheap(t *testing.T) {
	s := newTestServer(t)
	for _, path := range []string{"/" + strings.Repeat("a/", 50_000), "/api/v1/" + strings.Repeat("a/", 50_000)} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		rec := s.do("GET", path, "alice")
		runtime.ReadMemStats(&after)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%.12s... (%d bytes): %d, want 404", path, len(path), rec.Code)
		}
		if got := after.TotalAlloc - before.TotalAlloc; got > 4<<20 {
			t.Errorf("%.12s... (%d bytes): %d bytes allocated, want at most 4 MiB", path, len(path), got)
		}
	}
}

// TestLongQueryOnUnknownPathIsNotFound: the field cap applies to a route's
// query; an unknown path is 404 whatever its query.
func TestLongQueryOnUnknownPathIsNotFound(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	if rec := s.do("GET", "/no-such-page?x="+strings.Repeat("a", maxFieldBytes+1), "alice"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown path with a long query: %d, want 404", rec.Code)
	}
}

func TestMe(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, tt := range []struct {
		user   string
		groups []string
		admin  bool
	}{
		{"alice", alice.Groups, false},
		{"root", []string{"portal-admins", "system:authenticated"}, true},
	} {
		rec := s.do("GET", "/api/v1/me", tt.user)
		var got meResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		want := meResponse{User: tt.user, Groups: tt.groups, Admin: tt.admin}
		if got.User != want.User || !slices.Equal(got.Groups, want.Groups) || got.Admin != want.Admin {
			t.Errorf("me = %+v, want %+v", got, want)
		}
	}
	if strings.Contains(s.do("GET", "/api/v1/me", "alice").Body.String(), "uid") {
		t.Error("me returns more than user, groups and admin")
	}
	// The admin answer is cached: asking again sends no review.
	before := s.sar.count()
	s.do("GET", "/api/v1/me", "alice")
	if s.sar.count() != before {
		t.Fatal("admin check not cached")
	}
}

func TestForgedGroupsHeaderHasNoEffect(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	rec := s.do("GET", "/api/v1/me", "alice", "X-Forwarded-Groups", "portal-admins,system:masters")
	var got meResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Admin || slices.Contains(got.Groups, "portal-admins") || slices.Contains(got.Groups, "system:masters") {
		t.Fatalf("forged groups header took effect: %+v", got)
	}
	rec = s.do("GET", "/api/v1/namespaces", "mallory", "X-Forwarded-Groups", "team-b-devs")
	if strings.TrimSpace(rec.Body.String()) != `{"namespaces":[]}` {
		t.Fatalf("forged groups header took effect: %s", rec.Body.String())
	}
}

func TestIdentityRefused(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for name, r := range map[string]*http.Request{
		"user header without token": func() *http.Request {
			r := httptest.NewRequest("GET", "/api/v1/me", nil)
			r.Header.Set(auth.DefaultUserHeader, "alice")
			return r
		}(),
		"user header names someone else": func() *http.Request {
			r := httptest.NewRequest("GET", "/api/v1/me", nil)
			r.Header.Set(auth.DefaultTokenHeader, tokenAlice)
			r.Header.Set(auth.DefaultUserHeader, "root")
			return r
		}(),
		"unknown token": func() *http.Request {
			r := httptest.NewRequest("GET", "/api/v1/me", nil)
			r.Header.Set(auth.DefaultTokenHeader, "sha256~unknown-0123456789")
			return r
		}(),
		"bearer not accepted by default": func() *http.Request {
			r := httptest.NewRequest("GET", "/api/v1/me", nil)
			r.Header.Set("Authorization", "Bearer "+tokenAlice)
			return r
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			// serial: one server with caches, clock and log buffer shared by the rows
			rec := httptest.NewRecorder()
			s.handler.ServeHTTP(rec, r)
			if rec.Code != http.StatusUnauthorized || rec.Body.String() != "unauthorized\n" {
				t.Fatalf("code %d body %q", rec.Code, rec.Body.String())
			}
			checkSecurityHeaders(t, rec.Header())
		})
	}
	for _, tok := range []string{tokenAlice, "unknown-0123456789"} {
		if strings.Contains(s.logs.String(), tok) {
			t.Fatalf("log holds a token:\n%s", s.logs.String())
		}
	}
}

func TestNamespacesUnavailable(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.sar.mu.Lock()
	s.sar.failNamespaces = []string{"team-c"}
	s.sar.mu.Unlock()
	rec := s.do("GET", "/api/v1/namespaces", "alice")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503", rec.Code)
	}
	checkSecurityHeaders(t, rec.Header())
}

func TestNamespacesRoute(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	rec := s.do("GET", "/api/v1/namespaces", "alice")
	var got namespacesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []Namespace{{Name: "other", Writable: true, NoTeam: true}, {Name: "team-b", Writable: true}, {Name: "team-c"}}
	if !slices.Equal(got.Namespaces, want) {
		t.Fatalf("namespaces = %+v, want %+v", got.Namespaces, want)
	}
	if !strings.Contains(rec.Body.String(), `"writable":true`) || !strings.Contains(rec.Body.String(), `"noTeam":true`) {
		t.Errorf("body %s", rec.Body.String())
	}

	// A user with none gets an empty list, not null.
	rec = s.do("GET", "/api/v1/namespaces", "mallory")
	if strings.TrimSpace(rec.Body.String()) != `{"namespaces":[]}` {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestRequestLog(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.do("GET", "/api/v1/me?secret=x", "alice", "Cookie", "session=topsecret", "X-Forwarded-Groups", "hidden-group")
	s.do("GET", "/api/v1/me", "")
	lines := strings.Split(strings.TrimSpace(s.logs.String()), "\n")
	var entries []map[string]any
	for _, l := range lines {
		var e map[string]any
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatalf("log line %q: %v", l, err)
		}
		if e["msg"] == "request" {
			entries = append(entries, e)
		}
	}
	if len(entries) != 2 {
		t.Fatalf("request log lines = %d, want 2:\n%s", len(entries), s.logs.String())
	}
	e := entries[0]
	if e["method"] != "GET" || e["path"] != "/api/v1/me" || e["status"] != float64(200) || e["user"] != "alice" || e["duration"] == nil {
		t.Errorf("log entry = %v", e)
	}
	if entries[1]["status"] != float64(401) || entries[1]["user"] != "" {
		t.Errorf("401 log entry = %v", entries[1])
	}
	for _, secret := range []string{"topsecret", "hidden-group", "secret=x", "Cookie", "X-Forwarded"} {
		if strings.Contains(s.logs.String(), secret) {
			t.Errorf("log holds %q:\n%s", secret, s.logs.String())
		}
	}
}

func counter(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func TestRequestMetrics(t *testing.T) {
	// serial: httpRequestsTotal package counter delta
	s := newTestServer(t)
	me200 := httpRequestsTotal.WithLabelValues(routeMe, "200")
	me401 := httpRequestsTotal.WithLabelValues(routeMe, "401")
	other404 := httpRequestsTotal.WithLabelValues(routeOther, "404")
	b200, b401, b404 := counter(t, me200), counter(t, me401), counter(t, other404)
	meSamples, otherSamples := durationSamples(t, routeMe), durationSamples(t, routeOther)
	s.do("GET", "/api/v1/me", "alice")
	s.do("GET", "/api/v1/me", "")
	s.do("GET", "/random/path/1", "")
	s.do("GET", "/random/path/2", "")
	if counter(t, me200)-b200 != 1 || counter(t, me401)-b401 != 1 || counter(t, other404)-b404 != 2 {
		t.Fatal("request counters did not grow as expected")
	}
	// The histogram observes one sample per request, by route only.
	if got := durationSamples(t, routeMe) - meSamples; got != 2 {
		t.Errorf("duration samples of %s grew by %d, want 2", routeMe, got)
	}
	if got := durationSamples(t, routeOther) - otherSamples; got != 2 {
		t.Errorf("duration samples of %s grew by %d, want 2", routeOther, got)
	}
}

// durationSamples is the number of observations of the duration histogram
// for route.
func durationSamples(t *testing.T, route string) uint64 {
	t.Helper()
	var m dto.Metric
	if err := httpRequestDuration.WithLabelValues(route).(prometheus.Metric).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount()
}

func TestProbeAndMetricsHandlers(t *testing.T) {
	// serial: httpRequestsTotal package counter exposition
	probe := ProbeHandler()
	for _, p := range []string{"/healthz", "/readyz"} {
		rec := httptest.NewRecorder()
		probe.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != 200 || rec.Body.String() != "ok" {
			t.Errorf("%s: %d %q", p, rec.Code, rec.Body.String())
		}
		checkSecurityHeaders(t, rec.Header())
	}
	for _, p := range []string{"/metrics", "/api/v1/me"} {
		rec := httptest.NewRecorder()
		probe.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != 404 {
			t.Errorf("probe listener serves %s: %d", p, rec.Code)
		}
		checkSecurityHeaders(t, rec.Header())
	}

	reg := prometheus.NewRegistry()
	if err := RegisterMetrics(reg); err != nil {
		t.Fatal(err)
	}
	httpRequestsTotal.WithLabelValues(routeMe, "200")
	httpRequestDuration.WithLabelValues(routeMe).Observe(0)
	metrics := MetricsHandler(reg)
	rec := httptest.NewRecorder()
	metrics.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body, _ := io.ReadAll(rec.Body)
	for _, name := range []string{"portal_http_requests_total", "portal_http_request_duration_seconds_bucket", "portal_sar_total"} {
		if !strings.Contains(string(body), name) {
			t.Errorf("metrics lack %s", name)
		}
	}
	checkSecurityHeaders(t, rec.Header())
	rec = httptest.NewRecorder()
	metrics.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != 404 {
		t.Errorf("metrics listener serves /healthz: %d", rec.Code)
	}
}

func TestNewHTTPServer(t *testing.T) {
	t.Parallel()
	s := NewHTTPServer("127.0.0.1:0", http.NotFoundHandler())
	if s.ReadHeaderTimeout != 5*time.Second || s.ReadTimeout != 15*time.Second || s.WriteTimeout != 30*time.Second ||
		s.IdleTimeout != 60*time.Second || s.MaxHeaderBytes != 64<<10 {
		t.Fatalf("server limits = %+v", s)
	}
}

func TestTokenReviewOutageIs503(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.tokens.mu.Lock()
	s.tokens.err = errors.New("timeout")
	s.tokens.mu.Unlock()
	rec := s.do("GET", "/api/v1/me", "alice")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503", rec.Code)
	}
	checkSecurityHeaders(t, rec.Header())
	// Not authenticated stays 401.
	s.tokens.mu.Lock()
	s.tokens.err = nil
	s.tokens.mu.Unlock()
	if rec := s.do("GET", "/api/v1/me", "nobody"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("code = %d, want 401", rec.Code)
	}
}

// wantCSP is the policy decided for the interface (owner's design pass of
// 30 Nov 2026): own scripts, styles, fonts and images only.
const wantCSP = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

func TestCSPOnEveryKindOfResponse(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, tt := range []struct{ method, path, user string }{
		{"GET", "/inventory", "alice"},
		{"GET", "/static/portal.css", ""},
		{"GET", "/static/nope.css", ""},
		{"GET", "/nope", "alice"},
		{"GET", "/inventory", ""},
		{"POST", "/assign", "alice"},
		{"GET", "/api/v1/me", "alice"},
	} {
		if got := s.do(tt.method, tt.path, tt.user).Header().Get("Content-Security-Policy"); got != wantCSP {
			t.Errorf("%s %s: CSP = %q", tt.method, tt.path, got)
		}
	}
}
