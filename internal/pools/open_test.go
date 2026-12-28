package pools

import (
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// TestWhyClosed: a managed pool is open with every condition met, and only
// then; each one missing, alone or with others, is named, in one order.
func TestWhyClosed(t *testing.T) {
	order := []string{v1alpha1.ReasonPoolBeingRemoved, v1alpha1.ReasonPoolDisabled, v1alpha1.ReasonNoPriceInForce,
		v1alpha1.PoolReasonNobodyHasAccess, v1alpha1.PoolReasonNotReady}
	for missing := range 1 << len(order) {
		lacks := func(i int) bool { return missing&(1<<i) != 0 }
		f := OpenFacts{Removed: lacks(0), SwitchedOn: !lacks(1), Price: billing.Priced{Now: !lacks(2)}, Access: !lacks(3), Ready: !lacks(4)}
		var want []string
		for i, r := range order {
			if lacks(i) {
				want = append(want, r)
			}
		}
		if got := WhyClosed(f); !slices.Equal(got, want) {
			t.Errorf("%+v: %v, want %v", f, got, want)
		}
		if lacks(2) {
			f.Price.Unread = true
			want[slices.Index(want, v1alpha1.ReasonNoPriceInForce)] = v1alpha1.ReasonCurrencyUnread
			if got := WhyClosed(f); !slices.Equal(got, want) {
				t.Errorf("%+v: %v, want %v", f, got, want)
			}
		}
	}
	if len(WhyClosed(OpenFacts{})) == 0 {
		t.Error("a pool of which nothing is known is open")
	}
}

// TestCatalogOpen: the catalog, which the portal shows, says of a managed pool
// what WhyClosed does, at the time it is asked for; a pool made by hand needs
// nothing of it.
func TestCatalogOpen(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	price := func(from time.Time, gb, card string) []v1alpha1.AppliedPriceWeight {
		return []v1alpha1.AppliedPriceWeight{{PriceWeight: v1alpha1.PriceWeight{CostPerGBHour: gb, CostPerCardHour: card}, EffectiveFrom: metav1.NewTime(from)}}
	}
	before, later := now.Add(-time.Hour), now.Add(time.Hour)
	ready := map[string]ClassState{managedPool: {Ready: true}}
	for _, tt := range []struct {
		name    string
		enabled *bool
		mode    v1alpha1.PoolMode
		prices  []v1alpha1.AppliedPriceWeight
		classes map[string]ClassState
		hand    bool
		want    []string
	}{
		{name: "open", enabled: new(true), prices: price(before, "1", ""), classes: ready},
		{name: "free", enabled: new(true), prices: price(before, "0", ""), classes: ready},
		{name: "enabled left out", prices: price(before, "1", ""), classes: ready, want: []string{v1alpha1.ReasonPoolDisabled}},
		{name: "no price", enabled: new(true), classes: ready, want: []string{v1alpha1.ReasonNoPriceInForce}},
		{name: "a price to come", enabled: new(true), prices: price(later, "1", ""), classes: ready, want: []string{v1alpha1.ReasonNoPriceInForce}},
		{name: "a card price, slices", enabled: new(true), prices: price(before, "", "1"), classes: ready, want: []string{v1alpha1.ReasonNoPriceInForce}},
		{name: "a card price, whole cards", enabled: new(true), mode: v1alpha1.PoolModeWholeCard, prices: price(before, "", "1"), classes: ready},
		{name: "not accepted", enabled: new(true), prices: price(before, "1", ""), classes: map[string]ClassState{managedPool: {}}, want: []string{v1alpha1.PoolReasonNotReady}},
		{name: "being removed", enabled: new(true), prices: price(before, "1", ""), classes: map[string]ClassState{managedPool: {Removed: true, Ready: true}}, want: []string{v1alpha1.ReasonPoolBeingRemoved}},
		{name: "class not read", enabled: new(true), prices: price(before, "1", ""), want: []string{v1alpha1.PoolReasonNotReady}},
		{name: "made by hand", hand: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gp := obj(managedPool, "P", true)
			gp.Spec.Enabled, gp.Spec.Mode, gp.Status.AppliedPricing = tt.enabled, tt.mode, tt.prices
			o := CatalogOptions{Managed: []string{managedPool}, Classes: tt.classes, At: now}
			if tt.hand {
				o = CatalogOptions{}
			}
			p, _ := NewCatalog([]string{managedPool}, []v1alpha1.GPUPool{gp}, nil, o).Pool(managedPool)
			if !slices.Equal(p.Closed, tt.want) || p.Enabled != (len(tt.want) == 0) {
				t.Errorf("enabled %v, closed %v; want %v", p.Enabled, p.Closed, tt.want)
			}
		})
	}
}

func TestOpenToSomeTeam(t *testing.T) {
	team := func(on bool, a v1alpha1.PoolAccess) []v1alpha1.GPUTeam {
		return []v1alpha1.GPUTeam{{Spec: v1alpha1.GPUTeamSpec{Team: "a", Enabled: true}},
			{Spec: v1alpha1.GPUTeamSpec{Team: "b", Enabled: on, Pools: []v1alpha1.TeamPool{{Pool: managedPool, Access: a}}}}}
	}
	levels := teams.Levels{"bronze", "gold"}
	for _, tt := range []struct {
		name  string
		p     Pool
		teams []v1alpha1.GPUTeam
		want  bool
	}{
		{name: "nobody", p: Pool{}, teams: team(true, "")},
		{name: "every team", p: Pool{Default: true}, want: true},
		{name: "a level", p: Pool{Level: "gold", opensAt: levels.Rank("gold") + 1}, want: true},
		{name: "a level nobody has", p: Pool{Level: "other", opensAt: levels.Rank("other") + 1}},
		{name: "a team", p: Pool{}, teams: team(true, v1alpha1.PoolAccessOn), want: true},
		{name: "a team switched off", p: Pool{}, teams: team(false, v1alpha1.PoolAccessOn)},
		{name: "a team it is switched off for", p: Pool{}, teams: team(true, v1alpha1.PoolAccessOff)},
		{name: "a team, no settings", p: Pool{noSettings: true}, teams: team(true, v1alpha1.PoolAccessOn)},
	} {
		tt.p.Name = managedPool
		if got := OpenToSomeTeam(tt.p, tt.teams); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestClosedText(t *testing.T) {
	starts := billing.Priced{Changes: time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)}
	got := ClosedText([]string{v1alpha1.ReasonPoolDisabled, v1alpha1.ReasonNoPriceInForce, v1alpha1.PoolReasonNobodyHasAccess}, starts)
	const want = "The pool is not switched on. No price is in force; for free use, the price is 0. The first price starts on 28 Dec 2026, 00:00 UTC. No team has access."
	if got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if got := ClosedText([]string{v1alpha1.ReasonNoPriceInForce}, billing.Priced{}); got != "No price is in force; for free use, the price is 0." {
		t.Errorf("no price announced: %q", got)
	}
}
