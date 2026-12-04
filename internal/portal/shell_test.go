package portal

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/portal/ui"
)

// shellPages are pages every kind of user can open: the shell around each of
// them is the same.
var shellPages = []string{"/inventory", "/namespaces", "/assign", "/help"}

func TestAdminEntryOnlyForAdministrators(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, p := range shellPages {
		user := s.do("GET", p, "alice").Body.String()
		if strings.Contains(user, "/admin") || strings.Contains(user, ">Admin<") || strings.Contains(user, "Admin</") {
			t.Errorf("%s as a normal user holds an Admin entry", p)
		}
		admin := s.do("GET", p, "root").Body.String()
		if !strings.Contains(admin, `href="/admin"`) || !strings.Contains(admin, ">Admin<") {
			t.Errorf("%s as an administrator lacks the Admin link or label", p)
		}
	}
}

func TestShellMarkup(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/help", "alice").Body.String()
	for _, want := range []string{
		`<title>Help - OpenGPUaaS</title>`,
		`href="/static/vendor/patternfly/patternfly.min.css"`,
		`href="/static/portal.css"`,
		`<script src="/static/portal.js" defer></script>`,
		`class="pf-v6-c-masthead pf-v6-theme-dark`,
		`class="pf-v6-c-nav pf-m-horizontal"`,
		`>OpenGPUaaS</span>`,
		`href="/help" aria-current="page"`,
		`<span class="user-name">alice</span>`,
		`class="pf-v6-c-page__main-section"`,
		`class="pf-v6-c-alert-group pf-m-toast`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(body, "GPU portal") {
		t.Error("the old product name is still shown")
	}
}

// The pages of a person who is signed out or has no usable session show the
// brand alone: nothing to click in the header.
func TestSignedOutShellsHaveNoMenu(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	page := s.do(http.MethodGet, "/inventory", "alice")
	signedOut := signOut(s, "alice", csrfCookie(page), signOutToken(t, "inventory", page.Body.String()), routeSignOut)
	strict := newStrictServer(t)
	r := httptest.NewRequest(http.MethodGet, "/inventory", nil)
	r.Header.Set(auth.DefaultTokenHeader, "refused-token")
	r.AddCookie(&http.Cookie{Name: reloginCookie, Value: "1"})
	for name, rec := range map[string]*httptest.ResponseRecorder{"signed out": signedOut, "sign in again": serve(strict, r)} {
		body := rec.Body.String()
		if !strings.Contains(body, "pf-v6-c-masthead") || !strings.Contains(body, ">OpenGPUaaS</span>") {
			t.Errorf("%s: no masthead with the brand in %d", name, rec.Code)
		}
		for _, bad := range []string{"pf-v6-c-nav", `href="/inventory"`, `href="/namespaces"`, `href="/assign"`, `href="/help"`, `href="/admin"`, "user-name"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s: the page holds %q", name, bad)
			}
		}
	}
}

// The Signed out and Sign in again pages hold their body in one narrow card,
// heading first.
func TestSignedOutPagesAreANarrowCard(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	page := s.do(http.MethodGet, "/inventory", "alice")
	signedOut := signOut(s, "alice", csrfCookie(page), signOutToken(t, "inventory", page.Body.String()), routeSignOut)
	r := httptest.NewRequest(http.MethodGet, "/inventory", nil)
	r.Header.Set(auth.DefaultTokenHeader, "refused-token")
	r.AddCookie(&http.Cookie{Name: reloginCookie, Value: "1"})
	for _, tt := range []struct {
		name string
		rec  *httptest.ResponseRecorder
		last string
	}{
		{name: "signed out", rec: signedOut, last: `<a href="/oauth/sign_out">Continue</a>`},
		{name: "sign in again", rec: serve(newStrictServer(t), r), last: `<a href="/oauth/sign_out">Sign in again</a>`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := mainContent(tt.rec.Body.String())
			_, card, ok := strings.Cut(body, `<section class="card card-narrow">`)
			if !ok {
				t.Fatalf("no narrow card:\n%s", body)
			}
			card, _, _ = strings.Cut(card, "</section>")
			if !strings.HasPrefix(strings.TrimSpace(card), `<div class="page-header">`) {
				t.Errorf("the card does not start with the page header:\n%s", card)
			}
			if !strings.Contains(card, tt.last) {
				t.Errorf("the card lacks %q:\n%s", tt.last, card)
			}
		})
	}
}

