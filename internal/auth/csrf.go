package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
)

const (
	// CSRFCookieName is the cookie holding the token. The __Host- prefix
	// makes the browser accept it only when Secure, for path /, without a
	// Domain, so a sibling host cannot plant its own token.
	CSRFCookieName = "__Host-gaas-csrf"
	// CSRFFieldName is the form field that carries the token back.
	CSRFFieldName = "csrf_token"
	// CSRFHeaderName is the header that may carry it instead.
	CSRFHeaderName = "X-CSRF-Token"

	csrfTokenBytes = 32
)

// CSRF errors returned by VerifyCSRF.
var (
	ErrCSRFMissingCookie = errors.New("csrf: missing cookie")
	ErrCSRFMissingToken  = errors.New("csrf: missing token")
	ErrCSRFMismatch      = errors.New("csrf: token mismatch")
	ErrCSRFCrossSite     = errors.New("csrf: cross-site request")
)

// CSRFToken returns the request's token if its cookie holds a well-formed
// one, or issues a new one in a cookie on w. The page renders the token into
// each form's CSRFFieldName field (double-submit cookie).
func CSRFToken(w http.ResponseWriter, r *http.Request) (string, error) {
	if c, err := r.Cookie(CSRFCookieName); err == nil && validToken(c.Value) {
		return c.Value, nil
	}
	return IssueCSRFToken(w)
}

// IssueCSRFToken sets a new random token in a cookie on w and returns it.
func IssueCSRFToken(w http.ResponseWriter) (string, error) {
	b := make([]byte, csrfTokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	http.SetCookie(w, &http.Cookie{
		Name:     CSRFCookieName,
		Value:    token,
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	return token, nil
}

// VerifyCSRF checks a state-changing request: the token in the
// CSRFHeaderName header, or else in the CSRFFieldName form field, must equal
// the cookie's. A request the browser marks as cross-site (Sec-Fetch-Site)
// is refused whatever its token. Reading the form field parses the body: the
// caller limits its size first (http.MaxBytesReader).
func VerifyCSRF(r *http.Request) error {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
	default:
		return ErrCSRFCrossSite
	}
	c, err := r.Cookie(CSRFCookieName)
	if err != nil || !validToken(c.Value) {
		return ErrCSRFMissingCookie
	}
	sent := r.Header.Get(CSRFHeaderName)
	if sent == "" {
		sent = r.PostFormValue(CSRFFieldName)
	}
	if sent == "" {
		return ErrCSRFMissingToken
	}
	if subtle.ConstantTimeCompare([]byte(sent), []byte(c.Value)) != 1 {
		return ErrCSRFMismatch
	}
	return nil
}

// validToken reports whether s has the shape of an issued token.
func validToken(s string) bool {
	b, err := base64.RawURLEncoding.DecodeString(s)
	return err == nil && len(b) == csrfTokenBytes
}
