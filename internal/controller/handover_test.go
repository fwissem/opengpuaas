package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// handoverCluster is a memCluster that takes the deletes of pods, on the
// version they name, counts the reads of pods, and can fail that of one pod
// or, with the name of a list, that of the list.
type handoverCluster struct {
	*memCluster
	deleted *[]string
	unread  *string
	reads   *int
}

func (handoverCluster) Status() client.SubResourceWriter { return stubStatus{} }

func (c handoverCluster) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, pod := obj.(*corev1.Pod); pod {
		*c.reads++
		if key.Name == *c.unread {
			return errors.New("no answer")
		}
	}
	return c.memCluster.Get(ctx, key, obj, opts...)
}

func (c handoverCluster) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	partial, ok := list.(*metav1.PartialObjectMetadataList)
	if !ok || partial.Kind != "PodList" {
		return c.memCluster.List(ctx, list, opts...)
	}
	if *c.unread == partial.Kind {
		return errors.New("no answer")
	}
	asked := (&client.ListOptions{}).ApplyOptions(opts)
	var pods corev1.PodList
	if err := c.memCluster.List(ctx, &pods); err != nil {
		return err
	}
	for _, p := range pods.Items {
		if p.Namespace == asked.Namespace && asked.FieldSelector.Matches(fields.Set{"spec.nodeName": p.Spec.NodeName, "status.phase": string(p.Status.Phase)}) {
			partial.Items = append(partial.Items, metav1.PartialObjectMetadata{ObjectMeta: p.ObjectMeta})
		}
	}
	return nil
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
	switch {
	case now.Spec.NodeName != "": // the kubelet ends it
	case len(now.Finalizers) == 0:
		c.drop(obj)
	case now.DeletionTimestamp.IsZero():
		now.DeletionTimestamp = ptr.To(metav1.Now())
		c.put(&now)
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
	h := &handover{ga: ga, live: handoverCluster{&memCluster{}, &[]string{}, ptr.To(""), new(int)}}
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
	h.ga.ResourceVersion = h.live.objs[memKey(ga)].GetResourceVersion()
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

// wholeCards makes the reservation one of n whole cards.
func (h *handover) wholeCards(n int32) {
	h.ga.Spec.Memory, h.ga.Spec.Cards = nil, &n
	h.claim.Annotations = map[string]string{AnnotationCardMemory: "80Gi"}
	results := &h.claim.Status.Allocation.Devices.Results
	for i := int32(len(*results)); i < n; i++ {
		next := (*results)[0]
		next.Device = fmt.Sprintf("gpu-%d", i)
		*results = append(*results, next)
	}
	h.live.put(h.claim)
}

// heldUnbound makes the allocation pod one that never had a node and that a
// finalizer keeps once it is deleted; the claim's devices are on node-1.
func (h *handover) heldUnbound() {
	h.pod.Spec.NodeName, h.pod.Finalizers = "", []string{"example.com/keep"}
	memory := cmp.Or(h.claim.Annotations[AnnotationCardMemory], "20Gi")
	var devices []resourcev1.Device
	for _, res := range h.claim.Status.Allocation.Devices.Results {
		devices = append(devices, resourcev1.Device{Name: res.Device, Capacity: map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{
			"memory": {Value: resource.MustParse(memory)}}})
	}
	h.live.put(h.pod, &resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: "slice"}, Spec: resourcev1.ResourceSliceSpec{Driver: "gpu.example.com",
		NodeName: ptr.To("node-1"), Pool: resourcev1.ResourcePool{Name: "node-1", ResourceSliceCount: 1}, Devices: devices}})
}

// deletedPod tells that the allocation pod was deleted.
func (h *handover) deletedPod() bool { return slices.Contains(*h.live.deleted, h.pod.Name) }

// user adds a user's pod to the claim, as the scheduler does.
func (h *handover) user(phase corev1.PodPhase, change ...func(*corev1.Pod)) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "user", Namespace: h.ga.Namespace, UID: "user-uid"},
		Spec:   corev1.PodSpec{NodeName: "node-1", ResourceClaims: []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(h.claim.Name)}}},
		Status: corev1.PodStatus{Phase: phase}}
	if n := len(h.claim.Status.ReservedFor); n > 2 {
		pod.Name = fmt.Sprintf("user-%d", n-1)
		pod.UID = types.UID(pod.Name + "-uid")
	}
	h.claim.Status.ReservedFor = append(h.claim.Status.ReservedFor, podEntry(pod.Name, pod.UID))
	for _, f := range change {
		f(pod)
	}
	h.live.put(pod, h.claim)
}

