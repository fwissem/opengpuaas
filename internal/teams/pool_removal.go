package teams

import (
	"slices"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// PoolOverrideRemovals plans the team settings to update when a pool is
// permanently removed. It returns independent copies of only the objects
// with an override for the exact pool name, retaining their resource versions
// for optimistic concurrency. All other pool entries, team settings and
// metadata stay as read. A repeated plan after the updates is empty.
//
// The caller must fence new admissions, confirm that no reservations or
// claims remain, and re-read on conflicts before applying any update. Planning
// never writes an object or declares the pool removal complete.
func PoolOverrideRemovals(objects []v1alpha1.GPUTeam, pool string) []v1alpha1.GPUTeam {
	if pool == "" {
		return nil
	}
	matches := func(entry v1alpha1.TeamPool) bool { return entry.Pool == pool }
	var changes []v1alpha1.GPUTeam
	for i := range objects {
		if !slices.ContainsFunc(objects[i].Spec.Pools, matches) {
			continue
		}
		updated := objects[i].DeepCopy()
		updated.Spec.Pools = slices.DeleteFunc(updated.Spec.Pools, matches)
		if len(updated.Spec.Pools) == 0 {
			updated.Spec.Pools = nil
		}
		changes = append(changes, *updated)
	}
	return changes
}
