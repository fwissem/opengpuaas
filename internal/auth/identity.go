// Package auth resolves the user's identity from the access token the
// authenticating proxy forwards, and checks the user's rights with
// SubjectAccessReviews.
package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// DefaultTokenHeader is the header in which the oauth-proxy sidecar
	// passes the user's access token (--pass-access-token).
	DefaultTokenHeader = "X-Forwarded-Access-Token"
	// DefaultUserHeader is the header in which the proxy passes the user
	// name. It is only compared with the token's user, never trusted.
	DefaultUserHeader = "X-Forwarded-User"

	// GroupAuthenticated is the group every authenticated user belongs to.
	GroupAuthenticated = "system:authenticated"

	// MaxTokenLength is the longest token accepted, in bytes.
	MaxTokenLength = 8 << 10
	// MaxReviewGroups is the largest number of groups accepted from a
	// TokenReview.
	MaxReviewGroups = 1024
	// MaxIdentityCacheTTL caps how long a token's identity is reused.
	MaxIdentityCacheTTL = 5 * time.Minute

	// scopesExtraKey is the extra key in which OpenShift carries the scopes
	// of an OAuth token.
	scopesExtraKey = "scopes.authorization.openshift.io"
)

// ErrUnauthenticated is returned, wrapped, for a missing or invalid identity.
var ErrUnauthenticated = errors.New("unauthenticated")

// Identity is the user on whose behalf a request runs, as the API server's
// TokenReview returned it.
type Identity struct {
	User   string              `json:"user"`
	UID    string              `json:"uid,omitempty"`
	Groups []string            `json:"groups"`
	Extra  map[string][]string `json:"extra,omitempty"`
}

// Key identifies the identity in caches: everything a SubjectAccessReview's
// answer depends on (user, UID, groups and extra), hashed after the user.
func (id Identity) Key() string {
	h := sha256.New()
	write := func(s string) { h.Write([]byte(s)); h.Write([]byte{0}) }
	write(id.UID)
	groups := slices.Clone(id.Groups)
	slices.Sort(groups)
	for _, g := range groups {
		write("g:" + g)
	}
	keys := make([]string, 0, len(id.Extra))
	for k := range id.Extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range id.Extra[k] {
			write("e:" + k + "=" + v)
		}
	}
	return id.User + "\x00" + hex.EncodeToString(h.Sum(nil))
}

// TokenReviewer creates TokenReviews. The typed client-go
// TokenReviewInterface satisfies it.
type TokenReviewer interface {
	Create(ctx context.Context, review *authenticationv1.TokenReview, opts metav1.CreateOptions) (*authenticationv1.TokenReview, error)
}

// AuthenticatorOptions configures an Authenticator.
type AuthenticatorOptions struct {
	// TokenHeader carries the access token; DefaultTokenHeader when empty.
	TokenHeader string
	// UserHeader, when non-empty and present on a request, must equal the
	// token's user name.
	UserHeader string
	// AcceptBearer also takes the token from "Authorization: Bearer" when
	// the token header is absent.
	AcceptBearer bool
	// CacheTTL is how long a token's identity is reused, at most
	// MaxIdentityCacheTTL.
	CacheTTL time.Duration
	// Timeout bounds one TokenReview.
	Timeout time.Duration
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

// Authenticator resolves a request's identity with a TokenReview of the
// access token the proxy forwards.
//
// The user listener is bound to the loopback interface and its only client
// is the oauth-proxy sidecar in the same pod. The identity no longer rests on
// headers the proxy may or may not overwrite: the API server vouches for the
// token. Loopback still matters, because it keeps the path that carries
// users' tokens private to the pod.
//
// Tokens are never logged or stored: the cache key is the token's SHA-256.
// Only successful reviews are cached.
type Authenticator struct {
	reviewer TokenReviewer
	opts     AuthenticatorOptions
	cache    *Cache[Identity]
	flight   singleflight.Group
}

// NewAuthenticator returns an authenticator using reviewer.
func NewAuthenticator(reviewer TokenReviewer, opts AuthenticatorOptions) *Authenticator {
	if opts.TokenHeader == "" {
		opts.TokenHeader = DefaultTokenHeader
	}
	if opts.CacheTTL > MaxIdentityCacheTTL {
		opts.CacheTTL = MaxIdentityCacheTTL
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 15 * time.Second
	}
	return &Authenticator{reviewer: reviewer, opts: opts, cache: NewCache[Identity](opts.CacheTTL, DefaultCacheSize, opts.Now)}
}

// Authenticate returns the request's identity. It fails when the token is
// missing, malformed, given twice or refused by the API server, when the
// review fails, or when the user header is present and names someone else.
// Error messages never hold the token.
func (a *Authenticator) Authenticate(r *http.Request) (Identity, error) {
	token, err := a.token(r)
	if err != nil {
		return Identity{}, err
	}
	users := r.Header.Values(a.opts.UserHeader)
	if a.opts.UserHeader == "" {
		users = nil
	}
	if len(users) > 1 {
		return Identity{}, fmt.Errorf("%w: user header given %d times", ErrUnauthenticated, len(users))
	}

	sum := sha256.Sum256([]byte(token))
	key := hex.EncodeToString(sum[:])
	id, ok := a.cache.Get(key)
	if !ok {
		ctx := r.Context()
		if err := ctx.Err(); err != nil {
			return Identity{}, fmt.Errorf("%w: %w", ErrUnauthenticated, err)
		}
		ch := a.flight.DoChan(key, func() (any, error) {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.opts.Timeout)
			defer cancel()
			id, err := a.review(rctx, token)
			if err != nil {
				return Identity{}, err
			}
			a.cache.Set(key, id)
			return id, nil
		})
		select {
		case res := <-ch:
			if res.Err != nil {
				return Identity{}, res.Err
			}
			id = res.Val.(Identity)
		case <-ctx.Done():
			return Identity{}, fmt.Errorf("%w: %w", ErrUnauthenticated, ctx.Err())
		}
	}
	if len(users) == 1 && users[0] != id.User {
		return Identity{}, fmt.Errorf("%w: user header does not match the token", ErrUnauthenticated)
	}
	return id, nil
}

