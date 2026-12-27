package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/quota"
)

// handoverCluster is a memCluster that takes the deletes of pods, on the
// version they name, and can fail the read of one pod.
type handoverCluster struct {
	*memCluster
	deleted *[]string
	unread  *string
}

func (handoverCluster) Status() client.SubResourceWriter { return stubStatus{} }

func (c handoverCluster) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, pod := obj.(*corev1.Pod); pod && key.Name == *c.unread {
		return errors.New("no answer")
	}
	return c.memCluster.Get(ctx, key, obj, opts...)
}

func (c handoverCluster) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	var asked client.DeleteOptions
	asked.ApplyOptions(opts)
	var now corev1.Pod
	if err := c.memCluster.Get(ctx, client.ObjectKeyFromObject(obj), &now); err != nil {
		return err
	}
	if p := asked.Preconditions; p != nil && (p.UID != nil && *p.UID != now.UID || p.ResourceVersion != nil && *p.ResourceVersion != now.ResourceVersion) {
		return apierrors.NewConflict(schema.GroupResource{}, obj.GetName(), errors.New("changed"))
	}
	*c.deleted = append(*c.deleted, obj.GetName())
	if now.Spec.NodeName == "" {
		c.drop(obj) // no kubelet to wait for
	}
	return nil
}

// handover is a reservation with its claim allocated and reserved for it, and
// its allocation pod on a node.
type handover struct {
	*GPUReservationReconciler
	live  handoverCluster
	ga    *v1alpha1.GPUReservation
	claim *resourcev1.ResourceClaim
	pod   *corev1.Pod
}

// newHandover is one that is not Reserved yet.
func newHandover() *handover {
	request := queueAssignment("r", "gpu.example.com", 0, v1alpha1.PhasePending, v1alpha1.ReasonWaitingForAllocation)
	ga := &request
	ga.Spec.Memory, ga.Status.ClaimName = sliceOf("20Gi"), ClaimName(ga.Name)
	owner := []metav1.OwnerReference{*metav1.NewControllerRef(ga, v1alpha1.GroupVersion.WithKind("GPUReservation"))}
	h := &handover{ga: ga, live: handoverCluster{&memCluster{}, &[]string{}, ptr.To("")}}
	h.pod = &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: AllocationPodName(ga.Name), Namespace: ga.Namespace, UID: "alloc-uid",
			Labels: map[string]string{LabelRole: RoleAllocation}, OwnerReferences: owner},
		Spec: corev1.PodSpec{NodeName: "node-1"}, Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	h.claim = &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: ga.Status.ClaimName, Namespace: ga.Namespace, UID: "claim-uid", OwnerReferences: owner},
		Status: resourcev1.ResourceClaimStatus{
			ReservedFor: []resourcev1.ResourceClaimConsumerReference{podEntry(h.pod.Name, h.pod.UID), reservationEntry(ga)},
			Allocation: &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
				Results: []resourcev1.DeviceRequestAllocationResult{{Request: RequestName, Driver: "gpu.example.com", Pool: "node-1", Device: "gpu-0"}}}},
		},
	}
	h.live.put(ga, h.pod, h.claim)
	h.restart()
	return h
}

// restart is another controller process: it knows what the API server has.
func (h *handover) restart() {
	h.GPUReservationReconciler = freshReconciler(h.live, h.live)
	h.recorder = record.NewFakeRecorder(16)
}

// held makes the reservation Reserved since age.
func (h *handover) held(age time.Duration) {
	h.ga.Status.Phase = v1alpha1.PhaseReserved
	h.ga.Status.Conditions[0] = metav1.Condition{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonReserved,
		LastTransitionTime: metav1.NewTime(time.Now().Add(-age))}
}

// ending is the allocation pod asked to stop ago, still on its node.
func (h *handover) ending(ago time.Duration) {
	h.pod.DeletionTimestamp = ptr.To(metav1.NewTime(time.Now().Add(-ago)))
	h.live.put(h.pod)
}

// deletedPod tells that the allocation pod was deleted.
func (h *handover) deletedPod() bool { return slices.Contains(*h.live.deleted, h.pod.Name) }

