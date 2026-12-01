package controller

import (
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// allocationClaimRef is the name of the claim in the allocation pod's spec.
const allocationClaimRef = "gpu"

// allocationPodDeadline bounds how long an allocation pod may run. The
// controller deletes the pod within seconds of the allocation; the deadline
// only matters when the controller fails to, for example while it is down,
// so that a pod that only waits to be stopped, whose eviction the admission
// policies refuse, cannot hold up a node drain for long. A pod past the deadline
// fails, and the controller deletes and recreates a failed allocation pod.
// controller-restrictions-pods requires at most this value.
const allocationPodDeadline int64 = 300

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
