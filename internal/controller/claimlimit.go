package controller

import (
	"context"
	"net/http"
	"time"

	"k8s.io/client-go/rest"
)

// claimTimeout is how long the API server may work on the request for the
// claim of a managed pool, and how long the controller goes on sending it. The
// limit goes with the request: the server's own (--request-timeout) can be any.
// So the claim is there 60 seconds after the first try, or never comes, well
// before the slot is freed (slotSettle).
const claimTimeout = 30 * time.Second

type claimLimitKey struct{}

// limitClaim is the context of the request for the claim of a managed pool.
// The caller calls cancel. For a pool made by hand nothing is limited.
func limitClaim(ctx context.Context, managed bool) (context.Context, context.CancelFunc) {
	if !managed {
		return ctx, func() {}
	}
	return context.WithTimeout(context.WithValue(ctx, claimLimitKey{}, true), claimTimeout)
}

// SendClaimLimit makes the clients of this configuration send claimTimeout
// with the request for the claim of a managed pool. A client has one time
// limit for all its requests, watches too, so it is put in here. Every other
// request goes out as it is.
func SendClaimLimit(cfg *rest.Config) *rest.Config {
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper { return claimLimiter{next} })
	return cfg
}

type claimLimiter struct{ next http.RoundTripper }

func (l claimLimiter) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Context().Value(claimLimitKey{}) == nil {
		return l.next.RoundTrip(req)
	}
	req = req.Clone(req.Context())
	query := req.URL.Query()
	query.Set("timeout", claimTimeout.String())
	req.URL.RawQuery = query.Encode()
	return l.next.RoundTrip(req)
}
