package controller

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// extraNodeCards publishes two cards of pool b, card0 and card1, on a node
// of their own, created managed, until the test ends, and waits until the
// GPUPool counts them; it returns the node and the card count before.
func extraNodeCards(t *testing.T, prefix, card0, card1 string) (node string, before int32) {
	t.Helper()
	node = createNode(t, prefix+"-"+randomSuffix(t), nil).Name
	// Published, then settled: a publication in flight cannot move the count
	// afterwards (N9).
	waitGPUPool(t, testPoolB, "pool b's GPUPool", func(*v1alpha1.GPUPool) bool { return true })
	before = settledGPUPool(t, testPoolB).Status.Cards
	for _, s := range twoCardSlices(testDriverB, testModelB, card0, card1) {
		s.Name += "-" + node
		s.Spec.Pool.Name, s.Spec.NodeName = node, ptr.To(node)
		if err := adminClient.Create(testCtx(t), s); err != nil {
			t.Fatalf("create slice %s: %v", s.Name, err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := client.IgnoreNotFound(adminClient.Delete(ctx, s)); err != nil {
				t.Errorf("delete slice %s: %v", s.Name, err)
			}
		})
	}
	waitGPUPool(t, testPoolB, "the managed node's two cards published", func(gp *v1alpha1.GPUPool) bool {
		return gp.Status.Cards == before+2
	})
	return node, before
}

// anySelector is the CEL selector of the claim's exact request or of its
// "any" alternative.
func anySelector(claim *resourcev1.ResourceClaim) string {
	req := claim.Spec.Devices.Requests[0]
	switch {
	case req.Exactly != nil:
		return req.Exactly.Selectors[0].CEL.Expression
	case len(req.FirstAvailable) > 0:
		return req.FirstAvailable[len(req.FirstAvailable)-1].Selectors[0].CEL.Expression
	}
	return ""
}

// TestUnmanagedNodeLeavesThePool (F13): pool b gets two more cards on a
// node of their own. Managed, the node adds them to the published figures.
// Labelled opengpuaas.io/managed=false, it leaves the pool: the published
// card count drops back, and a new request's claim prefers no card of it
// and rules both out of its "any" alternative, so that the scheduler cannot
// place it there.
func TestUnmanagedNodeLeavesThePool(t *testing.T) {
	const cardX0, cardX1 = "GPU-B-X0", "GPU-B-X1"
	node, before := extraNodeCards(t, "pool-b-extra", cardX0, cardX1)

	setManaged(t, node, v1alpha1.LabelManagedFalse)
	testReconciler.sizesPublisher.Notify()
	waitGPUPool(t, testPoolB, "the node outside left out of the published cards", func(gp *v1alpha1.GPUPool) bool {
		return gp.Status.Cards == before
	})

	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "outside", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	waitForPod(t, ga)
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}
	if pref := claim.Annotations[AnnotationPreferredCard]; pref == cardX0 || pref == cardX1 {
		t.Errorf("the claim prefers card %s, on the node outside OpenGPUaaS", pref)
	}
	sel := anySelector(claim)
	for _, card := range []string{cardX0, cardX1} {
		if !strings.Contains(sel, `"`+card+`"`) {
			t.Errorf("the claim's selector does not rule out %s of the node outside: %s", card, sel)
		}
	}
}

