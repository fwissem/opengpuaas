package portal

import (
	"context"
	"fmt"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// KeysFunc returns the team label keys in force.
type KeysFunc func(context.Context) (teams.Keys, error)

// teamKeys reads the team label keys from the policy parameters
// (teamLabel, organisationLabel) on every call, as admission reads them, so a
// key change applies on the next request.
func (s *Server) teamKeys(ctx context.Context) (teams.Keys, error) {
	data, err := s.readParams(ctx)
	return s.keysOf(data, err)
}

// keysCache holds the keys the namespace listings last read
// (listingTeamKeys).
type keysCache struct {
	mu   sync.Mutex
	keys teams.Keys
	at   time.Time // zero: nothing read yet
}

// listingTeamKeys is teamKeys for the namespace listings, reused for the
// access cache's TTL, so that a cached listing costs no read of the policy
// parameters. A failed read is not kept. Every write still reads the key
// fresh (checkTeam).
func (s *Server) listingTeamKeys(ctx context.Context) (teams.Keys, error) {
	c := &s.listingKeys
	c.mu.Lock()
	k, at := c.keys, c.at
	c.mu.Unlock()
	if !at.IsZero() && s.now().Sub(at) < s.cfg.SARCacheTTL {
		return k, nil
	}
	k, err := s.teamKeys(ctx)
	if err != nil {
		return k, err
	}
	c.mu.Lock()
	c.keys, c.at = k, s.now()
	c.mu.Unlock()
	return k, nil
}

// keysOf returns the team label keys of the policy parameters data, read
// with err. With no parameters configured the key is the default one. A
// missing, unreadable or invalid ConfigMap is an error: the portal then
// offers no namespace rather than guess.
func (s *Server) keysOf(data map[string]string, err error) (teams.Keys, error) {
	if s.cfg.PolicyParams.Name == "" {
		return teams.Keys{Team: teams.DefaultTeamKey}, nil
	}
	if err != nil {
		return teams.Keys{}, fmt.Errorf("read the team label key from %s: %w", s.cfg.PolicyParams, err)
	}
	k, err := teams.ParseKeys(data[teams.ParamTeamLabel], data[teams.ParamOrgLabel])
	if err != nil {
		return teams.Keys{}, fmt.Errorf("the team label key in %s: %w", s.cfg.PolicyParams, err)
	}
	return k, nil
}

// teamEnabled reads whether a team is switched on from its GPUTeams, the
// most restrictive reading (teams.Lookup), as admission and the controller
// do. No GPUTeam, or a GPUTeam kind the API server does not serve, means on.
func (s *Server) teamEnabled(ctx context.Context, team string) (bool, error) {
	var list v1alpha1.GPUTeamList
	if err := s.kube.List(ctx, &list); err != nil {
		if meta.IsNoMatchError(err) {
			return true, nil
		}
		return false, fmt.Errorf("list GPUTeams: %w", err)
	}
	return teams.Lookup(list.Items, team).Enabled, nil
}

// accessWithdrawn says, in a few words, why an assignment lost its team
// access (condition TeamAccess False), or "" when it has not. current is the
// namespace's team now, "" when not known.
func accessWithdrawn(ga *v1alpha1.GPUReservation, current string) string {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionTeamAccess)
	if c == nil || c.Status != "False" {
		return ""
	}
	switch c.Reason {
	case v1alpha1.ReasonNoTeamLabel:
		return "no team label"
	case v1alpha1.ReasonTeamChanged:
		if current == "" || current == ga.Status.Team {
			return "moved from team " + ga.Status.Team + " to another team"
		}
		return "moved from team " + ga.Status.Team + " to team " + current
	case v1alpha1.ReasonTeamDisabled:
		return "team " + ga.Status.Team + " switched off"
	default:
		return c.Reason
	}
}

// renewableByTeam reports whether the assignment's team access allows a
// renewal: TeamAccess True, or not set yet (an assignment not yet admitted).
func renewableByTeam(ga *v1alpha1.GPUReservation) bool {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionTeamAccess)
	return c == nil || c.Status == "True"
}
