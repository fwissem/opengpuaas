// Command release-check is the gate before a tag (make release-check): it
// fails, one line per reason, while an open follow-up above Low remains, a
// known limit above Low lacks the owner's acceptance, the verify workflow is
// not green for the dev tree, the commit to tag is not the gated tree, or the
// managed pools did not pass on two clusters with the image to release.
package main

import (
	"bytes"
	"context"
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
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr, execRun)
	cancel()
	os.Exit(code)
}

// execRun runs a command and returns its output; a failure carries its stderr.
func execRun(ctx context.Context, name string, args ...string) (string, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // G204: name is "git" or "gh" from this package, args are validated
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

// run returns the exit code: 0 all checks pass, 1 at least one failed, 2 bad usage.
// getenv supplies the defaults of the flags about the tag (TAG_COMMIT, GATED_TREE,
// MANAGEDPOOL_RESULTS, RELEASE_IMAGE), so that make passes them without putting them on a shell command line.
func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, rn runner) int {
	fs := flag.NewFlagSet("release-check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	followUps := fs.String("follow-ups", "docs/follow-ups.md", "The follow-ups list.")
	knownIssues := fs.String("known-issues", "docs/known-issues.md", "The known issues page.")
	changelog := fs.String("changelog", "CHANGELOG.md", "The changelog, for its Known limits section.")
	skipCI := fs.Bool("skip-ci", false, "Do not check CI (offline runs).")
	devRef := fs.String("dev-ref", "origin/dev", "The ref of the dev head.")
	tagCommit := fs.String("tag-commit", getenv("TAG_COMMIT"), "The commit about to be tagged (default: $TAG_COMMIT).")
	gatedTree := fs.String("gated-tree", getenv("GATED_TREE"), "The tree id the gates ran on, needed with -tag-commit (default: $GATED_TREE).")
	poolsResults := fs.String("managedpool-results", getenv("MANAGEDPOOL_RESULTS"), "The two result files of make e2e-managedpool, comma-separated, needed with -tag-commit (default: $MANAGEDPOOL_RESULTS).")
	releaseImage := fs.String("release-image", getenv("RELEASE_IMAGE"), "The digest of the image to release, needed with -tag-commit (default: $RELEASE_IMAGE).")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "release-check: unexpected argument %q\n", fs.Arg(0))
		fs.Usage()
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
			problems = append(problems, err.Error())
			continue
		}
		problems = append(problems, doc.check(string(b))...)
	}
	var skipped []string
	if *skipCI {
		skipped = append(skipped, "CI check skipped")
	} else {
		problems = append(problems, checkCI(ctx, rn, *devRef)...)
	}
	if *tagCommit == "" {
		skipped = append(skipped, "tag tree and managed pools not checked")
	} else {
		problems = append(problems, checkManagedPools(time.Now(), *poolsResults, *releaseImage, *gatedTree)...)
	}
	problems = append(problems, checkTag(ctx, rn, *tagCommit, *gatedTree)...)

	if len(problems) == 0 {
		if len(skipped) == 0 {
			fmt.Fprintln(stdout, "release-check: OK")
		} else {
			fmt.Fprintf(stdout, "release-check: OK (%s)\n", strings.Join(skipped, "; "))
		}
		return 0
	}
	for _, p := range problems {
		fmt.Fprintln(stderr, "release-check: FAIL: "+p)
	}
	return 1
}
