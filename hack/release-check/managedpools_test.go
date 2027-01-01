package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	releaseImage = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	otherImage   = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	clusterOne   = "0a000000-0000-4000-8000-000000000001"
	clusterTwo   = "0a000000-0000-4000-8000-000000000002"
	allPassed    = "managed pools: 4 of 4 expected tests passed, 0 failed, 0 skipped"
)

// record is a result file as hack/e2e-managedpool.sh writes it.
func record(tree, image, cluster string, finished time.Time, result string) string {
	return fmt.Sprintf(`{"tree":%q,"image":%q,"cluster":%q,"finished":%q,"result":%q}`+"\n",
		tree, image, cluster, finished.UTC().Format(time.RFC3339), result)
}

// writeResults writes one file for each body and returns their paths as
// MANAGEDPOOL_RESULTS names them.
func writeResults(t *testing.T, bodies ...string) string {
	t.Helper()
	dir := t.TempDir()
	var paths []string
	for i, body := range bodies {
		p := filepath.Join(dir, fmt.Sprintf("lab%d.json", i+1))
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	return strings.Join(paths, ",")
}

func TestCheckManagedPools(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	hourAgo := now.Add(-time.Hour)
	one := record(devTree, releaseImage, clusterOne, hourAgo, allPassed)
	two := record(devTree, releaseImage, clusterTwo, hourAgo, allPassed)
	// second is the second cluster's record with one thing wrong.
	second := func(tree, image string, finished time.Time, result string) []string {
		return []string{one, record(tree, image, clusterTwo, finished, result)}
	}
	ofCluster := func(uid string) []string {
		return []string{one, record(devTree, releaseImage, uid, hourAgo, allPassed)}
	}
	tests := []struct {
		name   string
		bodies []string
		image  string
		want   string // empty: no problem
	}{
		{name: "both clusters passed", bodies: []string{one, two}, image: releaseImage},
		{name: "no result", image: releaseImage, want: "want the results of 2 clusters, got 0"},
		{name: "one cluster only", bodies: []string{one}, image: releaseImage, want: "want the results of 2 clusters, got 1"},
		{name: "the same cluster twice", bodies: []string{one, one}, image: releaseImage, want: "both results are of the same cluster"},
		{name: "no image to release", bodies: []string{one, two}, want: `RELEASE_IMAGE "" is not an image digest`},
		{name: "a tag is not an image digest", bodies: []string{one, two}, image: "v0.3.0", want: `RELEASE_IMAGE "v0.3.0" is not an image digest`},
		{name: "another image", bodies: second(devTree, otherImage, hourAgo, allPassed), image: releaseImage, want: "ran on the image " + otherImage},
		{name: "another tree", bodies: second(oldSHA, releaseImage, hourAgo, allPassed), image: releaseImage, want: "is of the tree " + oldSHA},
		{name: "too old", bodies: second(devTree, releaseImage, now.Add(-15*24*time.Hour), allPassed), image: releaseImage, want: "older than 14 days"},
		{name: "from the future", bodies: second(devTree, releaseImage, now.Add(time.Hour), allPassed), image: releaseImage, want: "in the future"},
		{
			name: "one test did not run", image: releaseImage, want: "is not a whole pass",
			bodies: second(devTree, releaseImage, hourAgo, "managed pools: 3 of 4 expected tests passed, 0 failed, 0 skipped"),
		},
		{
			name: "nothing ran", image: releaseImage, want: "is not a whole pass",
			bodies: second(devTree, releaseImage, hourAgo, "managed pools: 0 of 0 expected tests passed, 0 failed, 0 skipped"),
		},
		{
			name: "a test failed", image: releaseImage, want: "is not a whole pass",
			bodies: second(devTree, releaseImage, hourAgo, "managed pools: 4 of 4 expected tests passed, 1 failed, 0 skipped"),
		},
		{
			name: "a test was skipped", image: releaseImage, want: "is not a whole pass",
			bodies: second(devTree, releaseImage, hourAgo, "managed pools: 4 of 4 expected tests passed, 0 failed, 1 skipped"),
		},
		{
			name: "one test of one", image: releaseImage, want: "is not a whole pass",
			bodies: second(devTree, releaseImage, hourAgo, "managed pools: 1 of 1 expected tests passed, 0 failed, 0 skipped"),
		},
		{
			name: "one test fewer than the list", image: releaseImage, want: "is not a whole pass",
			bodies: second(devTree, releaseImage, hourAgo, "managed pools: 3 of 3 expected tests passed, 0 failed, 0 skipped"),
		},
		{
			name: "one test more than the list", image: releaseImage, want: "is not a whole pass",
			bodies: second(devTree, releaseImage, hourAgo, "managed pools: 5 of 5 expected tests passed, 0 failed, 0 skipped"),
		},
		{name: "a blank cluster", bodies: ofCluster(" "), image: releaseImage, want: "names no cluster"},
		{name: "a malformed cluster", bodies: ofCluster("lab-two"), image: releaseImage, want: "names no cluster"},
		{name: "the first cluster in capitals", bodies: ofCluster(strings.ToUpper(clusterOne)), image: releaseImage, want: "names no cluster"},
		{name: "the first cluster and a space", bodies: ofCluster(clusterOne + " "), image: releaseImage, want: "names no cluster"},
		{name: "the first cluster and a line end", bodies: ofCluster(clusterOne + "\n"), image: releaseImage, want: "names no cluster"},
		{name: "the first cluster without separators", bodies: ofCluster(strings.ReplaceAll(clusterOne, "-", "")), image: releaseImage, want: "names no cluster"},
		{name: "separators at other places", bodies: ofCluster("0a0000000-000-4000-8000-000000000001"), image: releaseImage, want: "names no cluster"},
		{name: "separators only", bodies: ofCluster(strings.Repeat("-", 36)), image: releaseImage, want: "names no cluster"},
		{name: "an empty file", bodies: []string{one, ""}, image: releaseImage, want: "cannot read"},
		{name: "a cut file", bodies: []string{one, two[:60]}, image: releaseImage, want: "cannot read"},
		{name: "no cluster", bodies: []string{one, record(devTree, releaseImage, "", hourAgo, allPassed)}, image: releaseImage, want: "names no cluster"},
		{name: "no time", bodies: []string{one, strings.Replace(two, "finished", "ended", 1)}, image: releaseImage, want: "older than 14 days"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := checkManagedPools(now, writeResults(t, tt.bodies...), tt.image, devTree)
			if tt.want == "" {
				if len(got) != 0 {
					t.Errorf("want no problems, got %v", got)
				}
				return
			}
			if len(got) != 1 || !strings.HasPrefix(got[0], "managed pools: ") {
				t.Errorf("want one problem that begins with \"managed pools: \", got %v", got)
			}
			assertContains(t, got, []string{tt.want})
		})
	}
}

