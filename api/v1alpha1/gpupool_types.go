package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// LabelManaged is the Node label that takes a whole node out of OpenGPUaaS
// (feature F13): with the value LabelManagedFalse the node leaves every
// pool, no reservation is placed on it and the admission policy
// unmanaged-node-claims refuses an allocation of a pool's claim on it.
// Absent or any other value: the node is managed. It is the one source of
// truth; Git or the portal (with the administrator's own token) writes it.
const (
	LabelManaged      = "opengpuaas.io/managed"
	LabelManagedFalse = "false"
)

// The Node keys of the GPU stack switch (F13 part 3, decision 90), on the
// classic route. The controller writes them, and only them, on a node
// outside OpenGPUaaS or coming back (policy gpu-stack-node-writes).
const (
	// LabelGPUStack=GPUStackWhole takes the NVIDIA DRA driver's kubelet
	// plugin off the node: its DaemonSet is installed with the node affinity
	// opengpuaas.io/gpu-stack NotIn [whole].
	LabelGPUStack = "opengpuaas.io/gpu-stack"
	GPUStackWhole = "whole"
	// AnnotationSavedMIGConfig holds the node's nvidia.com/mig.config before
	// the switch ("" when it had none), restored when the node comes back.
	AnnotationSavedMIGConfig = "opengpuaas.io/saved-mig-config"
	// The GPU Operator's labels: the MIG layout MIG Manager cuts, its
	// result, and whether the device plugin runs on the node.
	LabelMIGConfig        = "nvidia.com/mig.config"
	LabelMIGConfigState   = "nvidia.com/mig.config.state"
	LabelDevicePlugin     = "nvidia.com/gpu.deploy.device-plugin"
	MIGConfigAllDisabled  = "all-disabled"
	MIGConfigStateSuccess = "success"
	MIGConfigStateFailed  = "failed"
)

// GPUStackStep is where the GPU stack switch of a node outside OpenGPUaaS,
// or coming back, stands (decision 90).
// +kubebuilder:validation:Enum=DRAPluginOff;MIGOff;DevicePluginOn;WholeCards;DevicePluginOff;MIGRestore;DRAPluginOn
type GPUStackStep string

const (
	// GPUStackDRAPluginOff: label opengpuaas.io/gpu-stack=whole, waiting
	// until no slice of a pool's driver names the node.
	GPUStackDRAPluginOff GPUStackStep = "DRAPluginOff"
	// GPUStackMIGOff: nvidia.com/mig.config=all-disabled (the layout saved),
	// waiting for nvidia.com/mig.config.state=success.
	GPUStackMIGOff GPUStackStep = "MIGOff"
	// GPUStackDevicePluginOn: nvidia.com/gpu.deploy.device-plugin=true,
	// waiting until the node advertises nvidia.com/gpu.
	GPUStackDevicePluginOn GPUStackStep = "DevicePluginOn"
	// GPUStackWholeCards: done, the node offers whole cards.
	GPUStackWholeCards GPUStackStep = "WholeCards"
	// GPUStackDevicePluginOff: back, the device plugin off, waiting until
	// the node advertises no nvidia.com/gpu or nvidia.com/mig-*.
	GPUStackDevicePluginOff GPUStackStep = "DevicePluginOff"
	// GPUStackMIGRestore: back, the saved layout set again, waiting for
	// nvidia.com/mig.config.state=success.
	GPUStackMIGRestore GPUStackStep = "MIGRestore"
	// GPUStackDRAPluginOn: back, the label opengpuaas.io/gpu-stack removed,
	// waiting until a slice of a pool's driver names the node again.
	GPUStackDRAPluginOn GPUStackStep = "DRAPluginOn"
)

