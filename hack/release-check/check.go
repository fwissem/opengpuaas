package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// item is one entry of docs/follow-ups.md, in the format the file's header fixes.
type item struct {
	line                         int
	title, rating, status, owner string
}

var (
	itemRe = regexp.MustCompile(`^- \*\*(.+?)\*\* \[(Blocker|High|Medium|Low), (open|fixed|accepted), owner decision: (yes|no)\] (.+)$`)
	// A rating above Low: an audit number, a rating word after a label (severity, rated), before a
	// closing mark or the end of a line, or inside square brackets. Prose such as "Medium and Low" is not one.
	ratedRe = regexp.MustCompile(`(?m)\bAudit M\d+\b|(?i:severity|rated|rating)\W{0,4}(?:Blocker|High|Medium)\b|` +
		`\b(?:Blocker|High|Medium)\b(?:\s*[:,).*\]]|[ \t]*$)|\[[^\]\n]*\b(?:Blocker|High|Medium)\b[^\]\n]*\]`)
	acceptedRe  = regexp.MustCompile(`(?i)accepted by the owner`)
	negationRe  = regexp.MustCompile(`(?i)\b(?:not|never|isn't|wasn't)\s+(?:yet\s+)?$`)
	dateRe      = regexp.MustCompile(`\b\d{1,2} (?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)[a-z]* \d{4}\b|\b\d{4}-\d{2}-\d{2}\b`)
	otherBullet = regexp.MustCompile(`^(?:\* |\+ |\d+\. )`)
	headingRe   = regexp.MustCompile(`^#{1,6}\s+(.*?)\s*$`)
	limitsRe    = regexp.MustCompile(`^#{2,6}\s+Known limits\b`)
	commitRe    = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	treeRe      = regexp.MustCompile(`^[0-9a-f]{40,64}$`)
)

// accepted reports whether text says the owner accepted it, with a date after the words
// and no negation ("not yet") before them.
func accepted(text string) bool {
	for _, loc := range acceptedRe.FindAllStringIndex(text, -1) {
		if negationRe.MatchString(text[max(0, loc[0]-15):loc[0]]) {
			continue
		}
		if dateRe.MatchString(text[loc[1]:min(len(text), loc[1]+90)]) {
			return true
		}
	}
	return false
}

// needsAcceptance reports whether an entry carries a rating above Low and lacks the owner's dated acceptance.
func needsAcceptance(entry string) bool { return ratedRe.MatchString(entry) && !accepted(entry) }

// runner runs one command and returns its standard output. The checks that
// need git or gh take it as a parameter so that tests fake both.
type runner func(ctx context.Context, name string, args ...string) (string, error)

// bullets groups the lines of text into top-level "- " bullets, each with its
// indented continuation lines joined by a space. It returns the 1-based line
// where each bullet starts.
func bullets(lines []string) (entries []string, starts []int) {
	for i := 0; i < len(lines); i++ {
		if !strings.HasPrefix(lines[i], "- ") {
			continue
		}
		start, entry := i+1, strings.TrimRight(lines[i], " \t")
		for i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" && (lines[i+1][0] == ' ' || lines[i+1][0] == '\t') {
			i++
			entry += " " + strings.TrimSpace(lines[i])
		}
		entries, starts = append(entries, entry), append(starts, start)
	}
	return entries, starts
}

func splitLines(text string) []string {
	return strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
}

func short(s string) string {
	if len(s) > 70 {
		return s[:70] + "..."
	}
	return s
}

