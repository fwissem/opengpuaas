//go:build !e2e

package e2e

// The list of the scenarios for one real card is in the Makefile, in groups
// (make e2e-real-card). Here make test-unit checks it without a cluster.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/build/constraint"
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

// realCardGroups are the groups of make e2e-real-card, each with the size it
// asks for and the cut of its card (the memory of a card that is not cut is the
// site's: the value here only says that slice and card are one).
var realCardGroups = []struct{ name, size, layout string }{
	{"small", "9728Mi", smallCut},
	{"journeys", "9728Mi", smallCut},
	{"mixed", "9728Mi", mixedCut},
	{"use", "19968Mi", mixedCut},
	{"recut", "9728Mi", smallCut},
	{"whole", "81920Mi", "81920Mi"},
}

// inTwoGroups are the scenarios that show something else on another card.
var inTwoGroups = map[string]string{
	"TestUsageHistoryWritten": "use and memory of a slice; of a whole card its power and temperature too",
}

// leftOutParts are the parts of a listed scenario that a group may leave out
// by name, with the reason; the reason of a journey is journeysLeftOut's.
var leftOutParts = map[string]string{
	"TestIdleRelease/scenarios/SourceDown": "needs the GPU exporter stopped, which the suite cannot do and undo safely",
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

// testsOf are the tests of this folder that a build with the tags has; any
// takes every file.
func testsOf(t *testing.T, anyBuild bool, tags ...string) map[string]bool {
	t.Helper()
	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("the test files of this folder: %v, %v", files, err)
	}
	tests := map[string]bool{}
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
		if !in && !anyBuild {
			continue
		}
		for _, m := range testFunc.FindAllStringSubmatch(string(raw), -1) {
			tests[m[1]] = true
		}
	}
	return tests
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
// static build, each group has its number of them, and none of them is also
// left out.
func TestRealCardListNamesTests(t *testing.T) {
	makefile, static := readMakefile(t), testsOf(t, false, "e2e")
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
			if journey && cannot[id] == "" || !journey && leftOutParts[n] == "" {
				t.Errorf("group %s leaves out %s, and no reason is known for it on that card", g.name, n)
			}
			if top, _, _ := strings.Cut(n, "/"); !journey && !slices.Contains(names, top) {
				t.Errorf("group %s leaves out %s and does not run %s", g.name, n, top)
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
	source, err := os.ReadFile("idlerelease_test.go")
	if err != nil {
		t.Fatal(err)
	}
	for n := range leftOutParts {
		// A part that was renamed would be started, and skip: red only on the card.
		if part := n[strings.LastIndex(n, "/")+1:]; !strings.Contains(string(source), `t.Run("`+part+`"`) {
			t.Errorf("%s is left out and is no part of a scenario", n)
		}
	}
	// Every part of TestIdleRelease is promised by name or left out by name.
	must, _ := makefileVar(makefile, "E2E_REAL_CARD_USE_PARTS")
	skip, _ := makefileVar(makefile, "E2E_REAL_CARD_USE_LEFT_OUT")
	named := slices.Sorted(slices.Values(append(strings.Fields(must), strings.Fields(skip)...)))
	var parts []string
	for _, m := range regexp.MustCompile(`t\.Run\("(\w+)", func\(t \*testing\.T\) \{ t\.Parallel\(\)`).FindAllStringSubmatch(string(source), -1) {
		parts = append(parts, "TestIdleRelease/scenarios/"+m[1])
	}
	if slices.Sort(parts); len(parts) != 5 || !slices.Equal(parts, named) {
		t.Errorf("TestIdleRelease has the parts %v, and the group use names %v", parts, named)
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

// targetRun is one run of make e2e-real-card with a go that only notes that it
// was called and prints a result. make sees the folders of the tools it needs and
// nothing else of this machine: no cluster, no setting, no password.
type targetRun struct {
	dir, goCommand string
	args           []string // more for make
	output         string   // what the stand-in prints
	exit           int
}

func (r targetRun) make(t *testing.T) (out string, calls int, err error) {
	t.Helper()
	tools := []string{"make", "bash", "sh", "cat", "tee", "tr", "sed", "mktemp", "rm"}
	env := shellEnv(t, tools...)
	mk, err := exec.LookPath("make")
	if err != nil {
		t.Fatal(err)
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	called := filepath.Join(r.dir, "called")
	stub := "#!/bin/sh\necho call >> \"$STUB_CALLS\"\nwhile [ $# -gt 0 ] && [ \"$1\" != -run ]; do shift; done; echo \"args: $*\"\n" +
		"echo \"settings: $E2E_REAL_CARD $KUBECONFIG ${E2E_USER_PASSWORD-none}\"\ncat \"$STUB_OUT\"\nexit " + strconv.Itoa(r.exit) + "\n"
	for name, text := range map[string]string{"stand-in": stub, "result": r.output, "not-runnable": ""} {
		if err := os.WriteFile(filepath.Join(r.dir, name), []byte(text), 0o700); err != nil { //nolint:gosec // G306: the stand-in must run
			t.Fatal(err)
		}
	}
	args := append([]string{"--no-print-directory", "-C", filepath.Join("..", ".."), "e2e-real-card", "SHELL=" + filepath.ToSlash(sh),
		"E2E_REAL_CARD_GO=" + filepath.ToSlash(cmp.Or(r.goCommand, filepath.Join(r.dir, "stand-in")))}, r.args...)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, mk, args...) //nolint:gosec // G204: make on this repository
	cmd.WaitDelay = 10 * time.Second
	cmd.Env = append(env, "STUB_OUT="+filepath.ToSlash(filepath.Join(r.dir, "result")), "STUB_CALLS="+filepath.ToSlash(called),
		"KUBECONFIG="+os.DevNull, "TMPDIR="+filepath.ToSlash(r.dir), "TMP="+r.dir, "TEMP="+r.dir)
	raw, err := cmd.CombinedOutput()
	note, readErr := os.ReadFile(called) //nolint:gosec // G304: a file of this test
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatal(readErr)
	}
	return string(raw), strings.Count(string(note), "call"), err
}

// TestRealCardTarget runs make e2e-real-card with a stand-in for go: green when
// every scenario of the group passed, red otherwise.
func TestRealCardTarget(t *testing.T) {
	t.Setenv("E2E_USER_PASSWORD", "must not get through")
	t.Setenv("E2E_TIMEOUT", "must not get through")
	makefile := readMakefile(t)
	line := func(result, name string) string {
		return fmt.Sprintf("%s--- %s: %s (1.00s)\n", strings.Repeat("    ", strings.Count(name, "/")), result, name)
	}
	passed := func(group string) (names []string, output string) {
		names, _, err := realCardList(makefile, group)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range names {
			output += line("PASS", n)
		}
		return names, output
	}
	names, all := passed("whole")
	_, use := passed("use")
	_, journeys := passed("journeys")
	journeys = line("PASS", "TestWorkflows") + journeys
	const release = "TestWorkflows/U-release"
	const idle = "TestIdleRelease/scenarios/"
	use += line("PASS", "TestIdleRelease/the_load's_image") + line("PASS", "TestIdleRelease/scenarios")
	for _, part := range []string{"Released", "CancelledOnActivity", "Lifetime", "Busy"} {
		use += line("PASS", idle+part)
	}
	for _, tt := range []struct {
		name, group, output string
		exit                int
		green               bool
		want                string
	}{
		{"all passed", "whole", all, 0, true, "5 of 5 scenarios passed"},
		{"its settings", "whole", all, 0, true, "settings: 1 " + os.DevNull + " none"},
		{"one skipped", "whole", strings.Replace(all, "PASS: "+names[0], "SKIP: "+names[0], 1), 0, false, "did not run: " + names[0]},
		{"one missing", "whole", strings.TrimPrefix(all, line("PASS", names[0])), 0, false, "did not run: " + names[0]},
		{"none ran", "whole", "testing: warning: no tests to run\nPASS\n", 0, false, "0 of 5 scenarios passed"},
		{"a part skipped", "whole", all + line("SKIP", names[0]+"/part"), 0, false, "a part failed or was skipped"},
		{"one more than asked", "whole", all + line("PASS", "TestDefaultPools"), 0, false, "without being asked for: TestDefaultPools"},
		{"the journeys", "journeys", journeys, 0, true, "left out by name: TestWorkflows/U-offline-pool"},
		{"a journey more than asked", "journeys", journeys + line("PASS", "TestWorkflows/U-new"), 0, false, "without being asked for: TestWorkflows/U-new"},
		{"a journey skipped with a reason", "journeys", strings.Replace(journeys, "PASS: "+release+" (", "SKIP: "+release+" (", 1) + "        workflows_test.go:1: journey U-release is skipped by its script: a reason\n", 0, false, "did not run: " + release + "\n"},
		{"a journey that never started", "journeys", strings.Replace(journeys, line("PASS", release), "", 1), 0, false, "did not run: " + release + "\n"},
		// The left out part is never started: a skip of it says the pattern is wrong.
		{"use", "use", use, 0, true, "args: -run ^TestUsageFigures$|^TestIdleFlag$|^TestIdleRelease$|^TestIdleReleaseOff$|^TestUsageHistoryWritten$|^TestUsageHistoryGoesWithReservation$|^TestUsageHistoryControllerRestart$|^TestWorkflows$/^U-idle-warning$|^TestWorkflows$/^U-usage-range$ -skip ^TestIdleRelease$/^scenarios$/^SourceDown$\n"},
		{"a left out part skips all the same", "use", use + line("SKIP", idle+"SourceDown"), 0, false, "a part failed or was skipped"},
		{"a left out part runs all the same", "use", use + line("PASS", idle+"SourceDown"), 0, false, "without being asked for: " + idle + "SourceDown"},
		{"a part that is gone, its test green", "use", strings.Replace(use, line("PASS", idle+"Busy"), "", 1), 0, false, "did not run: " + idle + "Busy\n"},
		{"go test red", "whole", all, 1, false, "go test was not green"},
		{"no such group", "half", all, 0, false, "usage: make e2e-real-card"},
		{"two groups", "small whole", all, 0, false, "usage: make e2e-real-card"},
		{"a command as group", `";echo ran;"`, all, 0, false, "usage: make e2e-real-card"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, calls, err := targetRun{dir: t.TempDir(), args: []string{"GROUP=" + tt.group}, output: tt.output, exit: tt.exit}.make(t)
			if (err == nil) != tt.green || !strings.Contains(out, tt.want) {
				t.Errorf("make: %v, want green %v and %q in:\n%s", err, tt.green, tt.want, out)
			}
			if want := map[bool]int{true: 0, false: 1}[strings.HasPrefix(tt.want, "usage")]; calls != want {
				t.Errorf("go was started %d times, want %d", calls, want)
			}
		})
	}
}

// TestRealCardTargetFailsClosed: with a list that is lost or wrong nothing is
// started, as an empty pattern would run the whole suite; and no other go takes
// the place of one that is not there.
func TestRealCardTargetFailsClosed(t *testing.T) {
	t.Setenv("E2E_USER_PASSWORD", "must not get through")
	for _, tt := range []struct{ name, group, settings, want string }{ // settings: separated by spaces
		{"no names", "whole", "E2E_REAL_CARD_WHOLE=", "0 names, and the number says 5"},
		{"no names and no number", "whole", "E2E_REAL_CARD_WHOLE= E2E_REAL_CARD_WHOLE_COUNT=0", "is empty"},
		{"a number that is lost", "whole", "E2E_REAL_CARD_WHOLE_COUNT=", "the number of"},
		{"a name lost", "recut", "E2E_REAL_CARD_RECUT_COUNT=2", "1 names, and the number says 2"},
		{"a name that is a pattern", "recut", "E2E_REAL_CARD_RECUT=Test.*", "no name of a test"},
		{"a name that is everything", "recut", "E2E_REAL_CARD_RECUT=*", "no name of a test"},
		{"what is left out is lost", "use", "E2E_REAL_CARD_USE_LEFT_OUT=", "0 names, and the number says 1"},
		{"left out and asked for", "use", "E2E_REAL_CARD_USE_LEFT_OUT=TestIdleFlag", "asked for and left out"},
		{"the parts are lost", "use", "E2E_REAL_CARD_USE_PARTS=", "0 names, and the number says 4"},
		{"no time", "whole", "E2E_TIMEOUT=", "E2E_TIMEOUT"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, calls, err := targetRun{dir: t.TempDir(), args: append(strings.Fields(tt.settings), "GROUP="+tt.group)}.make(t)
			if err == nil || calls != 0 || !strings.Contains(out, tt.want) {
				t.Errorf("make: %v with go started %d times, want it red, go never started and %q in:\n%s", err, calls, tt.want, out)
			}
		})
	}
	for _, command := range []string{"missing", "not-runnable"} {
		t.Run("go is "+command, func(t *testing.T) {
			dir := t.TempDir()
			out, calls, err := targetRun{dir: dir, goCommand: filepath.Join(dir, command), args: []string{"GROUP=whole"}}.make(t)
			if err == nil || calls != 0 || !strings.Contains(out, "0 of 5 scenarios passed") {
				t.Errorf("make: %v, go started %d times:\n%s", err, calls, out)
			}
		})
	}
}
