package pools

import (
	"fmt"
	"slices"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// ReasonUnprotectedDeviceClasses: there is a way around the pools, for a managed
// pool the answer of PoolBypass.
const ReasonUnprotectedDeviceClasses = "UnprotectedDeviceClasses"

// BypassInput is what PoolBypass judges.
type BypassInput struct {
	// Driver publishes the cards of the pool.
	Driver string
	// Classes are all DeviceClasses.
	Classes []resourcev1.DeviceClass
	// Pools are the names of all pools, made by hand and managed, those being
	// removed included: nobody but the controller can claim through them.
	Pools []string
	// Protected and Acknowledged are the lists of the OpenGPUaaS.
	Protected, Acknowledged []string
	// Claims are all ResourceClaims.
	Claims []resourcev1.ResourceClaim
}

// SetInstall fills Protected and Acknowledged. A class counts as protected only
// when the policies have it already.
func (in *BypassInput) SetInstall(cr *v1alpha1.OpenGPUaaS) {
	if cr == nil {
		return
	}
	in.Acknowledged = cr.Spec.AcknowledgedDeviceClasses
	if carried := cr.Status.PolicySettings; carried != nil {
		in.Protected = slices.DeleteFunc(slices.Clone(cr.Spec.ProtectedDeviceClasses), func(name string) bool { return !slices.Contains(carried.ProtectedDeviceClasses, name) })
	}
}

// PoolBypass says, for an administrator, how somebody could get a card of a
// managed pool without a reservation; empty: in no way. First a DeviceClass
// that nothing protects, by the rule of the pools made by hand
// (Bypassing); then a claim from before the protection, through a class
// that is protected now, whether it has its card or not.
func PoolBypass(in BypassInput) string {
	open, _, _ := Partition(Bypassing(in.Classes, in.Pools, in.Protected, []string{in.Driver}), in.Acknowledged)
	switch names := Classes(open); len(names) {
	case 0:
	case 1:
		return "The DeviceClass " + names[0] + " can give the cards of this pool without a reservation. Add it to protectedDeviceClasses in the installation, or remove it."
	default:
		return "The DeviceClasses " + strings.Join(names, ", ") + " can give the cards of this pool without a reservation. Add them to protectedDeviceClasses in the installation, or remove them."
	}
	// A protected class that is not there may come back, so it counts; only a
	// class that selects another driver proves that it gives no such card.
	reach := slices.DeleteFunc(slices.Clone(in.Protected), func(name string) bool {
		i := slices.IndexFunc(in.Classes, func(c resourcev1.DeviceClass) bool { return c.Name == name })
		return i >= 0 && slices.ContainsFunc(Pins(&in.Classes[i]), func(d string) bool { return d != in.Driver })
	})
	var through []string
	count := 0
	for i := range in.Claims {
		devices := &in.Claims[i].Spec.Devices
		if monitorsOnly(devices) {
			continue
		}
		found := false
		for _, class := range requestedClasses(devices) {
			if slices.Contains(reach, class) {
				found = true
				through = append(through, class)
			}
		}
		if found {
			count++
		}
	}
	if count == 0 {
		return ""
	}
	slices.Sort(through)
	names := strings.Join(slices.Compact(through), ", ")
	return CountText(count, "claim through "+names+" can take cards of this pool: an administrator must delete it.",
		"claims through "+names+" can take cards of this pool: an administrator must delete them.")
}

// monitorsOnly tells whether a claim only watches cards that others have: the
// shape that gpu-claim-write-protection lets through (decision 48).
func monitorsOnly(devices *resourcev1.DeviceClaim) bool {
	return len(devices.Config) == 0 && len(devices.Constraints) == 0 &&
		!slices.ContainsFunc(devices.Requests, func(r resourcev1.DeviceRequest) bool {
			return r.Exactly == nil || r.Exactly.AdminAccess == nil || !*r.Exactly.AdminAccess
		})
}

// requestedClasses are the DeviceClasses a claim names, exactly or as an
// alternative.
func requestedClasses(devices *resourcev1.DeviceClaim) []string {
	var names []string
	for _, r := range devices.Requests {
		if r.Exactly != nil {
			names = append(names, r.Exactly.DeviceClassName)
		}
		for _, s := range r.FirstAvailable {
			names = append(names, s.DeviceClassName)
		}
	}
	return names
}

// CountText is the number with the words for one or for many.
func CountText(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