// TestUnmanagedNodeRemakesPendingClaim (decision 88, review M2): pool b gets
// two cards on a node of their own, and a reservation is allocated there
// while it is managed. A second request's claim, made then and not yet
// allocated, rules neither card out. Once the node is labelled
// opengpuaas.io/managed=false, the next look at the pending claim makes it
// again (a new UID) with both cards ruled out; the claim already allocated
// on the node is kept: its reservation runs to its end.
func TestUnmanagedNodeRemakesPendingClaim(t *testing.T) {
	const cardY0, cardY1 = "GPU-B-Y0", "GPU-B-Y1"
	requirePoolBFree(t)
	node, _ := extraNodeCards(t, "pool-b-remake", cardY0, cardY1)
	ns := newNamespace(t, true)

	held := createAssignment(t, ns, "held", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, held) })
	waitForPod(t, held)
	updateClaimStatus(t, held, func(c *resourcev1.ResourceClaim) {
		c.Status.Allocation = onNode(c, testDriverB, node, "gpu-0-partition-0")
	})
	heldClaim, err := getClaim(testCtx(t), held)
	if err != nil {
		t.Fatal(err)
	}

	pending := createAssignment(t, ns, "pending", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, pending) })
	waitForPod(t, pending)
	first, err := getClaim(testCtx(t), pending)
	if err != nil {
		t.Fatal(err)
	}
	if sel := anySelector(first); strings.Contains(sel, `"`+cardY0+`"`) || strings.Contains(sel, `"`+cardY1+`"`) {
		t.Fatalf("the claim made while the node is managed already rules its cards out: %s", sel)
	}

	setManaged(t, node, v1alpha1.LabelManagedFalse)
	poke(t, pending)
	poke(t, held)
	var remade *resourcev1.ResourceClaim
	eventually(t, waitTimeout, "the pending claim made again", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, pending)
		if err != nil {
			return false, err.Error()
		}
		remade = c
		return c.UID != first.UID, "same UID " + string(c.UID)
	})
	sel := anySelector(remade)
	for _, card := range []string{cardY0, cardY1} {
		if !strings.Contains(sel, `"`+card+`"`) {
			t.Errorf("the claim made again does not rule out %s of the node outside: %s", card, sel)
		}
	}
	if pref := remade.Annotations[AnnotationPreferredCard]; pref == cardY0 || pref == cardY1 {
		t.Errorf("the claim made again prefers card %s, on the node outside OpenGPUaaS", pref)
	}
	waitForEvent(t, pending, corev1.EventTypeNormal, eventClaimRecreated)

	// The claim allocated on the node before it left is the same, allocated.
	after, err := getClaim(testCtx(t), held)
	if err != nil || after.UID != heldClaim.UID || after.Status.Allocation == nil {
		t.Errorf("the allocated claim: %v, UID %s (was %s), allocated %v; want it kept", err, after.UID, heldClaim.UID, after.Status.Allocation != nil)
	}
}

// nodeMetaList answers a list of node metadata with items, or fails it with
// err.
type nodeMetaList struct {
	client.Reader
	items []metav1.PartialObjectMetadata
	err   error
}

func (l *nodeMetaList) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	m, ok := list.(*metav1.PartialObjectMetadataList)
	if !ok {
		return errors.New("not a metadata list")
	}
	if l.err != nil {
		return l.err
	}
	m.Items = l.items
	return nil
}

func outsideNode(name, value string) metav1.PartialObjectMetadata {
	return metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1alpha1.LabelManaged: value}}}
}

// nodeListFailures is the value of the counter of failed lists of the nodes
// outside OpenGPUaaS.
func nodeListFailures(t *testing.T) float64 {
	t.Helper()
	f := gather(t)[metricUnmanagedNodesReadFailures]
	if f == nil || len(f.GetMetric()) != 1 {
		t.Fatalf("%s is not served", metricUnmanagedNodesReadFailures)
	}
	return f.GetMetric()[0].GetCounter().GetValue()
}