// Changes of a user's pod that make its entry worth nothing, and unbound.
func terminating(p *corev1.Pod)   { p.DeletionTimestamp = ptr.To(metav1.Now()) }
func onAnotherNode(p *corev1.Pod) { p.Spec.NodeName = "node-2" }
func withoutClaim(p *corev1.Pod)  { p.Spec.ResourceClaims = nil }
func anotherUID(p *corev1.Pod)    { p.UID = "other" }
func unbound(p *corev1.Pod)       { p.Spec.NodeName = "" }

// users adds n user's pods.
func (h *handover) users(n int, phase corev1.PodPhase, change ...func(*corev1.Pod)) {
	for range n {
		h.user(phase, change...)
	}
}

// oldClaim makes setup's change known to the API server only.
func oldClaim(setup func(*handover)) func(*handover) {
	return func(h *handover) {
		old := h.claim.DeepCopy()
		setup(h)
		h.claim = old
	}
}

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
		"a user's pod has no node yet": {func(h *handover) { h.user(corev1.PodPending, unbound) }, reserved, false},
		"another pod under its name":   {func(h *handover) { h.user(corev1.PodPending, anotherUID) }, waits, true},
		"it does not name the claim":   {func(h *handover) { h.user(corev1.PodPending, withoutClaim) }, waits, true},
		"it is on another node":        {func(h *handover) { h.user(corev1.PodPending, onAnotherNode) }, waits, true},
		"it is ending":                 {func(h *handover) { h.user(corev1.PodRunning, terminating) }, waits, true},
		"none counts but one": {func(h *handover) {
			h.user(corev1.PodRunning, withoutClaim)
			h.user(corev1.PodRunning, onAnotherNode)
			h.user(corev1.PodRunning, terminating)
			h.user(corev1.PodPending)
		}, reserved, false},
		"none counts, one unread": {func(h *handover) {
			h.user(corev1.PodPending)
			h.user(corev1.PodPending, withoutClaim)
			*h.live.unread = "user"
		}, fails, false},
		"many have gone, one waits":  {func(h *handover) { h.users(2*maxPodReads, corev1.PodRunning, anotherUID); h.user(corev1.PodPending) }, reserved, false},
		"many are ending, one waits": {func(h *handover) { h.users(2*maxPodReads, corev1.PodRunning, terminating); h.user(corev1.PodPending) }, reserved, false},
		"many have gone":             {func(h *handover) { h.users(2*maxPodReads, corev1.PodRunning, anotherUID) }, waits, true},
		"many cannot be listed":      {func(h *handover) { h.users(2*maxPodReads, corev1.PodPending); *h.live.unread = "PodList" }, fails, false},
		"more than one look reads":   {func(h *handover) { h.users(maxPodReads+1, corev1.PodPending, withoutClaim) }, fails, false},
		"many keep out one that waits": {func(h *handover) {
			h.users(maxPodReads, corev1.PodPending, withoutClaim)
			h.user(corev1.PodPending)
		}, fails, false}, // a limit: not known, never taken for none
		"it goes and never had a node":          {func(h *handover) { h.pod.Spec.NodeName = ""; h.ending(time.Hour) }, waits, false},
		"no node, kept":                         {func(h *handover) { h.heldUnbound() }, waits, true},
		"no node, kept, a user's pod waits":     {func(h *handover) { h.heldUnbound(); h.user(corev1.PodPending) }, reserved, true},
		"no node, kept, one without a node too": {func(h *handover) { h.heldUnbound(); h.user(corev1.PodPending, unbound) }, reserved, true},
		"no node, kept, a user's pod runs":      {func(h *handover) { h.heldUnbound(); h.user(corev1.PodRunning) }, reserved, true},
		"no node, kept, one on another node":    {func(h *handover) { h.heldUnbound(); h.user(corev1.PodRunning, onAnotherNode) }, waits, true},
		"no node, kept, one without the claim":  {func(h *handover) { h.heldUnbound(); h.user(corev1.PodRunning, withoutClaim) }, waits, true},
		"no node, kept, one ending":             {func(h *handover) { h.heldUnbound(); h.user(corev1.PodRunning, terminating) }, waits, true},
		"no node, kept, one unread":             {func(h *handover) { h.heldUnbound(); h.user(corev1.PodRunning); *h.live.unread = "user" }, fails, true},
		"no node, kept, the device's not known": {func(h *handover) {
			h.heldUnbound()
			h.live.drop(&resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: "slice"}})
			h.user(corev1.PodRunning)
		}, fails, true},
		"a user's pod cannot be read":   {func(h *handover) { h.user(corev1.PodRunning); *h.live.unread = "user" }, fails, false},
		"one unread, one waits":         {func(h *handover) { h.user(corev1.PodRunning); h.user(corev1.PodPending); *h.live.unread = "user" }, reserved, false},
		"the allocation pod unread":     {func(h *handover) { *h.live.unread = h.pod.Name }, fails, false},
		"the copy of the claim is old":  {oldClaim(func(h *handover) { h.user(corev1.PodPending) }), reserved, false},
		"the claim lost its allocation": {oldClaim(func(h *handover) { h.claim.Status.Allocation = nil; h.live.put(h.claim) }), fails, false},
		"another claim under its name":  {oldClaim(func(h *handover) { h.claim.UID = "other"; h.live.put(h.claim) }), fails, false},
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
		}, waits, true},
		"its end has come": {func(h *handover) { h.ga.Status.ExpiresAt = ptr.To(metav1.NewTime(time.Now().Add(-time.Second))) }, reserved, true},
		"its end has come, no node, kept": {func(h *handover) {
			h.heldUnbound()
			h.ga.Status.ExpiresAt = ptr.To(metav1.NewTime(time.Now().Add(-time.Second)))
		}, reserved, true},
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

