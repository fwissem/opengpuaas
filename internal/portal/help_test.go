package portal

import (
	"bytes"
	"fmt"
	"html"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/portal/ui"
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
			`<h2 class="pf-v6-c-empty-state__title-text">None of your namespaces has a team yet</h2>`,
			`<div class="pf-v6-c-empty-state__body">`,
			"Ask a cluster administrator to add your namespace to a team.",
			"Meanwhile, see what the cluster offers on",
			`href="/inventory"`,
			`<a href="/help#how-to-get-gpu-access">How to get GPU access</a>`,
			`<div class="pf-v6-c-empty-state__icon">`,
			`<a class="btn btn-primary" href="/inventory">See the free GPUs</a>`,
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
		for _, want := range []string{"How to get GPU access", "cluster administrator gives your namespace a team", "resourceClaimName", `href="/help" aria-current="page"`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: /help lacks %q", user, want)
			}
		}
		if strings.Contains(noPortalScript(body), "<script") || regexp.MustCompile(`(?i)\son[a-z]+=`).MatchString(body) {
			t.Errorf("%s: /help holds script", user)
		}
		// F9 wording H1: no file path under the guide without --docs-url.
		if strings.Contains(body, helpDocsLink) || strings.Contains(body, helpFallback) || strings.Contains(body, "docs/user-guide.md") {
			t.Errorf("%s: a docs link, or the file path, without --docs-url", user)
		}
		// The Administrator guide is linked from Help for administrators only.
		if has := strings.Contains(body, `<a href="/admin/guide">Administrator guide</a>`); has != (user == "root") {
			t.Errorf("%s: link to the Administrator guide is %v", user, has)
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
	// The first steps of the user guide, in the page's card.
	_, card, _ := strings.Cut(body, `<section class="card guide">`)
	_, list, ok := strings.Cut(card, `<ol class="steps">`)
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
		`<pre class="snippet" id="help-snippet" tabindex="0">spec:`,
		`<button type="button" class="btn btn-link" data-copy="help-snippet" hidden>Copy</button>`,
	} {
		if !strings.Contains(list, want) {
			t.Errorf("the Use step lacks %q:\n%s", want, list)
		}
	}
}

// helpFallback is the line Help showed under the guide without --docs-url,
// before the F9 wording (H1) removed it.
const helpFallback = "This page is <code>docs/user-guide.md</code> of the release."

// helpDocsLink is the text of Help's link to --docs-url: the page is the
// user guide, so the link is the same guide published elsewhere.
const helpDocsLink = "The same guide on the documentation site"

