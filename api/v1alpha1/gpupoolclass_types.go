package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// GPUPoolClassSpec says which cards a managed pool is made of.
type GPUPoolClassSpec struct {
	// Model is the product name of the cards, exactly as the GPU driver
	// publishes it (for example NVIDIA A100-SXM4-80GB): letters, digits,
	// dots, underscores and hyphens, with single spaces between words. The
	// characters are limited because the name becomes a quoted text in the
	// selector of the pool's DeviceClass.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+( [A-Za-z0-9._-]+)*$`
	Model string `json:"model"`

	// Nodes are the names of the nodes whose cards belong to the pool.
	// Absent: every node with a card of the model. An empty list is refused,
	// so that taking the last node out never opens the pool to every node.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Nodes []string `json:"nodes,omitempty"`
}

// GPUPoolClassStatus is what the operator reports. Only the operator writes
// it.
type GPUPoolClassStatus struct {
	// ObservedGeneration is the generation of the spec the status is about.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Conditions tell the state of the pool in plain words (Ready).
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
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
