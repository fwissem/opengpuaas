package teams

import (
	"slices"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Policy is the administrator's setting for one team.
// HOOK step 6: pools, quotas and caps.
type Policy struct {
	// Enabled is false when any GPUTeam of the team switches it off.
	Enabled bool
	// Objects are the names of the GPUTeam objects of the team, sorted.
	Objects []string
	// Conflict is true when several objects name the same team.
	Conflict bool
}

// Lookup returns the policy of a team from the GPUTeam objects. A team
// without an object is enabled (the defaults). Several objects for one team
// resolve to the most restrictive reading, as admission does, which evaluates
// every matching object. The match on spec.team is exact.
func Lookup(objs []v1alpha1.GPUTeam, team string) Policy {
	p := Policy{Enabled: true}
	for _, o := range objs {
		if o.Spec.Team != team {
			continue
		}
		p.Objects = append(p.Objects, o.Name)
		p.Enabled = p.Enabled && o.Spec.Enabled
	}
	slices.Sort(p.Objects)
	p.Conflict = len(p.Objects) > 1
	return p
}
