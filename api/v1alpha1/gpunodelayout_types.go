package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// GPUNodeLayoutCard names a physical card by both its MIG Manager index and
// its UUID. A profile map counts the instances of each driver profile.
// The preview checks structure only. A future apply step must verify model
// support before saving any profile combination.
type GPUNodeLayoutCard struct {
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=255
	Index int32 `json:"index"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	UUID string `json:"uuid"`
	// +kubebuilder:validation:Enum=Whole;Mig
	Mode string `json:"mode"`
	// +optional
	// +kubebuilder:validation:MaxProperties=32
	// +kubebuilder:validation:XValidation:rule="self.all(p, size(p) > 0 && size(p) <= 64 && self[p] > 0 && self[p] <= 128)",message="profile names and counts must be bounded and nonempty"
	Profiles map[string]int32 `json:"profiles,omitempty"`
}

// GPUNodeLayoutSpec is the request for the node named by metadata.name.
// An empty card list asks only for observation. An omitted card is not a
// request to change it. No saved configuration or version is written here.
type GPUNodeLayoutSpec struct {
	// +optional
	// +listType=map
	// +listMapKey=index
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:XValidation:rule="self.all(c, c.mode == 'Whole' ? (!has(c.profiles) || size(c.profiles) == 0) : (has(c.profiles) && size(c.profiles) > 0))",message="whole cards have no profiles and MIG requests need profiles"
	Cards []GPUNodeLayoutCard `json:"cards,omitempty"`
}

// GPUNodeLayoutObservedCard reports a card and every reservation or foreign
// claim known to hold part of it. MIG may be enabled with no slices cut.
type GPUNodeLayoutObservedCard struct {
	GPUNodeLayoutCard `json:",inline"`
	// +optional
	// +kubebuilder:validation:MaxLength=128
	Model string `json:"model,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=256
	Reservations []string `json:"reservations,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=256
	Claims []string `json:"claims,omitempty"`
}

// GPUNodeLayoutStatus is an observation and a plan, never an assertion that
// the node or MIG Manager's file has been changed. A refused observation
// cannot be used to apply a plan.
type GPUNodeLayoutStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=128
	NodeUID string `json:"nodeUID,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=Ready;Refused
	Phase string `json:"phase,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=4096
	Reason string `json:"reason,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=64
	Cards []GPUNodeLayoutObservedCard `json:"cards,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=64
	Changed []int32 `json:"changed,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=64
	ModeChanges []int32 `json:"modeChanges,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=64
	Plan []GPUNodeLayoutCard `json:"plan,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=256
	Blocked []string `json:"blocked,omitempty"`
}

// GPUNodeLayout is a cluster-scoped layout request. Its name is exactly the
// node name. Cluster administrators own spec; the controller owns status.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=gpunl
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.reason`
// +kubebuilder:printcolumn:name="Observed generation",type=integer,JSONPath=`.status.observedGeneration`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type GPUNodeLayout struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              GPUNodeLayoutSpec   `json:"spec,omitempty"`
	Status            GPUNodeLayoutStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// GPUNodeLayoutList is the list of the layout requests.
type GPUNodeLayoutList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GPUNodeLayout `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &GPUNodeLayout{}, &GPUNodeLayoutList{})
		return nil
	})
}
