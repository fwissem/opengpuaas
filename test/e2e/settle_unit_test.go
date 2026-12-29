//go:build !e2e

package e2e

// Without the e2e tag only, as carderrors_unit_test.go.

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func TestSettling(t *testing.T) {
	seen := func(version string, figures bool) *v1alpha1.GPUReservation {
		ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{ResourceVersion: version}}
		if figures {
			ga.Status.Usage = &v1alpha1.GPUReservationUsage{}
		}
		return ga
	}
	before, after := seen("1", false), seen("2", true)
	for _, tc := range []struct {
		name     string
		measured bool
		polls    []*v1alpha1.GPUReservation
		want     int // the poll that settles, -1: none
	}{
		{"a version that holds", false, []*v1alpha1.GPUReservation{before, before, before, before}, 3},
		{"a write starts the count again", false, []*v1alpha1.GPUReservation{before, before, before, after, after, after, after}, 6},
		// The poller takes 10 s, the count 6 s: quiet, but a write is due.
		{"the first usage figures are still to come", true, []*v1alpha1.GPUReservation{before, before, before, before, before}, -1},
		{"after the first usage figures", true, []*v1alpha1.GPUReservation{before, before, before, before, after, after, after, after}, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, got := settling{measured: tc.measured}, -1
			for i, ga := range tc.polls {
				if s.see(ga) {
					got = i
					break
				}
			}
			if got != tc.want {
				t.Errorf("settled at poll %d, want %d", got, tc.want)
			}
		})
	}
}
