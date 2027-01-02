package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// allocationClaimRef is the name of the claim in the allocation pod's spec.
const allocationClaimRef = "gpu"

// allocationPodDeadline bounds how long an allocation pod may run. The
// controller deletes the pod within allocationHoldMax of the reservation; the
// deadline only matters when it fails to, for example while it is down,
// so that a pod that only waits to be stopped, whose eviction the admission
// policies refuse, cannot hold up a node drain for long. A pod past the deadline
// fails, and the controller deletes and recreates a failed allocation pod.
// controller-restrictions-pods requires at most this value.
const allocationPodDeadline int64 = 300

const (
	// allocationHoldMax is how long the allocation pod may stay after Reserved.
	// allocationPodDeadline counts from the pod's own start and can come first.
	allocationHoldMax = 240 * time.Second
	// allocationRecheck is when to look again meanwhile: only allocation pods
	// are watched, so nothing tells that a user's pod runs.
	allocationRecheck = 5 * time.Second
	// preparingLate is after how long an administrator should look at the node.
	preparingLate = time.Minute
)

// handOver removes the allocation pod of a reservation whose claim has its
// entry; before Reserved the caller has read both from the API server. It
// returns the UIDs of the allocation pods it saw, also of one that this look
// ended (its entry can still be in the claim, and is no consumer), when to look
// again, and whether the reservation may be Reserved.
//
// The pod's end can cost a user's pod its device: a kubelet that lets go of the
// only pod of a claim can miss one that starts at that moment (corrected by
// kubernetes/kubernetes pull request 140527). So a reservation is Reserved only
// once the pod is gone, or at once when a user's pod has the claim already: the
// allocation pod then stays until that one runs or none is left, at most
// allocationHoldMax. What cannot be read is neither: not Reserved yet, or the
// pod stays. This mitigates a fault of the platform: the pod can still end
// otherwise. A reservation that has reached its end is not held back.
func (r *GPUReservationReconciler) handOver(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim,
	now time.Time) (uids []types.UID, again time.Duration, ready bool, err error) {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	reserved := c != nil && c.Status == metav1.ConditionTrue
	latest := now
	if !reserved {
		if at, _, _ := r.clock.at(true); at.After(now) { // finish returns the error
			latest = at
		}
	}
	if isExpired(ga, latest) || reserved && now.Sub(c.LastTransitionTime.Time) >= allocationHoldMax {
		uid, err := r.removeAllocationPod(ctx, ga)
		return []types.UID{uid}, 0, true, err
	}
	saw := func(pod *corev1.Pod) {
		if pod != nil && isAllocationPod(pod, ga) {
			uids = append(uids, pod.UID) // else its entry stays with the consumers (removeAllocationPod)
		}
	}
	pod, err := r.allocationPodNow(ctx, ga)
	saw(pod)
	if err == nil && pod != nil && pod.Spec.NodeName == "" && pod.DeletionTimestamp.IsZero() {
		// No kubelet ever had it. One placed since it was read stays.
		if err = r.deletePodAsRead(ctx, pod, "its claim is reserved, and it has no node"); err == nil {
			pod, err = r.allocationPodNow(ctx, ga)
			saw(pod)
		}
	}
	if err != nil || pod == nil {
		return uids, 0, true, err
	}
	if reserved {
		// The copy can miss a pod that has just come.
		claim, err = r.claimNow(ctx, ga, claim)
		if err == nil && (claim == nil || claim.Status.Allocation == nil || reservationIndex(claim.Status.ReservedFor, ga.UID) < 0) {
			err = errors.New("the claim is no longer as the copy has it")
		}
	}
	var live, runs bool
	if err == nil {
		live, runs, err = r.claimUsers(ctx, claim, pod)
	}
	switch {
	case err != nil && !reserved:
		return nil, 0, false, err
	case (err != nil || live && !runs) && !podDone(pod):
		if err != nil {
			logf.FromContext(ctx).Error(err, "not known whether a user's pod has the claim; the allocation pod stays", "pod", pod.Name, "namespace", pod.Namespace)
		}
		return uids, allocationRecheck, true, nil
	}
	if err := r.deleteAllocationPod(ctx, ga, pod); err != nil || reserved || live {
		return uids, 0, true, err
	}
	msg := "the GPU is held for this reservation; the preparation ends in a few seconds"
	if d := pod.DeletionTimestamp; d != nil && now.Sub(d.Time) >= preparingLate {
		where := "node " + pod.Spec.NodeName
		if pod.Spec.NodeName == "" {
			where = "pod " + pod.Name // no node has it: a finalizer keeps it
		}
		msg = fmt.Sprintf("the GPU is held for this reservation, but its preparation has not ended in a minute: an administrator should look at %s", where)
		if c == nil || c.Message != msg {
			r.recorder.Event(ga, corev1.EventTypeWarning, eventPreparationLate, msg)
		}
	}
	r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, msg)
	return uids, shortRequeue, false, nil
}

// allocationPodNow reads the allocation pod from the API server, also one that
// lost its label (selfBoundedPod): nil when there is none. Another pod under
// its name is none.
func (r *GPUReservationReconciler) allocationPodNow(ctx context.Context, ga *v1alpha1.GPUReservation) (*corev1.Pod, error) {
	var pod corev1.Pod
	if err := r.apiReader.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: AllocationPodName(ga.Name)}, &pod); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !isAllocationPod(&pod, ga) && !selfBoundedPod(&pod, ga) {
		return nil, nil
	}
	return &pod, nil
}