func TestHelpPageDocsURL(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.srv.cfg.DocsURL = "https://docs.example.com/gpu/user-guide"
	body := s.do("GET", "/help", "alice").Body.String()
	if !strings.Contains(body, `<a href="https://docs.example.com/gpu/user-guide">`+helpDocsLink+`</a>`) {
		t.Errorf("no docs link: %s", body)
	}
	if strings.Contains(body, helpFallback) {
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

// userGuideHeadings are the sections decision 31a asks of the user manual.
var userGuideHeadings = []string{
	"How to get GPU access", "What you get", "See what is free and what your team holds", "Reserve a GPU",
	"Use it in a pod", "Extend a reservation", "Request Lifetime", "Release a reservation", "Idle release",
	"What the messages mean", "Who to ask for a higher level",
}

// adminGuideHeadings are the sections decision 29 asks of the Guide.
var adminGuideHeadings = []string{
	"How the platform works",
	"Pools, cards and slices", "Static MIG and Dynamic MIG", "Teams and the team label",
	"Service levels and the level label", "Team quota per pool", "Timed and Lifetime reservations",
	"Idle release of Timed reservations", "What is billed, and to whom", "What the platform never does",
	"How to work with it",
	"Give a namespace GPU access", "Raise a namespace's level", "Mark pools default, open a pool to a team, set quotas",
	"Approve, refuse or switch a Lifetime request", "Delete or renew any reservation",
	"Turn idle release on or off and set its delay", "Read the usage and the billing report, and export it",
	"Read the trail", "What each alert means and what to do", "Where the settings live and who applies them",
}

var (
	guideHTMLHeading = regexp.MustCompile(`<h[2-4] id="[^"]*">(.*?)</h[2-4]>`)
	guideHTMLItem    = regexp.MustCompile(`(?s)<ol class="steps">(.*?)</ol>`)
	guideMDHeading   = regexp.MustCompile(`(?m)^#{2,4} (.+)$`)
	guideMDItem      = regexp.MustCompile(`(?m)^[0-9]+\. (.+)$`)
	guideMDLink      = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	guideAnyTag      = regexp.MustCompile(`<[^>]*>`)
	guideURL         = regexp.MustCompile(`(?i)(?:href|src|srcset|action|formaction|poster)\s*=\s*["']([^"']*)`)
)

// htmlText is the text of an HTML fragment, without its tags.
func htmlText(s string) string { return html.UnescapeString(guideAnyTag.ReplaceAllString(s, "")) }

// mdText is the text of a line of Markdown: no marks, a link as its text.
func mdText(s string) string {
	return strings.NewReplacer("**", "", "`", "").Replace(guideMDLink.ReplaceAllString(s, "$1"))
}

// checkPageIsFile: the page shows every heading of the file, in order, and
// every step of its ordered lists.
func checkPageIsFile(t *testing.T, body, file string) {
	t.Helper()
	src, err := fs.ReadFile(ui.Docs(), file)
	if err != nil {
		t.Fatal(err)
	}
	var want, got []string
	for _, m := range guideMDHeading.FindAllStringSubmatch(string(src), -1) {
		want = append(want, mdText(strings.TrimSpace(m[1])))
	}
	for _, m := range guideHTMLHeading.FindAllStringSubmatch(body, -1) {
		got = append(got, htmlText(m[1]))
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("headings of the page:\n%s\nwant those of %s:\n%s", strings.Join(got, "\n"), file, strings.Join(want, "\n"))
	}
	var items []string
	for _, m := range guideHTMLItem.FindAllStringSubmatch(body, -1) {
		for _, li := range strings.Split(m[1], "<li>")[1:] {
			items = append(items, htmlText(li))
		}
	}
	steps := guideMDItem.FindAllStringSubmatch(string(src), -1)
	if len(steps) != len(items) {
		t.Fatalf("%d steps on the page, %d in %s", len(items), len(steps), file)
	}
	for k, m := range steps {
		if want := mdText(m[1]); !strings.HasPrefix(items[k], want) {
			t.Errorf("step %d is %q, want it to start with %q", k+1, items[k], want)
		}
	}
}

// checkNothingLoadedFromOutside: every address in the page is the portal's.
func checkNothingLoadedFromOutside(t *testing.T, body string) {
	t.Helper()
	for _, m := range guideURL.FindAllStringSubmatch(body, -1) {
		if u := m[1]; !strings.HasPrefix(u, "/") && !strings.HasPrefix(u, "#") || strings.HasPrefix(u, "//") || strings.Contains(u, "http") {
			t.Errorf("the page refers to %q, outside the portal", u)
		}
	}
}

// TestHelpPageIsTheUserGuide (decision 31a): every signed-in user gets the
// user manual rendered from docs/user-guide.md, with its sections, and no
// link to an Admin route.
func TestHelpPageIsTheUserGuide(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, user := range []string{"alice", "root", "mallory"} {
		rec := s.do(http.MethodGet, "/help", user)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: GET /help: %d", user, rec.Code)
		}
		body := rec.Body.String()
		_, card, ok := strings.Cut(body, `<section class="card guide">`)
		if !ok {
			t.Fatalf("%s: /help has no guide card:\n%s", user, body)
		}
		for _, h := range userGuideHeadings {
			if !strings.Contains(card, ">"+html.EscapeString(h)+"</h2>") {
				t.Errorf("%s: /help lacks the section %q", user, h)
			}
		}
		for _, want := range []string{"awaiting approval", "notebook", "has no team", "has no GPU service level",
			fmt.Sprintf(pools.FullMessage, "X"), "is over its GPU quota", "does not offer"} {
			if !strings.Contains(card, want) {
				t.Errorf("%s: /help lacks %q", user, want)
			}
		}
		if strings.Contains(card, "/admin") {
			t.Errorf("%s: /help names an Admin route", user)
		}
		checkPageIsFile(t, body, "user-guide.md")
		checkNothingLoadedFromOutside(t, body)
	}
	if body := s.do(http.MethodGet, "/help", "alice").Body.String(); strings.Contains(body, `href="/admin`) {
		t.Error("a normal user's Help page links to the Admin view")
	}
}

// TestAdminGuidePage (decision 29): an administrator gets the Guide from
// docs/admin-guide.md, with its contents, as the last Admin tab; anyone
// else gets 404 and no link to it.
func TestAdminGuidePage(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	rec := s.do(http.MethodGet, routeAdminGuide, "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s as an administrator: %d", routeAdminGuide, rec.Code)
	}
	checkSecurityHeaders(t, rec.Header())
	body := rec.Body.String()
	// The Guide is no entry of the Administration menu (Help links it), so no
	// entry of the menu is current on its page.
	group := adminGroup.FindStringSubmatch(body)
	if group == nil || strings.Contains(group[1], "/admin/guide") || strings.Contains(group[1], `aria-current="page"`) {
		t.Errorf("the Administration menu lists the Guide, or marks an entry current on the Guide page: %v", group)
	}
	_, card, ok := strings.Cut(body, `<section class="card guide">`)
	if !ok {
		t.Fatalf("no guide card:\n%s", body)
	}
	for _, h := range adminGuideHeadings {
		if !regexp.MustCompile(`<h[23] id="[a-z0-9-]+">` + regexp.QuoteMeta(html.EscapeString(h)) + `</h[23]>`).MatchString(card) {
			t.Errorf("the Guide lacks the section %q", h)
		}
	}
	// The contents list every second-level heading, linked to its anchor.
	for _, h := range []string{"how-the-platform-works", "how-to-work-with-it"} {
		if !strings.Contains(card, `<li><a href="#`+h+`">`) || !strings.Contains(card, `<h2 id="`+h+`">`) {
			t.Errorf("the contents lack %s", h)
		}
	}
	if strings.Contains(noPortalScript(body), "<script") || regexp.MustCompile(`(?i)\son[a-z]+=`).MatchString(body) {
		t.Error("the Guide holds script")
	}
	checkPageIsFile(t, body, "admin-guide.md")
	checkNothingLoadedFromOutside(t, body)

	for _, user := range []string{"alice", "mallory"} {
		if rec := s.do(http.MethodGet, routeAdminGuide, user); rec.Code != http.StatusNotFound {
			t.Errorf("%s: GET %s: %d, want 404", user, routeAdminGuide, rec.Code)
		}
		for _, p := range []string{"/inventory", "/namespaces", "/help"} {
			if strings.Contains(s.do(http.MethodGet, p, user).Body.String(), routeAdminGuide) {
				t.Errorf("%s: %s links to the Guide", user, p)
			}
		}
	}
	if rec := s.do(http.MethodGet, routeAdminGuide, ""); rec.Code == http.StatusOK {
		t.Error("the Guide answers without an identity")
	}
}