// parseFollowUps returns the items of docs/follow-ups.md and one problem for
// every bullet that does not follow the item format.
func parseFollowUps(text string) (items []item, problems []string) {
	lines := splitLines(text)
	for i, l := range lines {
		if otherBullet.MatchString(l) {
			problems = append(problems, fmt.Sprintf("line %d: item does not match the format (a bullet starts with \"- \"): %s", i+1, short(l)))
		}
	}
	entries, starts := bullets(lines)
	for i, entry := range entries {
		m := itemRe.FindStringSubmatch(entry)
		switch {
		case m == nil:
			problems = append(problems, fmt.Sprintf("line %d: item does not match the format: %s", starts[i], short(entry)))
		case !strings.Contains(m[5], "Recommendation:"):
			problems = append(problems, fmt.Sprintf("line %d: item has no \"Recommendation:\": %s", starts[i], short(entry)))
		default:
			items = append(items, item{line: starts[i], title: m[1], rating: m[2], status: m[3], owner: m[4]})
		}
	}
	return items, problems
}

// checkFollowUps fails on a bullet that does not parse, and on an item above
// Low that is open, or accepted without saying the owner accepted it.
func checkFollowUps(text string) []string {
	items, problems := parseFollowUps(text)
	entries, starts := bullets(splitLines(text))
	for i := range problems {
		problems[i] = "follow-ups: " + problems[i]
	}
	byLine := map[int]string{}
	for i, e := range entries {
		byLine[starts[i]] = e
	}
	for _, it := range items {
		if it.rating == "Low" {
			continue
		}
		switch {
		case it.status == "open":
			problems = append(problems, fmt.Sprintf("follow-ups: open %s item: %s (line %d)", it.rating, it.title, it.line))
		case it.status == "accepted" && !accepted(byLine[it.line]):
			problems = append(problems, fmt.Sprintf("follow-ups: accepted %s item %s does not say \"accepted by the owner\" with a date (line %d)",
				it.rating, it.title, it.line))
		}
	}
	return problems
}

// checkKnownIssues treats each heading section of docs/known-issues.md as one
// entry: a rating above Low in it needs "accepted by the owner" in it.
func checkKnownIssues(text string) []string {
	var problems []string
	title, body, fenced := "", []string{}, false
	flush := func() {
		joined := strings.Join(body, "\n")
		if needsAcceptance(joined) {
			problems = append(problems, fmt.Sprintf("known-issues: section %q is rated above Low and does not say it is accepted by the owner", title))
		}
	}
	for _, l := range splitLines(text) {
		if strings.HasPrefix(l, "```") {
			fenced = !fenced
		}
		if m := headingRe.FindStringSubmatch(l); m != nil && !fenced {
			flush()
			title, body = m[1], body[:0]
		}
		body = append(body, l)
	}
	flush()
	return problems
}

// checkChangelog applies the same rule to each bullet of the newest "Known
// limits" section of CHANGELOG.md.
func checkChangelog(text string) []string {
	var section []string
	in, found, fenced := false, false, false
	for _, l := range splitLines(text) {
		if strings.HasPrefix(l, "```") {
			fenced = !fenced
		}
		if in && !fenced && strings.HasPrefix(l, "#") {
			break
		}
		if in {
			section = append(section, l)
		} else if !fenced && limitsRe.MatchString(l) {
			in, found = true, true
		}
	}
	if !found {
		return []string{"CHANGELOG known limits: no \"Known limits\" section found"}
	}
	return limitProblems(section)
}

func limitProblems(section []string) []string {
	var problems []string
	entries, _ := bullets(section)
	for _, e := range entries {
		if needsAcceptance(e) {
			problems = append(problems, fmt.Sprintf("CHANGELOG known limits: entry %q is rated above Low and does not say it is accepted by the owner",
				short(strings.TrimPrefix(e, "- "))))
		}
	}
	return problems
}

func gitTree(ctx context.Context, run runner, commit string) (string, error) {
	out, err := run(ctx, "git", "rev-parse", "--verify", commit+"^{tree}")
	return strings.TrimSpace(out), err
}

