package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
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
	// GPUTeamDiscountsApplied is false (reason AppliedDiscountChanged) while
	// spec.discounts edits a discount that is already effective: the edit is
	// ignored, the past keeps its discount. Absent without a discount.
	GPUTeamDiscountsApplied = "DiscountsApplied"
)

// Reasons of the GPUTeam conditions.
const (
	ReasonNoNamespaces         = "NoNamespaces"
	ReasonDuplicateTeam        = "DuplicateTeam"
	ReasonTooManyNamespaces    = "TooManyNamespaces"
	ReasonTooManyOrganisations = "TooManyOrganisations"

	ReasonDiscountsApplied       = "DiscountsApplied"
	ReasonAppliedDiscountChanged = "AppliedDiscountChanged"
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

	// Pools are the team's settings per pool; a pool not listed follows its
	// GPUPool.
	// +optional
	// +listType=map
	// +listMapKey=pool
	// +kubebuilder:validation:MaxItems=64
	Pools []TeamPool `json:"pools,omitempty"`

	// Discounts are what the team has off every price, each from its date.
	// An hour is billed with the discount in force at that hour; see
	// status.appliedDiscounts. To end one, add 0 from a date.
	// +optional
	// +listType=map
	// +listMapKey=from
	// +kubebuilder:validation:MaxItems=12
	// +kubebuilder:validation:XValidation:rule="self.all(a, self.exists_one(b, int(b.from) == int(a.from)))",message="two entries start in the same second"
	Discounts []TeamDiscount `json:"discounts,omitempty"`
}

// TeamDiscount is what a team has off the prices from a date.
type TeamDiscount struct {
	// From is when the discount applies, RFC 3339; the portal offers only
	// midnight UTC of a later day.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=date-time
	// +kubebuilder:validation:Pattern=`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`
	From metav1.Time `json:"from"`
	// Percent is what is taken off, from 0 to 100, with at most 2 decimals.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=6
	// +kubebuilder:validation:Pattern=`^(100(\.0{1,2})?|[1-9]?[0-9](\.[0-9]{1,2})?)$`
	Percent string `json:"percent"`
}

// AppliedTeamDiscount is a discount as the controller applied it.
type AppliedTeamDiscount struct {
	TeamDiscount `json:",inline"`
	// EffectiveFrom is the later of from and the time the controller first
	// saw the entry, so that a change never rewrites the past.
	EffectiveFrom metav1.Time `json:"effectiveFrom"`
}

// PoolAccess is a team's access setting for one pool.
type PoolAccess string

const (
	// PoolAccessOn opens the pool to the team whatever its default
	// (granted).
	PoolAccessOn PoolAccess = "On"
	// PoolAccessOff closes the pool to the team whatever its default
	// (switched off).
	PoolAccessOff PoolAccess = "Off"
)

// Access values of PoolUsage: how the team's access to the pool resolved.
const (
	UsageAccessDefault     = "Default"
	UsageAccessGranted     = "Granted"
	UsageAccessSwitchedOff = "SwitchedOff"
	UsageAccessNotGranted  = "NotGranted"
	// UsageAccessLevel: opened by the service level of a namespace of the
	// team (the team's highest level reaches the pool's).
	UsageAccessLevel = "Level"
	// UsageAccessBelowLevel: the pool opens at a level no namespace of the
	// team reaches, and it is not granted.
	UsageAccessBelowLevel = "BelowLevel"
	// UsageAccessNoLevel: the namespace has no configured service level. It
	// is a per-namespace answer of pools.ForTeam, never in a team's status.
	UsageAccessNoLevel = "NoLevel"
)

// TeamPool is the settings of one team for one pool.
type TeamPool struct {
	// Pool is the name of the GPUPool.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Pool string `json:"pool"`

	// Access: On opens the pool to the team whatever its default; Off closes
	// it whatever its default; absent follows the default of the pool.
	// +optional
	// +kubebuilder:validation:Enum=On;Off
	Access PoolAccess `json:"access,omitempty"`

	// Quota overrides the teamQuota of the pool for this team.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^\+?(([0-9]+(\.[0-9]*)?)|(\.[0-9]+))(([KMGTPE]i)|[numkMGTPE]|([eE](\+|-)?(([0-9]+(\.[0-9]*)?)|(\.[0-9]+))))?$`
	// +kubebuilder:validation:XValidation:rule="type(self) != int || self >= 0",message="quota must be a non-negative quantity"
	// +kubebuilder:validation:XValidation:rule="isQuantity(self)",message="quota must be a quantity, for example 80Gi"
	Quota *resource.Quantity `json:"quota,omitempty"`

	// LifetimeLimit overrides the lifetimeLimit of the pool for this team.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^\+?(([0-9]+(\.[0-9]*)?)|(\.[0-9]+))(([KMGTPE]i)|[numkMGTPE]|([eE](\+|-)?(([0-9]+(\.[0-9]*)?)|(\.[0-9]+))))?$`
	// +kubebuilder:validation:XValidation:rule="type(self) != int || self >= 0",message="lifetimeLimit must be a non-negative quantity"
	// +kubebuilder:validation:XValidation:rule="isQuantity(self)",message="lifetimeLimit must be a quantity, for example 80Gi"
	LifetimeLimit *resource.Quantity `json:"lifetimeLimit,omitempty"`

	// NamespaceCaps limit single namespaces of the team inside its quota; a
	// cap never raises the team quota. A cap on a namespace outside the team
	// is ignored.
	// +optional
	// +listType=map
	// +listMapKey=namespace
	// +kubebuilder:validation:MaxItems=256
	NamespaceCaps []NamespaceCap `json:"namespaceCaps,omitempty"`
}

