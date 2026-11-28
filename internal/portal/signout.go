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

// Sign-out ends three sessions, in this order:
//
//  1. The portal's own cookies (the CSRF token and the relogin guard), in
//     the answer to POST /sign-out, a write like any other (s.mutating:
//     public origin, fresh token review, CSRF token), so that another site
//     cannot sign a user out through the portal.
//  2. The OpenShift OAuth server's login session (its cookie on the OAuth
//     server's host). It outlives the proxy's session for up to the OAuth
//     server's sessionMaxAgeSeconds after the password was entered, and while
//     it lasts the OAuth server answers the proxy's next authorization request
//     without asking for a password: signing out of the proxy alone would let
//     the next person at the browser in as the same user. The OAuth server's
//     logout endpoint takes only POST and redirects only to the console
//     afterwards, so the answer to POST /sign-out is a page whose script
//     (static/signout.js) posts to it in the background, and whose
//     Content-Security-Policy lets the page reach only that one other origin.
//  3. The oauth-proxy's session, by sending the browser to signOutPath. The
//     proxy clears its cookie and redirects to /, which, without a session,
//     starts a fresh login: the user sees the OpenShift login page.
//
// Every target is fixed (signOutPath) or configuration (OAuthLogoutURL);
// nothing is read from the request. Without OAuthLogoutURL, POST /sign-out
// answers 303 to signOutPath at once.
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

// signOutPage is the data of the sign-out page.
type signOutPage struct {
	// LogoutURL is the OAuth server's logout endpoint, OAuthLogoutURL.
	// The page then goes on to signOutPath, a constant of the template and
	// of static/signout.js.
	LogoutURL string
}

// handleSignOut is POST /sign-out: it clears the portal's cookies, then
// sends the browser on (see the comment at the top of this file).
func (s *Server) handleSignOut(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	auth.ClearCSRFCookie(w)
	setReloginCookie(w, -1)
	if s.oauthLogout == "" {
		s.log.Info("signed out; the OAuth server's logout endpoint is not known, its login session stays", "user", id.User)
		w.Header().Set("Location", signOutPath)
		w.WriteHeader(http.StatusSeeOther)
		return
	}
	s.log.Info("signed out", "user", id.User)
	w.Header().Set("Content-Security-Policy", signOutCSP(s.oauthOrigin))
	// No user: the page shows nobody signed in and offers no form.
	s.renderStatus(w, r, http.StatusOK, "signout", pageData{SignOut: &signOutPage{LogoutURL: s.oauthLogout}})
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
