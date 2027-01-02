package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// chooseClassNodes is the administrator's edit of the pool's nodes. The
// operator has not judged it yet.
func chooseClassNodes(t *testing.T, pool string, nodes ...string) {
	t.Helper()
	patch, err := json.Marshal(map[string]any{"spec": map[string]any{"allNodes": nil, "nodes": nodes}})
	if err != nil {
		t.Fatal(err)
	}
	if err := adminClient.Patch(testCtx(t), managedClass(t, pool), client.RawPatch(types.MergePatchType, patch)); err != nil {
		t.Fatal(err)
	}
}

// TestManagedPoolOfChosenNodes goes once through the life of a pool of chosen
// nodes with the controller's own identity, rights and policies: the claim and
// its pod name the nodes, no other node is given, an edit counts once it is
// judged and also when the controller is replaced just then, and a reservation
// on a node that left runs on but is not made longer. Before all that the pool
// has no price: a request waits, and gets its claim when the price starts,
// which nothing announces.
func TestManagedPoolOfChosenNodes(t *testing.T) {
	const second = "chosen-node-b"
	requirePoolBFree(t)
	manageUnpricedPool(t, testPoolB)
	chooseClassNodes(t, testPoolB, testNode)
	judgeClass(t, testPoolB)
	ns := newNamespace(t, true)

	// made waits for a claim and a pod that name these nodes and no other.
	made := func(ga *v1alpha1.GPUReservation, nodes ...string) (*resourcev1.ResourceClaim, *corev1.Pod) {
		t.Helper()
		var claim *resourcev1.ResourceClaim
		var pod corev1.Pod
		eventually(t, waitTimeout, fmt.Sprintf("a claim and a pod for the nodes %v", nodes), func(ctx context.Context) (bool, string) {
			var err error
			if claim, err = getClaim(ctx, ga); err != nil {
				return false, err.Error()
			}
			if err := k8sClient.Get(ctx, podKey(ga), &pod); err != nil {
				return false, err.Error()
			}
			return claim.Annotations[AnnotationNodes] == nodesText(nodes) && podNodesHash(&pod) == nodesHash(nodes) && pod.DeletionTimestamp.IsZero(),
				fmt.Sprintf("claim for %q, pod affinity %+v", claim.Annotations[AnnotationNodes], pod.Spec.Affinity)
		})
		return claim, &pod
	}
	ga := createAssignment(t, ns, "chosen", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	waitForAssignment(t, ga, "told that the pool has no price", func(g *v1alpha1.GPUReservation) bool {
		return reasonOf(g) == v1alpha1.ReasonNoPriceInForce && hasCondition(g, v1alpha1.ConditionPoolEnabled, metav1.ConditionFalse, v1alpha1.ReasonNoPriceInForce)
	})
	starts := time.Now().Add(4 * time.Second)
	setPricing(t, testPoolB, v1alpha1.PriceWeight{From: metav1.NewTime(starts), CostPerGBHour: "0"})
	waitForAssignment(t, ga, "told when the price starts", func(g *v1alpha1.GPUReservation) bool {
		return strings.Contains(reservedMessage(g), "The first price starts on ")
	})
	assertNoClaim(t, ga)
	first, _ := made(ga, testNode)
	if first.CreationTimestamp.Time.Before(starts.Truncate(time.Second)) {
		t.Errorf("claim made at %s, before the price of %s", first.CreationTimestamp, starts)
	}
	waitForPool(t, testPoolB, "open", func(p *v1alpha1.GPUPool) bool {
		return meta.IsStatusConditionTrue(p.Status.Conditions, v1alpha1.PoolConditionOpen)
	})
	wantDenied(t, "an allocation on another node", allocateClaimOn(testCtx(t), claimKey(ga), second, client.DryRunAll), chosenNodeDenial)

	// The pool closes while the claim has no GPU: it goes with its pod, and
	// comes back when the pool is open again.
	setPoolEnabled(t, testPoolB, false)
	eventually(t, waitTimeout, "the claim taken back", func(ctx context.Context) (bool, string) {
		_, err := getClaim(ctx, ga)
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	waitForPodGone(t, ga)
	waitForAssignment(t, ga, "told that the pool is switched off", func(g *v1alpha1.GPUReservation) bool { return reasonOf(g) == v1alpha1.ReasonPoolDisabled })
	waitForEvent(t, ga, corev1.EventTypeNormal, eventClaimDeleted)
	setPoolEnabled(t, testPoolB, true)
	first, _ = made(ga, testNode)

	chooseClassNodes(t, testPoolB, testNode, second)
	late := createAssignment(t, ns, "late", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, late) })
	waitForAssignment(t, late, "told that the pool is being changed", func(g *v1alpha1.GPUReservation) bool {
		return reservedMessage(g) == poolChangingText
	})
	assertNoClaim(t, late)
	if now, err := getClaim(testCtx(t), ga); err != nil || now.UID != first.UID {
		t.Errorf("the waiting claim: %v, UID %s, want %s kept while the edit is not judged", err, now.UID, first.UID)
	}

	// looksAgain: with no event the reservation is looked at in 30 seconds.
	looksAgain := func(what string) {
		t.Helper()
		eventually(t, waitTimeout, what+": looked at again in 30 s", func(ctx context.Context) (bool, string) {
			res, err := testReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ga)})
			return err == nil && res.RequeueAfter == noCapacityRequeue, fmt.Sprintf("%v, %v", res, err)
		})
	}
	restartManager(t, func() {
		judgeClass(t, testPoolB)
		chooseClassNodes(t, testPoolB, second) // not judged: no claim is made now
	})
	looksAgain("a claim that stays on another list")
	if now, err := getClaim(testCtx(t), ga); err != nil || now.UID != first.UID {
		t.Errorf("the waiting claim: %v, UID %s, want %s kept while no claim can be made", err, now.UID, first.UID)
	}
	chooseClassNodes(t, testPoolB, testNode, second)
	judgeClass(t, testPoolB)
	claim, pod := made(ga, testNode, second)
	if claim.UID == first.UID {
		t.Error("the claim has another list and the same UID")
	}
	made(late, testNode, second)
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.Allocation = onNode(c, testDriverB, testNode, "gpu-0-partition-0")
		c.Status.Allocation.Devices.Results[0].Pool = testSlicePool
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(pod.Name, pod.UID))
	})
	waitForPodGone(t, ga)
	removeEntry(t, ga, pod.UID)
	running := waitForAssignment(t, ga, "reserved on the chosen node", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Node == testNode && g.Status.ExpiresAt != nil
	})

	chooseClassNodes(t, testPoolB, second)
	judgeClass(t, testPoolB)
	// No card is on the second node: the waiting request loses its claim.
	eventually(t, waitTimeout, "the edit seen", func(ctx context.Context) (bool, string) {
		_, err := getClaim(ctx, late)
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	waitForAssignment(t, late, "told that the chosen nodes offer no GPU", func(g *v1alpha1.GPUReservation) bool {
		return reasonOf(g) == v1alpha1.ReasonNoDevicePublished && strings.Contains(reservedMessage(g), "none of the nodes chosen for the pool")
	})
	assertNoClaim(t, late)
	setDuration := func(d time.Duration) *v1alpha1.GPUReservation {
		t.Helper()
		if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: d} }); err != nil {
			t.Fatalf("set the duration to %s: %v", d, err)
		}
		return waitForAssignment(t, ga, "duration seen", func(g *v1alpha1.GPUReservation) bool { return g.Status.ObservedGeneration == g.Generation })
	}
	if got := setDuration(2 * time.Hour); got.Status.Phase != v1alpha1.PhaseReserved || !got.Status.ExpiresAt.Equal(running.Status.ExpiresAt) {
		t.Errorf("on a node that left: %s, ends %s; want it running and not made longer than %s", got.Status.Phase, got.Status.ExpiresAt, running.Status.ExpiresAt)
	}
	looksAgain("held on a node that left")
	eventually(t, waitTimeout, "the held renewal told", func(ctx context.Context) (bool, string) {
		var list corev1.EventList
		err := k8sClient.List(ctx, &list, client.InNamespace(ns))
		told := slices.ContainsFunc(list.Items, func(e corev1.Event) bool {
			return e.InvolvedObject.UID == ga.UID && e.Reason == eventRenewalHeld && strings.Contains(e.Message, nodeLeftHold)
		})
		return told, fmt.Sprintf("%d events, %v", len(list.Items), err)
	})
	// Stored, not granted; granted by itself while the node is in the pool.
	waitForDurationAllowed(t, ga, metav1.ConditionFalse, v1alpha1.ReasonNodeLeftPool)
	chooseClassNodes(t, testPoolB, testNode, second)
	judgeClass(t, testPoolB)
	running = waitForAssignment(t, ga, "the stored time granted", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt.After(running.Status.ExpiresAt.Time) && hasCondition(g, v1alpha1.ConditionDurationAllowed, metav1.ConditionTrue, v1alpha1.ReasonWithinMaximum)
	})
	waitForEvent(t, ga, corev1.EventTypeNormal, eventStoredTimeGranted)
	chooseClassNodes(t, testPoolB, second)
	judgeClass(t, testPoolB)
	if got := setDuration(30 * time.Minute); !got.Status.ExpiresAt.Before(running.Status.ExpiresAt) {
		t.Errorf("not made shorter: ends at %s, was %s", got.Status.ExpiresAt, running.Status.ExpiresAt)
	}
	// An approved Lifetime is held there too when the level's longest duration
	// is not known: no other rule holds it then.
	open, limit := teamPool(testPoolB, ""), resource.MustParse("80Gi")
	open.LifetimeLimit = &limit
	setTeamPools(t, ns, open)
	setParamKey(t, "timedMaximum."+testLevel, nil)
	waitForDurationAllowed(t, ga, metav1.ConditionUnknown, v1alpha1.ReasonSettingsUnreadable)
	if err := updateAssignment(testCtx(t), ga, lifetimeKind); err != nil {
		t.Fatal(err)
	}
	decide(t, ga, approvalOf(v1alpha1.DecisionApproved, ""))
	got := waitForAssignment(t, ga, "the approval seen", func(g *v1alpha1.GPUReservation) bool { return g.Status.ObservedGeneration == g.Generation })
	if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionLifetime); reservation.LifetimeActive(got) || c == nil || !strings.Contains(c.Message, nodeLeftHold) {
		t.Errorf("a Lifetime on a node that left: active %t, %+v, want it held because of the node", reservation.LifetimeActive(got), c)
	}
	if now, err := getClaim(testCtx(t), ga); err != nil || now.UID != claim.UID || now.Status.Allocation == nil {
		t.Errorf("the claim of the running reservation: %v, UID %s, want %s kept", err, now.UID, claim.UID)
	}
}

