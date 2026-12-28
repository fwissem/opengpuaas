package pools

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func TestEffectivePoolSpecLifecycle(t *testing.T) {
	t.Parallel()
	quota := resource.MustParse("80Gi")
	limit := resource.MustParse("40Gi")
	existing := v1alpha1.GPUPoolSpec{
		DeviceClassName: "pool-a", Enabled: new(true), Default: new(true), DisplayName: "Compute",
		TeamQuota: &quota, LifetimeLimit: &limit, WholeCardOnlyCards: []string{"gpu-0"},
	}
	original := existing.DeepCopy()
	closed := v1alpha1.GPUPoolSpec{DeviceClassName: "pool-a", Enabled: new(false), Default: new(false)}
	legacy := v1alpha1.GPUPoolSpec{DeviceClassName: "pool-a", Enabled: new(true), Default: new(true)}
	draining := *existing.DeepCopy()
	draining.Enabled, draining.Default = new(false), new(false)
	for _, tc := range []struct {
		name          string
		lifecycle     PoolSettingsLifecycle
		stored        *v1alpha1.GPUPoolSpec
		legacyDefault bool
		want          v1alpha1.GPUPoolSpec
		wantError     bool
	}{
		{"legacy absent default on", PoolSettingsLegacy, nil, true, legacy, false},
		{"legacy absent default off", PoolSettingsLegacy, nil, false, v1alpha1.GPUPoolSpec{DeviceClassName: "pool-a", Enabled: new(true), Default: new(false)}, false},
		{"legacy configured", PoolSettingsLegacy, &existing, false, existing, false},
		{"managed new default on", PoolSettingsManagedNew, nil, true, closed, false},
		{"managed new default off", PoolSettingsManagedNew, nil, false, closed, false},
		{"managed new ambiguous existing object", PoolSettingsManagedNew, &existing, true, closed, true},
		{"managed current", PoolSettingsManagedCurrent, &existing, false, existing, false},
		{"managed current missing", PoolSettingsManagedCurrent, nil, true, closed, true},
		{"draining keeps settings but closes", PoolSettingsDraining, &existing, true, draining, false},
		{"draining missing", PoolSettingsDraining, nil, true, closed, true},
		{"deleted retained record", PoolSettingsDeleted, &existing, true, closed, false},
		{"deleted absent", PoolSettingsDeleted, nil, true, closed, false},
		{"unknown lifecycle", "", &existing, true, closed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EffectivePoolSpec("pool-a", tc.stored, tc.lifecycle, tc.legacyDefault)
			if (err != nil) != tc.wantError || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("effective settings %#v, error %v, want %#v, error %v", got, err, tc.want, tc.wantError)
			}
			if got.TeamQuota != nil {
				got.TeamQuota.Set(1)
				got.LifetimeLimit.Set(1)
				got.WholeCardOnlyCards[0] = "changed"
			}
			if !reflect.DeepEqual(existing, *original) {
				t.Fatal("effective settings changed the stored object")
			}
		})
	}
}

func TestEffectivePoolSpecRejectsIdentityAndPreservesCurrentSettings(t *testing.T) {
	t.Parallel()
	other := v1alpha1.GPUPoolSpec{DeviceClassName: "pool-ab", Enabled: new(true), Default: new(true)}
	for _, lifecycle := range []PoolSettingsLifecycle{PoolSettingsLegacy, PoolSettingsManagedNew, PoolSettingsManagedCurrent, PoolSettingsDraining, PoolSettingsDeleted} {
		if got, err := EffectivePoolSpec("pool-a", &other, lifecycle, true); err == nil || got.SwitchedOn(false) || got.OpenToEveryTeam(false) {
			t.Errorf("different identity accepted for %q: %#v, %v", lifecycle, got, err)
		}
	}
	if got, err := EffectivePoolSpec("", nil, PoolSettingsLegacy, true); err == nil || got.SwitchedOn(false) || got.OpenToEveryTeam(false) {
		t.Errorf("invalid name accepted: %#v, %v", got, err)
	}
	configured := v1alpha1.GPUPoolSpec{DeviceClassName: "pool-a", Enabled: new(false), Default: new(true), DisplayName: "Closed compute"}
	got, err := EffectivePoolSpec("pool-a", &configured, PoolSettingsManagedCurrent, false)
	if err != nil || !reflect.DeepEqual(got, configured) {
		t.Fatalf("configured closed pool changed: %#v, %v", got, err)
	}
}
