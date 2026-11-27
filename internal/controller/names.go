package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// maxNameLength bounds the names and label values the controller derives. It
// is the limit of a DNS label and of a label value.
const maxNameLength = 63

// namePrefix starts the name of every object the controller creates.
const namePrefix = "gpua-"

// boundedName returns base+suffix when it fits in maxNameLength. Otherwise it
// truncates base and appends a hash of the full base, so that two long names
// with a common prefix still map to different results.
func boundedName(base, suffix string) string {
	if len(base)+len(suffix) <= maxNameLength {
		return base + suffix
	}
	sum := sha256.Sum256([]byte(base))
	hash := hex.EncodeToString(sum[:])[:8]
	keep := maxNameLength - len(suffix) - len(hash) - 1
	return strings.TrimRight(base[:keep], "-.") + "-" + hash + suffix
}

// ClaimName is the name of the ResourceClaim of the named assignment.
func ClaimName(assignment string) string {
	return boundedName(namePrefix+assignment, "")
}

// AllocationPodName is the name of the short-lived pod that makes the
// scheduler allocate the claim of the named assignment.
func AllocationPodName(assignment string) string {
	return boundedName(namePrefix+assignment, "-alloc")
}

// assignmentLabelValue is the value of LabelAssignment for the named
// assignment. Assignment names may be longer than a label value allows.
func assignmentLabelValue(assignment string) string {
	return boundedName(assignment, "")
}
