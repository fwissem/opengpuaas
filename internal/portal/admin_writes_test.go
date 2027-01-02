package portal

import (
	"cmp"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
)

// Helpers shared by the tests of the Pools and Teams pages.

// pageForm is a form of a page: where it posts, and the fields a browser
// would send (unchecked boxes are left out).
type pageForm struct {
	Action string
	Fields url.Values
	// Boxes are the names of the checkboxes, checked or not.
	Boxes map[string]bool
	HTML  string
}

var (
	formTag  = regexp.MustCompile(`(?s)<form\b([^>]*)>(.*?)</form>`)
	inputTag = regexp.MustCompile(`<input\b([^>]*)>`)
	attrOf   = regexp.MustCompile(`([a-zA-Z-]+)(?:="([^"]*)")?`)
)

func tagAttrs(tag string) (map[string]string, map[string]bool) {
	vals, flags := map[string]string{}, map[string]bool{}
	for _, m := range attrOf.FindAllStringSubmatch(tag, -1) {
		vals[m[1]] = html.UnescapeString(m[2])
		flags[m[1]] = true
	}
	return vals, flags
}

// pageForms returns the POST forms of body, the header's Sign out form left out.
func pageForms(body string) []pageForm {
	var out []pageForm
	for _, m := range formTag.FindAllStringSubmatch(mainContent(body), -1) {
		attrs, _ := tagAttrs(m[1])
		if !strings.EqualFold(attrs["method"], "post") {
			continue
		}
		f := pageForm{Action: attrs["action"], Fields: url.Values{}, Boxes: map[string]bool{}, HTML: m[0]}
		for _, in := range inputTag.FindAllStringSubmatch(m[2], -1) {
			a, flags := tagAttrs(in[1])
			name := a["name"]
			switch {
			case name == "":
			case a["type"] == "checkbox":
				f.Boxes[name] = true
				if flags["checked"] {
					f.Fields.Set(name, cmp.Or(a["value"], "on"))
				}
			default:
				f.Fields.Set(name, a["value"])
			}
		}
		out = append(out, f)
	}
	return out
}

// formTo returns the form of body that posts to action.
func formTo(t *testing.T, body, action string) pageForm {
	t.Helper()
	for _, f := range pageForms(body) {
		if f.Action == action {
			return f
		}
	}
	t.Fatalf("no form posts to %s; the forms are %v", action, func() (a []string) {
		for _, f := range pageForms(body) {
			a = append(a, f.Action)
		}
		return
	}())
	return pageForm{}
}

// adminWriteRoutes returns every Admin write route of the Pools and Teams
// pages, with a path for a listed pool and the team team-a.
func adminWriteRoutes() []string {
	return []string{
		"/admin/pools/pool-a",
		"/admin/teams/team-a/enabled",
		"/admin/teams/team-a/pools/pool-a",
		"/admin/teams/team-a/pools/pool-a/reset",
		"/admin/teams/team-a/pools-off",
		"/admin/teams/team-a/pools-on",
	}
}

// writeKinds counts the writes the fake API recorded.
func writeKinds(s testServer) int {
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	return len(s.kube.writes)
}

// TestAdminPoolAndTeamWritesRefuseTheUnfit: every write of the Pools and
// Teams pages answers 404 to a user who is not an administrator (whatever
// the Origin or the CSRF token), 403 to an administrator whose Origin or CSRF
// token is wrong, and 404 again once the administrator right is revoked
// (the check is fresh), and writes nothing in any case.
func TestAdminPoolAndTeamWritesRefuseTheUnfit(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	form := url.Values{"enabled": {"on"}, "access": {"on"}, "quota": {"10"}, "teamQuota": {"10"}, "resourceVersion": {"7"}}
	for _, p := range adminWriteRoutes() {
		for _, user := range []string{"alice", "mallory"} {
			for name, extra := range map[string][]string{"same origin": nil, "foreign origin": {"Origin", "https://evil.example.com"}} {
				for _, csrf := range []bool{true, false} {
					if rec := s.adminPost(t, p, user, form, csrf, extra...); !isNotFoundPage(rec) {
						t.Errorf("POST %s as %s (%s, csrf %v): %d, want 404", p, user, name, csrf, rec.Code)
					}
				}
			}
		}
		if rec := s.adminPost(t, p, "root", form, false); rec.Code != http.StatusForbidden {
			t.Errorf("POST %s without a CSRF token: %d, want 403", p, rec.Code)
		}
		if rec := s.adminPost(t, p, "root", form, true, "Origin", "https://evil.example.com"); rec.Code != http.StatusForbidden {
			t.Errorf("POST %s from a foreign origin: %d, want 403", p, rec.Code)
		}
		// A CSRF token issued to alice is not root's.
		cookie, tok := csrfFor(t, s, tokenAlice)
		other := url.Values{auth.CSRFFieldName: {tok}}
		r := httptest.NewRequest("POST", p, strings.NewReader(other.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set(auth.DefaultTokenHeader, tokenRoot)
		r.Header.Set("Origin", testPublicURL)
		r.AddCookie(cookie)
		rec := httptest.NewRecorder()
		s.handler.ServeHTTP(rec, r)
		if rec.Code != http.StatusForbidden {
			t.Errorf("POST %s with another user's CSRF token: %d, want 403", p, rec.Code)
		}
	}
	if n := writeKinds(s); n != 0 || len(s.kube.recorded) != 0 {
		t.Fatalf("a refused request wrote: %v, events %d", s.kube.writes, len(s.kube.recorded))
	}
	s.sar.revoke(rule{"group:portal-admins", auth.AdminVerb, auth.APIGroup, "gpureservations", "admin", ""})
	for _, p := range adminWriteRoutes() {
		if rec := s.adminPost(t, p, "root", form, true); !isNotFoundPage(rec) {
			t.Errorf("POST %s after the revocation: %d, want 404", p, rec.Code)
		}
	}
	if n := writeKinds(s); n != 0 {
		t.Fatalf("a revoked administrator wrote: %v", s.kube.writes)
	}
}

// poolObject is the GPUPool of name as the controller made it, with a
// resourceVersion and generation.
func poolObject(name string) v1alpha1.GPUPool {
	gp := gpuPool(name, true, "20Gi", "80Gi")
	gp.ResourceVersion, gp.Generation, gp.UID = "7", 1, "00000000-0000-4000-8000-0000000000aa"
	return gp
}

// newWriteServer is an administrator's server whose API holds a GPUPool for
// pool-a, and for pool-b (as GPUPool objects that the inventory sees too).
func newWriteServer(t *testing.T) testServer {
	t.Helper()
	s := newAdminServer(t)
	s.kube.gpuPools = []v1alpha1.GPUPool{poolObject("pool-a"), poolObject("pool-b")}
	return s
}
