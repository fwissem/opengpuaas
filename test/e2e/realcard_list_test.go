//go:build !e2e

package e2e

// The list of the scenarios for one real card is in the Makefile, in groups
// (make e2e-real-card). Here make test-unit checks it without a cluster.

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	smallCut = "9728Mi,9728Mi,9728Mi,9728Mi,9728Mi,9728Mi,9728Mi"
	mixedCut = "9728Mi,9728Mi,19968Mi,40192Mi"
)

// realCardTags are the build tags that hack/e2e-real-card.sh runs the groups with.
var realCardTags = []string{"e2e", "realcard"}

// realCardGroups are the groups of make e2e-real-card, each with the size it
// asks for and the cut of its card (the memory of a card that is not cut is the
// site's: the value here only says that slice and card are one).
var realCardGroups = []struct{ name, size, layout string }{
	{"small", "9728Mi", smallCut},
	{"journeys", "9728Mi", smallCut},
	{"mixed", "9728Mi", mixedCut},
	{settingsGroup, "9728Mi", smallCut},
	{"use", "19968Mi", mixedCut},
	{"history", "19968Mi", mixedCut},
	{idleGroup, "19968Mi", mixedCut},
	{outageGroup, "19968Mi", mixedCut},
	{"observe", "19968Mi", mixedCut},
	{"layout", "40192Mi", mixedCut},
	{"recut", "9728Mi", smallCut},
	{"whole", "81920Mi", "81920Mi"},
	{"wholecard", "81920Mi", "81920Mi"},
}

// inTwoGroups are the scenarios that show something else on another card.
var inTwoGroups = map[string]string{
	"TestUsageHistoryWritten": "use and memory of a slice; of a whole card its power and temperature too",
	"TestCardLeftEmpty":       "what the scenarios before it in the group left on the card",
}

// journeysNowhere are the journeys that no cut of one real card can show.
var journeysNowhere = []string{"A-observe", "B-no-access", "U-offline-pool"}

// notOnOneCard are the scenarios that use a card and are in no group, with the
// reason.
var notOnOneCard = map[string]string{
	"TestUnhealthyFreeCardLeavesThePool":    "a card cannot be made to fail, and OpenShift 4.22 drops the marks of one",
	"TestUnhealthyReservedCardKeepsRunning": "a card cannot be made to fail, and OpenShift 4.22 drops the marks of one",
	"TestCardErrorHistory":                  "needs a planted card error",
	"TestObserveProblemRaisedAndGone":       "needs a planted card error",

	"TestOneUnhealthyCardOfTwoIsNotBilled": "needs two cards",
	"TestWholeCardsOnOneNode":              "needs two cards",
	"TestWholeCardsWaitForANode":           "needs two cards",
	"TestWholeCardsStrictOrder":            "needs two cards",
	"TestMaintenanceWholeCards":            "needs two cards",

	"TestIdleRelease": "writes figures, or needs several slices alone of their size; TestIdleFlag shows the same of one",

	"TestPoolNotGranted":           "compares two pools",
	"TestTeamPoolSwitches":         "compares two pools",
	"TestPortalPoolsOfMyLevel":     "compares two pools",
	"TestSecondPoolReserves":       "compares two pools; TestAssignmentReservesClaim reserves on the one",
	"TestOneDriverTwoModelClasses": "needs two card models under one driver",

	"TestPortalSwitchesMIGMode":        "slicing on demand, not on OpenShift 4.22",
	"TestFullCardOnly":                 "slicing on demand, not on OpenShift 4.22",
	"TestPackingFillsUsedCardFirst":    "slicing on demand, not on OpenShift 4.22",
	"TestPackingFallsBack":             "slicing on demand, not on OpenShift 4.22",
	"TestPackingManyAtOnce":            "slicing on demand, not on OpenShift 4.22",
	"TestQueuedThenReservedPacked":     "slicing on demand, not on OpenShift 4.22",
	"TestPortalPoolsShowsDynamicBadge": "slicing on demand, not on OpenShift 4.22",
	"TestPositionOrder":                "slicing on demand, not on OpenShift 4.22",
	"TestCountersBlockPartitions":      "slicing on demand, not on OpenShift 4.22",

	"TestManagedPool":              "needs an install by the operator and two card models",
	"TestGPUStackSwitchSimulated":  "writes the answers of the node's MIG Manager by hand, which a real one would fight",
	"TestGrantRightsLive":          "gives the rights to the simulated driver's namespace",
	"TestGoneCardFlagsReservation": "the driver must lose the card on command, which only the simulated one does",
	"TestMIGLayoutLostAfterReboot": "the driver must lose the cut on command, which only the simulated one does",
}

