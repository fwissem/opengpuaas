package portal

import (
	"encoding/json"
	"errors"
	"io/fs"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/portal/ui"
)

// TestUserPageTitles (F9 Q3 answer B): the two renamed pages carry their
// menu label as title and heading for every role, at the routes they had.
func TestUserPageTitles(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for _, user := range []string{"alice", "root"} {
		for _, page := range []struct{ path, name string }{
			{"/inventory", "Free GPUs"},
			{"/namespaces", "My reservations"},
		} {
			body := s.do("GET", page.path, user).Body.String()
			for _, want := range []string{"<title>" + page.name + " - OpenGPUaaS</title>", "<h1>" + page.name + "</h1>"} {
				if !strings.Contains(body, want) {
					t.Errorf("%s's %s lacks %q", user, page.path, want)
				}
			}
			for _, old := range []string{"<h1>Inventory</h1>", "<h1>My namespaces</h1>", "My namespaces", ">Inventory<"} {
				if strings.Contains(body, old) {
					t.Errorf("%s's %s still has %q", user, page.path, old)
				}
			}
		}
	}
}

func TestInventoryPage(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	// Holders of a team that is not alice's, idle: the admin pages colour
	// and name them, alice's Inventory does not (decision 37, F6).
	r := s.srv.inventory.reader.(*invReader)
	for i := range r.assignments {
		r.assignments[i].Status.Team = "team-a"
		r.assignments[i].Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionIdle, Status: metav1.ConditionTrue, Reason: "NoActivity"}}
	}
	rec := s.do("GET", "/inventory", "alice")
	if rec.Code != 200 {
		t.Fatalf("code = %d, body %q, log %s", rec.Code, rec.Body.String(), s.logs.String())
	}
	checkSecurityHeaders(t, rec.Header())
	body := rec.Body.String()
	for _, want := range []string{
		"<title>Free GPUs - OpenGPUaaS</title>",
		`href="/static/portal.css"`,
		"<h2>SIM-A 80" + nb + "GB</h2>",
		// No DeviceClass, MIG mode or raw name for a user (F15 c, F9 wording):
		// readable_names_test.go.
		"2 cards, open at every access level",
		"What is free in each pool.",
		`<span class="label">Up to 5 seconds old</span>`,
		"Whole card only",
		// Split said by the pool's chip and the free block, not per card.
		"2 cards with free memory in pieces",
		// One line of figures per card (decision 37).
		"<strong>Card 1</strong>: 20 of 80" + nb + "GB in use, 60" + nb + "GB free",
		"<strong>Card 2</strong>: 40 of 80" + nb + "GB in use, 40" + nb + "GB free",
		// The slice bar of card GPU-1, half in use: its two allocated 20 GB
		// slices, another team's, and its free memory, sizes and states in
		// words, widths in eighths.
		`<ul class="slicebar" aria-label="Card 2, 80` + nb + `GB: 20` + nb + `GB, in use; 20` + nb + `GB, in use; 40` + nb + `GB free, largest slice 20` + nb + `GB, split">` +
			`<li class="seg seg-used seg-2 seg-other" title="20` + nb + `GB, in use"><strong>20` + nb + `GB</strong>, in use</li>` +
			`<li class="seg seg-used seg-2 seg-other" title="20` + nb + `GB, in use"><strong>20` + nb + `GB</strong>, in use</li>` +
			`<li class="seg seg-free seg-4" title="40` + nb + `GB free, largest slice 20` + nb + `GB, split"><strong>40` + nb + `GB</strong> free, largest slice 20` + nb + `GB, split</li></ul>`,
		`<ul class="slicebar" aria-label="Card 1, 80` + nb + `GB: 20` + nb + `GB, in use; 60` + nb + `GB free, largest slice 20` + nb + `GB, split">`,
		">alice</span>",
		"My reservations",
		"Reserve a GPU",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// The Inventory never names a holder of another team (finding F6).
	for _, holder := range []string{"team-a", "held by", ", idle"} {
		if strings.Contains(body, holder) {
			t.Errorf("the Inventory names a holder: %q", holder)
		}
	}
	if m := regexp.MustCompile(`<li class="seg [^"]*(team-|seg-idle)[^"]*"`).FindString(body); m != "" {
		t.Errorf("the Inventory colours a slice by its holder: %s", m)
	}
	// A user without the admin marker gets no Admin badge.
	if strings.Contains(body, "pf-m-blue") {
		t.Error("an ordinary user sees the Admin badge")
	}
	// No inline script or style, no external origin.
	for _, bad := range []string{"<script", "<style", " style=", " onclick=", "http://", "https://", "javascript:"} {
		if strings.Contains(noPortalScript(body), bad) {
			t.Errorf("page contains %q", bad)
		}
	}
}

