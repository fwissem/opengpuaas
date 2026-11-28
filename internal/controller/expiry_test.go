package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// Unit tests of the deletion after expiry (expiry.go).

func TestDeleteAfter(t *testing.T) {
	exp := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		grace time.Duration
		want  time.Time
	}{
		{DefaultExpiryGrace, exp.Add(72 * time.Hour)},
		{0, exp},
		{90 * time.Second, exp.Add(90 * time.Second)},
		// Kept to the second, as the API stores it.
		{1500 * time.Millisecond, exp.Add(time.Second)},
	} {
		if got := DeleteAfter(exp, tc.grace); !got.Equal(tc.want) {
			t.Errorf("DeleteAfter(%s, %s) = %s, want %s", exp, tc.grace, got, tc.want)
		}
	}
}

func TestExpiryGraceBounds(t *testing.T) {
	for _, tc := range []struct {
		grace *time.Duration
		want  time.Duration
		bad   bool
	}{
		{nil, DefaultExpiryGrace, false},
		{ptr.To(time.Duration(0)), 0, false},
		{ptr.To(2 * time.Minute), 2 * time.Minute, false},
		{ptr.To(MaxExpiryGrace), MaxExpiryGrace, false},
		{ptr.To(MaxExpiryGrace + time.Second), 0, true},
		{ptr.To(-time.Second), 0, true},
	} {
		cfg := Config{Pools: []string{"gpu.example.com"}, AllocationPodImage: "img", OptInLabel: "l", MaxDuration: time.Hour, ExpiryGrace: tc.grace}
		err := cfg.Validate()
		switch {
		case tc.bad && (err == nil || !strings.Contains(err.Error(), "expiry grace must be between 0 and 720h0m0s")):
			t.Errorf("grace %v: err = %v, want the bounds", tc.grace, err)
		case !tc.bad && err != nil:
			t.Errorf("grace %v: %v", tc.grace, err)
		case !tc.bad && *cfg.ExpiryGrace != tc.want:
			t.Errorf("grace %v resolved to %s, want %s", tc.grace, *cfg.ExpiryGrace, tc.want)
		}
	}
}

func TestPodConsumers(t *testing.T) {
	alloc := types.UID("alloc")
	reservedFor := []resourcev1.ResourceClaimConsumerReference{
		{APIGroup: ReservationAPIGroup, Resource: ReservationResource, Name: "ga", UID: "ga-uid"},
		podEntry("gpua-ga-alloc", alloc),
		podEntry("web-1", "w1"),
		{APIGroup: "example.com", Resource: "pods", Name: "not-a-pod", UID: "x"},
		podEntry("web-2", "w2"),
	}
	got := podConsumers(reservedFor, alloc)
	if want := []resourcev1.ResourceClaimConsumerReference{podEntry("web-1", "w1"), podEntry("web-2", "w2")}; !slices.Equal(got, want) {
		t.Errorf("podConsumers = %v, want %v", got, want)
	}
	// Without the allocation pod's UID nothing is left out for its name.
	if got := podConsumers(reservedFor, ""); len(got) != 3 {
		t.Errorf("podConsumers without the allocation UID = %v, want 3 pods", got)
	}
}

func TestPodUsesClaimAndOwnerNote(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{ResourceClaims: []corev1.PodResourceClaim{
		{Name: "tpl", ResourceClaimTemplateName: ptr.To("gpua-x")},
		{Name: "gpu", ResourceClaimName: ptr.To("gpua-x")},
	}}}
	if !podUsesClaim(pod, "gpua-x") || podUsesClaim(pod, "gpua-y") {
		t.Error("podUsesClaim: want the claim referenced by name only")
	}
	pod.Spec.ResourceClaims = pod.Spec.ResourceClaims[:1]
	if podUsesClaim(pod, "gpua-x") {
		t.Error("podUsesClaim: a template of the same name is not the claim")
	}
	if note := ownerNote(pod); note != "" {
		t.Errorf("ownerNote of a bare pod = %q", note)
	}
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-7d", UID: "rs", Controller: ptr.To(true)}}
	if note := ownerNote(pod); !strings.Contains(note, "ReplicaSet web-7d") || !strings.Contains(note, "cannot start without the claim") {
		t.Errorf("ownerNote = %q", note)
	}
}