// TestAdminGuideLinksLand: every "How this works" link of the Admin pages,
// drawn with a node outside OpenGPUaaS, and of their toasts to a section of
// the Guide names a heading the Guide has.
func TestAdminGuideLinksLand(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	outside(s, "node-b", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-b", Phase: v1alpha1.NodePhaseUnmanaged})
	guide := s.do(http.MethodGet, routeAdminGuide, "root").Body.String()
	links := 0
	for _, tab := range adminMenu {
		body := s.do(http.MethodGet, tab.href, "root").Body.String()
		for _, m := range regexp.MustCompile(`href="/admin/guide#([^"]+)"`).FindAllStringSubmatch(body, -1) {
			links++
			if !strings.Contains(guide, ` id="`+m[1]+`">`) {
				t.Errorf("%s links to /admin/guide#%s, which the Guide does not have", tab.href, m[1])
			}
		}
	}
	if links == 0 {
		t.Error("no Admin page links to a section of the Guide")
	}
	for flash, link := range flashLinks {
		if anchor, ok := strings.CutPrefix(link.Href, routeAdminGuide+"#"); ok && !strings.Contains(guide, ` id="`+anchor+`">`) {
			t.Errorf("the toast %s links to %s, which the Guide does not have", flash, link.Href)
		}
	}
}

// TestGuidesEmbeddedCopyIsCurrent: the copies the binary embeds are the
// files under docs/ (make generate refreshes them), so there is one source.
func TestGuidesEmbeddedCopyIsCurrent(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"user-guide.md", "admin-guide.md"} {
		want, err := os.ReadFile("../../docs/" + name)
		if err != nil {
			t.Fatal(err)
		}
		got, err := fs.ReadFile(ui.Docs(), name)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("internal/portal/ui/docs/%s differs from docs/%s: run make generate", name, name)
		}
	}
}

