package main

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// managedPoolsMaxAge is how long a result counts: the clusters change too.
const managedPoolsMaxAge = 14 * 24 * time.Hour

// managedPoolsTests is how many tests hack/e2e-managedpool.sh lists.
const managedPoolsTests = 4

var (
	imageDigestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// clusterUIDRe is the one spelling in which Kubernetes gives a UID.
	clusterUIDRe = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

// managedPoolsResult is the file hack/e2e-managedpool.sh writes after a run
// that passed as a whole, on one cluster.
type managedPoolsResult struct {
	Tree     string    `json:"tree"`
	Image    string    `json:"image"`
	Cluster  string    `json:"cluster"`
	Finished time.Time `json:"finished"`
	Result   string    `json:"result"`
}

// checkManagedPools fails unless files, a comma-separated list, are the results
// of two clusters on which the end-to-end test of the managed pools passed, not
// long ago, for the gated tree and the image to release. No other gate runs it.
// The files are the caller's word, as the gated tree is.
func checkManagedPools(now time.Time, files, image, gated string) []string {
	var paths []string
	if files != "" {
		paths = strings.Split(files, ",")
	}
	switch {
	case slices.ContainsFunc(paths, func(p string) bool { return strings.TrimSpace(p) == "" }):
		return []string{fmt.Sprintf("managed pools: MANAGEDPOOL_RESULTS %q has a blank entry", files)}
	case len(paths) != 2:
		return []string{fmt.Sprintf("managed pools: want the results of 2 clusters, got %d (MANAGEDPOOL_RESULTS=<file>,<file> of make e2e-managedpool)", len(paths))}
	case !imageDigestRe.MatchString(image):
		return []string{fmt.Sprintf("managed pools: RELEASE_IMAGE %q is not an image digest (sha256:...)", image)}
	}
	var problems []string
	var clusters []string
	for _, path := range paths {
		var r managedPoolsResult
		b, err := os.ReadFile(path) //nolint:gosec // G304: the file the person who releases names, on their own machine
		if err == nil {
			err = json.Unmarshal(b, &r)
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("managed pools: cannot read the result %s: %v", path, err))
			continue
		}
		clusters = append(clusters, r.Cluster)
		for _, p := range r.problems(now, image, gated) {
			problems = append(problems, fmt.Sprintf("managed pools: the result %s %s", path, p))
		}
	}
	if len(clusters) == 2 && clusters[0] == clusters[1] {
		problems = append(problems, "managed pools: both results are of the same cluster")
	}
	return problems
}

// problems says why the result does not count for this tree and image.
func (r managedPoolsResult) problems(now time.Time, image, gated string) []string {
	var problems []string
	if want := fmt.Sprintf("managed pools: %[1]d of %[1]d expected tests passed, 0 failed, 0 skipped", managedPoolsTests); r.Result != want {
		problems = append(problems, fmt.Sprintf("is not a whole pass: %q, want %q", r.Result, want))
	}
	if r.Tree == "" || r.Tree != gated {
		problems = append(problems, fmt.Sprintf("is of the tree %s, not of the gated tree %s", r.Tree, gated))
	}
	if r.Image != image {
		problems = append(problems, fmt.Sprintf("ran on the image %s, not on the image to release %s", r.Image, image))
	}
	if !clusterUIDRe.MatchString(r.Cluster) {
		problems = append(problems, fmt.Sprintf("names no cluster by its UID: %q", r.Cluster))
	}
	switch age := now.Sub(r.Finished); {
	case age > managedPoolsMaxAge:
		problems = append(problems, fmt.Sprintf("is older than 14 days (%s)", r.Finished.Format(time.RFC3339)))
	case age < -5*time.Minute:
		problems = append(problems, fmt.Sprintf("has a time in the future (%s)", r.Finished.Format(time.RFC3339)))
	}
	return problems
}
