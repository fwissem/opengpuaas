//go:build !e2e

package e2e

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func idleHeld(sampled time.Time) (*v1alpha1.GPUReservation, *resourcev1.ResourceClaim, *corev1.Pod) {
	at := metav1.NewTime(sampled)
	g := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "r", UID: "r-uid"}}
	g.Status.Phase, g.Status.ClaimName, g.Status.Device = v1alpha1.PhaseReserved, "claim", "gpu-0"
	g.Status.Usage = &v1alpha1.GPUReservationUsage{SampledAt: &at}
	g.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionIdle, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonNoActivity}}
	claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", UID: "claim-uid"}}
	claim.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
		Results: []resourcev1.DeviceRequestAllocationResult{{Driver: "d", Pool: "p", Device: "gpu-0"}}}}
	claim.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{{Resource: "pods", Name: "user", UID: "pod-uid"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "user", UID: "pod-uid"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	return g, claim, pod
}

// TestIdleNeedsALaterReading: a controller that stopped reading after one early
// figure leaves the flag on and the reservation Reserved, which proves nothing.
func TestIdleNeedsALaterReading(t *testing.T) {
	deadline := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		sampled time.Time
		change  func(g *v1alpha1.GPUReservation)
		want    bool
	}{
		{"a later reading", deadline.Add(time.Second), nil, true},
		{"one early reading, then none", deadline.Add(-2 * time.Minute), nil, false},
		{"a reading at the deadline", deadline, nil, false},
		{"no reading", deadline.Add(time.Second), func(g *v1alpha1.GPUReservation) { g.Status.Usage = nil }, false},
		{"unknown", deadline.Add(time.Second), func(g *v1alpha1.GPUReservation) { g.Status.Conditions[0].Status = metav1.ConditionUnknown }, false},
	} {
		g, _, _ := idleHeld(tc.sampled)
		if tc.change != nil {
			tc.change(g)
		}
		if err := idleAfter(g, deadline); (err == nil) != tc.want {
			t.Errorf("%s: %v, want it to count: %t", tc.name, err, tc.want)
		}
	}
}

// TestUnreleasedAndHolding: each sign of a release, and each thing lost or
// replaced, is an error or another answer.
func TestUnreleasedAndHolding(t *testing.T) {
	at := metav1.Now()
	g, claim, pod := idleHeld(at.Time)
	want, err := holding(g, claim, pod)
	if err != nil || unreleased(g) != nil {
		t.Fatalf("held: %v, %v", err, unreleased(g))
	}
	for name, change := range map[string]func(g *v1alpha1.GPUReservation){
		"expired":             func(g *v1alpha1.GPUReservation) { g.Status.Phase = v1alpha1.PhaseExpired },
		"being deleted":       func(g *v1alpha1.GPUReservation) { g.DeletionTimestamp = &at },
		"a deletion date":     func(g *v1alpha1.GPUReservation) { g.Status.DeleteAfter = &at },
		"a stop date":         func(g *v1alpha1.GPUReservation) { g.Status.PodsStopAt = &at },
		"a release date":      func(g *v1alpha1.GPUReservation) { g.Status.Usage.ReleaseAt = &at },
		"a release scheduled": func(g *v1alpha1.GPUReservation) { g.Status.Conditions[0].Type = v1alpha1.ConditionIdleReleaseScheduled },
		"the end told":        func(g *v1alpha1.GPUReservation) { g.Status.Conditions[0].Type = v1alpha1.ConditionExpired },
	} {
		g, _, _ := idleHeld(at.Time)
		if change(g); unreleased(g) == nil {
			t.Errorf("%s: taken for unreleased", name)
		}
	}
	for name, change := range map[string]func(g *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, p *corev1.Pod){
		"another claim in the status": func(g *v1alpha1.GPUReservation, _ *resourcev1.ResourceClaim, _ *corev1.Pod) {
			g.Status.ClaimName = "other"
		},
		"no allocation": func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) {
			c.Status.Allocation = nil
		},
		"an empty allocation": func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) {
			c.Status.Allocation.Devices.Results = nil
		},
		"two devices": func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) {
			c.Status.Allocation.Devices.Results = append(c.Status.Allocation.Devices.Results, c.Status.Allocation.Devices.Results[0])
		},
		"the claim being deleted": func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) {
			c.DeletionTimestamp = &at
		},
		"another device": func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) {
			c.Status.Allocation.Devices.Results[0].Device = "gpu-1"
		},
		"another pool": func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) {
			c.Status.Allocation.Devices.Results[0].Pool = "q"
		},
		"another driver": func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) {
			c.Status.Allocation.Devices.Results[0].Driver = "e"
		},
		"a new claim":        func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) { c.UID = "new" },
		"a new reservation":  func(g *v1alpha1.GPUReservation, _ *resourcev1.ResourceClaim, _ *corev1.Pod) { g.UID = "new" },
		"a new end":          func(g *v1alpha1.GPUReservation, _ *resourcev1.ResourceClaim, _ *corev1.Pod) { g.Status.ExpiresAt = &at },
		"the pod made again": func(_ *v1alpha1.GPUReservation, _ *resourcev1.ResourceClaim, p *corev1.Pod) { p.UID = "new" },
		"the pod ended": func(_ *v1alpha1.GPUReservation, _ *resourcev1.ResourceClaim, p *corev1.Pod) {
			p.Status.Phase = corev1.PodFailed
		},
		"the pod being stopped": func(_ *v1alpha1.GPUReservation, _ *resourcev1.ResourceClaim, p *corev1.Pod) {
			p.DeletionTimestamp = &at
		},
	} {
		g, c, p := idleHeld(at.Time)
		change(g, c, p)
		if got, err := holding(g, c, p); err == nil && got == want {
			t.Errorf("%s: taken for the same hold", name)
		}
	}
}
