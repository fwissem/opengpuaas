package portal

import (
	"regexp"
	"strings"
	"testing"
)

func TestEmptyStateExplainsWhatToDo(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, path := range []string{"/namespaces", "/assign"} {
		rec := s.do("GET", path, "mallory")
		if rec.Code != 200 {
			t.Fatalf("GET %s: %d", path, rec.Code)
		}
		body := rec.Body.String()
		for _, want := range []string{
			"No namespace you can deploy to is enabled for GPU assignments yet.",
			"A portal administrator or cluster administrator must enable the namespace for GPU assignments and give it a GPU quota for at least one pool (portal administrators do both from the Admin view).",
			`href="/inventory"`,
			`<a href="/help">How to get GPU access</a>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("GET %s lacks %q", path, want)
			}
		}
		if strings.Contains(body, "You have no namespace enabled") {
			t.Errorf("GET %s still shows the old text", path)
		}
	}
}

func TestHelpPage(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, user := range []string{"alice", "root", "mallory"} {
		rec := s.do("GET", "/help", user)
		if rec.Code != 200 {
			t.Fatalf("%s: GET /help: %d", user, rec.Code)
		}
		checkSecurityHeaders(t, rec.Header())
		body := rec.Body.String()
		for _, want := range []string{"How to get GPU access", "cluster administrator enables", "resourceClaimName", "docs/user-guide.md", `href="/help" class="nav-link nav-current" aria-current="page"`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: /help lacks %q", user, want)
			}
		}
		if strings.Contains(body, "<script") || regexp.MustCompile(`(?i)\son[a-z]+=`).MatchString(body) {
			t.Errorf("%s: /help holds script", user)
		}
		if strings.Contains(body, "Full user guide") {
			t.Errorf("%s: a docs link without --docs-url", user)
		}
	}
	if rec := s.do("GET", "/help", ""); rec.Code == 200 {
		t.Error("/help answers without an identity")
	}
	// The header link is on every page.
	if body := s.do("GET", "/inventory", "alice").Body.String(); !strings.Contains(body, `<a href="/help" class="nav-link">Help</a>`) {
		t.Error("the header has no Help link")
	}
}

func TestHelpPageDocsURL(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.srv.cfg.DocsURL = "https://docs.example.com/gpu/user-guide"
	body := s.do("GET", "/help", "alice").Body.String()
	if !strings.Contains(body, `<a href="https://docs.example.com/gpu/user-guide">Full user guide</a>`) {
		t.Errorf("no docs link: %s", body)
	}
	if strings.Contains(body, "ships with the release") {
		t.Error("both the link and the fallback are shown")
	}
}

func TestParseDocsURL(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"", "  ", "https://docs.example.com", "https://docs.example.com:8443/a/b?c=d"} {
		if _, err := ParseDocsURL(ok); err != nil {
			t.Errorf("ParseDocsURL(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"http://docs.example.com", "docs.example.com", "https://u:p@docs.example.com", "https://u@docs.example.com", "https://", "javascript:alert(1)", "ftp://x.example.com"} {
		if _, err := ParseDocsURL(bad); err == nil {
			t.Errorf("ParseDocsURL(%q) accepted", bad)
		}
		cfg := testConfig()
		cfg.DocsURL = bad
		if cfg.Validate() == nil {
			t.Errorf("Validate accepts DocsURL %q", bad)
		}
	}
}
