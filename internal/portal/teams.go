package portal

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// KeysFunc returns the team label keys in force.
type KeysFunc func(context.Context) (teams.Keys, error)

// TeamKeys reads the team label keys from the policy parameters (teamLabel,
// organisationLabel) on every call, as admission reads them, so a key change
// applies on the next request. With no parameters configured (params has no
// name) the key is the default one. A missing, unreadable or invalid
// ConfigMap is an error: the portal then offers no namespace rather than
// guess.
func TeamKeys(r client.Reader, params types.NamespacedName) KeysFunc {
	return func(ctx context.Context) (teams.Keys, error) {
		if params.Name == "" {
			return teams.Keys{Team: teams.DefaultTeamKey}, nil
		}
		var cm corev1.ConfigMap
		if err := r.Get(ctx, params, &cm); err != nil {
			return teams.Keys{}, fmt.Errorf("read the team label key from %s: %w", params, err)
		}
		k, err := teams.ParseKeys(cm.Data[teams.ParamTeamLabel], cm.Data[teams.ParamOrgLabel])
		if err != nil {
			return teams.Keys{}, fmt.Errorf("the team label key in %s: %w", params, err)
		}
		return k, nil
	}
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
