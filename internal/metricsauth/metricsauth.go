// Package metricsauth guards the /metrics endpoints of the controller and
// the portal: the scraper's bearer token is turned into an identity with a
// TokenReview, and a SubjectAccessReview asks whether that identity may
// "get" the non-resource URL of the request (/metrics). It is the same
// check as controller-runtime's filters.WithAuthenticationAndAuthorization,
// which is not vendored (it pulls in k8s.io/apiserver's delegating
// authenticator and authorizer); this package needs only the two typed
// client-go clients.
//
// Answers: 401 when the token is missing, malformed or not authenticated;
// 403 when the identity may not get the path or the method is not GET or
// HEAD; 503 when a review could not be made. Bodies say nothing more. The
// token is never logged or kept: caches are keyed by its SHA-256.
package metricsauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/dra-gpu-portal/internal/auth"
)

const (
	// DefaultCacheTTL is how long a TokenReview's or SubjectAccessReview's
	// answer is reused. Prometheus scrapes every 30 s, so most scrapes cost
	// no API call; a revoked right stops working within this time.
	DefaultCacheTTL = time.Minute
	// MaxCacheTTL caps Options.CacheTTL.
	MaxCacheTTL = 5 * time.Minute
	// DefaultTimeout bounds one review.
	DefaultTimeout = 10 * time.Second
	// cacheSize bounds each cache; the scrapers are a handful of identities.
	cacheSize = 256
)

// Errors behind the answers; the bodies never carry them.
var (
	errNoToken       = errors.New("no bearer token")
	errBadToken      = errors.New("malformed bearer token")
	errNotAuthn      = errors.New("token not authenticated")
	errUnavailable   = errors.New("review unavailable")
	errMethod        = errors.New("method not allowed on metrics")
	errNotAuthorized = errors.New("not authorized")
)

// Options configures a Guard.
type Options struct {
	// CacheTTL is how long an answer is reused, at most MaxCacheTTL;
	// DefaultCacheTTL when not positive.
	CacheTTL time.Duration
	// Timeout bounds one review; DefaultTimeout when not positive.
	Timeout time.Duration
	// Logger receives one line per refused request (never the token); the
	// default logger when nil.
	Logger *slog.Logger
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

// Guard checks the bearer token of every request it wraps.
type Guard struct {
	reviewer auth.TokenReviewer
	sar      auth.SARCreator
	timeout  time.Duration
	log      *slog.Logger
	// identities maps a token's hash to its identity; refused holds the
	// hashes of tokens the API server did not authenticate, for the same
	// time, so a scraper with a bad token costs one review per TTL.
	identities *auth.Cache[auth.Identity]
	refused    *auth.Cache[struct{}]
	// decisions maps an identity, verb and path to the answer.
	decisions *auth.Cache[bool]
}

// New returns a Guard using the TokenReview and SubjectAccessReview
// clients (the typed client-go interfaces satisfy them).
func New(reviewer auth.TokenReviewer, sar auth.SARCreator, opts Options) *Guard {
	ttl := opts.CacheTTL
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	ttl = min(ttl, MaxCacheTTL)
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Guard{
		reviewer:   reviewer,
		sar:        sar,
		timeout:    timeout,
		log:        log,
		identities: auth.NewCache[auth.Identity](ttl, cacheSize, opts.Now),
		refused:    auth.NewCache[struct{}](ttl, cacheSize, opts.Now),
		decisions:  auth.NewCache[bool](ttl, cacheSize, opts.Now),
	}
}

// Wrap returns next behind the token and access checks.
func (g *Guard) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := g.check(r); err != nil {
			g.refuse(w, r, err)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (g *Guard) refuse(w http.ResponseWriter, r *http.Request, err error) {
	code, body := http.StatusUnauthorized, "unauthorized\n"
	switch {
	case errors.Is(err, errUnavailable):
		code, body = http.StatusServiceUnavailable, "service unavailable\n"
	case errors.Is(err, errNotAuthorized), errors.Is(err, errMethod):
		code, body = http.StatusForbidden, "forbidden\n"
	}
	g.log.Info("metrics request refused", "status", code, "reason", err.Error(), "remote", r.RemoteAddr, "method", r.Method, "path", r.URL.Path)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body))
}

