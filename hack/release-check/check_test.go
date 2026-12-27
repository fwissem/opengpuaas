package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goodItem = "- **Title** [Low, open, owner decision: no] Text. Recommendation: Do it."

func TestParseFollowUps(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		text      string
		wantItems []item
		wantProbs []string
	}{
		{
			name:      "one item",
			text:      goodItem,
			wantItems: []item{{line: 1, title: "Title", rating: "Low", status: "open", owner: "no"}},
		},
		{
			name: "prose headings and fenced format lines are not items",
			text: "# Follow-ups\n\nSome prose.\n\n`- **<title>** [<Blocker|High>, x]`\n\n## Section\n\n" + goodItem,
			wantItems: []item{
				{line: 9, title: "Title", rating: "Low", status: "open", owner: "no"},
			},
		},
		{
			name: "indented continuation lines belong to the item",
			text: "- **T** [Medium, fixed, owner decision: yes] First line\n  second line. Recommendation: Third.\n- **U** [Low, open, owner decision: no] x. Recommendation: y.",
			wantItems: []item{
				{line: 1, title: "T", rating: "Medium", status: "fixed", owner: "yes"},
				{line: 3, title: "U", rating: "Low", status: "open", owner: "no"},
			},
		},
		{
			name:      "recommendation only on a continuation line",
			text:      "- **T** [High, accepted, owner decision: no] Accepted by the owner, 1 Jan.\n  Recommendation: none.",
			wantItems: []item{{line: 1, title: "T", rating: "High", status: "accepted", owner: "no"}},
		},
		{
			name:      "title may contain single stars and backticks",
			text:      "- **`sizes.*` keys, `*Catalog`** [Low, open, owner decision: no] x. Recommendation: y.",
			wantItems: []item{{line: 1, title: "`sizes.*` keys, `*Catalog`", rating: "Low", status: "open", owner: "no"}},
		},
		{
			name:      "bullet without the bracket",
			text:      "- **Title** Text. Recommendation: x.",
			wantProbs: []string{"line 1: item does not match the format"},
		},
		{
			name:      "bullet without bold title",
			text:      "- internal/controller: very long files.",
			wantProbs: []string{"line 1: item does not match the format"},
		},
		{
			name:      "unknown rating",
			text:      "- **T** [Critical, open, owner decision: no] x. Recommendation: y.",
			wantProbs: []string{"line 1: item does not match the format"},
		},
		{
			name:      "unknown status",
			text:      "- **T** [Low, wontfix, owner decision: no] x. Recommendation: y.",
			wantProbs: []string{"line 1: item does not match the format"},
		},
		{
			name:      "owner decision not yes or no",
			text:      "- **T** [Low, open, owner decision: maybe] x. Recommendation: y.",
			wantProbs: []string{"line 1: item does not match the format"},
		},
		{
			name:      "no recommendation",
			text:      "- **T** [Low, open, owner decision: no] Text only.",
			wantProbs: []string{"line 1: item has no \"Recommendation:\""},
		},
		{
			name:      "empty text after the bracket",
			text:      "- **T** [Low, open, owner decision: no] ",
			wantProbs: []string{"line 1: item does not match the format"},
		},
		{
			name:      "crlf line ends",
			text:      "- **T** [Low, open, owner decision: no] x.\r\n  Recommendation: y.\r\n",
			wantItems: []item{{line: 1, title: "T", rating: "Low", status: "open", owner: "no"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, probs := parseFollowUps(tt.text)
			if len(got) != len(tt.wantItems) {
				t.Fatalf("items = %+v, want %+v (problems %v)", got, tt.wantItems, probs)
			}
			for i := range got {
				if got[i] != tt.wantItems[i] {
					t.Errorf("item %d = %+v, want %+v", i, got[i], tt.wantItems[i])
				}
			}
			assertContains(t, probs, tt.wantProbs)
		})
	}
}