func TestStopRequeue(t *testing.T) {
	at := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	ga := &v1alpha1.GPUAssignment{}
	for _, tc := range []struct {
		since time.Duration
		want  time.Duration
	}{{0, minStopRequeue}, {time.Minute, 15 * time.Second}, {time.Hour, maxStopRequeue}} {
		if got := stopRequeue(ga, at, at.Add(tc.since)); got != tc.want {
			t.Errorf("stopRequeue after %s = %s, want %s", tc.since, got, tc.want)
		}
	}
	// A deletion later than the date restarts the backoff.
	ga.DeletionTimestamp = &metav1.Time{Time: at.Add(time.Hour)}
	if got := stopRequeue(ga, at, at.Add(time.Hour)); got != minStopRequeue {
		t.Errorf("stopRequeue right after the deletion = %s, want %s", got, minStopRequeue)
	}
}

func TestApplyExpirySetsDeleteAfter(t *testing.T) {
	r := &GPUAssignmentReconciler{recorder: record.NewFakeRecorder(4)}
	exp := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	ga := &v1alpha1.GPUAssignment{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Status: v1alpha1.GPUAssignmentStatus{ExpiresAt: &exp, Phase: v1alpha1.PhaseReserved}}
	r.applyExpiry(ga, true)
	want := exp.Add(DefaultExpiryGrace)
	if ga.Status.DeleteAfter == nil || !ga.Status.DeleteAfter.Time.Equal(want) {
		t.Fatalf("deleteAfter = %v, want %s", ga.Status.DeleteAfter, want)
	}
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionExpired)
	if c == nil || !strings.Contains(c.Message, "it will be deleted at "+want.UTC().Format(time.RFC3339)) ||
		!strings.Contains(c.Message, "pods still using claim gpua-a are stopped then") {
		t.Errorf("Expired condition = %+v", c)
	}
	if r.dueForDeletion(ga, time.Now()) {
		t.Error("due for deletion before the grace")
	}
	if !r.dueForDeletion(ga, want) {
		t.Error("not due for deletion at the deletion date")
	}
	// Renewed: the date goes with the flag.
	later := metav1.NewTime(time.Now().Add(time.Hour))
	ga.Status.ExpiresAt = &later
	r.applyExpiry(ga, false)
	if ga.Status.DeleteAfter != nil || r.dueForDeletion(ga, want) {
		t.Errorf("after renewal: deleteAfter = %v", ga.Status.DeleteAfter)
	}
}

// TestActionEventsSurviveDroppedWrite: an event of an action already taken
// is emitted even when the status write fails; the others are not.
func TestActionEventsSurviveDroppedWrite(t *testing.T) {
	rec := record.NewFakeRecorder(4)
	b := &eventBuffer{target: rec}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p"}}
	b.Eventf(pod, corev1.EventTypeNormal, "Gated", "gated")
	b.actionf(pod, corev1.EventTypeNormal, eventPodStopped, "stopped %s", "p")
	counted := false
	b.count(func() { counted = true })
	b.dropped = true
	b.flush(nil)
	if got := len(rec.Events); got != 1 {
		t.Fatalf("%d events, want 1", got)
	}
	if e := <-rec.Events; !strings.Contains(e, "PodStopped stopped p") {
		t.Errorf("event = %q", e)
	}
	if counted {
		t.Error("a metric update was applied with a dropped status write")
	}
}

// Envtest: deletion after expiry, with the controller acting as its
// ServiceAccount under controller-restrictions-pods.

func counterValue(t *testing.T, c *prometheus.CounterVec, pool string) float64 {
	t.Helper()
	m := &dto.Metric{}
	if err := c.WithLabelValues(pool).Write(m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

// consumerPod is a pod on a node (so its deletion is graceful) that uses
// the claim by name.
func consumerPod(ns, name, claim string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.PodSpec{
			NodeName:                      "envtest-node",
			TerminationGracePeriodSeconds: ptr.To[int64](17),
			ResourceClaims:                []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(claim)}},
			Containers: []corev1.Container{{Name: "c", Image: testImage,
				Resources: corev1.ResourceRequirements{Claims: []corev1.ResourceClaim{{Name: "gpu"}}}}},
		},
	}
}

func createPod(t *testing.T, pod *corev1.Pod) *corev1.Pod {
	t.Helper()
	if err := k8sClient.Create(testCtx(t), pod); err != nil {
		t.Fatalf("create pod %s/%s: %v", pod.Namespace, pod.Name, err)
	}
	return pod
}

func podEvents(ctx context.Context, pod *corev1.Pod, reason string) (int, error) {
	var list corev1.EventList
	if err := k8sClient.List(ctx, &list, client.InNamespace(pod.Namespace)); err != nil {
		return 0, err
	}
	n := 0
	for _, e := range list.Items {
		if e.InvolvedObject.UID == pod.UID && e.Reason == reason {
			n++
		}
	}
	return n, nil
}

