package e2e

// No build tag, as carderrors_test.go: make test-unit checks settling without a
// cluster (settle_unit_test.go); the e2e build uses it in waitUnchanged.

import "github.com/fwissem/opengpuaas/api/v1alpha1"

// settledPolls is how many polls in a row must show the same version again.
const settledPolls = 3

// settling tells when the controller has stopped writing to a reservation that
// holds its device.
type settling struct {
	// measured: the controller has an activity source, so it writes the first
	// usage figures of the reservation at its next look at the source
	// (--activity-interval), which can come after settledPolls quiet polls.
	// Later figures are written only when they change or grow old.
	measured bool
	version  string
	stable   int
}

// see takes the reservation as one poll read it, and tells whether it settled.
func (s *settling) see(ga *v1alpha1.GPUReservation) bool {
	if ga.ResourceVersion != s.version {
		s.version, s.stable = ga.ResourceVersion, 0
		return false
	}
	s.stable++
	return s.stable >= settledPolls && (!s.measured || ga.Status.Usage != nil)
}
