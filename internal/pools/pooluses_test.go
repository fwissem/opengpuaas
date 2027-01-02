package pools

import (
	"encoding/json"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestKeptUsesAreSmall: users choose how large a claim or a reservation is, so
// of the largest one only a few short texts stay, and of one that names no
// class asked for nothing. That the decisions stay the same is in
// TestCountRemoval and TestPoolBypass.
func TestKeptUsesAreSmall(t *testing.T) {
	t.Parallel()
	large := strings.Repeat("x", 1<<20)
	const most = 1000
	size := func(what string, kept any, n int) {
		t.Helper()
		if text, err := json.Marshal(kept); err != nil || n != 1 || len(text) > most {
			t.Errorf("%s: %d kept with %d bytes, %v; want 1 with %d at most", what, n, len(text), err, most)
		}
	}
	fill := func(m *metav1.ObjectMeta) {
		m.Annotations, m.Labels = map[string]string{"a": large}, map[string]string{"l": large}
		m.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: large}}
		m.Finalizers = []string{large}
	}
	claim := func(change func(*resourcev1.ResourceClaim)) resourcev1.ResourceClaim {
		return removalClaim("a", func(c *resourcev1.ResourceClaim) {
			fill(&c.ObjectMeta)
			for i := range c.Spec.Devices.Requests {
				c.Spec.Devices.Requests[i].Name = large
			}
			c.Spec.Devices.Constraints = []resourcev1.DeviceConstraint{{Requests: []string{large}}}
			c.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{Device: large}}}}
			change(c)
		}, exactly(removalPool), firstAvailable(large, removalPool), exactly(removalPool), exactly("other"))
	}
	names := []string{removalPool, "protected"}
	for what, change := range map[string]func(*resourcev1.ResourceClaim){
		"the claim of a reservation": ownedBy("a"),
		"the name of the owner": func(c *resourcev1.ResourceClaim) {
			ownedBy("a")(c)
			c.OwnerReferences[0].Name = large
		},
		"the UID of the owner": func(c *resourcev1.ResourceClaim) {
			ownedBy("a")(c)
			c.OwnerReferences[0].UID = types.UID(large)
		},
		"an owner of another kind": func(c *resourcev1.ResourceClaim) {
			ownedBy("a")(c)
			c.OwnerReferences[0].Kind = large
		},
	} {
		kept := KeepClaims(nil, []resourcev1.ResourceClaim{claim(change)}, names)
		size(what, kept, len(kept))
	}
	if kept := KeepClaims(nil, []resourcev1.ResourceClaim{claim(ownedBy("a"))}, []string{"protected"}); len(kept) != 0 {
		t.Errorf("a claim that names no class asked for is kept")
	}

	ga := removalReservation("a", v1alpha1.PhaseReserved, func(ga *v1alpha1.GPUReservation) {
		lifetime(ga)
		fill(&ga.ObjectMeta)
		ga.Spec.Approval.Reason = large
		ga.Status.Conditions[0].Message = large
		ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: large})
	})
	kept := KeepReservations(nil, []v1alpha1.GPUReservation{ga}, names)
	size("a reservation", kept, len(kept))
	if kept := KeepReservations(nil, []v1alpha1.GPUReservation{ga}, []string{"protected"}); len(kept) != 0 {
		t.Errorf("a reservation of no pool asked for is kept")
	}
}