// TestFirstReservedOfAnOldCopy: a reservation that the API server has in
// another version is not judged, and nothing of it is touched.
func TestFirstReservedOfAnOldCopy(t *testing.T) {
	for name, change := range map[string]func(*v1alpha1.GPUReservation){
		"changed":          func(ga *v1alpha1.GPUReservation) { ga.Generation++ },
		"released":         func(ga *v1alpha1.GPUReservation) { ga.DeletionTimestamp = ptr.To(metav1.Now()) },
		"made again":       func(ga *v1alpha1.GPUReservation) { ga.UID = "second" },
		"Reserved already": func(ga *v1alpha1.GPUReservation) { ga.Status.Conditions[0].Status = metav1.ConditionTrue },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHandover()
			now := h.ga.DeepCopy()
			change(now)
			h.live.put(now)
			again, err := h.reserve(t.Context(), h.ga, h.claim)
			if err != nil || again != conflictRequeue || h.ga.Status.Phase != v1alpha1.PhasePending || h.deletedPod() {
				t.Errorf("%v, again in %v, phase %s, allocation pod deleted %v; want another look only", err, again, h.ga.Status.Phase, h.deletedPod())
			}
		})
	}
}

// lostPrune is a cluster where another writer changes the claim just before the
// controller's prune, which is refused.
type lostPrune struct {
	handoverCluster
	deleting func() // what else happens as the allocation pod goes
}

func (c lostPrune) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	err := c.handoverCluster.Delete(ctx, obj, opts...)
	c.deleting()
	return err
}

func (lostPrune) Status() client.SubResourceWriter { return refusedStatus{} }

type refusedStatus struct{ client.SubResourceWriter }

func (refusedStatus) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
	return apierrors.NewInvalid(schema.GroupKind{}, obj.GetName(), nil)
}

