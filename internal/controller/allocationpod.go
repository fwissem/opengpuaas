package controller

import (
	"context"
	"fmt"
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
	// It is below allocationPodDeadline.
	allocationHoldMax = 240 * time.Second
	// allocationRecheck is when to look again meanwhile: only allocation pods
	// are watched, so nothing tells that a user's pod runs.
	allocationRecheck = 5 * time.Second
	// preparingLate is after how long an administrator should look at the node.
	preparingLate = time.Minute
)

// handOver removes the allocation pod of a reservation whose claim, read from
// the API server unless it is Reserved already, has its entry (an older copy of
// the claim can only keep the pod longer). It returns the
// pod's UID while it exists, when to look again, and whether the reservation
// may be Reserved.
//
// The pod's end can cost a user's pod its device: a kubelet that lets go of the
// only pod of a claim can miss one that starts at that moment (corrected by
// kubernetes/kubernetes pull request 140527). So a reservation is Reserved only
// once the pod is gone, or at once when a user's pod has the claim already: the
// allocation pod then stays until that one runs, at most allocationHoldMax.
// This mitigates a fault of the platform: the pod can still end otherwise. A
// reservation that has reached its end is not held back.
func (r *GPUReservationReconciler) handOver(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim,
	now time.Time) (uid types.UID, again time.Duration, ready bool, err error) {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	reserved := c != nil && c.Status == metav1.ConditionTrue
	latest := now
	if !reserved {
		if at, _, _ := r.clock.at(true); at.After(now) { // finish returns the error
			latest = at
		}
	}
	if isExpired(ga, latest) || reserved && now.Sub(c.LastTransitionTime.Time) >= allocationHoldMax {
		uid, err = r.removeAllocationPod(ctx, ga)
		return uid, 0, true, err
	}
	pod, err := r.allocationPodNow(ctx, ga)
	if err == nil && pod != nil && pod.Spec.NodeName == "" && pod.DeletionTimestamp.IsZero() {
		// No kubelet ever had it. One placed since it was read stays.
		if err = r.deletePodAsRead(ctx, pod, "its claim is reserved, and it has no node"); err == nil {
			pod, err = r.allocationPodNow(ctx, ga)
		}
	}
	if err != nil || pod == nil {
		return "", 0, true, err
	}
	live, runs, err := r.claimUsers(ctx, claim, pod)
	switch {
	case err != nil && !reserved:
		return "", 0, false, err
	case (reserved || live) && !runs && !podDone(pod):
		return pod.UID, allocationRecheck, true, nil // not known counts as not running
	}
	if err := r.deleteAllocationPod(ctx, ga, pod); err != nil || reserved || live {
		return pod.UID, 0, true, err
	}
	msg := "the GPU is held for this reservation; its node ends the preparation in a few seconds"
	if d := pod.DeletionTimestamp; d != nil && now.Sub(d.Time) >= preparingLate {
		msg = fmt.Sprintf("the GPU is held for this reservation, but node %s has not ended the preparation in a minute: "+
			"an administrator should look at the node", pod.Spec.NodeName)
		if c == nil || c.Message != msg {
			r.recorder.Event(ga, corev1.EventTypeWarning, eventPreparationLate, msg)
		}
	}
	r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, msg)
	return pod.UID, shortRequeue, false, nil
}

// allocationPodNow reads the allocation pod from the API server: nil when there
// is none. Another pod under its name is none; one that lost its label is
// deleted (removeAllocationPod).
func (r *GPUReservationReconciler) allocationPodNow(ctx context.Context, ga *v1alpha1.GPUReservation) (*corev1.Pod, error) {
	var pod corev1.Pod
	if err := r.apiReader.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: AllocationPodName(ga.Name)}, &pod); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !isAllocationPod(&pod, ga) {
		_, err := r.removeAllocationPod(ctx, ga)
		return nil, err
	}
	return &pod, nil
}

// claimUsers tells, from the API server, whether a user's pod has the claim,
// and whether one runs beside the allocation pod. An error: not known.
func (r *GPUReservationReconciler) claimUsers(ctx context.Context, claim *resourcev1.ResourceClaim, alloc *corev1.Pod) (live, runs bool, err error) {
	var unread error
	for i, ref := range podConsumers(claim.Status.ReservedFor, alloc.UID) {
		if live && i >= maxPodReads {
			break
		}
		var pod corev1.Pod
		err := r.apiReader.Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: ref.Name}, &pod)
		switch {
		case apierrors.IsNotFound(err), err == nil && (pod.UID != ref.UID || podDone(&pod)):
		case err != nil:
			unread = fmt.Errorf("get pod %s: %w", ref.Name, err)
		case pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp.IsZero() &&
			pod.Spec.NodeName == alloc.Spec.NodeName && podUsesClaim(&pod, claim.Name):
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
