package pools

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

const managedPool = "managed.example.com"

// managedOptions are the settings most in favour of an open pool.
var managedOptions = CatalogOptions{NewPoolsDefault: true, Levels: teams.Levels{"bronze", "gold"}, Managed: []string{managedPool}}

// freeOfCharge is a price of 0 in force since year 1.
var freeOfCharge = []v1alpha1.AppliedPriceWeight{{PriceWeight: v1alpha1.PriceWeight{CostPerGBHour: "0", CostPerCardHour: "0"}}}

func managedAccess(t *testing.T, objs []v1alpha1.GPUPool, access v1alpha1.PoolAccess, rank int) (Pool, Access) {
	t.Helper()
	p, ok := NewCatalog([]string{managedPool}, objs, nil, managedOptions).Pool(managedPool)
	if !ok {
		t.Fatal("the pool is not in the catalog")
	}
	policy := teams.Policy{Enabled: true, Pools: map[string]teams.PoolPolicy{managedPool: {Access: access}}}
	return p, ForTeam(p, policy, rank)
}

// TestManagedPoolWithoutSettings: a managed pool whose settings are missing,
// or are those of another class, is closed to every team whatever
// newPoolsDefault says, also to a team its administrator granted already.
func TestManagedPoolWithoutSettings(t *testing.T) {
	other := obj(managedPool, "Other", true)
	other.Spec.DeviceClassName, other.Spec.Default = "other.example.com", new(true)
	for name, objs := range map[string][]v1alpha1.GPUPool{
		"missing":                   nil,
		"only another pool's":       {obj("gpu-a.example.com", "A", true)},
		"settings of another class": {other},
	} {
		for access, why := range map[v1alpha1.PoolAccess]string{
			"":                     v1alpha1.UsageAccessNotGranted,
			v1alpha1.PoolAccessOn:  v1alpha1.UsageAccessNotGranted,
			v1alpha1.PoolAccessOff: v1alpha1.UsageAccessSwitchedOff,
		} {
			t.Run(fmt.Sprintf("%s, access %q", name, access), func(t *testing.T) {
				p, a := managedAccess(t, objs, access, AnyLevel)
				if p.Enabled || p.Default {
					t.Errorf("enabled %v, default %v; want both false", p.Enabled, p.Default)
				}
				if a.Open || a.Why != why {
					t.Errorf("access %+v, want closed because %s", a, why)
				}
			})
		}
	}
}

// TestManagedPoolGitOrder: the class (the managed list), the settings and the
// team file arrive in every order; no step opens the pool before all three
// are there, and every order ends the same.
func TestManagedPoolGitOrder(t *testing.T) {
	const class, settings, team = 0, 1, 2
	for _, order := range [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		var there [3]bool
		for _, step := range order {
			there[step] = true
			var listed []string // the operator lists a pool once its class is accepted
			var objs []v1alpha1.GPUPool
			var gts []v1alpha1.GPUTeam
			if there[class] {
				listed = []string{managedPool}
			}
			if there[settings] {
				objs = []v1alpha1.GPUPool{obj(managedPool, "Managed", true)}
			}
			if there[team] {
				gts = []v1alpha1.GPUTeam{{Spec: v1alpha1.GPUTeamSpec{Team: "a", Enabled: true,
					Pools: []v1alpha1.TeamPool{{Pool: managedPool, Access: v1alpha1.PoolAccessOn}}}}}
			}
			open := false
			for _, a := range NewCatalog(listed, objs, nil, managedOptions).TeamPools(teams.Lookup(gts, "a"), AnyLevel) {
				open = open || a.Open
			}
			if want := there[class] && there[settings] && there[team]; open != want {
				t.Errorf("order %v, class %v, settings %v, team %v: open %v, want %v", order, there[class], there[settings], there[team], open, want)
			}
		}
	}
}

// TestManagedPoolSettingsAreRead: with its settings a managed pool is read as
// any other pool, limits, level and mode included.
func TestManagedPoolSettingsAreRead(t *testing.T) {
	q := resource.MustParse("40Gi")
	gp := obj(managedPool, "Managed", true)
	gp.Spec.TeamQuota, gp.Spec.LifetimeLimit, gp.Spec.Level, gp.Spec.Mode = &q, &q, "gold", v1alpha1.PoolModeWholeCard
	gp.Status.AppliedPricing = freeOfCharge
	unmanaged, ready := managedOptions, managedOptions
	unmanaged.Managed = nil
	ready.Classes, ready.At = map[string]ClassState{managedPool: {Ready: true}}, time.Now()
	for _, def := range []bool{false, true} {
		gp.Spec.Default = new(def)
		got := NewCatalog([]string{managedPool}, []v1alpha1.GPUPool{gp}, nil, ready)
		want := NewCatalog([]string{managedPool}, []v1alpha1.GPUPool{gp}, nil, unmanaged)
		want.pools[0].Managed, want.pools[0].Price.Now = true, true // the one difference
		if !reflect.DeepEqual(got, want) {
			t.Errorf("default %v: managed %+v, want as unmanaged %+v", def, got, want)
		}
	}
}

