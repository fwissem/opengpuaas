package operator

import (
	"context"
	"errors"
	"net/http"
	"time"

	"k8s.io/client-go/rest"
)

// classWriteLimit is the longest time from the beginning of the last look at
// the protection to the end of the write that relies on it.
const classWriteLimit = 15 * time.Second

// errWriteTooLate: nothing was sent.
var errWriteTooLate = errors.New("the operator was stopped too long after its last look at the protection; it looks again")

// writeLimit is one absolute limit for a last look and the write behind it.
type writeLimit struct {
	began time.Time
	now   func() time.Time
}

type writeLimitKey struct{}

// limitWrite starts the time of a write: before the last look that it relies
// on. Only that write gets the context. The caller calls cancel.
func (r *Reconciler) limitWrite(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithValue(ctx, writeLimitKey{}, writeLimit{began: r.now(), now: r.now}), classWriteLimit)
}

// writeTimeLeft tells whether the request has such a limit, and what is left of
// it, or with an error that it may not be sent any more. The deadline of the
// context alone does not do: a process that was stopped goes on before its timer
// says so, and the clock of that timer may have stood still with the machine,
// which only the date shows.
func writeTimeLeft(ctx context.Context) (left time.Duration, limited bool, err error) {
	l, limited := ctx.Value(writeLimitKey{}).(writeLimit)
	if !limited {
		return 0, false, nil
	}
	now := l.now()
	left = classWriteLimit - max(now.Sub(l.began), now.Round(0).Sub(l.began.Round(0)))
	if left <= 0 {
		return 0, true, errWriteTooLate
	}
	return left, true, nil
}

// SendWriteLimit makes the clients of this configuration send no limited write
// that comes too late, and tell the API server how long it may work on one.
// This is the last step before the request goes out, behind the queue of the
// client and at each of its tries. Every other request goes out as it is.
func SendWriteLimit(cfg *rest.Config) *rest.Config {
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper { return writeLimiter{next} })
	return cfg
}

type writeLimiter struct{ next http.RoundTripper }

func (l writeLimiter) RoundTrip(req *http.Request) (*http.Response, error) {
	left, limited, err := writeTimeLeft(req.Context())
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
	query.Set("timeout", left.String())
	req.URL.RawQuery = query.Encode()
	return l.next.RoundTrip(req)
}
