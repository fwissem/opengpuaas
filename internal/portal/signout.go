package portal

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/fwissem/dra-gpu-portal/internal/auth"
)

// Sign-out ends four things, in this order:
//
//  1. The portal's own state, in the answer to POST /sign-out, a write like
//     any other (s.mutating: public origin, fresh token review, CSRF token),
//     so that another site cannot sign a user out through the portal: the
//     CSRF and relogin cookies are cleared, and the forwarded token is put in
//     the authenticator's deny set (auth.Authenticator.Revoke) until its
//     expiry, so that a copy of the proxy's cookie no longer reaches the
//     portal. The deny set is per process: with several replicas each holds
//     its own.
//  2. The OpenShift OAuth server's login session (its cookie on the OAuth
//     server's host). It outlives the proxy's session for up to the OAuth
//     server's sessionMaxAgeSeconds after the password was entered, and while
//     it lasts the OAuth server answers the proxy's next authorization request
//     without asking for a password: signing out of the proxy alone would let
//     the next person at the browser in as the same user. The OAuth server's
//     logout endpoint takes only POST and redirects only to the console
//     afterwards, so the sign-out page's script (static/signout.js) posts to
//     it in the background; the page's Content-Security-Policy lets it reach
//     only that one other origin. This works only when the portal's Route is
//     same-site with the OAuth server's (the default, both under the
//     cluster's application domain): the browser applies the cookie the
//     answer clears only then.
//  3. The oauth-proxy's session, by sending the browser to signOutPath. The
//     proxy clears its cookie and redirects to /, which, without a session,
//     starts a fresh login: the user sees the OpenShift login page.
//
// When the logout URL is not known (yet: main retries the discovery), the
// page warns that OpenShift may sign the user back in for a few minutes.
// While writes are disabled (no public URL) the header links to GET
// /sign-out, which shows the same page without step 1: it grants no power a
// cross-site page lacks, since GET signOutPath, the proxy's, needs no token
// either.
//
// Every target is fixed (signOutPath) or configuration (the logout URL);
// nothing is read from the request.
const (
	routeSignOut = "/sign-out"
	// oauthLogoutPath is the path of the OAuth server's logout endpoint,
	// under its issuer URL.
	oauthLogoutPath = "/logout"
	// OAuthMetadataPath is where the API server publishes the OAuth
	// server's metadata (RFC 8414), the issuer among them.
	OAuthMetadataPath = "/.well-known/oauth-authorization-server"
)

// pageCSP is the Content-Security-Policy of every response (securityHeaders).
const pageCSP = "default-src 'self'; frame-ancestors 'none'; form-action 'self'"

// signOutCSP is the policy of the sign-out page: pageCSP, and connections to
// the OAuth server's origin as well, for the logout POST of signout.js.
func signOutCSP(oauthOrigin string) string {
	return "default-src 'self'; connect-src 'self' " + oauthOrigin + "; frame-ancestors 'none'; form-action 'self'"
}

// oauthLogout is the OAuth server's logout URL, checked, and its origin.
type oauthLogout struct {
	url, origin string
}

// SetOAuthLogoutURL sets the OAuth server's logout URL the sign-out page
// posts to (main sets it once discovered). An invalid URL is an error and
// changes nothing.
func (s *Server) SetOAuthLogoutURL(raw string) error {
	u, o, err := ParseOAuthLogoutURL(raw)
	if err != nil {
		return err
	}
	s.oauthLogout.Store(&oauthLogout{url: u, origin: o})
	return nil
}

// signOutPage is the data of the sign-out page.
type signOutPage struct {
	// LogoutURL is the OAuth server's logout endpoint; empty when unknown.
	// The page then goes on to signOutPath, a constant of the template and
	// of static/signout.js.
	LogoutURL string
}

// handleSignOut is POST /sign-out: it ends the portal's part (see the
// comment at the top of this file) and shows the sign-out page.
func (s *Server) handleSignOut(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	auth.ClearCSRFCookie(w)
	setReloginCookie(w, -1)
	if err := s.authn.Revoke(r); err != nil {
		// The token was just reviewed, so this does not happen.
		s.log.Error("signing out: the token could not be revoked", "user", id.User, "error", err)
	}
	s.log.Info("signed out", "user", id.User, "oauthLogoutKnown", s.oauthLogout.Load() != nil)
	s.renderSignOut(w, r)
}

// handleSignOutPage is GET /sign-out, the header's link while writes are
// disabled: the sign-out page, without clearing or revoking anything.
func (s *Server) handleSignOutPage(w http.ResponseWriter, r *http.Request) {
	s.renderSignOut(w, r)
}

func (s *Server) renderSignOut(w http.ResponseWriter, r *http.Request) {
	page := &signOutPage{}
	if l := s.oauthLogout.Load(); l != nil {
		page.LogoutURL = l.url
		w.Header().Set("Content-Security-Policy", signOutCSP(l.origin))
	}
	// No user: the page shows nobody signed in and offers no form.
	s.renderStatus(w, r, http.StatusOK, "signout", pageData{SignOut: page})
}

// ParseOAuthLogoutURL checks the OAuth server's logout URL (https, a host,
// a path, no query, fragment or user information) and returns it, without
// surrounding white space, and its canonical origin.
func ParseOAuthLogoutURL(s string) (string, string, error) {
	s = strings.TrimSpace(s)
	u, err := url.Parse(s)
	switch {
	case err != nil:
		return "", "", fmt.Errorf("OAuth logout URL %q is not a URL", s)
	case !strings.EqualFold(u.Scheme, "https"):
		return "", "", fmt.Errorf("OAuth logout URL %q: the scheme must be https", s)
	case u.Opaque != "" || u.Host == "":
		return "", "", fmt.Errorf("OAuth logout URL %q has no host", s)
	case u.User != nil:
		return "", "", fmt.Errorf("OAuth logout URL %q must not hold user information", s)
	case u.Path == "" || u.Path == "/":
		return "", "", fmt.Errorf("OAuth logout URL %q has no path (the OAuth server's is %s)", s, oauthLogoutPath)
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(s, "#"):
		return "", "", fmt.Errorf("OAuth logout URL %q must have no query or fragment", s)
	}
	origin, ok := canonicalOrigin(u.Scheme, u.Host)
	if !ok {
		return "", "", fmt.Errorf("OAuth logout URL %q: the host must be a DNS name or an IP address and the port a number from 1 to 65535", s)
	}
	return s, origin, nil
}

// OAuthLogoutFromMetadata returns the OAuth server's logout URL from the
// OAuth metadata the API server publishes at OAuthMetadataPath: the issuer
// (https, no path) followed by oauthLogoutPath.
func OAuthLogoutFromMetadata(raw []byte) (string, error) {
	var meta struct {
		Issuer string `json:"issuer"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return "", fmt.Errorf("OAuth metadata: %w", err)
	}
	if meta.Issuer == "" {
		return "", errors.New("OAuth metadata: no issuer")
	}
	origin, err := ParsePublicURL(meta.Issuer)
	if err != nil {
		return "", fmt.Errorf("OAuth metadata: issuer: %w", err)
	}
	return origin + oauthLogoutPath, nil
}