// TestFirstReservedLostPrune: an allocation pod without a node is gone in the
// look that makes the reservation Reserved. It is no consumer, also when its
// entry could not be pruned; another pod under its name is one.
func TestFirstReservedLostPrune(t *testing.T) {
	entryGone := func(h *handover) {
		now := h.claim.DeepCopy()
		now.Status.ReservedFor = now.Status.ReservedFor[1:]
		h.live.put(now)
	}
	// second is another pod under the allocation pod's name, on its node and in the claim.
	second := func(h *handover, change func(*corev1.Pod)) func(*handover) {
		pod := h.pod.DeepCopy()
		pod.UID, pod.Spec.NodeName = "second", "node-1"
		change(pod)
		h.claim.Status.ReservedFor = append(h.claim.Status.ReservedFor, podEntry(pod.Name, pod.UID))
		h.live.put(h.claim)
		return func(h *handover) { h.live.put(pod) }
	}
	for name, tc := range map[string]struct {
		setup func(*handover) (deleting func(*handover))
		want  []string
	}{
		"the prune is refused":                {func(*handover) func(*handover) { return func(*handover) {} }, nil},
		"the entry has gone before the prune": {func(*handover) func(*handover) { return entryGone }, nil},
		"a user's pod waits": {func(h *handover) func(*handover) {
			h.user(corev1.PodPending)
			return func(*handover) {}
		}, []string{"user"}},
		"a stranger's pod takes its name": {func(h *handover) func(*handover) {
			return second(h, func(p *corev1.Pod) { p.Labels, p.OwnerReferences = nil, nil })
		}, []string{AllocationPodName("r")}},
		"one without the label takes its name": {func(h *handover) func(*handover) {
			h.user(corev1.PodPending)
			return second(h, func(p *corev1.Pod) {
				p.Labels = nil
				p.Spec.TerminationGracePeriodSeconds, p.Spec.ActiveDeadlineSeconds = ptr.To[int64](1), ptr.To(allocationPodDeadline)
				p.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(h.claim.Name)}}
			})
		}, []string{AllocationPodName("r"), "user"}},
		"another allocation pod takes its place": {func(h *handover) func(*handover) {
			h.user(corev1.PodPending)
			return second(h, func(*corev1.Pod) {})
		}, []string{"user"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHandover()
			h.pod.Spec.NodeName = ""
			h.live.put(h.pod)
			deleting := tc.setup(h)
			c := lostPrune{h.live, func() { deleting(h) }}
			h.client, h.apiReader = c, c
			if _, err := h.reserve(t.Context(), h.ga, h.claim); err != nil {
				t.Fatal(err)
			}
			if h.ga.Status.Phase != v1alpha1.PhaseReserved || !h.deletedPod() || !slices.Equal(h.ga.Status.Consumers, tc.want) {
				t.Errorf("phase %s, allocation pod deleted %v, consumers %v; want Reserved, true, %v", h.ga.Status.Phase, h.deletedPod(), h.ga.Status.Consumers, tc.want)
			}
		})
	}
}

