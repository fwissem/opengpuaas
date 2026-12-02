package pools

import (
	"fmt"
	"maps"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Access is a team's access to one pool: whether it is open, why, and the
// limits. It does not fold in the switches GPUPool.spec.enabled and
// GPUTeam.spec.enabled, which have their own conditions; a caller that needs
// "may place now" writes pool.Enabled && policy.Enabled && access.Open.
type Access struct {
	Pool string
	// Open: default-or-granted and not switched off for the team.
	Open bool
	// Why is one of the v1alpha1.UsageAccess* values: Default, Granted,
	// SwitchedOff or NotGranted.
	Why string
	// Limit is the team's limit in the pool; nil: no limit.
	Limit *resource.Quantity
	// Caps are the namespace caps, by namespace.
	Caps map[string]resource.Quantity
}

// The words for a pool closed to a team, shared by the controller (its Pending
// message, which adds what the request waits for) and the portal (which adds
// what the user may do); the verbs are the pool and the team.
const (
	SwitchedOffMessage = "pool %s is not open to team %s: an administrator switched it off for the team"
	NotGrantedMessage  = "pool %s is not open to team %s: it is not a default pool and not granted to the team"
)

// NotOpenMessage is the Pending message of a request for a pool closed to the
// team; why is the UsageAccess value (SwitchedOff, else NotGranted).
func NotOpenMessage(pool, team, why string) string {
	if why == v1alpha1.UsageAccessSwitchedOff {
		return fmt.Sprintf(SwitchedOffMessage+"; the request waits until it is switched on again", pool, team)
	}
	return fmt.Sprintf(NotGrantedMessage+"; the request waits until an administrator grants it or marks it default", pool, team)
}

// ForTeam resolves a team's access to a pool.
func ForTeam(p Pool, t teams.Policy) Access {
	pp := t.Pools[p.Name]
	// Copies, so that a caller changing an Access cannot change the Policy.
	a := Access{Pool: p.Name, Limit: copyQuantity(p.TeamQuota), Caps: maps.Clone(pp.Caps)}
	if pp.Quota != nil {
		a.Limit = copyQuantity(pp.Quota)
	}
	switch {
	case pp.Access == v1alpha1.PoolAccessOff:
		a.Why = v1alpha1.UsageAccessSwitchedOff
	case pp.Access == v1alpha1.PoolAccessOn:
		a.Open, a.Why = true, v1alpha1.UsageAccessGranted
	case p.Default:
		a.Open, a.Why = true, v1alpha1.UsageAccessDefault
	default:
		a.Why = v1alpha1.UsageAccessNotGranted
	}
	return a
}

// TeamPools resolves a team's access to every listed pool, in list order.
func (c *Catalog) TeamPools(t teams.Policy) []Access {
	out := make([]Access, 0, len(c.pools))
	for _, p := range c.pools {
		out = append(out, ForTeam(p, t))
	}
	return out
}

// CardMemories are the card memories the GPUPools publish
// (status.cardMemory, from the slices), by pool; nil where the cards differ.
// A quota charge uses ChargedCardMemories.
func CardMemories(gps []v1alpha1.GPUPool) map[string]*resource.Quantity {
	out := make(map[string]*resource.Quantity, len(gps))
	for i := range gps {
		out[gps[i].Name] = gps[i].Status.CardMemory
	}
	return out
}

// ChargedCardMemories are what one whole card is charged against a quota
// where the pool's inventory is not read (renewals, usage, metrics, the
// portal), by pool: the published card memory, else, when the cards differ,
// the largest published size (a whole card is the largest device of its
// card, so the charge is never below what any card holds), else nil (not
// known: nothing is published).
func ChargedCardMemories(gps []v1alpha1.GPUPool) map[string]*resource.Quantity {
	out := CardMemories(gps)
	for i := range gps {
		if out[gps[i].Name] != nil {
			continue
		}
		for j := range gps[i].Status.Sizes {
			if s := &gps[i].Status.Sizes[j]; out[gps[i].Name] == nil || s.Cmp(*out[gps[i].Name]) > 0 {
				out[gps[i].Name] = s
			}
		}
	}
	return out
}

func copyQuantity(q *resource.Quantity) *resource.Quantity {
	if q == nil {
		return nil
	}
	c := q.DeepCopy()
	return &c
}
