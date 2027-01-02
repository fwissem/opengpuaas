package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
)

const (
	// CSRFCookieName is the cookie holding the token. The __Host- prefix
	// makes the browser accept it only when Secure, for path /, without a
	// Domain, so a sibling host cannot plant its own token.
	CSRFCookieName = "__Host-opengpuaas-csrf"
	// CSRFFieldName is the form field that carries the token back.
	CSRFFieldName = "csrf_token"
	// CSRFHeaderName is the header that may carry it instead.
	CSRFHeaderName = "X-CSRF-Token"

	csrfNonceBytes = 32
	csrfKeyBytes   = 32
)

// CSRF errors returned by CSRF.Verify.
var (
	ErrCSRFMissingCookie = errors.New("csrf: missing or invalid cookie")
	ErrCSRFMissingToken  = errors.New("csrf: missing token")
	ErrCSRFMismatch      = errors.New("csrf: token mismatch")
	ErrCSRFCrossSite     = errors.New("csrf: cross-site request")
)

// CSRF issues and checks double-submit tokens bound to the user: a token is
// a random nonce and an HMAC, under a per-process random key, of the nonce
// and the identity's Key. A token planted by someone else, or issued to
// another user, does not verify. The key lives only in memory, so tokens
// stop verifying when the process restarts and are not shared between
// replicas: the page then issues a new one.
type CSRF struct {
	key []byte
}

// NewCSRF returns a CSRF with a fresh random key.
func NewCSRF() (*CSRF, error) {
	key := make([]byte, csrfKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return &CSRF{key: key}, nil
}

// Token returns the request's token if its cookie holds one valid for id,
// or issues a new one in a cookie on w. The page renders the token into each
// form's CSRFFieldName field.
func (c *CSRF) Token(w http.ResponseWriter, r *http.Request, id Identity) (string, error) {
	if ck, err := r.Cookie(CSRFCookieName); err == nil && c.valid(ck.Value, id) {
		return ck.Value, nil
	}
	return c.Issue(w, id)
}

// Issue sets a new token for id in a cookie on w and returns it.
func (c *CSRF) Issue(w http.ResponseWriter, id Identity) (string, error) {
	nonce := make([]byte, csrfNonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(nonce) + "." + base64.RawURLEncoding.EncodeToString(c.mac(nonce, id))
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

// Verify checks a state-changing request made by id: the cookie must hold a
// token valid for id, and the CSRFHeaderName header, or else the
// CSRFFieldName form field, must carry the same token. A request the
// browser marks as cross-site (Sec-Fetch-Site) is refused whatever its
// token. Reading the form field parses the body: the caller limits its size
// first (http.MaxBytesReader).
func (c *CSRF) Verify(r *http.Request, id Identity) error {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
	default:
		return ErrCSRFCrossSite
	}
	ck, err := r.Cookie(CSRFCookieName)
	if err != nil || !c.valid(ck.Value, id) {
		return ErrCSRFMissingCookie
	}
	sent := r.Header.Get(CSRFHeaderName)
	if sent == "" {
		sent = r.PostFormValue(CSRFFieldName)
	}
	if sent == "" {
		return ErrCSRFMissingToken
	}
	if subtle.ConstantTimeCompare([]byte(sent), []byte(ck.Value)) != 1 {
		return ErrCSRFMismatch
	}
	return nil
}

func (c *CSRF) mac(nonce []byte, id Identity) []byte {
	m := hmac.New(sha256.New, c.key)
	m.Write(nonce)
	m.Write([]byte{0})
	m.Write([]byte(id.Key()))
	return m.Sum(nil)
}

// valid reports whether token is well formed and was issued to id.
func (c *CSRF) valid(token string, id Identity) bool {
	n, s, ok := strings.Cut(token, ".")
	if !ok {
		return false
	}
	nonce, err := base64.RawURLEncoding.DecodeString(n)
	if err != nil || len(nonce) != csrfNonceBytes {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(sig) != sha256.Size {
		return false
	}
	return hmac.Equal(sig, c.mac(nonce, id))
}

// ClearCSRFCookie removes the token's cookie from the browser (sign-out).
// The attributes are those of Issue, which the __Host- prefix requires.
func ClearCSRFCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     CSRFCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}