// TestExpiryDeletion: an expired assignment is left alone until its
// deletion date; then the controller deletes it, stops the pod that uses
// its claim (gracefully, by UID), keeps new pods off the claim, and once no
// pod is left releases the claim and lets the assignment go. Pods that do
// not use the claim, a pod recreated under a consumer's name, and a pod
// using another assignment's claim elsewhere are untouched.
func TestExpiryDeletion(t *testing.T) {
	testReconciler.setExpiryGrace(time.Hour)
	t.Cleanup(func() { testReconciler.setExpiryGrace(DefaultExpiryGrace) })
	ctx := testCtx(t)
	stoppedBefore := counterValue(t, expiryPodsStopped, testDeviceClass)
	deletedBefore := counterValue(t, expiryDeleted, testDeviceClass)

	ns := newNamespace(t, true)
	other := newNamespace(t, true)
	ga := createAssignment(t, ns, "ends", time.Hour)
	reserve(t, ga)
	claimName := ClaimName(ga.Name)
	// The scheduler's delete-protection finalizer, which the controller
	// relies on to delete the claim before its pods are gone.
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, resourcev1.Finalizer) })

	user := createPod(t, consumerPod(ns, "user", claimName))
	// A stale entry: its pod went, another pod took its name.
	recreated := createPod(t, consumerPod(ns, "recreated", claimName))
	bystander := createPod(t, plainPod(ns, "bystander"))
	elsewhere := createPod(t, consumerPod(other, "user", claimName))
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(user.Name, user.UID), podEntry(recreated.Name, "gone-"+types.UID(randomSuffix(t))))
	})

	// Expire it: the duration shortened to one second.
	if err := updateAssignment(ctx, ga, func(g *v1alpha1.GPUAssignment) { g.Spec.Duration = metav1.Duration{Duration: time.Second} }); err != nil {
		t.Fatal(err)
	}
	expired := waitForAssignment(t, ga, "phase Expired with a deletion date", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired && g.Status.DeleteAfter != nil
	})
	if want := expired.Status.ExpiresAt.Add(time.Hour); !expired.Status.DeleteAfter.Time.Equal(want) {
		t.Errorf("deleteAfter = %s, want expiresAt + 1h = %s", expired.Status.DeleteAfter, want)
	}
	waitForEvent(t, ga, corev1.EventTypeNormal, eventExpired)

	// Before the grace: nothing is deleted.
	time.Sleep(2 * time.Second)
	if g, err := getAssignment(ctx, ga); err != nil || !g.DeletionTimestamp.IsZero() {
		t.Fatalf("assignment before its deletion date: %v, deletion %v", err, g.DeletionTimestamp)
	}
	for _, p := range []*corev1.Pod{user, recreated} {
		var cur corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(p), &cur); err != nil || !cur.DeletionTimestamp.IsZero() {
			t.Errorf("pod %s before the deletion date: %v, deletion %v", p.Name, err, cur.DeletionTimestamp)
		}
	}

	// Grace 0: the deletion date is the expiry, long past.
	testReconciler.setExpiryGrace(0)
	if err := updateAssignment(ctx, ga, func(g *v1alpha1.GPUAssignment) { metav1.SetMetaDataAnnotation(&g.ObjectMeta, "test/poke", "1") }); err != nil {
		t.Fatal(err)
	}
	waitForEvent(t, ga, corev1.EventTypeNormal, eventDeletedAfterExpiry)
	eventually(t, waitTimeout, "the consumer is terminating, with its own grace period", func(ctx context.Context) (bool, string) {
		var cur corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(user), &cur); err != nil {
			return false, err.Error()
		}
		return !cur.DeletionTimestamp.IsZero() && cur.DeletionGracePeriodSeconds != nil && *cur.DeletionGracePeriodSeconds == 17,
			fmt.Sprintf("deletion=%v grace=%v", cur.DeletionTimestamp, cur.DeletionGracePeriodSeconds)
	})
	stopping := waitForAssignment(t, ga, "Released false, StoppingPods", func(g *v1alpha1.GPUAssignment) bool {
		return hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonStoppingPods)
	})
	if msg := meta.FindStatusCondition(stopping.Status.Conditions, v1alpha1.ConditionReleased).Message; !strings.Contains(msg, "user") {
		t.Errorf("StoppingPods message %q does not name the pod", msg)
	}
	waitForEvent(t, ga, corev1.EventTypeNormal, eventPodStopped)
	eventually(t, waitTimeout, "a PodStopped event on the pod", func(ctx context.Context) (bool, string) {
		n, err := podEvents(ctx, user, eventPodStopped)
		return err == nil && n == 1, fmt.Sprintf("%d events, %v", n, err)
	})
	// New pods are kept off: the claim is being deleted, still allocated
	// and reserved while pods use it.
	claim, err := getClaim(ctx, ga)
	if err != nil {
		t.Fatal(err)
	}
	if claim.DeletionTimestamp.IsZero() || claim.Status.Allocation == nil || ourEntry(claim, ga) == nil {
		t.Errorf("claim while pods stop: deletion=%v allocated=%v reservedFor=%v", claim.DeletionTimestamp, claim.Status.Allocation != nil, claim.Status.ReservedFor)
	}

	// The kubelet ends the pod; the resourceclaim controller drops its entry.
	kubelet := clientAs(t, nodeIdentity)
	if err := kubelet.Delete(ctx, user, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	removeEntry(t, ga, user.UID)
	// The stale entry still holds the claim; the pod that took its name is
	// not stopped for it.
	time.Sleep(time.Second)
	var cur corev1.Pod
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(recreated), &cur); err != nil || !cur.DeletionTimestamp.IsZero() {
		t.Errorf("the pod recreated under a consumer's name: %v, deletion %v", err, cur.DeletionTimestamp)
	}
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = slices.DeleteFunc(c.Status.ReservedFor, func(r resourcev1.ResourceClaimConsumerReference) bool { return r.Name == recreated.Name })
	})

	// No consumer left: the reservation and the allocation go, then the
	// claim (once the resourceclaim controller drops its finalizer) and the
	// assignment.
	eventually(t, waitTimeout, "reservation removed and allocation cleared", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		return len(c.Status.ReservedFor) == 0 && c.Status.Allocation == nil, fmt.Sprintf("reservedFor=%v allocated=%v", c.Status.ReservedFor, c.Status.Allocation != nil)
	})
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.RemoveFinalizer(c, resourcev1.Finalizer) })
	eventually(t, waitTimeout, "claim and assignment gone", func(ctx context.Context) (bool, string) {
		_, cerr := getClaim(ctx, ga)
		_, gerr := getAssignment(ctx, ga)
		return apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr), fmt.Sprintf("claim: %v, assignment: %v", cerr, gerr)
	})

	for _, p := range []*corev1.Pod{recreated, bystander, elsewhere} {
		var cur corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(p), &cur); err != nil || !cur.DeletionTimestamp.IsZero() {
			t.Errorf("pod %s/%s was touched: %v, deletion %v", p.Namespace, p.Name, err, cur.DeletionTimestamp)
		}
	}
	if got := counterValue(t, expiryPodsStopped, testDeviceClass) - stoppedBefore; got != 1 {
		t.Errorf("%s grew by %v, want 1", metricExpiryPodsStopped, got)
	}
	if got := counterValue(t, expiryDeleted, testDeviceClass) - deletedBefore; got != 1 {
		t.Errorf("%s grew by %v, want 1", metricExpiryDeleted, got)
	}
}

