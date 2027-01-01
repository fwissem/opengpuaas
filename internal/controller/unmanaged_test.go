package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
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
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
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
	// The allocated claim holds the node: Draining, counted once with its
	// reservation; the pending claim is not allocated (decision 89).
	waitGPUPool(t, testPoolB, "the node outside published as Draining", func(gp *v1alpha1.GPUPool) bool {
		e := unmanagedEntry(gp, node)
		return e != nil && e.Phase == v1alpha1.NodePhaseDraining && e.Reservations == 1
	})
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
		"the reservation waits until one of them is managed again"
	if c := reservedCondition(ga); c == nil || c.Reason != v1alpha1.ReasonNoDevicePublished || c.Message != want {
		t.Errorf("condition %+v, want NoDevicePublished %q", c, want)
	}
	r.noDevicePublished(ga, &inventory.Pool{})
	if c := reservedCondition(ga); c == nil || c.Message != noDevicePublishedMessage("p") {
		t.Errorf("condition %+v, want the driver's message when no node is outside", c)
	}
}

// TestNoDeviceMessagesStateNoTimeRule: whether waiting uses up a
// reservation's time depends on reservationDurationFrom and on a GPU it held
// before, and an event stays as it was written. The four messages of a pool
// or a size with no device online leave it out.
func TestNoDeviceMessagesStateNoTimeRule(t *testing.T) {
	noDevice := func(pool *inventory.Pool) string {
		r := &GPUReservationReconciler{recorder: record.NewFakeRecorder(1)}
		ga := &v1alpha1.GPUReservation{Spec: v1alpha1.GPUReservationSpec{Pool: "p"}}
		r.noDevicePublished(ga, pool)
		return reservedMessage(ga)
	}
	card := []inventory.Card{{}}
	for name, tc := range map[string]struct{ got, want string }{
		"nothing published": {
			noDevice(&inventory.Pool{}),
			"pool p: its DeviceClass matches no published device right now (a GPU node down or restarting, " +
				"or a class selector that matches nothing); the reservation waits until a matching device is published",
		},
		"every node outside": {
			noDevice(&inventory.Pool{Unmanaged: card}),
			"pool p: every node of the pool is outside OpenGPUaaS (1 card on nodes labelled opengpuaas.io/managed=false); " +
				"the reservation waits until one of them is managed again",
		},
		"no chosen node offers a GPU": {
			noDevice(&inventory.Pool{Unlisted: card}),
			"pool p: none of the nodes chosen for the pool offers a GPU right now (a node down, restarting or outside OpenGPUaaS); " +
				"the reservation waits until one does",
		},
		"none of the size": {
			noDeviceNowMessage("p", resource.MustParse("40Gi"), []string{"80Gi"}),
			"Pool p has no device of this size online at the moment. No 40Gi device is published " +
				"(a GPU node down or restarting, or its cards re-cut); the reservation keeps its place and waits until " +
				"the driver publishes one again. Sizes published now: 80Gi; " +
				"if the cards were re-cut for good, delete it and request one of those",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Errorf("message %q, want %q", tc.got, tc.want)
			}
		})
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
// requests nvidia.com/gpu, it is Returning with that pod counted (not
// named: security review S1); once the pod is gone it leaves the list at the
// next publication. A publication with nothing new writes nothing (E18).
func TestUnmanagedNodeStatus(t *testing.T) {
	node, before := extraNodeCards(t, "pool-b-phase", "GPU-B-Z0", "GPU-B-Z1")
	entry := func(gp *v1alpha1.GPUPool) *v1alpha1.UnmanagedNodeStatus { return unmanagedEntry(gp, node) }
	if e := entry(settledGPUPool(t, testPoolB)); e != nil {
		t.Fatalf("a managed node is published as %+v", *e)
	}

	// No Notify: only the node watch can trigger this publication.
	setManaged(t, node, v1alpha1.LabelManagedFalse)
	waitGPUPool(t, testPoolB, "the node outside published as Unmanaged", func(gp *v1alpha1.GPUPool) bool {
		e := entry(gp)
		return e != nil && e.Phase == v1alpha1.NodePhaseUnmanaged && e.Reservations == 0 && gp.Status.Cards == before
	})
	// A publication with nothing new writes nothing (E18).
	settled := settledGPUPool(t, testPoolB)
	testReconciler.sizesPublisher.Notify()
	if again := settledGPUPool(t, testPoolB); again.ResourceVersion != settled.ResourceVersion {
		t.Errorf("a publication with nothing new wrote: resourceVersion %s to %s", settled.ResourceVersion, again.ResourceVersion)
	}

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
		return e != nil && e.Phase == v1alpha1.NodePhaseReturning && e.GPUPods == 1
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

// unmanagedEntry is the status.unmanagedNodes entry of node, nil when none.
func unmanagedEntry(gp *v1alpha1.GPUPool, node string) *v1alpha1.UnmanagedNodeStatus {
	for i := range gp.Status.UnmanagedNodes {
		if gp.Status.UnmanagedNodes[i].Node == node {
			return &gp.Status.UnmanagedNodes[i]
		}
	}
	return nil
}

// TestUnmanagedNodeLost (review C3, E14): a node outside OpenGPUaaS that is
// deleted leaves status.unmanagedNodes, though a pod bound to it that
// requests nvidia.com/gpu is left behind until the pod GC runs (never in
// envtest): it is not Returning.
func TestUnmanagedNodeLost(t *testing.T) {
	node, _ := extraNodeCards(t, "pool-b-lost", "GPU-B-L0", "GPU-B-L1")
	setManaged(t, node, v1alpha1.LabelManagedFalse)
	waitGPUPool(t, testPoolB, "the node outside published as Unmanaged", func(gp *v1alpha1.GPUPool) bool {
		e := unmanagedEntry(gp, node)
		return e != nil && e.Phase == v1alpha1.NodePhaseUnmanaged
	})
	ns := newNamespaceWithoutPools(t, false)
	gpu := corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
	pod := createPod(t, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "left-behind", Namespace: ns},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "c", Image: testImage,
			Resources: corev1.ResourceRequirements{Limits: gpu}}}}})
	t.Cleanup(func() {
		err := adminClient.Delete(context.WithoutCancel(testCtx(t)), pod, client.GracePeriodSeconds(0))
		if client.IgnoreNotFound(err) != nil {
			t.Errorf("delete pod %s: %v", pod.Name, err)
		}
	})
	if err := adminClient.Delete(testCtx(t), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}); err != nil {
		t.Fatalf("delete node %s: %v", node, err)
	}
	// The node watch sees the deletion.
	waitGPUPool(t, testPoolB, "the deleted node out of the list", func(gp *v1alpha1.GPUPool) bool {
		return unmanagedEntry(gp, node) == nil
	})
}