// noCard are the scenarios that show nothing about a card: they run on the
// simulated labs only.
var noCard = []string{
	// Installs, rights, policies and refusals, read or tried without a write.
	"TestAssignmentRejectedWithoutTeam", "TestBillingRecordFenced", "TestControllerPodDeletePolicy", "TestUsageHistoryFenced",
	"TestInstallPrint", "TestMinimumDuration", "TestUserCannotApproveOwnLifetime", "TestMetricsEndpointsRequireAuthorization",
	"TestPlatformPrometheusScrapes", "TestNamespaceAdminCannotChangeTeam", "TestOLMInstall", "TestPolicyParamsGuard",
	"TestPoliciesTypeChecked", "TestTypeCheckDetectsSchemaErrors", "TestUserCannotWriteGPUClaims", "TestUserCannotCreateAllocationPod",
	"TestUnknownPoolRejected", "TestPortalCannotDeleteTeamsOrCreatePools", "TestPortalHasNoNamespaceWrite", "TestPortalHasNoQuotaWrite",
	"TestPreflightFailsOnNamespaceWriter", "TestPreflightFailsOnSharedClass", "TestProbeLabelerScope", "TestProbeMIGScope",
	"TestDRAAPIServed", "TestNamespaceHelper",
	// Teams, namespaces, sessions and pages without a reservation.
	"TestGPUTeamStatus", "TestPortalAdminNamespaces", "TestBillingReportDenied", "TestPortalNoLevelMessage", "TestPortalSignOut",
	"TestPortalProxySignOutAsksForLogin", "TestPortalRefusedSessionSignsOut", "TestPortalAdminThroughRoute", "TestProtectedClassOnNoPortalPage",
	// They make reservations, and check how many may be made or who may write
	// on one: none waits for a card or looks at it.
	"TestChurnLimitOcCreate", "TestChurnLimitCreateDeleteLoop", "TestChurnLimitZero", "TestReservationQuotaBoundsCreates",
	"TestGPUReservationMetadataPolicy",
}

// unplaced are the scenarios that are in none of the lists, and those that are
// in noCard and elsewhere too. group has the names of the Makefile's groups.
func unplaced(scenarios, group map[string]bool) (wrong []string) {
	for _, n := range slices.Sorted(maps.Keys(scenarios)) {
		places := 0
		for _, in := range []bool{group[n], notOnOneCard[n] != "", slices.Contains(noCard, n)} {
			if in {
				places++
			}
		}
		if places != 1 {
			wrong = append(wrong, fmt.Sprintf("%s is in %d of: a group, notOnOneCard, noCard", n, places))
		}
	}
	return wrong
}

// makefileVar is the value of a variable of the Makefile (NAME := value), its
// continued lines joined.
func makefileVar(makefile, name string) (string, bool) {
	makefile = strings.ReplaceAll(strings.ReplaceAll(makefile, "\r\n", "\n"), "\\\n", " ")
	m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + ` := *(.*)$`).FindStringSubmatch(makefile)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// realCardList is a group of the Makefile's list and its stated number.
func realCardList(makefile, group string) (names []string, count int, err error) {
	name := "E2E_REAL_CARD_" + strings.ToUpper(group)
	list, ok := makefileVar(makefile, name)
	if !ok {
		return nil, 0, fmt.Errorf("the Makefile has no %s", name)
	}
	text, _ := makefileVar(makefile, name+"_COUNT")
	if count, err = strconv.Atoi(strings.TrimSpace(text)); err != nil {
		return nil, 0, fmt.Errorf("%s_COUNT: %w", name, err)
	}
	return strings.Fields(list), count, nil
}

