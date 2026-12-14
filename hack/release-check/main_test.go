package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeDocs(t *testing.T, followUps, knownIssues, changelog string) []string {
	t.Helper()
	dir := t.TempDir()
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
	const openMedium = "- **Bad** [Medium, open, owner decision: no] x. Recommendation: y."
	tests := []struct {
		name       string
		followUps  string
		known      string
		changelog  string
		extra      []string
		answers    map[string]any
		wantCode   int
		wantOut    string
		wantErrHas []string
	}{
		{
			name: "everything passes offline", followUps: goodItem, extra: []string{"-skip-ci"},
			wantCode: 0, wantOut: "release-check: OK\n",
		},
		{
			name: "everything passes with a green CI", followUps: goodItem, answers: green,
			wantCode: 0, wantOut: "release-check: OK\n",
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
			name: "tag commit without gated tree", followUps: goodItem, extra: []string{"-skip-ci", "-tag-commit", "c000000000000000000000000000000000000003"},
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
			code := run(t.Context(), args, &out, &errOut, fakeRun(tt.answers))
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
	code := run(t.Context(), []string{"-skip-ci", "-follow-ups", filepath.Join(t.TempDir(), "none.md")}, &out, &errOut, fakeRun(nil))
	if code != 1 || !strings.Contains(errOut.String(), "release-check: FAIL: cannot read") {
		t.Errorf("code %d stderr %q", code, errOut.String())
	}
}
