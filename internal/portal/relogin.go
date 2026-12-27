package portal

import (
	"errors"
	"net/http"
	"strings"

	"github.com/fwissem/opengpuaas/internal/auth"
)

// The way back to a usable login when the proxy holds a session whose
// token the portal refuses.
//
// The oauth-proxy sends a request without a session to the OpenShift login
// itself; a request reaches the portal only with a session. When the portal
// refuses the session's token (minted for another OAuth client, expired or
// revoked, other scopes, a user name that does not match), a redirect to the
// proxy's /oauth/start would loop: the proxy keeps its session and forwards
// the same token. The proxy's sign-out path drops the session and redirects
// to /, where the proxy starts a fresh login.
const (
	// signOutPath is the oauth-proxy's sign-out endpoint (the default
	// --proxy-prefix). It is the only place a refused page is sent to: a
	// fixed relative path, never a value from the request.
	signOutPath = "/oauth/sign_out"
	// reloginCookie marks a browser just sent to sign out. When a page is
	// refused again while it is set, the fresh login did not help, and the
	// portal shows a page instead of redirecting again.
	reloginCookie = "__Host-opengpuaas-relogin"
	// reloginMaxAge bounds, in seconds, the time a sign-out and a new login
	// may take before another refusal counts as a new one.
	reloginMaxAge = 120
)

// isPageRequest reports whether r is a browser asking for a page: GET or
// HEAD, outside /api/, accepting HTML (or saying nothing of what it
// accepts).
func isPageRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		return false
	}
	accept := r.Header.Values("Accept")
	if len(accept) == 0 {
		return true
	}
	for _, a := range accept {
		if strings.Contains(strings.ToLower(a), "text/html") {
			return true
		}
	}
	return false
}

func hasReloginCookie(r *http.Request) bool {
	_, err := r.Cookie(reloginCookie)
	return err == nil
}

func setReloginCookie(w http.ResponseWriter, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     reloginCookie,
		Value:    "1",
		Path:     "/",
		MaxAge:   maxAge,
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// clearRelogin removes the relogin cookie, when the request carries it,
// once an identity is accepted.
func clearRelogin(w http.ResponseWriter, r *http.Request) {
	if hasReloginCookie(r) {
		setReloginCookie(w, -1)
	}
}

// refuseIdentity answers a request whose identity Authenticate refused. An
// identity that could not be established (503), an API path and any other
// request than a page request get refuseAuth's answer (the plain body of
// auth.WriteAuthError on an API path, else the message page). A
// refused page request is sent to the proxy's sign-out, which starts a fresh
// login, once: refused again within reloginMaxAge, it gets a page with a
// link to sign in again. The reason logged never holds the token.
func (s *Server) refuseIdentity(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, auth.ErrUnavailable) || !isPageRequest(r) {
		s.log.Info("authentication refused", "path", r.URL.Path, "reason", auth.RefusalCategory(err))
		s.refuseAuth(w, r, err)
		return
	}
	if hasReloginCookie(r) {
		s.log.Info("authentication refused after a new login; showing the sign-in page", "path", r.URL.Path, "reason", auth.RefusalCategory(err))
		s.renderStatus(w, r, http.StatusUnauthorized, "relogin", pageData{})
		return
	}
	s.log.Info("authentication refused; sending the browser to sign out and log in again", "path", r.URL.Path, "reason", auth.RefusalCategory(err))
	setReloginCookie(w, reloginMaxAge)
	w.Header().Set("Location", signOutPath)
	w.WriteHeader(http.StatusFound)
}
