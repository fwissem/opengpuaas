//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Placement one at a time on the first pool, in either MIG mode. The packing
// scenarios of dynamic MIG are in packing_test.go (build tag dynamic).

// preferredCardAnnotation records the card a packed claim prefers.
const preferredCardAnnotation = "opengpuaas.io/preferred-card"

// poolAllocations returns the devices of the driver held by the portal's
// claims, as "namespace/claim=device".
func poolAllocations(ctx context.Context, driver string) ([]string, error) {
	var claims resourcev1.ResourceClaimList
	if err := k8sClient.List(ctx, &claims, client.MatchingLabels{"app.kubernetes.io/part-of": "opengpuaas"}); err != nil {
		return nil, err
	}
	var held []string
	for _, c := range claims.Items {
		if c.Status.Allocation == nil {
			continue
		}
		for _, r := range c.Status.Allocation.Devices.Results {
			if r.Driver == driver {
				held = append(held, c.Namespace+"/"+c.Name+"="+r.Device)
			}
		}
	}
	slices.Sort(held)
	return held, nil
}

// waitFirstPoolFree waits until no claim of the portal holds a device of the
// first pool, whose DeviceClass selects the driver of the same name.
func waitFirstPoolFree(t *testing.T) string {
	t.Helper()
	pool := firstPool()
	if pool == "" {
		t.Fatal("the first pool is unknown: the policy parameters cannot be read")
	}
	poll(t, 3*time.Minute, "no device of "+pool+" allocated", func(ctx context.Context) (bool, string) {
		held, err := poolAllocations(ctx, pool)
		if err != nil {
			return false, err.Error()
		}
		return len(held) == 0, strings.Join(held, ", ")
	})
	return pool
}

// reserveOne creates a 20Gi assignment on the first pool and waits until it
// is reserved with a card.
func reserveOne(t *testing.T, ns, name string) *v1alpha1.GPUReservation {
	t.Helper()
	ga := newAssignment(ns, name)
	createAssignment(t, ga)
	return waitForAssignment(t, ga, 3*time.Minute, "phase Reserved with a card", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Card != ""
	})
}

// eventsWithReason returns the messages of the namespace's events with the
// reason.
func eventsWithReason(t *testing.T, ns, reason string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return listEventsWithReason(ctx, t, ns, reason)
}

// listEventsWithReason is eventsWithReason under the caller's context.
func listEventsWithReason(ctx context.Context, t *testing.T, ns, reason string) []string {
	t.Helper()
	var list corev1.EventList
	if err := k8sClient.List(ctx, &list, client.InNamespace(ns)); err != nil {
		t.Fatalf("list events of %s: %v", ns, err)
	}
	var out []string
	for _, e := range list.Items {
		if e.Reason == reason {
			out = append(out, e.InvolvedObject.Name+": "+e.Message)
		}
	}
	return out
}

// waitEventsWithReason polls, up to a minute, until the namespace lists
// exactly want events with the reason: a condition written by the
// controller can be read before its event is listable.
func waitEventsWithReason(t *testing.T, ns, reason string, want int) {
	t.Helper()
	poll(t, time.Minute, fmt.Sprintf("%d %s event(s)", want, reason), func(ctx context.Context) (bool, string) {
		got := listEventsWithReason(ctx, t, ns, reason)
		return len(got) == want, fmt.Sprintf("%s events %v", reason, got)
	})
}

// queuedThenReserved creates two 20Gi assignments together on the empty
// first pool, in a new namespace with the prefix. The second waits for the
// first's placement (reason Queued) unless the first was reserved before the
// controller looked at the second; both end Reserved, and are returned so.
func queuedThenReserved(t *testing.T, prefix string) (first, second *v1alpha1.GPUReservation) {
	t.Helper()
	requireAssignmentAPI(t)
	waitFirstPoolFree(t)
	ns := newTestNamespace(t, prefix)
	joinTeam(t, ns)

	first, second = newAssignment(ns, "e2e-queue-1"), newAssignment(ns, "e2e-queue-2")
	createAssignment(t, first)
	createAssignment(t, second)

	// Poll fast: the wait lasts as long as one allocation.
	sawQueued := ""
	got := &v1alpha1.GPUReservation{}
	deadline := time.Now().Add(3 * time.Minute)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(second), got)
		cancel()
		if err == nil {
			for _, c := range got.Status.Conditions {
				if c.Type == v1alpha1.ConditionReserved && c.Reason == "Queued" && sawQueued == "" {
					sawQueued = c.Message
				}
			}
			if got.Status.Phase == v1alpha1.PhaseReserved && got.Status.Card != "" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s not Reserved within 3m: phase %q, error %v", second.Name, got.Status.Phase, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if sawQueued != "" {
		t.Logf("%s was queued: %s", second.Name, sawQueued)
		if want := "waiting for the placement of " + ns + "/" + first.Name; !strings.HasPrefix(sawQueued, want) {
			t.Errorf("Queued message %q, want it to start with %q", sawQueued, want)
		}
	} else {
		t.Logf("%s was not seen queued: the first was placed before the controller looked at it (events: %v)",
			second.Name, eventsWithReason(t, ns, "Queued"))
	}
	firstGot := waitForAssignment(t, first, 3*time.Minute, "phase Reserved with a card", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Card != ""
	})
	t.Logf("first on card %s, second on card %s", firstGot.Status.Card, got.Status.Card)
	return firstGot, got
}

// TestQueuedThenReserved: of two 20Gi assignments created together on the
// empty first pool, the second is queued behind the first's placement (or
// the first was placed before the controller looked at it), and both end
// Reserved. On dynamic MIG, TestQueuedThenReservedPacked also checks that
// the second lands on the first's card.
func TestQueuedThenReserved(t *testing.T) {
	queuedThenReserved(t, "queued")
}