// user adds a user's pod to the claim, as the scheduler does.
func (h *handover) user(phase corev1.PodPhase, change ...func(*corev1.Pod)) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "user", Namespace: h.ga.Namespace, UID: "user-uid"},
		Spec:   corev1.PodSpec{NodeName: "node-1", ResourceClaims: []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(h.claim.Name)}}},
		Status: corev1.PodStatus{Phase: phase}}
	if len(h.claim.Status.ReservedFor) > 2 {
		pod.Name, pod.UID = "user-2", "user-2-uid"
	}
	h.claim.Status.ReservedFor = append(h.claim.Status.ReservedFor, podEntry(pod.Name, pod.UID))
	for _, f := range change {
		f(pod)
	}
	h.live.put(pod, h.claim)
}

func terminating(p *corev1.Pod) { p.DeletionTimestamp = ptr.To(metav1.Now()) }

// TestFirstReserved: the kubelet can lose a claim for a pod that starts while
// the only other pod of the claim ends. So the allocation pod is gone before
// the reservation is Reserved, or stays beside the user's pod.
func TestFirstReserved(t *testing.T) {
	const reserved, waits, fails = "reserved", "waits", "fails"
	for name, tc := range map[string]struct {
		setup   func(*handover)
		want    string
		deleted bool
	}{
		"no allocation pod":            {func(h *handover) { h.live.drop(h.pod) }, reserved, false},
		"it never had a node":          {func(h *handover) { h.pod.Spec.NodeName = ""; h.live.put(h.pod) }, reserved, true},
		"on its node, no user's pod":   {func(*handover) {}, waits, true},
		"ending, no user's pod":        {func(h *handover) { h.ending(time.Second) }, waits, false},
		"it has failed":                {func(h *handover) { h.pod.Status.Phase = corev1.PodFailed; h.live.put(h.pod) }, waits, true},
		"a user's pod waits":           {func(h *handover) { h.user(corev1.PodPending) }, reserved, false},
		"a user's pod runs":            {func(h *handover) { h.user(corev1.PodRunning) }, reserved, true},
		"a user's pod came late":       {func(h *handover) { h.ending(time.Second); h.user(corev1.PodPending) }, reserved, false},
		"a user's pod has ended":       {func(h *handover) { h.user(corev1.PodSucceeded) }, waits, true},
		"another pod under its name":   {func(h *handover) { h.user(corev1.PodRunning, func(p *corev1.Pod) { p.UID = "other" }) }, waits, true},
		"a user's pod cannot be read":  {func(h *handover) { h.user(corev1.PodRunning); *h.live.unread = "user" }, fails, false},
		"one unread, one waits":        {func(h *handover) { h.user(corev1.PodRunning); h.user(corev1.PodPending); *h.live.unread = "user" }, reserved, false},
		"the allocation pod unread":    {func(h *handover) { *h.live.unread = h.pod.Name }, fails, false},
		"the copy of the claim is old": {func(h *handover) { old := h.claim.DeepCopy(); h.user(corev1.PodPending); h.claim = old }, reserved, false},
		"the claim lost its allocation": {func(h *handover) {
			old := h.claim.DeepCopy()
			h.claim.Status.Allocation = nil
			h.live.put(h.claim)
			h.claim = old
		}, fails, false},
		"another claim under its name": {func(h *handover) {
			old := h.claim.DeepCopy()
			h.claim.UID = "other"
			h.live.put(h.claim)
			h.claim = old
		}, fails, false},
		"a stranger's pod has its name": {func(h *handover) { h.pod.Labels, h.pod.OwnerReferences = nil, nil; h.live.put(h.pod) }, reserved, false},
		"the copy has a stranger's pod": {func(h *handover) {
			old := h.live.copyNow()
			stranger := h.pod.DeepCopy()
			stranger.UID, stranger.Labels, stranger.OwnerReferences = "other", nil, nil
			old.put(stranger)
			h.client = handoverCopy{h.live, old}
		}, waits, true},
		"another allocation pod of ours": {func(h *handover) { h.pod.UID = "second"; h.live.put(h.pod) }, waits, true},
		"it lost its label": {func(h *handover) {
			h.pod.Labels = nil
			h.pod.Spec.TerminationGracePeriodSeconds, h.pod.Spec.ActiveDeadlineSeconds = ptr.To[int64](1), ptr.To(allocationPodDeadline)
			h.pod.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(h.claim.Name)}}
			h.live.put(h.pod)
		}, reserved, true},
		"its end has come": {func(h *handover) { h.ga.Status.ExpiresAt = ptr.To(metav1.NewTime(time.Now().Add(-time.Second))) }, reserved, true},
		"its end has come by the API server's clock": {func(h *handover) {
			h.ga.Status.ExpiresAt = ptr.To(metav1.NewTime(time.Now().Add(time.Hour)))
			h.serverTime = func(context.Context, client.ObjectKey) (time.Time, error) { return time.Now().Add(2 * time.Hour), nil }
			h.clock = h.newTurnClock(t.Context(), client.ObjectKeyFromObject(h.ga))
		}, reserved, true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHandover()
			tc.setup(h)
			recheck, err := h.reserve(t.Context(), h.ga, h.claim)
			held, _, _ := billedHold(h.ga)
			got := waits
			switch {
			case err != nil:
				got = fails
			case held && h.ga.Status.Phase == v1alpha1.PhaseReserved && h.ga.Status.Device == "gpu-0":
				got = reserved
			}
			if got != tc.want || h.deletedPod() != tc.deleted {
				t.Errorf("%s (phase %s, %v), allocation pod deleted %v; want %s, %v", got, h.ga.Status.Phase, err, h.deletedPod(), tc.want, tc.deleted)
			}
			if got == reserved {
				return
			}
			// As before its claim had a device: nothing billed, counted in the quota.
			if held || h.ga.Status.Phase != v1alpha1.PhasePending || heldAGPU(h.ga) || heldDevice(h.ga) || !quota.HeldByStatus(h.ga) {
				t.Errorf("billed %v, phase %s, device %q", held, h.ga.Status.Phase, h.ga.Status.Device)
			}
			if got == waits && recheck != shortRequeue {
				t.Errorf("looks again in %v, want %v", recheck, shortRequeue)
			}
		})
	}
}