var flashAlert = regexp.MustCompile(`<div class="pf-v6-c-alert pf-m-inline pf-m-success"[^>]*data-toast[^>]*>`)

func TestResultOfAnActionIsShownOnceAsAnAlert(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20480Mi", "2h", "my-gpu"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /assign: %d %s", rec.Code, rec.Body.String())
	}
	var flash *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == flashCookie {
			flash = c
		}
	}
	if flash == nil || flash.SameSite != http.SameSiteStrictMode || flash.Path != "/" || !flash.HttpOnly || !flash.Secure || flash.MaxAge <= 0 || flash.MaxAge > 120 {
		t.Fatalf("flash cookie = %+v", flash)
	}
	r := httptest.NewRequest("GET", "/namespaces", nil)
	r.Header.Set(auth.DefaultTokenHeader, tokenAlice)
	r.Header.Set(auth.DefaultUserHeader, "alice")
	r.AddCookie(flash)
	page := httptest.NewRecorder()
	s.handler.ServeHTTP(page, r)
	body := page.Body.String()
	if !flashAlert.MatchString(body) || !strings.Contains(body, "Reservation requested.") {
		t.Errorf("no result alert after the action:\n%s", body)
	}
	cleared := false
	for _, c := range page.Result().Cookies() {
		cleared = cleared || (c.Name == flashCookie && c.MaxAge < 0)
	}
	if !cleared {
		t.Error("the flash cookie is not cleared after it is shown")
	}
	// A forged value shows nothing.
	r = httptest.NewRequest("GET", "/namespaces", nil)
	r.Header.Set(auth.DefaultTokenHeader, tokenAlice)
	r.Header.Set(auth.DefaultUserHeader, "alice")
	r.AddCookie(&http.Cookie{Name: flashCookie, Value: "<b>x</b>"})
	page = httptest.NewRecorder()
	s.handler.ServeHTTP(page, r)
	if flashAlert.MatchString(page.Body.String()) || strings.Contains(page.Body.String(), "<b>x</b>") {
		t.Error("a forged flash value is shown")
	}
}

// portalScript is the one script tag of the base layout: an external file of
// the portal's own, never an inline script.
const portalScript = `<script src="/static/portal.js" defer></script>`

// noPortalScript is body without portalScript, so that a check for any other
// script still catches it.
func noPortalScript(body string) string { return strings.ReplaceAll(body, portalScript, "") }

var (
	staticRef   = regexp.MustCompile(`(?:href|src)="(/static/[^"]+)"`)
	anyURL      = regexp.MustCompile(`(?i)(?:https?:)?//[a-z0-9.-]+\.[a-z]{2,}`)
	inlineBody  = regexp.MustCompile(`(?is)<script\b[^>]*>(.*?)</script>`)
	inlineStyle = regexp.MustCompile(`(?i)<style\b|\sstyle=`)
)

// renderedPages renders every page template with representative data: the
// pages of a user and of an administrator, the sign-out pages, a refusal and
// the page of a refused identity.
func renderedPages(t *testing.T, s testServer) map[string]string {
	t.Helper()
	pages := map[string]string{}
	for _, user := range []string{"alice", "root"} {
		for _, p := range []string{"/inventory", "/namespaces", "/assign?namespace=team-b", "/help", "/billing", "/admin", "/admin/fragmentation",
			"/admin/pools", "/admin/settings", "/admin/namespaces", "/admin/teams", "/admin/teams/team-b", "/admin/approvals", "/admin/billing",
			"/admin/past", "/sign-out", "/nope"} {
			pages[user+" "+p] = s.do("GET", p, user).Body.String()
		}
	}
	pages["root preview"] = s.do("GET", previewURL(squadKey, divisionKey), "root").Body.String()
	pages["refusal"] = s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20480Mi", "2h", "x y"), true).Body.String()
	page := s.do(http.MethodGet, "/inventory", "alice")
	pages["signed out"] = signOut(s, "alice", csrfCookie(page), signOutToken(t, "inventory", page.Body.String()), routeSignOut).Body.String()
	r := httptest.NewRequest(http.MethodGet, "/inventory", nil)
	r.Header.Set(auth.DefaultTokenHeader, "refused-token")
	r.AddCookie(&http.Cookie{Name: reloginCookie, Value: "1"})
	pages["sign in again"] = serve(newStrictServer(t), r).Body.String()
	return pages
}

