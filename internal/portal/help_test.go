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
			`<section class="pf-v6-c-empty-state">`,
			`<h2 class="pf-v6-c-empty-state__title-text">No namespace with a team for you</h2>`,
			`<div class="pf-v6-c-empty-state__body">`,
			"No namespace you can deploy to has a team yet, so none can get GPUs.",
			"A cluster administrator must give the namespace a team (its team label).",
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
		for _, want := range []string{"How to get GPU access", "cluster administrator gives your namespace a team", "resourceClaimName", "docs/user-guide.md", `href="/help" aria-current="page"`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: /help lacks %q", user, want)
			}
		}
		if strings.Contains(noPortalScript(body), "<script") || regexp.MustCompile(`(?i)\son[a-z]+=`).MatchString(body) {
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
	if body := s.do("GET", "/inventory", "alice").Body.String(); !strings.Contains(body, `href="/help" class="pf-v6-c-nav__link"`) {
		t.Error("the header has no Help link")
	}
}

// TestHelpPageSteps: the six steps are one ordered list, each led by its
// word in bold, and the pod snippet carries a Copy button that stays hidden
// until portal.js wires it.
func TestHelpPageSteps(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/help", "alice").Body.String()
	_, list, ok := strings.Cut(body, `<section class="card">`+"\n"+`  <ol class="steps">`)
	list, _, _ = strings.Cut(list, "</ol>")
	if !ok {
		t.Fatalf("/help has no ordered list of steps in its card:\n%s", body)
	}
	var leads []string
	for _, m := range regexp.MustCompile(`<li><strong>([^<]+)</strong>`).FindAllStringSubmatch(list, -1) {
		leads = append(leads, m[1])
	}
	wantLeads := []string{"Namespace.", "Pools and quota.", "Request.", "Use.", "Extend or release.", "Who to ask."}
	if strings.Join(leads, "|") != strings.Join(wantLeads, "|") || strings.Count(list, "<li>") != len(wantLeads) {
		t.Errorf("steps led by %q, want %q", leads, wantLeads)
	}
	for _, want := range []string{
		`<pre class="snippet" id="help-snippet">spec:`,
		`<button type="button" class="btn btn-link" data-copy="help-snippet" hidden>Copy</button>`,
	} {
		if !strings.Contains(list, want) {
			t.Errorf("the Use step lacks %q:\n%s", want, list)
		}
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