// TestInventoryPageTiles (decisions 34 and 37): above the pool cards, four
// tiles count what the page shows: the fixture's 3 cards in 2 pools, its
// free 20 GB slices, 80 GB of its 240 GB in use, and the reader's team
// quota (alice: her two teams team-b and team-c, each with its limit per pool), the largest free
// slice for a reader without a team.
func TestInventoryPageTiles(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/inventory", "alice").Body.String()
	wantInOrder(t, "the Inventory page", body,
		`<dl class="tiles">`,
		`<div class="tile"><dt>Cards</dt><dd class="tile-figure">3</dd><dd class="tile-note">in 2 pools</dd></div>`,
		`<div class="tile"><dt>Free slices</dt><dd class="tile-figure">6</dd><dd class="tile-note">20`+nb+`GB ×6</dd></div>`,
		`<div class="tile"><dt>In use</dt><dd class="tile-figure">33%</dd><dd class="tile-note">80`+nb+`GB of 240`+nb+`GB</dd>`+
			`<dd class="tile-meter"><progress class="bar" max="100" value="33">33%</progress></dd></div>`,
		`<div class="tile"><dt>My team&#39;s limit</dt><dd class="tile-figure">2 teams</dd><dd class="tile-note"><ul class="tile-lines">`+
			`<li><a href="/namespaces#team-team-b">team-b</a>: `,
		`<li><a href="/namespaces#team-team-c">team-c</a>: `,
		`</dl>`,
		`<h2>SIM-A 80`+nb+`GB</h2>`)
	root := s.do("GET", "/inventory", "root").Body.String()
	if !strings.Contains(root, `<div class="tile"><dt>Largest free slice</dt><dd class="tile-figure">20`+nb+`GB</dd><dd class="tile-note">SIM-A 80`+nb+`GB, card 1</dd></div>`) {
		t.Error("an administrator without a team has no Largest free slice tile")
	}
	if api := s.do("GET", "/api/v1/inventory", "alice").Body.String(); strings.Contains(api, "Free slices") || strings.Contains(api, `"tiles"`) {
		t.Errorf("the tiles leaked into the API: %s", api)
	}
}

// TestInventoryPoolCard (decision 37): the pool cards side by side in a
// grid; a pool card's title line (name, meta, free chip), one line of its
// sizes, then per card one line of figures over its slice bar, and the
// versions and raw names in a disclosure. No slice-size or card table.
func TestInventoryPoolCard(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	taintDevices(s.invr, driverB, "memoryErrors", "card-0-part-0")
	body := s.do("GET", "/inventory", "alice").Body.String()
	wantInOrder(t, "the Inventory page", body,
		`<div class="pool-grid">`, `<section class="card">`,
		`<h2>SIM-A 80`+nb+`GB</h2>`, `<span class="muted">2 cards, open at every access level</span>`, `<span class="label label-green pool-free">3 slices free</span>`,
		// One chip per size (F14); an 80 GB device of an 80 GB card (round 5).
		`<p class="pool-sizes"><span class="label">20`+nb+`GB slice: 3 of 8 free</span> <span class="label">Whole card 80`+nb+`GB: 0 of 2 free</span></p>`,
		`<ol class="pool-cards">`, `<li class="pool-card"><p class="pool-card-name"><span><strong>Card 1</strong>: `, `<ul class="slicebar"`,
		`<li class="pool-card"><p class="pool-card-name"><span><strong>Card 2</strong>: `, `<ul class="slicebar"`, `</ol>`,
		`<details class="pool-figures">`, `<summary>Driver and CUDA versions</summary>`, `<p class="muted">Driver and CUDA versions not published</p>`,
		`<h2>&lt;script&gt;alert(1)&lt;/script&gt; 80`+nb+`GB</h2>`,
		`<li class="pool-card card-unhealthy"><p class="pool-card-name"><span><strong>Card 1</strong>: not available`,
		`<span class="label label-red">Unhealthy</span>`, `<li class="seg seg-unhealthy`)
	for _, gone := range []string{"<h3>Slice sizes</h3>", "<h3>Cards</h3>", "Devices busy", "Largest free"} {
		if strings.Contains(mainContent(body), gone) {
			t.Errorf("the Inventory still has %q", gone)
		}
	}
}

