package portal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// unreadKube is an API server that fails each read of one object of a kind.
type unreadKube struct {
	*fakeKube
	kind string
}

func (k *unreadKube) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if fmt.Sprintf("%T", obj) == k.kind {
		return errors.New("etcdserver: request timed out")
	}
	return k.fakeKube.Get(ctx, key, obj, opts...)
}

// lostParamsKube is an API server on which the policy parameters are deleted
// after their first read.
type lostParamsKube struct{ *fakeKube }

func (k *lostParamsKube) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.ConfigMap); ok && k.paramGets > 0 {
		return apierrors.NewNotFound(corev1.Resource("configmaps"), key.Name)
	}
	return k.fakeKube.Get(ctx, key, obj, opts...)
}

// teamDoors are the saves of the team pages that can take the access of team-a
// to pool-a, as the pages send them.
var teamDoors = map[string]struct {
	path string
	form func() url.Values
}{
	"team off":       {"/admin/teams/team-a/enabled", func() url.Values { return poolSave("3") }},
	"access off":     {"/admin/teams/team-a/pools/pool-a", func() url.Values { return teamSave("3", "poolDefault", "false") }},
	"pool defaults":  {"/admin/teams/team-a/pools/pool-a/reset", func() url.Values { return poolSave("3") }},
	"every pool off": {"/admin/teams/team-a/pools-off", func() url.Values { return poolSave("3") }},
}

// grantedTo is a team with access to pool-a.
func grantedTo(team string, mutate ...func(*v1alpha1.GPUTeamSpec)) v1alpha1.GPUTeam {
	return teamObject(team, team, append([]func(*v1alpha1.GPUTeamSpec){func(sp *v1alpha1.GPUTeamSpec) {
		sp.Pools = []v1alpha1.TeamPool{{Pool: "pool-a", Access: v1alpha1.PoolAccessOn}}
	}}, mutate...)...)
}

// closingServer is a portal with the managed pool pool-a, open to team-a only.
func closingServer(t *testing.T) testServer {
	t.Helper()
	s, _ := newPoolServer(t, "pool-a")
	gp := poolObject("pool-a")
	gp.Status.AppliedPricing = openSettings("pool-a", s.clk.Now()).Status.AppliedPricing
	gp.Spec.Default = new(false)
	s.kube.gpuPools = []v1alpha1.GPUPool{gp, poolObject("pool-b")}
	s.kube.poolClasses["pool-a"] = acceptedPool("pool-a")
	s.kube.gpuTeams = []v1alpha1.GPUTeam{grantedTo("team-a")}
	return s
}

