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

func (m *mutatingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s := m.s
	r.Body = http.MaxBytesReader(w, r.Body, MaxWriteBodyBytes)
	if !sameOrigin(r) {
		s.log.Info("cross-origin write refused", "path", r.URL.Path)
		plain(w, http.StatusForbidden, "forbidden")
		return
	}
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

// sameOrigin reports whether a state-changing request may come from where
// it says it comes from. Without an Origin header (not a browser, or an old
// one) the CSRF token alone decides. With one, its host must be the host
// the user addressed: the first X-Forwarded-Host value the router and the
// proxy pass on, else Host. "null" and unparsable origins are refused. A
// default port is ignored on both sides.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.Path != "" || u.User != nil {
		return false
	}
	want := r.Host
	if fwd := r.Header.Get("X-Forwarded-Host"); fwd != "" {
		want, _, _ = strings.Cut(fwd, ",")
	}
	want = strings.TrimSpace(want)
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