// editingClient edits the pool's nodes once, judged at once, right after the
// controller has read the pool's cards for a decision. From then on it notes
// every claim asked for with a list that is not the one in force.
type editingClient struct {
	client.Client
	edit func(context.Context) error
	want string // the list of the edit, as a claim carries it

	mu     sync.Mutex
	edited bool
	claims int
	wrong  []string
}

func (c *editingClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := list.(*resourcev1.ResourceSliceList); !ok || c.edited {
		return nil
	}
	c.edited = true
	return c.edit(ctx)
}

func (c *editingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if claim, ok := obj.(*resourcev1.ResourceClaim); ok {
		c.mu.Lock()
		c.claims++
		if got := claim.Annotations[AnnotationNodes]; got != c.want {
			c.wrong = append(c.wrong, got)
		}
		c.mu.Unlock()
	}
	return c.Client.Create(ctx, obj, opts...)
}

// TestNodesEditedDuringADecision: the nodes are edited, and the edit judged,
// between the count of the pool's cards and the pool's lock. No claim is asked
// for with the list of before.
func TestNodesEditedDuringADecision(t *testing.T) {
	requirePoolBFree(t)
	nodes := []string{testNode, "chosen-node-b"}
	c := &editingClient{want: nodesText(nodes), edited: true, edit: func(ctx context.Context) error {
		var class v1alpha1.GPUPoolClass
		if err := adminClient.Get(ctx, client.ObjectKey{Name: testPoolB}, &class); err != nil {
			return err
		}
		class.Spec.Nodes = nodes
		if err := adminClient.Update(ctx, &class); err != nil {
			return err
		}
		accept(&class)
		return adminClient.Status().Update(ctx, &class)
	}}
	testClient = func(next client.Client) client.Client { c.Client = next; return c }
	useManagedPool(t, testPoolB)
	t.Cleanup(func() { testClient = nil }) // before the usual controller is started again
	chooseClassNodes(t, testPoolB, testNode)
	judgeClass(t, testPoolB)
	ns := newNamespace(t, true)
	c.mu.Lock()
	c.edited = false
	c.mu.Unlock()

	ga := createAssignment(t, ns, "during", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	eventually(t, waitTimeout, "a claim", func(ctx context.Context) (bool, string) {
		_, err := getClaim(ctx, ga)
		return err == nil, fmt.Sprint(err)
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.edited || c.claims != 1 || len(c.wrong) > 0 {
		t.Errorf("edited %t, %d claims asked for, with the lists %q instead of %q", c.edited, c.claims, c.wrong, c.want)
	}
}
