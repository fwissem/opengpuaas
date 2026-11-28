package portal

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"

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
	// admin makes the route an Admin view write (mutatingAdmin).
	admin bool
}

// mutating wraps a state-changing handler. Every non-GET route must be
// registered through it. In order, it limits the body to MaxWriteBodyBytes,
// refuses a cross-origin request (sameOrigin, 403), reviews the token again
// (AuthenticateFresh, no cached identity), checks the CSRF token bound to
// that identity (403 when it fails), and hands the handler only the
// FreshChecker view.
func (s *Server) mutating(h MutatingFunc) http.Handler {
	return &mutatingHandler{s: s, h: h}
}

// mutatingAdmin is mutating for a write of the Admin view. Right after the
// fresh review of the token, and before the Origin and CSRF checks, it asks
// IsAdminFresh: a user who is not an administrator gets 404, whatever the
// request carries, so the admin routes are not advertised. The handler may
// rely on the user being an administrator at the time of the request.
func (s *Server) mutatingAdmin(h MutatingFunc) http.Handler {
	return &mutatingHandler{s: s, h: h, admin: true}
}

func (m *mutatingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s := m.s
	r.Body = http.MaxBytesReader(w, r.Body, MaxWriteBodyBytes)
	authenticate := func() (auth.Identity, bool) {
		id, err := s.authn.AuthenticateFresh(r)
		if err != nil {
			s.log.Info("authentication refused", "path", r.URL.Path, "reason", err.Error())
			auth.WriteAuthError(w, err)
			return auth.Identity{}, false
		}
		if info, ok := r.Context().Value(requestInfoKey{}).(*requestInfo); ok {
			info.user = id.User
		}
		return id, true
	}
	var id auth.Identity
	if m.admin {
		var ok bool
		if id, ok = authenticate(); !ok {
			return
		}
		if !s.requireAdmin(w, r, id) {
			return
		}
	}
	if !sameOrigin(r) {
		s.log.Info("cross-origin write refused", "path", r.URL.Path)
		plain(w, http.StatusForbidden, "forbidden")
		return
	}
	if !m.admin {
		var ok bool
		if id, ok = authenticate(); !ok {
			return
		}
	}
	if err := s.csrf.Verify(r, id); err != nil {
		s.log.Info("csrf check failed", "path", r.URL.Path, "user", id.User, "reason", err.Error())
		plain(w, http.StatusForbidden, "forbidden")
		return
	}
	m.h(w, r.WithContext(auth.WithIdentity(r.Context(), id)), id, freshView{checker: s.checker, namespaces: s.namespaces})
}

// sameOrigin reports whether a state-changing request may come from where
// it says it comes from. Without an Origin header (not a browser, or an old
// one) the CSRF token alone decides. With one, its host must be the host
// the user addressed, the request's Host (the oauth-proxy passes the
// route host on; X-Forwarded-Host is not consulted, since a client may set
// it). "null" and unparsable origins are refused. A default port is ignored
// on both sides.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.Path != "" || u.User != nil {
		return false
	}
	want := strings.TrimSpace(r.Host)
	if want == "" {
		return false
	}
	return strings.EqualFold(canonicalHost(u.Host, u.Scheme), canonicalHost(want, u.Scheme))
}

// canonicalHost strips the scheme's default port from host.
func canonicalHost(host, scheme string) string {
	h, port, err := net.SplitHostPort(host)
	if err != nil {
		return host
	}
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		if strings.Contains(h, ":") {
			return "[" + h + "]"
		}
		return h
	}
	return host
}