// TestUnmanagedNodesUnreadable (E13): a failed list of the nodes is not "no
// node outside". It is returned, so that no claim is made on a guess, and
// counted on /metrics. A list the ClusterRole refuses is counted too but
// returns none: that is a setting to fix, logged once, and the admission
// policy still refuses an allocation on a node outside OpenGPUaaS.
func TestUnmanagedNodesUnreadable(t *testing.T) {
	ctx := context.Background()
	before := nodeListFailures(t)
	nodes, err := unmanagedNodes(ctx, &nodeMetaList{err: errors.New("connection refused")})
	if err == nil || nodes != nil {
		t.Errorf("on a failed list: %v, %v; want no nodes and the error", nodes, err)
	}
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("no list"))
	if nodes, err = unmanagedNodes(ctx, &nodeMetaList{err: forbidden}); err != nil || nodes != nil {
		t.Errorf("on a refused list: %v, %v; want no nodes and no error", nodes, err)
	}
	if got := nodeListFailures(t); got != before+2 {
		t.Errorf("%s = %g, want %g", metricUnmanagedNodesReadFailures, got, before+2)
	}
	if nodes, err = unmanagedNodes(ctx, nil); err != nil || nodes != nil {
		t.Errorf("without a reader: %v, %v; want nothing", nodes, err)
	}
	nodes, err = unmanagedNodes(ctx, &nodeMetaList{items: []metav1.PartialObjectMetadata{outsideNode("gpu-1", "false")}})
	if err != nil || len(nodes) != 1 || !nodes["gpu-1"] {
		t.Errorf("unmanagedNodes = %v, %v; want gpu-1", nodes, err)
	}
}

// TestUnmanagedNodesWarnsOfOtherValues: a value of the label other than true
// or false leaves the node managed (code and policy take out only false),
// and is said once per node and value, so that a typo such as "False" is
// seen.
func TestUnmanagedNodesWarnsOfOtherValues(t *testing.T) {
	logs := &strings.Builder{}
	ctx := logf.IntoContext(context.Background(), logr.FromSlogHandler(slog.NewTextHandler(logs, nil)))
	node := "gpu-" + randomSuffix(t)
	l := &nodeMetaList{items: []metav1.PartialObjectMetadata{outsideNode(node, "False"), outsideNode("gpu-ok", "true")}}
	for range 2 {
		nodes, err := unmanagedNodes(ctx, l)
		if err != nil || len(nodes) != 0 {
			t.Fatalf("unmanagedNodes = %v, %v; want no node outside", nodes, err)
		}
	}
	if n := strings.Count(logs.String(), node); n != 1 || !strings.Contains(logs.String(), `value=False`) {
		t.Errorf("%d log lines name %s, want one with its value: %q", n, node, logs.String())
	}
	if strings.Contains(logs.String(), "gpu-ok") {
		t.Errorf("a node labelled true is warned of: %q", logs.String())
	}
}

// TestPublisherKeepsTheLastNodesOutside (E13): when the nodes cannot be
// listed, the published figures keep the nodes outside OpenGPUaaS last read
// instead of putting them back in their pools.
func TestPublisherKeepsTheLastNodesOutside(t *testing.T) {
	l := &nodeMetaList{items: []metav1.PartialObjectMetadata{outsideNode("gpu-2", "false")}}
	p := &SizesPublisher{nodeReader: l}
	ctx := context.Background()
	if got := p.nodesOutside(ctx); len(got) != 1 || !got["gpu-2"] {
		t.Fatalf("nodesOutside = %v, want gpu-2", got)
	}
	l.err = errors.New("connection refused")
	if got := p.nodesOutside(ctx); len(got) != 1 || !got["gpu-2"] {
		t.Errorf("nodesOutside on a failed list = %v, want gpu-2 kept", got)
	}
	l.err, l.items = nil, nil
	if got := p.nodesOutside(ctx); len(got) != 0 {
		t.Errorf("nodesOutside = %v, want none once the label is gone", got)
	}
}