// Condition types of a GPUPool.
const (
	// PoolConditionDeviceClassFound is true while the pool's DeviceClass exists.
	PoolConditionDeviceClassFound = "DeviceClassFound"
	// PoolConditionSlicesSeen is true while the driver publishes at least
	// one device with a size for the pool.
	PoolConditionSlicesSeen = "SlicesSeen"
	// PoolConditionListed is true while the pool is in the install pool list.
	PoolConditionListed = "Listed"
	// PoolConditionSharingSafe is true while the pool's DeviceClass carries no
	// device configuration and no device of its driver can be allocated more
	// than once (decision 15: slices shared between teams are MIG slices only).
	// It is missing while the DeviceClass is.
	PoolConditionSharingSafe = "SharingSafe"
	// PoolConditionPricingApplied is false while spec.pricing edits an
	// entry that is already effective (the edit is ignored, the past keeps
	// its price), or gives a factor to a service level that is not
	// configured (the price is applied, the factor prices nothing).
	PoolConditionPricingApplied = "PricingApplied"
	// PoolConditionCardsHealthy is false while the driver reports one of the
	// pool's cards unhealthy (status.unhealthyCards); the message names at
	// most five cards and their reasons.
	PoolConditionCardsHealthy = "CardsHealthy"
	// PoolConditionOpen tells whether a pool with a GPUPoolClass gives new
	// GPUs, and else every reason why not. It informs; the controller decides
	// again at each request. A pool made by hand has none.
	PoolConditionOpen = "Open"
)

// Condition reasons of a GPUPool.
const (
	PoolReasonDeviceClassFound     = "DeviceClassFound"
	PoolReasonDeviceClassNotFound  = "DeviceClassNotFound"
	PoolReasonDeviceClassPreparing = "DeviceClassPreparing"
	PoolReasonSlicesSeen           = "SlicesSeen"
	PoolReasonNoDevices            = "NoDevices"
	PoolReasonInPoolList           = "InPoolList"
	PoolReasonNotInPoolList        = "NotInPoolList"
	PoolReasonSharingSafe          = "SharingSafe"
	PoolReasonDriverConfig         = "DriverConfig"
	PoolReasonSharedDevices        = "SharedDevices"
	PoolReasonPricingApplied       = "PricingApplied"
	PoolReasonAppliedWeightChanged = "AppliedWeightChanged"
	PoolReasonPriceOfUnknownLevel  = "PriceOfUnknownLevel"
	PoolReasonCurrencyUnread       = "CurrencyUnread"
	PoolReasonCardsHealthy         = "Healthy"
	PoolReasonCardsUnhealthy       = "Unhealthy"
	PoolReasonOpen                 = "Open"
	PoolReasonNobodyHasAccess      = "NobodyHasAccess"
	PoolReasonNotReady             = "NotReady"
)

// PricingByClock are weights as applied by one clock; none is no price.
type PricingByClock struct {
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	Applied []AppliedPriceWeight `json:"applied,omitempty"`
}

