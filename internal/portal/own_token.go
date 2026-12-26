package portal

import (
	"errors"
	"net/http"

	"k8s.io/client-go/rest"
)

// ownTokenConfig is base for one request with a person's own token: the
// server and its CA, and of the credentials this token only
// (rest.AnonymousClientConfig drops the portal's token, its token file, which
// would win over a token, the client certificate and any impersonation).
// Every client that carries such a token is made from it.
func ownTokenConfig(base *rest.Config, token string) (*rest.Config, error) {
	if token == "" {
		// The anonymous copy would send the request unauthenticated.
		return nil, errors.New("no token for the administrator's request")
	}
	cfg := rest.AnonymousClientConfig(base)
	cfg.BearerToken = token
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper { return firstAnswer{next} })
	return cfg, nil
}

// firstAnswer takes out of the answers what makes the client send a request
// again by itself. Location: net/http follows a redirect, and the token goes
// to the address it names, on 307 and 308 with the same write. Retry-After, on
// a write: client-go sends it again up to ten times, also one that was done.
// A read keeps it: under load the page then waits instead of failing.
type firstAnswer struct{ next http.RoundTripper }

func (a firstAnswer) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := a.next.RoundTrip(r)
	if resp != nil {
		resp.Header.Del("Location")
		if r.Method != http.MethodGet {
			resp.Header.Del("Retry-After")
		}
	}
	return resp, err
}
