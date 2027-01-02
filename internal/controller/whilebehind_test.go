package controller

import (
	"context"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// oldClaims is a client whose copy has some claims as they were, or not at
// all (nil), until open.
type oldClaims struct {
	client.Client
	mu  *sync.Mutex
	old map[client.ObjectKey]*resourcev1.ResourceClaim
}

func (o oldClaims) open() {
	o.mu.Lock()
	defer o.mu.Unlock()
	clear(o.old)
}

func (o oldClaims) hide(ga *v1alpha1.GPUReservation, as *resourcev1.ResourceClaim) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.old[client.ObjectKey{Namespace: ga.Namespace, Name: ClaimName(ga.Name)}] = as
}

func (o oldClaims) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c, ok := obj.(*resourcev1.ResourceClaim); ok {
		o.mu.Lock()
		old, is := o.old[key]
		o.mu.Unlock()
		if is && old == nil {
			return apierrors.NewNotFound(resourcev1.Resource("resourceclaims"), key.Name)
		}
		if is {
			old.DeepCopyInto(c)
			return nil
		}
	}
	return o.Client.Get(ctx, key, obj, opts...)
}

func (o oldClaims) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := o.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if l, ok := list.(*resourcev1.ResourceClaimList); ok {
		o.mu.Lock()
		old := maps.Clone(o.old)
		o.mu.Unlock()
		var items []resourcev1.ResourceClaim
		for _, c := range l.Items {
			if was, is := old[client.ObjectKeyFromObject(&c)]; !is {
				items = append(items, c)
			} else if was != nil {
				items = append(items, *was)
			}
		}
		l.Items = items
	}
	return nil
}