// GPUPoolSpec is written by administrators.
// +kubebuilder:validation:XValidation:rule="!has(self.level) || size(self.level) == 0 || (has(self.default) && !self.default)",message="a pool opened by a service level is not a default pool: set default to false"
// +kubebuilder:validation:XValidation:rule="!has(self.wholeCardOnlyCards) || size(self.wholeCardOnlyCards) == 0 || !has(self.mode) || self.mode != 'WholeCard'",message="wholeCardOnlyCards applies to a Sliced pool only"
type GPUPoolSpec struct {
	// DeviceClassName is the DeviceClass that groups the cards of the pool.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="deviceClassName is immutable"
	DeviceClassName string `json:"deviceClassName"`

	// DisplayName replaces the computed name everywhere a pool is named.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[^\x00-\x1f\x7f-\x9f\x{200B}-\x{200F}\x{202A}-\x{202E}\x{2066}-\x{2069}\x{FEFF}]*$`
	DisplayName string `json:"displayName,omitempty"`

	// Enabled false closes the pool to new reservations and renewals;
	// nothing running is stopped. Left out, a pool with a GPUPoolClass is
	// closed, and one made by hand is open.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// Default opens the pool to every team that has not switched it off. The
	// controller sets it from the newPoolsDefault setting when it creates the
	// object. Left out, a pool with a GPUPoolClass opens to no team by itself,
	// and one made by hand is default.
	// +optional
	Default *bool `json:"default,omitempty"`

	// TeamQuota is the GPU memory each team may hold in the pool, across all
	// its namespaces, unless its GPUTeam overrides it. Absent: no limit per
	// team (the capacity of the pool is the only bound). 0: the pool is open
	// but nothing fits.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^\+?(([0-9]+(\.[0-9]*)?)|(\.[0-9]+))(([KMGTPE]i)|[numkMGTPE]|([eE](\+|-)?(([0-9]+(\.[0-9]*)?)|(\.[0-9]+))))?$`
	// +kubebuilder:validation:XValidation:rule="type(self) != int || self >= 0",message="teamQuota must be a non-negative quantity"
	// +kubebuilder:validation:XValidation:rule="isQuantity(self)",message="teamQuota must be a quantity, for example 80Gi"
	TeamQuota *resource.Quantity `json:"teamQuota,omitempty"`

	// Mode is Sliced (reservations ask for a slice size, spec.memory) or
	// WholeCard (they ask for a number of whole cards on one node,
	// spec.cards). A change applies to new requests: running reservations
	// keep their devices. Absent: Sliced (omitempty, so that a client that
	// leaves it empty gets the default instead of an enum error).
	// +optional
	// +kubebuilder:default=Sliced
	Mode PoolMode `json:"mode,omitempty"`

	// StrictOrder serves the waiting list of a WholeCard pool in strict
	// order: its oldest request goes first and younger ones wait, even when
	// they fit, unless the oldest asks for more cards than one node's usable
	// cards hold. Free cards may then stay idle while the oldest waits.
	// Absent or false: the oldest request that fits goes first. Ignored on a
	// Sliced pool, whose lists are already in strict order per size.
	// +optional
	StrictOrder bool `json:"strictOrder,omitempty"`

	// Level is the lowest service level that opens the pool to a namespace
	// (that level and every higher one). Empty: a default pool is opened by
	// every level, any other pool only by a grant. A level that is not
	// configured opens it by grant only.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^([A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?)?$`
	Level string `json:"level,omitempty"`

	// LifetimeLimit is the GPU memory of active Lifetime reservations each
	// team may hold in the pool, unless its GPUTeam overrides it. Absent: 0,
	// so no Lifetime is activated until an administrator chooses a limit. It
	// counts inside the team quota, never beside it.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^\+?(([0-9]+(\.[0-9]*)?)|(\.[0-9]+))(([KMGTPE]i)|[numkMGTPE]|([eE](\+|-)?(([0-9]+(\.[0-9]*)?)|(\.[0-9]+))))?$`
	// +kubebuilder:validation:XValidation:rule="type(self) != int || self >= 0",message="lifetimeLimit must be a non-negative quantity"
	// +kubebuilder:validation:XValidation:rule="isQuantity(self)",message="lifetimeLimit must be a quantity, for example 80Gi"
	LifetimeLimit *resource.Quantity `json:"lifetimeLimit,omitempty"`

	// WholeCardOnlyCards are the cards of a Sliced pool reserved for
	// whole-card use, by the value of the card attribute (--card-attribute)
	// of each card. A reserved card takes only requests of its full size.
	// A value that names no card of the pool is ignored (and logged).
	// Portal administrators write it (the Pools page); a WholeCard pool
	// holds none.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=64
	// +kubebuilder:validation:items:Pattern=`^[^\x00-\x1f\x7f,]+$`
	WholeCardOnlyCards []string `json:"wholeCardOnlyCards,omitempty"`

	// Maintenance are the cards an administrator takes out of service from
	// a date, by the value of the card attribute (--card-attribute), one
	// date per card. No reservation ending after the date is placed on the
	// card, renewals on it end at the date at the latest, and running
	// reservations are warned, never stopped. A date already past means in
	// maintenance now. A value that names no card of the pool is ignored.
	// Portal administrators write it (the Pools page) and remove the entry
	// when the work is done.
	// +optional
	// +listType=map
	// +listMapKey=card
	// +kubebuilder:validation:MaxItems=64
	Maintenance []CardMaintenance `json:"maintenance,omitempty"`

	// Pricing are the pool's weights, each from its date. An hour is priced
	// at the weight in force at that hour; see status.appliedPricing.
	// +optional
	// +listType=map
	// +listMapKey=from
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:XValidation:rule="self.all(a, self.exists_one(b, int(b.from) == int(a.from)))",message="two entries start in the same second"
	Pricing []PriceWeight `json:"pricing,omitempty"`

	// OpenShiftAI opens the pool to OpenShift AI: while the OpenShift AI option
	// is on, a reservation of the pool may be marked for it (its
	// spec.openshiftAI) and OpenShift AI offers its hardware profile. Absent or
	// false: a mark is refused and nothing is offered, the option on or off. It
	// is an offer, not a lock: any pod may use a reservation's claim. Taken
	// back, running work keeps its GPU until its reservation ends.
	// +optional
	OpenShiftAI bool `json:"openshiftAI,omitempty"`
}

