package portal

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestGuideSearch(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	search := func(q string) string {
		t.Helper()
		r := s.do(http.MethodGet, "/help?q="+url.QueryEscape(q), "mallory")
		if r.Code != http.StatusOK {
			t.Fatalf("search status %d", r.Code)
		}
		checkSecurityHeaders(t, r.Header())
		body := r.Body.String()
		if strings.Contains(noPortalScript(body), "<script") || strings.Contains(body, "/admin/guide") {
			t.Error("user results contain a script or administrator link")
		}
		return body
	}
	const phrase = "cluster administrator gives your namespace a team"
	const context = "its team label"
	const topic = `href="/help/getting-started`
	if !strings.Contains(search("  "), "resourceClaimName") {
		t.Error("blank query must retain the complete guide")
	}
	hit := search("  " + strings.ToUpper(phrase) + "  ")
	if !strings.Contains(hit, topic) || !strings.Contains(hit, context) {
		t.Error("expected a topic link and matching text beyond the query")
	}
	miss := search("unmatched-query-94285")
	if strings.Contains(miss, context) || !strings.Contains(miss, "No matching lines") {
		t.Error("unmatched search still includes the namespace instructions")
	}
	if !strings.Contains(search("who gets which GPUs"), "No matching lines") {
		t.Error("administrator guide text leaked into user results")
	}
	const markup = "<script>alert(42)</script>"
	if body := search(markup); strings.Contains(body, markup) || !strings.Contains(body, "&lt;script&gt;") {
		t.Error("unescaped query")
	}
	if r := s.do(http.MethodGet, "/help?q=namespace", ""); r.Code == http.StatusOK {
		t.Error("anonymous guide search succeeded")
	}
}
