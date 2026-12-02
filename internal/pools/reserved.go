package pools

import (
	"slices"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// ReservedCards returns, for each pool in names, the cards its GPUPool
// reserves for whole-card use (spec.wholeCardOnlyCards), sorted and as a copy,
// so that a reordering of the list is no change. A pool with none is absent;
// a GPUPool of a pool not in names is ignored.
func ReservedCards(gps []v1alpha1.GPUPool, names []string) map[string][]string {
	out := map[string][]string{}
	for _, gp := range gps {
		if len(gp.Spec.WholeCardOnlyCards) > 0 && slices.Contains(names, gp.Name) {
			out[gp.Name] = slices.Sorted(slices.Values(gp.Spec.WholeCardOnlyCards))
		}
	}
	return out
}

// CardSet is the set inventory.Options.FullCardOnly takes; nil when empty.
func CardSet(ids []string) map[string]bool {
	if len(ids) == 0 {
		return nil
	}
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}
