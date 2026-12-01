package metricsauth

import (
	"fmt"
	"net/http"

	"github.com/go-logr/logr"
	authenticationv1client "k8s.io/client-go/kubernetes/typed/authentication/v1"
	authorizationv1client "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// FilterProvider returns a controller-runtime metrics FilterProvider that
// puts a Guard, built on the manager's own REST configuration, in front of
// the metrics handlers. It plays the part of
// filters.WithAuthenticationAndAuthorization.
func FilterProvider(opts Options) func(*rest.Config, *http.Client) (metricsserver.Filter, error) {
	return func(c *rest.Config, hc *http.Client) (metricsserver.Filter, error) {
		g, err := NewForConfig(c, hc, opts)
		if err != nil {
			return nil, err
		}
		return func(_ logr.Logger, h http.Handler) (http.Handler, error) {
			return g.Wrap(h), nil
		}, nil
	}
}

// NewForConfig returns a Guard whose reviews go to the API server of c,
// through hc when not nil.
func NewForConfig(c *rest.Config, hc *http.Client, opts Options) (*Guard, error) {
	var (
		authn *authenticationv1client.AuthenticationV1Client
		authz *authorizationv1client.AuthorizationV1Client
		err   error
	)
	if hc != nil {
		authn, err = authenticationv1client.NewForConfigAndClient(c, hc)
	} else {
		authn, err = authenticationv1client.NewForConfig(c)
	}
	if err != nil {
		return nil, fmt.Errorf("authentication client: %w", err)
	}
	if hc != nil {
		authz, err = authorizationv1client.NewForConfigAndClient(c, hc)
	} else {
		authz, err = authorizationv1client.NewForConfig(c)
	}
	if err != nil {
		return nil, fmt.Errorf("authorization client: %w", err)
	}
	return New(authn.TokenReviews(), authz.SubjectAccessReviews(), opts), nil
}
