package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// MaxUsageIntervals bounds the intervals of a GPUUsageRecord (the CRD's
// MaxItems).
const MaxUsageIntervals = 128

// UsageCloseReason is why a usage interval closed (spec.intervals[].closeReason).
// +kubebuilder:validation:Enum=TeamChanged;OrganisationChanged;LevelChanged;KindChanged;PriceChanged;Released;AllocationLost;Orphaned;SplitsExhausted;CardUnhealthy;CardRecovered
type UsageCloseReason string

// The close reasons.
const (
	UsageCloseTeamChanged         UsageCloseReason = "TeamChanged"
	UsageCloseOrganisationChanged UsageCloseReason = "OrganisationChanged"
	UsageCloseLevelChanged        UsageCloseReason = "LevelChanged"
	UsageCloseKindChanged         UsageCloseReason = "KindChanged"
	UsageClosePriceChanged        UsageCloseReason = "PriceChanged"
	// UsageCloseReleased: the reservation was deleted and its claim released.
	UsageCloseReleased UsageCloseReason = "Released"
	// UsageCloseAllocationLost: the claim was deleted or lost its allocation
	// while the reservation lived.
	UsageCloseAllocationLost UsageCloseReason = "AllocationLost"
	// UsageCloseOrphaned: the reservation was gone without its finalizer; the
	// end is the time the record was found, an estimate.
	UsageCloseOrphaned UsageCloseReason = "Orphaned"
	// UsageCloseSplitsExhausted: the record had no room for another split, so
	// the interval kept its attributes until it closed.
	UsageCloseSplitsExhausted UsageCloseReason = "SplitsExhausted"
	// UsageCloseCardUnhealthy: the card turned unhealthy and the billing
	// paused until it recovered (billingPauseWhileCardUnhealthy, decision 85).
	// Of several whole cards: one more was not billed from there (pausedCards).
	UsageCloseCardUnhealthy UsageCloseReason = "CardUnhealthy"
	// UsageCloseCardRecovered: one of several whole cards was healthy again,
	// and billed again from there; the others were billed all along.
	UsageCloseCardRecovered UsageCloseReason = "CardRecovered"
)

// UsageEndReason is how a record's reservation ended (spec.endReason).
// +kubebuilder:validation:Enum=Expired;IdleReleased;Deleted;Orphaned;Reclaimed
type UsageEndReason string

// The end reasons. UsageEndReclaimed: deleted with "Reclaim now"
// (AnnotationReclaim).
const (
	UsageEndExpired      UsageEndReason = "Expired"
	UsageEndIdleReleased UsageEndReason = "IdleReleased"
	UsageEndDeleted      UsageEndReason = "Deleted"
	UsageEndOrphaned     UsageEndReason = "Orphaned"
	UsageEndReclaimed    UsageEndReason = "Reclaimed"
)