// TestMarkingTooLargeNamesNodesOutside (review L1, E23): the cards of nodes
// outside OpenGPUaaS that a claim rules out are counted apart, whatever
// their health, and the message names them instead of blaming the
// whole-card marking.
func TestMarkingTooLargeNamesNodesOutside(t *testing.T) {
	size := []inventory.Size{{Memory: resource.MustParse("20Gi"), Total: 1}}
	pool := &inventory.Pool{
		Cards: []inventory.Card{{Attribute: "A", FullCardOnly: true, FullSize: resource.MustParse("80Gi"), Sizes: size}},
		Unmanaged: []inventory.Card{
			{Attribute: "X", Unmanaged: true, Sizes: size},
			{Attribute: "Y", Unmanaged: true, Health: inventory.HealthOffBus, Sizes: size},
			{Unmanaged: true, Sizes: size}, // no card attribute: unnamedOutside's
		},
	}
	q := resource.MustParse("20Gi")
	reserved, unhealthy := excludedCounts(pool, q)
	if away, outside := maintenanceExcluded(pool, q), outsideExcluded(pool, q); reserved != 1 || unhealthy != 0 || away != 0 || outside != 2 {
		t.Errorf("counts reserved %d, unhealthy %d, maintenance %d, outside %d; want 1, 0, 0, 2", reserved, unhealthy, away, outside)
	}
	r := &GPUReservationReconciler{recorder: record.NewFakeRecorder(4)}
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}
	r.markingTooLarge(ga, "p", 0, 0, 0, 2)
	want := "pool p has too many cards to rule out in one claim selector: 0 reserved for whole-card use, 0 unhealthy, 0 in maintenance " +
		"and 2 on nodes outside OpenGPUaaS; shorten the whole-card list, have the unhealthy cards repaired, clear maintenance entries " +
		"or return nodes to OpenGPUaaS"
	if c := reservedCondition(ga); c == nil || c.Message != want {
		t.Errorf("condition %+v, want %q", c, want)
	}
}

// TestNoDeviceSaysEveryNodeIsOutside (review L1, E23): a pool whose every
// node left OpenGPUaaS says so, not that the driver publishes no device.
func TestNoDeviceSaysEveryNodeIsOutside(t *testing.T) {
	r := &GPUReservationReconciler{recorder: record.NewFakeRecorder(4)}
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}, Spec: v1alpha1.GPUReservationSpec{Pool: "p"}}
	r.noDevicePublished(ga, &inventory.Pool{Unmanaged: []inventory.Card{{Unmanaged: true}, {Unmanaged: true}}})
	want := "pool p: every node of the pool is outside OpenGPUaaS (2 cards on nodes labelled opengpuaas.io/managed=false); " +
		"the reservation waits until one of them is managed again, and its time runs while it waits"
	if c := reservedCondition(ga); c == nil || c.Reason != v1alpha1.ReasonNoDevicePublished || c.Message != want {
		t.Errorf("condition %+v, want NoDevicePublished %q", c, want)
	}
	r.noDevicePublished(ga, &inventory.Pool{})
	if c := reservedCondition(ga); c == nil || c.Message != noDevicePublishedMessage("p") {
		t.Errorf("condition %+v, want the driver's message when no node is outside", c)
	}
}

// TestUnnamedCardOutsideHoldsThePool (security review L1): a card of a node
// outside OpenGPUaaS whose devices lack the card attribute cannot be ruled
// out of a claim, which would leave only the admission policy (fail open)
// between the claim and that node: new placements on the pool wait, saying
// why, until the card can be named or its node is back.
func TestUnnamedCardOutsideHoldsThePool(t *testing.T) {
	size := []inventory.Size{{Memory: resource.MustParse("20Gi"), Total: 1}}
	pool := &inventory.Pool{Unmanaged: []inventory.Card{
		{Attribute: "X", Unmanaged: true, Sizes: size}, {Unmanaged: true, Sizes: size}, {Unmanaged: true, Sizes: size},
	}}
	if n := unnamedOutside(pool, resource.MustParse("20Gi")); n != 2 {
		t.Errorf("unnamedOutside 20Gi = %d, want 2", n)
	}
	if n := unnamedOutside(pool, resource.MustParse("40Gi")); n != 0 {
		t.Errorf("unnamedOutside 40Gi = %d, want 0 (no card offers it)", n)
	}
	rec := record.NewFakeRecorder(4)
	r := &GPUReservationReconciler{recorder: rec, cfg: Config{CardAttribute: "uuid"}}
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}, Spec: v1alpha1.GPUReservationSpec{Pool: "p"}}
	r.unnamedCardOutside(ga, "p", 2)
	r.unnamedCardOutside(ga, "p", 2)
	want := `pool p: 2 cards on nodes outside OpenGPUaaS cannot be ruled out of a new claim, since their devices do not all carry the card attribute "uuid"; ` +
		"no new reservation is placed on this pool until those nodes are back in OpenGPUaaS or their driver publishes the attribute. " +
		"Reservations already running are not affected."
	if c := reservedCondition(ga); c == nil || ga.Status.Phase != v1alpha1.PhasePending || c.Reason != v1alpha1.ReasonUnmanagedCardUnnamed || c.Message != want {
		t.Errorf("phase %s, condition %+v; want Pending, UnmanagedCardUnnamed %q", ga.Status.Phase, c, want)
	}
	if len(rec.Events) != 1 {
		t.Errorf("%d events for the same hold twice, want one", len(rec.Events))
	}
}