// TestClaimUsersReads: what one look costs, whatever the claim lists.
func TestClaimUsersReads(t *testing.T) {
	for name, change := range map[string]func(*corev1.Pod){"gone": anotherUID, "no claim": withoutClaim} {
		h := newHandover()
		h.users(100, corev1.PodPending, change)
		if _, _, _ = h.claimUsers(t.Context(), h.claim, h.pod); *h.live.reads > maxPodReads {
			t.Errorf("%s: %d pods read, want at most %d", name, *h.live.reads, maxPodReads)
		}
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
		"it waits":                   {late, func(h *handover) { h.user(corev1.PodPending) }, false},
		"it waits for too long":      {allocationHoldMax, func(h *handover) { h.user(corev1.PodPending) }, true},
		"it runs":                    {0, func(h *handover) { h.user(corev1.PodRunning) }, true},
		"it has no node yet":         {late, func(h *handover) { h.user(corev1.PodPending, unbound) }, false},
		"it is ending":               {0, func(h *handover) { h.user(corev1.PodRunning, terminating) }, true},
		"it is on another node":      {0, func(h *handover) { h.user(corev1.PodRunning, onAnotherNode) }, true},
		"it does not name the claim": {0, func(h *handover) { h.user(corev1.PodRunning, withoutClaim) }, true},
		"another pod under its name": {0, func(h *handover) { h.user(corev1.PodRunning, anotherUID) }, true},
		"it failed before it ran":    {0, func(h *handover) { h.user(corev1.PodFailed) }, true},
		"it has gone":                {0, func(*handover) {}, true},
		"it has gone, its entry not": {0, func(h *handover) {
			h.user(corev1.PodPending)
			h.live.drop(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "user", Namespace: h.ga.Namespace}})
		}, true},
		"another took its place":     {late, func(h *handover) { h.user(corev1.PodPending, anotherUID); h.user(corev1.PodPending) }, false},
		"one waits, one runs":        {0, func(h *handover) { h.user(corev1.PodPending); h.user(corev1.PodRunning) }, true},
		"many have gone, one waits":  {late, func(h *handover) { h.users(2*maxPodReads, corev1.PodRunning, anotherUID); h.user(corev1.PodPending) }, false},
		"many have gone, one runs":   {0, func(h *handover) { h.users(2*maxPodReads, corev1.PodRunning, anotherUID); h.user(corev1.PodRunning) }, true},
		"many cannot be listed":      {late, func(h *handover) { h.users(2*maxPodReads, corev1.PodRunning); *h.live.unread = "PodList" }, false},
		"it cannot be read":          {late, func(h *handover) { h.user(corev1.PodRunning); *h.live.unread = "user" }, false},
		"not read for too long":      {allocationHoldMax, func(h *handover) { h.user(corev1.PodRunning); *h.live.unread = "user" }, true},
		"it came, the copy is old":   {0, oldClaim(func(h *handover) { h.user(corev1.PodPending) }), false},
		"it runs, the copy is old":   {0, oldClaim(func(h *handover) { h.user(corev1.PodRunning) }), true},
		"the claim has gone":         {late, func(h *handover) { h.live.drop(h.claim) }, false},
		"the claim is another":       {late, oldClaim(func(h *handover) { h.claim.UID = "other"; h.live.put(h.claim) }), false},
		"the claim has lost its GPU": {late, oldClaim(func(h *handover) { h.claim.Status.Allocation = nil; h.live.put(h.claim) }), false},
		"the claim lost our entry":   {late, oldClaim(func(h *handover) { h.claim.Status.ReservedFor = nil; h.live.put(h.claim) }), false},
		"the allocation pod failed":  {0, func(h *handover) { h.pod.Status.Phase = corev1.PodFailed; h.live.put(h.pod) }, true},
		"it never had a node, kept":  {0, func(h *handover) { h.heldUnbound() }, true},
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

// TestFirstReservedOnce: whatever the number of passes before and after, also
// of other controllers, there is one start: of the bill, of the duration, of
// the event. By both dates a duration can count from, alone and beside a
// user's pod that leaves before it ran; of a slice (no cards), of one whole
// card and of two, which have one bill together. The bill is the record that
// the controller's own billing writes, in a store in memory.
func TestFirstReservedOnce(t *testing.T) {
	for _, cards := range []int32{0, 1, 2} {
		for _, fromReserved := range []bool{true, false} {
			for _, way := range []string{"alone", "beside a user's pod", "no node, kept"} {
				t.Run(fmt.Sprintf("cards %d, from Reserved %v, %s", cards, fromReserved, way), func(t *testing.T) {
					firstReservedOnce(t, cards, fromReserved, way)
				})
			}
		}
	}
}

