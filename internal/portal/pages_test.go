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

func TestInventoryPage(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	// Holders with a team, one idle: the admin pages colour them, the
	// Inventory does not (design O4, decision 34).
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
		"<title>Inventory - OpenGPUaaS</title>",
		`href="/static/portal.css"`,
		"<h2>SIM-A-80GB 80 GB</h2>",
		"<code>pool-a</code>", // the raw name moved into the details element
		"<code>pool-b</code>",
		"SIM-A-80GB",
		"2 cards",
		"<code>GPU-0</code>",
		"<code>GPU-1</code>",
		"Whole card only",
		"Split free memory",
		"20Gi of 80Gi",
		"40Gi of 80Gi",
		// The slice bar of card GPU-1, half in use (it replaced the usage
		// bar's value="50"): its two allocated 20Gi slices and its free
		// memory, sizes and states in words, widths in eighths.
		`<ul class="slicebar" aria-label="Card #2, 80Gi: 20Gi in use, 20Gi in use, 40Gi free, largest slice 20Gi, split">` +
			`<li class="seg seg-used seg-2"><strong>20Gi</strong> in use</li>` +
			`<li class="seg seg-used seg-2"><strong>20Gi</strong> in use</li>` +
			`<li class="seg seg-free seg-4"><strong>40Gi</strong> free, largest slice 20Gi, split</li></ul>`,
		`<ul class="slicebar" aria-label="Card #1, 80Gi: 20Gi in use, 60Gi free, largest slice 20Gi, split">`,
		">alice</span>",
		"My namespaces",
		"Reserve a GPU",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// Inventory never names who holds a slice (design O4).
	for _, holder := range []string{"team-a/", "held by", ", idle"} {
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
		`<span class="label label-red">Unhealthy: memory errors</span>`,
		`<ul class="slicebar" aria-label="Card #1, 80Gi: 20Gi in use; card unhealthy: memory errors, 60Gi unhealthy: memory errors">` +
			`<li class="seg seg-unhealthy seg-2"><strong>20Gi</strong> in use; card unhealthy: memory errors</li>` +
			`<li class="seg seg-unhealthy seg-6"><strong>60Gi</strong> unhealthy: memory errors</li></ul>`,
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
	for _, page := range []string{"/inventory", "/admin/fragmentation"} {
		if body := s.do("GET", page, "root").Body.String(); strings.Count(body, chip) != 1 {
			t.Errorf("%s shows the maintenance chip %d times, want once", page, strings.Count(body, chip))
		}
	}
	if body := s.do("GET", "/inventory", "alice").Body.String(); strings.Contains(body, "node-a") {
		t.Error("the Inventory page names the node")
	}
	if api := s.do("GET", "/api/v1/inventory", "alice").Body.String(); !strings.Contains(api, `"maintenance":"`+from.Format(time.RFC3339)+`"`) || strings.Contains(api, "node-a") {
		t.Errorf("the API: %s", api)
	}
}

func TestInventoryPageAdminBadge(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/inventory", "root").Body.String()
	if !strings.Contains(body, `<span class="pf-v6-c-label__text">Admin</span>`) {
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
	// The bound keeps the file hand-written and readable; decision 34's
	// console (side menu, tiles, empty states, team colours) needs 600.
	if !strings.Contains(css, "--pf-") || len(strings.Split(css, "\n")) > 600 {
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
