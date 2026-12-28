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
			a := ForTeam(p, teams.Policy{Pools: map[string]teams.PoolPolicy{"p": {Access: c.access, Quota: c.override}}}, AnyLevel)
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
	a := ForTeam(Pool{Name: "p", Default: true}, teams.Policy{}, AnyLevel)
	if a.Limit != nil {
		t.Errorf("limit %v, want none", a.Limit)
	}
	if a := ForTeam(Pool{Name: "p"}, teams.Policy{Pools: map[string]teams.PoolPolicy{"p": {Quota: qty("1Gi")}}}, AnyLevel); a.Limit == nil {
		t.Error("a team quota must apply to a pool without teamQuota")
	}
}

func TestForTeamCarriesNamespaceCaps(t *testing.T) {
	caps := map[string]resource.Quantity{"n1": resource.MustParse("4Gi")}
	a := ForTeam(Pool{Name: "p", Default: true}, teams.Policy{Pools: map[string]teams.PoolPolicy{"p": {Caps: caps}}}, AnyLevel)
	if got := a.Caps["n1"]; got.Cmp(caps["n1"]) != 0 {
		t.Errorf("caps %v", a.Caps)
	}
}

// levelCatalog lists a default pool, a gold pool, a premium pool and a
// grant-only pool, under the levels default, gold and premium.
func levelCatalog() *Catalog {
	objs := []v1alpha1.GPUPool{obj("dflt", "", true), obj("gold", "", true), obj("premium", "", true), obj("grant", "", true)}
	objs[0].Spec.Default = new(true)
	objs[1].Spec.Level = "gold"
	objs[2].Spec.Level = "premium"
	return NewCatalog([]string{"dflt", "gold", "premium", "grant"}, objs, nil,
		CatalogOptions{Levels: teams.Levels{"default", "gold", "premium"}})
}

// TestForTeamLevels: the six steps of the access rule over every namespace
// level, pool kind and team setting: no level beats a grant, Off beats all, a
// grant beats the level, a default pool opens to every level, a level pool to
// its level and every higher one.
func TestForTeamLevels(t *testing.T) {
	cat := levelCatalog()
	const no, dflt, gold, premium = -1, 0, 1, 2
	type want struct {
		open bool
		why  string
	}
	var (
		noLevel    = want{false, v1alpha1.UsageAccessNoLevel}
		off        = want{false, v1alpha1.UsageAccessSwitchedOff}
		granted    = want{true, v1alpha1.UsageAccessGranted}
		byDefault  = want{true, v1alpha1.UsageAccessDefault}
		byLevel    = want{true, v1alpha1.UsageAccessLevel}
		below      = want{false, v1alpha1.UsageAccessBelowLevel}
		notGranted = want{false, v1alpha1.UsageAccessNotGranted}
	)
	cases := []struct {
		pool   string
		access v1alpha1.PoolAccess
		want   [4]want // by namespace rank: none, default, gold, premium
	}{
		{"dflt", "", [4]want{noLevel, byDefault, byDefault, byDefault}},
		{"dflt", v1alpha1.PoolAccessOn, [4]want{noLevel, granted, granted, granted}},
		{"dflt", v1alpha1.PoolAccessOff, [4]want{noLevel, off, off, off}},
		{"gold", "", [4]want{noLevel, below, byLevel, byLevel}},
		{"gold", v1alpha1.PoolAccessOn, [4]want{noLevel, granted, granted, granted}},
		{"gold", v1alpha1.PoolAccessOff, [4]want{noLevel, off, off, off}},
		{"premium", "", [4]want{noLevel, below, below, byLevel}},
		{"premium", v1alpha1.PoolAccessOn, [4]want{noLevel, granted, granted, granted}},
		{"premium", v1alpha1.PoolAccessOff, [4]want{noLevel, off, off, off}},
		{"grant", "", [4]want{noLevel, notGranted, notGranted, notGranted}},
		{"grant", v1alpha1.PoolAccessOn, [4]want{noLevel, granted, granted, granted}},
		{"grant", v1alpha1.PoolAccessOff, [4]want{noLevel, off, off, off}},
	}
	for _, c := range cases {
		p, ok := cat.Pool(c.pool)
		if !ok {
			t.Fatalf("no pool %s", c.pool)
		}
		pol := teams.Policy{Pools: map[string]teams.PoolPolicy{c.pool: {Access: c.access}}}
		for i, rank := range []int{no, dflt, gold, premium} {
			a := ForTeam(p, pol, rank)
			if a.Open != c.want[i].open || a.Why != c.want[i].why {
				t.Errorf("pool %s, access %q, namespace rank %d: open %v why %s, want open %v why %s",
					c.pool, c.access, rank, a.Open, a.Why, c.want[i].open, c.want[i].why)
			}
		}
	}
	// AnyLevel opens what the highest level opens.
	for pool, wantWhy := range map[string]string{"dflt": v1alpha1.UsageAccessDefault, "gold": v1alpha1.UsageAccessLevel,
		"premium": v1alpha1.UsageAccessLevel, "grant": v1alpha1.UsageAccessNotGranted} {
		p, _ := cat.Pool(pool)
		if a := ForTeam(p, teams.Policy{}, AnyLevel); a.Why != wantWhy {
			t.Errorf("pool %s at AnyLevel: %s, want %s", pool, a.Why, wantWhy)
		}
	}
}

