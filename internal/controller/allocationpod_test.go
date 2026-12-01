package controller

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// TestBuildAllocationPod pins the fields controller-restrictions-pods checks
// that the envtest suite does not otherwise exercise.
func TestBuildAllocationPod(t *testing.T) {
	ga := &v1alpha1.GPUAssignment{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}
	pod := buildAllocationPod(ga, ClaimName(ga.Name), "registry.example.com/img:1", nil)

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
	if len(pod.Spec.Tolerations) != 0 {
		t.Errorf("tolerations = %+v, want none without --allocation-pod-tolerations", pod.Spec.Tolerations)
	}
	if len(pod.Spec.NodeSelector) != 0 {
		t.Errorf("nodeSelector = %v, want none", pod.Spec.NodeSelector)
	}
	c := pod.Spec.Containers[0]
	if c.Lifecycle != nil || c.LivenessProbe != nil || c.ReadinessProbe != nil || c.StartupProbe != nil || len(c.Ports) != 0 {
		t.Errorf("container has lifecycle, probes or ports: %+v", c)
	}
}

// TestBuildAllocationPodTolerations: each key becomes the one toleration
// shape controller-restrictions-pods admits for its listed keys: operator
// Exists, no value, no effect (every effect of the key), no seconds.
func TestBuildAllocationPodTolerations(t *testing.T) {
	ga := &v1alpha1.GPUAssignment{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}
	pod := buildAllocationPod(ga, ClaimName(ga.Name), "registry.example.com/img:1", []string{"nvidia.com/gpu", "example.com/dedicated"})
	want := []corev1.Toleration{
		{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists},
		{Key: "example.com/dedicated", Operator: corev1.TolerationOpExists},
	}
	if !reflect.DeepEqual(pod.Spec.Tolerations, want) {
		t.Errorf("tolerations = %+v, want %+v", pod.Spec.Tolerations, want)
	}
	if pod.Spec.Affinity != nil || len(pod.Spec.NodeSelector) != 0 || pod.Spec.NodeName != "" {
		t.Errorf("the pod must not be placed by affinity, node selector or node name: %+v", pod.Spec)
	}
}