func TestCheckManagedPoolsMissingFile(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "none.json")
	got := checkManagedPools(time.Now(), missing+","+missing, releaseImage, devTree)
	assertContains(t, got, []string{"none.json"})
}

// Without a gated tree a record without a tree must not match it.
func TestCheckManagedPoolsWithoutATree(t *testing.T) {
	t.Parallel()
	now := time.Now()
	files := writeResults(t, record("", releaseImage, clusterOne, now, allPassed), record("", releaseImage, clusterTwo, now, allPassed))
	assertContains(t, checkManagedPools(now, files, releaseImage, ""), []string{"is of the tree"})
}

func TestCheckManagedPoolsBlankEntries(t *testing.T) {
	t.Parallel()
	now := time.Now()
	files := writeResults(t, record(devTree, releaseImage, clusterOne, now, allPassed), record(devTree, releaseImage, clusterTwo, now, allPassed))
	if got := checkManagedPools(now, files, releaseImage, devTree); len(got) != 0 {
		t.Fatalf("want no problems without a blank entry, got %v", got)
	}
	for _, list := range []string{files + ",", "," + files, strings.Replace(files, ",", ",,", 1), strings.Replace(files, ",", ", ,", 1), ",", " "} {
		got := checkManagedPools(now, list, releaseImage, devTree)
		if len(got) != 1 || !strings.Contains(got[0], "blank entry") {
			t.Errorf("%q: want one problem about a blank entry, got %v", list, got)
		}
	}
}

// The script looks for the policy parameters where the suite changes them.
func TestManagedPoolsNamespaceIsTheSuites(t *testing.T) {
	t.Parallel()
	named := func(path, pattern string) string {
		b, err := os.ReadFile(filepath.Join("..", filepath.FromSlash(path)))
		if err != nil {
			t.Fatal(err)
		}
		found := regexp.MustCompile(pattern).FindAllStringSubmatch(string(b), -1)
		if len(found) != 1 {
			t.Fatalf("%s names the namespace %d times, want once", path, len(found))
		}
		return found[0][1]
	}
	script := named("e2e-managedpool.sh", `(?m)^namespace=(\S+)$`)
	suite := named("../test/e2e/policies_test.go", `(?m)^\s*policyNamespace\s*=\s*"([^"]+)"`)
	if script != suite {
		t.Errorf("the script looks in the namespace %q, the suite uses %q", script, suite)
	}
}

// The number of tests a whole pass has is that of the list in the script.
func TestManagedPoolsTestsIsTheScriptsList(t *testing.T) {
	t.Parallel()
	script, err := os.ReadFile(filepath.Join("..", "e2e-managedpool.sh"))
	if err != nil {
		t.Fatal(err)
	}
	_, list, begins := strings.Cut(string(script), "\nexpected=\"")
	list, _, ends := strings.Cut(list, "\"\n")
	if !begins || !ends {
		t.Fatal("no list of the expected tests in hack/e2e-managedpool.sh")
	}
	if n := len(strings.Split(list, "\n")); n != managedPoolsTests {
		t.Errorf("the script expects %d tests, the release check %d", n, managedPoolsTests)
	}
}