// checkRealCardList reports what is wrong with a group: a name without a test
// in the e2e build, a name that is there twice, or another number of names.
func checkRealCardList(names []string, count int, tests map[string]bool) []string {
	var wrong []string
	seen := map[string]bool{}
	for _, n := range names {
		if !tests[n] {
			wrong = append(wrong, n+" is no test of the e2e build")
		}
		if seen[n] {
			wrong = append(wrong, n+" is there twice")
		}
		seen[n] = true
	}
	if len(names) != count || count == 0 {
		wrong = append(wrong, fmt.Sprintf("%d names, the number says %d", len(names), count))
	}
	return wrong
}

var testFunc = regexp.MustCompile(`(?m)^func (Test\w+)\(\w+ \*testing\.T\)`)

// sourcesOf are the test files of this folder, by name, that a build with the
// tags has; any takes every file.
func sourcesOf(t *testing.T, anyBuild bool, tags ...string) map[string]string {
	t.Helper()
	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("the test files of this folder: %v, %v", files, err)
	}
	sources := map[string]string{}
	for _, f := range files {
		raw, err := os.ReadFile(f) //nolint:gosec // G304: a file of this folder
		if err != nil {
			t.Fatal(err)
		}
		in := true
		for line := range strings.Lines(string(raw)) {
			if line = strings.TrimSpace(line); constraint.IsGoBuild(line) {
				expr, err := constraint.Parse(line)
				if err != nil {
					t.Fatalf("%s: %v", f, err)
				}
				in = expr.Eval(func(tag string) bool { return slices.Contains(tags, tag) })
				break
			}
		}
		if in || anyBuild {
			sources[f] = string(raw)
		}
	}
	return sources
}

// testsOf are the tests in sourcesOf.
func testsOf(t *testing.T, anyBuild bool, tags ...string) map[string]bool {
	t.Helper()
	tests := map[string]bool{}
	for _, source := range sourcesOf(t, anyBuild, tags...) {
		for _, m := range testFunc.FindAllStringSubmatch(source, -1) {
			tests[m[1]] = true
		}
	}
	return tests
}

// onRealCard is what a condition is on a real card, as far as card.real settles it.
func onRealCard(cond ast.Expr) (value, known bool) {
	switch c := cond.(type) {
	case *ast.ParenExpr:
		return onRealCard(c.X)
	case *ast.SelectorExpr:
		x, ok := c.X.(*ast.Ident)
		return true, ok && x.Name == "card" && c.Sel.Name == "real"
	case *ast.UnaryExpr:
		value, known = onRealCard(c.X)
		return !value, known && c.Op == token.NOT
	case *ast.BinaryExpr:
		for _, side := range []ast.Expr{c.X, c.Y} {
			value, known = onRealCard(side)
			if known && (c.Op == token.LAND && !value || c.Op == token.LOR && value) {
				return value, true
			}
		}
	}
	return false, false
}

// usedOnCard adds to used each name in n, without the branches that card.real
// rules out on a real card.
func usedOnCard(n ast.Node, used map[string]bool) {
	ast.Inspect(n, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			used[n.Name] = true
		case *ast.BlockStmt:
			for _, s := range n.List {
				usedOnCard(s, used)
				branch, ok := s.(*ast.IfStmt)
				if !ok || len(branch.Body.List) == 0 {
					continue
				}
				_, returns := branch.Body.List[len(branch.Body.List)-1].(*ast.ReturnStmt)
				if value, known := onRealCard(branch.Cond); known && value && returns {
					break // the rest is for the simulated driver
				}
			}
			return false
		case *ast.IfStmt:
			value, known := onRealCard(n.Cond)
			if !known {
				return true
			}
			if n.Init != nil {
				usedOnCard(n.Init, used)
			}
			usedOnCard(n.Cond, used)
			if value {
				usedOnCard(n.Body, used)
			} else if n.Else != nil {
				usedOnCard(n.Else, used)
			}
			return false
		}
		return true
	})
}

