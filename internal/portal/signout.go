package portal

import (
	"net/http"

	"github.com/fwissem/dra-gpu-portal/internal/auth"
)

// Sign-out, from the header's Sign out control:
//
//  1. POST /sign-out is a write like any other (s.mutating: public origin,
//     fresh token review, CSRF token), so that another site cannot sign a
//     user out through the portal. It clears the portal's CSRF and relogin
//     cookies and puts the forwarded token in the authenticator's deny set
//     (auth.Authenticator.Revoke) until its expiry, so that a copy of the
//     proxy's session cookie no longer reaches the portal. The deny set is
//     per process: with several replicas each holds its own.
//  2. It answers 303 to signOutPath, the oauth-proxy's sign-out, which
//     clears the proxy's cookie and redirects to /. Without a session the
//     proxy sends the browser to the OpenShift OAuth server with
//     approval_prompt=force, so the login page asks for the password again
//     even while the OAuth server's own session lasts: the OAuth server's
//     session needs no ending of its own.
//
// While writes are disabled (no public URL) the header links to GET
// /sign-out, which answers the same 303 without clearing or revoking
// anything: it grants no power a cross-site page lacks, since GET
// signOutPath, the proxy's, needs no token either.
//
// The target is fixed; nothing is read from the request.
const routeSignOut = "/sign-out"

// handleSignOut is POST /sign-out (see the comment at the top of this file).
func (s *Server) handleSignOut(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	auth.ClearCSRFCookie(w)
	setReloginCookie(w, -1)
	if err := s.authn.Revoke(r); err != nil {
		// The token was just reviewed, so this does not happen.
		s.log.Error("signing out: the token could not be revoked", "user", id.User, "error", err)
	}
	s.log.Info("signed out", "user", id.User)
	toProxySignOut(w)
}

// handleSignOutLink is GET /sign-out, the header's link while writes are
// disabled: the proxy's sign-out, without clearing or revoking anything.
func (s *Server) handleSignOutLink(w http.ResponseWriter, _ *http.Request) {
	toProxySignOut(w)
}

func toProxySignOut(w http.ResponseWriter) {
	w.Header().Set("Location", signOutPath)
	w.WriteHeader(http.StatusSeeOther)
}
