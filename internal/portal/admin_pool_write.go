package portal

import (
	"context"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
)

// SetPoolClasses sets how the managed pools are listed with an administrator's
// own token; without it the pages show the pools the portal knows by name.
func (s *Server) SetPoolClasses(list PoolClassLister) { s.poolClasses = list }

// poolRight is what an administrator of the portal may do with managed pools.
type poolRight int

const (
	// poolRightNone: not a cluster administrator.
	poolRightNone poolRight = iota
	// poolRightOldSession: one, but the token of the session cannot carry the
	// rights on the pools.
	poolRightOldSession
	poolRightYes
)

// poolRights asks whether id, an administrator of the portal, may do verb on
// the managed pools. A person to whom somebody bound the pool role has the last
// two rights: only a cluster administrator has the first. The scopes of the
// session come last, and only choose the words: the API server refuses a token
// without the scope in any case. An error comes with poolRightNone.
func poolRights(ctx context.Context, can accessReview, id auth.Identity, verb string) (poolRight, error) {
	for _, ask := range []struct{ verb, group, resource string }{
		{"escalate", "rbac.authorization.k8s.io", "clusterroles"},
		{verb, v1alpha1.GroupVersion.Group, poolClassResource.Resource},
		{"administer", v1alpha1.GroupVersion.Group, poolClassResource.Resource + "/admin"},
	} {
		if ok, err := can(ctx, id, ask.verb, ask.group, ask.resource, "", ""); err != nil || !ok {
			return poolRightNone, err
		}
	}
	if !id.MayUseRole(auth.PoolEditorRole) {
		return poolRightOldSession, nil
	}
	return poolRightYes, nil
}

// poolRightsWhy says why a page offers id no change of a managed pool; empty:
// it may.
func (s *Server) poolRightsWhy(ctx context.Context, id auth.Identity, verb string) string {
	right, err := poolRights(ctx, s.checker.CanFresh, id, verb)
	switch {
	case err != nil:
		s.log.Warn("access review failed: the pools are shown without a way to change them", "user", id.User, "error", err)
		return "Your rights cannot be checked now, so nothing is offered to change here."
	case right == poolRightNone:
		return "Only a cluster administrator creates, changes or deletes a pool."
	case right == poolRightOldSession:
		return "Sign out and sign in again to manage pools. If this stays, the role " + auth.PoolEditorRole + " is missing from the cluster."
	}
	return ""
}
