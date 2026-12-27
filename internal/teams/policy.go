package teams

import (
	"slices"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// PoolPolicy is the team's settings for one pool.
type PoolPolicy struct {
	// Access: On grants the pool, Off switches it off, "" follows the pool's default.
	Access v1alpha1.PoolAccess
	// Quota overrides the pool's teamQuota; nil keeps it.
	Quota *resource.Quantity
	// LifetimeLimit overrides the pool's lifetimeLimit; nil keeps it.
	LifetimeLimit *resource.Quantity
	// Caps limit single namespaces, by namespace.
	Caps map[string]resource.Quantity
}

// Policy is the administrator's setting for one team.
type Policy struct {
	// Enabled is false when any GPUTeam of the team switches it off.
	Enabled bool
	// Objects are the names of the GPUTeam objects of the team, sorted.
	Objects []string
	// Conflict is true when several objects name the same team.
	Conflict bool
	// Pools are the settings per listed pool. Duplicate objects merge
	// most-restrictively: Off over "" over On, the smallest quota, the
	// smallest cap per namespace. An object that does not list a pool counts
	// as "" for it.
	Pools map[string]PoolPolicy
}

// Lookup returns the policy of a team from the GPUTeam objects. A team
// without an object is enabled (the defaults). Several objects for one team
// resolve to the most restrictive reading, as admission does, which evaluates
// every matching object. The match on spec.team is exact.
func Lookup(objs []v1alpha1.GPUTeam, team string) Policy {
	p := Policy{Enabled: true, Pools: map[string]PoolPolicy{}}
	listed := map[string]int{}
	for _, o := range objs {
		if o.Spec.Team != team {
			continue
		}
		p.Objects = append(p.Objects, o.Name)
		p.Enabled = p.Enabled && o.Spec.Enabled
		for _, tp := range o.Spec.Pools {
			listed[tp.Pool]++
			p.Pools[tp.Pool] = merge(p.Pools[tp.Pool], tp, listed[tp.Pool] == 1)
		}
	}
	slices.Sort(p.Objects)
	p.Conflict = len(p.Objects) > 1
	for pool, n := range listed {
		if pp := p.Pools[pool]; n < len(p.Objects) && pp.Access == v1alpha1.PoolAccessOn {
			pp.Access = ""
			p.Pools[pool] = pp
		}
	}
	return p
}

func merge(cur PoolPolicy, tp v1alpha1.TeamPool, first bool) PoolPolicy {
	if first {
		cur.Access = tp.Access
	} else if tp.Access == v1alpha1.PoolAccessOff || (tp.Access == "" && cur.Access != v1alpha1.PoolAccessOff) {
		cur.Access = tp.Access
	}
	cur.Quota = smallest(cur.Quota, tp.Quota)
	cur.LifetimeLimit = smallest(cur.LifetimeLimit, tp.LifetimeLimit)
	for _, c := range tp.NamespaceCaps {
		if cur.Caps == nil {
			cur.Caps = map[string]resource.Quantity{}
		}
		if have, ok := cur.Caps[c.Namespace]; !ok || c.Memory.Cmp(have) < 0 {
			cur.Caps[c.Namespace] = c.Memory.DeepCopy()
		}
	}
	return cur
}

// smallest is a copy of the smaller of two optional quantities; nil only when
// both are.
func smallest(cur, q *resource.Quantity) *resource.Quantity {
	if q == nil || (cur != nil && q.Cmp(*cur) >= 0) {
		return cur
	}
	c := q.DeepCopy()
	return &c
}