func firstReservedOnce(t *testing.T, cards int32, fromReserved bool, way string) {
	beside := way == "beside a user's pod"
	h := newHandover()
	if cards > 0 {
		h.wholeCards(cards)
	}
	store := &billing.Memory{}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: h.ga.Namespace, Labels: map[string]string{teams.DefaultTeamKey: "red"}}}
	h.ga.Spec.Duration = &metav1.Duration{Duration: 30 * time.Second}
	h.ga.CreationTimestamp = metav1.NewTime(time.Now().Add(-20 * time.Second))
	fromCreation := metav1.NewTime(time.Now().Add(10 * time.Second))
	h.ga.Status.ExpiresAt = fromCreation.DeepCopy()
	var told []string
	pass := func() {
		t.Helper()
		h.restart()
		h.teamPublisher.settings.Store(&Settings{DurationFromReserved: fromReserved, Keys: teams.Keys{Team: teams.DefaultTeamKey}})
		h.sizesPublisher, h.billing = &SizesPublisher{}, &atomic.Pointer[billingBackend]{}
		h.billing.Store(&billingBackend{store: store, ledger: &billing.Ledger{}})
		orig := h.ga.DeepCopy()
		if _, err := h.reserve(t.Context(), h.ga, h.claim); err != nil {
			t.Fatal(err)
		}
		h.startDuration(orig, h.ga, time.Hour, nil, nil)
		if _, err := h.bill(t.Context(), h.ga, ns); err != nil {
			t.Fatal(err)
		}
		told = append(told, events(h.recorder.(*record.FakeRecorder))...)
	}
	if beside {
		h.user(corev1.PodPending)
	} else {
		if way == "no node, kept" {
			h.heldUnbound()
		}
		pass()
		h.ending(0)
		pass()
		pass()
		held, _, _ := billedHold(h.ga)
		_, recorded, _ := store.Get(t.Context(), h.ga.UID)
		if held || recorded || heldDevice(h.ga) || len(h.ga.Status.CardStates) != 0 || h.ga.Status.ReservedAt != nil || len(told) != 0 {
			t.Fatalf("before the pod is gone: billed %v, recorded %v, status %+v, events %q", held, recorded, h.ga.Status, told)
		}
		h.live.drop(h.pod)
	}
	pass()
	start := h.ga.Status.Conditions[0].LastTransitionTime
	if beside {
		pass()
		if h.deletedPod() {
			t.Error("the allocation pod went before the user's pod ran or left")
		}
		h.live.drop(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "user", Namespace: h.ga.Namespace}})
		pass()
		if !h.deletedPod() {
			t.Error("the allocation pod stays alone")
		}
		h.ending(0)
		pass()
		h.live.drop(h.pod)
	}
	pass()
	want, starts := fromCreation.Time, 0
	if fromReserved {
		want, starts = toSecond(start.Add(30*time.Second)), 1
		if at := h.ga.Status.ReservedAt; at == nil || !at.Equal(&start) {
			t.Errorf("reservedAt %v, want %v", at, start)
		}
	}
	if !h.ga.Status.ExpiresAt.Time.Equal(want) {
		t.Errorf("expires %v, want %v", h.ga.Status.ExpiresAt, want)
	}
	if held, since, _ := billedHold(h.ga); !held || !since.Equal(&start) || time.Since(start.Time) > time.Minute || len(h.ga.Status.PendingCloses) != 0 {
		t.Errorf("billed %v since %v, closes %v; want one bill since %v", held, since, h.ga.Status.PendingCloses, start)
	}
	rec, _, err := store.Get(t.Context(), h.ga.UID)
	if err != nil || rec.Cards != cards || len(rec.Intervals) != 1 || !rec.HoldOpen(start.Time) {
		t.Errorf("billing record %+v, %v; want one open interval of %d cards since %v", rec, err, cards, start)
	}
	if h.ga.Status.Device != "gpu-0" || len(h.ga.Status.Devices) != int(cards) {
		t.Errorf("device %q, devices %q, want %d cards", h.ga.Status.Device, h.ga.Status.Devices, cards)
	}
	for reason, want := range map[string]int{eventReserved: 1, eventDurationStarted: starts} {
		if n := len(slices.DeleteFunc(slices.Clone(told), func(e string) bool { return !strings.HasPrefix(e, "Normal "+reason+" ") })); n != want {
			t.Errorf("%d events %s in %q, want %d", n, reason, told, want)
		}
	}
}

// TestReleaseBesideAllocationPod: a release, also a reclaim, removes the
// allocation pod at once, whatever it waited for.
func TestReleaseBesideAllocationPod(t *testing.T) {
	for _, state := range []string{"waiting", "waiting, no node", "held"} {
		for _, reclaim := range []bool{false, true} {
			h := newHandover()
			held := state == "held"
			switch state {
			case "held":
				h.held(0)
				h.user(corev1.PodPending)
			case "waiting, no node":
				h.heldUnbound()
				if _, err := h.reserve(t.Context(), h.ga, h.claim); err != nil || h.ga.Status.Phase != v1alpha1.PhasePending {
					t.Errorf("%v, phase %s, want Pending", err, h.ga.Status.Phase)
				}
			}
			if reclaim {
				h.ga.Annotations = map[string]string{v1alpha1.AnnotationReclaim: fmt.Sprintf(`{"at":%q,"reason":"needed"}`, time.Now().UTC().Format(time.RFC3339))}
			}
			h.ga.DeletionTimestamp = ptr.To(metav1.Now())
			if _, done, err := h.release(t.Context(), h.ga); err != nil || done || !h.deletedPod() || reclaimApplied(h.ga) != reclaim {
				t.Errorf("%s, reclaim %v: %v, done %v, allocation pod deleted %v", state, reclaim, err, done, h.deletedPod())
			}
			if billed, _, _ := billedHold(h.ga); billed && !held {
				t.Error("a release before Reserved is billed")
			}
		}
	}
}

