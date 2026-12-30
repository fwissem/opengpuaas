package portal

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"maps"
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
		`<html lang="en" class="pf-v6-theme-dark">`,
		`<title>Help - OpenGPUaaS</title>`,
		`href="/static/vendor/patternfly/patternfly.min.css"`,
		`href="/static/portal.css"`,
		portalScript,
		// The masthead follows the root's theme: no theme class of its own,
		// or its PatternFly parts (the Admin label, the badge) stay dark on
		// the light bar.
		`<header class="pf-v6-c-masthead masthead">`,
		`<nav class="pf-v6-c-nav" aria-label="Main">`,
		`<div class="pf-v6-c-masthead__brand"><span class="pf-v6-c-masthead__logo">` + logoImages + `</span></div>`,
		themeSwitch,
		`<a class="nav-toggle" href="#sidebar" aria-controls="sidebar" aria-label="Menu">`,
		`<div class="pf-v6-c-page__sidebar sidebar" id="sidebar">`,
		`<a class="nav-close" href="#main">`,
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
	signedOut := signOutAs(t, s, "alice", routeSignOut)
	strict := newStrictServer(t)
	r := httptest.NewRequest(http.MethodGet, "/inventory", nil)
	r.Header.Set(auth.DefaultTokenHeader, "refused-token")
	r.AddCookie(&http.Cookie{Name: reloginCookie, Value: "1"})
	for name, rec := range map[string]*httptest.ResponseRecorder{"signed out": signedOut, "sign in again": serve(strict, r)} {
		body := rec.Body.String()
		if !strings.Contains(body, `<p class="signin-brand">`+logoImages+`</p>`) {
			t.Errorf("%s: no logo at the top of the card in %d", name, rec.Code)
		}
		for _, bad := range []string{"pf-v6-c-nav", `href="/inventory"`, `href="/namespaces"`, `href="/assign"`, `href="/help"`, `href="/admin"`, "user-name", "theme-switch"} {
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
	signedOut := signOutAs(t, s, "alice", routeSignOut)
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
			if !strings.HasPrefix(strings.TrimSpace(card), `<p class="signin-brand">`+logoImages+`</p>
  <div class="page-header">`) {
				t.Errorf("the card does not start with the logo and the page header:\n%s", card)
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
	long := idleAssignment(s, "team-b", "long")
	rec := s.postForm(t, "/namespaces/team-b/assignments/long/extend", "alice", extendForm(long, "1"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST extend: %d %s", rec.Code, rec.Body.String())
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
	if !flashAlert.MatchString(body) || !strings.Contains(body, "Days added.") {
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
// the portal's own, never an inline script. Not deferred: its first
// statements apply the reader's stored theme before the first paint.
const portalScript = `<script src="/static/portal.js"></script>`

// logoImages are the logo (decision 39): the brand files as they are, one
// per theme, which the stylesheet switches.
const logoImages = `<img class="logo logo-on-dark" src="/static/brand/opengpuaas-logo-on-dark.svg" alt="OpenGPUaaS" width="632" height="120">` +
	`<img class="logo logo-on-light" src="/static/brand/opengpuaas-logo.svg" alt="OpenGPUaaS" width="635" height="120">`

// themeSwitch is the masthead's light/dark switch (decision 37), hidden
// until portal.js shows it: without script it could do nothing.
const themeSwitch = `<button type="button" class="theme-switch" id="theme-switch" aria-pressed="false" hidden>Switch to light theme</button>`

// brandFiles are the SHA-256 of the logo files (decision 39), copied byte
// for byte from the owner's brand folder: a changed logo needs a deliberate
// change here.
var brandFiles = map[string]string{
	"opengpuaas-icon.svg":         "5a612b2cd034f10d0e662f994fad6a4b09edb2410c2ead3ac8fdd1d96d9ffffa",
	"opengpuaas-icon-light.svg":   "bad54305e9081b2bd87654b4fb463858928dbdef96f79e657dad2271e2c18756",
	"opengpuaas-logo.svg":         "d0d1ba6835f684afeafc36837ad8b95259f4892fa65f4026bde34a0263c63cb7",
	"opengpuaas-logo-black.svg":   "380ca9cfa5363532ac538f992d0a921da890a79f7460de746074cc733435ee9d",
	"opengpuaas-logo-on-dark.svg": "0f8317edaa8b21bdb7321b929c0cef3cd199e7d2c5b90ef9a9927a1adf303101",
	"opengpuaas-logo-white.svg":   "831053adf73cded10be4e167ecb6538a2e68f892208855c5030572c28d2ade69",
}

func TestBrandFilesAreTheOwnersFiles(t *testing.T) {
	t.Parallel()
	entries, err := fs.ReadDir(ui.Static(), "brand")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(brandFiles) {
		t.Errorf("%d files in static/brand, want %d", len(entries), len(brandFiles))
	}
	for name, want := range brandFiles {
		b, err := fs.ReadFile(ui.Static(), "brand/"+name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := fmt.Sprintf("%x", sha256.Sum256(b)); got != want {
			t.Errorf("%s: SHA-256 %s, want %s", name, got, want)
		}
		// Served as an <img>, an SVG runs no script; it must not fetch either.
		if s := string(b); strings.Contains(s, "<script") || strings.Contains(s, "href=") || strings.Contains(s, "url(") {
			t.Errorf("%s holds a script or a reference", name)
		}
	}
}

// Every page's tab icon is the brand's icon: the pages keep naming
// /static/favicon.svg, whose bytes are opengpuaas-icon.svg.
func TestTabIconIsTheBrandIcon(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for name, body := range renderedPages(t, s) {
		if !strings.Contains(body, `<link rel="icon" href="/static/favicon.svg" type="image/svg+xml">`) {
			t.Errorf("%s: no tab icon", name)
		}
	}
	icon, err := fs.ReadFile(ui.Static(), "brand/opengpuaas-icon.svg")
	if err != nil {
		t.Fatal(err)
	}
	if rec := s.do(http.MethodGet, "/static/favicon.svg", ""); rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), icon) {
		t.Errorf("/static/favicon.svg: %d, not the brand icon", rec.Code)
	}
}

// mastheadOf is the masthead of a page.
func mastheadOf(body string) string {
	_, h, _ := strings.Cut(body, `<header class="pf-v6-c-masthead`)
	h, _, _ = strings.Cut(h, "</header>")
	return h
}

// The masthead carries the logo, never the name as text (decision 39); the
// pages without a session carry it at the top of their card, the guides
// above their title.
func TestLogoNotTheNameAsText(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for name, body := range renderedPages(t, s) {
		m := mastheadOf(body)
		if !strings.Contains(m, `<div class="pf-v6-c-masthead__brand"><span class="pf-v6-c-masthead__logo">`+logoImages+`</span></div>`) {
			t.Errorf("%s: the masthead lacks the logo:\n%s", name, m)
		}
		if strings.Contains(m, `class="brand"`) || strings.Contains(m, ">OpenGPUaaS<") {
			t.Errorf("%s: the masthead writes the name as text", name)
		}
		if strings.Contains(name, "sign in again") || strings.Contains(name, "signed out") {
			if !strings.Contains(body, `<p class="signin-brand">`+logoImages+`</p>`) {
				t.Errorf("%s: no logo in the card", name)
			}
		}
	}
	// A fresh server: the pages above used up alice's request budget. The
	// guides carry no second logo under the masthead (decision 42).
	g := newAdminServer(t)
	for _, p := range []struct{ path, user string }{{"/help", "alice"}, {"/admin/guide", "root"}} {
		body := mainContent(g.do(http.MethodGet, p.path, p.user).Body.String())
		if strings.Contains(body, "guide-brand") || strings.Contains(body, logoImages) {
			t.Errorf("%s: a second logo above the guide's title:\n%s", p.path, body)
		}
	}
}

// Decision 43 (axe-core): a link in running text is told apart without
// colour, by an underline, while the menu, the buttons and the chips keep
// none; every snippet that may scroll is reachable by keyboard.
func TestLinksInTextAndSnippetsAreAccessible(t *testing.T) {
	t.Parallel()
	css, err := fs.ReadFile(ui.Static(), "portal.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{
		"main p a:not(.btn), main li a:not(.btn), main td a:not(.btn), main dd a:not(.btn), main .muted a, main .alert a { text-decoration: underline; text-underline-offset: 0.15em; }",
		".pf-v6-c-alert__title a { text-decoration: underline; text-underline-offset: 0.15em; }", // a toast's link, once the script moved the toast out of main (round 7)
	} {
		if !strings.Contains(string(css), rule) {
			t.Errorf("portal.css lacks %q", rule)
		}
	}
	snippet := regexp.MustCompile(`<pre class="snippet"[^>]*>`)
	for name, body := range renderedPages(t, newWriteServer(t)) {
		for _, pre := range snippet.FindAllString(body, -1) {
			if !strings.Contains(pre, ` tabindex="0"`) {
				t.Errorf("%s: a snippet the keyboard cannot reach: %s", name, pre)
			}
		}
	}
}

// The light/dark switch (decision 37): every page is dark from the server,
// the switch is a button that says its state and is shown by the script
// only; the choice stays in the browser (localStorage), never a cookie.
func TestThemeSwitch(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for name, body := range renderedPages(t, s) {
		if !strings.HasPrefix(body, "<!DOCTYPE html>\n<html lang=\"en\" class=\"pf-v6-theme-dark\">\n") {
			t.Errorf("%s: the root is not dark by default", name)
		}
		signedIn := strings.Contains(body, `class="user-name"`)
		if signedIn != strings.Contains(mastheadOf(body), themeSwitch) {
			t.Errorf("%s: signed in %v, theme switch %v", name, signedIn, !signedIn)
		}
		head, _, _ := strings.Cut(body, "</head>")
		script, css := strings.Index(head, portalScript), strings.Index(head, `<link rel="stylesheet"`)
		if script < 0 || css < 0 || script > css {
			t.Errorf("%s: portal.js is not in <head> before the stylesheets", name)
		}
	}
	src, err := fs.ReadFile(ui.Static(), "portal.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(src)
	// Decision 42: the label names what pressing does, in both looks.
	for _, want := range []string{"'opengpuaas-theme'", "'opengpuaas-menu'", "getElementById('theme-switch')", "setAttribute('aria-pressed'", "classList.toggle('pf-v6-theme-dark'",
		"button.textContent = light ? 'Switch to dark theme' : 'Switch to light theme'"} {
		if !strings.Contains(js, want) {
			t.Errorf("portal.js lacks %q", want)
		}
	}
	// The stored theme applies before the first paint: at the top of the
	// script, not in a DOMContentLoaded handler.
	if i := strings.Index(js, "getItem(THEME)"); i < 0 || i > strings.Index(js, "addEventListener('DOMContentLoaded'") {
		t.Error("portal.js does not apply the stored theme before the page is parsed")
	}
	if strings.Contains(strings.ToLower(js), "cookie") {
		t.Error("portal.js touches a cookie")
	}
}

// currentEntry is the side menu's entry of the page shown: its link, icon
// and label.
func currentEntry(href, icon, label string) string {
	return `<li class="pf-v6-c-nav__item"><a href="` + href + `" aria-current="page" class="pf-v6-c-nav__link pf-m-current">` +
		`<span class="nav-icon nav-icon-` + icon + `" aria-hidden="true"></span><span class="nav-label">` + label + `</span></a></li>`
}

// navIcon is one entry of the side menu: its icon (decorative) and its label.
var navIcon = regexp.MustCompile(`class="pf-v6-c-nav__link(?: pf-m-current)?"><span class="nav-icon (nav-icon-[a-z]+)" aria-hidden="true"></span><span class="nav-label">`)

// Every entry of the side menu has its icon before its label (decision 37):
// one per destination, the two Billing entries sharing theirs.
func TestEveryMenuEntryHasAnIcon(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for _, tt := range []struct {
		user    string
		entries int
	}{{"alice", len(userMenu)}, {"root", len(userMenu) + len(adminMenu)}} {
		body := s.do(http.MethodGet, "/help", tt.user).Body.String()
		icons := navIcon.FindAllStringSubmatch(body, -1)
		if n := strings.Count(body, `class="pf-v6-c-nav__link`); len(icons) != tt.entries || n != tt.entries {
			t.Errorf("%s: %d entries with an icon of %d, want %d", tt.user, len(icons), n, tt.entries)
		}
		seen := map[string]int{}
		for _, m := range icons {
			seen[m[1]]++
		}
		for class, n := range seen {
			if n > 1 && class != "nav-icon-billing" {
				t.Errorf("%s: %s used %d times", tt.user, class, n)
			}
		}
	}
	// The icons' font is served from the binary.
	rec := s.do(http.MethodGet, "/static/vendor/patternfly/assets/fonts/webfonts/fa-solid-900.woff2", "")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "font/woff2" {
		t.Errorf("fa-solid-900.woff2: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}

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
		for _, p := range []string{"/inventory", "/namespaces", "/assign?namespace=team-b", "/help", "/billing", "/admin", "/admin/home", "/admin/usage",
			"/admin/pools", "/admin/settings", "/admin/teams-namespaces", "/admin/teams/team-b", "/admin/approvals",
			"/admin/past", "/sign-out", "/nope"} {
			pages[user+" "+p] = s.do("GET", p, user).Body.String()
		}
	}
	pages["root preview"] = s.do("GET", previewURL(squadKey, divisionKey), "root").Body.String()
	pages["refusal"] = s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20480Mi", "2h", "x y"), true).Body.String()
	pages["signed out"] = signOutAs(t, s, "alice", routeSignOut).Body.String()
	r := httptest.NewRequest(http.MethodGet, "/inventory", nil)
	r.Header.Set(auth.DefaultTokenHeader, "refused-token")
	r.AddCookie(&http.Cookie{Name: reloginCookie, Value: "1"})
	pages["sign in again"] = serve(newStrictServer(t), r).Body.String()
	maps.Copy(pages, managedPoolPages(t))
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
	for _, want := range []string{"/static/portal.css", "/static/charts.css", "/static/portal.js", "/static/vendor/patternfly/patternfly.min.css"} {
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
	for _, bad := range []string{"XMLHttpRequest", "eval(", "Function("} {
		if strings.Contains(string(src), bad) {
			t.Errorf("portal.js contains %q", bad)
		}
	}
	// The one request the script makes (decision 45): the same-origin
	// version poll, and nothing else.
	if n := strings.Count(string(src), "fetch("); n != 1 || !strings.Contains(string(src), "fetch('/api/v1/version'") {
		t.Errorf("portal.js has %d fetch calls; want the version poll alone", n)
	}
	for _, m := range regexp.MustCompile(`innerHTML\s*=\s*([^;]*);`).FindAllStringSubmatch(string(src), -1) {
		if rhs := strings.TrimSpace(m[1]); !strings.HasPrefix(rhs, "'") || !strings.HasSuffix(rhs, "'") || strings.Contains(rhs, "' +") || strings.Contains(rhs, "+ '") {
			t.Errorf("portal.js sets innerHTML from %q, not a constant string", rhs)
		}
	}
}

// userMenu is the side menu's first list, every signed-in user's pages, in
// the order it is drawn, with the page data's Active of each.
var userMenu = []struct{ name, href, active string }{
	// F9 Q3 answer B: the labels changed, the routes did not.
	{"Free GPUs", "/inventory", "inventory"},
	{"My reservations", "/namespaces", "namespaces"},
	{"Reserve a GPU", "/assign", "assign"},
	{"Billing", "/billing", "billing"},
	{"Help", "/help", "help"},
}

// adminMenu is the side menu's Administration group in the order it is drawn.
var adminMenu = []struct{ name, href string }{
	{"Home", "/admin/home"},
	{"Reservations", "/admin"},
	{"Teams and namespaces", "/admin/teams-namespaces"},
	{"Pools and cards", "/admin/pools"},
	{"Observe", "/admin/observe"},
	{"Usage and billing", "/admin/usage"},
	{"Settings", "/admin/settings"},
}

var (
	mainMenu   = regexp.MustCompile(`(?s)<nav class="pf-v6-c-nav" aria-label="Main">\s*<ul class="pf-v6-c-nav__list" role="list">(.*?)</ul>`)
	adminGroup = regexp.MustCompile(`(?s)<section class="pf-v6-c-nav__section" aria-labelledby="nav-admin">\s*` +
		`<h2 class="pf-v6-c-nav__section-title" id="nav-admin">Administration</h2>\s*<ul class="pf-v6-c-nav__list" role="list">(.*?)</ul>\s*</section>`)
	// menuItem: 1 the href, 2 aria-current, 3 pf-m-current, 4 the words, 5 what follows them (the badge).
	menuItem = regexp.MustCompile(`<li class="pf-v6-c-nav__item"><a href="([^"]+)"( aria-current="page")? class="pf-v6-c-nav__link( pf-m-current)?">` +
		`<span class="nav-icon nav-icon-[a-z]+" aria-hidden="true"></span><span class="nav-label">([A-Za-z ()]+?)</span>((?: <span .*?)?)</a></li>`)
)

// menuItems returns the entries of list, the inside of one menu list, failing
// when an <li> is not an entry.
func menuItems(t *testing.T, list string) [][]string {
	t.Helper()
	items := menuItem.FindAllStringSubmatch(list, -1)
	if strings.Count(list, "<li") != len(items) {
		t.Fatalf("%d entries of %d items:\n%s", len(items), strings.Count(list, "<li"), list)
	}
	return items
}

// Every signed-in page has the side menu (decision 34): the five user pages
// in order, the page's own entry current (aria-current and pf-m-current) and
// nothing else current; the Administration group only for an administrator.
func TestSideMenu(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for _, user := range []string{"alice", "root"} {
		for _, page := range userMenu {
			t.Run(user+page.href, func(t *testing.T) {
				body := s.do(http.MethodGet, page.href, user).Body.String()
				nav := mainMenu.FindStringSubmatch(body)
				if nav == nil {
					t.Fatalf("no main menu:\n%s", body)
				}
				items := menuItems(t, nav[1])
				if len(items) != len(userMenu) {
					t.Fatalf("%d entries, want %d", len(items), len(userMenu))
				}
				for j, it := range items {
					isCurrent := userMenu[j].active == page.active
					if it[4] != userMenu[j].name || it[1] != userMenu[j].href || (it[2] != "") != isCurrent || (it[3] != "") != isCurrent {
						t.Errorf("entry %d is %q, want %s to %s, current %v", j, it[0], userMenu[j].name, userMenu[j].href, isCurrent)
					}
				}
				if n := strings.Count(body, `aria-current="page"`); n != 1 {
					t.Errorf("%d entries are current, want 1", n)
				}
				group := adminGroup.FindStringSubmatch(body)
				if user == "alice" {
					if group != nil || strings.Contains(body, "Administration") {
						t.Error("a normal user has the Administration group")
					}
					return
				}
				if group == nil || len(menuItems(t, group[1])) != len(adminMenu) {
					t.Errorf("an administrator lacks the Administration group of %d entries", len(adminMenu))
				}
			})
		}
	}
}

// The Administration group of the side menu replaces the Admin tabs (decision
// 34): every entry in order, the page's own entry current (pf-m-current and
// aria-current), and the count of waiting Lifetime requests as a badge on
// Approvals on every page (decision 41).
func TestAdminMenuGroup(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	setLifetimeLimit(s, "40Gi")
	waitingLifetimeRequest(s, "team-b", "wanted")
	pages := []struct {
		path    string
		current int // index in adminMenu
	}{
		{"/admin/home", 0},
		{"/admin", 1},
		{"/admin/teams-namespaces", 2},
		{"/admin/teams/team-a", 2},
		{"/admin/pools", 3},
		{"/admin/observe", 4},
		{"/admin/observe/problems", 4},
		{"/admin/usage", 5},
		{"/admin/settings", 6},
		{"/admin/approvals", 0}, // reached from Home and the bell: Home stays current
	}
	for _, page := range pages {
		t.Run(page.path, func(t *testing.T) {
			rec := s.do(http.MethodGet, page.path, "root")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s: %d", page.path, rec.Code)
			}
			body := rec.Body.String()
			group := adminGroup.FindStringSubmatch(body)
			if group == nil {
				t.Fatal("no Administration group in the side menu")
			}
			items := menuItems(t, group[1])
			if len(items) != len(adminMenu) {
				t.Fatalf("%d entries, want %d:\n%s", len(items), len(adminMenu), group[1])
			}
			for j, it := range items {
				isCurrent := j == page.current
				if it[4] != adminMenu[j].name || it[1] != adminMenu[j].href || (it[2] != "") != isCurrent || (it[3] != "") != isCurrent {
					t.Errorf("entry %d is %q, want %s to %s, current %v", j, it[0], adminMenu[j].name, adminMenu[j].href, isCurrent)
				}
			}
			// The count is on the bell of every page and on Home, not on a menu entry.
			if strings.Contains(group[1], "pf-v6-c-badge") {
				t.Error("a menu entry carries a count badge; the bell carries it")
			}
			// The row of links between the Observe pages marks its own.
			before, after, _ := strings.Cut(body, `<nav class="observe-tabs"`)
			_, after, _ = strings.Cut(after, "</nav>")
			if n := strings.Count(before+after, `aria-current="page"`); n != 1 {
				t.Errorf("%d entries are current, want 1", n)
			}
			if strings.Contains(body, "pf-v6-c-tabs") {
				t.Error("the page still has the Admin tabs")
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

// A form sent once the proxy session has ended reaches the proxy, not the
// portal: the proxy answers with a redirect to the OpenShift login, another
// origin, and the browser drops the submission under form-action 'self'
// without a word (v0.2.0 exploratory test, M3). The script hears the
// violation and says that the session ended and how to sign in again: a
// fixed link to the portal's home page, a GET, so the login never leads back
// to a form's POST. It does not promise that nothing was done: a session that
// ends between a write and the page after it (its 303) blocks that page the
// same way, so the user is told to check before doing it again. A report-only
// violation blocked nothing and is ignored; a second blocked form brings the
// message back into view with the focus on its link. The message needs no
// file the page has not loaded yet: without a session every request is sent
// to the login, so its icon is inline SVG (the PatternFly alert of the result
// messages), not the status icon font of .alert, which such a page would
// fetch only then, in vain (lab run of 14 Dec 2026: a box instead of the
// icon, and a blocked font in the console).
func TestPortalScriptSaysAnEndedSessionStoppedAForm(t *testing.T) {
	t.Parallel()
	src, err := fs.ReadFile(ui.Static(), "portal.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(src)
	for _, want := range []string{
		"document.addEventListener('securitypolicyviolation'",
		"e.effectiveDirective !== 'form-action' || e.disposition === 'report'",
		"'Your session has ended. '",
		"link.textContent = 'Sign in again'",
		"', then check whether your action was done before you repeat it.'",
		"link.href = '/'",
		"setAttribute('role', 'alert')",
		"if (box) {",
		"box.querySelector('a').focus({ preventScroll: true })",
		"box.className = 'pf-v6-c-alert pf-m-inline pf-m-danger'",
		"'<div class=\"pf-v6-c-alert__icon\"><svg ",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("portal.js lacks %q", want)
		}
	}
	start := strings.Index(js, "function sessionEnded(")
	end := strings.Index(js[max(start, 0):], "\n  }\n")
	if start < 0 || end < 0 {
		t.Fatal("portal.js has no sessionEnded function")
	}
	if body := js[start : start+end]; strings.Contains(body, "'alert alert-danger'") {
		t.Error("the ended-session message uses .alert, whose icon is a font the page cannot load without a session")
	}
}

// Under 1,200px the side menu opens without script (#sidebar:target); the
// script makes the Menu link a toggle that says its state and closes the menu
// on Escape, on a click outside and on Close the menu.
func TestPortalScriptWiresTheMenu(t *testing.T) {
	t.Parallel()
	src, err := fs.ReadFile(ui.Static(), "portal.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"document.getElementById('sidebar')",
		"querySelector('.nav-toggle')",
		"querySelector('.nav-close')",
		"classList.toggle('pf-m-expanded', open)",
		"setAttribute('aria-expanded'",
		"e.key === 'Escape'",
		"toggle.focus()",
		"document.addEventListener('DOMContentLoaded', menu)",
		// A page opened at #sidebar (a tap before the script ran, a reload,
		// a bookmark) starts open and says so, and closing clears the target.
		"set(location.hash === '#sidebar')",
		// From 1,200px the toggle folds the menu to the rail and its state
		// is the full menu's; the mode is read on each use and followed.
		"wide.matches ? !root.classList.contains('menu-collapsed') : sidebar.classList.contains('pf-m-expanded')",
		"wide.addEventListener('change'",
		"history.replaceState(null, '', location.pathname + location.search)",
	} {
		if !strings.Contains(string(src), want) {
			t.Errorf("portal.js lacks %q", want)
		}
	}
	css, err := fs.ReadFile(ui.Static(), "portal.css")
	if err != nil {
		t.Fatal(err)
	}
	// Without script the target opens the menu; with it (js-menu) only the
	// class does, so Escape and Close also close a menu opened at #sidebar.
	if !strings.Contains(string(css), ":root:not(.js-menu) .shell .sidebar:target, .shell .sidebar.pf-m-expanded {") ||
		!strings.Contains(string(src), "document.documentElement.classList.add('js-menu')") {
		t.Error("the side menu does not open as the target without script and by pf-m-expanded with it")
	}
}

// PatternFly gives .pf-v6-c-page one viewport's height and caps it there
// (height: 100dvh; max-height: 100%): the shell resets both, or the grid
// stays one screen tall, the main area overflows it, and the sticky masthead
// and side menu have no room to stick, so they scroll away with a page taller
// than the screen (decision 41, measured in Edge).
func TestStylesheetLetsTheShellGrowWithThePage(t *testing.T) {
	t.Parallel()
	css, err := fs.ReadFile(ui.Static(), "portal.css")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`\.pf-v6-c-page\.shell \{[^}]*\bheight: auto;`).Match(css) {
		t.Error("portal.css does not reset the height of .pf-v6-c-page.shell")
	}
	if !regexp.MustCompile(`\.pf-v6-c-page\.shell \{[^}]*\bmax-height: none;`).Match(css) {
		t.Error("portal.css does not reset the max-height of .pf-v6-c-page.shell")
	}
	if !regexp.MustCompile(`\.shell \.sidebar \{[^}]*position: sticky; inset-block-start: var\(--gp-masthead-h\);`).Match(css) {
		t.Error("portal.css does not make .shell .sidebar sticky under the masthead")
	}
	// Decision 42: a page landing on a reservation or a namespace card keeps
	// its title row under the sticky masthead, not behind it.
	// Round 8: every anchor target (a prefilled field, a pool's form) too.
	if !strings.Contains(string(css), ".assignment, .shell [id] { scroll-margin-top: calc(var(--gp-masthead-h) + var(--gp-s3)); }") {
		t.Error("portal.css gives the anchored cards and reservations no scroll margin for the masthead")
	}
}

// Decision 41: an administrator sees the Lifetime requests waiting from every
// page: the badge of the Approvals entry and a bell in the top bar that leads
// to Approvals, both absent at zero and never rendered for a normal user (F6).
// The count is read once per approvalsWaitingTTL, whichever page asks first.
func TestApprovalsBellOnEveryAdministratorPage(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	setLifetimeLimit(s, "40Gi")
	waitingLifetimeRequest(s, "team-b", "wanted")
	const bell = `<a class="bell" id="approvals-bell" href="/admin/approvals"><span class="nav-icon nav-icon-bell" aria-hidden="true"></span>` +
		`<span class="pf-v6-c-badge pf-m-unread">1</span><span class="pf-v6-screen-reader"> Lifetime request waiting</span></a>`
	userPages := []string{"/inventory", "/namespaces", "/help"}
	for _, path := range append(userPages, "/admin/usage", "/admin/teams-namespaces", "/admin/pools", "/admin/home", "/admin", "/admin/settings", "/admin/approvals") {
		body := s.do(http.MethodGet, path, "root").Body.String()
		if !strings.Contains(body, bell) {
			t.Errorf("the administrator's %s lacks the bell:\n%s", path, body[:min(len(body), 6000)])
		}
		// The Overview says it in a line too (decision 42).
		if line := `<a href="/admin/approvals">1 Lifetime request waiting</a>`; (path == "/admin/usage") != strings.Contains(body, line) {
			t.Errorf("%s: the Overview's line %q is %v", path, line, strings.Contains(body, line))
		}
	}
	for _, path := range userPages {
		body := s.do(http.MethodGet, path, "alice").Body.String()
		for _, not := range []string{"approvals-bell", "pf-m-unread", "Lifetime request waiting", "/admin/approvals"} {
			if strings.Contains(body, not) {
				t.Errorf("a normal user's %s has %q", path, not)
			}
		}
	}
	// Two requests: the plural.
	waitingLifetimeRequest(s, "team-a", "second")
	s.clk.Advance(approvalsWaitingTTL)
	if body := s.do(http.MethodGet, "/help", "root").Body.String(); !strings.Contains(body, `>2</span><span class="pf-v6-screen-reader"> Lifetime requests waiting</span></a>`) {
		t.Errorf("two requests are not counted in the plural:\n%s", body[:min(len(body), 6000)])
	}
	// At zero, neither.
	z := newWriteServer(t)
	for _, path := range []string{"/inventory", "/admin/teams-namespaces"} {
		body := z.do(http.MethodGet, path, "root").Body.String()
		if strings.Contains(body, "approvals-bell") || strings.Contains(body, "pf-m-unread") {
			t.Errorf("%s shows a count at zero", path)
		}
	}
	// One list of the reservations per window, whatever the number of pages.
	c := newWriteServer(t)
	waitingLifetimeRequest(c, "team-b", "wanted")
	lists := func() int {
		c.kube.mu.Lock()
		defer c.kube.mu.Unlock()
		return c.kube.listKinds["*v1alpha1.GPUReservationList/"]
	}
	n0 := lists()
	c.do(http.MethodGet, "/help", "root")
	c.do(http.MethodGet, "/inventory", "root")
	if n := lists() - n0; n != 1 {
		t.Errorf("two pages within the window listed the reservations %d times, want 1", n)
	}
	c.clk.Advance(approvalsWaitingTTL)
	c.do(http.MethodGet, "/help", "root")
	if n := lists() - n0; n != 2 {
		t.Errorf("after the window the reservations were listed %d times in all, want 2", n)
	}
}

// An administrator whose Reserve a GPU submission is refused keeps the
// Administration group and the Admin label: the shell does not shift.
func TestRefusedAssignKeepsTheAdministratorShell(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.sar.mu.Lock()
	s.sar.rules = append(s.sar.rules, rule{"root", "create", "", "pods", "", "team-b"}, rule{"root", "create", auth.APIGroup, "gpureservations", "", "team-b"})
	s.sar.mu.Unlock()
	body := s.postForm(t, routeAssign, "root", assignForm("team-b", "pool-a", "20480Mi", "2h", "x y"), true).Body.String()
	if !strings.Contains(body, "Use lowercase letters, digits or hyphens.") {
		t.Fatalf("not the refused form:\n%s", mainContent(body))
	}
	if adminGroup.FindStringSubmatch(body) == nil || !strings.Contains(body, `<span class="label">Admin</span>`) {
		t.Error("the refused form drops the Administration group or the Admin label")
	}
}

// emptyState refuses a heading level the partial does not draw.
func TestEmptyStateHeadingLevel(t *testing.T) {
	t.Parallel()
	for _, level := range []int{2, 3, 4} {
		if _, err := newEmptyState(level, "t", "b"); err != nil {
			t.Errorf("level %d: %v", level, err)
		}
	}
	for _, level := range []int{0, 1, 5} {
		if _, err := newEmptyState(level, "t", "b"); err == nil {
			t.Errorf("level %d accepted", level)
		}
	}
}

// partial renders the base layout's partial name with data.
func partial(t *testing.T, name string, data any) string {
	t.Helper()
	pages, err := parsePages(ui.Templates())
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := pages["inventory"].ExecuteTemplate(&b, name, data); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// The tiles partial draws a row of equal tiles, the label first, then the
// figure, the line under it and, for a share, a meter.
func TestTilesPartial(t *testing.T) {
	t.Parallel()
	got := partial(t, "tiles", []tile{
		{Label: "Cards", Figure: "6", Note: "in 3 pools"},
		{Label: "Memory in use", Figure: "38%", Note: "180Gi of 480Gi", Meter: true, Percent: 38},
	})
	want := `<dl class="tiles">` +
		`<div class="tile"><dt>Cards</dt><dd class="tile-figure">6</dd><dd class="tile-note">in 3 pools</dd></div>` +
		`<div class="tile"><dt>Memory in use</dt><dd class="tile-figure">38%</dd><dd class="tile-note">180Gi of 480Gi</dd>` +
		`<dd class="tile-meter"><progress class="bar" max="100" value="38">38%</progress></dd></div>` +
		`</dl>`
	if got != want {
		t.Errorf("tiles:\n got %s\nwant %s", got, want)
	}
}

// The emptystate partial is PatternFly's empty state: the drawing, the title
// at the heading level asked, one sentence and at most one primary action.
func TestEmptyStatePartial(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		state emptyState
		want  []string
		not   []string
	}{
		{
			name:  "on its own, with an action",
			state: emptyState{Heading: 2, Title: "No GPU pool yet", Body: "An administrator adds the pools.", Href: "/help", Action: "Read the help"},
			want: []string{`<section class="pf-v6-c-empty-state">`, `<div class="pf-v6-c-empty-state__icon"><svg viewBox="0 0 64 40"`,
				`<h2 class="pf-v6-c-empty-state__title-text">No GPU pool yet</h2>`,
				`<div class="pf-v6-c-empty-state__body"><p>An administrator adds the pools.</p></div>`,
				`<div class="pf-v6-c-empty-state__actions"><a class="btn btn-primary" href="/help">Read the help</a></div>`},
		},
		{
			name:  "in a card, no action",
			state: emptyState{Heading: 4, Title: "No reservation in this namespace.", Body: "A slice <b>you</b> reserve shows here."},
			want:  []string{`<h4 class="pf-v6-c-empty-state__title-text">No reservation in this namespace.</h4>`, "A slice &lt;b&gt;you&lt;/b&gt; reserve"},
			not:   []string{"pf-v6-c-empty-state__footer", "<h2"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := partial(t, "emptystate", tt.state)
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("lacks %q:\n%s", w, got)
				}
			}
			for _, n := range tt.not {
				if strings.Contains(got, n) {
					t.Errorf("holds %q:\n%s", n, got)
				}
			}
		})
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

var (
	codeOrTag = regexp.MustCompile(`(?s)<code>.*?</code>|<pre\b.*?</pre>|<[^>]*>`)
	apiSize   = regexp.MustCompile(`[0-9](?:Ki|Mi|Gi|Ti)\b`)
)

// Every size a person reads is in GB (decision 37): no quantity such as
// "20Gi" in the text of a page, outside code; option values and the API keep
// the quantities.
func TestPagesWriteSizesInGB(t *testing.T) {
	t.Parallel()
	for name, body := range renderedPages(t, newAdminServer(t)) {
		text := codeOrTag.ReplaceAllString(mainContent(body), " ")
		if m := apiSize.FindAllStringIndex(text, -1); m != nil {
			at := m[0][0]
			t.Errorf("%s: a quantity in the page text: %q", name, text[max(0, at-40):min(len(text), at+20)])
		}
	}
}

var (
	cssComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	// cssColour is a colour written as a value: a hex code, a colour
	// function or a named colour other than transparent and currentColor.
	cssColour = regexp.MustCompile(`(?i)#[0-9a-f]{3,8}\b|\b(?:rgba?|hsla?|hwb|lab|lch|oklab|oklch|color)\(|:\s*(?:white|black|red|green|blue|gray|grey)\b`)
)

// The stylesheet keeps the Floor of the design (decision 37, hallmark): every
// colour and font through a token declared once, in the block at its top (the
// light values, then the dark ones); never transition: all; a visible focus;
// no transition when the reader asks for reduced motion.
func TestStylesheetFloor(t *testing.T) {
	t.Parallel()
	b, err := fs.ReadFile(ui.Static(), "portal.css")
	if err != nil {
		t.Fatal(err)
	}
	css := cssComment.ReplaceAllString(string(b), "")
	const darkTokens = ":root.pf-v6-theme-dark {"
	_, after, ok := strings.Cut(css, darkTokens)
	if !ok || strings.Count(css, ":root {") != 1 {
		t.Fatal("portal.css has no single token block (:root, then :root.pf-v6-theme-dark)")
	}
	_, rules, _ := strings.Cut(after, "}")
	if m := cssColour.FindString(rules); m != "" {
		t.Errorf("a colour past the token block: %q", m)
	}
	for _, m := range regexp.MustCompile(`font-family:\s*([^;}]+)`).FindAllStringSubmatch(rules, -1) {
		if !strings.HasPrefix(strings.TrimSpace(m[1]), "var(--gp-font-") {
			t.Errorf("a font past the token block: %q", m[0])
		}
	}
	if strings.Contains(css, "transition: all") {
		t.Error("portal.css has transition: all")
	}
	if !strings.Contains(css, ":focus-visible {") {
		t.Error("portal.css has no :focus-visible rule")
	}
	if !strings.Contains(css, "@media (prefers-reduced-motion: reduce) {") {
		t.Error("portal.css has no reduced-motion block")
	}
}

// Decision 42: a row menu (details.kebab) closes when another one opens, on
// Escape and on a click elsewhere, so an open menu never blocks the kebab
// of the row below.
func TestPortalScriptClosesTheRowMenus(t *testing.T) {
	t.Parallel()
	src, err := fs.ReadFile(ui.Static(), "portal.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"querySelectorAll('details.kebab')", "addEventListener('toggle'", "e.key !== 'Escape'", "d.open = false"} {
		if !strings.Contains(string(src), want) {
			t.Errorf("portal.js lacks %q", want)
		}
	}
	// The next row's toggle paints above an open menu, under the masthead.
	css, err := fs.ReadFile(ui.Static(), "portal.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{".kebab > summary { position: relative; }", ".kebab-menu { position: absolute; z-index: var(--pf-t--global--z-index--md);"} {
		if !strings.Contains(string(css), want) {
			t.Errorf("portal.css lacks %q", want)
		}
	}
}

// Round 5 of decision 42: a chip in a facts list wraps instead of running
// over the next column; the lifetime and team inputs are wide enough for
// their placeholders.
func TestStylesheetWrapsFactChipsAndWidensInputs(t *testing.T) {
	t.Parallel()
	css, err := fs.ReadFile(ui.Static(), "portal.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{".facts .label { white-space: normal; max-width: 100%; }", `input[type="text"][inputmode], .table input[type="text"] { min-width: 11rem; }`,
		// The Usage figure sits under its chip at every width (round 6), so it never runs into the Ends column.
		".admin-table .usage-cell > .nowrap { display: block; margin-block-start: var(--gp-s1); }\n.admin-table .usage-cell { white-space: nowrap; }"} {
		if !strings.Contains(string(css), want) {
			t.Errorf("portal.css lacks %q", want)
		}
	}
}

// Round 7 of decision 42: the toasts sit at the bottom right, so the one
// of a switch never covers the Switch button at the #mig landing.
func TestStylesheetPutsToastsAtTheBottom(t *testing.T) {
	t.Parallel()
	css, err := fs.ReadFile(ui.Static(), "portal.css")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(css), ".pf-v6-c-alert-group.pf-m-toast { inset-block-start: auto; inset-block-end: var(--gp-s4); }") {
		t.Error("portal.css does not put the toasts at the bottom")
	}
}

// Decision 45: on the pages that show figures the script polls the version
// endpoint every 10 s and reloads the page, keeping the scroll position and
// the open panels, when the version changes; never while a form field has the
// focus or a form has unsaved input (then the "New figures" bar), never on a
// hidden tab, never after a refusal or 30 minutes without interaction, never
// while the reader has paused it (decision 72). The bell's count is written
// in place from the same answer.
func TestPortalScriptPollsTheVersion(t *testing.T) {
	t.Parallel()
	src, err := fs.ReadFile(ui.Static(), "portal.js")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "http-equiv") {
		t.Error("portal.js still defers to a meta refresh")
	}
	for _, bad := range []string{"eval(", "new Function", "document.write"} {
		if strings.Contains(string(src), bad) {
			t.Errorf("portal.js uses %q, which the CSP (script-src 'self') is built to do without", bad)
		}
	}
	for _, want := range []string{
		// The baseline is the page's own version, rendered on the body.
		"var version = document.body.dataset.live",
		// Decision 72: the user's Pause button and the announcement in the
		// polite region after an update; no meta refresh to defer to.
		"document.querySelector('[data-live-pause]')",
		"paused = !paused",
		"document.getElementById('live-status')",
		"if (paused) return;",
		"POLL_MS = 10000",
		"IDLE_MS = 30 * 60 * 1000",
		"fetch('/api/v1/version'",
		"if (!res.ok) { stop(); return null; }",
		"document.visibilityState !== 'visible'",
		"document.activeElement",
		"a.matches('input, textarea, select')",
		"el.value !== el.defaultValue",
		"el.checked !== el.defaultChecked",
		"'New figures: '",
		"link.textContent = 'reload'",
		"sessionStorage.setItem(SCROLL, String(window.scrollY))",
		"location.reload()",
		"document.getElementById('approvals-bell')",
		"' Lifetime request' + (n === 1 ? '' : 's') + ' waiting'",
		"document.addEventListener('DOMContentLoaded', live)",
		// When the poll stops (idle, a refused request) the note must not keep
		// promising updates: it says so, hides Pause and announces it.
		"text.textContent = 'Automatic updates stopped. Use Refresh.'",
		"if (pause) pause.hidden = true;",
		"announce('Automatic updates stopped. Use Refresh.')",
	} {
		if !strings.Contains(string(src), want) {
			t.Errorf("portal.js lacks %q", want)
		}
	}
	css, err := fs.ReadFile(ui.Static(), "portal.css")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(css), ".live-bar {") || !strings.Contains(string(css), ".live-bar a {") {
		t.Error("portal.css does not draw the New figures bar and its link")
	}
}

// The six pages of figures carry the marker the script polls on; the forms,
// the confirmations and the other pages do not, so nothing reloads under a
// reader's hands there.
func TestLivePagesCarryTheMarker(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	ga := waitingLifetimeRequest(s, "team-b", "wanted")
	live := map[string]bool{
		"/inventory": true, "/namespaces": true, "/admin/usage": true, "/admin": true, "/admin/pools": true, "/admin/approvals": true,
		"/assign": false, "/help": false, "/billing": false, "/admin/teams-namespaces": false, "/admin/settings": false,
		"/admin/assignments/team-b/wanted/lifetime?uid=" + string(ga.UID): false,
	}
	for path, want := range live {
		rec := s.do(http.MethodGet, path, "root")
		if rec.Code != http.StatusOK {
			t.Errorf("%s: %d", path, rec.Code)
			continue
		}
		if got := regexp.MustCompile(`<body data-live="[0-9a-f.]+">`).MatchString(rec.Body.String()); got != want {
			t.Errorf("%s: data-live %v, want %v", path, got, want)
		}
	}
	// A refused page never polls.
	if body := s.do(http.MethodGet, "/admin/assignments/team-b/nope/delete", "root").Body.String(); strings.Contains(body, "data-live") {
		t.Error("a refusal page carries data-live")
	}
}

// Decision 72 (WCAG 2.2.1, axe critical rule meta-refresh): no template sets a
// timed http-equiv refresh. The Signed out page is the one exception: a 1 s
// hand-over to the login proxy that follows the reader's own sign-out, with a
// Continue link and no other way to reach the proxy's sign-out without script.
func TestNoTemplateRefreshesItself(t *testing.T) {
	t.Parallel()
	const exception = "signout.html"
	seen := 0
	err := fs.WalkDir(ui.Templates(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		src, err := fs.ReadFile(ui.Templates(), path)
		if err != nil {
			return err
		}
		if refresh := regexp.MustCompile(`(?i)http-equiv\s*=\s*["']?refresh`); refresh.Match(src) {
			if path != exception {
				t.Errorf("%s sets a meta refresh (WCAG 2.2.1)", path)
			}
			seen++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen != 1 {
		t.Errorf("%d templates set a meta refresh, want only %s", seen, exception)
	}
}

// TestPortalScriptLabelsTheZone (F4): a time written in the reader's zone
// carries the zone's abbreviation, so two readers in two zones, or the card
// and an admin page, never read two unlabelled clocks.
func TestPortalScriptLabelsTheZone(t *testing.T) {
	t.Parallel()
	src, err := fs.ReadFile(ui.Static(), "portal.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "timeZoneName") {
		t.Error("portal.js writes local times without the zone abbreviation")
	}
}