// NamespaceCap limits the GPU memory one namespace may hold in a pool.
type NamespaceCap struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Namespace string `json:"namespace"`
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^\+?(([0-9]+(\.[0-9]*)?)|(\.[0-9]+))(([KMGTPE]i)|[numkMGTPE]|([eE](\+|-)?(([0-9]+(\.[0-9]*)?)|(\.[0-9]+))))?$`
	// +kubebuilder:validation:XValidation:rule="type(self) != int || self >= 0",message="memory must be a non-negative quantity"
	// +kubebuilder:validation:XValidation:rule="isQuantity(self)",message="memory must be a quantity, for example 80Gi"
	Memory resource.Quantity `json:"memory"`
}

// PoolUsage is a team's access to one listed pool and what it holds there.
type PoolUsage struct {
	Pool string `json:"pool"`
	// Open: default or granted, and not switched off for the team. The team
	// and pool switches (spec.enabled) are reported apart.
	Open bool `json:"open"`
	// +kubebuilder:validation:Enum=Default;Granted;SwitchedOff;NotGranted;Level;BelowLevel
	Access string `json:"access"`
	// Limit is the team's limit in the pool; absent: no limit.
	// +optional
	Limit *resource.Quantity `json:"limit,omitempty"`
	Used  resource.Quantity  `json:"used"`
	// LifetimeLimit is the team's lifetime limit in the pool (0 when none is
	// set anywhere) and LifetimeUsed what its active Lifetime reservations
	// hold there; both absent until the controller publishes them (7k3).
	// +optional
	LifetimeLimit *resource.Quantity `json:"lifetimeLimit,omitempty"`
	// +optional
	LifetimeUsed *resource.Quantity `json:"lifetimeUsed,omitempty"`
	// Namespaces holds the namespaces that hold memory or are capped.
	// +optional
	// +listType=map
	// +listMapKey=namespace
	// +kubebuilder:validation:MaxItems=1024
	Namespaces []NamespaceUsage `json:"namespaces,omitempty"`
}

// NamespaceUsage is one namespace's holdings in a pool.
type NamespaceUsage struct {
	Namespace string            `json:"namespace"`
	Used      resource.Quantity `json:"used"`
	// +optional
	Cap *resource.Quantity `json:"cap,omitempty"`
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
	// Conditions: NamespacesFound, Unique, NamespacesTruncated, OrganisationsTruncated, DiscountsApplied.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Usage is per listed pool: the team's access as resolved and its usage.
	// +optional
	// +listType=map
	// +listMapKey=pool
	// +kubebuilder:validation:MaxItems=64
	Usage []PoolUsage `json:"usage,omitempty"`
	// OverQuota is true while the team holds more than its limit in any pool.
	// +optional
	OverQuota bool `json:"overQuota"`
	// AppliedDiscounts are the discounts of spec.discounts as the controller
	// applied them; an entry is frozen once effective, and a superseded one
	// stays, since an hour of its time may still be billed late.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	AppliedDiscounts []AppliedTeamDiscount `json:"appliedDiscounts,omitempty"`

	// DiscountsByServerClock are the discounts as applied by the API server's
	// clock, while they are not those of appliedDiscounts, which are by the
	// clock of the controller's node: the two differed when the discounts were
	// changed. The team has the larger of the two.
	// +optional
	DiscountsByServerClock *DiscountsByClock `json:"discountsByServerClock,omitempty"`
}

// DiscountsByClock are discounts as applied by one clock; none is nothing off.
type DiscountsByClock struct {
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	Applied []AppliedTeamDiscount `json:"applied,omitempty"`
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
// +kubebuilder:printcolumn:name="Over quota",type=boolean,JSONPath=`.status.overQuota`
// +kubebuilder:printcolumn:name="Open pools",type=string,JSONPath=`.status.usage[?(@.open==true)].pool`,priority=1
// +kubebuilder:printcolumn:name="Switched off",type=string,JSONPath=`.spec.pools[?(@.access=="Off")].pool`,priority=1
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