func TestCheckFollowUps(t *testing.T) {
	t.Parallel()
	mk := func(rating, status, extra string) string {
		return fmt.Sprintf("- **T** [%s, %s, owner decision: no] %s Recommendation: r.", rating, status, extra)
	}
	tests := []struct {
		name string
		text string
		want []string
	}{
		{name: "open low passes", text: mk("Low", "open", "")},
		{name: "open medium fails", text: mk("Medium", "open", ""), want: []string{"open Medium item: T"}},
		{name: "open high fails", text: mk("High", "open", ""), want: []string{"open High item: T"}},
		{name: "open blocker fails", text: mk("Blocker", "open", ""), want: []string{"open Blocker item: T"}},
		{name: "fixed medium passes", text: mk("Medium", "fixed", "")},
		{name: "accepted medium by the owner passes", text: mk("Medium", "accepted", "Accepted by the owner, 13 Dec 2026.")},
		{
			name: "accepted high without the owner's acceptance in the text fails",
			text: mk("High", "accepted", "Fine."),
			want: []string{"accepted High item T does not say \"accepted by the owner\""},
		},
		{name: "accepted low needs no date", text: mk("Low", "accepted", "")},
		{
			name: "accepted medium without a date fails",
			text: mk("Medium", "accepted", "Accepted by the owner."),
			want: []string{"accepted Medium item T does not say"},
		},
		{
			name: "accepted medium that is negated fails",
			text: mk("Medium", "accepted", "Not accepted by the owner yet, 13 Dec 2026."),
			want: []string{"accepted Medium item T does not say"},
		},
		{
			name: "star bullet is reported",
			text: "* **T** [Medium, fixed, owner decision: no] x. Recommendation: y.",
			want: []string{"line 1: item does not match the format"},
		},
		{
			name: "plus bullet is reported",
			text: "+ **T** [Low, open, owner decision: no] x. Recommendation: y.",
			want: []string{"line 1: item does not match the format"},
		},
		{
			name: "numbered bullet is reported",
			text: goodItem + "\n12. **T** [Low, open, owner decision: no] x. Recommendation: y.",
			want: []string{"line 2: item does not match the format"},
		},
		{name: "a star inside prose is not a bullet", text: goodItem + "\nA paragraph with *emphasis* and 3. a number."},
		{
			name: "unparsable bullet fails",
			text: "- **T** [Medium open] no.",
			want: []string{"line 1: item does not match the format"},
		},
		{
			name: "two open items give two lines",
			text: mk("Medium", "open", "") + "\n" + mk("High", "open", ""),
			want: []string{"open Medium item: T", "open High item: T"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := checkFollowUps(tt.text)
			assertContains(t, got, tt.want)
			if len(tt.want) == 0 && len(got) != 0 {
				t.Errorf("want no problems, got %v", got)
			}
			if len(tt.want) > 0 && len(got) != len(tt.want) {
				t.Errorf("got %d problems %v, want %d", len(got), got, len(tt.want))
			}
		})
	}
}

func TestCheckKnownIssues(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		text string
		want []string
	}{
		{name: "low only", text: "# Known\n\n## A thing\n\n- What you see: low things.\n"},
		{
			name: "medium without acceptance fails",
			text: "## Advisory\n\n- What you see: GO-1 (Medium: reachable).\n- What to do: nothing.\n",
			want: []string{"known-issues: section \"Advisory\" is rated above Low and does not say it is accepted by the owner"},
		},
		{
			name: "acceptance in another bullet of the same section passes",
			text: "## Advisory\n\n- What you see: GO-1 (Medium: reachable).\n- What to do: nothing. Accepted by the owner (13 Dec 2026).\n",
		},
		{
			name: "acceptance in the next section does not count",
			text: "## Advisory\n\n- GO-1 (High, reachable).\n\n## Other\n\n- Accepted by the owner.\n",
			want: []string{"section \"Advisory\""},
		},
		{name: "the word medium in prose is not a rating", text: "## A\n\nThe medium of exchange is high up.\n"},
		{name: "blocker marker fails", text: "## B\n\nBlocker: it stops.\n", want: []string{"section \"B\""}},
		{name: "severity label fails", text: "## C\n\nSeverity: High.\n", want: []string{"section \"C\""}},
		{name: "rated in bold fails", text: "## D\n\nThis is rated **Blocker** by the review.\n", want: []string{"section \"D\""}},
		{name: "rating at the end of a line fails", text: "## E\n\nThe finding is High\nand real.\n", want: []string{"section \"E\""}},
		{name: "rating in square brackets fails", text: "## F\n\n- [Medium] a gap.\n", want: []string{"section \"F\""}},
		{name: "rating before a full stop fails", text: "## G\n\nIt is Medium.\n", want: []string{"section \"G\""}},
		{
			name: "negated acceptance fails",
			text: "## H\n\nMedium: x. Not accepted by the owner yet (13 Dec 2026).\n",
			want: []string{"section \"H\""},
		},
		{
			name: "not yet accepted fails",
			text: "## I\n\nMedium: x. This is not yet accepted by the owner, 13 Dec 2026.\n",
			want: []string{"section \"I\""},
		},
		{name: "acceptance without a date fails", text: "## J\n\nMedium: x. Accepted by the owner.\n", want: []string{"section \"J\""}},
		{name: "acceptance with an ISO date passes", text: "## K\n\nMedium: x. Accepted by the owner, 2026-12-13.\n"},
		{name: "heading inside a code fence does not split", text: "## L\n\nMedium: x.\n\n```sh\n# comment\n```\n\nAccepted by the owner (13 Dec 2026).\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := checkKnownIssues(tt.text)
			assertContains(t, got, tt.want)
			if len(tt.want) == 0 && len(got) != 0 {
				t.Errorf("want no problems, got %v", got)
			}
		})
	}
}

