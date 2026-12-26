package portal

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
)

// Keep this assertion outside the registration file. Losing the provider
// or moving it to a pointer receiver must fail even in a standalone build.
var _ interface {
	writeWorkflowCases() map[string][2]func(*testing.T, testServer, map[string]string)
} = testServer{}

// Pool edits and inventory refreshes must see the same objects. Keep the
// inventory reader for device classes, resource slices and reservations.
type adminWorkflowReader struct {
	client.Reader
	pools *fakeKube
}

func (r adminWorkflowReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*v1alpha1.GPUPoolList); ok {
		return r.pools.List(ctx, list, opts...)
	}
	return r.Reader.List(ctx, list, opts...)
}

// Each pair seeds the admin fixture and checks the stored result after the
// browser finishes. Reservation cases start with an idle Timed reservation.
func adminWorkflowCases() map[string][2]func(*testing.T, testServer, map[string]string) {
	reservation := func(t *testing.T, s testServer, fx map[string]string) {
		t.Helper()
		if s.kube.get(fx["namespace"], fx["reservation"]) == nil {
			t.Fatal("missing admin reservation fixture")
		}
		s.sar.mu.Lock()
		defer s.sar.mu.Unlock()
		for _, verb := range []string{"get", "list", "patch", "update", "delete"} {
			s.sar.rules = append(s.sar.rules, rule{"group:portal-admins", verb, auth.APIGroup, "gpureservations", "", fx["namespace"]})
		}
	}
	lifetime := func(t *testing.T, s testServer, fx map[string]string) {
		reservation(t, s, fx)
		setLifetimeLimit(s, "40Gi")
	}
	pools := func(_ *testing.T, s testServer, fx map[string]string) {
		s.kube.gpuPools = []v1alpha1.GPUPool{poolObject(fx["poolSlice"]), poolObject(fx["poolSecond"])}
		s.srv.inventory.reader = adminWorkflowReader{Reader: s.invr, pools: s.kube}
	}
	updatedPool := func(t *testing.T, s testServer, name string, count int) *v1alpha1.GPUPool {
		t.Helper()
		p := s.kube.pool(name)
		if p == nil || !p.Spec.SwitchedOn(false) || len(trailOf(p)) != count || len(s.kube.writes) != count {
			t.Fatalf("want an enabled pool with exactly %d updates and trail entries", count)
		}
		return p
	}
	return map[string][2]func(*testing.T, testServer, map[string]string){
		"A-renew": {reservation, func(t *testing.T, s testServer, fx map[string]string) {
			a := s.kube.get(fx["namespace"], fx["reservation"])
			if a == nil || a.Spec.Duration == nil || a.Spec.Duration.Duration != 2*time.Hour ||
				a.Status.ExpiresAt == nil || !a.Status.ExpiresAt.Time.Equal(a.CreationTimestamp.Add(2*time.Hour)) {
				t.Error("confirmed shortening must end two hours after creation")
			}
			if len(s.kube.patches) != 2 || len(s.kube.recorded) != 2 ||
				s.kube.recorded[0].Reason != reasonAdminRenewed || !strings.Contains(s.kube.recorded[0].Message, "48h") ||
				s.kube.recorded[1].Reason != reasonAdminRenewed {
				t.Error("only the 48h renewal and confirmed shortening may write")
			}
		}},
		"A-delete": {reservation, func(t *testing.T, s testServer, fx map[string]string) {
			if s.kube.get(fx["namespace"], fx["reservation"]) != nil || len(s.kube.deleted) != 1 ||
				len(s.kube.recorded) != 1 || s.kube.recorded[0].Reason != reasonAdminDeleted {
				t.Error("confirmed deletion must remove the reservation exactly once")
			}
		}},
		"A-make-lifetime": {lifetime, func(t *testing.T, s testServer, fx map[string]string) {
			a := s.kube.get(fx["namespace"], fx["reservation"])
			if a == nil || a.Spec.Kind != v1alpha1.KindLifetime || a.Spec.Approval == nil ||
				a.Spec.Approval.Decision != v1alpha1.DecisionApproved || a.Spec.Approval.By != "root" ||
				len(trailOf(a)) != 1 || len(s.kube.writes) != 1 || len(s.kube.recorded) != 1 ||
				s.kube.recorded[0].Reason != reasonAdminLifetimeSet {
				t.Error("Lifetime and its approval must be recorded in one update")
			}
		}},
		"A-pool-settings": {pools, func(t *testing.T, s testServer, fx map[string]string) {
			p := updatedPool(t, s, fx["poolSlice"], 1)
			if !strings.HasPrefix(p.Spec.DisplayName, "Workflow ") {
				t.Error("rename must persist after cancelling disable")
			}
		}},
		"A-price": {pools, func(t *testing.T, s testServer, fx map[string]string) {
			p := updatedPool(t, s, fx["poolSlice"], 2)
			trail := trailOf(p)
			if len(p.Spec.Pricing) != 0 || !strings.Contains(trail[0].What, "0.55 per GB-hour") ||
				!strings.Contains(trail[1].What, "removed") {
				t.Error("the new price must be added and then removed")
			}
		}},
		"A-maintenance": {pools, func(t *testing.T, s testServer, fx map[string]string) {
			p := updatedPool(t, s, fx["poolSecond"], 2)
			trail := trailOf(p)
			if len(p.Spec.Maintenance) != 0 || !strings.Contains(trail[0].What, "maintenance on Card") ||
				!strings.Contains(trail[1].What, "maintenance cleared on Card") {
				t.Error("card maintenance must be set and cleared exactly once")
			}
		}},
	}
}

