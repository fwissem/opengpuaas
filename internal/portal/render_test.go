package portal

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/internal/portal/ui"
)

// TestRenderPagesToDir writes the pages the unit tests render, a normal
// user's and an administrator's, as complete HTML files into the folder
// RENDER_DIR names, with the static files beside them, so that a browser can
// open them from the disk and screenshots show the look. Without RENDER_DIR
// it is skipped:
//
//	RENDER_DIR=/tmp/pages go test -run TestRenderPagesToDir ./internal/portal/
func TestRenderPagesToDir(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("RENDER_DIR")
	if dir == "" {
		t.Skip("RENDER_DIR is not set")
	}
	s := newWriteServer(t)
	setLifetimeLimit(s, "40Gi")
	waitingLifetimeRequest(s, "team-b", "wanted")

	pages := renderedPages(t, s)
	for _, p := range []struct{ name, path, user string }{
		{"root /admin/guide", "/admin/guide", "root"},
		{"mallory /namespaces", "/namespaces", "mallory"},
		{"mallory /billing", "/billing", "mallory"},
	} {
		pages[p.name] = s.do(http.MethodGet, p.path, p.user).Body.String()
	}
	// The empty states: no pool, no reservation, a month without a line; and
	// a month with lines.
	e := newAdminServer(t)
	e.srv.inventory.pools = nil
	pages["alice no pool /inventory"] = e.do(http.MethodGet, "/inventory", "alice").Body.String()
	pages["root no pool /inventory"] = e.do(http.MethodGet, "/inventory", "root").Body.String()
	b, _ := newBillingServer(t)
	pages["alice lines /billing"] = b.do(http.MethodGet, "/billing?month=2026-01&group=namespace", "alice").Body.String()
	pages["alice empty /billing"] = b.do(http.MethodGet, "/billing?month=2025-12", "alice").Body.String()
	// The release confirmation, as TestConfirmPageLook asks for it.
	c := newTestServer(t)
	pages["alice empty /namespaces"] = c.do(http.MethodGet, "/namespaces", "alice").Body.String()
	pages["alice steps /assign"] = c.do(http.MethodGet, "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	now := c.clk.Now()
	c.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), now.Add(5*time.Hour)))
	pages["confirm"] = c.do(http.MethodGet, "/namespaces/team-b/assignments/busy/release?uid="+string(c.kube.get("team-b", "busy").UID), "alice").Body.String()

	if err := os.RemoveAll(filepath.Join(dir, "static")); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(dir, "static"), ui.Static()); err != nil {
		t.Fatal(err)
	}
	file := strings.NewReplacer(" /", "-", " ", "-", "/", "-", "?", "-", "=", "-", "&", "-")
	// The static files from beside the page; the Signed out page stays (its
	// refresh would leave for the login proxy, which a file does not have).
	local := strings.NewReplacer(`"/static/`, `"static/`, `<meta http-equiv="refresh"`, `<meta name="refresh-off"`)
	for name, body := range pages {
		path := filepath.Join(dir, file.Replace(name)+".html")
		if err := os.WriteFile(path, []byte(local.Replace(body)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d pages written to %s", len(pages), dir)
}