// checkCI fails unless the newest completed, not skipped verify run whose head
// commit has the tree of the dev head concluded success. The workflow does not run on
// pushes to dev, so the run is found by tree, not by commit.
func checkCI(ctx context.Context, run runner, devRef string) []string {
	if devRef == "" || strings.HasPrefix(devRef, "-") {
		return []string{fmt.Sprintf("CI: dev ref %q is not a plain ref", devRef)}
	}
	if _, err := run(ctx, "git", "fetch", "--quiet", "origin", "dev"); err != nil {
		return []string{fmt.Sprintf("CI: git fetch origin dev failed: %v (use SKIP_CI=1 offline)", err)}
	}
	head, err := run(ctx, "git", "rev-parse", "--verify", devRef)
	head = strings.TrimSpace(head)
	if err != nil || !commitRe.MatchString(head) {
		return []string{fmt.Sprintf("CI: cannot resolve %s: %v", devRef, err)}
	}
	devTree, err := gitTree(ctx, run, head)
	if err != nil {
		return []string{fmt.Sprintf("CI: tree of %s unknown: %v", head, err)}
	}
	out, err := run(ctx, "gh", "run", "list", "--workflow", "verify.yml", "--status", "completed", "--limit", "60",
		"--json", "databaseId,headSha,conclusion,event")
	if err != nil {
		return []string{fmt.Sprintf("CI: gh run list failed: %v", err)}
	}
	var runs []struct {
		ID         int    `json:"databaseId"`
		HeadSHA    string `json:"headSha"`
		Conclusion string `json:"conclusion"`
		Event      string `json:"event"`
	}
	if err := json.Unmarshal([]byte(out), &runs); err != nil {
		return []string{fmt.Sprintf("CI: cannot read the gh run list: %v", err)}
	}
	var problems []string
	for _, r := range runs { // newest first
		// A skipped run (a draft pull request) checked nothing: it is no run.
		if (r.Event != "pull_request" && r.Event != "workflow_dispatch") || r.Conclusion == "skipped" {
			continue
		}
		if !commitRe.MatchString(r.HeadSHA) {
			problems = append(problems, fmt.Sprintf("CI: run %d has a malformed head sha", r.ID))
			continue
		}
		if r.HeadSHA != head {
			tree, err := run(ctx, "gh", "api", "repos/{owner}/{repo}/git/commits/"+r.HeadSHA, "--jq", ".tree.sha")
			if err != nil {
				return append(problems, fmt.Sprintf("CI: tree of %s unknown: %v", r.HeadSHA, err))
			}
			if strings.TrimSpace(tree) != devTree {
				continue
			}
		}
		if r.Conclusion != "success" {
			return append(problems, fmt.Sprintf("CI: the latest completed verify run of the dev tree (run %d) concluded %s", r.ID, r.Conclusion))
		}
		return problems
	}
	return append(problems, "CI: no completed verify run of the dev tree "+devTree+" (run the workflow on it with workflow_dispatch)")
}

// checkTag fails when the commit to tag does not have the tree the gates ran on.
func checkTag(ctx context.Context, run runner, commit, gated string) []string {
	if commit == "" {
		return nil
	}
	switch {
	case !commitRe.MatchString(commit):
		return []string{fmt.Sprintf("tag: -tag-commit %q is not a commit id", commit)}
	case gated == "":
		return []string{"tag: gated tree unknown (-tag-commit given without -gated-tree)"}
	case !treeRe.MatchString(gated):
		return []string{fmt.Sprintf("tag: -gated-tree %q is not a tree id", gated)}
	}
	// ^{commit} refuses a tree or blob id, which ^{tree} alone would accept.
	out, err := run(ctx, "git", "rev-parse", "--verify", commit+"^{commit}")
	resolved := strings.TrimSpace(out)
	if err != nil || !commitRe.MatchString(resolved) {
		return []string{fmt.Sprintf("tag: -tag-commit %s is not a commit: %v", commit, err)}
	}
	tree, err := gitTree(ctx, run, resolved)
	switch {
	case err != nil:
		return []string{fmt.Sprintf("tag: tree of %s unknown: %v", resolved, err)}
	case tree != gated:
		return []string{fmt.Sprintf("tag: tree of %s is %s, not the gated tree %s", resolved, tree, gated)}
	}
	return nil
}
