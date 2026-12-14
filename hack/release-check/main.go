// Command release-check is the gate before a tag (make release-check): it
// fails, one line per reason, while an open follow-up above Low remains, a
// known limit above Low lacks the owner's acceptance, the verify workflow is
// not green for the dev tree, or the commit to tag is not the gated tree.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, execRun)
	cancel()
	os.Exit(code)
}

// execRun runs a command and returns its output; a failure carries its stderr.
func execRun(ctx context.Context, name string, args ...string) (string, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return string(out), nil
}

// run returns the exit code: 0 all checks pass, 1 at least one failed, 2 bad flags.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, rn runner) int {
	fs := flag.NewFlagSet("release-check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	followUps := fs.String("follow-ups", "docs/follow-ups.md", "The follow-ups list.")
	knownIssues := fs.String("known-issues", "docs/known-issues.md", "The known issues page.")
	changelog := fs.String("changelog", "CHANGELOG.md", "The changelog, for its Known limits section.")
	skipCI := fs.Bool("skip-ci", false, "Do not check CI (offline runs).")
	devRef := fs.String("dev-ref", "origin/dev", "The ref of the dev head.")
	tagCommit := fs.String("tag-commit", "", "The commit about to be tagged.")
	gatedTree := fs.String("gated-tree", "", "The tree id the gates ran on; needed with -tag-commit.")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	var problems []string
	for _, doc := range []struct {
		path  string
		check func(string) []string
	}{
		{*followUps, checkFollowUps},
		{*knownIssues, checkKnownIssues},
		{*changelog, checkChangelog},
	} {
		b, err := os.ReadFile(doc.path)
		if err != nil {
			problems = append(problems, fmt.Sprintf("cannot read %s: %v", doc.path, errors.Unwrap(err)))
			continue
		}
		problems = append(problems, doc.check(string(b))...)
	}
	if !*skipCI {
		problems = append(problems, checkCI(ctx, rn, *devRef)...)
	}
	problems = append(problems, checkTag(ctx, rn, *tagCommit, *gatedTree)...)

	if len(problems) == 0 {
		fmt.Fprintln(stdout, "release-check: OK")
		return 0
	}
	for _, p := range problems {
		fmt.Fprintln(stderr, "release-check: FAIL: "+p)
	}
	return 1
}