// waysTo are the ways from each root to a function of targets on a real card, by
// root: every name that a function uses counts as a call, so that it finds too
// much rather than too little.
func waysTo(t *testing.T, sources map[string]string, roots []string, targets ...string) map[string]string {
	t.Helper()
	uses := map[string]map[string]bool{}
	add := func(name string, n ast.Node) {
		if uses[name] == nil {
			uses[name] = map[string]bool{}
		}
		usedOnCard(n, uses[name])
	}
	for name, source := range sources {
		file, err := parser.ParseFile(token.NewFileSet(), name, source, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Body != nil {
					add(d.Name.Name, d.Body)
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					if v, ok := s.(*ast.ValueSpec); ok {
						for _, n := range v.Names {
							add(n.Name, v)
						}
					}
				}
			}
		}
	}
	ways := map[string]string{}
	for _, root := range roots {
		way, queue := map[string]string{root: root}, []string{root}
		for len(queue) > 0 && ways[root] == "" {
			from := queue[0]
			queue = queue[1:]
			if slices.Contains(targets, from) {
				ways[root] = way[from]
			}
			for _, to := range slices.Sorted(maps.Keys(uses[from])) {
				if uses[to] != nil && way[to] == "" {
					way[to] = way[from] + " > " + to
					queue = append(queue, to)
				}
			}
		}
	}
	return ways
}

// TestRealCardMakesNoReader: no scenario of a group, and not the start of the run,
// reaches what makes an account or gives it a right: on a real card both stop the
// scenario (noGrantOnRealCard).
func TestRealCardMakesNoReader(t *testing.T) {
	grants := []string{"serviceAccountToken", "bindClusterRole"}
	makefile, sources := readMakefile(t), sourcesOf(t, false, realCardTags...)
	roots := []string{"TestMain"}
	for _, g := range realCardGroups {
		names, _, err := realCardList(makefile, g.name)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range names {
			top, _, _ := strings.Cut(n, "/")
			roots = append(roots, top)
		}
	}
	for root, way := range waysTo(t, sources, roots, grants...) {
		t.Errorf("%s gives a right on a real card: %s", root, way)
	}
	// It sees the one that is for the simulated labs only.
	const only = "TestMetricsEndpointsRequireAuthorization"
	if waysTo(t, sources, []string{only}, grants...)[only] == "" {
		t.Errorf("%s makes its own readers and is not found: the search is broken", only)
	}
}

func TestWaysTo(t *testing.T) {
	for body, found := range map[string]bool{
		"helper()": true, "f := helper; f()": true, "x.Run(func() { helper() })": true, "table()": true,
		"if card.real { return }; helper()":            false,
		"if card.real { other() }; helper()":           true,
		"if card.real { other() } else { helper() }":   false,
		"if !card.real { helper() }":                   false,
		"if !card.real { other() } else { helper() }":  true,
		"if !card.real && other() { helper() }":        false,
		"if !card.real || other() { helper() }":        true,
		"if card.real || other() { return }; helper()": false,
		"if card.real && other() { return }; helper()": true,
		"if other() { return }; helper()":              true,
		"if a := helper(); card.real { other(a) }":     true,
		"if other() { if !card.real { helper() } }":    false,
	} {
		source := "package p\nfunc root() { " + body + " }\nfunc helper() { target() }\nfunc target() {}\nfunc other() {}\nvar table = []any{helper}\n"
		if got := waysTo(t, map[string]string{"a.go": source}, []string{"root"}, "target")["root"]; (got != "") != found {
			t.Errorf("%s: the way %q, want one: %v", body, got, found)
		}
	}
}

