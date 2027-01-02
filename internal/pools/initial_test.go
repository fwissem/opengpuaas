package pools

import (
	"encoding/json"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func TestInitialPoolSpec(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		managedNew    bool
		legacyDefault bool
		enabled       bool
		defaultPool   bool
	}{
		{"managed, legacy default on", true, true, false, false},
		{"managed, legacy default off", true, false, false, false},
		{"legacy, default on", false, true, true, true},
		{"legacy, default off", false, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := InitialPoolSpec("pool-a", nil, tc.managedNew, tc.legacyDefault)
			if err != nil {
				t.Fatal(err)
			}
			want := v1alpha1.GPUPoolSpec{DeviceClassName: "pool-a", Enabled: new(tc.enabled), Default: new(tc.defaultPool)}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("initial settings = %#v, want %#v", got, want)
			}
			// The API defaults both fields to true. A closed managed pool must
			// explicitly carry false, rather than omit either field on create.
			data, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(data, &fields); err != nil {
				t.Fatal(err)
			}
			if fields["enabled"] != tc.enabled || fields["default"] != tc.defaultPool {
				t.Fatalf("explicit bootstrap switches missing from JSON: %s", data)
			}
		})
	}
}

func TestInitialPoolSpecPreservesExisting(t *testing.T) {
	t.Parallel()
	quota := resource.MustParse("80Gi")
	limit := resource.MustParse("40Gi")
	existing := v1alpha1.GPUPoolSpec{
		DeviceClassName: "pool-a", DisplayName: "Compute", Enabled: new(true), Default: new(false),
		Level: "gold", TeamQuota: &quota, LifetimeLimit: &limit,
		Mode: v1alpha1.PoolModeSliced, WholeCardOnlyCards: []string{"gpu-0"},
	}
	before := existing.DeepCopy()
	for _, enabled := range []bool{false, true} {
		existing.Enabled = new(enabled)
		before.Enabled = new(enabled)
		for _, managed := range []bool{false, true} {
			for _, legacy := range []bool{false, true} {
				got, err := InitialPoolSpec("pool-a", &existing, managed, legacy)
				if err != nil || !reflect.DeepEqual(got, *before) {
					t.Fatalf("existing settings changed: got %#v or %v", got, err)
				}
				got.TeamQuota.Set(1)
				got.LifetimeLimit.Set(1)
				got.WholeCardOnlyCards[0] = "changed"
				if !reflect.DeepEqual(existing, *before) {
					t.Fatal("result aliases the existing settings")
				}
			}
		}
	}
}

func TestInitialPoolSpecPreservesConfiguredDefault(t *testing.T) {
	t.Parallel()
	existing := v1alpha1.GPUPoolSpec{DeviceClassName: "pool-a", Enabled: new(true), Default: new(true)}
	got, err := InitialPoolSpec("pool-a", &existing, true, false)
	if err != nil || !reflect.DeepEqual(got, existing) {
		t.Fatalf("configured default pool changed: %#v, %v", got, err)
	}
}

func TestInitialPoolSpecRejectsWrongIdentity(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"", "UpperCase", "pool/a"} {
		if _, err := InitialPoolSpec(name, nil, true, true); err == nil {
			t.Errorf("invalid class name %q accepted", name)
		}
	}
	other := v1alpha1.GPUPoolSpec{DeviceClassName: "pool-ab", Enabled: new(true), Default: new(false)}
	if _, err := InitialPoolSpec("pool-a", &other, true, true); err == nil {
		t.Fatal("another pool's settings accepted")
	}
}
