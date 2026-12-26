package pools

import (
	"fmt"
	"maps"
	"math"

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
	// Level, SwitchedOff, NotGranted, BelowLevel or NoLevel.
	Why string
	// Limit is the team's limit in the pool; nil: no limit.
	Limit *resource.Quantity
	// Caps are the namespace caps, by namespace.
	Caps map[string]resource.Quantity
	// LifetimeLimit is the team's lifetime limit in the pool: its GPUTeam's
	// override, else the pool's, else 0.
	LifetimeLimit resource.Quantity
}

// AnyLevel is the namespace rank that opens what the highest level opens:
// for the portal until its views read the levels (7k5). The team-wide
// readers (the GPUTeam status, the metrics) use teams.Levels.HighestRank.
const AnyLevel = math.MaxInt

// The words for a pool closed to a team, shared by the controller (its Pending
// message, which adds what the request waits for) and the portal (which adds
// what the user may do); the verbs are the pool and the team.
const (
	SwitchedOffMessage = "pool %s is not open to team %s: an administrator switched it off for the team"
	NotGrantedMessage  = "pool %s is not open to team %s: it is not a default pool and not granted to the team"
	// FullMessage begins the controller's NoCapacity message and is the
	// portal's whole answer to a request of a size with no free device (O14);
	// the verb is the pool.
	FullMessage = "Pool %s is full, contact the administrator."
	// NoDeviceNowMessage begins the controller's NoCapacity message of a
	// member of the waiting list whose pool publishes no device of its size
	// at the moment (decision 57), which the portal recognises; the verb is
	// the pool.
	NoDeviceNowMessage = "Pool %s has no device of this size online at the moment."
	// StrictOrderMessage begins the controller's NoCapacity message of a
	// request that waits behind an older, larger one in a strict-order pool
	// (decision 83); the verb is the pool. Room may be free, so the portal
	// keeps the controller's words.
	StrictOrderMessage = "Pool %s serves its waiting list in strict order: "
	// OlderTurnSuffix ends the controller's "Pool P has room" part of the
	// NoCapacity message of a request that waits because the free room is
	// promised to an older reservation. The portal keeps the controller's
	// words, as room is free.
	OlderTurnSuffix = " for an older reservation; the reservation waits for a release"
)

// LevelFacts are what the texts of a pool closed by the levels name besides
// the pool and the team.
type LevelFacts struct {
	// Namespace and Level are the requesting namespace and its level.
	Namespace, Level string
	// PoolLevel is the level that opens the pool; Key the level label key.
	PoolLevel, Key string
}

// NotOpenMessage is the Pending message of a request for a pool closed to the
// team; why is the UsageAccess value (SwitchedOff, BelowLevel, NoLevel, else
// NotGranted); f is read for BelowLevel and NoLevel only.
func NotOpenMessage(pool, team, why string, f LevelFacts) string {
	switch why {
	case v1alpha1.UsageAccessSwitchedOff:
		return fmt.Sprintf(SwitchedOffMessage+"; the request waits until it is switched on again", pool, team)
	case v1alpha1.UsageAccessBelowLevel:
		return fmt.Sprintf("pool %s opens at level %s; namespace %s is at level %s: ask an administrator to raise the level",
			pool, f.PoolLevel, f.Namespace, f.Level)
	case v1alpha1.UsageAccessNoLevel:
		return fmt.Sprintf("namespace %s has team %s but no GPU service level: ask an administrator to set the label %s",
			f.Namespace, team, f.Key)
	}
	return fmt.Sprintf(NotGrantedMessage+"; the request waits until an administrator grants it or marks it default", pool, team)
}

// ForTeam resolves a team's access to a pool for a namespace of rank nsRank
// (teams.Levels.Rank; AnyLevel for the team-wide view). In order: no level
// closes everything, whatever the grants; Off beats the rest; a grant beats
// the level, but does not open a managed pool that has no settings yet; a default pool opens to every level; a level pool opens to its
// level and every higher one; any other pool is closed.
func ForTeam(p Pool, t teams.Policy, nsRank int) Access {
	pp := t.Pools[p.Name]
	// Copies, so that a caller changing an Access cannot change the Policy.
	a := Access{Pool: p.Name, Limit: copyQuantity(p.TeamQuota), Caps: maps.Clone(pp.Caps)}
	if pp.Quota != nil {
		a.Limit = copyQuantity(pp.Quota)
	}
	switch {
	case pp.LifetimeLimit != nil:
		a.LifetimeLimit = pp.LifetimeLimit.DeepCopy()
	case p.LifetimeLimit != nil:
		a.LifetimeLimit = p.LifetimeLimit.DeepCopy()
	}
	switch {
	case nsRank <= teams.NoRank:
		a.Why = v1alpha1.UsageAccessNoLevel
	case pp.Access == v1alpha1.PoolAccessOff:
		a.Why = v1alpha1.UsageAccessSwitchedOff
	case pp.Access == v1alpha1.PoolAccessOn && !p.noSettings:
		a.Open, a.Why = true, v1alpha1.UsageAccessGranted
	case p.Default:
		a.Open, a.Why = true, v1alpha1.UsageAccessDefault
	case p.reachedBy(nsRank):
		a.Open, a.Why = true, v1alpha1.UsageAccessLevel
	case p.byLevel():
		a.Why = v1alpha1.UsageAccessBelowLevel
	default:
		a.Why = v1alpha1.UsageAccessNotGranted
	}
	return a
}

// TeamPools resolves a team's access to every listed pool, in list order, for
// a namespace of rank nsRank.
func (c *Catalog) TeamPools(t teams.Policy, nsRank int) []Access {
	out := make([]Access, 0, len(c.pools))
	for _, p := range c.pools {
		out = append(out, ForTeam(p, t, nsRank))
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