// TestPreparationLate: a node that does not let the pod go is told once, never
// taken for ready.
func TestPreparationLate(t *testing.T) {
	for _, node := range []string{"node-1", ""} {
		t.Run("node "+node, func(t *testing.T) { preparationLate(t, node) })
	}
}

func preparationLate(t *testing.T, node string) {
	h := newHandover()
	h.pod.Spec.NodeName = node
	named := cmp.Or(node, h.pod.Name)
	var told []string
	for _, ago := range []time.Duration{preparingLate - 5*time.Second, preparingLate, time.Hour} {
		h.ending(ago)
		h.restart()
		if _, err := h.reserve(t.Context(), h.ga, h.claim); err != nil || h.ga.Status.Phase != v1alpha1.PhasePending {
			t.Fatalf("after %v: %v, phase %s, want Pending", ago, err, h.ga.Status.Phase)
		}
		if msg := h.ga.Status.Conditions[0].Message; strings.Contains(msg, named) != (ago >= preparingLate) || strings.Contains(msg, "  ") {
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

// bindAllocationPod plays the scheduler: the pod gets a node, so its delete
// waits for the kubelet (letPodGo).
func bindAllocationPod(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	if err := k8sClient.SubResource("binding").Create(testCtx(t), pod,
		&corev1.Binding{Target: corev1.ObjectReference{Kind: "Node", Name: "envtest-node"}}); err != nil {
		t.Fatalf("bind the allocation pod: %v", err)
	}
}

// placeAllocationPod plays the scheduler: the claim allocated, and its
// allocation pod on a node. first, when set, is a user's pod that has the claim
// too.
func placeAllocationPod(t *testing.T, name string, first *corev1.Pod) (*v1alpha1.GPUReservation, *corev1.Pod) {
	t.Helper()
	ga := createAssignment(t, newNamespace(t, true), name, time.Hour)
	pod := waitForPod(t, ga)
	bindAllocationPod(t, pod)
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
		return c != nil && c.Status == metav1.ConditionFalse && strings.Contains(c.Message, "the preparation ends")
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

// TestNotReservedWhileAFinalizerKeepsTheAllocationPod: one that never had a
// node is gone only when the API server has it no more; it counts in a quota of
// pods until then.
func TestNotReservedWhileAFinalizerKeepsTheAllocationPod(t *testing.T) {
	const keep = "example.com/keep"
	ga := createAssignment(t, newNamespace(t, true), "handover-kept", time.Hour)
	pod := waitForPod(t, ga)
	setFinalizers(t, pod, keep)
	allocate(t, ga, pod)
	waitForPodAsked(t, ga, pod.UID)
	got := waitForAssignment(t, ga, "waiting for the pod", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved)
		return c != nil && strings.Contains(c.Message, "the preparation ends")
	})
	if got.Status.Phase != v1alpha1.PhasePending || got.Status.Device != "" || got.Status.ReservedAt != nil {
		t.Errorf("Reserved before the allocation pod is gone: %s", describe(got))
	}
	setFinalizers(t, pod)
	waitForAssignment(t, ga, "Reserved", func(g *v1alpha1.GPUReservation) bool { return g.Status.Phase == v1alpha1.PhaseReserved })
}

// setFinalizers writes the finalizers of an allocation pod.
func setFinalizers(t *testing.T, pod *corev1.Pod, finalizers ...string) {
	t.Helper()
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"finalizers": finalizers}})
	if err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Patch(testCtx(t), pod, client.RawPatch(types.MergePatchType, patch)); err != nil {
		t.Fatal(err)
	}
}

