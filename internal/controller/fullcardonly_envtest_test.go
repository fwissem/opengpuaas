package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Cards reserved for whole-card use on pool b, whose cards GPU-B-0 and
// GPU-B-1 each hold two 40Gi partitions and a full 80Gi device (see
// createDeviceClasses).

// setFullCardOnly sets, or removes when value is empty, the key
// fullCardOnly.<pool> of the parameter ConfigMap, as a cluster administrator
// does: policy-params-protection lets whoever may update gpureservation-policy change
// it.
func setFullCardOnly(t *testing.T, pool, value string) {
	t.Helper()
	var v any = value
	if value == "" {
		v = nil
	}
	body, err := json.Marshal(map[string]any{"data": map[string]any{fullCardOnlyKey(pool): v}})
	if err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: policyParamsKey.Namespace, Name: policyParamsKey.Name}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := adminClient.Patch(ctx, cm, client.RawPatch(types.MergePatchType, body)); err != nil {
		t.Fatalf("set %s to %q: %v", fullCardOnlyKey(pool), value, err)
	}
}

// fullCardOnlyGauge returns opengpuaas_full_card_only_cards of the pool.
func fullCardOnlyGauge(t *testing.T, pool string) float64 {
	t.Helper()
	f := gather(t)[metricFullCardOnlyCards]
	if f == nil {
		return -1
	}
	for _, m := range f.GetMetric() {
		if labelValue(m, "pool") == pool {
			return m.GetGauge().GetValue()
		}
	}
	return -1
}

// claimSelectors waits for the assignment's claim and returns the card it
// prefers and the selector of its "any" alternative.
func claimSelectors(t *testing.T, ga *v1alpha1.GPUReservation) (preferred, anyCard string) {
	t.Helper()
	waitForAssignment(t, ga, "phase Pending with a claim", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation)
	})
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatalf("get claim of %s: %v", ga.Name, err)
	}
	alts := claim.Spec.Devices.Requests[0].FirstAvailable
	if len(alts) != 2 {
		t.Fatalf("claim of %s has %d alternatives, want 2", ga.Name, len(alts))
	}
	return claim.Annotations[AnnotationPreferredCard], alts[1].Selectors[0].CEL.Expression
}

// TestFullCardOnly: with GPU-B-1 reserved for whole-card use (and an
// identity that names no card, which is ignored), an 80Gi request prefers
// GPU-B-1 although GPU-B-0 is as empty and first by ID; 40Gi requests go to
// GPU-B-0 only, their "any" alternative ruling GPU-B-1 out; a third 40Gi
// request waits with NoCapacity and the reservation in its message although
// GPU-B-1 is empty. Once the reservation is removed, that request goes to
// GPU-B-1 with a plain "any" alternative on its periodic requeue, with no
// other event.
func TestFullCardOnly(t *testing.T) {
	requirePoolBFree(t)
	setFullCardOnly(t, testPoolB, " "+testCardB1+" , GPU-B-404 ")
	// Removed even when the test fails: the other tests need no reservation.
	t.Cleanup(func() { setFullCardOnly(t, testPoolB, "") })
	ns := newNamespace(t, true)
	size := `device.capacity["` + testDriverB + `"].memory == quantity("40Gi")`
	excluding := size + ` && !("uuid" in device.attributes["gpu-b.example.com"] && device.attributes["gpu-b.example.com"].uuid in ["GPU-B-1"])`

	// The full card: the reserved card first.
	whole := createAssignment(t, ns, "fco-whole", time.Hour, onPool(testPoolB, "80Gi"))
	t.Cleanup(func() { releaseAssignment(t, whole) })
	preferred, anyCard := claimSelectors(t, whole)
	if preferred != testCardB1 || anyCard != `device.capacity["`+testDriverB+`"].memory == quantity("80Gi")` {
		t.Errorf("80Gi claim prefers %q with any %s, want %s and no exclusion", preferred, anyCard, testCardB1)
	}
	got := reserveThrough(t, whole, "gpu-1-full", SubRequestPreferred)
	if got.Status.Card != testCardB1 {
		t.Errorf("80Gi on card %q, want %q", got.Status.Card, testCardB1)
	}
	eventually(t, waitTimeout, "gauge of reserved cards 1", func(context.Context) (bool, string) {
		n := fullCardOnlyGauge(t, testPoolB)
		return n == 1, fmt.Sprint(n)
	})
	releaseAssignment(t, whole)

	// Small requests: GPU-B-0 only.
	var small []*v1alpha1.GPUReservation
	for i, dev := range []string{"gpu-0-partition-0", "gpu-0-partition-1"} {
		ga := createAssignment(t, ns, fmt.Sprintf("fco-small-%d", i), time.Hour, onPool(testPoolB, "40Gi"))
		t.Cleanup(func() { releaseAssignment(t, ga) })
		preferred, anyCard := claimSelectors(t, ga)
		if preferred != testCardB || anyCard != excluding {
			t.Errorf("%s: claim prefers %q with any %s; want %s with any %s", ga.Name, preferred, anyCard, testCardB, excluding)
		}
		if i == 1 {
			// The reservation goes away while the claim waits for the
			// scheduler, and the controller looks at the claim again (a
			// new allocation pod): the claim, which still rules GPU-B-1
			// out, is kept, neither failed nor recreated.
			claimBefore, err := getClaim(testCtx(t), ga)
			if err != nil {
				t.Fatal(err)
			}
			setFullCardOnly(t, testPoolB, "")
			pod := waitForPod(t, ga)
			if err := k8sClient.Delete(testCtx(t), pod); err != nil {
				t.Fatalf("delete allocation pod: %v", err)
			}
			eventually(t, waitTimeout, "a new allocation pod", func(ctx context.Context) (bool, string) {
				var cur corev1.Pod
				err := k8sClient.Get(ctx, podKey(ga), &cur)
				return err == nil && cur.UID != pod.UID, fmt.Sprint(err)
			})
			claimAfter, err := getClaim(testCtx(t), ga)
			if err != nil || claimAfter.UID != claimBefore.UID {
				t.Errorf("claim after the reservation changed: %v, want the same claim %s", err, claimBefore.UID)
			}
			if g, err := getAssignment(testCtx(t), ga); err != nil || hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNameConflict) {
				t.Errorf("after the reservation changed: %v, want no NameConflict", err)
			}
			setFullCardOnly(t, testPoolB, testCardB1)
		}
		reserveThrough(t, ga, dev, SubRequestPreferred)
		small = append(small, ga)
	}

	// GPU-B-0 is full, GPU-B-1 empty but reserved.
	third := createAssignment(t, ns, "fco-small-2", time.Hour, onPool(testPoolB, "40Gi"))
	waitNoCapacity(t, third, "Pool "+testPoolB+" is full, contact the administrator. No free 40Gi device in pool "+testPoolB+
		" (2 of 4 in use, 1 card reserved for whole-card use); the assignment waits for a release")
	t.Cleanup(func() { releaseAssignment(t, third) })

	// Unreserved: the waiting request takes GPU-B-1. The ConfigMap is not
	// watched and nothing else changes, so this is the periodic NoCapacity
	// requeue at work.
	setFullCardOnly(t, testPoolB, "")
	eventually(t, noCapacityRequeue+waitTimeout, "a claim for "+third.Name+" after the reservation is removed", func(ctx context.Context) (bool, string) {
		_, err := getClaim(ctx, third)
		return err == nil, fmt.Sprint(err)
	})
	preferred, anyCard = claimSelectors(t, third)
	if preferred != testCardB1 || anyCard != size {
		t.Errorf("after the reservation is removed: claim prefers %q with any %s; want %s with any %s", preferred, anyCard, testCardB1, size)
	}
	if got := reserveThrough(t, third, "gpu-1-partition-0", SubRequestPreferred); got.Status.Card != testCardB1 {
		t.Errorf("after the reservation is removed: card %q, want %q", got.Status.Card, testCardB1)
	}
	eventually(t, waitTimeout, "gauge of reserved cards 0", func(context.Context) (bool, string) {
		n := fullCardOnlyGauge(t, testPoolB)
		return n == 0, fmt.Sprint(n)
	})
	// The claims made while GPU-B-1 was reserved are still the assignments'.
	for _, ga := range small {
		g, err := getAssignment(testCtx(t), ga)
		if err != nil {
			t.Fatal(err)
		}
		if g.Status.Phase != v1alpha1.PhaseReserved {
			t.Errorf("%s after the reservation is removed: %s, want Reserved", ga.Name, describe(g))
		}
	}
}

