package e2e

// No build tag: make test-unit runs this pure helper's test without a
// cluster; the e2e build uses it in portalLogin.

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// connDropped reports whether err is a connection the server closed or
// reset before answering. The gate rewrites the htpasswd secret, so the
// OAuth server's pods roll while the suite starts, and the router (a
// passthrough route) can hand a new connection to a pod that is going away:
// the client reads EOF in the TLS handshake (gate f13int-2, 18 Dec 2026).
// An HTTP status is never a drop: the server answered.
func connDropped(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var errno syscall.Errno
	// 10054 is WSAECONNRESET, the reset the suite's Windows runs see.
	return errors.As(err, &errno) && (errno == syscall.ECONNRESET || errno == 10054)
}

// getRetryingDrops sends GET rawURL with c, again while the connection is
// dropped (connDropped), at most attempts times, pause apart, logging each
// retry with logf. Only for requests that change nothing on the server.
func getRetryingDrops(logf func(string, ...any), c *http.Client, rawURL string, attempts int, pause time.Duration) (*http.Response, error) {
	for try := 1; ; try++ {
		resp, err := c.Get(rawURL)
		if err == nil || try >= attempts || !connDropped(err) {
			return resp, err
		}
		logf("GET %s: connection dropped (%v), retry %d of %d in %s", rawURL, err, try, attempts-1, pause)
		time.Sleep(pause)
	}
}

func TestConnDropped(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{name: "nil", err: nil, expected: false},
		{name: "eof in a url error", err: &url.Error{Op: "Get", URL: "https://x", Err: io.EOF}, expected: true},
		{name: "unexpected eof", err: fmt.Errorf("read: %w", io.ErrUnexpectedEOF), expected: true},
		{name: "reset", err: &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, expected: true},
		{name: "windows reset", err: &net.OpError{Op: "read", Net: "tcp", Err: syscall.Errno(10054)}, expected: true},
		{name: "timeout", err: &url.Error{Op: "Get", URL: "https://x", Err: errors.New("context deadline exceeded")}, expected: false},
		{name: "refused", err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, expected: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := connDropped(tt.err); got != tt.expected {
				t.Errorf("connDropped(%v) = %v, want %v", tt.err, got, tt.expected)
			}
		})
	}
}

// dropListener closes the first drops connections it accepts in the TLS
// handshake, after reading the client's hello: what a client sees when the
// router hands it to an OAuth server pod that is going away (EOF).
type dropListener struct {
	net.Listener
	drops atomic.Int32
}

func (l *dropListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil || l.drops.Add(-1) < 0 {
			return c, err
		}
		// Reading the hello first makes the close a clean FIN: closing with
		// unread data would send a reset instead.
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _ = c.Read(make([]byte, 4096))
		_ = c.Close()
	}
}

// dropServer is a TLS server that drops its first drops connections and
// answers every request with status, counting the requests it answers.
func dropServer(t *testing.T, drops int32, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var answered atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		answered.Add(1)
		w.WriteHeader(status)
	}))
	l := &dropListener{Listener: srv.Listener}
	l.drops.Store(drops)
	srv.Listener = l
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, &answered
}

// freshClient opens a new connection per request, as each test's own
// transport does for its first request to a host.
func freshClient(srv *httptest.Server) *http.Client {
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DisableKeepAlives = true
	tr.TLSClientConfig.MinVersion = tls.VersionTLS12
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func TestGetRetryingDrops(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		drops        int32
		status       int
		attempts     int
		wantErr      bool
		wantStatus   int
		wantAnswered int32
		wantRetries  int
	}{
		{name: "no drop", drops: 0, status: http.StatusOK, attempts: 4, wantStatus: http.StatusOK, wantAnswered: 1},
		{name: "two drops then an answer", drops: 2, status: http.StatusOK, attempts: 4, wantStatus: http.StatusOK, wantAnswered: 1, wantRetries: 2},
		{name: "an http status is never retried", drops: 0, status: http.StatusServiceUnavailable, attempts: 4, wantStatus: http.StatusServiceUnavailable, wantAnswered: 1},
		{name: "drops beyond the bound fail", drops: 10, status: http.StatusOK, attempts: 3, wantErr: true, wantRetries: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv, answered := dropServer(t, tt.drops, tt.status)
			retries := 0
			logf := func(format string, args ...any) {
				retries++
				t.Logf(format, args...)
			}
			resp, err := getRetryingDrops(logf, freshClient(srv), srv.URL+"/api/v1/me", tt.attempts, time.Millisecond)
			if resp != nil {
				_ = resp.Body.Close()
			}
			switch {
			case tt.wantErr && !connDropped(err):
				t.Fatalf("err = %v, want the last dropped connection's error", err)
			case !tt.wantErr && err != nil:
				t.Fatalf("err = %v, want none", err)
			case !tt.wantErr && resp.StatusCode != tt.wantStatus:
				t.Errorf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if got := answered.Load(); got != tt.wantAnswered {
				t.Errorf("requests answered = %d, want %d", got, tt.wantAnswered)
			}
			if retries != tt.wantRetries {
				t.Errorf("retries logged = %d, want %d", retries, tt.wantRetries)
			}
		})
	}
}
