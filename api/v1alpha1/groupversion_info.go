// Package v1alpha1 contains the API types of the gaas.dra-gpu-portal.io group.
//
// +kubebuilder:object:generate=true
// +groupName=gaas.dra-gpu-portal.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// GroupVersion is the group and version used to register these objects.
	GroupVersion = schema.GroupVersion{Group: "gaas.dra-gpu-portal.io", Version: "v1alpha1"}

	// SchemeBuilder collects the functions that add the types of this package
	// to a scheme. It uses the apimachinery builder because the
	// controller-runtime scheme.Builder is deprecated.
	SchemeBuilder runtime.SchemeBuilder

	// AddToScheme registers the types of this package in a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

// addKnownTypes registers the kinds of this package for GroupVersion.
func addKnownTypes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &GPUAssignment{}, &GPUAssignmentList{}, &DRAGPUPortal{}, &DRAGPUPortalList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
