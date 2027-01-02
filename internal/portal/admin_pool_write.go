package portal

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/poolguard"
)

// SetPoolClasses sets how the managed pools are listed, judged before a write
// and written, each with an administrator's own token. Without it the pages show
// the pools the portal knows by name.
func (s *Server) SetPoolClasses(list PoolClassLister, judge *PoolProposer, write *PoolClassWriter) {
	s.poolClasses, s.poolJudge, s.poolWriter = list, judge, write
}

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

// poolRightWords says why right is not enough; empty: it is.
func poolRightWords(right poolRight) string {
	switch right {
	case poolRightNone:
		return "Only a cluster administrator creates a pool, changes its nodes or deletes it."
	case poolRightOldSession:
		return "Sign out and sign in again to create a pool, change its nodes or delete it. If this stays, the role " + auth.PoolEditorRole + " is missing from the cluster."
	}
	return ""
}

// poolRightsWhy says why a page does not let id create a managed pool, change its
// nodes or delete it; empty: it may. The settings of a pool, closed or open too,
// are for every administrator of the portal.
func (s *Server) poolRightsWhy(ctx context.Context, id auth.Identity, verb string) string {
	right, err := poolRights(ctx, s.checker.CanFresh, id, verb)
	if err != nil {
		s.log.Warn("access review failed: the pools are shown without a way to create, change or delete one", "user", id.User, "error", err)
		return "Your rights cannot be checked now, so you cannot create a pool, change its nodes or delete it here."
	}
	return poolRightWords(right)
}

// allowPools asks, fresh, whether id may do verb on the managed pools. It writes
// the refusal and returns false otherwise.
func (s *Server) allowPools(w http.ResponseWriter, r *http.Request, id auth.Identity, can accessReview, verb string) bool {
	right, err := poolRights(r.Context(), can, id, verb)
	if err != nil {
		s.log.Error("access review failed", "user", id.User, "verb", verb, "resource", poolClassResource.Resource, "error", err)
		s.refuseUnavailable(w, r)
		return false
	}
	if why := poolRightWords(right); why != "" {
		s.log.Info("a managed pool is refused to an administrator of the portal", "path", r.URL.Path, "user", id.User, "verb", verb)
		s.refusePool(w, r, id, "", http.StatusForbidden, "Not allowed", why+" Nothing was changed.")
		return false
	}
	return true
}

// refusePool shows the message page of a refused change of the pool name, which
// leads back to its page, or without a name to Pools and cards.
func (s *Server) refusePool(w http.ResponseWriter, r *http.Request, id auth.Identity, name string, code int, title, msg string) {
	flow := assignmentFlow{back: routeAdminPools, backText: "Back to Pools and cards", active: "admin", section: "pools", admin: true}
	if name != "" {
		flow.back, flow.backText = poolAddress(name), "Open the page of the pool"
	}
	s.writeRefusedIn(w, r, id, flow, code, title, msg)
}

// poolAddress is the page of the pool name, a name of an object.
func poolAddress(name string) string { return routeAdminPools + "/" + name }

// poolProtection checks that the policy that guards the GPUPoolClasses is there
// and sees op. Without it anybody with a right on the kind could write one, and
// the operator would trust no pool.
func (s *Server) poolProtection(ctx context.Context, op admissionregistrationv1.OperationType) error {
	return s.policyGuards(ctx, poolguard.Policy, v1alpha1.GroupVersion.Group, v1alpha1.GroupVersion.Version, poolClassResource.Resource, op)
}

const poolUnguarded = "The protection of the pools is missing or cannot be read."