// TestHandoverAfterReserved: the allocation pod beside a user's pod goes when
// that one runs, and at the limit.
func TestHandoverAfterReserved(t *testing.T) {
	const late = allocationHoldMax - 5*time.Second
	for name, tc := range map[string]struct {
		age     time.Duration
		setup   func(*handover)
		deleted bool
	}{
		"it waits":                {late, func(h *handover) { h.user(corev1.PodPending) }, false},
		"it waits for too long":   {allocationHoldMax, func(h *handover) { h.user(corev1.PodPending) }, true},
		"it runs":                 {0, func(h *handover) { h.user(corev1.PodRunning) }, true},
		"it is ending":            {late, func(h *handover) { h.user(corev1.PodRunning, terminating) }, false},
		"it runs on another node": {late, func(h *handover) { h.user(corev1.PodRunning, func(p *corev1.Pod) { p.Spec.NodeName = "node-2" }) }, false},
		"it does not name the claim": {late, func(h *handover) {
			h.user(corev1.PodRunning, func(p *corev1.Pod) { p.Spec.ResourceClaims = nil })
		}, false},
		"another pod under its name": {late, func(h *handover) { h.user(corev1.PodRunning, func(p *corev1.Pod) { p.UID = "other" }) }, false},
		"one waits, one runs":        {0, func(h *handover) { h.user(corev1.PodPending); h.user(corev1.PodRunning) }, true},
		"it cannot be read":          {late, func(h *handover) { h.user(corev1.PodRunning); *h.live.unread = "user" }, false},
		"it has gone":                {late, func(*handover) {}, false},
		"the allocation pod failed":  {0, func(h *handover) { h.pod.Status.Phase = corev1.PodFailed; h.live.put(h.pod) }, true},
		"the reservation expired":    {0, func(h *handover) { h.ga.Status.ExpiresAt = ptr.To(metav1.NewTime(time.Now().Add(-time.Second))) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHandover()
			h.held(tc.age)
			tc.setup(h)
			recheck, err := h.reserve(t.Context(), h.ga, h.claim)
			if err != nil || h.ga.Status.Phase != v1alpha1.PhaseReserved || h.deletedPod() != tc.deleted {
				t.Errorf("%v, phase %s, allocation pod deleted %v, want %v", err, h.ga.Status.Phase, h.deletedPod(), tc.deleted)
			}
			if !tc.deleted && recheck != allocationRecheck {
				t.Errorf("looks again in %v, want %v", recheck, allocationRecheck)
			}
			if slices.Contains(h.ga.Status.Consumers, h.pod.Name) {
				t.Errorf("consumers %v: the allocation pod is no user's pod", h.ga.Status.Consumers)
			}
		})
	}
}