// TestForTeamUnknownPoolLevelIsGrantOnly: a pool naming a level that is not
// configured (or with no levels configured at all) opens by grant only.
func TestForTeamUnknownPoolLevelIsGrantOnly(t *testing.T) {
	o := obj("p", "", true)
	o.Spec.Level = "platinum"
	for _, levels := range []teams.Levels{{"default", "gold"}, nil} {
		p, _ := NewCatalog([]string{"p"}, []v1alpha1.GPUPool{o}, nil, CatalogOptions{Levels: levels}).Pool("p")
		if p.Level != "platinum" {
			t.Errorf("level %q", p.Level)
		}
		for _, rank := range []int{0, 1, AnyLevel} {
			if a := ForTeam(p, teams.Policy{}, rank); a.Open || a.Why != v1alpha1.UsageAccessNotGranted {
				t.Errorf("levels %v, rank %d: open %v why %s, want grant only", levels, rank, a.Open, a.Why)
			}
		}
		if a := ForTeam(p, teams.Policy{Pools: map[string]teams.PoolPolicy{"p": {Access: v1alpha1.PoolAccessOn}}}, 0); !a.Open {
			t.Errorf("levels %v: a grant does not open it", levels)
		}
	}
	// A pool literal without a level is never opened by one.
	if a := ForTeam(Pool{Name: "p"}, teams.Policy{}, AnyLevel); a.Open {
		t.Error("a pool without a level opened by AnyLevel")
	}
}

// TestForTeamLifetimeLimit: the team's override, else the pool's, else 0;
// copies.
func TestForTeamLifetimeLimit(t *testing.T) {
	o := obj("p", "", true)
	o.Spec.LifetimeLimit = qty("40Gi")
	withLimit, _ := NewCatalog([]string{"p"}, []v1alpha1.GPUPool{o}, nil, CatalogOptions{}).Pool("p")
	none, _ := NewCatalog([]string{"p"}, nil, nil, CatalogOptions{}).Pool("p")
	override := teams.Policy{Pools: map[string]teams.PoolPolicy{"p": {LifetimeLimit: qty("8Gi")}}}
	for _, c := range []struct {
		name string
		p    Pool
		pol  teams.Policy
		want string
	}{
		{"the pool's", withLimit, teams.Policy{}, "40Gi"},
		{"the team's override", withLimit, override, "8Gi"},
		{"an override without a pool limit", none, override, "8Gi"},
		{"none anywhere: 0", none, teams.Policy{}, "0"},
	} {
		a := ForTeam(c.p, c.pol, AnyLevel)
		if a.LifetimeLimit.Cmp(resource.MustParse(c.want)) != 0 {
			t.Errorf("%s: lifetime limit %s, want %s", c.name, a.LifetimeLimit.String(), c.want)
		}
	}
	a := ForTeam(withLimit, override, AnyLevel)
	a.LifetimeLimit.Add(resource.MustParse("1Gi"))
	if override.Pools["p"].LifetimeLimit.String() != "8Gi" {
		t.Errorf("the Policy changed: %s", override.Pools["p"].LifetimeLimit.String())
	}
}

// TestNotOpenMessageLevels: the two texts of a pool closed by the levels, and
// the step-6 texts unchanged.
func TestNotOpenMessageLevels(t *testing.T) {
	f := LevelFacts{Namespace: "ns-a", Level: "default", PoolLevel: "gold", Key: "example.com/level"}
	for why, want := range map[string]string{
		v1alpha1.UsageAccessBelowLevel: "pool p opens at level gold; namespace ns-a is at level default: ask an administrator to raise the level",
		v1alpha1.UsageAccessNoLevel:    "namespace ns-a has team t but no GPU service level: ask an administrator to set the label example.com/level",
		v1alpha1.UsageAccessSwitchedOff: "pool p is not open to team t: an administrator switched it off for the team; " +
			"the request waits until it is switched on again",
		v1alpha1.UsageAccessNotGranted: "pool p is not open to team t: it is not a default pool and not granted to the team; " +
			"the request waits until an administrator grants it or marks it default",
	} {
		if got := NotOpenMessage("p", "t", why, f); got != want {
			t.Errorf("%s: %q\nwant %q", why, got, want)
		}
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
	o.Spec.Default = new(false)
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
	objs[1].Spec.Default = new(true) // a and c are not default
	cat := NewCatalog([]string{"a", "b", "c"}, objs, nil, CatalogOptions{NewPoolsDefault: true})
	var open []string
	for _, a := range cat.TeamPools(teams.Lookup(nil, "no-gputeam"), AnyLevel) {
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
	for _, a := range cat.TeamPools(teams.Policy{}, AnyLevel) {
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
	a := ForTeam(Pool{Name: "p", TeamQuota: &poolQuota}, pol, AnyLevel)
	a.Limit.Add(resource.MustParse("1Gi"))
	a.Caps["ns"] = resource.MustParse("99Gi")
	a.Caps["new"] = resource.MustParse("1Gi")
	if override.String() != "8Gi" || len(pol.Pools["p"].Caps) != 1 || pol.Pools["p"].Caps["ns"] != resource.MustParse("1Gi") {
		t.Errorf("the Policy changed: quota %s, caps %v", override.String(), pol.Pools["p"].Caps)
	}
	b := ForTeam(Pool{Name: "p", TeamQuota: &poolQuota}, teams.Policy{}, AnyLevel)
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
