package pools

import (
	"slices"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// MaintenanceSet is the set inventory.Options.Maintenance takes from a
// GPUPool's spec.maintenance; nil when empty.
func MaintenanceSet(entries []v1alpha1.CardMaintenance) map[string]time.Time {
	if len(entries) == 0 {
		return nil
	}
	set := make(map[string]time.Time, len(entries))
	for _, e := range entries {
		set[e.Card] = e.From.Time
	}
	return set
}

// MaintenanceCards returns, for each pool in names, its cards in
// maintenance (MaintenanceSet). A pool with none is absent; a GPUPool of a
// pool not in names is ignored.
func MaintenanceCards(gps []v1alpha1.GPUPool, names []string) map[string]map[string]time.Time {
	out := map[string]map[string]time.Time{}
	for _, gp := range gps {
		if len(gp.Spec.Maintenance) > 0 && slices.Contains(names, gp.Name) {
			out[gp.Name] = MaintenanceSet(gp.Spec.Maintenance)
		}
	}
	return out
}

// CardHolders returns the reservations of pool that hold a device of the
// card (Reserved, Releasing or Expired), matched by resource pool and device
// name; a whole-card reservation counts on every card it holds.
func CardHolders(card *inventory.Card, pool string, gas []v1alpha1.GPUReservation) []v1alpha1.GPUReservation {
	var out []v1alpha1.GPUReservation
	for _, ga := range gas {
		if ga.Spec.Pool != pool || !holdsDevice(&ga) {
			continue
		}
		devices := ga.Status.Devices
		if len(devices) == 0 {
			devices = []string{ga.Status.Device}
		}
		if slices.ContainsFunc(card.Members, func(m inventory.Device) bool {
			return m.Pool == ga.Status.ResourcePool && slices.Contains(devices, m.Name)
		}) {
			out = append(out, ga)
		}
	}
	return out
}

// holdsDevice reports whether the reservation holds a device: Reserved,
// Releasing or Expired, with a device published.
func holdsDevice(ga *v1alpha1.GPUReservation) bool {
	switch ga.Status.Phase {
	case v1alpha1.PhaseReserved, v1alpha1.PhaseReleasing, v1alpha1.PhaseExpired:
		return ga.Status.Device != ""
	}
	return false
}
