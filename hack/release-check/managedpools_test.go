package main

import (
	"fmt"
	"os"
	"path/filepath"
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
