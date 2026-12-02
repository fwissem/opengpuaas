package pools

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

func qty(s string) *resource.Quantity { q := resource.MustParse(s); return &q }

func TestForTeam(t *testing.T) {
	for _, c := range []struct {
		name     string
		def      bool
		access   v1alpha1.PoolAccess
		override *resource.Quantity
		open     bool
		why      string
		limit    string // "" = no limit
	}{
		{"default, follows", true, "", nil, true, v1alpha1.UsageAccessDefault, "40Gi"},
		{"default, On", true, v1alpha1.PoolAccessOn, nil, true, v1alpha1.UsageAccessGranted, "40Gi"},
		{"default, Off", true, v1alpha1.PoolAccessOff, nil, false, v1alpha1.UsageAccessSwitchedOff, "40Gi"},
		{"not default, follows", false, "", nil, false, v1alpha1.UsageAccessNotGranted, "40Gi"},
		{"not default, On", false, v1alpha1.PoolAccessOn, nil, true, v1alpha1.UsageAccessGranted, "40Gi"},
		{"not default, Off", false, v1alpha1.PoolAccessOff, nil, false, v1alpha1.UsageAccessSwitchedOff, "40Gi"},
		{"default, follows, override", true, "", qty("8Gi"), true, v1alpha1.UsageAccessDefault, "8Gi"},
		{"default, On, override", true, v1alpha1.PoolAccessOn, qty("8Gi"), true, v1alpha1.UsageAccessGranted, "8Gi"},
		{"default, Off, override", true, v1alpha1.PoolAccessOff, qty("8Gi"), false, v1alpha1.UsageAccessSwitchedOff, "8Gi"},
		{"not default, follows, override", false, "", qty("8Gi"), false, v1alpha1.UsageAccessNotGranted, "8Gi"},
		{"not default, On, override", false, v1alpha1.PoolAccessOn, qty("8Gi"), true, v1alpha1.UsageAccessGranted, "8Gi"},
		{"not default, Off, override", false, v1alpha1.PoolAccessOff, qty("8Gi"), false, v1alpha1.UsageAccessSwitchedOff, "8Gi"},
		{"override of zero is a limit of zero", true, "", qty("0"), true, v1alpha1.UsageAccessDefault, "0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := Pool{Name: "p", Default: c.def, TeamQuota: qty("40Gi")}
			a := ForTeam(p, teams.Policy{Pools: map[string]teams.PoolPolicy{"p": {Access: c.access, Quota: c.override}}})
			if a.Pool != "p" || a.Open != c.open || a.Why != c.why {
				t.Errorf("got pool %q open %v why %q, want open %v why %q", a.Pool, a.Open, a.Why, c.open, c.why)
			}
			if a.Limit == nil || a.Limit.Cmp(resource.MustParse(c.limit)) != 0 {
				t.Errorf("limit %v, want %s", a.Limit, c.limit)
			}
		})
	}
}

func TestForTeamWithoutQuotaHasNoLimit(t *testing.T) {
	a := ForTeam(Pool{Name: "p", Default: true}, teams.Policy{})
	if a.Limit != nil {
		t.Errorf("limit %v, want none", a.Limit)
	}
	if a := ForTeam(Pool{Name: "p"}, teams.Policy{Pools: map[string]teams.PoolPolicy{"p": {Quota: qty("1Gi")}}}); a.Limit == nil {
		t.Error("a team quota must apply to a pool without teamQuota")
	}
}

func TestForTeamCarriesNamespaceCaps(t *testing.T) {
	caps := map[string]resource.Quantity{"n1": resource.MustParse("4Gi")}
	a := ForTeam(Pool{Name: "p", Default: true}, teams.Policy{Pools: map[string]teams.PoolPolicy{"p": {Caps: caps}}})
	if got := a.Caps["n1"]; got.Cmp(caps["n1"]) != 0 {
		t.Errorf("caps %v", a.Caps)
	}
}

func TestMissingObjectTakesNewPoolsDefault(t *testing.T) {
	for _, def := range []bool{true, false} {
		p, ok := NewCatalog([]string{"p"}, nil, nil, CatalogOptions{NewPoolsDefault: def}).Pool("p")
		if !ok || p.Default != def {
			t.Errorf("NewPoolsDefault %v: pool %+v", def, p)
		}
	}
	// An existing object keeps its own value whatever the option says.
	o := obj("p", "", true)
	o.Spec.Default = false
	if p, _ := NewCatalog([]string{"p"}, []v1alpha1.GPUPool{o}, nil, CatalogOptions{NewPoolsDefault: true}).Pool("p"); p.Default {
		t.Error("an object's default=false was overridden by the option")
	}
}