// TestHandoverLimit: the limit, to the second, from the start of the hold.
func TestHandoverLimit(t *testing.T) {
	for age, want := range map[time.Duration]bool{allocationHoldMax - time.Second: false, allocationHoldMax: true} {
		h := newHandover()
		h.held(0)
		h.user(corev1.PodPending)
		if _, _, _, err := h.handOver(t.Context(), h.ga, h.claim, h.ga.Status.Conditions[0].LastTransitionTime.Add(age)); err != nil || h.deletedPod() != want {
			t.Errorf("after %v: %v, deleted %v, want %v", age, err, h.deletedPod(), want)
		}
	}
}

// TestFirstReservedOnce: whatever the number of passes before, also of other
// controllers, there is one start: of the bill, of the duration, of the event.
func TestFirstReservedOnce(t *testing.T) {
	h := newHandover()
	h.ga.Spec.Duration = &metav1.Duration{Duration: 30 * time.Second}
	h.ga.CreationTimestamp = metav1.NewTime(time.Now().Add(-20 * time.Second))
	h.ga.Status.ExpiresAt = ptr.To(metav1.NewTime(time.Now().Add(10 * time.Second)))
	var told []string
	pass := func() {
		t.Helper()
		h.restart()
		h.teamPublisher.settings.Store(&Settings{DurationFromReserved: true})
		orig := h.ga.DeepCopy()
		if _, err := h.reserve(t.Context(), h.ga, h.claim); err != nil {
			t.Fatal(err)
		}
		h.startDuration(orig, h.ga, time.Hour, nil)
		told = append(told, events(h.recorder.(*record.FakeRecorder))...)
	}
	pass()
	h.ending(0)
	pass()
	pass()
	if h.ga.Status.ReservedAt != nil || len(told) != 0 {
		t.Fatalf("before the pod is gone: reservedAt %v, events %q", h.ga.Status.ReservedAt, told)
	}
	h.live.drop(h.pod)
	pass()
	start := h.ga.Status.Conditions[0].LastTransitionTime
	if at := h.ga.Status.ReservedAt; at == nil || !at.Equal(&start) || time.Since(start.Time) > time.Minute ||
		!h.ga.Status.ExpiresAt.Time.Equal(toSecond(start.Add(30*time.Second))) {
		t.Errorf("reservedAt %v, expires %v, Reserved since %v; want the whole duration from there", at, h.ga.Status.ExpiresAt, start)
	}
	pass()
	if held, since, _ := billedHold(h.ga); !held || !since.Equal(&start) {
		t.Errorf("billed %v since %v, want since %v", held, since, start)
	}
	for _, reason := range []string{eventReserved, eventDurationStarted} {
		if n := len(slices.DeleteFunc(slices.Clone(told), func(e string) bool { return !strings.HasPrefix(e, "Normal "+reason+" ") })); n != 1 {
			t.Errorf("%d events %s in %q, want 1", n, reason, told)
		}
	}
}

// TestPreparationLate: a node that does not let the pod go is told once, never
// taken for ready.
func TestPreparationLate(t *testing.T) {
	h := newHandover()
	var told []string
	for _, ago := range []time.Duration{preparingLate - 5*time.Second, preparingLate, time.Hour} {
		h.ending(ago)
		h.restart()
		if _, err := h.reserve(t.Context(), h.ga, h.claim); err != nil || h.ga.Status.Phase != v1alpha1.PhasePending {
			t.Fatalf("after %v: %v, phase %s, want Pending", ago, err, h.ga.Status.Phase)
		}
		if msg := h.ga.Status.Conditions[0].Message; strings.Contains(msg, "node-1") != (ago >= preparingLate) {
			t.Errorf("after %v: %q", ago, msg)
		}
		told = append(told, events(h.recorder.(*record.FakeRecorder))...)
	}
	if len(told) != 1 || !strings.HasPrefix(told[0], "Warning "+eventPreparationLate) {
		t.Errorf("events %q, want one Warning %s", told, eventPreparationLate)
	}
}

// TestAllocationPodPlacedMeanwhile: a pod that got its node after it was read
// is not deleted as one no kubelet knows.
func TestAllocationPodPlacedMeanwhile(t *testing.T) {
	h := newHandover()
	read := h.pod.DeepCopy()
	read.Spec.NodeName, read.ResourceVersion = "", "0"
	h.apiReader = podAsRead{h.live, read}
	_, again, ready, err := h.handOver(t.Context(), h.ga, h.claim, time.Now())
	if err != nil || ready || again != shortRequeue {
		t.Errorf("handOver = %v, %v, %v; want another look, not Reserved", again, ready, err)
	}
}