// TestExpiryDeletionWithoutConsumers: with grace 0 an assignment no pod
// uses is deleted at its expiry and released through the allocation pod's
// usual path, with no pod stopped.
func TestExpiryDeletionWithoutConsumers(t *testing.T) {
	testReconciler.setExpiryGrace(0)
	t.Cleanup(func() { testReconciler.setExpiryGrace(DefaultExpiryGrace) })
	stoppedBefore := counterValue(t, expiryPodsStopped, testDeviceClass)

	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "idle-ends", 5*time.Second)
	pod := waitForPod(t, ga)
	allocate(t, ga, pod)
	waitForPodGone(t, ga)
	removeEntry(t, ga, pod.UID)
	eventually(t, waitTimeout, "claim and assignment gone", func(ctx context.Context) (bool, string) {
		_, cerr := getClaim(ctx, ga)
		_, gerr := getAssignment(ctx, ga)
		return apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr), fmt.Sprintf("claim: %v, assignment: %v", cerr, gerr)
	})
	if n := countEvents(t, ga, corev1.EventTypeNormal, eventDeletedAfterExpiry); n != 1 {
		t.Errorf("%s events = %d, want 1", eventDeletedAfterExpiry, n)
	}
	if got := counterValue(t, expiryPodsStopped, testDeviceClass) - stoppedBefore; got != 0 {
		t.Errorf("%s grew by %v, want 0", metricExpiryPodsStopped, got)
	}
}