// nodeAndPods answers a Get of a node with getErr and a list of pods with
// pods.
type nodeAndPods struct {
	client.Reader
	getErr error
	pods   []corev1.Pod
}

func (r *nodeAndPods) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return r.getErr
}

func (r *nodeAndPods) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	pl, ok := list.(*corev1.PodList)
	if !ok {
		return errors.New("not a pod list")
	}
	pl.Items = r.pods
	return nil
}

// TestGPUPodsOn (review C3, E14): the GPU pods of a node that exists; none
// for a node that is gone, whose pods are only left for the pod GC; an
// unreadable node is an error, not "none".
func TestGPUPodsOn(t *testing.T) {
	ctx := context.Background()
	gpu := corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
	r := &nodeAndPods{pods: []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "train"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Resources: corev1.ResourceRequirements{Limits: gpu}}}}}}}
	if pods, err := gpuPodsOn(ctx, r, "n1"); err != nil || !slices.Equal(pods, []string{"apps/train"}) {
		t.Errorf("gpuPodsOn = %v, %v; want apps/train", pods, err)
	}
	r.getErr = apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, "n1")
	if pods, err := gpuPodsOn(ctx, r, "n1"); err != nil || len(pods) != 0 {
		t.Errorf("gpuPodsOn a deleted node = %v, %v; want none", pods, err)
	}
	r.getErr = errors.New("connection refused")
	if _, err := gpuPodsOn(ctx, r, "n1"); err == nil {
		t.Error("gpuPodsOn an unreadable node: no error")
	}
}

// statusPatches records the status patches, as sent.
type statusPatches struct {
	client.Client
	sent []string
}

func (s *statusPatches) Status() client.SubResourceWriter { return statusPatchWriter{s: s} }

type statusPatchWriter struct {
	client.SubResourceWriter
	s *statusPatches
}

func (w statusPatchWriter) Patch(_ context.Context, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
	data, err := patch.Data(obj)
	if err != nil {
		return err
	}
	w.s.sent = append(w.s.sent, string(data))
	return nil
}

