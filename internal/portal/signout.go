package portal

import (
	"errors"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/fwissem/opengpuaas/internal/auth"
)

// Sign-out, from the header's Sign out control:
//
//  1. POST /sign-out is a write like any other (s.mutating: public origin,
//     fresh token review, CSRF token), so that another site cannot sign a
//     user out through the portal. It clears the portal's CSRF and relogin
//     cookies and puts the forwarded token in the authenticator's deny set
//     (auth.Authenticator.Revoke) until its expiry: a copy of the proxy's
//     session cookie then is refused by this replica (the deny set is per
//     process; each replica holds its own).
//  2. It answers 200 with the "Signed out" page, which moves on to
//     signOutPath, the oauth-proxy's sign-out, by a meta refresh and a link,
//     not by a redirect: browsers apply the submitting page's form-action
//     'self' to every redirect of a form's navigation, and the proxy's chain
//     ends at the OAuth server, another origin. The proxy clears its cookie
//     and redirects to /; without a session it sends the browser to the
//     OpenShift OAuth server with approval_prompt=force, so the login page
//     asks for the password again even while the OAuth server's own session
//     lasts: that session needs no ending of its own.
//
// GET /sign-out, the header's link when the page has no CSRF token, shows a
// page holding the POST form; it revokes nothing. While writes are disabled
// (no public URL), every POST is refused, and GET /sign-out answers 303 to
// signOutPath instead: that grants no power a cross-site page lacks, since
// GET signOutPath, the proxy's, needs no token either.
//
// Every target is fixed; nothing is read from the request.
const routeSignOut = "/sign-out"

// signOutPage is the data of the sign-out pages.
type signOutPage struct {
	// Done: the portal's part is done (POST); else the page asks to confirm
	// with the POST form (GET).
	Done bool
}

// handleSignOut is POST /sign-out (see the comment at the top of this file).
func (s *Server) handleSignOut(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	// A sign-out the deny list refuses (the user's share of it, or the whole
	// list, holds only tokens still valid: F13) is not done: the user is told
	// they are still signed in, and the cookies stay.
	if err := s.authn.Revoke(r, id); err != nil {
		s.signOutRefused(id.User, err)
		s.refuse(w, r, refusal{code: http.StatusServiceUnavailable, plain: "the sign-out could not be recorded: you are still signed in",
			title: "Not signed out", text: "The sign-out could not be recorded, so you are still signed in. Sign out again in a minute; if it keeps failing, tell an administrator."})
		return
	}
	auth.ClearCSRFCookie(w)
	setReloginCookie(w, -1)
	s.log.Info("signed out", "user", id.User)
	// No user: the page shows nobody signed in and offers no form.
	s.render(w, r, "signout", pageData{SignOut: &signOutPage{Done: true}})
}

// signOutsRefused counts the sign-outs the deny list refused (F13), by
// reason: user (the user's share of the list holds only valid tokens), list
// (the whole list does, which refuses every sign-out until entries expire)
// or other.
//
// PromQL: sum by (reason) (increase(opengpuaas_portal_signouts_refused_total[1h]))
// Alert idea: any increase with reason="list".
var signOutsRefused = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "opengpuaas_portal_signouts_refused_total",
	Help: "Sign-outs the portal could not record, the user staying signed in, by reason (user, list, other).",
}, []string{"reason"})

// signOutRefused counts a refused sign-out and logs it: every time, except
// for a full list, logged at most once a minute since it refuses every
// sign-out.
func (s *Server) signOutRefused(user string, err error) {
	reason := "other"
	switch {
	case errors.Is(err, auth.ErrRevokedUserFull):
		reason = "user"
	case errors.Is(err, auth.ErrRevokedListFull):
		reason = "list"
		now, last := s.now().UnixNano(), s.signOutFullLogged.Load()
		if now-last < int64(time.Minute) || !s.signOutFullLogged.CompareAndSwap(last, now) {
			signOutsRefused.WithLabelValues(reason).Inc()
			return
		}
	}
	signOutsRefused.WithLabelValues(reason).Inc()
	s.log.Error("signing out: the token could not be revoked", "user", user, "reason", reason, "error", err)
}

// handleSignOutPage is GET /sign-out: the page holding the POST form, or,
// while writes are disabled, the proxy's sign-out at once. It clears and
// revokes nothing.
func (s *Server) handleSignOutPage(w http.ResponseWriter, r *http.Request) {
	if s.publicOrigin == "" {
		w.Header().Set("Location", signOutPath)
		w.WriteHeader(http.StatusSeeOther)
		return
	}
	id, _ := auth.FromContext(r.Context())
	admin, err := s.checker.IsAdmin(r.Context(), id)
	if err != nil {
		s.log.Warn("admin check failed", "user", id.User, "error", err)
	}
	tok, err := s.csrf.Token(w, r, id)
	if err != nil {
		s.log.Error("issuing a CSRF token failed", "error", err)
		s.refuseInternal(w, r)
		return
	}
	s.render(w, r, "signout", pageData{User: id.User, Admin: admin, CSRF: tok, SignOut: &signOutPage{}})
}