// GPUUsageRecordSpec is the whole record: it has no status.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.endReason) || (has(self.endReason) && self.endReason == oldSelf.endReason)",message="a record's end reason is final"
// +kubebuilder:validation:XValidation:rule="!has(self.endReason) || self.intervals.all(i, has(i.end))",message="an ended record has no open interval"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.endReason) || self == oldSelf",message="an ended record is final"
// +kubebuilder:validation:XValidation:rule="has(self.model) == has(oldSelf.model) && (!has(self.model) || self.model == oldSelf.model) && has(self.cards) == has(oldSelf.cards) && (!has(self.cards) || self.cards == oldSelf.cards) && has(self.quotaTeam) == has(oldSelf.quotaTeam) && (!has(self.quotaTeam) || self.quotaTeam == oldSelf.quotaTeam)",message="model, cards and quotaTeam are immutable"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.overruns) || has(self.overruns)",message="an overrun is never removed"
// +kubebuilder:validation:XValidation:rule="has(self.node) == has(oldSelf.node) && (!has(self.node) || self.node == oldSelf.node)",message="node is immutable"
type GPUUsageRecordSpec struct {
	// Reservation is the reservation the record bills.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="reservation is immutable"
	Reservation UsageReservationRef `json:"reservation"`

	// Pool is the reservation's pool.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="pool is immutable"
	Pool string `json:"pool"`

	// Model is the device's product (status.model) at the first interval.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	Model string `json:"model,omitempty"`

	// Node is the node of the device (status.node) at the first interval;
	// absent on records written before the field existed.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Node string `json:"node,omitempty"`

	// Memory is the GPU memory held: spec.memory on a sliced pool, the cards
	// times the card memory the claim was made for on a whole-card pool.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="memory is immutable"
	Memory resource.Quantity `json:"memory"`

	// Cards is the number of whole cards held; absent on a sliced pool.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=8
	Cards int32 `json:"cards,omitempty"`

	// QuotaTeam is status.team, the team the reservation counts against for
	// quota. Each interval carries the team billed at that time.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	QuotaTeam string `json:"quotaTeam,omitempty"`

	// Intervals are the stretches billed, in the order held (their dates can
	// say otherwise when the controller's clock changed). A closed interval
	// never changes and none is ever removed. A record exists only once the
	// reservation has held a GPU, so it has at least one.
	// +listType=map
	// +listMapKey=start
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:XValidation:rule="oldSelf.all(o, self.exists(n, n.start == o.start))",message="an interval is never removed"
	// +kubebuilder:validation:XValidation:rule="self.filter(i, !has(i.end)).size() <= 1",message="at most one open interval"
	Intervals []UsageInterval `json:"intervals"`

	// Overruns are the closed intervals that end after the write that closed
	// them, by the API server's clock, and those with a wrong end: the
	// controller's clock was wrong. They are not charged, and an entry never
	// goes.
	// +optional
	// +listType=map
	// +listMapKey=start
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:XValidation:rule="oldSelf.all(o, self.exists(n, n.start == o.start))",message="an overrun is never removed"
	Overruns []UsageOverrun `json:"overruns,omitempty"`

	// EndReason is how the reservation ended; absent while it exists.
	// +optional
	EndReason UsageEndReason `json:"endReason,omitempty"`
}

// UsageOverrun is a closed interval that cannot have run to its end.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="an overrun is final"
type UsageOverrun struct {
	// Start is the start of the interval.
	Start metav1.Time `json:"start"`
	// PossibleEnd is the latest it can have ended: when the record was
	// written, by the API server's clock.
	PossibleEnd metav1.Time `json:"possibleEnd"`
}

// UsageReservationRef names the reservation of a record.
type UsageReservationRef struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	UID types.UID `json:"uid"`
	// Created is the reservation's creation, by the API server's clock: it
	// held nothing before. An interval that starts well before is not
	// charged.
	// +optional
	Created *metav1.Time `json:"created,omitempty"`
}