var (
	guideCode   = regexp.MustCompile("(?s)```.*?```|`[^`\n]*`")
	guideWord   = regexp.MustCompile(`(?i)\bassignments?\b`)
	guideMetric = regexp.MustCompile("`((?:opengpuaas|portal)_[a-z_]+)")
)

// TestGuidesSayWhatShips: the guides the portal shows name no page, flag or
// mechanism that is gone, say "reservation" (decision 33) except in code,
// and name only metrics the controller and the portal serve.
func TestGuidesSayWhatShips(t *testing.T) {
	t.Parallel()
	served := registeredNames(t)
	for _, name := range []string{"user-guide.md", "admin-guide.md"} {
		src, err := fs.ReadFile(ui.Docs(), name)
		if err != nil {
			t.Fatal(err)
		}
		text := string(src)
		for _, gone := range []string{"/admin/quotas", "--max-duration", "--default-duration", "deviceclass.resource.k8s.io/devices",
			"opengpuaas.io/max-duration", "the portal writes no namespace"} {
			if strings.Contains(text, gone) {
				t.Errorf("%s still names %q", name, gone)
			}
		}
		for _, line := range strings.Split(guideCode.ReplaceAllString(text, ""), "\n") {
			if guideWord.MatchString(line) {
				t.Errorf("%s says assignment outside code: %.120s", name, line)
			}
		}
		for _, m := range guideMetric.FindAllStringSubmatch(text, -1) {
			// A histogram is served as its series (_bucket, _sum, _count).
			if !slices.Contains(served, m[1]) && !slices.Contains(served, m[1]+"_count") {
				t.Errorf("%s names the metric %s, which nothing serves", name, m[1])
			}
		}
	}
}

// classicRouteTested is the one sentence every document uses for what was
// tested on the classic route (GPU Operator ClusterPolicy install).
const classicRouteTested = "tested on the lab A100 80GB (phase H 7 Dec 2026 and the final campaign 11 Dec 2026)"

var installPolicyCount = regexp.MustCompile("the (\\d+) policies of `deploy/base/policies`")

// TestInstallDocsSayWhatShips: the install guide and the known-issues page
// (not shown by the portal) state the number of policies the base ships,
// the one tested statement on the classic route, and a fresh install only.
func TestInstallDocsSayWhatShips(t *testing.T) {
	t.Parallel()
	read := func(path string) string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	// Policies: the entries of the base's kustomization except the ConfigMap.
	shipped := 0
	for _, line := range strings.Split(read("../../deploy/base/policies/kustomization.yaml"), "\n") {
		if name, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "  - "); ok && name != "params.yaml" {
			shipped++
		}
	}
	install := read("../../docs/install.md")
	if m := installPolicyCount.FindStringSubmatch(install); m == nil || m[1] != fmt.Sprint(shipped) {
		t.Errorf("docs/install.md must say \"the %d policies of `deploy/base/policies`\", found %q", shipped, m)
	}

	for _, path := range []string{"docs/install.md", "docs/known-issues.md", "docs/admin-guide.md", "docs/architecture.md", "docs/real-gpu-test.md", "CHANGELOG.md"} {
		if !strings.Contains(read("../../"+path), classicRouteTested) {
			t.Errorf("%s lacks the classic route statement %q", path, classicRouteTested)
		}
	}
	for _, name := range []string{"install.md", "known-issues.md"} {
		if strings.Contains(strings.ToLower(read("../../docs/"+name)), "proven only on the simulated driver") {
			t.Errorf("docs/%s still says \"proven only on the simulated driver\"", name)
		}
	}

	// 0.2 renamed the API group, namespace, kinds and roles: nothing carries over.
	if !strings.Contains(install, "0.2 is a fresh install only") || strings.Contains(install, "Upgrading from 0.1") {
		t.Error("docs/install.md must say \"0.2 is a fresh install only\" and give no upgrade from 0.1")
	}
}

// Round 5 of decision 42: the Help names the pool mode an administrator
// sets, not every pool of whole cards.
func TestHelpNamesTheWholeCardMode(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/help", "alice").Body.String()
	if !strings.Contains(body, "When the administrator set the pool to whole-card mode, choose the number of cards instead") || strings.Contains(body, "In a pool of whole cards, choose") {
		t.Errorf("the Help's whole-card sentence:\n%s", textOf(mainContent(body)))
	}
}
