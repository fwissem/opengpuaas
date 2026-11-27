package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GPUAssignmentSpec is the desired state of a GPUAssignment.
type GPUAssignmentSpec struct {
	// Memory is the memory of the GPU slice. It is matched against the
	// memory capacity advertised by the DRA driver, for example 20Gi.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="memory is immutable"
	Memory resource.Quantity `json:"memory"`

	// DeviceClassName is the DeviceClass to request from. When empty the
	// controller's configured class is used.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="deviceClassName is immutable"
	DeviceClassName string `json:"deviceClassName,omitempty"`

	// Duration is how long the assignment is valid, for example 72h. The
	// limits of the namespace apply. It may be changed to renew the assignment.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="duration must be positive"
	Duration metav1.Duration `json:"duration"`

	// Requester records who asked for the assignment. It is set by the portal
	// or written by the author of the manifest.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Requester string `json:"requester,omitempty"`
}

// GPUAssignmentPhase is the lifecycle phase of a GPUAssignment.
// +kubebuilder:validation:Enum=Pending;Reserved;Expired;Releasing;Failed
type GPUAssignmentPhase string

const (
	// PhasePending means the claim has been created but no device is allocated yet.
	PhasePending GPUAssignmentPhase = "Pending"
	// PhaseReserved means a device is allocated and reserved for the assignment.
	PhaseReserved GPUAssignmentPhase = "Reserved"
	// PhaseExpired means the duration has elapsed.
	PhaseExpired GPUAssignmentPhase = "Expired"
	// PhaseReleasing means the claim is being released.
	PhaseReleasing GPUAssignmentPhase = "Releasing"
	// PhaseFailed means the assignment cannot be fulfilled.
	PhaseFailed GPUAssignmentPhase = "Failed"
)

// Condition types of a GPUAssignment.
const (
	// ConditionReserved is true while a device is reserved for the assignment.
	ConditionReserved = "Reserved"
	// ConditionExpired is true once the duration has elapsed.
	ConditionExpired = "Expired"
	// ConditionReleased is false while a deleted assignment still holds its claim.
	ConditionReleased = "Released"
	// ConditionNamespaceEnabled tells whether the assignment's namespace is
	// still opted in. It is set on admitted assignments only. An assignment
	// whose namespace was opted out keeps running until it expires.
	ConditionNamespaceEnabled = "NamespaceEnabled"
)

// Condition reasons of a GPUAssignment.
const (
	// ReasonAllocated means the claim has an allocated device.
	ReasonAllocated = "Allocated"
	// ReasonUnschedulable means no device matches the request.
	ReasonUnschedulable = "Unschedulable"
	// ReasonDurationElapsed means the duration has passed.
	ReasonDurationElapsed = "DurationElapsed"
	// ReasonRejected means the controller refused the assignment, for example
	// because the namespace is not opted in or the duration is too long.
	ReasonRejected = "Rejected"
	// ReasonWaitingForAllocation means the claim exists but no device is allocated yet.
	ReasonWaitingForAllocation = "WaitingForAllocation"
	// ReasonReserved means a device is allocated and the claim is reserved for
	// the assignment.
	ReasonReserved = "Reserved"
	// ReasonDeviceClassNotFound means the requested DeviceClass does not exist.
	ReasonDeviceClassNotFound = "DeviceClassNotFound"
	// ReasonNameConflict means an object with the claim or allocation pod name
	// exists and is not controlled by the assignment.
	ReasonNameConflict = "NameConflict"
	// ReasonPodRejected means the API server refused the allocation pod, for
	// example because of the namespace's quota or LimitRange.
	ReasonPodRejected = "PodRejected"
	// ReasonQuotaExceeded means the GPU quota of the namespace is used up, so
	// no claim is created until a device is released.
	ReasonQuotaExceeded = "QuotaExceeded"
	// ReasonClaimInUse means pods still use the claim of a deleted assignment.
	ReasonClaimInUse = "ClaimInUse"
	// ReasonWaitingForClaimDeletion means the reservation is removed and the
	// claim is being deleted.
	ReasonWaitingForClaimDeletion = "WaitingForClaimDeletion"
	// ReasonNamespaceEnabled means the namespace carries the opt-in label.
	ReasonNamespaceEnabled = "NamespaceEnabled"
	// ReasonNamespaceDisabled means the namespace no longer carries the opt-in
	// label: the assignment runs until it expires and cannot be renewed.
	ReasonNamespaceDisabled = "NamespaceDisabled"
)

// GPUAssignmentStatus is the observed state of a GPUAssignment.
type GPUAssignmentStatus struct {
	// Phase is the lifecycle phase.
	// +optional
	Phase GPUAssignmentPhase `json:"phase,omitempty"`

	// ClaimName is the name of the ResourceClaim created for the assignment.
	// +optional
	ClaimName string `json:"claimName,omitempty"`

	// Device is the name of the allocated device. It is informational.
	// +optional
	Device string `json:"device,omitempty"`

	// ExpiresAt is when the assignment ends.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// Consumers lists the pods currently using the claim.
	// +optional
	// +listType=set
	Consumers []string `json:"consumers,omitempty"`

	// ObservedGeneration is the generation the status was computed from.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions describe the assignment in detail.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// GPUAssignment assigns a GPU slice to a namespace for a limited time.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=gpua
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Memory",type=string,JSONPath=`.spec.memory`
// +kubebuilder:printcolumn:name="Device",type=string,JSONPath=`.status.device`
// +kubebuilder:printcolumn:name="Expires",type=date,JSONPath=`.status.expiresAt`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type GPUAssignment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GPUAssignmentSpec   `json:"spec"`
	Status GPUAssignmentStatus `json:"status,omitempty"`
}

// GPUAssignmentList is a list of GPUAssignment.
// +kubebuilder:object:root=true
type GPUAssignmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GPUAssignment `json:"items"`
}

func init() {
	SchemeBuilder.Register(addKnownTypes)
}
