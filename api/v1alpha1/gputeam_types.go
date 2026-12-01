package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Condition types of a GPUTeam.
const (
	// GPUTeamNamespacesFound is false (reason NoNamespaces) while no
	// namespace carries the team label with this team's value.
	GPUTeamNamespacesFound = "NamespacesFound"
	// GPUTeamUnique is false (reason DuplicateTeam) while another GPUTeam
	// holds the same spec.team; the message names the other objects.
	GPUTeamUnique = "Unique"
	// GPUTeamNamespacesTruncated is true (reason TooManyNamespaces) while the
	// team has more namespaces than status.namespaces can list;
	// status.namespaceCount stays exact.
	GPUTeamNamespacesTruncated = "NamespacesTruncated"
	// GPUTeamOrganisationsTruncated is true (reason TooManyOrganisations)
	// while the team has more organisations than status.organisations can
	// list; status.organisationCount stays exact.
	GPUTeamOrganisationsTruncated = "OrganisationsTruncated"
)

// Reasons of the GPUTeam conditions.
const (
	ReasonNoNamespaces         = "NoNamespaces"
	ReasonDuplicateTeam        = "DuplicateTeam"
	ReasonTooManyNamespaces    = "TooManyNamespaces"
	ReasonTooManyOrganisations = "TooManyOrganisations"
)

// MaxTeamNamespaces bounds status.namespaces of a GPUTeam (the CRD's
// MaxItems).
const MaxTeamNamespaces = 1024

// MaxTeamOrganisations bounds status.organisations of a GPUTeam (the CRD's
// MaxItems).
const MaxTeamOrganisations = 64

// GPUTeamSpec is the desired state of a GPUTeam: the administrator's
// settings for one team, which is every namespace that carries the team label
// with the value spec.team.
type GPUTeamSpec struct {
	// Team is the exact value of the team label. Immutable.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="team is immutable"
	Team string `json:"team"`

	// Enabled false means no new reservation and no renewal for the team;
	// nothing running is stopped. There is no omitempty: false must survive
	// the default.
	// +kubebuilder:default=true
	Enabled bool `json:"enabled"`

	// HOOKS of later steps, not part of this one:
	//   step 6: Pools []TeamPool (pool, enabled, granted, quota) and
	//           NamespaceCaps []NamespaceCap (namespace, pool, memory);
	//   step 7: TeamPool.productionQuota.
}

// GPUTeamStatus is the observed state of a GPUTeam, written by the controller.
type GPUTeamStatus struct {
	// Namespaces are the namespaces of the team, sorted; at most 1024.
	// +optional
	// +kubebuilder:validation:MaxItems=1024
	// +listType=set
	Namespaces []string `json:"namespaces,omitempty"`
	// NamespaceCount is the true number of namespaces; the list is
	// truncated past 1024 (condition NamespacesTruncated).
	// +optional
	NamespaceCount int32 `json:"namespaceCount"`
	// Organisations are the organisation label values of the team's
	// namespaces, sorted. Absent when no organisation label key is set.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +listType=set
	Organisations []string `json:"organisations,omitempty"`
	// OrganisationCount is the true number of organisations; the list is
	// truncated past 64 (condition OrganisationsTruncated).
	// +optional
	OrganisationCount int32 `json:"organisationCount,omitempty"`
	// ObservedGeneration is the generation of the spec last published for.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Conditions: NamespacesFound, Unique, NamespacesTruncated, OrganisationsTruncated.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// HOOK step 6: Usage []PoolUsage and OverQuota.
}

// GPUTeam holds the settings of one team. The controller creates none: a team
// without an object is enabled. It writes the status of the existing ones.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=gput
// +kubebuilder:validation:XValidation:rule="self.spec.team.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$') ? self.metadata.name == self.spec.team : self.metadata.name.contains('.')",message="metadata.name must equal spec.team when the team value is a valid name, and must contain a dot otherwise (so that a free name never takes the name another team is forced to use)"
// +kubebuilder:printcolumn:name="Team",type=string,JSONPath=`.spec.team`
// +kubebuilder:printcolumn:name="Enabled",type=boolean,JSONPath=`.spec.enabled`
// +kubebuilder:printcolumn:name="Namespaces",type=integer,JSONPath=`.status.namespaceCount`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type GPUTeam struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GPUTeamSpec   `json:"spec"`
	Status GPUTeamStatus `json:"status,omitempty"`
}

// GPUTeamList is a list of GPUTeam.
// +kubebuilder:object:root=true
type GPUTeamList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GPUTeam `json:"items"`
}

// Registered apart from addKnownTypes, so that adding a kind touches no
// shared line.
func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &GPUTeam{}, &GPUTeamList{})
		return nil
	})
}
