package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/singleflight"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// APIGroup is the API group of the portal's resources.
	APIGroup = "opengpuaas.io"

	// AdminResource and AdminVerb form the marker permission that makes a
	// user a portal administrator: verb "administer" on the virtual
	// subresource gpureservations/admin of APIGroup, at cluster scope. The
	// subresource does not exist and the verb is custom; the authorizer
	// evaluates RBAC rules on the strings alone, so a rule naming them is
	// enough. A custom verb keeps read-only wildcard roles (resources "*"
	// with verbs get, list, watch) from qualifying. The admin ClusterRole
	// (--admin-cluster-role, opengpuaas-admin by default) must grant exactly this
	// rule and be bound with a ClusterRoleBinding. A holder of verb "*" on
	// it, such as cluster-admin, is an administrator too.
	AdminResource = "gpureservations/admin"
	AdminVerb     = "administer"

	// SAR results, the values of the result label of portal_sar_total.
	ResultAllowed = "allowed"
	ResultDenied  = "denied"
	ResultError   = "error"

	// DefaultReviewTimeout bounds one review when the checker is given none.
	DefaultReviewTimeout = 15 * time.Second
)

// sarTotal counts the SubjectAccessReviews sent to the API server; answers
// served from the cache are not counted.
//
// PromQL: sum by (result) (rate(portal_sar_total[5m]))
// Alert idea: more than a tenth of the reviews are errors for 10 minutes (the API server
// or its RBAC is failing, and users get 503), for example
// sum(rate(portal_sar_total{result="error"}[5m])) > 0.1 * sum(rate(portal_sar_total[5m])).
var sarTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "portal_sar_total",
	Help: "SubjectAccessReviews sent to the API server, by result (allowed, denied, error).",
}, []string{"result"})

func init() {
	for _, r := range []string{ResultAllowed, ResultDenied, ResultError} {
		sarTotal.WithLabelValues(r)
	}
}

// RegisterMetrics registers the package's metrics with reg.
func RegisterMetrics(reg prometheus.Registerer) error {
	return reg.Register(sarTotal)
}

// SARCreator creates SubjectAccessReviews. The typed client-go
// SubjectAccessReviewInterface satisfies it.
type SARCreator interface {
	Create(ctx context.Context, sar *authorizationv1.SubjectAccessReview, opts metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error)
}

// Checker answers "may this user do this?" with SubjectAccessReviews,
// caching each answer, allowed or denied, for a fixed time in a bounded
// cache. Errors are not cached.
//
// Concurrent identical questions share one review. The shared review runs
// detached from any one caller's cancellation, under its own timeout, and
// each caller stops waiting when its own context ends.
//
// Every state-changing route must check with the Fresh methods, which skip
// the cache: a right revoked a moment ago must not still allow a write.
type Checker struct {
	client  SARCreator
	cache   *Cache[bool]
	timeout time.Duration
	flight  singleflight.Group
	// beforeFlight, nil in production, runs between the cache miss and the
	// start of the shared review; tests set it before the first check only.
	beforeFlight func()
}

// NewChecker returns a checker caching answers for ttl in a cache of at most
// DefaultCacheSize entries, bounding each review by timeout
// (DefaultReviewTimeout when not positive); now is the clock (time.Now when
// nil).
func NewChecker(client SARCreator, ttl, timeout time.Duration, now func() time.Time) *Checker {
	if timeout <= 0 {
		timeout = DefaultReviewTimeout
	}
	return &Checker{client: client, cache: NewCache[bool](ttl, DefaultCacheSize, now), timeout: timeout}
}

// CanCreatePods reports whether the user may create pods in namespace: the
// portal's test for "may request a GPU here".
func (c *Checker) CanCreatePods(ctx context.Context, id Identity, namespace string) (bool, error) {
	return c.Can(ctx, id, "create", "", "pods", namespace, "")
}

// CanCreatePodsFresh is CanCreatePods without reading the cache.
func (c *Checker) CanCreatePodsFresh(ctx context.Context, id Identity, namespace string) (bool, error) {
	return c.CanFresh(ctx, id, "create", "", "pods", namespace, "")
}

