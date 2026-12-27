package portal

import (
	"net/http"
	"net/url"
	"testing"
)

// The portal writes no namespace (step 5b): the Enable, Disable and maximum
// duration routes are gone.
func TestNamespaceWriteRoutesAreGone(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for _, p := range []string{"/admin/namespaces/other/enable", "/admin/namespaces/team-a/disable", "/admin/namespaces/team-a/max-duration"} {
		if rec := s.adminPost(t, p, "root", url.Values{"maxDuration": {"1h"}}, true); rec.Code != http.StatusNotFound {
			t.Errorf("POST %s as an administrator: %d, want 404", p, rec.Code)
		}
	}
	if len(s.kube.namespacePatches()) != 0 || len(s.kube.recorded) != 0 {
		t.Fatal("a removed route wrote")
	}
}
