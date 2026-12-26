package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// GPUPoolClassSpec says which cards a managed pool is made of. The nodes are
// always said: either allNodes is true or nodes lists them. A list whose last
// line was taken out of a file ("nodes:" and nothing after it) counts as
// absent for Kubernetes, and must not read as every node.
// +kubebuilder:validation:XValidation:rule="has(self.nodes) != (has(self.allNodes) && self.allNodes)",message="say which nodes: either allNodes: true, or nodes with at least one name"
type GPUPoolClassSpec struct {
	// Model is the product name of the cards, exactly as the GPU driver
	// publishes it (for example NVIDIA A100-SXM4-80GB): letters, digits,
	// dots, underscores and hyphens, with single spaces between words. The
	// characters are limited because the name becomes a quoted text in the
	// selector of the pool's DeviceClass. It is fixed: another model is a new
	// pool, since the name, the prices and the history belong to this one.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+( [A-Za-z0-9._-]+)*$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="model is fixed: another card model is a new pool"
	Model string `json:"model"`

	// AllNodes true: every node with a card of the model, also one that comes
	// later.
	// +optional
	AllNodes bool `json:"allNodes,omitempty"`

	// Nodes are the names of the nodes whose cards belong to the pool, when
	// not all do, each once. The list is one choice with one owner: for
	// server-side apply another list is a conflict, never joined to this one.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule="self.transformMapEntry(i, n, {n: i}).size() == self.size()",message="a node is named twice: name each node once"
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Nodes []string `json:"nodes,omitempty"`

	// Reviewed has no effect on the pool. A cluster administrator changes it
	// (to a date, a ticket, a name) after checking a pool that the operator
	// reports as WrittenUnprotected: any change of the spec raises
	// metadata.generation, and this one gives up no node.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Reviewed string `json:"reviewed,omitempty"`
}

// GPUPoolClassStatus is what the operator reports, and the allocation, which
// is the controller's. Nobody else writes it.
type GPUPoolClassStatus struct {
	// ObservedGeneration is the generation of the spec the status is about.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Conditions tell the state of the pool in plain words (Ready).
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Accepted is the node choice in force: the last one of the spec that the
	// operator accepted. It is what the pool's requests are placed on, and no
	// other pool of the same model gets these nodes. A choice that is refused
	// or not judged yet leaves it as it is. Absent: nothing was accepted, and
	// the pool gives no GPU; it never means every node.
	// +optional
	Accepted *PoolClassNodes `json:"accepted,omitempty"`
	// Allocation is where the controller stands with the claims of the pool.
	// Once the object is being deleted and allocation.slot is absent, no new
	// claim of the pool can appear.
	// +optional
	Allocation *PoolAllocation `json:"allocation,omitempty"`
}

// PoolClassNodes is a node choice: every node, or the ones named.
// +kubebuilder:validation:XValidation:rule="has(self.nodes) != (has(self.allNodes) && self.allNodes)",message="either allNodes is true, or nodes has at least one name"
type PoolClassNodes struct {
	// AllNodes true: every node with a card of the model, also one that comes
	// later.
	// +optional
	AllNodes bool `json:"allNodes,omitempty"`
	// Nodes are the names of the nodes, sorted.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=253
	Nodes []string `json:"nodes,omitempty"`
}

// PoolAllocation is written by the controller only, always on the version of
// the object it read.
type PoolAllocation struct {
	// Controller names the running controller that makes the pool's claims.
	// One that is not named here makes none.
	// +kubebuilder:validation:MaxLength=64
	Controller string `json:"controller"`
	// Slot is the reservation whose claim is being made; absent: none.
	// +optional
	Slot *PoolAllocationSlot `json:"slot,omitempty"`
}

// PoolAllocationSlot is one claim on its way.
type PoolAllocationSlot struct {
	// Namespace is the reservation's.
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`
	// Name is the reservation's.
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// UID is the reservation's.
	UID types.UID `json:"uid"`
	// Since is when the slot was taken, for information.
	Since metav1.Time `json:"since"`
}

// GPUPoolClass is one pool that the operator manages: it names the cards, and
// the operator makes the DeviceClass of the same name for them. What an
// administrator sets on the pool besides (name shown, quotas, prices) is on
// the GPUPool of the same name. Each pool is its own object, so that the
// portal and Git never overwrite each other's pools. Only cluster
// administrators may write one (policy gpupoolclass-write-protection).
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=gpupoolclasses
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Model",type=string,JSONPath=`.spec.model`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type GPUPoolClass struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GPUPoolClassSpec   `json:"spec"`
	Status GPUPoolClassStatus `json:"status,omitempty"`
}

// GPUPoolClassList is a list of GPUPoolClass.
// +kubebuilder:object:root=true
type GPUPoolClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GPUPoolClass `json:"items"`
}

// Registered apart from addKnownTypes, so that adding a kind touches no
// shared line.
func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &GPUPoolClass{}, &GPUPoolClassList{})
		return nil
	})
}
