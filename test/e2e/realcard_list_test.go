//go:build !e2e

package e2e

// The list of the scenarios for one real card is in the Makefile, in groups
// (make e2e-real-card). Here make test-unit checks it without a cluster.

import (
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
)

// realCardGroups are the groups of make e2e-real-card.
var realCardGroups = []string{"small", "mixed", "recut", "whole"}

// notOnOneCard are the scenarios that use a card and are on no list, with the
// reason. The scenarios that use none run on the simulated labs only.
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

	// Not adapted yet: they read the simulated activity source, or run the
	// journeys of a browser.
	"TestUsageHistoryWritten":             "not adapted to a real activity source",
	"TestUsageHistoryGoesWithReservation": "not adapted to a real activity source",
	"TestUsageHistoryControllerRestart":   "not adapted to a real activity source",
	"TestPoolHistoryWritten":              "not adapted to a real activity source",
	"TestIdleRelease":                     "not adapted to a real activity source",
	"TestIdleReleaseOff":                  "not adapted to a real activity source",
	"TestUsageFigures":                    "not adapted to a real activity source",
	"TestIdleFlag":                        "not adapted to a real activity source",
	"TestUsageUnknown":                    "not adapted to a real activity source",
	"TestWorkflows":                       "the journeys are not adapted to one real card",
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
	group := map[string]string{}
	for _, g := range realCardGroups {
		names, count, err := realCardList(makefile, g)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range checkRealCardList(names, count, static) {
			t.Errorf("group %s: %s", g, w)
		}
		for _, n := range names {
			if group[n] != "" {
				t.Errorf("%s is in the groups %s and %s", n, group[n], g)
			}
			group[n] = g
			if why := notOnOneCard[n]; why != "" {
				t.Errorf("%s is in the group %s and left out (%s)", n, g, why)
			}
		}
	}
	everywhere := testsOf(t, true)
	for _, n := range slices.Sorted(maps.Keys(notOnOneCard)) {
		if !everywhere[n] {
			t.Errorf("%s is left out and is no test", n)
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

// TestRealCardTarget runs make e2e-real-card with a go that only prints a
// result: green when every scenario of the group passed, red otherwise.
func TestRealCardTarget(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here; CI runs this on Linux")
	}
	mk, err := exec.LookPath("make")
	if err != nil {
		t.Skip("no make here; CI runs this on Linux")
	}
	names, _, err := realCardList(readMakefile(t), "whole")
	if err != nil {
		t.Fatal(err)
	}
	line := func(result, name string) string { return fmt.Sprintf("--- %s: %s (1.00s)\n", result, name) }
	all := ""
	for _, n := range names {
		all += line("PASS", n)
	}
	for _, tt := range []struct {
		name, group, output string
		exit                int
		green               bool
		want                string
	}{
		{"all passed", "whole", all, 0, true, "3 of 3 scenarios passed"},
		{"one skipped", "whole", strings.Replace(all, "PASS: "+names[0], "SKIP: "+names[0], 1), 0, false, "did not run: " + names[0]},
		{"one missing", "whole", strings.TrimPrefix(all, line("PASS", names[0])), 0, false, "did not run: " + names[0]},
		{"none ran", "whole", "testing: warning: no tests to run\nPASS\n", 0, false, "0 of 3 scenarios passed"},
		{"a part skipped", "whole", all + "    " + line("SKIP", names[0]+"/part"), 0, false, "a part failed or was skipped"},
		{"go test red", "whole", all, 1, false, "go test was not green"},
		{"no such group", "half", all, 0, false, "usage: make e2e-real-card"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			stub := "#!/bin/sh\n[ \"$1\" = test ] || exit 0\ncat \"$STUB_OUT\"\nexit " + strconv.Itoa(tt.exit) + "\n"
			if err := os.WriteFile(filepath.Join(dir, "go"), []byte(stub), 0o700); err != nil { //nolint:gosec // G306: it must run
				t.Fatal(err)
			}
			result := filepath.Join(dir, "result")
			if err := os.WriteFile(result, []byte(tt.output), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(mk, "--no-print-directory", "-C", filepath.Join("..", ".."), "e2e-real-card", "GROUP="+tt.group, "SHELL="+filepath.ToSlash(sh)) //nolint:gosec // G204: make on this repository
			// Nothing of this run may reach the stand-in's make, nor a cluster.
			cmd.Env = append(slices.DeleteFunc(os.Environ(), func(v string) bool {
				return strings.HasPrefix(v, "MAKE") || strings.HasPrefix(v, "MFLAGS") || strings.HasPrefix(v, "E2E_") || strings.HasPrefix(v, "KUBECONFIG=")
			}), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "STUB_OUT="+filepath.ToSlash(result), "KUBECONFIG="+os.DevNull)
			out, err := cmd.CombinedOutput()
			if (err == nil) != tt.green || !strings.Contains(string(out), tt.want) {
				t.Errorf("make: %v, want green %v and %q in:\n%s", err, tt.green, tt.want, out)
			}
		})
	}
}
