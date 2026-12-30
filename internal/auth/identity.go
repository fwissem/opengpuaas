// Package auth resolves the user's identity from the access token the
// authenticating proxy forwards, and checks the user's rights with
// SubjectAccessReviews.
package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// DefaultTokenHeader is the header in which the oauth-proxy
	// passes the user's access token (--pass-access-token).
	DefaultTokenHeader = "X-Forwarded-Access-Token"
	// DefaultUserHeader is the header in which the proxy passes the user
	// name. It is only compared with the token's user, never trusted.
	DefaultUserHeader = "X-Forwarded-User"

	// LabelerRole is the ClusterRole a portal token is scoped to besides the
	// identity and access checks (decision 24): get and patch on namespaces,
	// bound to nobody, so the token can do no more than that, and only where
	// the user's own RBAC already allows it.
	LabelerRole = "opengpuaas-namespace-labeler"

	// DefaultRequiredScopes are the scopes the proxy asks for: the identity
	// and access checks, and the labeler role scope with which an
	// administrator sets a namespace's labels from the portal.
	DefaultRequiredScopes = "user:info,user:check-access,role:" + LabelerRole + ":*"

	// PoolEditorRole is the ClusterRole that also limits a portal token where
	// the login asks for the right to change pools (decision 123). It comes
	// with the operator's package and is bound to nobody.
	PoolEditorRole = "opengpuaas-pool-editor"

	// PoolScopes are those scopes: the ones above and the pool editor's.
	PoolScopes = DefaultRequiredScopes + ",role:" + PoolEditorRole + ":*"

	// GroupAuthenticated is the group every authenticated user belongs to.
	GroupAuthenticated = "system:authenticated"

	// MaxTokenLength is the longest token accepted, in bytes.
	MaxTokenLength = 8 << 10
	// MaxReviewGroups is the largest number of groups accepted from a
	// TokenReview.
	MaxReviewGroups = 1024
	// MaxIdentityCacheTTL caps how long a token's identity is reused.
	MaxIdentityCacheTTL = 5 * time.Minute
	// RefusedTokenTTL is how long a refused token is refused without a new
	// review.
	RefusedTokenTTL = 5 * time.Second

	// scopesExtraKey is the extra key in which OpenShift carries the scopes
	// of an OAuth token.
	scopesExtraKey = "scopes.authorization.openshift.io"
)

// ErrUnauthenticated is returned, wrapped, for a missing or invalid identity.
var ErrUnauthenticated = errors.New("unauthenticated")

// ErrUnavailable is returned, wrapped, when the identity could not be
// established because the token review failed or timed out: the request is
// answered 503, not 401, since the token is not known to be bad.
var ErrUnavailable = errors.New("identity unavailable")

var (
	errTokenScopes = fmt.Errorf("%w: token scopes are not the required ones", ErrUnauthenticated)
	errTokenClient = fmt.Errorf("%w: token issued to another OAuth client", ErrUnauthenticated)
)

// RefusalCategory returns only local, fixed diagnostics for authentication logs.
// A review outage may wrap external error text, so classify it first.
func RefusalCategory(err error) string {
	switch {
	case errors.Is(err, ErrUnavailable):
		return "identity unavailable"
	case errors.Is(err, errTokenScopes):
		return errTokenScopes.Error()
	case errors.Is(err, errTokenClient):
		return errTokenClient.Error()
	default:
		return "unauthenticated"
	}
}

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
	// RequiredScopes is the exact scope set (order-insensitive) a scoped
	// OpenShift token must carry; a token without scopes is accepted.
	RequiredScopes []string
	// AlsoAcceptedScopes is a second exact set that is accepted too: a login
	// from before or after the proxy changed what it asks for. Empty: none.
	AlsoAcceptedScopes []string
	// OAuthClient, when set, is the only OAuth client whose tokens are
	// accepted: after the TokenReview, the token's OAuthAccessToken object
	// is read through Tokens and must name this client and the reviewed
	// user. Empty disables the check (tests and bearer use only).
	OAuthClient string
	// Tokens reads OAuthAccessToken objects; required with OAuthClient.
	Tokens ObjectGetter
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

// ObjectGetter reads one object. The controller-runtime client satisfies
// it.
type ObjectGetter interface {
	Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error
}

