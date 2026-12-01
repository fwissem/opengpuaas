package pools

import (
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
	// Why is a v1alpha1.UsageAccess value: Default, Granted, SwitchedOff or NotGranted.
	Why string
	// Limit is the team's limit in the pool; nil: no limit.
	Limit *resource.Quantity
	// Caps are the namespace caps, by namespace.
	Caps map[string]resource.Quantity
}

// ForTeam resolves a team's access to a pool.
func ForTeam(p Pool, t teams.Policy) Access {
	pp := t.Pools[p.Name]
	a := Access{Pool: p.Name, Limit: p.TeamQuota, Caps: pp.Caps}
	if pp.Quota != nil {
		a.Limit = pp.Quota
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
