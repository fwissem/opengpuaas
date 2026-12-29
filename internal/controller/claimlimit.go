package controller

import (
	"context"
	"errors"
	"net/http"
	"time"

	"k8s.io/client-go/rest"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// claimTimeout is how long the controller goes on with the slot of a managed
// pool and the request for the claim, from just before the slot is written, and
// how long the API server may work on that request. The second limit goes with
// the request: the server's own (--request-timeout) can be any. So the claim is
// there 60 seconds after the slot, or never comes, well before the slot is
// freed (slotSettle).
const claimTimeout = 30 * time.Second

// errClaimTooLate: nothing was sent. The slot stays all the same: another
// controller may look at it by now.
var errClaimTooLate = errors.New("this controller was stopped too long to ask for the claim; the request goes on by itself")

// claimLimit is one absolute limit for a slot and its request.
type claimLimit struct {
	began time.Time
	now   func() time.Time
}

type claimLimitKey struct{}

// limitClaim starts the time of the slot and of the request for the claim:
// before the slot is written, as another controller counts from when it sees
// it. The caller calls cancel. For a pool made by hand, without a class,
// nothing is limited.
func (s *poolSlots) limitClaim(ctx context.Context, class *v1alpha1.GPUPoolClass) (context.Context, context.CancelFunc) {
	if class == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(context.WithValue(ctx, claimLimitKey{}, claimLimit{began: s.now(), now: s.now}), claimTimeout)
}

// limitedClaim tells whether the request is one for the claim of a managed
// pool, and with an error that it may not be sent any more. The deadline of the
// context alone does not do: a process that was stopped goes on before its timer
// says so, and the clock of that timer may have stood still with the machine,
// which only the date shows.
func limitedClaim(ctx context.Context) (limited bool, err error) {
	l, limited := ctx.Value(claimLimitKey{}).(claimLimit)
	if !limited {
		return false, nil
	}
	now := l.now()
	if now.Sub(l.began) >= claimTimeout || now.Round(0).Sub(l.began.Round(0)) >= claimTimeout {
		return true, errClaimTooLate
	}
	return true, nil
}

// SendClaimLimit makes the clients of this configuration send claimTimeout
// with the request for the claim of a managed pool, and send none that comes
// too late. A client has one time limit for all its requests, watches too, so
// it is put in here. Every other request goes out as it is.
func SendClaimLimit(cfg *rest.Config) *rest.Config {
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper { return claimLimiter{next} })
	return cfg
}

type claimLimiter struct{ next http.RoundTripper }

func (l claimLimiter) RoundTrip(req *http.Request) (*http.Response, error) {
	limited, err := limitedClaim(req.Context())
	if !limited {
		return l.next.RoundTrip(req)
	}
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close() // as every RoundTripper must
		}
		return nil, err
	}
	req = req.Clone(req.Context())
	query := req.URL.Query()
	query.Set("timeout", claimTimeout.String())
	req.URL.RawQuery = query.Encode()
	return l.next.RoundTrip(req)
}
