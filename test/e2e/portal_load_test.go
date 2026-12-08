//go:build e2e

package e2e

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// pageLoadBound is the longest a page of the portal may take through the
// Route, body included.
const pageLoadBound = 5 * time.Second

// timedGet sends GET path with the session of c, reads the whole body and
// returns the status, the content type, the body size and the time taken.
// The request is abandoned after twice the bound, so a page that never ends
// fails the test instead of hanging it.
func timedGet(c *http.Client, host, path string) (int, string, int64, time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*pageLoadBound)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+path, nil)
	if err != nil {
		return 0, "", 0, 0, err
	}
	start := time.Now()
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", 0, time.Since(start), err
	}
	defer func() { _ = resp.Body.Close() }()
	n, err := io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, resp.Header.Get("Content-Type"), n, time.Since(start), err
}

// TestPortalAdminPagesLoadQuickly times each Admin view page, the user pages
// and the resources a browser loads with them (the stylesheet, the favicon)
// through the Route, as gpu-admin: each must answer, body included, within
// pageLoadBound. A page that keeps the browser waiting (Chrome's screenshot
// of /admin timed out) fails here.
func TestPortalAdminPagesLoadQuickly(t *testing.T) {
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)

	// The size of the history the Admin view reads from.
	{
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		var events corev1.EventList
		err := k8sClient.List(ctx, &events, client.MatchingFields{"involvedObject.kind": "GPUReservation"})
		cancel()
		if err != nil {
			t.Logf("listing the GPUReservation events: %v", err)
		} else {
			t.Logf("GPUReservation events in the cluster: %d", len(events.Items))
		}
	}

	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)

	paths := []struct {
		path string
		want int
	}{
		{"/admin", http.StatusOK},
		{"/admin/home", http.StatusOK},
		{"/admin/teams-namespaces", http.StatusOK},
		{"/admin/settings", http.StatusOK},
		{"/admin/fragmentation", http.StatusOK},
		{"/admin/pools", http.StatusOK},
		{"/inventory", http.StatusOK},
		{"/namespaces", http.StatusOK},
		{"/static/portal.css", http.StatusOK},
		{"/favicon.ico", 0}, // any status, but quickly
	}
	// The admin marker is granted asynchronously: wait for /admin first.
	poll(t, 2*time.Minute, "/admin answers 200 to "+adminTestUser, func(context.Context) (bool, string) {
		code, _, _, d, err := timedGet(admin, host, "/admin") //nolint:contextcheck // timedGet bounds the request with its own timeout (2*pageLoadBound)
		if err != nil {
			return false, err.Error()
		}
		return code == http.StatusOK, "status " + http.StatusText(code) + " in " + d.String()
	})
	for _, p := range paths {
		code, ctype, n, d, err := timedGet(admin, host, p.path)
		t.Logf("GET %-22s status %d, %8d bytes, %-30q in %v", p.path, code, n, ctype, d.Round(time.Millisecond))
		switch {
		case err != nil:
			t.Errorf("GET %s: %v after %v", p.path, err, d)
		case p.want != 0 && code != p.want:
			t.Errorf("GET %s: status %d, want %d", p.path, code, p.want)
		case d > pageLoadBound:
			t.Errorf("GET %s took %v, above %v", p.path, d, pageLoadBound)
		}
	}
}
