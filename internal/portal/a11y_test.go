//go:build a11y

package portal

import (
	"cmp"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestAccessibilityNoCriticalOrSeriousViolations (decision 43) renders every
// page the tests know, in both themes, and runs axe-core over each in a
// headless browser (test/a11y/run.mjs): no violation of impact critical or
// serious may remain. It needs node, Playwright (A11Y_NODE_MODULES) and a
// Chromium-based browser (A11Y_BROWSER), which CI does not have: it skips
// without them. The pages and the JSON report stay in the temp folder it
// names.
//
//	make a11y
func TestAccessibilityNoCriticalOrSeriousViolations(t *testing.T) {
	// The browser default is a convenience for a Windows developer machine
	// with Edge; any Chromium-based browser does, named by A11Y_BROWSER.
	browser := cmp.Or(os.Getenv("A11Y_BROWSER"), `C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe`)
	modules := cmp.Or(os.Getenv("A11Y_NODE_MODULES"), filepath.Join("..", "..", "test", "a11y", "node_modules"))
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not on PATH")
	}
	for _, need := range []struct{ what, path, env string }{
		{"browser", browser, "A11Y_BROWSER"},
		{"playwright", filepath.Join(modules, "playwright"), "A11Y_NODE_MODULES"},
	} {
		if _, err := os.Stat(need.path); err != nil {
			t.Skipf("SKIPPED, nothing was checked: no %s at %s; set %s (see test/a11y/README.md)", need.what, need.path, need.env)
		}
	}
	dir, err := os.MkdirTemp("", "a11y-")
	if err != nil {
		t.Fatal(err)
	}
	renderPagesToDir(t, dir)
	report := filepath.Join(dir, "a11y-report.json")
	t.Logf("report: %s", report)
	out, runErr := exec.Command(node, filepath.Join("..", "..", "test", "a11y", "run.mjs"), dir, "--browser", browser, "--node-modules", modules).CombinedOutput()
	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("the axe run left no report (%v): %v\n%s", runErr, err, out)
	}
	var got struct {
		Summary map[string]int `json:"summary"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("reading %s: %v", report, err)
	}
	if n := got.Summary["critical"] + got.Summary["serious"]; n > 0 {
		t.Errorf("%d critical or serious accessibility violations:\n%s", n, out)
	}
}