// Authenticator resolves a request's identity with a TokenReview of the
// access token the proxy forwards.
//
// The user listener's only client is the oauth-proxy. The identity never
// rests on headers the proxy may or may not overwrite: the API server vouches
// for the token, so no header is trusted. TLS to the portal and a
// NetworkPolicy that admits only the proxy keep users' tokens private on the
// way. With OAuthClient set, only tokens minted for the portal's own OAuth
// client are accepted, so a token issued to another application, replayed
// to the portal, is useless here.
//
// Tokens are never logged or stored: the cache key is the token's SHA-256.
// Only successful reviews are cached.
type Authenticator struct {
	reviewer TokenReviewer
	opts     AuthenticatorOptions
	cache    *Cache[Identity]
	refused  *Cache[struct{}]
	// revoked holds the tokens signed out (Revoke); expiry the expiry of a
	// reviewed token, when its OAuthAccessToken object gives one.
	revoked *revokedSet
	expiry  *Cache[time.Time]
	flight  singleflight.Group
	// beforeFlight, nil in production, runs between the cache miss and the
	// start of the shared review; tests use it to force that interleaving.
	// It is read without synchronisation: set it before the first
	// Authenticate and never change it afterwards, least of all from inside
	// the hook.
	beforeFlight func()
}

// lookup applies the refused and cache gates: a recently refused token
// fails with ErrUnauthenticated, a cached one returns its identity.
func (a *Authenticator) lookup(key string) (Identity, bool, error) {
	if _, refused := a.refused.Get(key); refused {
		return Identity{}, false, fmt.Errorf("%w: token refused recently", ErrUnauthenticated)
	}
	id, ok := a.cache.Get(key)
	return id, ok, nil
}

// NewAuthenticator returns an authenticator using reviewer.
func NewAuthenticator(reviewer TokenReviewer, opts AuthenticatorOptions) *Authenticator {
	if opts.TokenHeader == "" {
		opts.TokenHeader = DefaultTokenHeader
	}
	if opts.RequiredScopes == nil {
		opts.RequiredScopes = ParseScopes(DefaultRequiredScopes)
	}
	if opts.CacheTTL > MaxIdentityCacheTTL {
		opts.CacheTTL = MaxIdentityCacheTTL
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 15 * time.Second
	}
	return &Authenticator{reviewer: reviewer, opts: opts,
		cache:   NewCache[Identity](opts.CacheTTL, DefaultCacheSize, opts.Now),
		refused: NewCache[struct{}](RefusedTokenTTL, DefaultCacheSize, opts.Now),
		revoked: newRevokedSet(MaxRevokedTokens, MaxRevokedPerUser, opts.Now),
		expiry:  NewCache[time.Time](MaxIdentityCacheTTL, DefaultCacheSize, opts.Now)}
}

// Authenticate returns the request's identity, from the cache when the
// token was reviewed recently. It fails with ErrUnauthenticated (401) when
// the token is missing, malformed, given twice, refused by the API server or
// carries other scopes than the required ones, or when the user header is
// present and names someone else; with ErrUnavailable (503) when the review
// itself fails or times out. Error messages never hold the token.
func (a *Authenticator) Authenticate(r *http.Request) (Identity, error) {
	return a.authenticate(r, false)
}

// AuthenticateFresh is Authenticate without reading the caches: the token
// is reviewed again, and the result stored. State-changing requests use it.
func (a *Authenticator) AuthenticateFresh(r *http.Request) (Identity, error) {
	return a.authenticate(r, true)
}