// poolGuarded is poolProtection before op on the pool name; it answers when the
// protection is not there.
func (s *Server) poolGuarded(w http.ResponseWriter, r *http.Request, id auth.Identity, name string, op admissionregistrationv1.OperationType) bool {
	err := s.poolProtection(r.Context(), op)
	if err != nil {
		s.log.Error("a pool was not changed: the write protection of the pools cannot be read, or does not guard this write", "user", id.User, "pool", name, "operation", op, "error", err)
		s.refusePool(w, r, id, name, http.StatusServiceUnavailable, "Not changed", poolUnguarded+" Nothing was changed. Try again.")
	}
	return err == nil
}

// The right to a write, asked again just before it.
var (
	errPoolRightGone   = errors.New("the administrator may not write the pool any more")
	errPoolRightUnread = errors.New("the rights of the administrator cannot be checked")
)

// poolWriteWords says how a write ended that was not made, for each end that the
// writer knows. Two of them leave nothing to say: the page of the pool shows it.
var poolWriteWords = []struct {
	err         error
	code        int
	title, text string
}{
	{ErrPoolNotConfirmed, http.StatusBadGateway, "Change not confirmed", "Change not confirmed. Open the page of the pool in a minute before you try again."},
	{ErrPoolMoving, http.StatusConflict, "Not changed", "The pool is changing. Nothing was changed. Try again."},
	{ErrPoolChanged, http.StatusConflict, "Changed meanwhile", "This is not the pool, or not the version of it, that you confirmed. Nothing was changed. Look at it again."},
	{ErrPoolUnreadable, http.StatusServiceUnavailable, "Not changed", "The pool cannot be read now. Nothing was changed. Try again."},
	{errPoolRightGone, http.StatusForbidden, "Not allowed", "You may not do this any more. Nothing was changed."},
	{errPoolRightUnread, http.StatusServiceUnavailable, "Not changed", "Your rights cannot be checked now. Nothing was changed. Try again."},
	{errReservationsUnread, http.StatusServiceUnavailable, "Not changed", "The reservations cannot be read now. Nothing was changed. Try again."},
	{ErrPoolGone, http.StatusNotFound, "No such pool", "There is no pool of this name any more. Nothing was changed."},
	{ErrPoolExists, http.StatusConflict, "Not created", "A pool with this technical name exists already. Nothing was changed."},
}

// poolWritten tells whether the write of the pool name, which returned err, was
// made. Otherwise it answers. The error is only logged: it can name an account
// or an address. attrs (key, value pairs) say which write it was, for the log
// of one that may have been made.
func (s *Server) poolWritten(w http.ResponseWriter, r *http.Request, id auth.Identity, name string, err error, attrs ...any) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, ErrPoolNotConfirmed) {
		s.log.Warn("admin write not confirmed: it may have been made", append([]any{"admin", id.User, "resource", poolClassResource.Resource, "object", name, "error", err}, attrs...)...)
	} else {
		s.log.Warn("a managed pool was not written", "user", id.User, "pool", name, "error", err)
	}
	switch {
	case errors.Is(err, ErrPoolAsWanted):
		redirectDone(w, r, poolAddress(name), "pool-as-wanted")
		return false
	case errors.Is(err, ErrPoolBeingDeleted):
		http.Redirect(w, r, poolAddress(name), http.StatusSeeOther)
		return false
	}
	for _, end := range poolWriteWords {
		if errors.Is(err, end.err) {
			s.refusePool(w, r, id, name, end.code, end.title, end.text)
			return false
		}
	}
	code, text := http.StatusBadGateway, "The cluster refused this change now. Nothing was changed. Try again."
	switch {
	case apierrors.IsUnauthorized(err):
		s.refuseAuth(w, r, fmt.Errorf("%w: the cluster refused the token", auth.ErrUnauthenticated))
		return false
	case apierrors.IsForbidden(err):
		code, text = http.StatusForbidden, "The cluster refused this change with your rights. Nothing was changed."
	case apierrors.IsInvalid(err):
		code, text = http.StatusUnprocessableEntity, "The cluster refused these values. Nothing was changed."
	}
	s.refusePool(w, r, id, "", code, "Change refused", text)
	return false
}