// IsAdmin reports whether the user holds the marker permission at cluster
// scope, which only the admin ClusterRole grants.
func (c *Checker) IsAdmin(ctx context.Context, id Identity) (bool, error) {
	return c.Can(ctx, id, AdminVerb, APIGroup, AdminResource, "", "")
}

// IsAdminFresh is IsAdmin without reading the cache.
func (c *Checker) IsAdminFresh(ctx context.Context, id Identity) (bool, error) {
	return c.CanFresh(ctx, id, AdminVerb, APIGroup, AdminResource, "", "")
}

// Can reports whether the user may perform verb on resource of group, in
// namespace (empty for cluster scope), on the object name (empty for any).
// resource may name a subresource as "resource/subresource". An error, from
// the API or the context, comes with false: the caller treats it as denied.
func (c *Checker) Can(ctx context.Context, id Identity, verb, group, resource, namespace, name string) (bool, error) {
	return c.check(ctx, id, verb, group, resource, namespace, name, false)
}

// CanFresh is Can without reading the cache; the answer is still stored.
func (c *Checker) CanFresh(ctx context.Context, id Identity, verb, group, resource, namespace, name string) (bool, error) {
	return c.check(ctx, id, verb, group, resource, namespace, name, true)
}

// Cached is Can from the cache alone: ok is false when no answer is kept,
// and nothing is asked of the API either way. For a reader that must never
// start a review (the portal's version poll).
func (c *Checker) Cached(id Identity, verb, group, resource, namespace, name string) (allowed, ok bool) {
	return c.cache.Get(reviewKey(id, verb, group, resource, namespace, name))
}

// reviewKey is the cache key of one review.
func reviewKey(id Identity, verb, group, resource, namespace, name string) string {
	res, sub, _ := strings.Cut(resource, "/")
	return id.Key() + "\x00" + strings.Join([]string{verb, group, res, sub, namespace, name}, "\x00")
}

func (c *Checker) check(ctx context.Context, id Identity, verb, group, resource, namespace, name string, fresh bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	res, sub, _ := strings.Cut(resource, "/")
	key := reviewKey(id, verb, group, resource, namespace, name)
	flightKey := "cached\x00" + key
	if fresh {
		// A fresh check never joins a review that started earlier for a
		// cached read; it may join another fresh one.
		flightKey = "fresh\x00" + key
	} else if allowed, ok := c.cache.Get(key); ok {
		return allowed, nil
	}
	if c.beforeFlight != nil {
		c.beforeFlight()
	}
	ch := c.flight.DoChan(flightKey, func() (any, error) {
		// Look again: see Authenticator.authenticate in identity.go.
		if !fresh {
			if allowed, ok := c.cache.Get(key); ok {
				return allowed, nil
			}
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.timeout)
		defer cancel()
		review, err := c.client.Create(rctx, &authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{
				User:   id.User,
				UID:    id.UID,
				Groups: id.Groups,
				Extra:  toExtraValues(id.sarExtra()),
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Namespace:   namespace,
					Verb:        verb,
					Group:       group,
					Resource:    res,
					Subresource: sub,
					Name:        name,
				},
			},
		}, metav1.CreateOptions{})
		if err == nil && review == nil {
			err = errors.New("empty SubjectAccessReview response")
		}
		if err != nil {
			sarTotal.WithLabelValues(ResultError).Inc()
			return false, fmt.Errorf("access review: %w", err)
		}
		allowed := review.Status.Allowed
		if allowed {
			sarTotal.WithLabelValues(ResultAllowed).Inc()
		} else {
			sarTotal.WithLabelValues(ResultDenied).Inc()
		}
		c.cache.Set(key, allowed)
		return allowed, nil
	})
	select {
	case r := <-ch:
		if r.Err != nil {
			return false, r.Err
		}
		return r.Val.(bool), nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func toExtraValues(extra map[string][]string) map[string]authorizationv1.ExtraValue {
	if len(extra) == 0 {
		return nil
	}
	out := make(map[string]authorizationv1.ExtraValue, len(extra))
	for k, v := range extra {
		out[k] = authorizationv1.ExtraValue(v)
	}
	return out
}