// TestFirstPodFitsTheQuotaOnceReserved: in a namespace that may have one pod,
// the reservation is not billed while its own allocation pod is that one, and
// once it is Reserved the user's pod fits.
//
// Real: the quota, its admission of every pod and what that adds to
// status.used, the policies, the controller. Stood in for: the quota
// controller, which envtest has not got (countPods writes status.used from the
// pods that the API server has at that moment), the scheduler and the kubelet.
func TestFirstPodFitsTheQuotaOnceReserved(t *testing.T) {
	const pods = corev1.ResourceName("count/pods")
	for _, kept := range []bool{false, true} {
		t.Run(fmt.Sprintf("kept by a finalizer %v", kept), func(t *testing.T) {
			ctx, ns := testCtx(t), newNamespace(t, true)
			one := corev1.ResourceList{pods: resource.MustParse("1")}
			q := createQuota(t, ns, "one-pod", corev1.ResourceQuotaSpec{Hard: one},
				&corev1.ResourceQuotaStatus{Hard: one, Used: corev1.ResourceList{pods: resource.MustParse("0")}})
			user := func() *corev1.Pod { return consumerPod(ns, "first", ClaimName("quota")) }
			// The API server refuses every pod until it has seen that status.
			eventually(t, waitTimeout, "the quota in force", func(ctx context.Context) (bool, string) {
				err := k8sClient.Create(ctx, user(), client.DryRunAll)
				return err == nil, fmt.Sprint(err)
			})
			countPods := func() {
				t.Helper()
				if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
					var list corev1.PodList
					if err := k8sClient.List(ctx, &list, client.InNamespace(ns)); err != nil {
						return err
					}
					if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(q), q); err != nil {
						return err
					}
					q.Status.Used = corev1.ResourceList{pods: *resource.NewQuantity(int64(len(list.Items)), resource.DecimalSI)}
					return k8sClient.Status().Update(ctx, q)
				}); err != nil {
					t.Fatal(err)
				}
			}

			ga := createAssignment(t, ns, "quota", time.Hour)
			pod := waitForPod(t, ga)
			if kept {
				setFinalizers(t, pod, "example.com/keep")
			} else {
				bindAllocationPod(t, pod)
			}
			allocate(t, ga, pod)
			ending := waitForPodAsked(t, ga, pod.UID)
			got := waitForAssignment(t, ga, "waiting for the pod", func(g *v1alpha1.GPUReservation) bool {
				return strings.Contains(reservedMessage(g), "the preparation ends")
			})
			countPods()
			if err := k8sClient.Create(ctx, user()); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "exceeded quota") {
				t.Fatalf("a pod beside the allocation pod: %v, want it over the quota", err)
			}
			if held, _, _ := billedHold(got); held || got.Status.Phase != v1alpha1.PhasePending || got.Status.ReservedAt != nil || heldDevice(got) {
				t.Errorf("billed while no user's pod fits: %s", describe(got))
			}

			if kept {
				setFinalizers(t, pod)
			} else {
				letPodGo(t, ending)
			}
			waitForAssignment(t, ga, "Reserved", func(g *v1alpha1.GPUReservation) bool { return g.Status.Phase == v1alpha1.PhaseReserved })
			countPods() // once: an allocation pod still there would keep the quota used
			eventually(t, waitTimeout, "the user's pod admitted", func(ctx context.Context) (bool, string) {
				err := k8sClient.Create(ctx, user()) // the API server's copy of the quota may be older
				return err == nil, fmt.Sprint(err)
			})
		})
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

// TestLastPodLeavesBeforeItRan: the allocation pod does not stay alone on a
// reservation that is billed.
func TestLastPodLeavesBeforeItRan(t *testing.T) {
	user := consumerPod("", "first", "")
	ga, pod := placeAllocationPod(t, "handover-left", user)
	before := waitForAssignment(t, ga, "Reserved", func(g *v1alpha1.GPUReservation) bool { return g.Status.Phase == v1alpha1.PhaseReserved })
	if err := k8sClient.Delete(testCtx(t), user, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	letPodGo(t, waitForPodAsked(t, ga, pod.UID))
	after := waitForAssignment(t, ga, "Reserved without consumers", func(g *v1alpha1.GPUReservation) bool { return len(g.Status.Consumers) == 0 })
	if after.Status.Phase != v1alpha1.PhaseReserved || !transition(t, after, v1alpha1.ConditionReserved).Equal(transition(t, before, v1alpha1.ConditionReserved)) {
		t.Errorf("the hold started again: %s", describe(after))
	}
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
