package pools

import (
	"fmt"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// PoolSettingsLifecycle records the caller's authoritative interpretation of
// a pool's current lifecycle. It is an input to the catalog calculation, not
// an API field, stored management mode or inference from a missing object.
type PoolSettingsLifecycle string

const (
	PoolSettingsLegacy         PoolSettingsLifecycle = "Legacy"
	PoolSettingsManagedNew     PoolSettingsLifecycle = "ManagedNew"
	PoolSettingsManagedCurrent PoolSettingsLifecycle = "ManagedCurrent"
	PoolSettingsDraining       PoolSettingsLifecycle = "Draining"
	PoolSettingsDeleted        PoolSettingsLifecycle = "Deleted"
)

// EffectivePoolSpec calculates settings for the catalog without modifying the
// stored GPUPool. New managed pools use the same closed defaults as creation.
// A draining pool keeps its limits and reports disabled. A
// deleted pool's retained settings are historical only; its effective
// settings are closed and empty. The caller must establish the lifecycle
// before use, enforce the admission fence and honor Enabled even for explicit
// team grants. It must not persist this effective view back to a deleted or
// draining record. Missing or contradictory managed evidence returns closed
// settings and an error. Recreating a pool needs a separately guarded reset
// of its retained record, followed by the new managed lifecycle.
func EffectivePoolSpec(name string, existing *v1alpha1.GPUPoolSpec, lifecycle PoolSettingsLifecycle, legacyDefault bool) (v1alpha1.GPUPoolSpec, error) {
	closed, err := InitialPoolSpec(name, nil, true, legacyDefault)
	if err != nil {
		return closed, err
	}
	if existing != nil && existing.DeviceClassName != name {
		return closed, fmt.Errorf("pool settings name a different DeviceClass")
	}
	switch lifecycle {
	case PoolSettingsLegacy:
		return InitialPoolSpec(name, existing, false, legacyDefault)
	case PoolSettingsManagedNew:
		if existing != nil {
			return closed, fmt.Errorf("a new managed pool has existing settings of uncertain lifecycle")
		}
		return closed, nil
	case PoolSettingsManagedCurrent, PoolSettingsDraining:
		if existing == nil {
			return closed, fmt.Errorf("pool settings are missing for the current lifecycle")
		}
		effective := *existing.DeepCopy()
		if lifecycle == PoolSettingsDraining {
			effective.Enabled, effective.Default = new(false), new(false)
		}
		return effective, nil
	case PoolSettingsDeleted:
		return closed, nil
	default:
		return closed, fmt.Errorf("pool settings lifecycle is unknown")
	}
}