// token reads the access token from the token header or, when allowed and
// the header is absent, from a bearer Authorization header.
func (a *Authenticator) token(r *http.Request) (string, error) {
	values := r.Header.Values(a.opts.TokenHeader)
	if len(values) == 0 && a.opts.AcceptBearer {
		auths := r.Header.Values("Authorization")
		if len(auths) > 1 {
			return "", fmt.Errorf("%w: authorization header given %d times", ErrUnauthenticated, len(auths))
		}
		if len(auths) == 1 {
			scheme, tok, ok := strings.Cut(auths[0], " ")
			if !ok || !strings.EqualFold(scheme, "Bearer") {
				return "", fmt.Errorf("%w: authorization is not a bearer token", ErrUnauthenticated)
			}
			values = []string{tok}
		}
	}
	switch {
	case len(values) == 0:
		return "", fmt.Errorf("%w: no token", ErrUnauthenticated)
	case len(values) > 1:
		return "", fmt.Errorf("%w: token header given %d times", ErrUnauthenticated, len(values))
	}
	tok := values[0]
	if tok == "" {
		return "", fmt.Errorf("%w: empty token", ErrUnauthenticated)
	}
	if len(tok) > MaxTokenLength {
		return "", fmt.Errorf("%w: token longer than %d bytes", ErrUnauthenticated, MaxTokenLength)
	}
	if !b64token(tok) {
		return "", fmt.Errorf("%w: token holds invalid characters", ErrUnauthenticated)
	}
	return tok, nil
}

// b64token reports whether s has the token68 shape of RFC 6750, with "~"
// allowed (OpenShift tokens start with "sha256~").
func b64token(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case strings.IndexByte("-._~+/=", c) >= 0:
		default:
			return false
		}
	}
	return true
}

func (a *Authenticator) review(ctx context.Context, token string) (Identity, error) {
	res, err := a.reviewer.Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{Token: token},
	}, metav1.CreateOptions{})
	switch {
	case err != nil:
		return Identity{}, fmt.Errorf("%w: token review failed: %w", ErrUnauthenticated, err)
	case res == nil:
		return Identity{}, fmt.Errorf("%w: empty token review response", ErrUnauthenticated)
	case !res.Status.Authenticated:
		return Identity{}, fmt.Errorf("%w: token not authenticated", ErrUnauthenticated)
	case res.Status.User.Username == "":
		return Identity{}, fmt.Errorf("%w: token review without a user name", ErrUnauthenticated)
	case len(res.Status.User.Groups) > MaxReviewGroups:
		return Identity{}, fmt.Errorf("%w: more than %d groups", ErrUnauthenticated, MaxReviewGroups)
	}
	u := res.Status.User
	id := Identity{User: u.Username, UID: u.UID, Groups: slices.Clone(u.Groups)}
	if id.Groups == nil {
		id.Groups = []string{}
	}
	if len(u.Extra) > 0 {
		id.Extra = make(map[string][]string, len(u.Extra))
		for k, v := range u.Extra {
			id.Extra[k] = slices.Clone(v)
		}
	}
	return id, nil
}

type identityKey struct{}

// WithIdentity returns a context carrying id.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityKey{}, id)
}

// FromContext returns the identity WithIdentity stored.
func FromContext(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(Identity)
	return id, ok
}

// Middleware places the request's identity in its context, or answers 401
// with a plain body that says nothing about why. onError, when not nil,
// receives the reason (which never holds the token).
func (a *Authenticator) Middleware(next http.Handler, onError func(*http.Request, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := a.Authenticate(r)
		if err != nil {
			if onError != nil {
				onError(r, err)
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("unauthorized\n"))
			return
		}
		next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), id)))
	})
}

// sarExtra returns the extra attributes to put in a SubjectAccessReview:
// all but the OpenShift token scopes. The portal asks what the user may do,
// not what the token may do: the proxy's token carries only the identity
// and access-check scopes, and a review restricted to them would deny every
// action.
func (id Identity) sarExtra() map[string][]string {
	if len(id.Extra) == 0 {
		return nil
	}
	out := map[string][]string{}
	for k, v := range id.Extra {
		if k != scopesExtraKey {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
