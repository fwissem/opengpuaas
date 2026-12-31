package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeDocs(t *testing.T, followUps, knownIssues, changelog string) []string {
	t.Helper()
	dir := t.TempDir()
	if changelog == "" {
		changelog = "### Known limits\n\n- Fine.\n"
	}
	files := map[string]string{"follow-ups.md": followUps, "known-issues.md": knownIssues, "CHANGELOG.md": changelog}
	var args []string
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		switch name {
		case "follow-ups.md":
			args = append(args, "-follow-ups", p)
		case "known-issues.md":
			args = append(args, "-known-issues", p)
		default:
			args = append(args, "-changelog", p)
		}
	}
	return args
}

func TestRun(t *testing.T) {
	t.Parallel()
	green := devAnswers(`[{"databaseId":1,"headSha":"`+devSHA+`","conclusion":"success","event":"pull_request"}]`, nil)
	red := devAnswers(`[{"databaseId":2,"headSha":"`+devSHA+`","conclusion":"failure","event":"pull_request"}]`, nil)
	tagAnswers := withAnswers(green, map[string]any{
		"git rev-parse --verify " + tagSHA + "^{commit}": tagSHA + "\n",
		"git rev-parse --verify " + tagSHA + "^{tree}":   devTree + "\n",
	})
	poolsPassed := writeResults(t, record(devTree, releaseImage, clusterOne, time.Now(), allPassed), record(devTree, releaseImage, clusterTwo, time.Now(), allPassed))
	const openMedium = "- **Bad** [Medium, open, owner decision: no] x. Recommendation: y."
	tests := []struct {
		name       string
		followUps  string
		known      string
		changelog  string
		extra      []string
		env        map[string]string
		answers    map[string]any
		wantCode   int
		wantOut    string
		wantErrHas []string
	}{
		{
			name: "everything passes offline", followUps: goodItem, extra: []string{"-skip-ci"},
			wantCode: 0, wantOut: "release-check: OK (CI check skipped; tag tree and managed pools not checked)\n",
		},
		{
			name: "everything passes with a green CI", followUps: goodItem, answers: green,
			wantCode: 0, wantOut: "release-check: OK (tag tree and managed pools not checked)\n",
		},
		{
			name: "everything checked prints a bare OK", followUps: goodItem,
			answers:  tagAnswers,
			extra:    []string{"-tag-commit", tagSHA, "-gated-tree", devTree, "-managedpool-results", poolsPassed, "-release-image", releaseImage},
			wantCode: 0, wantOut: "release-check: OK\n",
		},
		{
			name: "tag commit and tree from the environment", followUps: goodItem,
			answers:  tagAnswers,
			env:      map[string]string{"TAG_COMMIT": tagSHA, "GATED_TREE": devTree, "MANAGEDPOOL_RESULTS": poolsPassed, "RELEASE_IMAGE": releaseImage},
			wantCode: 0, wantOut: "release-check: OK\n",
		},
		{
			name: "a tag without the managed pools' results is refused", followUps: goodItem, answers: tagAnswers,
			env:      map[string]string{"TAG_COMMIT": tagSHA, "GATED_TREE": devTree, "RELEASE_IMAGE": releaseImage},
			wantCode: 1, wantErrHas: []string{"release-check: FAIL: managed pools: want the results of 2 clusters, got 0"},
		},
		{
			name: "tag commit from the environment without a gated tree", followUps: goodItem,
			extra: []string{"-skip-ci"}, env: map[string]string{"TAG_COMMIT": tagSHA},
			wantCode: 1, wantErrHas: []string{"gated tree unknown"},
		},
		{
			name: "gated tree alone does not count as a tag check", followUps: goodItem,
			extra: []string{"-skip-ci", "-gated-tree", devTree}, wantCode: 0,
			wantOut: "release-check: OK (CI check skipped; tag tree and managed pools not checked)\n",
		},
		{
			name: "positional argument", followUps: goodItem, extra: []string{"-skip-ci", "stray"},
			wantCode: 2, wantErrHas: []string{"unexpected argument \"stray\""},
		},
		{
			name: "red CI fails", followUps: goodItem, answers: red,
			wantCode: 1, wantErrHas: []string{"release-check: FAIL: CI:"},
		},
		{
			name: "one line per reason", followUps: openMedium, known: "## S\n\nMedium: x.\n",
			changelog: "### Known limits\n\n- Audit M2: x.\n", extra: []string{"-skip-ci"},
			wantCode: 1,
			wantErrHas: []string{
				"release-check: FAIL: follow-ups: open Medium item: Bad",
				"release-check: FAIL: known-issues:",
				"release-check: FAIL: CHANGELOG known limits:",
			},
		},
		{
			name: "tag commit without gated tree", followUps: goodItem, extra: []string{"-skip-ci", "-tag-commit", tagSHA},
			wantCode: 1, wantErrHas: []string{"gated tree unknown"},
		},
		{
			name: "unknown flag", followUps: goodItem, extra: []string{"-nope"},
			wantCode: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := append(writeDocs(t, tt.followUps, tt.known, tt.changelog), tt.extra...)
			var out, errOut bytes.Buffer
			code := run(t.Context(), args, func(k string) string { return tt.env[k] }, &out, &errOut, fakeRun(tt.answers))
			if code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d; stdout %q stderr %q", code, tt.wantCode, out.String(), errOut.String())
			}
			if tt.wantOut != "" && out.String() != tt.wantOut {
				t.Errorf("stdout = %q, want %q", out.String(), tt.wantOut)
			}
			if tt.wantCode == 1 && out.Len() != 0 {
				t.Errorf("a failing run must not print OK, stdout %q", out.String())
			}
			for _, w := range tt.wantErrHas {
				if !strings.Contains(errOut.String(), w) {
					t.Errorf("stderr %q lacks %q", errOut.String(), w)
				}
			}
			if tt.wantCode == 1 {
				if got, want := strings.Count(errOut.String(), "\n"), len(tt.wantErrHas); got < want {
					t.Errorf("stderr has %d lines, want at least %d", got, want)
				}
			}
		})
	}
}

func TestRunMissingFile(t *testing.T) {
	t.Parallel()
	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"-skip-ci", "-follow-ups", filepath.Join(t.TempDir(), "none.md")}, func(string) string { return "" }, &out, &errOut, fakeRun(nil))
	if code != 1 || !strings.Contains(errOut.String(), "none.md") {
		t.Errorf("code %d stderr %q", code, errOut.String())
	}
}

const tagSHA = "c000000000000000000000000000000000000003"

func withAnswers(base, extra map[string]any) map[string]any {
	m := map[string]any{}
	for k, v := range base {
		m[k] = v
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}