// TestWritePoolStatusLocksUnmanagedNodes (review C4, E18): a status equal to
// the stored one is not written; a change of status.unmanagedNodes, the only
// memory that a node was outside, is written under the optimistic lock, as
// the applied pricing is; another figure is merged plainly.
func TestWritePoolStatusLocksUnmanagedNodes(t *testing.T) {
	ctx := context.Background()
	obj := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: "p", ResourceVersion: "7"}}
	obj.Status.UnmanagedNodes = []v1alpha1.UnmanagedNodeStatus{{Node: "n1", Phase: v1alpha1.NodePhaseUnmanaged}}
	rec := &statusPatches{}
	p := &SizesPublisher{writer: rec}
	if err := p.writePoolStatus(ctx, obj, *obj.Status.DeepCopy()); err != nil || len(rec.sent) != 0 {
		t.Fatalf("an unchanged status: %v, patches %q; want none", err, rec.sent)
	}
	cards := *obj.Status.DeepCopy()
	cards.Cards = 3
	dropped := *obj.Status.DeepCopy()
	dropped.UnmanagedNodes = nil
	draining := *obj.Status.DeepCopy()
	draining.UnmanagedNodes[0].Phase, draining.UnmanagedNodes[0].Reservations = v1alpha1.NodePhaseDraining, 1
	for _, c := range []struct {
		name   string
		want   v1alpha1.GPUPoolStatus
		locked bool
	}{
		{"another figure", cards, false},
		{"an entry dropped", dropped, true},
		{"a phase changed", draining, true},
	} {
		rec.sent = nil
		if err := p.writePoolStatus(ctx, obj, c.want); err != nil || len(rec.sent) != 1 {
			t.Fatalf("%s: %v, patches %q; want one", c.name, err, rec.sent)
		}
		if locked := strings.Contains(rec.sent[0], `"resourceVersion":"7"`); locked != c.locked {
			t.Errorf("%s: patch %s, under the lock %v, want %v", c.name, rec.sent[0], locked, c.locked)
		}
	}
}

// TestCacheOptionsNodesOutsideOnly (review C6, security S2): the node watch
// caches the metadata of the nodes labelled opengpuaas.io/managed=false
// only, never whole Nodes nor the other nodes.
func TestCacheOptionsNodesOutsideOnly(t *testing.T) {
	found := false
	for obj, by := range CacheOptions(types.NamespacedName{}, nil).ByObject {
		if _, typed := obj.(*corev1.Node); typed {
			t.Error("whole Nodes are cached")
		}
		if obj.GetObjectKind().GroupVersionKind() != corev1.SchemeGroupVersion.WithKind("Node") {
			continue
		}
		found = true
		if _, meta := obj.(*metav1.PartialObjectMetadata); !meta {
			t.Errorf("nodes cached as %T, want their metadata only", obj)
		}
		outside := labels.Set{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse}
		if by.Label == nil || !by.Label.Matches(outside) || by.Label.Matches(labels.Set{}) ||
			by.Label.Matches(labels.Set{v1alpha1.LabelManaged: "true"}) {
			t.Errorf("node cache selector %v, want %s only", by.Label, outside)
		}
	}
	if !found {
		t.Error("no node metadata in the cache options")
	}
}

// TestUnmanagedNodeStatusCut (review C6): status.unmanagedNodes holds the
// first 256 nodes by name (the CRD's MaxItems); the rest are logged.
func TestUnmanagedNodeStatusCut(t *testing.T) {
	p := &SizesPublisher{unmanaged: map[string]bool{}, reservationsKnown: true}
	inv := &inventory.Pool{}
	for i := range 300 {
		node := fmt.Sprintf("n%03d", i)
		p.unmanaged[node] = true
		inv.Unmanaged = append(inv.Unmanaged, inventory.Card{Node: node, Unmanaged: true})
	}
	none := func(string) ([]string, error) { return nil, nil }
	got := p.unmanagedNodeStatus(context.Background(), &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: "p"}}, inv, none)
	if len(got) != maxUnmanagedNodes || got[0].Node != "n000" || got[len(got)-1].Node != "n255" {
		t.Errorf("%d entries, want the %d first by name, n000 to n255", len(got), maxUnmanagedNodes)
	}
}

// TestGPUClaimNodes (review C1): the allocated claims of the GPU drivers by
// namespace/name, with the node of their device; a claim not allocated or
// of another driver is left out.
func TestGPUClaimNodes(t *testing.T) {
	claim := func(name, driver, node string) resourcev1.ResourceClaim {
		c := resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: name},
			Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{Name: "gpu"}}}}}
		if node != "" {
			c.Status.Allocation = onNode(&c, driver, node, "gpu-0")
		}
		return c
	}
	got := gpuClaimNodes([]resourcev1.ResourceClaim{
		claim("on-n1", testDriverB, "n1"), claim("pending", testDriverB, ""), claim("nic", "nic.example.com", "n1"),
	}, nil, map[string]bool{testDriverB: true})
	if want := map[string]string{"team-a/on-n1": "n1"}; !maps.Equal(got, want) {
		t.Errorf("gpuClaimNodes = %v, want %v", got, want)
	}
}