func readMakefile(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestRealCardListNamesTests: every name of the list is a scenario of the
// build for a real card, each group has its number of them, and none of them is also
// left out.
func TestRealCardListNamesTests(t *testing.T) {
	makefile, static := readMakefile(t), testsOf(t, false, realCardTags...)
	if len(static) < 100 {
		t.Fatalf("only %d tests found in the e2e build: the search is broken", len(static))
	}
	// The journeys are named one by one, so that each is seen to run.
	delete(static, "TestWorkflows")
	for id := range journeyTable(t) {
		static["TestWorkflows/"+id] = true
	}
	group := map[string]string{}
	for _, card := range realCardGroups {
		g := card.name
		names, count, err := realCardList(makefile, g)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range checkRealCardList(names, count, static) {
			t.Errorf("group %s: %s", g, w)
		}
		for _, n := range names {
			if group[n] != "" && inTwoGroups[n] == "" {
				t.Errorf("%s is in the groups %s and %s", n, group[n], g)
			}
			group[n] = g
			if why := notOnOneCard[n]; why != "" {
				t.Errorf("%s is in the group %s and left out (%s)", n, g, why)
			}
		}
	}
	everywhere, grouped := testsOf(t, true), map[string]bool{}
	for n := range group {
		top, _, _ := strings.Cut(n, "/")
		grouped[top] = true
	}
	// A scenario is a test that only a build with a cluster has.
	scenarios := maps.Clone(everywhere)
	for n := range testsOf(t, false) {
		delete(scenarios, n)
	}
	for _, w := range unplaced(scenarios, grouped) {
		t.Error(w)
	}
	for _, n := range noCard {
		if !scenarios[n] {
			t.Errorf("%s is in noCard and is no scenario", n)
		}
	}
	for _, n := range slices.Sorted(maps.Keys(notOnOneCard)) {
		if !everywhere[n] {
			t.Errorf("%s is left out and is no test", n)
		}
	}
}

// TestRealCardParts: the parts that a group must be seen to pass are those that its
// scenarios have in the code, each one, and every scenario of zcard_test.go with parts
// names them all.
func TestRealCardParts(t *testing.T) {
	makefile, source := readMakefile(t), sourcesOf(t, true)["zcard_test.go"]
	inCode := map[string]bool{}
	top := ""
	for line := range strings.Lines(source) {
		if m := testFunc.FindStringSubmatch(line); m != nil {
			top = m[1]
		}
		for _, m := range regexp.MustCompile(`t\.Run\("([^"]*)"`).FindAllStringSubmatch(line, -1) {
			inCode[top+"/"+m[1]] = true
		}
	}
	listed := map[string]bool{}
	for _, g := range realCardGroups {
		if _, ok := makefileVar(makefile, "E2E_REAL_CARD_"+strings.ToUpper(g.name)+"_PARTS"); !ok {
			continue
		}
		names, count, err := realCardList(makefile, g.name+"_parts")
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range checkRealCardList(names, count, inCode) {
			t.Errorf("the parts of %s: %s", g.name, w)
		}
		for _, n := range names {
			listed[n] = true
		}
	}
	for _, n := range slices.Sorted(maps.Keys(inCode)) {
		if !listed[n] {
			t.Errorf("%s is in no group's parts", n)
		}
	}
	if len(inCode) != 19 {
		t.Errorf("%d parts in the code, want 19: %v", len(inCode), slices.Sorted(maps.Keys(inCode)))
	}
}

func TestUnplaced(t *testing.T) {
	scenarios := map[string]bool{"TestNew": true, "TestChurnLimitZero": true, "TestManagedPool": true, "TestA": true}
	if got := strings.Join(unplaced(scenarios, map[string]bool{"TestA": true, "TestManagedPool": true}), "; "); got !=
		"TestManagedPool is in 2 of: a group, notOnOneCard, noCard; TestNew is in 0 of: a group, notOnOneCard, noCard" {
		t.Errorf("got %q", got)
	}
}

// TestRealCardLeftOut: what a group leaves out is a part that exists, for a
// reason the code knows, and never one the group promises. Every journey is
// promised by a group whose card can show it, or is one that no card can.
func TestRealCardLeftOut(t *testing.T) {
	makefile, journeys := readMakefile(t), journeyTable(t)
	promised := map[string]bool{}
	for _, g := range realCardGroups {
		names, _, err := realCardList(makefile, g.name)
		if err != nil {
			t.Fatal(err)
		}
		cannot := realCard(t, g.size, g.layout).journeysLeftOut()
		for _, n := range names {
			if id, ok := strings.CutPrefix(n, "TestWorkflows/"); ok {
				promised[id] = true
				if why := cannot[id]; why != "" {
					t.Errorf("group %s promises %s, which would be skipped there: %s", g.name, id, why)
				}
			}
		}
		text, _ := makefileVar(makefile, "E2E_REAL_CARD_"+strings.ToUpper(g.name)+"_LEFT_OUT")
		left := strings.Fields(text)
		for _, n := range left {
			id, journey := strings.CutPrefix(n, "TestWorkflows/")
			if slices.Contains(names, n) {
				t.Errorf("group %s promises %s and leaves it out", g.name, n)
			}
			if !journey || cannot[id] == "" {
				t.Errorf("group %s leaves out %s, and no reason is known for it on that card", g.name, n)
			}
		}
		if g.name == "journeys" {
			for id := range journeys {
				if n := "TestWorkflows/" + id; !slices.Contains(names, n) && !slices.Contains(left, n) {
					t.Errorf("group journeys neither promises %s nor leaves it out by name", id)
				}
			}
		}
	}
	for id := range journeys {
		if promised[id] == slices.Contains(journeysNowhere, id) {
			t.Errorf("journey %s: promised by a group %v, want each journey in a group or known to fit no card", id, promised[id])
		}
	}
}

func TestCheckRealCardList(t *testing.T) {
	tests := map[string]bool{"TestA": true, "TestB": true}
	for _, tt := range []struct {
		name  string
		names []string
		count int
		want  string
	}{
		{"right", []string{"TestA", "TestB"}, 2, ""},
		{"a name without a test", []string{"TestA", "TestGone"}, 2, "TestGone is no test of the e2e build"},
		{"twice", []string{"TestA", "TestA"}, 2, "TestA is there twice"},
		{"another number", []string{"TestA"}, 2, "1 names, the number says 2"},
		{"empty", nil, 0, "0 names, the number says 0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := strings.Join(checkRealCardList(tt.names, tt.count, tests), "; "); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
	names, count, err := realCardList("E2E_REAL_CARD_SMALL_COUNT := 2\r\nE2E_REAL_CARD_SMALL := \\\r\n\tTestA \\\r\n\tTestB\r\nOTHER := TestC\r\n", "small")
	if err != nil || count != 2 || !slices.Equal(names, []string{"TestA", "TestB"}) {
		t.Errorf("the list read from a Makefile: %v, %d, %v", names, count, err)
	}
}

// runScript runs hack/e2e-real-card.sh with a stand-in for go that notes its call
// and its arguments, prints output and ends with exit; changes is the value of
// changeSettingsEnv. make does not run: it asks
// the machine's own go and git when it reads the Makefile. That the recipe gives
// the script these arguments is read, not run.
func runScript(t *testing.T, changes, output string, exit int, args ...string) (out string, calls int, err error) {
	t.Helper()
	_, functions, env := shellWith(t, "cat", "tee", "tr", "sed", "mktemp", "rm")
	bash, err := exec.LookPath("bash")
	if err != nil || ofWindows(bash) {
		t.Skipf("no bash for this test on this machine (%q, %v); CI runs this on Linux", bash, err)
	}
	dir := t.TempDir()
	at := func(name string) string { return filepath.ToSlash(filepath.Join(dir, name)) }
	stub := "#!/bin/sh\n" + functions + "echo call >> \"$STUB_CALLED\"\n" +
		"while [ $# -gt 0 ] && [ \"$1\" != -run ]; do shift; done; echo \"args: $*\"; echo \"settings: $E2E_REAL_CARD\"\n" +
		"cat \"$STUB_RESULT\"\nexit " + strconv.Itoa(exit) + "\n"
	for name, text := range map[string]string{"stand-in": stub, "result": output} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o700); err != nil { //nolint:gosec // G306: the stand-in must run
			t.Fatal(err)
		}
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "hack", "e2e-real-card.sh"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, append([]string{"-c", functions + `. "$0"`, filepath.ToSlash(script), at("stand-in")}, args...)...) //nolint:gosec // G204: the script under test
	cmd.WaitDelay = 10 * time.Second
	cmd.Dir = dir
	cmd.Env = append(env, "STUB_CALLED="+at("called"), "STUB_RESULT="+at("result"), "E2E_TIMEOUT=10m", "E2E_PARALLEL=1", changeSettingsEnv+"="+changes, "TMPDIR="+filepath.ToSlash(dir), "TMP="+dir, "TEMP="+dir)
	raw, err := cmd.CombinedOutput()
	note, readErr := os.ReadFile(filepath.Join(dir, "called")) //nolint:gosec // G304: a file of this test
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatal(readErr)
	}
	return string(raw), strings.Count(string(note), "call"), err
}

