package portal

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/fwissem/opengpuaas/internal/teams"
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

func TestAdminQuotasPageHasNoNamespaceForm(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	body := s.do("GET", "/admin/quotas?all=1", "root").Body.String()
	for _, bad := range []string{"Enable namespace", "Disable namespace", "Maximum duration", "/admin/namespaces/", "Namespace writes are disabled"} {
		if strings.Contains(body, bad) {
			t.Errorf("the page still holds %q", bad)
		}
	}
	if want := "oc label namespace other " + teams.DefaultTeamKey + "=&lt;team&gt;"; !strings.Contains(body, want) {
		t.Errorf("the page lacks the cluster administrator's hint %q", want)
	}
}

func TestRunFencesChecksTheQuotaFenceOnly(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	quota := s.kube.fenceProbes
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.srv.RunFences(ctx)
	if s.kube.fenceProbes != quota+1 || len(s.kube.namespacePatches()) != 0 {
		t.Errorf("quota probes %d -> %d, namespace dry runs %d: want one quota check and no namespace check", quota, s.kube.fenceProbes, len(s.kube.namespacePatches()))
	}
}