func TestPoolCarriesTeamQuota(t *testing.T) {
	o := obj("p", "", true)
	o.Spec.TeamQuota = qty("20Gi")
	p, _ := NewCatalog([]string{"p"}, []v1alpha1.GPUPool{o}, nil, CatalogOptions{}).Pool("p")
	if p.TeamQuota == nil || p.TeamQuota.Cmp(resource.MustParse("20Gi")) != 0 {
		t.Errorf("teamQuota %v", p.TeamQuota)
	}
}

func TestOneDefaultOfThreeOpensOnePool(t *testing.T) {
	objs := []v1alpha1.GPUPool{obj("a", "", true), obj("b", "", true), obj("c", "", true)}
	objs[1].Spec.Default = true // a and c are not default
	cat := NewCatalog([]string{"a", "b", "c"}, objs, nil, CatalogOptions{NewPoolsDefault: true})
	var open []string
	for _, a := range cat.TeamPools(teams.Lookup(nil, "no-gputeam")) {
		if a.Open {
			open = append(open, a.Pool)
		}
	}
	if len(open) != 1 || open[0] != "b" {
		t.Errorf("open pools %v, want [b]", open)
	}
}

func TestTeamPoolsFollowsListOrder(t *testing.T) {
	cat := NewCatalog([]string{"z", "a", "m"}, nil, nil, CatalogOptions{NewPoolsDefault: true})
	var got []string
	for _, a := range cat.TeamPools(teams.Policy{}) {
		got = append(got, a.Pool)
	}
	if len(got) != 3 || got[0] != "z" || got[1] != "a" || got[2] != "m" {
		t.Errorf("order %v", got)
	}
}

// TestForTeamReturnsCopies: changing the Access a caller got changes neither
// the Policy nor the Pool.
func TestForTeamReturnsCopies(t *testing.T) {
	override := resource.MustParse("8Gi")
	poolQuota := resource.MustParse("4Gi")
	pol := teams.Policy{Pools: map[string]teams.PoolPolicy{"p": {
		Quota: &override, Caps: map[string]resource.Quantity{"ns": resource.MustParse("1Gi")},
	}}}
	a := ForTeam(Pool{Name: "p", TeamQuota: &poolQuota}, pol)
	a.Limit.Add(resource.MustParse("1Gi"))
	a.Caps["ns"] = resource.MustParse("99Gi")
	a.Caps["new"] = resource.MustParse("1Gi")
	if override.String() != "8Gi" || len(pol.Pools["p"].Caps) != 1 || pol.Pools["p"].Caps["ns"] != resource.MustParse("1Gi") {
		t.Errorf("the Policy changed: quota %s, caps %v", override.String(), pol.Pools["p"].Caps)
	}
	b := ForTeam(Pool{Name: "p", TeamQuota: &poolQuota}, teams.Policy{})
	b.Limit.Add(resource.MustParse("1Gi"))
	if poolQuota.String() != "4Gi" {
		t.Errorf("the pool's teamQuota changed to %s", poolQuota.String())
	}
}

// TestChargedCardMemories: a whole card is charged the published card
// memory, else, when the cards differ, the largest published size (never
// below what any card holds), else nothing (not known).
func TestChargedCardMemories(t *testing.T) {
	gp := func(name string, cardMemory *resource.Quantity, sizes ...string) v1alpha1.GPUPool {
		p := v1alpha1.GPUPool{}
		p.Name, p.Status.CardMemory = name, cardMemory
		for _, s := range sizes {
			p.Status.Sizes = append(p.Status.Sizes, resource.MustParse(s))
		}
		return p
	}
	got := ChargedCardMemories([]v1alpha1.GPUPool{
		gp("uniform", qty("80Gi"), "20Gi", "80Gi"),
		gp("mixed", nil, "20Gi", "40Gi", "80Gi"),
		gp("unpublished", nil),
	})
	for pool, want := range map[string]string{"uniform": "80Gi", "mixed": "80Gi", "unpublished": ""} {
		switch m := got[pool]; {
		case want == "" && m != nil:
			t.Errorf("%s: charged %s, want not known", pool, m.String())
		case want != "" && (m == nil || m.Cmp(resource.MustParse(want)) != 0):
			t.Errorf("%s: charged %v, want %s", pool, m, want)
		}
	}
}