func (a *Authenticator) authenticate(r *http.Request, fresh bool) (Identity, error) {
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

	key := TokenKey(token)
	if a.revoked.has(key) {
		return Identity{}, errRevoked
	}
	id, ok := Identity{}, false
	if !fresh {
		var err error
		if id, ok, err = a.lookup(key); err != nil {
			return Identity{}, err
		}
	}
	if !ok {
		ctx := r.Context()
		if err := ctx.Err(); err != nil {
			return Identity{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
		flightKey := "cached\x00" + key
		if fresh {
			flightKey = "fresh\x00" + key
		}
		// The shared review runs detached from the first caller's
		// cancellation, under its own timeout; each caller waits on its own
		// ctx.
		if a.beforeFlight != nil {
			a.beforeFlight()
		}
		ch := a.flight.DoChan(flightKey, func() (any, error) {
			// A caller can miss the cache just before another flight
			// stores its result and start a new flight just after that
			// one is forgotten. Look again inside the flight: a successful
			// review stored in the cache is not repeated by a waiter that
			// joined late. Revocation is checked again too, so a token
			// already signed out is not returned from the cache.
			if !fresh {
				if a.revoked.has(key) {
					return Identity{}, errRevoked
				}
				if cached, hit, err := a.lookup(key); err != nil || hit {
					return cached, err
				}
			}
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.opts.Timeout)
			defer cancel()
			id, exp, err := a.review(rctx, token)
			switch {
			case err == nil:
				a.refused.Delete(key)
				// A Revoke that landed during the review must not be
				// undone by caching the identity it signed out.
				if !a.revoked.has(key) {
					a.cache.Set(key, id)
					if !exp.IsZero() {
						a.expiry.Set(key, exp)
					}
				}
			case errors.Is(err, ErrUnauthenticated):
				a.cache.Delete(key)
				a.refused.Set(key, struct{}{})
			}
			return id, err
		})
		select {
		case res := <-ch:
			if res.Err != nil {
				return Identity{}, res.Err
			}
			id = res.Val.(Identity)
		case <-ctx.Done():
			return Identity{}, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
		}
	}
	if len(users) == 1 && users[0] != id.User {
		return Identity{}, fmt.Errorf("%w: user header does not match the token", ErrUnauthenticated)
	}
	return id, nil
}

// Token returns the request's access token as the authenticator reads and
// checks it, without reviewing it: a token returned is not yet accepted.
// The portal uses it to write a namespace's labels (decision 24) or switch
// the MIG mode (decision 35) with the administrator's own token once
// AuthenticateFresh accepted the request, to read the install object for the
// Settings page's MIG card and the switch's confirmation after the fresh
// access reviews of decision 35, and to key the rate limit of writes on a
// token not reviewed yet (F7). The caller must not store or log it.
func (a *Authenticator) Token(r *http.Request) (string, error) { return a.token(r) }

// CachedByKey returns the identity an earlier review cached for the token
// whose TokenKey is key, with no review and no API call; ok is false when
// the token is signed out, refused recently, or not cached. It is not an
// authentication: the portal uses it only to choose whose rate limit a write
// counts against before the write's fresh review (F7).
func (a *Authenticator) CachedByKey(key string) (id Identity, ok bool) {
	if a.revoked.has(key) {
		return Identity{}, false
	}
	id, ok, err := a.lookup(key)
	return id, ok && err == nil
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

func (a *Authenticator) review(ctx context.Context, token string) (Identity, time.Time, error) {
	res, err := a.reviewer.Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{Token: token},
	}, metav1.CreateOptions{})
	switch {
	case err != nil:
		return Identity{}, time.Time{}, fmt.Errorf("%w: token review failed: %w", ErrUnavailable, err)
	case res == nil:
		return Identity{}, time.Time{}, fmt.Errorf("%w: empty token review response", ErrUnavailable)
	case !res.Status.Authenticated:
		return Identity{}, time.Time{}, fmt.Errorf("%w: token not authenticated", ErrUnauthenticated)
	case res.Status.User.Username == "":
		return Identity{}, time.Time{}, fmt.Errorf("%w: token review without a user name", ErrUnauthenticated)
	case len(res.Status.User.Groups) > MaxReviewGroups:
		return Identity{}, time.Time{}, fmt.Errorf("%w: more than %d groups", ErrUnauthenticated, MaxReviewGroups)
	}
	u := res.Status.User
	if scopes, scoped := u.Extra[scopesExtraKey]; scoped && !sameSet(scopes, a.opts.RequiredScopes) &&
		(len(a.opts.AlsoAcceptedScopes) == 0 || !sameSet(scopes, a.opts.AlsoAcceptedScopes)) {
		return Identity{}, time.Time{}, errTokenScopes
	}
	exp, err := a.checkClient(ctx, token, u.Username)
	if err != nil {
		return Identity{}, time.Time{}, err
	}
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
	return id, exp, nil
}

// sameSet reports whether a and b hold the same strings, ignoring order and
// repetition.
func sameSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(slices.Compact(x), slices.Compact(y))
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

