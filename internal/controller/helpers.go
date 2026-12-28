package controller

import (
	"fmt"
	"slices"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/internal/pools"
)

// DriverName returns the DRA driver a DeviceClass selects (pools.DriverName).
func DriverName(class *resourcev1.DeviceClass) string { return pools.DriverName(class) }

// CELSelector returns the CEL expression that selects a device of the given
// driver with exactly the given memory capacity. A device that publishes no
// memory (a card passed through whole to a virtual machine) is no match: without
// the presence test it would be an error, which stops the allocation of every
// claim that is judged against it. The text of a claim is claimText's.
func CELSelector(driver string, memory resource.Quantity) string {
	return fmt.Sprintf("\"memory\" in device.capacity[%q] && device.capacity[%q].memory == quantity(%q)", driver, driver, memory.String())
}

// Consumers returns the sorted names of the pods in reservedFor, leaving out
// the entries of the allocation pods, identified by their UIDs. An empty UID
// leaves out nothing: an entry is never dropped for its name.
func Consumers(reservedFor []resourcev1.ResourceClaimConsumerReference, allocationPodUIDs ...types.UID) []string {
	var names []string
	for _, ref := range reservedFor {
		if ref.APIGroup != "" || ref.Resource != "pods" {
			continue
		}
		if ref.UID != "" && slices.Contains(allocationPodUIDs, ref.UID) {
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
