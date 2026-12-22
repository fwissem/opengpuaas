//go:build journeys

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCIJourneyReport(t *testing.T) {
	const pass = `{"journeys":[{"id":"U-example","status":"pass"}]}`
	for _, tc := range []struct {
		name, report, want string
		failed             bool
	}{
		{"pass", pass, "", false},
		{"missing", "", "report", false},
		{"invalid", "{", "report", false},
		{"empty", `{"journeys":[]}`, "report", false},
		{"wrong", strings.Replace(pass, "U-example", "U-other", 1), "report", false},
		{"skip", strings.Replace(pass, "pass", "skipped", 1), "skipped", false},
		{"tooling", pass, "runner", true},
		{"failed", `{"journeys":[{"id":"U-example","status":"fail","failingStep":"open History","error":"private"}]}`, `first failure at "open History"`, true},
		{"report error", `{"error":"private","journeys":[]}`, "runner", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var runErr error
			if tc.failed {
				runErr = errors.New("private")
			}
			err := checkCIJourneyReport("U-example", []byte(tc.report), runErr)
			if (err == nil) != (tc.want == "") || err != nil && (!strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private")) {
				t.Errorf("expected safe diagnostic containing %q, got %v", tc.want, err)
			}
		})
	}
}

func checkCIJourneyReport(id string, data []byte, runErr error) error {
	var report struct {
		Error    string
		Journeys []struct{ ID, Status, FailingStep string }
	}
	if json.Unmarshal(data, &report) != nil {
		return errors.New("missing or malformed workflows report")
	}
	if report.Error != "" {
		return errors.New("runner tooling or login failure")
	}
	if len(report.Journeys) != 1 || report.Journeys[0].ID != id {
		return errors.New("unexpected journeys in report")
	}
	j := report.Journeys[0]
	switch j.Status {
	case "skipped":
		return errors.New("journey skipped")
	case "fail":
		if j.FailingStep != "" {
			return fmt.Errorf("first failure at %.160q", j.FailingStep)
		}
		return errors.New("journey failed before the first step")
	case "pass":
		if runErr != nil {
			return errors.New("runner exited unsuccessfully")
		}
		return nil
	default:
		return errors.New("unknown journey status in report")
	}
}

// journeyTools finds the browser, node and the folder that holds Playwright.
func journeyTools() (browser, node, modules string, err error) {
	if browser, err = exec.LookPath(os.Getenv("JOURNEYS_BROWSER")); err != nil {
		return "", "", "", errors.New("JOURNEYS_BROWSER must point to an executable browser")
	}
	if node, err = exec.LookPath("node"); err != nil {
		return "", "", "", errors.New("node executable missing")
	}
	if modules, err = filepath.Abs("../../test/workflows/node_modules"); err != nil {
		return "", "", "", errors.New("cannot locate workflow modules")
	}
	if _, err := os.Stat(filepath.Join(modules, "playwright", "package.json")); err != nil {
		return "", "", "", errors.New("playwright missing from test/workflows/node_modules")
	}
	return browser, node, modules, nil
}

func runCIJourney(t *testing.T, id, url, password string, fixtures map[string]string) error {
	t.Helper()
	browser, node, modules, err := journeyTools()
	if err != nil {
		return err
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "fixtures.json")
	if fixtures == nil {
		fixtures = map[string]string{}
	}
	data, err := json.Marshal(fixtures)
	if err != nil {
		return errors.New("cannot encode journey fixtures")
	}
	if err := os.WriteFile(file, data, 0600); err != nil {
		return errors.New("cannot write journey fixtures")
	}
	// A new directory prevents a stale pass from satisfying a later run.
	out := os.Getenv("JOURNEYS_OUT")
	if out == "" {
		out = dir
	}
	if err := os.MkdirAll(out, 0700); err != nil {
		return errors.New("cannot create JOURNEYS_OUT")
	}
	out, err = os.MkdirTemp(out, id+"-")
	if err != nil {
		return errors.New("cannot create journey report directory")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "../../test/workflows/run.mjs", "--base", url, "--browser", browser, "--node-modules", modules, "--out", out, "--fixtures", file, "--journey", id, "--axe-fail", "critical,serious")
	cmd.WaitDelay = 10 * time.Second
	configureJourneyCancel(cmd)
	// Pass only the local browser runtime environment and disposable credentials.
	setJourneyEnvironment(cmd)
	cmd.Env = append(cmd.Env, "WF_USER_TEAM=alice", "WF_USER_ADMIN=root", "WF_PASSWORD="+password)
	// Never forward browser output or raw errors to CI.
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return fmt.Errorf("journey cancelled: %w", ctx.Err())
	}
	report, err := os.ReadFile(filepath.Join(out, "workflows-report.json"))
	if err != nil {
		return errors.New("missing workflows report from node runner")
	}
	return checkCIJourneyReport(id, report, runErr)
}

func setJourneyEnvironment(cmd *exec.Cmd) {
	cmd.Env = []string{}
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "TEMP", "TMP", "SystemRoot", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "LANG", "XDG_RUNTIME_DIR"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
}

// The browser runner imports the journeys array from every module. Check
// the exports as well as the literal IDs scanned by the fast test.
func TestJourneyExports(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const script = `
        import { readdir } from "node:fs/promises";
        const ids = [];
        for (const name of (await readdir(".")).filter(f => f.endsWith(".mjs"))) {
            const { journeys } = await import("./" + name);
            ids.push(...journeys.map(j => j.id));
        }
        process.stdout.write(JSON.stringify(ids));
    `
	cmd := exec.CommandContext(ctx, "node", "--input-type=module", "-e", script)
	cmd.Dir = "../../test/workflows/journeys"
	cmd.WaitDelay = time.Second
	setJourneyEnvironment(cmd)
	data, err := cmd.Output()
	var ids []string
	if err != nil || json.Unmarshal(data, &ids) != nil {
		t.Fatal("cannot read browser journey exports with Node")
	}
	if err := checkJourneyLists(ids, workflowChecks(t), ciJourneys, labOnlyJourneys); err != nil {
		t.Fatal("exported browser journeys do not match the inventory")
	}
}