// TestUnmanagedNodeStatus (F13 part 2): pool b gets two cards on a node of
// their own. Labelled opengpuaas.io/managed=false once the pool has
// settled, the node watch alone publishes it, Unmanaged since no
// reservation holds a device there. Back to managed while a pod on it
// requests nvidia.com/gpu, it is Returning with that pod; once the pod is
// gone it leaves the list at the next publication.
func TestUnmanagedNodeStatus(t *testing.T) {
	node, before := extraNodeCards(t, "pool-b-phase", "GPU-B-Z0", "GPU-B-Z1")
	entry := func(gp *v1alpha1.GPUPool) *v1alpha1.UnmanagedNodeStatus {
		for i := range gp.Status.UnmanagedNodes {
			if gp.Status.UnmanagedNodes[i].Node == node {
				return &gp.Status.UnmanagedNodes[i]
			}
		}
		return nil
	}
	if e := entry(settledGPUPool(t, testPoolB)); e != nil {
		t.Fatalf("a managed node is published as %+v", *e)
	}

	// No Notify: only the node watch can trigger this publication.
	setManaged(t, node, v1alpha1.LabelManagedFalse)
	waitGPUPool(t, testPoolB, "the node outside published as Unmanaged", func(gp *v1alpha1.GPUPool) bool {
		e := entry(gp)
		return e != nil && e.Phase == v1alpha1.NodePhaseUnmanaged && e.Reservations == 0 && gp.Status.Cards == before
	})

	ns := newNamespaceWithoutPools(t, false)
	gpu := corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
	pod := createPod(t, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "whole-gpu", Namespace: ns},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "c", Image: testImage,
			Resources: corev1.ResourceRequirements{Limits: gpu}}}}})
	deletePod := func() error {
		// On a node with no kubelet, only a deletion without grace ends it.
		return client.IgnoreNotFound(adminClient.Delete(context.WithoutCancel(testCtx(t)), pod, client.GracePeriodSeconds(0)))
	}
	t.Cleanup(func() {
		if err := deletePod(); err != nil {
			t.Errorf("delete pod %s: %v", pod.Name, err)
		}
	})
	setManaged(t, node, "")
	waitGPUPool(t, testPoolB, "the node back to managed published as Returning with its pod", func(gp *v1alpha1.GPUPool) bool {
		e := entry(gp)
		return e != nil && e.Phase == v1alpha1.NodePhaseReturning && e.GPUPods == 1 &&
			slices.Equal(e.Pods, []string{ns + "/whole-gpu"})
	})

	if err := deletePod(); err != nil {
		t.Fatalf("delete pod %s: %v", pod.Name, err)
	}
	// Pods are not watched: the resync, here a Notify, publishes it.
	testReconciler.sizesPublisher.Notify()
	waitGPUPool(t, testPoolB, "the node with no GPU pod left out of the list", func(gp *v1alpha1.GPUPool) bool {
		return entry(gp) == nil
	})
}