// UsageInterval is one stretch with fixed attributes. A closed interval never
// changes: the rule binds every writer, cluster administrators included.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.end) || self == oldSelf",message="a closed interval is final"
// +kubebuilder:validation:XValidation:rule="!has(self.end) || self.end >= self.start",message="end is not before start"
type UsageInterval struct {
	Start metav1.Time `json:"start"`
	// End is absent while the interval is open.
	// +optional
	End *metav1.Time `json:"end,omitempty"`
	// ClaimCreated is the creation of the hold's ResourceClaim, by the API
	// server's clock: nothing was held before. Absent: not known.
	// +optional
	ClaimCreated *metav1.Time `json:"claimCreated,omitempty"`
	// Undated is true when the hold began or ended while nothing said that the
	// controller's clock was right (status.undated of the reservation): the
	// interval is not charged.
	// +optional
	Undated bool `json:"undated,omitempty"`
	// WrongEnd is true when the end stored for the hold was before Start, or
	// after the start of the next hold: the controller's clock changed in
	// between. End is then that start, and the interval is not charged.
	// +optional
	WrongEnd bool `json:"wrongEnd,omitempty"`

	// PausedCards is how many of the record's cards were unhealthy and not
	// billed during the interval (billingPauseWhileCardUnhealthy): the interval
	// is billed for the others. Absent: for all of them.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=7
	PausedCards int32 `json:"pausedCards,omitempty"`

	// Team, Organisation (absent when the organisation key is off) and Level
	// are the namespace's labels as the controller saw them.
	// +kubebuilder:validation:MaxLength=63
	Team string `json:"team"`
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Organisation string `json:"organisation,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Level string `json:"level,omitempty"`
	// Kind is Timed, or Lifetime while the Lifetime is active.
	Kind ReservationKind `json:"kind"`

	// CostPerGBHour, CostPerCardHour and PriceFrom are the pool's weights in
	// force (from GPUPool status.appliedPricing) and since when; absent: not
	// priced.
	// +optional
	// +kubebuilder:validation:MaxLength=16
	// +kubebuilder:validation:Pattern=`^(0|[1-9][0-9]{0,8})(\.[0-9]{1,6})?$`
	CostPerGBHour string `json:"costPerGBHour,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=16
	// +kubebuilder:validation:Pattern=`^(0|[1-9][0-9]{0,8})(\.[0-9]{1,6})?$`
	CostPerCardHour string `json:"costPerCardHour,omitempty"`
	// +optional
	PriceFrom *metav1.Time `json:"priceFrom,omitempty"`
	// Currency is the currency of the weights; absent: cost units.
	// +optional
	// +kubebuilder:validation:MaxLength=3
	// +kubebuilder:validation:Pattern=`^[A-Z]{3}$`
	Currency string `json:"currency,omitempty"`
	// LevelFactor multiplies the weights: the factor of Level in that price;
	// absent: 1.
	// +optional
	// +kubebuilder:validation:MaxLength=10
	// +kubebuilder:validation:Pattern=`^(0|[1-9][0-9]{0,2})(\.[0-9]{1,6})?$`
	LevelFactor string `json:"levelFactor,omitempty"`
	// DiscountPercent is what Team has off (from the GPUTeam's
	// status.appliedDiscounts); absent: nothing. DiscountFrom is since when,
	// also when it is nothing again; absent: the team never had a discount.
	// +optional
	// +kubebuilder:validation:MaxLength=6
	// +kubebuilder:validation:Pattern=`^(100(\.0{1,2})?|[1-9]?[0-9](\.[0-9]{1,2})?)$`
	DiscountPercent string `json:"discountPercent,omitempty"`
	// +optional
	DiscountFrom *metav1.Time `json:"discountFrom,omitempty"`

	// GPUSecondsAtStart and GPUSecondsAtEnd are status.usage.gpuSeconds at
	// the start and at the end, best effort; absent: not measured. A split
	// dated in the past carries the counter read when it was written, so the
	// activity up to then goes to the earlier interval: an approximation.
	// +optional
	// +kubebuilder:validation:Minimum=0
	GPUSecondsAtStart *int64 `json:"gpuSecondsAtStart,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=0
	GPUSecondsAtEnd *int64 `json:"gpuSecondsAtEnd,omitempty"`

	// CloseReason is why the interval closed.
	// +optional
	CloseReason UsageCloseReason `json:"closeReason,omitempty"`
}

// GPUUsageRecord is the billing record of one reservation (decision 16): the
// stretches of time it held GPU memory or cards, each with what it was billed
// as. It lives in the application namespace, is named after the
// reservation's UID, has no owner (it outlives the reservation) and is
// written only by the controller. No status: the whole object is the record.
// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=gpuur
// +kubebuilder:printcolumn:name="Namespace",type=string,JSONPath=`.spec.reservation.namespace`
// +kubebuilder:printcolumn:name="Reservation",type=string,JSONPath=`.spec.reservation.name`
// +kubebuilder:printcolumn:name="Pool",type=string,JSONPath=`.spec.pool`
// +kubebuilder:printcolumn:name="Memory",type=string,JSONPath=`.spec.memory`
// +kubebuilder:printcolumn:name="Cards",type=integer,JSONPath=`.spec.cards`
// +kubebuilder:printcolumn:name="Ended",type=string,JSONPath=`.spec.endReason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type GPUUsageRecord struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec GPUUsageRecordSpec `json:"spec"`
}

// GPUUsageRecordList is a list of GPUUsageRecord.
// +kubebuilder:object:root=true
type GPUUsageRecordList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GPUUsageRecord `json:"items"`
}

// Registered apart from addKnownTypes, so that adding a kind touches no
// shared line.
func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &GPUUsageRecord{}, &GPUUsageRecordList{})
		return nil
	})
}