// podAsRead answers every read of a pod with one read before.
type podAsRead struct {
	client.Reader
	pod *corev1.Pod
}

func (r podAsRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if pod, ok := obj.(*corev1.Pod); ok {
		r.pod.DeepCopyInto(pod)
		return nil
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

// handoverCopy reads from an old copy.
type handoverCopy struct {
	handoverCluster
	old *memCluster
}

func (c handoverCopy) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.old.Get(ctx, key, obj, opts...)
}

// placeAllocationPod plays the scheduler: the claim allocated, and its
// allocation pod on a node. first, when set, is a user's pod that has the claim
// too.
func placeAllocationPod(t *testing.T, name string, first *corev1.Pod) (*v1alpha1.GPUReservation, *corev1.Pod) {
	t.Helper()
	ga := createAssignment(t, newNamespace(t, true), name, time.Hour)
	pod := waitForPod(t, ga)
	if err := k8sClient.SubResource("binding").Create(testCtx(t), pod,
		&corev1.Binding{Target: corev1.ObjectReference{Kind: "Node", Name: "envtest-node"}}); err != nil {
		t.Fatalf("bind the allocation pod: %v", err)
	}
	if first != nil {
		first.Namespace, first.Spec.ResourceClaims[0].ResourceClaimName = ga.Namespace, ptr.To(ClaimName(ga.Name))
		createPod(t, first)
		updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
			c.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
				Results: []resourcev1.DeviceRequestAllocationResult{{Request: RequestName + "/" + SubRequestPreferred, Driver: testDriver,
					Pool: testSlicePool, Device: "gpu-0-partition-0"}}}}
			c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(pod.Name, pod.UID), podEntry(first.Name, first.UID))
		})
		return ga, pod
	}
	allocate(t, ga, pod)
	return ga, pod
}

// waitForPodAsked waits for the delete of the allocation pod; it stays until
// letPodGo.
func waitForPodAsked(t *testing.T, ga *v1alpha1.GPUReservation, uid types.UID) *corev1.Pod {
	t.Helper()
	var pod corev1.Pod
	eventually(t, waitTimeout, "the allocation pod asked to stop", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, podKey(ga), &pod)
		return err == nil && pod.UID == uid && pod.DeletionTimestamp != nil, fmt.Sprintf("%v, deleted at %v", err, pod.DeletionTimestamp)
	})
	return &pod
}

// letPodGo plays the kubelet at the end of a pod.
func letPodGo(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	if err := clientAs(t, nodeIdentity).Delete(testCtx(t), pod, client.GracePeriodSeconds(0)); client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
}

// preparing is a reservation whose allocation pod is ending on its node.
func preparing(t *testing.T, name string) (*v1alpha1.GPUReservation, *corev1.Pod) {
	t.Helper()
	ga, pod := placeAllocationPod(t, name, nil)
	ending := waitForPodAsked(t, ga, pod.UID)
	got := waitForAssignment(t, ga, "waiting for the node", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved)
		return c != nil && c.Status == metav1.ConditionFalse && strings.Contains(c.Message, "ends the preparation")
	})
	if got.Status.Phase != v1alpha1.PhasePending || got.Status.Device != "" || got.Status.ReservedAt != nil {
		t.Fatalf("Reserved before the allocation pod is gone: %s", describe(got))
	}
	return got, ending
}

func TestReservedOnceTheAllocationPodIsGone(t *testing.T) {
	ga, pod := preparing(t, "handover")
	nextSecond()
	gone := time.Now().Truncate(time.Second)
	letPodGo(t, pod)
	got := waitForAssignment(t, ga, "Reserved without consumers", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Device != "" && len(g.Status.Consumers) == 0
	})
	start := transition(t, got, v1alpha1.ConditionReserved)
	if start.Before(gone) {
		t.Errorf("Reserved since %s, before the pod was gone at %s", start, gone)
	}
	if testReconciler.teamPublisher.Settings().DurationFromReserved && (got.Status.ReservedAt == nil || !got.Status.ReservedAt.Time.Equal(start)) {
		t.Errorf("reservedAt %v, want %s", got.Status.ReservedAt, start)
	}
	if n := countEvents(t, ga, corev1.EventTypeNormal, eventReserved); n > 1 {
		t.Errorf("%d events %s, want one", n, eventReserved)
	}
}