// TestFullCardOnlyRecreatesUnsafeClaim: a 40Gi claim made with no card
// reserved prefers GPU-B-0, the fuller card. Before the scheduler allocates
// it, GPU-B-0 is reserved for whole-card use; when the controller looks at
// the claim again (a new allocation pod) it deletes it and makes it again
// under the same name: a new UID, preferring GPU-B-1, its "any" alternative
// ruling GPU-B-0 out. The reserved claim already on GPU-B-0 is untouched.
func TestFullCardOnlyRecreatesUnsafeClaim(t *testing.T) {
	requirePoolBFree(t)
	t.Cleanup(func() { setFullCardOnly(t, testPoolB, "") })
	ns := newNamespace(t, true)

	held := createAssignment(t, ns, "fco-held", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, held) })
	waitPackedClaim(t, held, testCardB)
	reserveThrough(t, held, "gpu-0-partition-0", SubRequestPreferred)
	heldClaim, err := getClaim(testCtx(t), held)
	if err != nil {
		t.Fatal(err)
	}

	ga := createAssignment(t, ns, "fco-unsafe", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	before := waitPackedClaim(t, ga, testCardB)

	setFullCardOnly(t, testPoolB, testCardB)
	pod := waitForPod(t, ga)
	if err := k8sClient.Delete(testCtx(t), pod); err != nil {
		t.Fatalf("delete allocation pod: %v", err)
	}
	eventually(t, waitTimeout, "the claim made again", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		return c.UID != before.UID, "same UID " + string(c.UID)
	})
	preferred, anyCard := claimSelectors(t, ga)
	excluding := `device.capacity["` + testDriverB + `"].memory == quantity("40Gi")` +
		` && !("uuid" in device.attributes["gpu-b.example.com"] && device.attributes["gpu-b.example.com"].uuid in ["GPU-B-0"])`
	if preferred != testCardB1 || anyCard != excluding {
		t.Errorf("claim made again prefers %q with any %s; want %s with any %s", preferred, anyCard, testCardB1, excluding)
	}
	waitForEvent(t, ga, corev1.EventTypeNormal, eventClaimRecreated)
	if got := reserveThrough(t, ga, "gpu-1-partition-0", SubRequestPreferred); got.Status.Card != testCardB1 {
		t.Errorf("card %q, want %q", got.Status.Card, testCardB1)
	}

	// The claim reserved before the marking is the same and still reserved.
	after, err := getClaim(testCtx(t), held)
	if err != nil || after.UID != heldClaim.UID {
		t.Errorf("reserved claim after the marking: %v, want the same claim %s", err, heldClaim.UID)
	}
	if g, err := getAssignment(testCtx(t), held); err != nil || g.Status.Phase != v1alpha1.PhaseReserved || g.Status.Card != testCardB {
		t.Errorf("reserved assignment after the marking: %v, want Reserved on %s", err, testCardB)
	}
}
