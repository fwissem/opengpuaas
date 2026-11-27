//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// The simulated driver's second pool (hack/sim-driver/deploy/base): one card
// with two 40Gi partitions and the full 80Gi device, which share the card's
// counters. Its DeviceClass selects the driver of the same name.
const (
	secondPoolDriver = secondPool
	// reasonUnknownSize and reasonNoCapacity are the controller's reasons.
	reasonUnknownSize = v1alpha1.ReasonUnknownSize
	reasonNoCapacity  = v1alpha1.ReasonNoCapacity
)

// poolBAssignment asks for memory on the second pool.
func poolBAssignment(ns, name, memory string) *v1alpha1.GPUAssignment {
	ga := newAssignment(ns, name)
	ga.Spec.Pool = secondPool
	ga.Spec.Memory = resource.MustParse(memory)
	return ga
}

func reservedReason(g *v1alpha1.GPUAssignment) (string, string) {
	c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved)
	if c == nil {
		return "", ""
	}
	return c.Reason, c.Message
}

// poolBAllocations returns the devices of the second pool's driver held by
// the portal's claims, as "namespace/claim=device".
func poolBAllocations(ctx context.Context) ([]string, error) {
	var claims resourcev1.ResourceClaimList
	if err := k8sClient.List(ctx, &claims, client.MatchingLabels{"app.kubernetes.io/part-of": "dra-gpu-portal"}); err != nil {
		return nil, err
	}
	var held []string
	for _, c := range claims.Items {
		if c.Status.Allocation == nil {
			continue
		}
		for _, r := range c.Status.Allocation.Devices.Results {
			if r.Driver == secondPoolDriver {
				held = append(held, c.Namespace+"/"+c.Name+"="+r.Device)
			}
		}
	}
	slices.Sort(held)
	return held, nil
}

// waitPoolBFree waits until no claim of the portal holds a device of the
// second pool, for instance one an earlier test is still releasing.
func waitPoolBFree(t *testing.T) {
	t.Helper()
	poll(t, 3*time.Minute, "no device of "+secondPool+" allocated", func(ctx context.Context) (bool, string) {
		held, err := poolBAllocations(ctx)
		if err != nil {
			return false, err.Error()
		}
		return len(held) == 0, strings.Join(held, ", ")
	})
}

func waitReserved(t *testing.T, ga *v1alpha1.GPUAssignment) *v1alpha1.GPUAssignment {
	t.Helper()
	return waitForAssignment(t, ga, 3*time.Minute, "phase Reserved", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
}

func waitNoCapacity(t *testing.T, ga *v1alpha1.GPUAssignment) string {
	t.Helper()
	got := waitForAssignment(t, ga, time.Minute, "phase Pending, reason NoCapacity", func(g *v1alpha1.GPUAssignment) bool {
		reason, _ := reservedReason(g)
		return g.Status.Phase == v1alpha1.PhasePending && reason == reasonNoCapacity
	})
	_, msg := reservedReason(got)
	return msg
}

// assertNoClaim checks that the assignment's claim was not created.
func assertNoClaim(t *testing.T, ga *v1alpha1.GPUAssignment) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var cur v1alpha1.GPUAssignment
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &cur); err != nil {
		t.Fatalf("get assignment: %v", err)
	}
	if cur.Status.ClaimName == "" {
		return
	}
	err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: cur.Status.ClaimName}, &resourcev1.ResourceClaim{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("claim %s: got %v, want not found", cur.Status.ClaimName, err)
	}
}

// TestUnknownSizeRejected checks that a size the second pool does not offer
// fails the assignment with UnknownSize, the sizes the driver publishes and
// the nearest larger size, and creates no claim.
func TestUnknownSizeRejected(t *testing.T) {
	requireAssignmentAPI(t)
	ns := newTestNamespace(t, "size-unknown")
	optIn(t, ns)

	tests := []struct {
		memory      string
		wantNearest string // "" when no larger size exists
	}{
		{"120Gi", ""},
		{"30Gi", "40Gi"},
	}
	for _, tt := range tests {
		t.Run(tt.memory, func(t *testing.T) {
			ga := poolBAssignment(ns, "e2e-size-"+strings.ToLower(tt.memory), tt.memory)
			createAssignment(t, ga)
			got := waitForAssignment(t, ga, time.Minute, "phase Failed, reason UnknownSize", func(g *v1alpha1.GPUAssignment) bool {
				reason, _ := reservedReason(g)
				return g.Status.Phase == v1alpha1.PhaseFailed && reason == reasonUnknownSize
			})
			_, msg := reservedReason(got)
			want := fmt.Sprintf("pool %s does not offer %s; sizes: 40Gi, 80Gi", secondPool, tt.memory)
			if tt.wantNearest != "" {
				want += " (nearest larger: " + tt.wantNearest + ")"
			}
			if msg != want {
				t.Errorf("message = %q, want %q", msg, want)
			}
			assertNoClaim(t, ga)
			t.Logf("%s: %s", tt.memory, msg)
		})
	}
}

// TestNoCapacityThenRelease fills the second pool's two 40Gi partitions, then
// checks that a third 40Gi assignment waits with NoCapacity and is reserved
// once one of the first two is deleted. The assignments are created one at a
// time: claims not yet allocated are not counted, so three created at once
// would all get a claim.
func TestNoCapacityThenRelease(t *testing.T) {
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	ns := newTestNamespace(t, "size-nocap")
	optIn(t, ns)

	first := poolBAssignment(ns, "e2e-40-a", "40Gi")
	createAssignment(t, first)
	waitReserved(t, first)
	second := poolBAssignment(ns, "e2e-40-b", "40Gi")
	createAssignment(t, second)
	waitReserved(t, second)

	third := poolBAssignment(ns, "e2e-40-c", "40Gi")
	createAssignment(t, third)
	msg := waitNoCapacity(t, third)
	if !strings.Contains(msg, "2 of 2 in use") {
		t.Errorf("NoCapacity message %q does not say 2 of 2 in use", msg)
	}
	assertNoClaim(t, third)

	deleteAssignment(t, first)
	got := waitReserved(t, third)
	t.Logf("after the release: %s reserved on device %s", third.Name, got.Status.Device)
}

// TestCountersBlockPartitions reserves the second pool's full 80Gi device,
// then checks that a 40Gi assignment waits with NoCapacity although no 40Gi
// device is allocated (the counters of the card are used up), and is
// reserved once the 80Gi assignment is released.
func TestCountersBlockPartitions(t *testing.T) {
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	ns := newTestNamespace(t, "size-counters")
	optIn(t, ns)

	full := poolBAssignment(ns, "e2e-80", "80Gi")
	createAssignment(t, full)
	reservedFull := waitReserved(t, full)

	part := poolBAssignment(ns, "e2e-40", "40Gi")
	createAssignment(t, part)
	msg := waitNoCapacity(t, part)
	t.Logf("40Gi while the full device is reserved: %s", msg)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	held, err := poolBAllocations(ctx)
	if err != nil {
		t.Fatalf("list claims: %v", err)
	}
	want := []string{ns + "/" + reservedFull.Status.ClaimName + "=" + reservedFull.Status.Device}
	if !slices.Equal(held, want) {
		t.Errorf("allocated devices of %s = %v, want only the full device %v", secondPool, held, want)
	}

	deleteAssignment(t, full)
	got := waitReserved(t, part)
	t.Logf("after the release: %s reserved on device %s", part.Name, got.Status.Device)
}