func TestReservedAtOnceBesideAUsersPod(t *testing.T) {
	user := consumerPod("", "first", "")
	ga, pod := placeAllocationPod(t, "handover-user", user)
	waitForAssignment(t, ga, "Reserved with the user's pod alone", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && slices.Equal(g.Status.Consumers, []string{user.Name})
	})
	var now corev1.Pod
	if err := k8sClient.Get(testCtx(t), podKey(ga), &now); err != nil || now.DeletionTimestamp != nil {
		t.Fatalf("the allocation pod beside a user's pod that does not run yet: %v, deleted at %v", err, now.DeletionTimestamp)
	}
	user.Status.Phase = corev1.PodRunning
	if err := k8sClient.Status().Update(testCtx(t), user); err != nil {
		t.Fatal(err)
	}
	letPodGo(t, waitForPodAsked(t, ga, pod.UID))
}

// TestEndsWhilePreparing: a release, a deleted claim and a lost allocation do
// not wait for the reservation to be Reserved.
func TestEndsWhilePreparing(t *testing.T) {
	t.Run("release", func(t *testing.T) {
		ga, pod := preparing(t, "handover-release")
		if err := k8sClient.Delete(testCtx(t), ga.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		letPodGo(t, pod)
		waitForAssignmentGone(t, ga)
	})
	t.Run("claim deleted", func(t *testing.T) {
		ga, pod := preparing(t, "handover-claim")
		claim, err := getClaim(testCtx(t), ga)
		if err != nil {
			t.Fatal(err)
		}
		if err := k8sClient.Delete(testCtx(t), claim); err != nil {
			t.Fatal(err)
		}
		letPodGo(t, pod)
		eventually(t, waitTimeout, "another claim", func(ctx context.Context) (bool, string) {
			c, err := getClaim(ctx, ga)
			return err == nil && c.UID != claim.UID, fmt.Sprint(err)
		})
	})
	t.Run("allocation lost", func(t *testing.T) {
		ga, pod := preparing(t, "handover-lost")
		updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) { c.Status.Allocation, c.Status.ReservedFor = nil, nil })
		letPodGo(t, pod)
		wantAnotherPod(t, ga, pod.UID)
	})
}

// TestLossBesideAllocationPod: once Reserved with the allocation pod still
// there, a deleted claim or a lost allocation ends that pod at once.
func TestLossBesideAllocationPod(t *testing.T) {
	for name, lose := range map[string]func(*testing.T, *v1alpha1.GPUReservation){
		"claim deleted": func(t *testing.T, ga *v1alpha1.GPUReservation) {
			// As on a cluster, the finalizer keeps the claim while it is used.
			updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, resourcev1.Finalizer) })
			claim, err := getClaim(testCtx(t), ga)
			if err != nil {
				t.Fatal(err)
			}
			if err := k8sClient.Delete(testCtx(t), claim); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.RemoveFinalizer(c, resourcev1.Finalizer) })
			})
		},
		"allocation lost": func(t *testing.T, ga *v1alpha1.GPUReservation) {
			updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) { c.Status.Allocation, c.Status.ReservedFor = nil, nil })
		},
	} {
		t.Run(name, func(t *testing.T) {
			ga, pod := placeAllocationPod(t, "handover-loss", consumerPod("", "first", ""))
			waitForAssignment(t, ga, "Reserved", func(g *v1alpha1.GPUReservation) bool { return g.Status.Phase == v1alpha1.PhaseReserved })
			lose(t, ga)
			letPodGo(t, waitForPodAsked(t, ga, pod.UID))
			if name == "allocation lost" {
				wantAnotherPod(t, ga, pod.UID)
			}
		})
	}
}

// wantAnotherPod waits for an allocation pod other than uid.
func wantAnotherPod(t *testing.T, ga *v1alpha1.GPUReservation, uid types.UID) {
	t.Helper()
	eventually(t, waitTimeout, "another allocation pod", func(ctx context.Context) (bool, string) {
		var next corev1.Pod
		err := k8sClient.Get(ctx, podKey(ga), &next)
		return err == nil && next.UID != uid, fmt.Sprint(err)
	})
}