// TestRunningWhileBehind: a new controller whose copy lacks claims, or has
// them as they were, changes nothing about the reservations that hold a GPU,
// also when it lasts: no phase, device, hold, date or event. What their users
// or the clock ask goes on: a renewal, a release, which waits for the pods
// that use the claim, an expiry. Only a request that holds nothing on the API
// server is told that it waits.
func TestRunningWhileBehind(t *testing.T) {
	serializeOff(t)
	ns := newNamespace(t, true)
	runs, unallocated := createAssignment(t, ns, "runs", time.Hour), createAssignment(t, ns, "unallocated", time.Hour)
	renewed, used := createAssignment(t, ns, "renewed", time.Hour), createAssignment(t, ns, "used", time.Hour)
	expires := createAssignment(t, ns, "expires", 30*time.Second)
	before := map[string]*v1alpha1.GPUReservation{}
	copies := oldClaims{mu: &sync.Mutex{}, old: map[client.ObjectKey]*resourcev1.ResourceClaim{}}
	for _, ga := range []*v1alpha1.GPUReservation{runs, unallocated, renewed, used, expires} {
		before[ga.Name] = reserve(t, ga)
		copies.hide(ga, nil)
	}
	old, err := getClaim(testCtx(t), unallocated)
	if err != nil {
		t.Fatal(err)
	}
	old = old.DeepCopy()
	old.Status = resourcev1.ResourceClaimStatus{}
	copies.hide(unallocated, old)
	// The copy has the claim from before its pod came.
	if old, err = getClaim(testCtx(t), used); err != nil {
		t.Fatal(err)
	}
	copies.hide(used, old.DeepCopy())
	pod := createPod(t, consumerPod(ns, "works", ClaimName(used.Name)))
	updateClaimStatus(t, used, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, resourcev1.ResourceClaimConsumerReference{Resource: "pods", Name: pod.Name, UID: pod.UID})
	})
	waitForAssignment(t, used, "used", func(g *v1alpha1.GPUReservation) bool { return len(g.Status.Consumers) == 1 })

	testClient = func(c client.Client) client.Client { copies.Client = c; return copies }
	restartManager(t)
	testReconciler.setSerializePerPool(false)
	t.Cleanup(func() {
		copies.open()
		testClient = nil
		restartManager(t)
	})

	// A claim the old controller had sent arrives now, for a request that has
	// no GPU in its status yet.
	arrives := createAssignment(t, ns, "arrives", time.Hour)
	copies.hide(arrives, nil)
	claim := buildClaim(arrives, testDeviceClass, testDriver, nil)
	if err := controllerutil.SetControllerReference(arrives, claim, testScheme); err != nil {
		t.Fatal(err)
	}
	asController, err := impersonatingClient(controllerIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if err := asController.Create(testCtx(t), claim); err != nil {
		t.Fatal(err)
	}
	asks := createAssignment(t, ns, "asks", time.Hour)
	// Refused for good, once the copy can be judged on. It carries our
	// finalizer from the start, as a user may: that must not read as admitted.
	refused := createAssignment(t, ns, "refused", time.Hour, func(g *v1alpha1.GPUReservation) {
		g.Spec.Pool, g.Finalizers = "not-offered.example.com", []string{Finalizer}
	})
	// Refused for good after it waited, which wrote what its pool's rules say.
	odd := createAssignment(t, ns, "odd-size", time.Hour, onPool(testDeviceClass, "30Gi"))

	f := testReconciler.fresh
	eventually(t, waitTimeout, "the first look", func(context.Context) (bool, string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.since.IsZero() {
			return false, "not yet"
		}
		f.since = f.since.Add(-time.Hour)
		return true, ""
	})
	waitForAssignmentWithin(t, 40*time.Second, asks, "told why it waits", func(g *v1alpha1.GPUReservation) bool {
		c := reservedCondition(g)
		return g.Status.Phase == v1alpha1.PhasePending && c != nil && c.Message == copyLateText
	})

	if err := updateAssignment(testCtx(t), renewed, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
	}); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Delete(testCtx(t), used); err != nil {
		t.Fatal(err)
	}
	// An event of each: the controller looks at them again.
	for _, ga := range []*v1alpha1.GPUReservation{runs, unallocated, arrives} {
		if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
			g.Annotations = map[string]string{"example.com/note": "look"}
		}); err != nil {
			t.Fatal(err)
		}
	}
	holds := func(g *v1alpha1.GPUReservation) bool {
		c, was := reservedCondition(g), reservedCondition(before[g.Name])
		return c != nil && c.Status == metav1.ConditionTrue && c.LastTransitionTime.Equal(&was.LastTransitionTime) &&
			g.Status.HoldEndedAt == nil && len(g.Status.PendingCloses) == 0 && g.Status.Device == before[g.Name].Status.Device
	}
	waitForAssignment(t, renewed, "renewed, its GPU untouched", func(g *v1alpha1.GPUReservation) bool {
		return holds(g) && g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ExpiresAt != nil && time.Until(g.Status.ExpiresAt.Time) > 90*time.Minute
	})
	waitForAssignment(t, used, "its release waits for the pod", func(g *v1alpha1.GPUReservation) bool {
		return holds(g) && g.Status.Phase == v1alpha1.PhaseReleasing && slices.Equal(g.Status.Consumers, []string{pod.Name})
	})
	waitForAssignmentWithin(t, 40*time.Second, expires, "expired in its grace, its GPU held", func(g *v1alpha1.GPUReservation) bool {
		return holds(g) && g.Status.Phase == v1alpha1.PhaseExpired && g.Status.DeleteAfter != nil
	})
	time.Sleep(3 * time.Second)
	for _, ga := range []*v1alpha1.GPUReservation{runs, unallocated} {
		got, err := getAssignment(testCtx(t), ga)
		if err != nil {
			t.Fatal(err)
		}
		if !equality.Semantic.DeepEqual(got.Status, before[ga.Name].Status) {
			t.Errorf("%s changed while the copy was behind:\n%s\nbefore:\n%s", ga.Name, describe(got), describe(before[ga.Name]))
		}
	}
	got, err := getAssignment(testCtx(t), arrives)
	if err != nil {
		t.Fatal(err)
	}
	if c := reservedCondition(got); c != nil && c.Message == copyLateText {
		t.Errorf("a reservation whose claim exists is told that it waits: %s", describe(got))
	}

	if got, err = getAssignment(testCtx(t), refused); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != "" {
		t.Errorf("judged on a copy that is behind: %s", describe(got))
	}

	waitForAssignment(t, odd, "waiting, its pool open", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase != v1alpha1.PhaseFailed && hasCondition(g, v1alpha1.ConditionPoolAccess, metav1.ConditionTrue, v1alpha1.ReasonPoolOpen)
	})

	copies.open()
	waitForAssignmentWithin(t, 40*time.Second, refused, "refused", func(g *v1alpha1.GPUReservation) bool {
		c := reservedCondition(g)
		return g.Status.Phase == v1alpha1.PhaseFailed && c != nil && c.Reason == v1alpha1.ReasonUnknownPool
	})
	waitForAssignmentWithin(t, 40*time.Second, odd, "refused after its wait", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed
	})
	waitRefused(t, odd, v1alpha1.ReasonUnknownSize)
	for _, ga := range []*v1alpha1.GPUReservation{runs, unallocated, renewed} {
		waitForAssignmentWithin(t, 40*time.Second, ga, "as before, once the copy is complete", func(g *v1alpha1.GPUReservation) bool {
			return holds(g) && g.Status.Phase == v1alpha1.PhaseReserved
		})
	}
	var events corev1.EventList
	if err := adminClient.List(testCtx(t), &events, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	for _, e := range events.Items {
		if e.Reason == eventAllocationLost || e.InvolvedObject.Name == runs.Name && e.LastTimestamp.After(reservedCondition(before[runs.Name]).LastTransitionTime.Add(5*time.Second)) {
			t.Errorf("event %s on %s: %s", e.Reason, e.InvolvedObject.Name, e.Message)
		}
	}
}
