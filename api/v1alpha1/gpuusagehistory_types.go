package v1alpha1

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// The two windows of a usage history (decision 38): 288 slots of the fine
// step (24 hours at 5 minutes) and 336 hourly slots (14 days). The time of a
// slot is implied by its position: slot i of a series of n is at
// end - (n-1-i) * step.
const (
	HistoryFineStep     = 5 * time.Minute
	HistoryFinePoints   = 288
	HistoryCoarseStep   = time.Hour
	HistoryCoarsePoints = 336
	// MinHistoryFineStep is the shortest fine step (--usage-history-step),
	// for the e2e suites of the development overlays only.
	MinHistoryFineStep = 30 * time.Second
	// NoReading is a slot without a reading: CRD integer arrays hold no null.
	NoReading int32 = -1
)

// The bounds of a slot's values, as the CRD enforces them.
const (
	// MaxHistoryMemoryMiB is 16 TiB in MiB: eight whole cards of any size.
	MaxHistoryMemoryMiB   int32 = 16777215
	MaxHistoryPowerWatts  int32 = 10000
	MaxHistoryTemperature int32 = 150
	// MaxHistoryXidCode is far above the Xid codes NVIDIA documents; a value
	// above it is no reading, never another code.
	MaxHistoryXidCode int32 = 9999
	// MaxHistoryECCErrors means at least so many errors.
	MaxHistoryECCErrors int32 = 9999
)

// The states of a card's slot (UsageSeries.state), as bits: both is 3.
const (
	CardStateOK          int32 = 0
	CardStateUnhealthy   int32 = 1
	CardStateMaintenance int32 = 2
)

// GPUUsageHistorySpec is the whole history: it has no status. Exactly one of
// reservation and card names its subject; neither changes, nor does the pool.
// +kubebuilder:validation:XValidation:rule="has(self.reservation) != has(self.card)",message="a usage history has exactly one subject: a reservation or a card"
// +kubebuilder:validation:XValidation:rule="has(self.reservation) == has(oldSelf.reservation) && (!has(self.reservation) || self.reservation == oldSelf.reservation)",message="reservation is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.card) == has(oldSelf.card) && (!has(self.card) || self.card == oldSelf.card)",message="card is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.fine) || (self.fine.stepSeconds >= 30 && self.fine.stepSeconds <= 300 && size(self.fine.memoryMiB) <= 288)",message="fine holds at most 288 slots of 30 seconds to 5 minutes"
// +kubebuilder:validation:XValidation:rule="!has(self.coarse) || self.coarse.stepSeconds == 3600",message="coarse holds hourly slots"
type GPUUsageHistorySpec struct {
	// Reservation is the reservation of the same name and namespace whose
	// usage the history keeps; it owns the history.
	// +optional
	Reservation *HistoryReservationRef `json:"reservation,omitempty"`

	// Card is the card whose usage the history keeps, in the application
	// namespace, without owner.
	// +optional
	Card *HistoryCardRef `json:"card,omitempty"`

	// Pool is the subject's pool.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="pool is immutable"
	Pool string `json:"pool"`

	// Fine is the last 24 hours (288 slots) at the fine step.
	// +optional
	Fine *UsageSeries `json:"fine,omitempty"`

	// Coarse is the last 14 days (336 slots) by the hour, each the roll-up
	// of the fine slots of its hour.
	// +optional
	Coarse *UsageSeries `json:"coarse,omitempty"`
}

// HistoryReservationRef names the reservation of a history.
type HistoryReservationRef struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	UID types.UID `json:"uid"`
}

// HistoryCardRef names the card of a history.
type HistoryCardRef struct {
	// ID is the card's identity in the inventory (the pool page's card).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	ID string `json:"id"`
	// Node is the card's node; absent when its slice names none.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Node string `json:"node,omitempty"`
}