func TestCheckChangelog(t *testing.T) {
	t.Parallel()
	const head = "# Changelog\n\n## 0.2.1 (unreleased)\n\n### Fixed\n\n- A Medium thing fixed.\n\n"
	tests := []struct {
		name string
		text string
		want []string
	}{
		{
			name: "no known limits section fails",
			text: head,
			want: []string{"CHANGELOG known limits: no \"Known limits\" section found"},
		},
		{
			name: "heading with a suffix is still the section",
			text: head + "### Known limits of 0.2.0\n\n- Audit M2: x.\n",
			want: []string{"entry \"Audit M2: x.\""},
		},
		{
			name: "hash line inside a fenced block does not end the section",
			text: head + "### Known limits\n\n- Fine.\n\n```sh\n# a comment\n```\n\n- Audit M4: after the fence.\n",
			want: []string{"entry \"Audit M4: after the fence.\""},
		},
		{
			name: "a fenced known limits heading is not the section",
			text: head + "```md\n### Known limits\n```\n\n### Known limits\n\n- Fine.\n",
		},
		{
			name: "negated acceptance fails",
			text: head + "### Known limits\n\n- Audit M5: x, not accepted by the owner yet (13 Dec 2026).\n",
			want: []string{"entry \"Audit M5"},
		},
		{
			name: "acceptance without a date fails",
			text: head + "### Known limits\n\n- Audit M6: x, accepted by the owner.\n",
			want: []string{"entry \"Audit M6"},
		},
		{name: "low entries pass", text: head + "### Known limits\n\n- Dynamic MIG is a preview.\n- Idle release is on.\n"},
		{
			name: "audit medium without acceptance fails",
			text: head + "### Known limits\n\n- Audit M2: a request is not closed.\n- Fine.\n",
			want: []string{"CHANGELOG known limits: entry \"Audit M2: a request is not closed.\" is rated above Low"},
		},
		{
			name: "accepted audit medium passes",
			text: head + "### Known limits\n\n- Audit M1, the rest: a mark counts, accepted by the owner (13 Dec 2026).\n",
		},
		{
			name: "pointer sentence naming Medium and Low is not a rating",
			text: head + "### Known limits\n\n- The open Medium and Low findings are in follow-ups.\n",
		},
		{
			name: "continuation line carries the acceptance",
			text: head + "### Known limits\n\n- Image on Go 1.27.4 (Medium: x)\n  accepted by the owner for v0.2.0 (13 Dec 2026).\n",
		},
		{
			name: "entries after the section are not checked",
			text: head + "### Known limits\n\n- Fine.\n\n## 0.1.0\n\n### Known limits\n\n- Audit M9: old.\n",
		},
		{
			name: "only the first known limits section counts",
			text: head + "### Known limits\n\n- Fine.\n\n## 0.1.0\n\n- Audit M9: old.\n",
		},
		{
			name: "next heading ends the section",
			text: head + "### Known limits\n\n- Fine.\n\n### Other\n\n- Audit M3: not in the section.\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := checkChangelog(tt.text)
			assertContains(t, got, tt.want)
			if len(tt.want) == 0 && len(got) != 0 {
				t.Errorf("want no problems, got %v", got)
			}
		})
	}
}

// fakeRun answers a command by its joined text; an unknown command is an error.
func fakeRun(answers map[string]any) runner {
	return func(_ context.Context, name string, args ...string) (string, error) {
		key := name + " " + strings.Join(args, " ")
		switch v := answers[key].(type) {
		case string:
			return v, nil
		case error:
			return "", v
		}
		return "", fmt.Errorf("unexpected command %q", key)
	}
}

