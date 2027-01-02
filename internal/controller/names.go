package controller

import "github.com/fwissem/opengpuaas/internal/reservation"

const (
	maxNameLength = reservation.MaxNameLength
	namePrefix    = reservation.NamePrefix
)

// ClaimName is the name of the ResourceClaim of the named assignment.
func ClaimName(assignment string) string {
	return reservation.ClaimName(assignment)
}

// AllocationPodName is the name of the short-lived pod that makes the
// scheduler allocate the claim of the named assignment.
func AllocationPodName(assignment string) string {
	return reservation.BoundedName(namePrefix+assignment, "-alloc")
}

// assignmentLabelValue is the value of LabelAssignment for the named
// assignment. Assignment names may be longer than a label value allows.
func assignmentLabelValue(assignment string) string {
	return reservation.BoundedName(assignment, "")
}