// claimUsers tells, from the API server, whether a user's pod has the claim or
// is about to start with it, and whether one runs. A pod that is ending, does
// not name the claim or is on another node than the allocation pod (without
// one: than the claim's device) is none. An error: not known. It reads at most maxPodReads pods;
// of more entries, one metadata list first drops those whose pod has gone, has
// ended or is ending.
func (r *GPUReservationReconciler) claimUsers(ctx context.Context, claim *resourcev1.ResourceClaim, alloc *corev1.Pod) (live, runs bool, err error) {
	refs := podConsumers(claim.Status.ReservedFor, alloc.UID)
	if len(refs) > maxPodReads {
		there, err := r.listPods(ctx, claim.Namespace, notEndedSelector)
		if err != nil {
			return false, false, err
		}
		refs = slices.DeleteFunc(refs, func(ref resourcev1.ResourceClaimConsumerReference) bool {
			p := there[ref.Name]
			return p.UID != ref.UID || !p.DeletionTimestamp.IsZero()
		})
	}
	node := alloc.Spec.NodeName
	if results := claim.Status.Allocation.Devices.Results; node == "" && len(results) > 0 {
		var all resourcev1.ResourceSliceList
		if err := r.client.List(ctx, &all); err != nil {
			return false, false, fmt.Errorf("list resource slices: %w", err)
		}
		node = nodeOf(all.Items, results[0], claim.Status.Allocation)
	}
	var unread error
	for i, ref := range refs {
		if i == maxPodReads {
			unread = fmt.Errorf("claim %s lists more than %d pods", claim.Name, maxPodReads)
			break
		}
		var pod corev1.Pod
		err := r.apiReader.Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: ref.Name}, &pod)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			unread = fmt.Errorf("get pod %s: %w", ref.Name, err)
		case pod.UID != ref.UID || podDone(&pod) || !pod.DeletionTimestamp.IsZero() || !podUsesClaim(&pod, claim.Name):
		case pod.Spec.NodeName == "":
			live = true
		case node == "":
			unread = fmt.Errorf("the node of claim %s is not known", claim.Name)
		case pod.Spec.NodeName != node:
		case pod.Status.Phase == corev1.PodRunning:
			return true, true, nil
		default:
			live = true
		}
	}
	if live {
		unread = nil // one is enough
	}
	return live, false, unread
}

// buildAllocationPod returns the allocation pod of an assignment, without
// owner reference. It lists the claim in spec.resourceClaims only: no
// container gets the device (phase 0, check 11), the pod only makes the
// scheduler allocate the claim. Each of tolerationKeys becomes a toleration
// with operator Exists, no value and no effect, which tolerates every
// effect of that taint key: the claim's device is on one node, and a GPU
// node is often tainted. controller-restrictions-pods admits exactly this
// shape for the keys it lists. The container runs /usr/local/bin/hold of the
// project image (cmd/hold), which blocks until SIGTERM: the image has no
// shell and no sleep.
func buildAllocationPod(ga *v1alpha1.GPUReservation, claimName, image string, tolerationKeys []string) *corev1.Pod {
	podLabels := objectLabels(ga)
	podLabels[LabelRole] = RoleAllocation
	var tolerations []corev1.Toleration
	for _, k := range tolerationKeys {
		tolerations = append(tolerations, corev1.Toleration{Key: k, Operator: corev1.TolerationOpExists})
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      AllocationPodName(ga.Name),
			Namespace: ga.Namespace,
			Labels:    podLabels,
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			TerminationGracePeriodSeconds: ptr.To[int64](1),
			ActiveDeadlineSeconds:         ptr.To(allocationPodDeadline),
			AutomountServiceAccountToken:  ptr.To(false),
			EnableServiceLinks:            ptr.To(false),
			Tolerations:                   tolerations,
			ResourceClaims: []corev1.PodResourceClaim{{
				Name:              allocationClaimRef,
				ResourceClaimName: ptr.To(claimName),
			}},
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   ptr.To(true),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:    "alloc",
				Image:   image,
				Command: []string{"/usr/local/bin/hold"},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("5m"),
						corev1.ResourceMemory: resource.MustParse("8Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("50m"),
						corev1.ResourceMemory: resource.MustParse("32Mi"),
					},
				},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
					RunAsNonRoot:             ptr.To(true),
					ReadOnlyRootFilesystem:   ptr.To(true),
					SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
			}},
		},
	}
}

// unschedulable reports whether the allocation pod has failed, or has been
// unschedulable for at least after. It returns the message to show and, when
// the pod is unschedulable but not yet for long enough, how long to wait
// before checking again.
func unschedulable(pod *corev1.Pod, now time.Time, after time.Duration) (msg string, recheck time.Duration) {
	if pod.Status.Phase == corev1.PodFailed {
		reason := pod.Status.Message
		if reason == "" {
			reason = pod.Status.Reason
		}
		return fmt.Sprintf("allocation pod %s failed: %s", pod.Name, reason), 0
	}
	if pod.Status.Phase != corev1.PodPending && pod.Status.Phase != "" {
		return "", 0
	}
	for _, c := range pod.Status.Conditions {
		if c.Type != corev1.PodScheduled || c.Status != corev1.ConditionFalse || c.Reason != corev1.PodReasonUnschedulable {
			continue
		}
		since := c.LastTransitionTime.Time
		if since.IsZero() {
			since = pod.CreationTimestamp.Time
		}
		if wait := since.Add(after).Sub(now); wait > 0 {
			return "", wait
		}
		return fmt.Sprintf("allocation pod %s is unschedulable: %s", pod.Name, c.Message), 0
	}
	return "", 0
}
