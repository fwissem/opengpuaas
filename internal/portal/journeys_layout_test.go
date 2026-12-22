//go:build journeys

package portal

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestJourneyLayout renders every page the tests know and the pages of the
// long sample data, measures them in the browser, and holds the result to
// testdata/layout.json (layout_test.go).
func TestJourneyLayout(t *testing.T) {
	browser, node, modules, err := journeyTools()
	if err != nil {
		t.Fatal(err)
	}
	pages := everyPage(t)
	maps.Copy(pages, longDataPages(t, longDataServer(t)))
	dir := t.TempDir()
	writePages(t, dir, pages)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "../../test/workflows/layout.mjs", dir, "--browser", browser, "--node-modules", modules)
	cmd.WaitDelay = 10 * time.Second
	configureJourneyCancel(cmd)
	setJourneyEnvironment(cmd)
	start := time.Now()
	// The pages hold sample data only, so the runner's words may be shown.
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the layout runner: %v\n%s", err, out)
	}
	got, err := readLayout(filepath.Join(dir, "layout-report.json"))
	if err != nil {
		t.Fatal(err)
	}
	known, err := readLayout(layoutFile)
	if err != nil {
		t.Fatal(err)
	}
	problems := layoutProblems(got, known)
	for _, p := range problems {
		t.Error(p)
	}
	line := fmt.Sprintf("- layout: %d pages measured in %.0f s, %d problems", len(got.Screens), time.Since(start).Seconds(), len(problems))
	t.Log(line)
	if path := os.Getenv("GITHUB_STEP_SUMMARY"); path != "" {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := fmt.Fprintln(f, line); err != nil {
			t.Fatal(err)
		}
	}
}