func TestAdminWorkflowCases(t *testing.T) {
	cases := adminWorkflowCases()
	for _, id := range []string{"A-renew", "A-delete", "A-make-lifetime", "A-pool-settings", "A-price", "A-maintenance"} {
		t.Run(id, func(t *testing.T) {
			pair := cases[id]
			if pair[0] == nil || pair[1] == nil {
				t.Fatal("missing admin seed or verification")
			}
			s := newTestServer(t)
			fx := map[string]string{"namespace": "team-b", "reservation": "timed", "poolSlice": "pool-a", "poolSecond": "pool-b"}
			switch id {
			case "A-renew", "A-delete", "A-make-lifetime":
				idleAssignment(s, fx["namespace"], fx["reservation"])
				pair[0](t, s, fx)
				if id == "A-make-lifetime" && s.invr.gpuPools[0].Spec.LifetimeLimit == nil {
					t.Error("missing Lifetime allowance")
				}
			default:
				pair[0](t, s, fx)
				if s.kube.pool(fx["poolSlice"]) == nil || s.kube.pool(fx["poolSecond"]) == nil {
					t.Error("missing writable pools")
				}
			}
			if len(s.kube.writes)+len(s.kube.patches)+len(s.kube.deleted) != 0 {
				t.Error("seeding must not record a write")
			}
		})
	}
}

func TestAdminWorkflowPoolInventory(t *testing.T) {
	s := newTestServer(t)
	fx := map[string]string{"poolSlice": "pool-a", "poolSecond": "pool-b"}
	adminWorkflowCases()["A-maintenance"][0](t, s, fx)
	first, second := s.kube.pool(fx["poolSlice"]), s.kube.pool(fx["poolSecond"])
	first.Spec.DisplayName = "Workflow renamed"
	from := metav1.NewTime(s.clk.Now().Add(2 * time.Hour))
	second.Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-0", From: from}}
	for _, pool := range []*v1alpha1.GPUPool{first, second} {
		if err := s.kube.Update(t.Context(), pool); err != nil {
			t.Fatal("cannot update the writable pool fixture")
		}
	}
	view, err := s.srv.inventory.View(t.Context(), false)
	if err != nil {
		t.Fatal("cannot read inventory after pool updates")
	}
	if !strings.Contains(poolNamed(t, view, first.Name).ReadableName, first.Spec.DisplayName) {
		t.Error("inventory missed the pool rename")
	}
	cards := poolNamed(t, view, second.Name).Cards
	if len(cards) != 1 || cards[0].Maintenance != from.UTC().Format(time.RFC3339) {
		t.Error("inventory missed the scheduled card maintenance")
	}
}