// ruleOfToday is the access rule as it was before managed pools, kept here to
// compare with: the settings, or enabled and newPoolsDefault when missing.
func ruleOfToday(gp *v1alpha1.GPUPool, o CatalogOptions, access v1alpha1.PoolAccess, rank int) (enabled, open bool, why string) {
	spec := v1alpha1.GPUPoolSpec{Enabled: new(true), Default: new(o.NewPoolsDefault)}
	if gp != nil {
		spec = gp.Spec
	}
	level := slices.Index(o.Levels, spec.Level)
	switch {
	case rank < 0:
		return spec.SwitchedOn(false), false, v1alpha1.UsageAccessNoLevel
	case access == v1alpha1.PoolAccessOff:
		return spec.SwitchedOn(false), false, v1alpha1.UsageAccessSwitchedOff
	case access == v1alpha1.PoolAccessOn:
		return spec.SwitchedOn(false), true, v1alpha1.UsageAccessGranted
	case spec.OpenToEveryTeam(false):
		return spec.SwitchedOn(false), true, v1alpha1.UsageAccessDefault
	case level >= 0 && rank >= level:
		return spec.SwitchedOn(false), true, v1alpha1.UsageAccessLevel
	case level >= 0:
		return spec.SwitchedOn(false), false, v1alpha1.UsageAccessBelowLevel
	}
	return spec.SwitchedOn(false), false, v1alpha1.UsageAccessNotGranted
}

// TestUnmanagedPoolsUnchanged: a pool without a class gives what it gave
// before, for every combination of settings, grant, level and newPoolsDefault,
// also next to a managed pool.
func TestUnmanagedPoolsUnchanged(t *testing.T) {
	const name = "gpu-a.example.com"
	var objs []*v1alpha1.GPUPool
	for _, enabled := range []bool{false, true} {
		for _, def := range []bool{false, true} {
			for _, level := range []string{"", "bronze", "gold", "unknown"} {
				for _, class := range []string{name, "other.example.com"} {
					gp := obj(name, "A", enabled)
					gp.Spec.Default, gp.Spec.Level, gp.Spec.DeviceClassName = new(def), level, class
					objs = append(objs, &gp)
				}
			}
		}
	}
	objs = append(objs, nil)
	seen := 0
	for _, gp := range objs {
		for _, newDefault := range []bool{false, true} {
			for _, managed := range [][]string{nil, {managedPool}} {
				for _, access := range []v1alpha1.PoolAccess{"", v1alpha1.PoolAccessOn, v1alpha1.PoolAccessOff} {
					for _, rank := range []int{teams.NoRank, 0, 1, math.MaxInt} {
						o := CatalogOptions{NewPoolsDefault: newDefault, Levels: teams.Levels{"bronze", "gold"}, Managed: managed}
						var list []v1alpha1.GPUPool
						if gp != nil {
							list = append(list, *gp)
						}
						p, _ := NewCatalog([]string{name, managedPool}, list, nil, o).Pool(name)
						a := ForTeam(p, teams.Policy{Pools: map[string]teams.PoolPolicy{name: {Access: access}}}, rank)
						enabled, open, why := ruleOfToday(gp, o, access, rank)
						if p.Enabled != enabled || a.Open != open || a.Why != why {
							t.Errorf("settings %+v, %+v, access %q, rank %d: enabled %v %+v, want enabled %v open %v %s", gp, o, access, rank, p.Enabled, a, enabled, open, why)
						}
						seen++
					}
				}
			}
		}
	}
	if want := 33 * 2 * 2 * 3 * 4; seen != want {
		t.Errorf("%d combinations compared, want %d", seen, want)
	}
}

// TestSwitchesLeftOut: a pool's settings that do not say whether it is
// switched on, or who has access, close a managed pool and leave one made by
// hand as it always was; a written value counts in both. A managed pool
// switched on for nobody still opens to the team that was given it.
func TestSwitchesLeftOut(t *testing.T) {
	for _, managed := range []bool{true, false} {
		o := CatalogOptions{}
		if managed {
			o = CatalogOptions{Managed: []string{managedPool}, Classes: map[string]ClassState{managedPool: {Ready: true}}, At: time.Now()}
		}
		for _, enabled := range []*bool{nil, new(false), new(true)} {
			for _, everyTeam := range []*bool{nil, new(false), new(true)} {
				read := func(v *bool) bool { return v == nil && !managed || v != nil && *v }
				gp := obj(managedPool, "P", true)
				gp.Spec.Enabled, gp.Spec.Default, gp.Status.AppliedPricing = enabled, everyTeam, freeOfCharge
				p, _ := NewCatalog([]string{managedPool}, []v1alpha1.GPUPool{gp}, nil, o).Pool(managedPool)
				name := fmt.Sprintf("managed %v, enabled %s, default %s", managed, says(enabled), says(everyTeam))
				if p.Enabled != read(enabled) || p.Default != read(everyTeam) || p.Managed != managed {
					t.Errorf("%s: %+v", name, p)
				}
				if a := ForTeam(p, teams.Policy{Enabled: true}, AnyLevel); a.Open != read(everyTeam) {
					t.Errorf("%s: a team without a grant: %+v", name, a)
				}
				granted := teams.Policy{Enabled: true, Pools: map[string]teams.PoolPolicy{managedPool: {Access: v1alpha1.PoolAccessOn}}}
				if a := ForTeam(p, granted, AnyLevel); !a.Open {
					t.Errorf("%s: a team with a grant: %+v", name, a)
				}
			}
		}
	}
}

func says(v *bool) string {
	if v == nil {
		return "left out"
	}
	return fmt.Sprint(*v)
}