// PriceWeight prices an hour of the pool from From, in the currency of
// status.appliedPricing, in cost units without one. At least one of the two
// costs is set. On a whole-card pool the card weight applies when set, else
// the GB weight.
// +kubebuilder:validation:XValidation:rule="has(self.costPerGBHour) || has(self.costPerCardHour)",message="set costPerGBHour, costPerCardHour or both"
type PriceWeight struct {
	// From is when the weight applies, RFC 3339 UTC; the portal offers
	// midnight UTC of a later day, and the time of the save for the first
	// price of a managed pool.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=date-time
	// +kubebuilder:validation:Pattern=`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`
	From metav1.Time `json:"from"`
	// CostPerGBHour is the cost of a GiB held for an hour.
	// +optional
	// +kubebuilder:validation:MaxLength=16
	// +kubebuilder:validation:Pattern=`^(0|[1-9][0-9]{0,8})(\.[0-9]{1,6})?$`
	CostPerGBHour string `json:"costPerGBHour,omitempty"`
	// CostPerCardHour is the cost of a whole card held for an hour.
	// +optional
	// +kubebuilder:validation:MaxLength=16
	// +kubebuilder:validation:Pattern=`^(0|[1-9][0-9]{0,8})(\.[0-9]{1,6})?$`
	CostPerCardHour string `json:"costPerCardHour,omitempty"`
	// LevelFactors multiply the costs for the namespaces of a service level,
	// from the same date. A level not listed pays the cost as it is.
	// +optional
	// +listType=map
	// +listMapKey=level
	// +kubebuilder:validation:MaxItems=8
	LevelFactors []LevelFactor `json:"levelFactors,omitempty"`
}

// LevelFactor is what the hours of one service level cost, as a multiple of
// the price.
type LevelFactor struct {
	// Level is the value of the level label.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`
	Level string `json:"level"`
	// Factor multiplies the costs, from 0 (free) to 999.999999.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=10
	// +kubebuilder:validation:Pattern=`^(0|[1-9][0-9]{0,2})(\.[0-9]{1,6})?$`
	Factor string `json:"factor"`
}

// CardMaintenance puts one card in maintenance from a date.
type CardMaintenance struct {
	// Card is the value of the card attribute of the card.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[^\x00-\x1f\x7f,]+$`
	Card string `json:"card"`
	// From is when the maintenance starts, RFC 3339; the portal offers a
	// UTC date and time to the minute, in the future.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=date-time
	// +kubebuilder:validation:Pattern=`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`
	From metav1.Time `json:"from"`
}

// UnmanagedNodePhase is where a node stands in leaving OpenGPUaaS or coming
// back (F13).
// +kubebuilder:validation:Enum=Draining;Unmanaged;Returning
type UnmanagedNodePhase string

const (
	// NodePhaseDraining: labelled outside, reservations of OpenGPUaaS still
	// hold a device there; they run to their end.
	NodePhaseDraining UnmanagedNodePhase = "Draining"
	// NodePhaseUnmanaged: labelled outside and no reservation left: ready for
	// the whole-card GPU stack.
	NodePhaseUnmanaged UnmanagedNodePhase = "Unmanaged"
	// NodePhaseReturning: back to managed while pods on the node still
	// request a device-plugin GPU; the node leaves the list once none is left.
	NodePhaseReturning UnmanagedNodePhase = "Returning"
)