// TestTeamSaveThatTakesTheLastAccess: when a save of a team page takes the last
// access to an open managed pool, its confirmation says that the pool closes.
func TestTeamSaveThatTakesTheLastAccess(t *testing.T) {
	t.Parallel()
	const (
		closes = "closes: No team has access. What runs goes on."
		stays  = "stays closed: No team has access. What runs goes on."
	)
	for _, tc := range []struct {
		name   string
		change func(s testServer)
		says   string
	}{
		{"the last team", func(testServer) {}, closes},
		{"the other team is switched off", func(s testServer) {
			s.kube.gpuTeams = append(s.kube.gpuTeams, grantedTo("team-b", func(sp *v1alpha1.GPUTeamSpec) { sp.Enabled = false }))
		}, closes},
		{"another team has access", func(s testServer) { s.kube.gpuTeams = append(s.kube.gpuTeams, grantedTo("team-b")) }, ""},
		{"closed already, without a price", func(s testServer) { s.kube.gpuPools[0].Status.AppliedPricing = nil }, stays},
		{"switched off already", func(s testServer) { s.kube.gpuPools[0].Spec.Enabled = new(false) }, ""},
		{"not accepted yet", func(s testServer) {
			s.kube.poolClasses["pool-a"] = poolClass("pool-a", metav1.ConditionFalse, pools.ReasonPoolPreparing, "Five minutes.")
		}, stays},
		{"its new nodes are being judged", func(s testServer) { s.kube.poolClasses["pool-a"].Generation++ }, stays},
		{"being judged, another team has access", func(s testServer) {
			s.kube.poolClasses["pool-a"].Generation++
			s.kube.gpuTeams = append(s.kube.gpuTeams, grantedTo("team-b"))
		}, ""},
		{"being removed", func(s testServer) { s.kube.poolClasses["pool-a"].DeletionTimestamp = new(metav1.Now()) }, ""},
		{"made by hand", func(s testServer) { s.srv.cfg.ManagedPools = nil }, ""},
	} {
		for door, d := range teamDoors {
			t.Run(tc.name+", "+door, func(t *testing.T) {
				t.Parallel()
				s := closingServer(t)
				tc.change(s)
				rec := s.adminPost(t, d.path, "root", unconfirmed(d.form()), true)
				body := textOf(mainContent(rec.Body.String()))
				if rec.Code != http.StatusOK || !strings.Contains(body, tc.says) || tc.says == "" && strings.Contains(body, "What runs goes on.") {
					t.Fatalf("%d, want a page that says of the pool %q\n%s", rec.Code, tc.says, body)
				}
				form := hiddenFields(rec.Body.String())
				if rec := s.adminPost(t, d.path, "root", form, true); rec.Code != http.StatusSeeOther {
					t.Errorf("confirmed: %d\n%s", rec.Code, textOf(mainContent(rec.Body.String())))
				}
			})
		}
	}

	t.Run("a default pool", func(t *testing.T) {
		t.Parallel()
		s := closingServer(t)
		s.kube.gpuPools[0].Spec.Default = new(true)
		d := teamDoors["every pool off"]
		if body := s.adminPost(t, d.path, "root", unconfirmed(d.form()), true).Body.String(); strings.Contains(textOf(body), " closes") {
			t.Errorf("a pool of every team closes:\n%s", textOf(mainContent(body)))
		}
	})

	t.Run("without settings", func(t *testing.T) {
		t.Parallel()
		s := closingServer(t)
		s.kube.gpuPools = s.kube.gpuPools[1:]
		d := teamDoors["team off"]
		rec := s.adminPost(t, d.path, "root", unconfirmed(d.form()), true)
		if body := textOf(mainContent(rec.Body.String())); rec.Code != http.StatusOK || strings.Contains(body, " closes") {
			t.Errorf("%d, a pool that is closed already closes:\n%s", rec.Code, body)
		}
	})

	t.Run("not to be read", func(t *testing.T) {
		t.Parallel()
		for _, kind := range []string{"*v1alpha1.GPUPool", "*v1alpha1.GPUPoolClass", "levels", "no parameters"} {
			s := closingServer(t)
			s.srv.kube = &unreadKube{s.kube, kind}
			switch kind {
			case "levels":
				s.kube.gpuPools[0].Spec.Level = "gold"
				s.kube.params.Data[teams.ParamLevels] = "gold,,gold"
			case "no parameters":
				s.kube.gpuPools[0].Spec.Level = "gold"
				s.srv.kube = &lostParamsKube{s.kube}
			}
			d := teamDoors["team off"]
			rec := s.adminPost(t, d.path, "root", unconfirmed(d.form()), true)
			if body := textOf(mainContent(rec.Body.String())); !strings.Contains(body, "closes if no other team has access: its settings cannot be read now.") {
				t.Errorf("%s: %d, hidden:\n%s", kind, rec.Code, body)
			}
		}
	})

	t.Run("the other team lost it meanwhile", func(t *testing.T) {
		t.Parallel()
		for door, d := range teamDoors {
			s := closingServer(t)
			s.kube.gpuTeams = append(s.kube.gpuTeams, grantedTo("team-b"))
			seen := hiddenFields(s.adminPost(t, d.path, "root", unconfirmed(d.form()), true).Body.String())
			s.kube.gpuTeams = s.kube.gpuTeams[:1]
			rec := s.adminPost(t, d.path, "root", seen, true)
			if rec.Code != http.StatusOK || !strings.Contains(textOf(rec.Body.String()), closes) || len(trailOf(&s.kube.gpuTeams[0])) != 0 {
				t.Errorf("%s: %d, saved without a word that the pool closes", door, rec.Code)
			}
		}
	})
}