const (
	devSHA  = "d000000000000000000000000000000000000000"
	devTree = "7ee0000000000000000000000000000000000000"
	prSHA   = "b000000000000000000000000000000000000001"
	oldSHA  = "a000000000000000000000000000000000000002"
	runList = "gh run list --workflow verify.yml --status completed --limit 60 --json databaseId,headSha,conclusion,event"
)

func devAnswers(runs string, extra map[string]any) map[string]any {
	m := map[string]any{
		"git fetch --quiet origin dev":                 "",
		"git rev-parse --verify origin/dev":            devSHA + "\n",
		"git rev-parse --verify " + devSHA + "^{tree}": devTree + "\n",
		runList: runs,
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func treeCmd(sha string) string {
	return "gh api repos/{owner}/{repo}/git/commits/" + sha + " --jq .tree.sha"
}

func TestCheckCI(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		answers map[string]any
		want    []string
	}{
		{
			name: "green run of the same tree on another commit",
			answers: devAnswers(
				`[{"databaseId":11,"headSha":"`+prSHA+`","conclusion":"success","event":"pull_request"}]`,
				map[string]any{treeCmd(prSHA): devTree + "\n"},
			),
		},
		{
			name: "green run of the dev head itself needs no tree lookup",
			answers: devAnswers(
				`[{"databaseId":12,"headSha":"`+devSHA+`","conclusion":"success","event":"workflow_dispatch"}]`, nil),
		},
		{
			name: "newest run of the tree failed, an older one passed",
			answers: devAnswers(
				`[{"databaseId":13,"headSha":"`+prSHA+`","conclusion":"failure","event":"pull_request"},`+
					`{"databaseId":9,"headSha":"`+oldSHA+`","conclusion":"success","event":"pull_request"}]`,
				map[string]any{treeCmd(prSHA): devTree + "\n", treeCmd(oldSHA): devTree + "\n"},
			),
			want: []string{"CI: the latest completed verify run of the dev tree (run 13) concluded failure"},
		},
		{
			name: "runs of other trees are skipped",
			answers: devAnswers(
				`[{"databaseId":14,"headSha":"`+prSHA+`","conclusion":"failure","event":"pull_request"},`+
					`{"databaseId":9,"headSha":"`+oldSHA+`","conclusion":"success","event":"pull_request"}]`,
				map[string]any{treeCmd(prSHA): "other\n", treeCmd(oldSHA): devTree + "\n"},
			),
		},
		{
			name: "push and schedule runs do not count",
			answers: devAnswers(
				`[{"databaseId":15,"headSha":"`+devSHA+`","conclusion":"success","event":"push"}]`, nil),
			want: []string{"CI: no completed verify run of the dev tree " + devTree},
		},
		{
			name:    "no runs at all",
			answers: devAnswers(`[]`, nil),
			want:    []string{"CI: no completed verify run of the dev tree " + devTree},
		},
		{
			name: "a skipped run (draft) is passed over, the older green run counts",
			answers: devAnswers(
				`[{"databaseId":17,"headSha":"`+devSHA+`","conclusion":"skipped","event":"pull_request"},`+
					`{"databaseId":9,"headSha":"`+oldSHA+`","conclusion":"success","event":"workflow_dispatch"}]`,
				map[string]any{treeCmd(oldSHA): devTree + "\n"},
			),
		},
		{
			name: "only a skipped run is no run",
			answers: devAnswers(
				`[{"databaseId":18,"headSha":"`+devSHA+`","conclusion":"skipped","event":"pull_request"}]`, nil),
			want: []string{"CI: no completed verify run of the dev tree " + devTree},
		},
		{
			name: "cancelled counts as not green",
			answers: devAnswers(
				`[{"databaseId":16,"headSha":"`+devSHA+`","conclusion":"cancelled","event":"pull_request"}]`, nil),
			want: []string{"concluded cancelled"},
		},
		{
			name:    "gh fails",
			answers: devAnswers("", map[string]any{runList: errors.New("gh: not logged in")}),
			want:    []string{"CI: gh run list failed: gh: not logged in"},
		},
		{
			name:    "gh answers garbage",
			answers: devAnswers("not json", nil),
			want:    []string{"CI: cannot read the gh run list"},
		},
		{
			name:    "fetch fails",
			answers: devAnswers("[]", map[string]any{"git fetch --quiet origin dev": errors.New("no network")}),
			want:    []string{"CI: git fetch origin dev failed: no network"},
		},
		{
			name: "tree lookup of a run fails",
			answers: devAnswers(
				`[{"databaseId":17,"headSha":"`+prSHA+`","conclusion":"success","event":"pull_request"}]`,
				map[string]any{treeCmd(prSHA): errors.New("404")}),
			want: []string{"CI: tree of " + prSHA + " unknown: 404"},
		},
		{
			name: "run with a malformed sha is refused before any command",
			answers: devAnswers(
				`[{"databaseId":18,"headSha":"--bad","conclusion":"success","event":"pull_request"}]`, nil),
			want: []string{"CI: run 18 has a malformed head sha"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := checkCI(t.Context(), fakeRun(tt.answers), "origin/dev")
			assertContains(t, got, tt.want)
			if len(tt.want) == 0 && len(got) != 0 {
				t.Errorf("want no problems, got %v", got)
			}
		})
	}
}

func TestCheckCIRefusesAFlagLikeRef(t *testing.T) {
	t.Parallel()
	got := checkCI(t.Context(), fakeRun(nil), "--upload-pack=x")
	assertContains(t, got, []string{"CI: dev ref \"--upload-pack=x\" is not a plain ref"})
}

func TestCheckTag(t *testing.T) {
	t.Parallel()
	const tagSHA = "c000000000000000000000000000000000000003"
	const tree = "5ee0000000000000000000000000000000000000"
	const other = "9990000000000000000000000000000000000000"
	treeOf := "git rev-parse --verify " + tagSHA + "^{tree}"
	commitOf := "git rev-parse --verify " + tagSHA + "^{commit}"
	tests := []struct {
		name         string
		commit, tree string
		answers      map[string]any
		want         []string
	}{
		{name: "neither flag given", answers: map[string]any{}},
		{
			name: "same tree", commit: tagSHA, tree: tree,
			answers: map[string]any{commitOf: tagSHA + "\n", treeOf: tree + "\n"},
		},
		{
			name: "different tree", commit: tagSHA, tree: tree,
			answers: map[string]any{commitOf: tagSHA + "\n", treeOf: other + "\n"},
			want:    []string{"tag: tree of " + tagSHA + " is " + other + ", not the gated tree " + tree},
		},
		{
			name: "commit without a gated tree", commit: tagSHA, answers: map[string]any{},
			want: []string{"tag: gated tree unknown (-tag-commit given without -gated-tree)"},
		},
		{
			name: "git cannot resolve the tree", commit: tagSHA, tree: tree,
			answers: map[string]any{commitOf: tagSHA + "\n", treeOf: errors.New("bad object")},
			want:    []string{"tag: tree of " + tagSHA + " unknown: bad object"},
		},
		{
			name: "a tree id is refused as the commit to tag", commit: tree, tree: tree,
			answers: map[string]any{"git rev-parse --verify " + tree + "^{commit}": errors.New("bad revision")},
			want:    []string{"tag: -tag-commit " + tree + " is not a commit: bad revision"},
		},
		{
			name: "commit is not a sha", commit: "--output=x", tree: tree, answers: map[string]any{},
			want: []string{"tag: -tag-commit \"--output=x\" is not a commit id"},
		},
		{
			name: "gated tree is not a tree id", commit: tagSHA, tree: "nothex", answers: map[string]any{},
			want: []string{"tag: -gated-tree \"nothex\" is not a tree id"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := checkTag(t.Context(), fakeRun(tt.answers), tt.commit, tt.tree)
			assertContains(t, got, tt.want)
			if len(tt.want) == 0 && len(got) != 0 {
				t.Errorf("want no problems, got %v", got)
			}
		})
	}
}

// The real file must always parse, so the format cannot rot between releases.
func TestRepositoryFollowUpsParse(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "follow-ups.md"))
	if err != nil {
		t.Fatal(err)
	}
	items, probs := parseFollowUps(string(b))
	if len(probs) != 0 {
		t.Fatalf("docs/follow-ups.md does not follow the item format:\n%s", strings.Join(probs, "\n"))
	}
	if len(items) == 0 {
		t.Fatal("docs/follow-ups.md has no items")
	}
}

func assertContains(t *testing.T, got, want []string) {
	t.Helper()
	for _, w := range want {
		found := false
		for _, g := range got {
			if strings.Contains(g, w) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no problem contains %q; got %v", w, got)
		}
	}
}