// UnmanagedNodeStatus is a node outside OpenGPUaaS, or coming back, and its
// phase. When a figure cannot be read the phase stays as last published.
type UnmanagedNodeStatus struct {
	// Node is the node's name.
	// +kubebuilder:validation:MaxLength=253
	Node string `json:"node"`
	// Phase: Draining, Unmanaged or Returning.
	Phase UnmanagedNodePhase `json:"phase"`
	// Reservations is, while Draining, the number of holders of a device on
	// the node: reservations holding one, and allocated claims there (one
	// count per reservation and its claim).
	// +optional
	// +kubebuilder:validation:Minimum=0
	Reservations int32 `json:"reservations,omitempty"`
	// LastEnd is, while Draining, when the last of them ends; absent when
	// one never ends (an active Lifetime) or has no known end (a claim whose
	// reservation is gone). It may be past while the last are being
	// released (Releasing, Expired).
	// +optional
	LastEnd *metav1.Time `json:"lastEnd,omitempty"`
	// GPUPods is, while Returning, the number of pods on the node that
	// request a device-plugin GPU: nvidia.com/gpu, nvidia.com/gpu.shared or
	// nvidia.com/mig-* (limits or requests, any namespace). Which pods is not
	// published here: a reader lists them with its own rights.
	// +optional
	// +kubebuilder:validation:Minimum=0
	GPUPods int32 `json:"gpuPods,omitempty"`
	// GPUStack is the step of the node's switch to whole cards or back (the
	// setting switchGPUStack, decision 90); for a node the switch touched it
	// stays, read only, while the switch is off or waits (GPUStackMessage
	// says why); absent for a node it never touched.
	// +optional
	GPUStack GPUStackStep `json:"gpuStack,omitempty"`
	// GPUStackMessage says why the step does not go on: a step that waits
	// longer than its bound, MIG Manager's failure or silence, a claim still
	// allocated on the node, a write refused, a step shown read only (the
	// switch off, pods using a device-plugin GPU, a pool still Draining), MIG
	// devices or devices of another layout. Absent while all goes well.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	GPUStackMessage string `json:"gpuStackMessage,omitempty"`
}

// CardMaintenanceStatus is a card of spec.maintenance that the pool has,
// with the reservations still running on it then: the teams to warn.
type CardMaintenanceStatus struct {
	// Card is the value of the card attribute of the card.
	// +kubebuilder:validation:MaxLength=64
	Card string `json:"card"`
	// Node is the node of the card, when the driver publishes it per node.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Node string `json:"node,omitempty"`
	// From is spec's date.
	From metav1.Time `json:"from"`
	// Started tells that the date has passed.
	// +optional
	Started bool `json:"started,omitempty"`
	// Reservations is the number of reservations holding a device of the
	// card that end after From (or never: an active Lifetime).
	// +optional
	// +kubebuilder:validation:Minimum=0
	Reservations int32 `json:"reservations,omitempty"`
	// Teams are the teams of those reservations, sorted, at most 16.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=63
	Teams []string `json:"teams,omitempty"`
	// Namespaces are their namespaces, sorted, at most 16.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=63
	Namespaces []string `json:"namespaces,omitempty"`
}

// AppliedPriceWeight is a weight as the controller applied it.
type AppliedPriceWeight struct {
	PriceWeight `json:",inline"`
	// EffectiveFrom is the later of from and the time the controller first
	// saw the entry, so that a change never rewrites the past.
	EffectiveFrom metav1.Time `json:"effectiveFrom"`
	// Currency is the currency of the costs: the one set
	// (spec.billing.currency of the OpenGPUaaS) when the controller first saw
	// the entry, or its last edit. A later change of the setting never
	// changes it. Absent: cost units.
	// +optional
	// +kubebuilder:validation:MaxLength=3
	// +kubebuilder:validation:Pattern=`^[A-Z]{3}$`
	Currency string `json:"currency,omitempty"`
	// CurrencyUnread: the currency was not known when the entry was seen or
	// edited. An hour costs it only where that is less than the price before,
	// in the currency of that one. In force when the currency is known, it
	// is followed by an entry of the same date that has it.
	// +optional
	CurrencyUnread bool `json:"currencyUnread,omitempty"`
}

// PoolMode is how a pool hands out its cards.
// +kubebuilder:validation:Enum=Sliced;WholeCard
type PoolMode string

// Pool modes.
const (
	// PoolModeSliced hands out slices of one size (spec.memory).
	PoolModeSliced PoolMode = "Sliced"
	// PoolModeWholeCard hands out whole cards, N on one node (spec.cards).
	PoolModeWholeCard PoolMode = "WholeCard"
)

// IsWholeCard reports whether the pool hands out whole cards; an empty mode
// is Sliced.
func (s GPUPoolSpec) IsWholeCard() bool { return s.Mode == PoolModeWholeCard }