func TestPagesHoldNoInlineScriptNorOutsideURL(t *testing.T) {
	t.Parallel()
	for name, body := range renderedPages(t, newAdminServer(t)) {
		if len(body) < 200 {
			t.Errorf("%s: page too short to be one (%d bytes)", name, len(body))
		}
		for _, m := range inlineBody.FindAllStringSubmatch(body, -1) {
			if strings.TrimSpace(m[1]) != "" {
				t.Errorf("%s: inline script %q", name, m[1])
			}
		}
		if m := eventAttr.FindString(body); m != "" {
			t.Errorf("%s: event handler attribute %q", name, m)
		}
		if inlineStyle.MatchString(body) || strings.Contains(strings.ToLower(body), "javascript:") {
			t.Errorf("%s: inline style or javascript: URL", name)
		}
		if m := anyURL.FindString(strings.ReplaceAll(body, "http://www.w3.org", "")); m != "" {
			t.Errorf("%s: URL to another origin %q", name, m)
		}
	}
}

func TestEveryAssetOfAPageIsServedFromTheBinary(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	seen := map[string]bool{}
	for name, body := range renderedPages(t, s) {
		for _, m := range staticRef.FindAllStringSubmatch(body, -1) {
			if seen[m[1]] {
				continue
			}
			seen[m[1]] = true
			if rec := s.do("GET", m[1], ""); rec.Code != 200 || rec.Body.Len() == 0 {
				t.Errorf("%s: %s: %d, %d bytes", name, m[1], rec.Code, rec.Body.Len())
			}
		}
	}
	for _, want := range []string{"/static/portal.css", "/static/portal.js", "/static/vendor/patternfly/patternfly.min.css"} {
		if !seen[want] {
			t.Errorf("no page references %s", want)
		}
	}
	// What the stylesheet pulls in is served too, with a type the browser accepts.
	css := s.do("GET", "/static/vendor/patternfly/patternfly.min.css", "").Body.String()
	fonts := regexp.MustCompile(`url\((assets/(?:fonts/RedHat[A-Za-z]+|pficon)/[^)]+\.woff2)\)`).FindAllStringSubmatch(css, -1)
	if len(fonts) != 7 {
		t.Fatalf("the stylesheet names %d font files, want 7", len(fonts))
	}
	for _, m := range fonts {
		rec := s.do("GET", "/static/vendor/patternfly/"+m[1], "")
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "font/woff2" || rec.Header().Get("Cache-Control") != staticMaxAge {
			t.Errorf("%s: %d %q %q", m[1], rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Cache-Control"))
		}
	}
	if got := s.do("GET", "/static/portal.js", "").Header().Get("Content-Type"); !strings.HasPrefix(got, "text/javascript") {
		t.Errorf("portal.js: Content-Type %q", got)
	}
	for _, p := range []string{"/static/vendor", "/static/vendor/", "/static/vendor/patternfly", "/static/vendor/patternfly/assets", "/static/vendor/../portal.css"} {
		if got := s.do("GET", p, "").Code; got != 404 {
			t.Errorf("GET %s = %d, want 404 (no directory listing)", p, got)
		}
	}
}

// The one script the portal ships is portal.js, and it makes no request,
// evaluates no string and writes HTML only from the one constant it holds.
func TestOnlyPortalScriptIsShippedAndItIsPlain(t *testing.T) {
	t.Parallel()
	var js []string
	err := fs.WalkDir(ui.Static(), ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (strings.HasSuffix(p, ".js") || strings.HasSuffix(p, ".mjs")) {
			js = append(js, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(js) != 1 || js[0] != "portal.js" {
		t.Fatalf("script files = %v, want only portal.js", js)
	}
	src, err := fs.ReadFile(ui.Static(), "portal.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"fetch(", "XMLHttpRequest", "eval(", "Function("} {
		if strings.Contains(string(src), bad) {
			t.Errorf("portal.js contains %q", bad)
		}
	}
	for _, m := range regexp.MustCompile(`innerHTML\s*=\s*([^;]*);`).FindAllStringSubmatch(string(src), -1) {
		if rhs := strings.TrimSpace(m[1]); !strings.HasPrefix(rhs, "'") || !strings.HasSuffix(rhs, "'") || strings.Contains(rhs, "' +") || strings.Contains(rhs, "+ '") {
			t.Errorf("portal.js sets innerHTML from %q, not a constant string", rhs)
		}
	}
}

// adminTabs is the Admin sub-navigation in the order it is drawn.
var adminTabs = []struct{ name, href string }{
	{"Reservations", "/admin"},
	{"Namespaces", "/admin/namespaces"},
	{"Teams", "/admin/teams"},
	{"Pools", "/admin/pools"},
	{"Settings", "/admin/settings"},
	{"Approvals", "/admin/approvals"},
	{"Fragmentation", "/admin/fragmentation"},
	{"Billing", "/admin/billing"},
	{"Guide", "/admin/guide"},
}

var (
	adminTabsNav = regexp.MustCompile(`(?s)<nav class="pf-v6-c-tabs" aria-label="Admin view">\s*<ul class="pf-v6-c-tabs__list" role="list">(.*?)</ul>\s*</nav>`)
	adminTabItem = regexp.MustCompile(`<li class="pf-v6-c-tabs__item( pf-m-current)?"><a class="pf-v6-c-tabs__link" href="([^"]+)"( aria-current="page")?><span class="pf-v6-c-tabs__item-text">([A-Za-z]+)</span>(.*?)</a></li>`)
)

// The Admin sub-navigation is PatternFly tabs: every tab in order, the page's
// own tab current (pf-m-current and aria-current), and the count of waiting
// Lifetime requests as a badge on Approvals where the page counts them.
func TestAdminNavIsPatternFlyTabs(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	setLifetimeLimit(s, "40Gi")
	waitingLifetimeRequest(s, "team-b", "wanted")
	const badge = ` <span class="pf-v6-c-badge pf-m-unread">1<span class="pf-v6-screen-reader"> waiting</span></span>`
	pages := []struct {
		path    string
		current int // index in adminTabs
		counted bool
	}{
		{"/admin", 0, true},
		{"/admin/namespaces", 1, false},
		{"/admin/teams", 2, false},
		{"/admin/teams/team-a", 2, false},
		{"/admin/pools", 3, false},
		{"/admin/settings", 4, false},
		{"/admin/approvals", 5, true},
		{"/admin/fragmentation", 6, false},
		{"/admin/billing", 7, false},
		{"/admin/guide", 8, false},
	}
	for _, page := range pages {
		t.Run(page.path, func(t *testing.T) {
			rec := s.do(http.MethodGet, page.path, "root")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s: %d", page.path, rec.Code)
			}
			nav := adminTabsNav.FindStringSubmatch(rec.Body.String())
			if nav == nil {
				t.Fatal("no PatternFly tabs labelled Admin view")
			}
			items := adminTabItem.FindAllStringSubmatch(nav[1], -1)
			if len(items) != len(adminTabs) || strings.Count(nav[1], "<li") != len(adminTabs) {
				t.Fatalf("%d tabs, want %d:\n%s", len(items), len(adminTabs), nav[1])
			}
			for j, it := range items {
				isCurrent := j == page.current
				if it[4] != adminTabs[j].name || it[2] != adminTabs[j].href || (it[1] != "") != isCurrent || (it[3] != "") != isCurrent {
					t.Errorf("tab %d is %q, want %s to %s, current %v", j, it[0], adminTabs[j].name, adminTabs[j].href, isCurrent)
				}
			}
			if got := items[5][5]; (page.counted && got != badge) || (!page.counted && got != "") {
				t.Errorf("the Approvals tab carries %q", got)
			}
		})
	}
}

// A Copy button (data-copy naming the element to copy) is hidden in the
// markup: portal.js shows it only where the clipboard API exists, and copies
// the text, never markup.
func TestPortalScriptWiresTheCopyButtons(t *testing.T) {
	t.Parallel()
	src, err := fs.ReadFile(ui.Static(), "portal.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"querySelectorAll('button[data-copy]')",
		"navigator.clipboard",
		".hidden = false",
		"addEventListener('click'",
		"writeText(source.textContent)",
	} {
		if !strings.Contains(string(src), want) {
			t.Errorf("portal.js lacks %q", want)
		}
	}
}

// An element with the hidden attribute stays hidden whatever its class
// draws: .btn sets display, so without this rule a Copy button would show
// (and do nothing) before or without the script.
func TestStylesheetKeepsHiddenElementsHidden(t *testing.T) {
	t.Parallel()
	css, err := fs.ReadFile(ui.Static(), "portal.css")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(css), "[hidden] { display: none !important; }") {
		t.Error("portal.css lacks the global [hidden] rule")
	}
}
