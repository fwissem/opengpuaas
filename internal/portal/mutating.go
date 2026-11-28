package portal

import (
	"context"
	"net/http"

	"github.com/fwissem/dra-gpu-portal/internal/auth"
)

// MaxWriteBodyBytes bounds the body of a state-changing request.
const MaxWriteBodyBytes = 1 << 20

// FreshChecker is all a state-changing handler may use to check rights: the
// checks that read no cache. The cached methods are deliberately absent, so
// a write cannot rest on an answer given before a right was revoked.
type FreshChecker interface {
	CanFresh(ctx context.Context, id auth.Identity, verb, group, resource, namespace, name string) (bool, error)
	CanCreatePodsFresh(ctx context.Context, id auth.Identity, namespace string) (bool, error)
	IsAdminFresh(ctx context.Context, id auth.Identity) (bool, error)
	UserNamespacesFresh(ctx context.Context, id auth.Identity) ([]Namespace, error)
}

// freshView exposes only the fresh methods of the checker and the namespace
// finder.
type freshView struct {
	checker    *auth.Checker
	namespaces *Namespaces
}

func (v freshView) CanFresh(ctx context.Context, id auth.Identity, verb, group, resource, namespace, name string) (bool, error) {
	return v.checker.CanFresh(ctx, id, verb, group, resource, namespace, name)
}

func (v freshView) CanCreatePodsFresh(ctx context.Context, id auth.Identity, namespace string) (bool, error) {
	return v.checker.CanCreatePodsFresh(ctx, id, namespace)
}

func (v freshView) IsAdminFresh(ctx context.Context, id auth.Identity) (bool, error) {
	return v.checker.IsAdminFresh(ctx, id)
}

func (v freshView) UserNamespacesFresh(ctx context.Context, id auth.Identity) ([]Namespace, error) {
	return v.namespaces.UserNamespacesFresh(ctx, id)
}

// MutatingFunc handles a state-changing request on behalf of id, checking
// rights only through fresh.
type MutatingFunc func(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker)

// mutatingHandler is the only handler type a write route may have; the
// route-table test checks it.
type mutatingHandler struct {
	s *Server
	h MutatingFunc
}

// mutating wraps a state-changing handler. Every non-GET route must be
// registered through it. In order, it limits the body to MaxWriteBodyBytes,
// reviews the token again (AuthenticateFresh, no cached identity), checks
// the CSRF token bound to that identity (403 when it fails), and hands the
// handler only the FreshChecker view.
func (s *Server) mutating(h MutatingFunc) http.Handler {
	return &mutatingHandler{s: s, h: h}
}

func (m *mutatingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s := m.s
	r.Body = http.MaxBytesReader(w, r.Body, MaxWriteBodyBytes)
	id, err := s.authn.AuthenticateFresh(r)
	if err != nil {
		s.log.Info("authentication refused", "path", r.URL.Path, "reason", err.Error())
		auth.WriteAuthError(w, err)
		return
	}
	if info, ok := r.Context().Value(requestInfoKey{}).(*requestInfo); ok {
		info.user = id.User
	}
	if err := s.csrf.Verify(r, id); err != nil {
		s.log.Info("csrf check failed", "path", r.URL.Path, "user", id.User, "reason", err.Error())
		plain(w, http.StatusForbidden, "forbidden")
		return
	}
	m.h(w, r.WithContext(auth.WithIdentity(r.Context(), id)), id, freshView{checker: s.checker, namespaces: s.namespaces})
}