// SwitchedOn reports whether the pool is switched on; managed tells whether it
// has a GPUPoolClass. Read the field only through it.
func (s GPUPoolSpec) SwitchedOn(managed bool) bool { return written(s.Enabled, !managed) }

// OpenToEveryTeam reports whether the pool is a default pool; managed as in
// SwitchedOn. Read the field only through it.
func (s GPUPoolSpec) OpenToEveryTeam(managed bool) bool { return written(s.Default, !managed) }

func written(v *bool, leftOut bool) bool {
	if v == nil {
		return leftOut
	}
	return *v
}

// GPUPoolStatus is written only by the controller, from the ResourceSlices
// (Rule 2) and the spec.
type GPUPoolStatus struct {
	// ReadableName is the name the portal shows: spec.displayName, else
	// metadata.name.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	ReadableName string `json:"readableName,omitempty"`

	// Model is the product attribute as published; empty when devices disagree.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	Model string `json:"model,omitempty"`

	// DriverVersion and CUDAVersion are the driver and CUDA versions the
	// pool's devices publish (the controller's --driver-version-attribute
	// and --cuda-version-attribute): the one value they agree on, "mixed:
	// a / b" when they differ. Empty: not published. Informational: they
	// never decide fit.
	// +optional
	// +kubebuilder:validation:MaxLength=200
	DriverVersion string `json:"driverVersion,omitempty"`
	// CUDAVersion: see DriverVersion.
	// +optional
	// +kubebuilder:validation:MaxLength=200
	CUDAVersion string `json:"cudaVersion,omitempty"`

	// CardMemory is the whole-card size shared by every card; absent when
	// the cards differ.
	// +optional
	// +kubebuilder:validation:XValidation:rule="size(string(self)) <= 64 && isQuantity(string(self))",message="cardMemory must be a quantity, for example 80Gi"
	CardMemory *resource.Quantity `json:"cardMemory,omitempty"`

	// Cards is the number of cards that hold the pool's devices.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Cards int32 `json:"cards"`

	// CardsPerNode is the most cards of the pool that one node holds,
	// counted from the ResourceSlices (Rule 2); cards published without a
	// node are not counted. Admission refuses a whole-card request above it.
	// +optional
	// +kubebuilder:validation:Minimum=0
	CardsPerNode int32 `json:"cardsPerNode"`

	// UnhealthyCards is the number of the pool's cards the driver reports
	// unhealthy (a NoSchedule or NoExecute taint on one of their devices):
	// they take no new reservation.
	// +optional
	// +kubebuilder:validation:Minimum=0
	UnhealthyCards int32 `json:"unhealthyCards,omitempty"`

	// Sizes are the sizes the pool offers, smallest first, as canonical
	// quantities. Empty: not published.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	Sizes []resource.Quantity `json:"sizes,omitempty"`

	// ObservedGeneration is the generation of the spec the status was computed from.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// MIGMode is how the pool's driver publishes capacity, detected from all
	// its ResourceSlices (Rule 2): None (whole GPUs only), Static, Dynamic
	// or Mixed. Informational: placement detects it again from the slices
	// and never reads this field.
	// +optional
	// +kubebuilder:validation:Enum=None;Static;Dynamic;Mixed
	MIGMode string `json:"migMode,omitempty"`

	// Demand are the pool's demand figures over the last 24 hours, for
	// capacity planning, refreshed at most once a minute.
	// +optional
	Demand *GPUPoolDemand `json:"demand,omitempty"`

	// AppliedPricing are the weights of spec.pricing as the controller
	// applied them, by the clock of its node; an entry is frozen once
	// effective.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	AppliedPricing []AppliedPriceWeight `json:"appliedPricing,omitempty"`

	// PricingByServerClock are the weights as applied by the API server's
	// clock, while they are not those of appliedPricing: the two clocks
	// differed when the prices were changed. An hour costs the lower.
	// +optional
	PricingByServerClock *PricingByClock `json:"pricingByServerClock,omitempty"`

	// Maintenance are the cards of spec.maintenance the pool has, by card,
	// with the teams to warn.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	Maintenance []CardMaintenanceStatus `json:"maintenance,omitempty"`

	// UnmanagedNodes are the nodes of the pool's cards that are outside
	// OpenGPUaaS (label opengpuaas.io/managed=false, F13) or coming back from
	// it, sorted by node, with their phase. The controller writes it alone.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=256
	UnmanagedNodes []UnmanagedNodeStatus `json:"unmanagedNodes,omitempty"`

	// Conditions: DeviceClassFound, SlicesSeen, Listed, SharingSafe,
	// MIGModeMismatch, PricingApplied, CardsHealthy.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// GPUPoolDemand are the demand figures of a pool, kept in the leader
// controller's memory: a restart of the controller starts them empty, from
// Since.
type GPUPoolDemand struct {
	// Since is when the controller started keeping the figures; until a day
	// after it they cover less than 24 hours.
	Since metav1.Time `json:"since"`

	// Refused24h are the requests of the pool refused or held back in the
	// last 24 hours for another reason than capacity, by reason of their
	// Reserved condition, counted by the hour. Only reasons with a count.
	// +optional
	// +listType=map
	// +listMapKey=reason
	// +kubebuilder:validation:MaxItems=32
	Refused24h []DemandReasonCount `json:"refused24h,omitempty"`

	// Waiting is the number of the pool's requests waiting for capacity now
	// (Reserved False with NoCapacity or Queued).
	// +kubebuilder:validation:Minimum=0
	Waiting int32 `json:"waiting"`

	// PeakInUse24h is the most devices of the pool held by reservations at
	// one time in the last 24 hours.
	// +kubebuilder:validation:Minimum=0
	PeakInUse24h int32 `json:"peakInUse24h"`

	// FullSeconds24h is how long, in seconds, the pool had no free device of
	// any size it offers in the last 24 hours, in whole minutes, up to the
	// controller's last look at the pool.
	// +kubebuilder:validation:Minimum=0
	FullSeconds24h int64 `json:"fullSeconds24h"`
}

// DemandReasonCount is a number of requests refused for one reason.
type DemandReasonCount struct {
	// +kubebuilder:validation:MaxLength=64
	Reason string `json:"reason"`
	// +kubebuilder:validation:Minimum=0
	Count int32 `json:"count"`
}

// GPUPool is the administrator's view of one pool of GPUs. Its name equals
// the DeviceClass it describes.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=gpup
// +kubebuilder:validation:XValidation:rule="self.metadata.name == self.spec.deviceClassName",message="metadata.name must equal spec.deviceClassName"
// +kubebuilder:printcolumn:name="Readable name",type=string,JSONPath=`.status.readableName`
// +kubebuilder:printcolumn:name="Enabled",type=boolean,JSONPath=`.spec.enabled`
// +kubebuilder:printcolumn:name="Default",type=boolean,JSONPath=`.spec.default`
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.mode`
// +kubebuilder:printcolumn:name="Level",type=string,JSONPath=`.spec.level`
// +kubebuilder:printcolumn:name="Team quota",type=string,JSONPath=`.spec.teamQuota`
// +kubebuilder:printcolumn:name="Lifetime limit",type=string,JSONPath=`.spec.lifetimeLimit`,priority=1
// +kubebuilder:printcolumn:name="Cards",type=integer,JSONPath=`.status.cards`
// +kubebuilder:printcolumn:name="Sizes",type=string,JSONPath=`.status.sizes`
// +kubebuilder:printcolumn:name="Model",type=string,JSONPath=`.status.model`,priority=1
// +kubebuilder:printcolumn:name="Card memory",type=string,JSONPath=`.status.cardMemory`,priority=1
// +kubebuilder:printcolumn:name="Cards per node",type=integer,JSONPath=`.status.cardsPerNode`,priority=1
// +kubebuilder:printcolumn:name="DeviceClass",type=string,JSONPath=`.spec.deviceClassName`,priority=1
// +kubebuilder:printcolumn:name="Slices",type=string,JSONPath=`.status.conditions[?(@.type=="SlicesSeen")].status`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type GPUPool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GPUPoolSpec   `json:"spec"`
	Status GPUPoolStatus `json:"status,omitempty"`
}

// GPUPoolList is a list of GPUPool.
// +kubebuilder:object:root=true
type GPUPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GPUPool `json:"items"`
}
