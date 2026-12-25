package operator

import (
	"slices"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// This file is the removal of a managed pool. A delete only marks the
// GPUPoolClass. The pool's name goes into policies that refuse, for ever and
// to everybody, a new claim or reservation for it; what holds a GPU goes on
// to its end; when nothing is left and no older request can still arrive, the
// class is released.

// managedNames are the names every managed pool has or had, sorted: the used
// names with the UID of a class.
func managedNames(used []UsedPoolName) []string {
	var names []string
	for _, u := range used {
		if u.UID != "" {
			names = append(names, u.Name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// closedNames are the managed names that take no new claim or reservation,
// sorted: no class of that name with a UID noted for it is alive, and the
// name is no hand-made pool (of spec.pools or of the last applied spec). A
// refused class with the name of a hand-made pool so never closes that pool.
//
// The used names are read first, then the classes and the install object: a
// class accepted in between is then in the classes, or not yet a used name.
func closedNames(used []UsedPoolName, classes []v1alpha1.GPUPoolClass, handMade []string) []string {
	return slices.DeleteFunc(managedNames(used), func(name string) bool {
		return slices.Contains(handMade, name) || slices.ContainsFunc(classes, func(c v1alpha1.GPUPoolClass) bool {
			return c.Name == name && c.DeletionTimestamp == nil && slices.ContainsFunc(used, func(u UsedPoolName) bool {
				return u.Name == name && u.UID != "" && u.UID == c.UID
			})
		})
	})
}