// TestInventoryPageNoPool (decision 34): without a pool the page shows an
// empty state, its action the help for a user and the Pools page for an
// administrator, and no tiles.
func TestInventoryPageNoPool(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.srv.inventory.pools = nil
	for user, action := range map[string]string{
		"alice": `<a class="btn btn-primary" href="/help">Read the help</a>`,
		"root":  `<a class="btn btn-primary" href="/admin/pools">Set up pools</a>`,
	} {
		body := s.do("GET", "/inventory", user).Body.String()
		wantInOrder(t, user+"'s Inventory", body,
			`<section class="pf-v6-c-empty-state">`, `<h2 class="pf-v6-c-empty-state__title-text">No GPU pool yet</h2>`,
			`<p>Nothing to reserve until an administrator adds a pool.</p>`, action)
		if strings.Contains(body, `<dl class="tiles">`) || strings.Contains(body, "No pool is configured.") {
			t.Errorf("%s's Inventory without a pool shows tiles or the old line", user)
		}
	}
}

// TestInventoryPageUnhealthyCard: a card the driver reports unhealthy shows
// it in its notes and on every segment of its slice bar, the reason in the
// words and in the summary for screen readers; it is not "Idle" and has no
// largest free size. The JSON carries the reason.
func TestInventoryPageUnhealthyCard(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	taintDevices(s.invr, driverB, "memoryErrors", "card-0-part-0")
	body := s.do("GET", "/inventory", "alice").Body.String()
	for _, want := range []string{
		`<span class="label label-red">Unhealthy</span>`,
		`<ul class="slicebar" aria-label="Card 1, 80` + nb + `GB: 20` + nb + `GB, in use; card unhealthy: memory errors; 60` + nb + `GB, unhealthy: memory errors">` +
			`<li class="seg seg-unhealthy seg-2" title="20` + nb + `GB, in use; card unhealthy: memory errors"><strong>20` + nb + `GB</strong>, in use; card unhealthy: memory errors</li>` +
			`<li class="seg seg-unhealthy seg-6" title="60` + nb + `GB, unhealthy: memory errors"><strong>60` + nb + `GB</strong>, unhealthy: memory errors</li></ul>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	api := s.do("GET", "/api/v1/inventory", "alice").Body.String()
	if !strings.Contains(api, `"health":"memory errors"`) {
		t.Errorf("the API does not carry the card's health: %s", api)
	}
}

// TestCardInMaintenanceOnTheInventoryPages (Part B): a card in maintenance
// from a date shows "Maintenance from <date>" on the Inventory and
// Fragmentation pages (unhealthy wins), and the API carries the date; the
// node is never on the user's pages.
func TestCardInMaintenanceOnTheInventoryPages(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	from := s.clk.Now().Add(72 * time.Hour).UTC()
	s.invr.mu.Lock()
	s.invr.gpuPools[0].Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-0", From: metav1.NewTime(from)}}
	s.invr.mu.Unlock()
	chip := `<span class="label label-yellow">Maintenance from ` + timesMarked(from.Format(time.RFC3339)) + `</span>`
	for _, page := range []string{"/inventory", "/admin/pools"} {
		if body := s.do("GET", page, "root").Body.String(); strings.Count(body, chip) != 1 {
			t.Errorf("%s shows the maintenance chip %d times, want once", page, strings.Count(body, chip))
		}
	}
	if body := s.do("GET", "/inventory", "alice").Body.String(); strings.Contains(body, "node-a") {
		t.Error("the Inventory page names the node")
	}
	if body := s.do("GET", "/inventory", "alice").Body.String(); strings.Count(body, `<li class="pool-card card-maintenance">`) != 1 {
		t.Error("the card in maintenance has no card-maintenance tray (decision 37)")
	}
	// The API names the node of a card of a pool open to her team (decision
	// 38, TestUserInventoryNodesOpenPoolsOnly); the page does not yet.
	if api := s.do("GET", "/api/v1/inventory", "alice").Body.String(); !strings.Contains(api, `"maintenance":"`+from.Format(time.RFC3339)+`"`) ||
		!strings.Contains(api, `"node":"node-a"`) {
		t.Errorf("the API: %s", api)
	}
}

func TestInventoryPageAdminBadge(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/inventory", "root").Body.String()
	if !strings.Contains(body, `<span class="label">Admin</span>`) { // a plain label, not a filled pill (decision 42)
		t.Error("an administrator does not see the Admin badge")
	}
}

func TestInventoryPageEscapes(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/inventory", "alice").Body.String()
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Fatal("a device attribute was rendered as markup")
	}
	if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Error("the escaped attribute is not shown")
	}
}

func TestInventoryPageMarkingUnknown(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	if strings.Contains(s.do("GET", "/inventory", "alice").Body.String(), "cannot be read") {
		t.Error("warning shown although the marking is known")
	}
}

func TestInventoryAPI(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	rec := s.do("GET", "/api/v1/inventory", "alice")
	if rec.Code != 200 {
		t.Fatalf("code = %d", rec.Code)
	}
	checkSecurityHeaders(t, rec.Header())
	var v InventoryView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Pools) != 2 || !v.MarkingKnown {
		t.Fatalf("view = %+v", v)
	}
	if c := cardNamed(t, poolNamed(t, &v, "pool-a"), "GPU-1"); !c.FullCardOnly {
		t.Errorf("GPU-1 = %+v", c)
	}
	// The JSON carries the hostile name as data; encoding/json escapes the
	// angle brackets, so it is also safe for a page that embeds it.
	if strings.Contains(rec.Body.String(), "<script>") {
		t.Error("the API response holds a raw <script>")
	}
}

// TestUserInventoryNodesOpenPoolsOnly: a user sees the node of the cards of
// the pools open to his teams, and of no other pool; a user without a team
// sees none, and the shared cached view keeps none (decision 38, F6).
func TestUserInventoryNodesOpenPoolsOnly(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	// pool-b switched off for team-b, the team alice writes for.
	s.kube.gpuTeams = []v1alpha1.GPUTeam{{ObjectMeta: metav1.ObjectMeta{Name: "team-b"},
		Spec: v1alpha1.GPUTeamSpec{Team: "team-b", Enabled: true, Pools: []v1alpha1.TeamPool{{Pool: "pool-b", Access: v1alpha1.PoolAccessOff}}}}}
	nodes := func(user string) map[string][]string {
		rec := s.do("GET", "/api/v1/inventory", user)
		if rec.Code != 200 {
			t.Fatalf("%s: code %d", user, rec.Code)
		}
		var v InventoryView
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		out := map[string][]string{}
		for _, p := range v.Pools {
			for _, c := range p.Cards {
				if c.Node != "" {
					out[p.Name] = append(out[p.Name], c.Node)
				}
			}
		}
		return out
	}
	got := nodes("alice")
	if len(got["pool-a"]) != 2 || got["pool-a"][0] != "node-a" || len(got["pool-b"]) != 0 {
		t.Errorf("alice sees the nodes %v; want node-a on pool-a's two cards, none on pool-b (closed to team-b)", got)
	}
	if got := nodes("mallory"); len(got) != 0 {
		t.Errorf("a user without a team sees the nodes %v, want none", got)
	}
	// The reader's open pools are kept for the access cache's TTL: pool-b
	// opened to team-b shows after it, not before.
	s.kube.gpuTeams = nil
	if got := nodes("alice"); len(got["pool-b"]) != 0 {
		t.Errorf("alice sees pool-b's nodes %v within the TTL, want the kept answer", got["pool-b"])
	}
	s.clk.Advance(s.srv.cfg.SARCacheTTL + time.Second)
	if got := nodes("alice"); len(got["pool-b"]) != 1 {
		t.Errorf("alice sees pool-b's nodes %v after the TTL, want node-b", got["pool-b"])
	}
	v, err := s.srv.inventory.View(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range v.Pools {
		for _, c := range p.Cards {
			if c.Node != "" {
				t.Errorf("the shared cached view holds the node %s of a card of %s", c.Node, p.Name)
			}
		}
	}
}

func TestInventoryFailure(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.srv.inventory.reader.(*invReader).listErr = errTest
	for _, path := range []string{"/inventory", "/api/v1/inventory"} {
		rec := s.do("GET", path, "alice")
		if rec.Code != 500 || strings.Contains(rec.Body.String(), "api down") {
			t.Errorf("%s: code %d body %q", path, rec.Code, rec.Body.String())
		}
	}
}

func TestInventoryRefresh(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	r := s.srv.inventory.reader.(*invReader)
	s.do("GET", "/inventory", "alice")
	n := r.listCount()
	s.do("GET", "/inventory", "alice")
	if r.listCount() != n {
		t.Error("the second request inside the cache time read the API")
	}
	// Refresh inside the floor is served from the cache, through the page
	// and the API alike.
	for _, path := range []string{"/inventory?refresh=1", "/api/v1/inventory?refresh=1"} {
		s.clk.Advance(inventoryMinRefresh / 4)
		if rec := s.do("GET", path, "alice"); rec.Code != 200 || r.listCount() != n {
			t.Fatalf("%s inside the floor: code %d, %d LISTs (was %d)", path, rec.Code, r.listCount(), n)
		}
	}
	s.clk.Advance(inventoryMinRefresh)
	if rec := s.do("GET", "/inventory?refresh=1", "alice"); rec.Code != 200 || r.listCount() == n {
		t.Fatalf("refresh after the floor: code %d, %d LISTs (was %d)", rec.Code, r.listCount(), n)
	}
}

func TestRootRedirect(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	rec := s.do("GET", "/", "alice")
	if rec.Code != 303 || rec.Header().Get("Location") != "/inventory" {
		t.Fatalf("code %d, location %q", rec.Code, rec.Header().Get("Location"))
	}
	checkSecurityHeaders(t, rec.Header())
}

func TestStatic(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	// No identity is needed.
	rec := s.do("GET", "/static/portal.css", "")
	if rec.Code != 200 {
		t.Fatalf("code = %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=3600" {
		t.Errorf("Cache-Control = %q", got)
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/css") {
		t.Errorf("Content-Type = %q", got)
	}
	for _, h := range []string{"Content-Security-Policy", "X-Content-Type-Options", "Referrer-Policy"} {
		if rec.Header().Get(h) == "" {
			t.Errorf("no %s", h)
		}
	}
	css := rec.Body.String()
	// The bound keeps the file hand-written and readable; decision 37's
	// console (two themes from one token block, menu icons and rail, slice
	// blocks, charts) needs 900; decision 45 (the quota bar's states and the
	// "New figures" bar) brought it to 956; decision 91 (the node switch) to
	// 1010.
	if !strings.Contains(css, "--pf-") || len(strings.Split(css, "\n")) > 1010 {
		t.Error("unexpected stylesheet")
	}
	for _, bad := range []string{"http://", "https://", "@import", "url("} {
		if strings.Contains(css, bad) {
			t.Errorf("stylesheet contains %q", bad)
		}
	}
	// The hand-written palette (--pf-blue-400 and the like) was removed in
	// step 10b: a rule that still names one of its variables draws nothing.
	if old := regexp.MustCompile(`var\(--pf-(black|blue|white|red|green|gold|orange|purple|cyan)-?\d*\)`).FindAllString(css, -1); len(old) != 0 {
		t.Errorf("stylesheet uses the removed palette: %v", old)
	}
	if got := s.do("HEAD", "/static/portal.css", "").Code; got != 200 {
		t.Errorf("HEAD = %d", got)
	}
	for _, tt := range []struct {
		method, path string
		code         int
	}{
		{"GET", "/static/", 404},
		{"GET", "/static", 404},
		{"GET", "/static/nope.css", 404},
		{"GET", "/static/../server.go", 404},
		{"GET", "/static/./portal.css", 404},
		{"GET", "/static//portal.css", 404},
		{"POST", "/static/portal.css", 405},
	} {
		if got := s.do(tt.method, tt.path, "").Code; got != tt.code {
			t.Errorf("%s %s = %d, want %d", tt.method, tt.path, got, tt.code)
		}
	}
}

// TestChartsStylesheet (decision 38): the chart rules beside portal.css,
// in their own file with its own bound, under the same floor: no outside
// file, every colour and font a token of portal.css; linked by the pages
// with charts only.
func TestChartsStylesheet(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	rec := s.do("GET", "/static/charts.css", "")
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("code %d, type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	css := rec.Body.String()
	if n := len(strings.Split(css, "\n")); n > 120 || !strings.Contains(css, ".sparkline") {
		t.Errorf("unexpected stylesheet (%d lines)", n)
	}
	rules := cssComment.ReplaceAllString(css, "")
	for _, bad := range []string{"http://", "https://", "@import", "url(", "transition: all", ":root"} {
		if strings.Contains(rules, bad) {
			t.Errorf("charts.css contains %q", bad)
		}
	}
	if m := cssColour.FindString(rules); m != "" {
		t.Errorf("a colour outside the tokens: %q", m)
	}
	if strings.Contains(rules, "font-family") {
		t.Error("charts.css sets a font: the charts take the page's")
	}
	link := `<link rel="stylesheet" href="/static/charts.css">`
	for path, want := range map[string]bool{"/namespaces": true, "/inventory": false, "/help": false} {
		if got := strings.Contains(s.do("GET", path, "alice").Body.String(), link); got != want {
			t.Errorf("%s links charts.css: %v, want %v", path, got, want)
		}
	}
}

func TestTemplatesParseOnce(t *testing.T) {
	t.Parallel()
	// The embedded templates parse, and a broken one is an error, not a
	// panic or a page at request time.
	if _, err := parsePages(ui.Templates()); err != nil {
		t.Fatal(err)
	}
	broken := fstest.MapFS{
		"base.html":      {Data: []byte(`{{define "base"}}{{.Missing}}{{end}}{{if}}`)},
		"inventory.html": {Data: []byte(`{{define "content"}}{{end}}`)},
	}
	if _, err := parsePages(broken); err == nil {
		t.Fatal("a broken template parsed")
	}
	if _, err := parsePages(fstest.MapFS{}); err == nil {
		t.Fatal("missing templates parsed")
	}
}

// eventAttr is an on...= attribute in a tag, the other way to run a script.
var eventAttr = regexp.MustCompile(`(?i)<[^>]*\son[a-z]+\s*=`)

func TestEmbeddedFilesOnly(t *testing.T) {
	t.Parallel()
	for _, s := range []string{`<a href="/" onclick="x()">`, `<body
 onload = "x()">`, `<img src=x ONerror=y>`} {
		if !eventAttr.MatchString(s) {
			t.Fatalf("the check misses %q", s)
		}
	}
	// Nothing in the templates or the static files reaches outside, and none
	// holds an inline script or an event handler attribute (the policy,
	// script-src 'self', would refuse them anyway).
	for name, fsys := range map[string]fs.FS{"templates": ui.Templates(), "static": ui.Static()} {
		err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := fs.ReadFile(fsys, p)
			if err != nil {
				return err
			}
			for _, bad := range []string{"cdn.", "//fonts.", "<script", "@import"} {
				if bad == "<script" && strings.Count(string(data), bad) == strings.Count(string(data), portalScript) {
					continue
				}
				if strings.Contains(string(data), bad) {
					t.Errorf("%s/%s contains %q", name, p, bad)
				}
			}
			if m := eventAttr.FindString(string(data)); m != "" {
				t.Errorf("%s/%s holds an event handler attribute %q", name, p, m)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

var errTest = errors.New("api down")

// statusOnLevel is a status colour on a chip that says a level, an access or
// a kind (decision 37: colour chips are states only).
var statusOnLevel = regexp.MustCompile(`class="label label-(?:green|purple|blue)">(?:Default|Not a default|open|granted|Level|Lifetime<|Timed<)`)

// TestLevelAndAccessChipsAreNeutral: on Pools, My namespaces and Reserve a
// GPU, a level, an access or a kind is a plain grey chip.
func TestLevelAndAccessChipsAreNeutral(t *testing.T) {
	t.Parallel()
	pages := renderedPages(t, newAdminServer(t))
	for _, name := range []string{"root /admin/pools", "alice /namespaces", "root /namespaces", "alice /assign?namespace=team-b", "root /admin/teams/team-b"} {
		body, ok := pages[name]
		if !ok {
			t.Fatalf("no page %s", name)
		}
		if m := statusOnLevel.FindString(body); m != "" {
			t.Errorf("%s: a status colour on %q", name, m)
		}
	}
}