// UsageSeries is a columnar ring: slot i of n is at end - (n-1-i) * step, -1
// is no reading, and every array present has the same length. An array is
// absent when the source never gave the value (power and temperature on a
// slice; state, Xid and ECC on a reservation).
// +kubebuilder:validation:XValidation:rule="size(self.utilizationPercent) == size(self.memoryMiB) && (!has(self.powerWatts) || size(self.powerWatts) == size(self.memoryMiB)) && (!has(self.temperatureCelsius) || size(self.temperatureCelsius) == size(self.memoryMiB)) && (!has(self.state) || size(self.state) == size(self.memoryMiB)) && (!has(self.xidCode) || size(self.xidCode) == size(self.memoryMiB)) && (!has(self.eccUncorrected) || size(self.eccUncorrected) == size(self.memoryMiB))",message="every array of a series has the same length"
type UsageSeries struct {
	// StepSeconds is the time between two slots.
	// +kubebuilder:validation:Minimum=30
	// +kubebuilder:validation:Maximum=3600
	StepSeconds int32 `json:"stepSeconds"`

	// End is the start of the newest slot, UTC, a multiple of the step.
	End metav1.Time `json:"end"`

	// MemoryMiB is the highest GPU memory used in the slot, in MiB (the sum
	// over the cards of a reservation of several).
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=336
	// +kubebuilder:validation:items:Minimum=-1
	// +kubebuilder:validation:items:Maximum=16777215
	MemoryMiB []int32 `json:"memoryMiB"`

	// UtilizationPercent is the time-weighted mean GPU utilisation of the
	// slot, 0 to 100.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=336
	// +kubebuilder:validation:items:Minimum=-1
	// +kubebuilder:validation:items:Maximum=100
	UtilizationPercent []int32 `json:"utilizationPercent"`

	// PowerWatts is the mean power draw of the slot, whole cards only.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=336
	// +kubebuilder:validation:items:Minimum=-1
	// +kubebuilder:validation:items:Maximum=10000
	PowerWatts []int32 `json:"powerWatts,omitempty"`

	// TemperatureCelsius is the highest GPU temperature of the slot, whole
	// cards only.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=336
	// +kubebuilder:validation:items:Minimum=-1
	// +kubebuilder:validation:items:Maximum=150
	TemperatureCelsius []int32 `json:"temperatureCelsius,omitempty"`

	// State is a card's state in the slot: 0 in service, bit 1 unhealthy,
	// bit 2 in maintenance. Cards only.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=336
	// +kubebuilder:validation:items:Minimum=-1
	// +kubebuilder:validation:items:Maximum=3
	State []int32 `json:"state,omitempty"`

	// XidCode is the last Xid error code read for the card in the slot: a
	// code, not a count. It stays while the monitoring keeps reporting it, so
	// equal codes in a row are one report. 0 means the monitoring reports no
	// error, and never replaces a code read before it in the slot; a card
	// without any Xid has 0 or no reading, as its exporter does. Cards only.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=336
	// +kubebuilder:validation:items:Minimum=-1
	// +kubebuilder:validation:items:Maximum=9999
	XidCode []int32 `json:"xidCode,omitempty"`

	// ECCUncorrected is the number of uncorrected (double-bit) ECC errors
	// the card's counter gained in the slot, 9999 for more. No reading when
	// the monitoring does not collect the counter. Cards only.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=336
	// +kubebuilder:validation:items:Minimum=-1
	// +kubebuilder:validation:items:Maximum=9999
	ECCUncorrected []int32 `json:"eccUncorrected,omitempty"`
}

// GPUUsageHistory is the bounded usage history of one reservation or one
// card (decision 38): GPU memory, utilisation and, on whole cards, power and
// temperature, over 24 hours and 14 days. Written only by the controller; a
// reservation's history is owned by it and goes with it.
// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=gpuuh
// +kubebuilder:printcolumn:name="Reservation",type=string,JSONPath=`.spec.reservation.name`
// +kubebuilder:printcolumn:name="Card",type=string,JSONPath=`.spec.card.id`
// +kubebuilder:printcolumn:name="Pool",type=string,JSONPath=`.spec.pool`
// +kubebuilder:printcolumn:name="Last",type=string,JSONPath=`.spec.fine.end`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type GPUUsageHistory struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec GPUUsageHistorySpec `json:"spec"`
}

// GPUUsageHistoryList is a list of GPUUsageHistory.
// +kubebuilder:object:root=true
type GPUUsageHistoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GPUUsageHistory `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &GPUUsageHistory{}, &GPUUsageHistoryList{})
		return nil
	})
}
