package portal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"k8s.io/client-go/rest"
)

// ownTokenCalls are all requests the portal makes with a person's own token.
var ownTokenCalls = []struct {
	name  string
	write bool
	run   func(ctx context.Context, base *rest.Config, token string) error
}{
	{"namespace labels", true, func(ctx context.Context, base *rest.Config, token string) error {
		return UserNamespacePatcher(base)(ctx, token, "team-a", []byte(`{}`))
	}},
	{"node", false, func(ctx context.Context, base *rest.Config, token string) error {
		_, err := UserNodeClient(base).Node(ctx, token, "node-a")
		return err
	}},
	{"pods of a node", false, func(ctx context.Context, base *rest.Config, token string) error {
		_, err := UserNodeClient(base).GPUPods(ctx, token, "node-a")
		return err
	}},
	{"node label", true, func(ctx context.Context, base *rest.Config, token string) error {
		return UserNodeClient(base).Patch(ctx, token, "node-a", []byte(`{}`))
	}},
	{"install object", false, func(ctx context.Context, base *rest.Config, token string) error {
		_, err := UserInstallObjectClient(base).Get(ctx, token)
		return err
	}},
	{"MIG mode", true, func(ctx context.Context, base *rest.Config, token string) error {
		return UserInstallObjectClient(base).Patch(ctx, token, []byte(`{}`))
	}},
}

// TestOwnTokenStaysWithTheAPIServer: a redirect is an error for the page. It
// is not followed, so neither the write nor the token goes to the address it
// names.
func TestOwnTokenStaysWithTheAPIServer(t *testing.T) {
	t.Parallel()
	for _, code := range []int{301, 302, 303, 307, 308} {
		for _, c := range ownTokenCalls {
			t.Run(strconv.Itoa(code)+" "+c.name, func(t *testing.T) {
				t.Parallel()
				other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					t.Errorf("%s reached the other address, with a token: %t", r.Method, r.Header.Get("Authorization") != "")
				}))
				defer other.Close()
				var sent atomic.Int32
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					sent.Add(1)
					http.Redirect(w, r, other.URL+r.URL.Path, code)
				}))
				defer api.Close()
				if err := c.run(t.Context(), &rest.Config{Host: api.URL}, "user-token"); err == nil {
					t.Error("no error")
				}
				if n := sent.Load(); n != 1 {
					t.Errorf("sent %d times, want once", n)
				}
			})
		}
	}
}

// TestOwnTokenWriteSentOnce: a server that asks to come back later
// (Retry-After) gets a read again, as before: under load the page then waits
// instead of failing. A write is sent once: its first answer may come after
// it was done, and the answer to a second one would hide that.
func TestOwnTokenWriteSentOnce(t *testing.T) {
	t.Parallel()
	for _, code := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		for _, c := range ownTokenCalls {
			t.Run(strconv.Itoa(code)+" "+c.name, func(t *testing.T) {
				t.Parallel()
				var sent atomic.Int32
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if sent.Add(1) == 1 {
						w.Header().Set("Retry-After", "0")
						w.WriteHeader(code)
						return
					}
					_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"List","metadata":{},"items":[]}`))
				}))
				defer api.Close()
				err := c.run(t.Context(), &rest.Config{Host: api.URL}, "user-token")
				want := int32(2)
				if c.write {
					want = 1
				}
				if n := sent.Load(); n != want || (err != nil) != c.write {
					t.Errorf("sent %d times, %v; want %d, and an error for a write only", n, err, want)
				}
			})
		}
	}
}

// TestOwnTokenNeverEmpty: without a token nothing is sent, not even as nobody.
func TestOwnTokenNeverEmpty(t *testing.T) {
	t.Parallel()
	api := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("%s %s was sent", r.Method, r.URL.Path)
	}))
	defer api.Close()
	for _, c := range ownTokenCalls {
		if err := c.run(t.Context(), &rest.Config{Host: api.URL}, ""); err == nil {
			t.Errorf("%s: no error", c.name)
		}
	}
}
