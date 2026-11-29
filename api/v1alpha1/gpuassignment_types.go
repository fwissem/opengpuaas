package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GPUAssignmentSpec is the desired state of a GPUAssignment.
type GPUAssignmentSpec struct {
	// Pool is the GPU pool to assign from: the name of the DeviceClass that
	// groups the cards of one model. The controller accepts only the pools it
	// is configured to offer.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="pool is immutable"
	Pool string `json:"pool"`

	// Memory is the size of the GPU slice, one of the sizes the pool offers,
	// for example 20Gi. It is matched against the memory capacity the DRA
	// driver advertises for the pool's devices.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="memory is immutable"
	Memory resource.Quantity `json:"memory"`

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
	// ConditionMoving is true while the controller moves an unused
	// reservation to a fuller card (--move-unused-reservations): the claim
	// is deleted and made again under the same name. The phase stays
	// Reserved during the move. Once the move is over it is false, with the
	// outcome as its reason.
	ConditionMoving = "Moving"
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
	// ReasonUnknownPool means spec.pool is not one of the pools the controller
	// offers.
	ReasonUnknownPool = "UnknownPool"
	// ReasonUnknownSize means no device of the pool has the memory size in
	// spec.memory, as the driver's ResourceSlices publish them.
	ReasonUnknownSize = "UnknownSize"
	// ReasonNoCapacity means the pool offers the size but no device of that
	// size is free now; the assignment waits for a release.
	ReasonNoCapacity = "NoCapacity"
	// ReasonDeviceClassNotFound means the DeviceClass of the pool does not exist.
	ReasonDeviceClassNotFound = "DeviceClassNotFound"
	// ReasonNameConflict means an object with the claim or allocation pod name
	// exists and is not controlled by the assignment.
	ReasonNameConflict = "NameConflict"
	// ReasonPodRejected means the API server refused the allocation pod, for
	// example because of the namespace's quota or LimitRange.
	ReasonPodRejected = "PodRejected"
	// ReasonNoPoolAccess means the namespace has no GPU quota for the pool, so
	// it may not use the pool; an administrator grants access with a
	// ResourceQuota naming the pool's devices.
	ReasonNoPoolAccess = "NoPoolAccess"
	// ReasonQuotaExceeded means the GPU quota of the namespace is used up, so
	// no claim is created until a device is released.
	ReasonQuotaExceeded = "QuotaExceeded"
	// ReasonQueued means another request for the same pool is being placed;
	// the assignment waits its turn, in creation order, before its claim is
	// created (--serialize-per-pool).
	ReasonQueued = "Queued"
	// ReasonMarkingTooLarge means the cards of the pool reserved for
	// whole-card use (fullCardOnly.<pool> of the policy parameters) are too
	// many to rule out in one claim selector, so no claim is created until an
	// administrator shortens the list.
	ReasonMarkingTooLarge = "MarkingTooLarge"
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
	// ReasonReservationMoving means the reservation, which no pod uses, is
	// being moved to a fuller card (condition Moving true).
	ReasonReservationMoving = "ReservationMoving"
	// ReasonReservationMoved means the last move ended with the reservation
	// on the fuller card.
	ReasonReservationMoved = "ReservationMoved"
	// ReasonMoveAbandoned means the last move was given up before the claim
	// was released, for example because a pod started to use it; the
	// reservation is untouched.
	ReasonMoveAbandoned = "MoveAbandoned"
	// ReasonRenewed is the reason of the Normal event recorded when a change
	// of spec.duration moves the expiry later, and of the Expired condition
	// turned False when an expired assignment is renewed.
	ReasonRenewed = "Renewed"
	// ReasonShortened is the reason of the Normal event recorded when a
	// change of spec.duration moves the expiry earlier.
	ReasonShortened = "Shortened"
	// ReasonStoppingPods means the assignment's deletion date has passed
	// and the controller is stopping the pods that still use its claim
	// (condition Released false), before it releases the claim.
	ReasonStoppingPods = "StoppingPods"
	// ReasonMoveFailed means the claim was released for a move but the new
	// claim could not be reserved; the assignment follows the normal path
	// (its Reserved condition says why it waits).
	ReasonMoveFailed = "MoveFailed"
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

	// ResourcePool is the driver's resource pool that holds the allocated
	// device, usually the node. Device names are unique only within a
	// resource pool, so a node-local driver reuses them on every node.
	// On assignments reserved before the field existed it fills in on their
	// next reconcile while reserved, which sets it every time.
	// +optional
	ResourcePool string `json:"resourcePool,omitempty"`

	// Model is the product name of the allocated device, read from the
	// device's attributes in the driver's ResourceSlices. It is display data
	// supplied by the driver, cut to 64 characters.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	Model string `json:"model,omitempty"`

	// Card identifies the physical card the allocated device is part of, read
	// from the device's attributes in the driver's ResourceSlices. It is
	// display data supplied by the driver, cut to 64 characters.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	Card string `json:"card,omitempty"`

	// ExpiresAt is when the assignment ends.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// DeleteAfter is when the controller deletes an expired assignment, or,
	// for an assignment being deleted while pods still use its claim, when
	// it stops those pods. For an expired assignment it is the latest of
	// expiresAt plus the controller's --expiry-grace and its first
	// publication plus the grace; once published it only moves later. It is
	// cleared when a renewal moves the expiry into the future. Once it has
	// passed the controller deletes the assignment, stops the pods that
	// still use the claim and releases the claim.
	// +optional
	DeleteAfter *metav1.Time `json:"deleteAfter,omitempty"`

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
// +kubebuilder:printcolumn:name="Pool",type=string,JSONPath=`.spec.pool`
// +kubebuilder:printcolumn:name="Memory",type=string,JSONPath=`.spec.memory`
// +kubebuilder:printcolumn:name="Model",type=string,JSONPath=`.status.model`,priority=1
// +kubebuilder:printcolumn:name="Device",type=string,JSONPath=`.status.device`
// +kubebuilder:printcolumn:name="Expires",type=string,JSONPath=`.status.expiresAt`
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