// check authenticates the request, then authorizes "get" on its path.
func (g *Guard) check(r *http.Request) error {
	token, err := bearerToken(r)
	if err != nil {
		return err
	}
	id, err := g.authenticate(r.Context(), token)
	if err != nil {
		return err
	}
	// Only reads: the non-resource verb of GET and HEAD is "get".
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return fmt.Errorf("%w: %s", errMethod, r.Method)
	}
	allowed, err := g.authorize(r.Context(), id, "get", r.URL.Path)
	if err != nil {
		return err
	}
	if !allowed {
		return fmt.Errorf("%w: %s may not get %s", errNotAuthorized, id.User, r.URL.Path)
	}
	return nil
}

// bearerToken reads the token of the single "Authorization: Bearer"
// header.
func bearerToken(r *http.Request) (string, error) {
	values := r.Header.Values("Authorization")
	switch {
	case len(values) == 0:
		return "", errNoToken
	case len(values) > 1:
		return "", fmt.Errorf("%w: authorization header given %d times", errBadToken, len(values))
	}
	scheme, tok, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", fmt.Errorf("%w: not a bearer token", errBadToken)
	}
	switch {
	case tok == "":
		return "", fmt.Errorf("%w: empty token", errBadToken)
	case len(tok) > auth.MaxTokenLength:
		return "", fmt.Errorf("%w: longer than %d bytes", errBadToken, auth.MaxTokenLength)
	case !token68(tok):
		return "", fmt.Errorf("%w: invalid characters", errBadToken)
	}
	return tok, nil
}

// token68 reports whether s has the token68 shape of RFC 6750, with "~"
// allowed (OpenShift tokens start with "sha256~").
func token68(s string) bool {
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

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (g *Guard) authenticate(ctx context.Context, token string) (auth.Identity, error) {
	key := hashToken(token)
	if id, ok := g.identities.Get(key); ok {
		return id, nil
	}
	if _, ok := g.refused.Get(key); ok {
		return auth.Identity{}, fmt.Errorf("%w (cached)", errNotAuthn)
	}
	rctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	res, err := g.reviewer.Create(rctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{Token: token},
	}, metav1.CreateOptions{})
	switch {
	case err != nil:
		return auth.Identity{}, fmt.Errorf("%w: token review: %w", errUnavailable, err)
	case res == nil:
		return auth.Identity{}, fmt.Errorf("%w: empty token review response", errUnavailable)
	case !res.Status.Authenticated || res.Status.User.Username == "" || len(res.Status.User.Groups) > auth.MaxReviewGroups:
		g.refused.Set(key, struct{}{})
		return auth.Identity{}, errNotAuthn
	}
	u := res.Status.User
	id := auth.Identity{User: u.Username, UID: u.UID, Groups: slices.Clone(u.Groups)}
	if len(u.Extra) > 0 {
		id.Extra = make(map[string][]string, len(u.Extra))
		for k, v := range u.Extra {
			id.Extra[k] = slices.Clone(v)
		}
	}
	g.identities.Set(key, id)
	return id, nil
}

// authorize asks whether id may perform verb on the non-resource path. The
// identity's extra attributes go into the review as they are, OpenShift
// token scopes included, so a scoped token is allowed only what its scopes
// allow (unlike the portal's user checks, which ask what the user may do).
func (g *Guard) authorize(ctx context.Context, id auth.Identity, verb, path string) (bool, error) {
	key := id.Key() + "\x00" + verb + "\x00" + path
	if allowed, ok := g.decisions.Get(key); ok {
		return allowed, nil
	}
	rctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	var extra map[string]authorizationv1.ExtraValue
	if len(id.Extra) > 0 {
		extra = make(map[string]authorizationv1.ExtraValue, len(id.Extra))
		for k, v := range id.Extra {
			extra[k] = authorizationv1.ExtraValue(v)
		}
	}
	res, err := g.sar.Create(rctx, &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:                  id.User,
			UID:                   id.UID,
			Groups:                id.Groups,
			Extra:                 extra,
			NonResourceAttributes: &authorizationv1.NonResourceAttributes{Path: path, Verb: verb},
		},
	}, metav1.CreateOptions{})
	switch {
	case err != nil:
		return false, fmt.Errorf("%w: access review: %w", errUnavailable, err)
	case res == nil:
		return false, fmt.Errorf("%w: empty access review response", errUnavailable)
	}
	g.decisions.Set(key, res.Status.Allowed)
	return res.Status.Allowed, nil
}
