package portal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/fwissem/dra-gpu-portal/internal/auth"
)

// serviceHost is the Host the portal sees behind the oauth-proxy: its own
// Service, never the Route's host.
const serviceHost = "dra-gpu-portal-portal.dra-gpu-portal.svc:8443"

// newTestServerPublicURL is newTestServer with another public URL.
func newTestServerPublicURL(t *testing.T, publicURL string) testServer {
	t.Helper()
	s := newAdminServer(t)
	cfg := s.srv.cfg
	cfg.PublicURL = publicURL
	srv, err := NewServer(cfg, s.srv.authn, s.srv.checker, s.srv.namespaces, s.srv.csrf, s.srv.inventory, s.kube, s.srv.log)
	if err != nil {
		t.Fatal(err)
	}
	srv.now = s.clk.Now
	srv.CheckQuotaFence(context.Background())
	srv.CheckNamespaceFence(context.Background())
	s.srv, s.handler = srv, srv.Handler()
	return s
}

func TestPublicOrigin(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	p := withWriteRoute(s)
	cookie, tok := csrfFor(t, s, tokenAlice)
	// headers are name and value pairs; a name may repeat.
	post := func(host string, headers ...string) int {
		form := url.Values{auth.CSRFFieldName: {tok}}
		r := httptest.NewRequest("POST", testWritePath, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set(auth.DefaultTokenHeader, tokenAlice)
		r.AddCookie(cookie)
		r.Host = host
		for i := 0; i+1 < len(headers); i += 2 {
			r.Header.Add(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		s.handler.ServeHTTP(rec, r)
		return rec.Code
	}
	const page = testPublicURL + "/namespaces?namespace=team-b"
	for _, tt := range []struct {
		name    string
		host    string
		headers []string
		ok      bool
	}{
		{"Origin is the public URL, Host the Service", serviceHost, []string{"Origin", testPublicURL}, true},
		{"Origin with the default port", serviceHost, []string{"Origin", testPublicURL + ":443"}, true},
		{"Origin in upper case", serviceHost, []string{"Origin", "HTTPS://Portal.Apps.Example.COM"}, true},
		{"Origin public, Referer foreign", serviceHost, []string{"Origin", testPublicURL, "Referer", "https://evil.example.com/"}, true},
		{"no Origin, Referer of a portal page", serviceHost, []string{"Referer", page}, true},
		{"no Origin, Referer with the default port", serviceHost, []string{"Referer", "https://portal.apps.example.com:443/assign"}, true},

		{"sibling route", serviceHost, []string{"Origin", "https://other.apps.example.com"}, false},
		{"parent domain", serviceHost, []string{"Origin", "https://apps.example.com"}, false},
		{"other port", serviceHost, []string{"Origin", testPublicURL + ":8443"}, false},
		{"http instead of https", serviceHost, []string{"Origin", "http://portal.apps.example.com"}, false},
		{"null origin", serviceHost, []string{"Origin", "null"}, false},
		{"null origin, Referer of a portal page", serviceHost, []string{"Origin", "null", "Referer", page}, false},
		{"empty Origin, Referer of a portal page", serviceHost, []string{"Origin", "", "Referer", page}, false},
		{"Origin with a path", serviceHost, []string{"Origin", testPublicURL + "/"}, false},
		{"two Origin headers", serviceHost, []string{"Origin", testPublicURL, "Origin", testPublicURL}, false},
		{"not a URL", serviceHost, []string{"Origin", "https://%zz"}, false},
		{"other scheme", serviceHost, []string{"Origin", "ftp://portal.apps.example.com"}, false},
		{"Origin foreign, Referer of a portal page", serviceHost, []string{"Origin", "https://evil.example.com", "Referer", page}, false},
		{"no Origin, foreign Referer", serviceHost, []string{"Referer", "https://evil.example.com/portal.apps.example.com"}, false},
		{"no Origin, Referer on another port", serviceHost, []string{"Referer", "https://portal.apps.example.com:8443/assign"}, false},
		{"no Origin, http Referer", serviceHost, []string{"Referer", "http://portal.apps.example.com/assign"}, false},
		{"no Origin, relative Referer", serviceHost, []string{"Referer", "/assign"}, false},
		{"no Origin, Referer with user information", serviceHost, []string{"Referer", "https://portal.apps.example.com@evil.example.com/"}, false},
		{"no Origin, two Referer headers", serviceHost, []string{"Referer", page, "Referer", page}, false},
		{"neither Origin nor Referer", serviceHost, nil, false},
		{"neither, Host is the public host", "portal.apps.example.com", nil, false},
		{"foreign Origin, Host is the public host", "portal.apps.example.com", []string{"Origin", "https://evil.example.com"}, false},
		{"foreign Origin, X-Forwarded-Host is the public host", serviceHost, []string{"Origin", "https://evil.example.com",
			"X-Forwarded-Host", "portal.apps.example.com", "X-Forwarded-Proto", "https", "X-Forwarded-Port", "443"}, false},
		{"neither, X-Forwarded-Host is the public host", serviceHost, []string{"X-Forwarded-Host", "portal.apps.example.com", "X-Forwarded-Proto", "https"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// serial: one handler probe (p.called) reset and read by each row
			p.called = false
			code := post(tt.host, tt.headers...)
			if tt.ok && (code != http.StatusNoContent || !p.called) {
				t.Fatalf("code %d, called %v; want the write to go through", code, p.called)
			}
			if !tt.ok && (code != http.StatusForbidden || p.called) {
				t.Fatalf("code %d, called %v; want 403 before the handler", code, p.called)
			}
		})
	}
	if !strings.Contains(s.logs.String(), "cross-origin write refused") {
		t.Error("a refused write is not logged")
	}
}

// TestPublicOriginBeforeAuthentication checks the order on a user route: a
// cross-origin request is refused before the token is reviewed.
func TestPublicOriginBeforeAuthentication(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	withWriteRoute(s)
	before := s.tokens.calls
	r := httptest.NewRequest("POST", testWritePath, nil)
	r.Header.Set(auth.DefaultTokenHeader, tokenAlice)
	r.Header.Set("Origin", "https://evil.example.com")
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden || s.tokens.calls != before {
		t.Fatalf("code %d, %d token reviews; want 403 and none", rec.Code, s.tokens.calls-before)
	}
}

func TestParsePublicURL(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://portal.apps.example.com":        "https://portal.apps.example.com",
		"https://portal.apps.example.com/":       "https://portal.apps.example.com",
		"HTTPS://Portal.Apps.Example.COM":        "https://portal.apps.example.com",
		"https://portal.apps.example.com:443":    "https://portal.apps.example.com",
		"https://portal.apps.example.com:8443":   "https://portal.apps.example.com:8443",
		" https://portal.apps.example.com\n":     "https://portal.apps.example.com",
		"https://portal-1.apps.example.com:0443": "https://portal-1.apps.example.com",
	} {
		got, err := ParsePublicURL(in)
		if err != nil || got != want {
			t.Errorf("ParsePublicURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "  ",
		"portal.apps.example.com",
		"http://portal.apps.example.com",
		"ftp://portal.apps.example.com",
		"https://",
		"https:portal.apps.example.com",
		"https://user@portal.apps.example.com",
		"https://user:pass@portal.apps.example.com",
		"https://portal.apps.example.com/portal",
		"https://portal.apps.example.com//",
		"https://portal.apps.example.com?a=b",
		"https://portal.apps.example.com/?",
		"https://portal.apps.example.com#top",
		"https://portal.apps.example.com:0",
		"https://portal.apps.example.com:65536",
		"https://portal.apps.example.com:https",
		"https://por_tal.apps.example.com",
		"https://portal.apps.example.com.",
		"https://%70ortal.apps.example.com",
		"https://*.apps.example.com",
	} {
		if got, err := ParsePublicURL(in); err == nil {
			t.Errorf("ParsePublicURL(%q) = %q, want an error", in, got)
		}
	}
}

// TestWritesDisabledWithoutPublicURL checks that without a valid public URL
// every write route answers 503 with the message page, before any write,
// while the reads keep working and every page shows the banner.
func TestWritesDisabledWithoutPublicURL(t *testing.T) {
	t.Parallel()
	for _, publicURL := range []string{"", "http://portal.apps.example.com", "https://portal.apps.example.com/gpu", "portal.apps.example.com"} {
		t.Run(publicURL, func(t *testing.T) {
			t.Parallel()
			s := newTestServerPublicURL(t, publicURL)
			if s.srv.publicOrigin != "" {
				t.Fatalf("public origin %q from %q", s.srv.publicOrigin, publicURL)
			}
			ga := idleAssignment(s, "team-b", "gpu-x")
			s.kube.quotas = append(s.kube.quotas, managedQuota("team-b", "pool-b", 1))
			quotas := len(s.kube.quotas)
			fill := strings.NewReplacer("{namespace}", "team-b", "{name}", "gpu-x")
			n := 0
			for key := range s.srv.writes {
				_, p, _ := strings.Cut(key, " ")
				user := "alice"
				if isAdminPath(p) {
					user = "root"
				}
				form := renewForm(ga, "2h")
				form.Set(fieldNamespace, "team-b")
				form.Set(fieldPool, "pool-a")
				form.Set(fieldSize, "20Gi")
				form.Set(fieldDevices, "2")
				form.Set("pool", "pool-a")
				rec := s.adminPost(t, fill.Replace(p), user, form, true)
				body := rec.Body.String()
				if rec.Code != http.StatusServiceUnavailable || !strings.Contains(body, writesDisabledText) ||
					!strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
					t.Errorf("POST %s as %s: %d %q, want 503 with the message page", p, user, rec.Code, body)
				}
				if strings.Count(body, writesDisabledText) != 1 {
					t.Errorf("POST %s: the message page says it %d times", p, strings.Count(body, writesDisabledText))
				}
				checkSecurityHeaders(t, rec.Header())
				n++
			}
			if n != 12 {
				t.Errorf("%d write routes checked, want 12", n)
			}
			if s.kube.get("team-b", "gpu-x") == nil || len(s.kube.created) != 0 || len(s.kube.patches) != 0 ||
				len(s.kube.quotas) != quotas || len(s.kube.quotaPatches) != 0 || len(s.kube.recorded) != 0 ||
				len(s.kube.namespacePatches()) != 0 {
				t.Fatal("a write went through without a public URL")
			}
			// A user who is not an administrator still gets 404 on an admin
			// write: the admin gate comes first.
			if rec := s.adminPost(t, "/admin/assignments/team-b/gpu-x/delete", "alice", releaseForm(ga), true); rec.Code != http.StatusNotFound {
				t.Errorf("admin write as alice: %d, want 404", rec.Code)
			}
			// The reads work, with the banner.
			for _, rt := range []struct{ path, user string }{
				{"/inventory", "alice"}, {"/namespaces", "alice"}, {"/assign", "alice"},
				{"/admin", "root"}, {"/admin/quotas", "root"},
			} {
				rec := s.do("GET", rt.path, rt.user)
				body := rec.Body.String()
				if rec.Code != http.StatusOK || !strings.Contains(body, `<div class="alert alert-danger" role="alert">`+writesDisabledText+`</div>`) {
					t.Errorf("GET %s: %d, banner shown %v", rt.path, rec.Code, strings.Contains(body, writesDisabledText))
				}
			}
			if rec := s.do("GET", "/api/v1/me", "alice"); rec.Code != http.StatusOK {
				t.Errorf("GET /api/v1/me: %d", rec.Code)
			}
			if !strings.Contains(s.logs.String(), "write refused: the portal's public URL is not configured") {
				t.Error("a write refused for the missing public URL is not logged")
			}
		})
	}
}

func TestNoBannerWithPublicURL(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, p := range []string{"/inventory", "/namespaces", "/assign"} {
		if body := s.do("GET", p, "alice").Body.String(); strings.Contains(body, "Writes are disabled") {
			t.Errorf("GET %s shows the writes-disabled banner with a public URL", p)
		}
	}
}
