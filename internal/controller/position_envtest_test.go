package controller

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// Position preference on pool b, whose cards GPU-B-0 and GPU-B-1 each hold
// two 40Gi partitions (partition 0 and 1) and a full 80Gi device without a
// partition attribute (see createDeviceClasses). The suite's controller has
// --position-attribute=partition and the preference off; these tests turn
// it on.

// usePositionPreference turns the position preference on for the test.
func usePositionPreference(t *testing.T) {
	t.Helper()
	testReconciler.setPositionPreference(true)
	t.Cleanup(func() { testReconciler.setPositionPreference(false) })
}

// waitPositionClaim waits for the assignment's claim and checks that it has
// the alternatives position (the card and the partition), preferred (the
// card) and any, and the annotations of both.
func waitPositionClaim(t *testing.T, ga *v1alpha1.GPUAssignment, card string, partition string) *resourcev1.ResourceClaim {
	t.Helper()
	waitForAssignment(t, ga, "phase Pending with a claim", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhasePending && hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation)
	})
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatalf("get claim: %v", err)
	}
	size := CELSelector(testDriverB, resource.MustParse("40Gi"))
	pref := &cardPreference{Attribute: testCardAttribute, Value: card,
		Position: &positionPreference{Attribute: testPositionAttribute, Value: partition, Int: true}}
	cardCEL := `"uuid" in device.attributes["gpu-b.example.com"] && device.attributes["gpu-b.example.com"].uuid == "` + card + `"`
	wantPos := size + " && " + cardCEL + ` && "partition" in device.attributes["gpu-b.example.com"] && device.attributes["gpu-b.example.com"].partition == ` + partition
	if got := positionSelector(testDriverB, pref, size); got != wantPos {
		t.Fatalf("positionSelector = %s, want %s", got, wantPos)
	}
	reqs := claim.Spec.Devices.Requests
	if len(reqs) != 1 || len(reqs[0].FirstAvailable) != 3 {
		t.Fatalf("claim requests = %+v, want one request with three alternatives", reqs)
	}
	for i, want := range []struct{ name, cel string }{
		{SubRequestPosition, wantPos},
		{SubRequestPreferred, cardCEL + " && " + size},
		{SubRequestAny, size},
	} {
		s := reqs[0].FirstAvailable[i]
		if s.Name != want.name || s.DeviceClassName != testPoolB || len(s.Selectors) != 1 || s.Selectors[0].CEL.Expression != want.cel {
			t.Errorf("alternative %d = %+v, want %s with %s", i, s, want.name, want.cel)
		}
	}
	if claim.Annotations[AnnotationPreferredCard] != card || claim.Annotations[AnnotationPreferredPosition] != partition {
		t.Errorf("annotations = %v, want card %s and position %s", claim.Annotations, card, partition)
	}
	return claim
}

// TestPositionPreference: with the preference on, a 40Gi request on the
// empty pool prefers partition 0 of GPU-B-0 and, allocated there through
// "position", counts a position placement and records no fallback; the
// next prefers partition 1 of the same card. With GPU-B-0 full, the third
// prefers partition 0 of GPU-B-1; allocated on partition 1 through
// "preferred", it records PositionFallback (and no PlacementFallback). With
// the preference off, a claim has the two alternatives of before. On again,
// a claim allocated through "any" records PlacementFallback only.
func TestPositionPreference(t *testing.T) {
	requirePoolBFree(t)
	usePositionPreference(t)
	ns := newNamespace(t, true)
	positionBefore := placementCount(t, testPoolB, placementPosition)
	preferredBefore := placementCount(t, testPoolB, placementPreferred)

	first := createAssignment(t, ns, "pos-0", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, first) })
	waitPositionClaim(t, first, testCardB, "0")
	if got := reserveThrough(t, first, "gpu-0-partition-0", SubRequestPosition); got.Status.Device != "gpu-0-partition-0" || got.Status.Card != testCardB {
		t.Errorf("first: device %s on %s, want gpu-0-partition-0 on %s", got.Status.Device, got.Status.Card, testCardB)
	}
	if after := placementCount(t, testPoolB, placementPosition); after <= positionBefore {
		t.Errorf("%s{result=position} = %v, want more than %v", metricPlacements, after, positionBefore)
	}

	second := createAssignment(t, ns, "pos-1", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, second) })
	waitPositionClaim(t, second, testCardB, "1")
	reserveThrough(t, second, "gpu-0-partition-1", SubRequestPosition)
	for _, ga := range []*v1alpha1.GPUAssignment{first, second} {
		for _, reason := range []string{eventPositionFallback, eventPlacementFallback} {
			if n, err := eventCount(testCtx(t), ga, corev1.EventTypeNormal, reason); err != nil || n != 0 {
				t.Errorf("%s: %s events = %d (%v), want none", ga.Name, reason, n, err)
			}
		}
	}

	// The scheduler does not honour the position: allocated through
	// "preferred" on the other partition.
	third := createAssignment(t, ns, "pos-2", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, third) })
	waitPositionClaim(t, third, testCardB1, "0")
	reserveThrough(t, third, "gpu-1-partition-1", SubRequestPreferred)
	waitForEvent(t, third, corev1.EventTypeNormal, eventPositionFallback)
	var events corev1.EventList
	if err := k8sClient.List(testCtx(t), &events, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	wantMsg := "the scheduler did not place the device at the preferred position 0 on card " + testCardB1 + "; it used gpu-1-partition-1"
	for _, e := range events.Items {
		if e.InvolvedObject.UID == third.UID && e.Reason == eventPositionFallback && e.Message != wantMsg {
			t.Errorf("%s message %q, want %q", eventPositionFallback, e.Message, wantMsg)
		}
	}
	if n, err := eventCount(testCtx(t), third, corev1.EventTypeNormal, eventPlacementFallback); err != nil || n != 0 {
		t.Errorf("%s events = %d (%v), want none: the card was honoured", eventPlacementFallback, n, err)
	}
	if after := placementCount(t, testPoolB, placementPreferred); after <= preferredBefore {
		t.Errorf("%s{result=preferred} = %v, want more than %v", metricPlacements, after, preferredBefore)
	}

	// Off: the two alternatives of before, on the card with room left.
	testReconciler.setPositionPreference(false)
	off := createAssignment(t, ns, "pos-off", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, off) })
	claim := waitPackedClaim(t, off, testCardB1)
	if _, ok := claim.Annotations[AnnotationPreferredPosition]; ok {
		t.Errorf("claim made with the preference off has annotation %s", AnnotationPreferredPosition)
	}
	releaseAssignment(t, off)

	// On again, the last free partition: allocated through "any" (as the
	// scheduler would if the card filled up first), a PlacementFallback
	// and no PositionFallback.
	testReconciler.setPositionPreference(true)
	last := createAssignment(t, ns, "pos-any", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, last) })
	waitPositionClaim(t, last, testCardB1, "0")
	reserveThrough(t, last, "gpu-1-partition-0", SubRequestAny)
	waitForEvent(t, last, corev1.EventTypeNormal, eventPlacementFallback)
	if n, err := eventCount(testCtx(t), last, corev1.EventTypeNormal, eventPositionFallback); err != nil || n != 0 {
		t.Errorf("%s events = %d (%v), want none after a fallback to any", eventPositionFallback, n, err)
	}
}
