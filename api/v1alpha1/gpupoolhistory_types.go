package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// The windows and bounds of a pool's history (decision 38).
const (
	// PoolHistoryHours is 30 days by the hour.
	PoolHistoryHours = 720
	// PoolHistoryDays is 30 UTC days.
	PoolHistoryDays = 30
	// MaxPoolRefusalReasons bounds spec.daily.refused: the controller's
	// refusal reasons are a fixed set of fewer.
	MaxPoolRefusalReasons = 32
	// MaxPoolMemoryMiB is 256 TiB in MiB.
	MaxPoolMemoryMiB int32 = 268435455
	// MaxPoolDayCount is the most a day's count holds; it saturates there.
	MaxPoolDayCount int32 = 999999
)

// WaitBucketSeconds are the upper bounds of the waiting-time buckets of
// spec.daily.waits, the last bucket being above the last bound: those of
// the opengpuaas_time_to_reserved_seconds histogram, so the two agree.
var WaitBucketSeconds = []float64{1, 2, 5, 10, 30, 60, 120, 300, 600, 1800, 3600, 7200, 14400, 28800, 86400}

// GPUPoolHistorySpec is the whole history of a pool: it has no status.
type GPUPoolHistorySpec struct {
	// Hourly is the pool's capacity and its use by the hour.
	// +optional
	Hourly *PoolHourly `json:"hourly,omitempty"`
	// Daily is the pool's demand by UTC day.
	// +optional
	Daily *PoolDaily `json:"daily,omitempty"`
}

// PoolHourly is a columnar ring like UsageSeries, in MiB, -1 for an hour
// without a sample: the time-weighted mean of the hour.
// +kubebuilder:validation:XValidation:rule="size(self.heldMiB) == size(self.capacityMiB) && size(self.idleMiB) == size(self.capacityMiB) && size(self.unavailableMiB) == size(self.capacityMiB)",message="every array of the hourly series has the same length"
type PoolHourly struct {
	// StepSeconds is an hour; twelve fine steps of a usage history where
	// that step is shortened (development overlays).
	// +kubebuilder:validation:Minimum=360
	// +kubebuilder:validation:Maximum=3600
	StepSeconds int32 `json:"stepSeconds"`
	// End is the start of the newest slot, UTC.
	End metav1.Time `json:"end"`
	// CapacityMiB is the memory of the pool's cards.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=720
	// +kubebuilder:validation:items:Minimum=-1
	// +kubebuilder:validation:items:Maximum=268435455
	CapacityMiB []int32 `json:"capacityMiB"`
	// HeldMiB is the memory the pool's reservations hold.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=720
	// +kubebuilder:validation:items:Minimum=-1
	// +kubebuilder:validation:items:Maximum=268435455
	HeldMiB []int32 `json:"heldMiB"`
	// IdleMiB is the part of HeldMiB whose reservations are idle.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=720
	// +kubebuilder:validation:items:Minimum=-1
	// +kubebuilder:validation:items:Maximum=268435455
	IdleMiB []int32 `json:"idleMiB"`
	// UnavailableMiB is the free memory of unhealthy cards and of cards in
	// maintenance.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=720
	// +kubebuilder:validation:items:Minimum=-1
	// +kubebuilder:validation:items:Maximum=268435455
	UnavailableMiB []int32 `json:"unavailableMiB"`
	// Unmeasured is the part of HeldMiB whose use was not measured; absent in
	// a history written before it was kept.
	// +optional
	Unmeasured *PoolUnmeasured `json:"unmeasured,omitempty"`
}

// PoolUnmeasured is the memory held by reservations whose use nobody measured
// (their Idle condition is Unknown or absent), never also in IdleMiB. A
// reservation of several cards counts whole when one of them has no reading.
// One being released is not counted, nor, when the controller has an activity
// source, one reserved for 10 minutes or less. It is a ring at the step of its
// PoolHourly but with its own end and length: a controller that does not know it leaves it behind, and
// its hours keep their time. An hour it does not hold, or -1, is not known,
// never 0.
type PoolUnmeasured struct {
	// End is the start of the newest slot of MemoryMiB, UTC.
	End metav1.Time `json:"end"`
	// MemoryMiB is the time-weighted mean of the hour.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=720
	// +kubebuilder:validation:items:Minimum=-1
	// +kubebuilder:validation:items:Maximum=268435455
	MemoryMiB []int32 `json:"memoryMiB"`
}

// PoolDaily counts by UTC day, oldest first: every counts array has one entry
// per day up to end.
type PoolDaily struct {
	// End is 00:00 UTC of the newest day.
	End metav1.Time `json:"end"`
	// Refused are the requests refused, by reason.
	// +optional
	// +listType=map
	// +listMapKey=reason
	// +kubebuilder:validation:MaxItems=32
	Refused []PoolReasonDays `json:"refused,omitempty"`
	// Waits are the requests reserved, by their wait from creation to
	// reserved: one entry per bucket of WaitBucketSeconds, then one above.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	Waits []PoolDayCounts `json:"waits,omitempty"`
}

// PoolReasonDays is a reason's count by day.
type PoolReasonDays struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z]+$`
	Reason string `json:"reason"`
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=30
	// +kubebuilder:validation:items:Minimum=0
	// +kubebuilder:validation:items:Maximum=999999
	Counts []int32 `json:"counts"`
}

// PoolDayCounts is a count by day.
type PoolDayCounts struct {
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=30
	// +kubebuilder:validation:items:Minimum=0
	// +kubebuilder:validation:items:Maximum=999999
	Counts []int32 `json:"counts"`
}

// GPUPoolHistory is the bounded history of one pool (decision 38): its
// capacity, held, idle, unavailable and unmeasured memory by the hour over 30 days, and
// its refusals and waits by day. Named like the pool, owned by its GPUPool,
// written only by the controller.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=gpuph
// +kubebuilder:printcolumn:name="Last hour",type=string,JSONPath=`.spec.hourly.end`
// +kubebuilder:printcolumn:name="Last day",type=string,JSONPath=`.spec.daily.end`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type GPUPoolHistory struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec GPUPoolHistorySpec `json:"spec"`
}

// GPUPoolHistoryList is a list of GPUPoolHistory.
// +kubebuilder:object:root=true
type GPUPoolHistoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GPUPoolHistory `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &GPUPoolHistory{}, &GPUPoolHistoryList{})
		return nil
	})
}