// TestRealCardScript: green only when every test and part asked for passed and
// nothing else ran; and with a list that is lost or wrong go is never started, as
// an empty pattern would run the whole suite.
func TestRealCardScript(t *testing.T) {
	line := func(result, name string) string {
		return fmt.Sprintf("%s--- %s: %s (1.00s)\n", strings.Repeat("    ", strings.Count(name, "/")), result, name)
	}
	const names, left, part = "TestA TestB/one", "TestA/sub/Down", "TestA/sub/Busy"
	passed := line("PASS", "TestA") + line("PASS", "TestA/sub") + line("PASS", part) + line("PASS", "TestB") + line("PASS", "TestB/one")
	right := []string{"group", "2", names, "1", left, "1", part}
	with := func(i int, value string) []string {
		args := slices.Clone(right)
		args[i] = value
		return args
	}
	for _, tt := range []struct {
		name   string
		args   []string
		output string
		exit   int
		calls  int
		green  bool
		want   string
	}{
		{"all passed", right, passed, 0, 1, true, "e2e-real-card group: 2 of 2 scenarios passed"},
		{"its patterns", right, passed, 0, 1, true, "args: -run ^TestA$|^TestB$/^one$ -skip ^TestA$/^sub$/^Down$\nsettings: 1\n"},
		{"one skipped", right, strings.Replace(passed, "PASS: TestB/one", "SKIP: TestB/one", 1), 0, 1, false, "did not run: TestB/one"},
		{"one missing", right, strings.Replace(passed, line("PASS", "TestB/one"), "", 1), 0, 1, false, "did not run: TestB/one"},
		{"a part missing", right, strings.Replace(passed, line("PASS", part), "", 1), 0, 1, false, "did not run: " + part},
		{"a part skipped", right, passed + line("SKIP", "TestA/other"), 0, 1, false, "a part failed or was skipped"},
		{"one more than asked", right, passed + line("PASS", "TestC"), 0, 1, false, "without being asked for: TestC"},
		{"what is left out ran", right, passed + line("PASS", left), 0, 1, false, "without being asked for: " + left},
		{"none ran", right, "PASS\n", 0, 1, false, "0 of 2 scenarios passed"},
		{"go test red", right, passed, 1, 1, false, "go test was not green"},

		{"no names", with(2, ""), passed, 0, 0, false, "0 names, and the number says 2"},
		{"no names and no number", []string{"group", "0", "", "0", "", "0", ""}, passed, 0, 0, false, "is empty"},
		{"no number", with(1, ""), passed, 0, 0, false, "the number of"},
		{"a name that is a pattern", with(2, "TestA Test.*"), passed, 0, 0, false, "no name of a test"},
		{"a name that is every file", with(2, "TestA *"), passed, 0, 0, false, "no name of a test"},
		{"what is left out is lost", with(4, ""), passed, 0, 0, false, "0 names, and the number says 1"},
		{"the parts are lost", with(6, ""), passed, 0, 0, false, "0 names, and the number says 1"},
		{"asked for and left out", with(4, part), passed, 0, 0, false, "asked for and left out"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, calls, err := runScript(t, "", tt.output, tt.exit, tt.args...)
			if (err == nil) != tt.green || calls != tt.calls || !strings.Contains(out, tt.want) {
				t.Errorf("%v with go started %d times, want green %v, %d and %q in:\n%s", err, calls, tt.green, tt.calls, tt.want, out)
			}
		})
	}
}

// TestRealCardScriptChangeSettings: only the groups for it run with the right to
// change the cluster's settings, each with its own, and never without.
func TestRealCardScriptChangeSettings(t *testing.T) {
	const passed = "--- PASS: TestA (1.00s)\n"
	for _, tt := range []struct {
		group, changes string
		green          bool
	}{
		{settingsGroup, settingsGroup, true},
		{idleGroup, idleGroup, true},
		{outageGroup, outageGroup, true},
		{outageGroup, "", false},
		{outageGroup, idleGroup, false},
		{"observe", outageGroup, false},
		{settingsGroup, "", false},
		{idleGroup, "", false},
		{settingsGroup, idleGroup, false},
		{"small", settingsGroup, false},
		{"use", idleGroup, false},
		{"small", "1", false},
	} {
		t.Run(tt.group+" with "+tt.changes, func(t *testing.T) {
			out, calls, err := runScript(t, tt.changes, passed, 0, tt.group, "1", "TestA", "0", "", "0", "")
			if (err == nil) != tt.green || (calls == 1) != tt.green || !tt.green && !strings.Contains(out, changeSettingsEnv) {
				t.Errorf("%v with go started %d times, want green %v:\n%s", err, calls, tt.green, out)
			}
		})
	}
}
