package portal

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestAdminGuideSearch(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	const phrase = "who gets which GPUs"
	const topic = "/admin/guide/operations"
	search := func(query string) string {
		t.Helper()
		r := s.do(http.MethodGet, routeAdminGuide+"?q="+url.QueryEscape(query), "root")
		if r.Code != http.StatusOK {
			t.Fatalf("admin search status %d", r.Code)
		}
		checkSecurityHeaders(t, r.Header())
		body := r.Body.String()
		if strings.Contains(noPortalScript(body), "<script") {
			t.Error("admin search contains a script")
		}
		return body
	}
	if body := search("  "); !strings.Contains(body, "Search the administrator guide") {
		t.Error("blank query lacks search form")
	}
	if body := search("  " + strings.ToUpper(phrase) + "  "); !strings.Contains(body, "href=\""+topic+"\"") || !strings.Contains(body, phrase) {
		t.Error("expected an administrator topic link and matching text")
	}
	if body := search("unmatched-query-94285"); !strings.Contains(body, "No matching lines") {
		t.Error("missing no-match message")
	}
	const markup = "<script>alert(42)</script>"
	if body := search(markup); strings.Contains(body, markup) || !strings.Contains(body, "&lt;script&gt;") {
		t.Error("admin search query was not escaped")
	}
	for _, user := range []string{"alice", "mallory", ""} {
		r := s.do(http.MethodGet, routeAdminGuide+"?q="+url.QueryEscape(phrase), user)
		if r.Code == http.StatusOK || strings.Contains(r.Body.String(), phrase) {
			t.Errorf("admin search exposed to %q: status %d", user, r.Code)
		}
	}
	for _, user := range []string{"alice", "root"} {
		r := s.do(http.MethodGet, routeHelp+"?q="+url.QueryEscape(phrase), user)
		if r.Code != http.StatusOK || strings.Contains(r.Body.String(), "/admin/guide/") || !strings.Contains(r.Body.String(), "No matching lines") {
			t.Errorf("%s: administrator search results exposed to user guide", user)
		}
	}
}
