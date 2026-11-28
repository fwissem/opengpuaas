package auth

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/singleflight"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// APIGroup is the API group of the portal's resources.
	APIGroup = "gaas.dra-gpu-portal.io"

	// AdminResource is the marker permission that makes a user a portal
	// administrator: verb AdminVerb on the virtual subresource
	// gpuassignments/admin of APIGroup, at cluster scope. The subresource
	// does not exist; the authorizer evaluates RBAC rules on the resource and
	// subresource strings alone, so a rule naming it is enough. The admin
	// ClusterRole (--admin-cluster-role, gaas-admin by default) must grant
	// exactly this rule and be bound with a ClusterRoleBinding. A holder of a
	// wildcard rule, such as cluster-admin, is an administrator too.
	AdminResource = "gpuassignments/admin"
	// AdminVerb is the verb of the marker permission.
	AdminVerb = "get"

	// SAR results, the values of the result label of portal_sar_total.
	ResultAllowed = "allowed"
	ResultDenied  = "denied"
	ResultError   = "error"
)

// sarTotal counts the SubjectAccessReviews sent to the API server; answers
// served from the cache are not counted.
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
// cache. Errors are not cached. Concurrent identical questions share one
// review.
type Checker struct {
	client SARCreator
	cache  *Cache[bool]
	flight singleflight.Group
}

// NewChecker returns a checker caching answers for ttl in a cache of at most
// DefaultCacheSize entries; now is the clock (time.Now when nil).
func NewChecker(client SARCreator, ttl time.Duration, now func() time.Time) *Checker {
	return &Checker{client: client, cache: NewCache[bool](ttl, DefaultCacheSize, now)}
}

// CanCreatePods reports whether the user may create pods in namespace: the
// portal's test for "may request a GPU here".
func (c *Checker) CanCreatePods(ctx context.Context, id Identity, namespace string) (bool, error) {
	return c.Can(ctx, id, "create", "", "pods", namespace, "")
}

// IsAdmin reports whether the user holds the marker permission AdminResource
// at cluster scope, which only the admin ClusterRole grants.
func (c *Checker) IsAdmin(ctx context.Context, id Identity) (bool, error) {
	return c.Can(ctx, id, AdminVerb, APIGroup, AdminResource, "", "")
}

// Can reports whether the user may perform verb on resource of group, in
// namespace (empty for cluster scope), on the object name (empty for any).
// resource may name a subresource as "resource/subresource". An error, from
// the API or the context, comes with false: the caller treats it as denied.
func (c *Checker) Can(ctx context.Context, id Identity, verb, group, resource, namespace, name string) (bool, error) {
	res, sub, _ := strings.Cut(resource, "/")
	key := id.Key() + "\x00" + strings.Join([]string{verb, group, res, sub, namespace, name}, "\x00")
	if allowed, ok := c.cache.Get(key); ok {
		return allowed, nil
	}
	v, err, _ := c.flight.Do(key, func() (any, error) {
		if allowed, ok := c.cache.Get(key); ok {
			return allowed, nil
		}
		review, err := c.client.Create(ctx, &authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{
				User:   id.User,
				Groups: id.Groups,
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
			return false, err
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
	if err != nil {
		return false, err
	}
	return v.(bool), nil
}
