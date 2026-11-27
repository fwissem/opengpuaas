package controller

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
)

// driverSelector matches `device.driver == "<x>"` or `device.driver == '<x>'`
// inside a CEL expression. The regexp is never modified after compilation.
var driverSelector = regexp.MustCompile(`(?:^|[^\w.])device\.driver\s*==\s*(?:"([^"\\]+)"|'([^'\\]+)')`)

// DriverName returns the DRA driver a DeviceClass selects. It is read from the
// first CEL selector that compares device.driver with a string literal; when
// there is none, the class name is used (the simulated and the NVIDIA drivers
// use the same string for both).
func DriverName(class *resourcev1.DeviceClass) string {
	for _, sel := range class.Spec.Selectors {
		if sel.CEL == nil {
			continue
		}
		if m := driverSelector.FindStringSubmatch(sel.CEL.Expression); m != nil {
			if m[1] != "" {
				return m[1]
			}
			return m[2]
		}
	}
	return class.Name
}

// CELSelector returns the CEL expression that selects a device of the given
// driver with exactly the given memory capacity.
func CELSelector(driver string, memory resource.Quantity) string {
	return fmt.Sprintf("device.capacity[%q].memory == quantity(%q)", driver, memory.String())
}

// ValidateDuration checks that an assignment's duration is positive and not
// longer than the maximum.
func ValidateDuration(d, maxDuration time.Duration) error {
	switch {
	case d <= 0:
		return errors.New("duration must be positive")
	case d > maxDuration:
		return fmt.Errorf("duration %s exceeds the maximum of %s", d, maxDuration)
	}
	return nil
}

// ExpiresAt is when an assignment created at created with duration d ends.
// It is never later than created + maxDuration, whatever the spec says.
func ExpiresAt(created time.Time, d, maxDuration time.Duration) time.Time {
	return created.Add(min(d, maxDuration))
}

// Consumers returns the sorted names of the pods in reservedFor, leaving out
// the entry of the allocation pod, identified by its UID. An empty
// allocationPodUID leaves out nothing: an entry is never dropped for its name.
func Consumers(reservedFor []resourcev1.ResourceClaimConsumerReference, allocationPodUID types.UID) []string {
	var names []string
	for _, ref := range reservedFor {
		if ref.APIGroup != "" || ref.Resource != "pods" {
			continue
		}
		if allocationPodUID != "" && ref.UID == allocationPodUID {
			continue
		}
		names = append(names, ref.Name)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// reservationIndex returns the index of the entry with the given UID in
// reservedFor, or -1.
func reservationIndex(reservedFor []resourcev1.ResourceClaimConsumerReference, uid types.UID) int {
	return slices.IndexFunc(reservedFor, func(ref resourcev1.ResourceClaimConsumerReference) bool {
		return ref.UID == uid
	})
}
