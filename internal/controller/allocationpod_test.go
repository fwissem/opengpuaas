package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// TestBuildAllocationPod pins the fields controller-restrictions-pods checks
// that the envtest suite does not otherwise exercise.
func TestBuildAllocationPod(t *testing.T) {
	ga := &v1alpha1.GPUAssignment{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}
	pod := buildAllocationPod(ga, ClaimName(ga.Name), "registry.example.com/img:1")

	if d := pod.Spec.ActiveDeadlineSeconds; d == nil || *d != allocationPodDeadline || *d > 300 {
		t.Errorf("activeDeadlineSeconds = %v, want %d (at most 300)", d, allocationPodDeadline)
	}
	if pod.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("restartPolicy = %q, want Never", pod.Spec.RestartPolicy)
	}
	if len(pod.Spec.ResourceClaims) != 1 || pod.Spec.ResourceClaims[0].ResourceClaimName == nil ||
		*pod.Spec.ResourceClaims[0].ResourceClaimName != "gpua-a" {
		t.Errorf("resourceClaims = %+v, want one reference to gpua-a", pod.Spec.ResourceClaims)
	}
	if len(pod.Spec.NodeSelector) != 0 {
		t.Errorf("nodeSelector = %v, want none", pod.Spec.NodeSelector)
	}
	c := pod.Spec.Containers[0]
	if c.Lifecycle != nil || c.LivenessProbe != nil || c.ReadinessProbe != nil || c.StartupProbe != nil || len(c.Ports) != 0 {
		t.Errorf("container has lifecycle, probes or ports: %+v", c)
	}
}