// Middleware places the request's identity in its context, or answers with
// a plain body that says nothing about why: 401 when the identity is
// refused, 503 when it could not be established. onError, when not nil,
// receives the reason (which never holds the token).
func (a *Authenticator) Middleware(next http.Handler, onError func(*http.Request, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := a.Authenticate(r)
		if err != nil {
			if onError != nil {
				onError(r, err)
			}
			WriteAuthError(w, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), id)))
	})
}

// WriteAuthError answers an Authenticate error: 503 for ErrUnavailable,
// 401 otherwise, with a plain body and no detail.
func WriteAuthError(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if errors.Is(err, ErrUnavailable) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("service unavailable\n"))
		return
	}
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte("unauthorized\n"))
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

// MayUseRole tells whether the token of the identity can carry the rights of
// the ClusterRole role: it has no scopes, or one of them is that role in every
// namespace. It says nothing of what the user may do (Checker), and the API
// server decides in any case: it is for what a page offers.
func (id Identity) MayUseRole(role string) bool {
	scopes, limited := id.Extra[scopesExtraKey]
	return !limited || slices.Contains(scopes, "role:"+role+":*")
}

// ParseScopes splits a comma-separated scope list, trimming each scope and
// dropping empty ones.
func ParseScopes(s string) []string {
	var scopes []string
	for sc := range strings.SplitSeq(s, ",") {
		if sc = strings.TrimSpace(sc); sc != "" {
			scopes = append(scopes, sc)
		}
	}
	return scopes
}

// accessTokenGVK is OpenShift's OAuthAccessToken; the OpenShift API types
// are not vendored, so the object is read unstructured.
var accessTokenGVK = schema.GroupVersionKind{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthAccessToken"}

// tokenPrefix starts every OpenShift OAuth access token since 4.6.
const tokenPrefix = "sha256~"

// AccessTokenObjectName returns the name of the OAuthAccessToken object of
// an OpenShift access token: the prefix, then the unpadded base64url
// SHA-256 of the rest. A token without the prefix (the legacy format, or no
// OAuth token at all) has no such name.
func AccessTokenObjectName(token string) (string, bool) {
	rest, ok := strings.CutPrefix(token, tokenPrefix)
	if !ok || rest == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(rest))
	return tokenPrefix + base64.RawURLEncoding.EncodeToString(sum[:]), true
}

// checkClient binds the token to the portal's OAuth client: its
// OAuthAccessToken object must exist and name OAuthClient and user. Error
// messages hold neither the token nor its object name.
func (a *Authenticator) checkClient(ctx context.Context, token, user string) (time.Time, error) {
	if a.opts.OAuthClient == "" {
		return time.Time{}, nil
	}
	if a.opts.Tokens == nil {
		return time.Time{}, fmt.Errorf("%w: no reader for OAuth access tokens", ErrUnavailable)
	}
	name, ok := AccessTokenObjectName(token)
	if !ok {
		return time.Time{}, fmt.Errorf("%w: not an OpenShift OAuth access token", ErrUnauthenticated)
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(accessTokenGVK)
	err := a.opts.Tokens.Get(ctx, client.ObjectKey{Name: name}, obj)
	switch {
	case apierrors.IsNotFound(err):
		return time.Time{}, fmt.Errorf("%w: no OAuth access token object for the token", ErrUnauthenticated)
	case err != nil:
		return time.Time{}, fmt.Errorf("%w: reading the OAuth access token failed: %s", ErrUnavailable, apierrors.ReasonForError(err))
	}
	clientName, _, _ := unstructured.NestedString(obj.Object, "clientName")
	userName, _, _ := unstructured.NestedString(obj.Object, "userName")
	if clientName != a.opts.OAuthClient {
		return time.Time{}, errTokenClient
	}
	if userName != user {
		return time.Time{}, fmt.Errorf("%w: token object names another user", ErrUnauthenticated)
	}
	return accessTokenExpiry(obj), nil
}

// accessTokenExpiry is when an OAuthAccessToken object expires: its
// creation time plus expiresIn seconds; zero when it does not say (no
// expiry, or fields missing).
func accessTokenExpiry(obj *unstructured.Unstructured) time.Time {
	in, found, err := unstructured.NestedInt64(obj.Object, "expiresIn")
	created := obj.GetCreationTimestamp()
	if err != nil || !found || in <= 0 || created.IsZero() {
		return time.Time{}
	}
	return created.Add(time.Duration(in) * time.Second)
}
