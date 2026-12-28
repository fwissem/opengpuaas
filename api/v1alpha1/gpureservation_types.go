package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MaxWholeCards bounds spec.cards. The same literal is the maxWholeCards
// variable of controller-restrictions-claims (a test pins them together);
// the API's own ceiling on a claim's devices is 32.
const MaxWholeCards = 8

// ReservationKind says how a reservation ends: Timed runs to an end date the
// user may extend up to his level's maximum; Lifetime never expires once an
// administrator approved it (until then it runs as Timed with its duration).
// +kubebuilder:validation:Enum=Timed;Lifetime
type ReservationKind string

const (
	// KindTimed runs for spec.duration, counted as spec.duration says.
	KindTimed ReservationKind = "Timed"
	// KindLifetime is a request for a reservation that never expires: it
	// runs as Timed until an administrator approves it and it fits the
	// team's lifetime limit.
	KindLifetime ReservationKind = "Lifetime"
)

// ApprovalDecision is an administrator's decision on a Lifetime request.
// +kubebuilder:validation:Enum=Approved;Refused
type ApprovalDecision string

const (
	// DecisionApproved approves a Lifetime request.
	DecisionApproved ApprovalDecision = "Approved"
	// DecisionRefused refuses it: the reservation keeps running as Timed.
	DecisionRefused ApprovalDecision = "Refused"
)

// Approval is an administrator's decision on a Lifetime request. It is final.
// +kubebuilder:validation:XValidation:rule="self.decision == 'Approved' || (has(self.reason) && size(self.reason) > 0)",message="a refusal needs a reason"
type Approval struct {
	// +kubebuilder:validation:Required
	Decision ApprovalDecision `json:"decision"`
	// By is the administrator's user name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	By string `json:"by"`
	// Reason is shown to the requester; required for Refused.
	// +optional
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:Pattern=`^[^\x00-\x1f\x7f-\x9f\x{200B}-\x{200F}\x{202A}-\x{202E}\x{2066}-\x{2069}\x{FEFF}]*$`
	Reason string `json:"reason,omitempty"`
}

// GPUReservationSpec is the desired state of a GPUReservation.
// +kubebuilder:validation:XValidation:rule="!(has(self.memory) && has(self.cards))",message="set memory (a sliced pool) or cards (a whole-card pool), not both"
// +kubebuilder:validation:XValidation:rule="has(self.memory) == has(oldSelf.memory) && has(self.cards) == has(oldSelf.cards)",message="memory and cards cannot be added or removed after creation"
// +kubebuilder:validation:XValidation:rule="has(self.duration)",message="a reservation needs a duration; a Lifetime request runs as Timed with it until an administrator approves it"
// +kubebuilder:validation:XValidation:rule="!has(self.approval) || self.kind == 'Lifetime'",message="only a Lifetime request is approved or refused"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.approval) || (has(self.approval) && self.approval == oldSelf.approval)",message="an approval decision is final: delete the reservation instead"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.approval) || self.kind == oldSelf.kind",message="the kind cannot change after an administrator decided"
type GPUReservationSpec struct {
	// Pool is the GPU pool to assign from: the name of the DeviceClass that
	// groups the cards of one model. The controller accepts only the pools it
	// is configured to offer.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="pool is immutable"
	Pool string `json:"pool"`

	// Memory is the size of the GPU slice on a sliced pool, one of the sizes
	// the pool offers, for example 20Gi. It is matched against the memory
	// capacity the DRA driver advertises for the pool's devices. Required
	// on a sliced pool (admission and the controller), absent on a
	// whole-card pool. Immutable. A quantity of at most 64 characters (the
	// rule refuses strings such as 1e1.5, which the pattern admits but no
	// client can decode) of at least one byte (the CRD refuses 0, below 0 and
	// less than a byte, whatever the pool publishes; every whole byte count
	// passes, in decimal or binary form). Rules need CRD validation ratcheting
	// (Kubernetes 1.30 and later): an old object with an unchanged memory
	// stays updatable and deletable.
	// +optional
	// +kubebuilder:validation:XValidation:rule="size(string(self)) <= 64 && isQuantity(string(self))",message="memory must be a quantity, for example 40Gi"
	// +kubebuilder:validation:XValidation:rule="!isQuantity(string(self)) || !quantity(string(self)).isLessThan(quantity('1'))",message="memory must be at least one byte, for example 40Gi"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="memory is immutable"
	Memory *resource.Quantity `json:"memory,omitempty"`

	// Cards is the number of whole cards on a whole-card pool, all on one
	// node. Absent on a whole-card pool: one card. Immutable.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=8
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="cards is immutable"
	Cards *int32 `json:"cards,omitempty"`

	// Kind is Timed (the default) or Lifetime (a request until an
	// administrator decides). It may change from Timed to Lifetime (a
	// request) and back (withdrawn) until a decision.
	// +optional
	// +kubebuilder:default=Timed
	Kind ReservationKind `json:"kind,omitempty"`

	// Duration is how long the assignment is valid, for example 72h, counted
	// from the first time it holds a GPU, or from its creation when the
	// administrator set reservationDurationFrom to Creation. A request still
	// waiting expires at its creation plus the duration in both cases. The
	// limits of the namespace apply. A longer
	// value renews the assignment, a shorter one shortens it. Required for
	// both kinds (a rule on the spec); ignored once a Lifetime is active.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="self.matches('^([0-9]+([.][0-9]+)?(ns|us|µs|ms|s|m|h))+$') && duration(self) > duration('0s')",message="spec.duration is not a positive duration such as 72h"
	Duration *metav1.Duration `json:"duration,omitempty"`

	// Requester records who asked for the assignment. It is set by the portal
	// or written by the author of the manifest.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Requester string `json:"requester,omitempty"`

	// Approval is an administrator's decision on a Lifetime request: only the
	// portal (for a holder of the administrator marker, on update) and
	// cluster administrators set it. It cannot change once set.
	// +optional
	Approval *Approval `json:"approval,omitempty"`

	// OpenShiftAI marks the reservation for OpenShift AI: a workbench or a
	// model server of this namespace whose hardware profile has the name of
	// the reservation's claim (status.claimName) gets its GPU. It has an
	// effect only while an administrator has switched the OpenShift AI option
	// on. It can be set only in a pool that is open to OpenShift AI (GPUPool
	// spec.openshiftAI), and cleared at any time; clearing it stops new use
	// only, and is no access control: work that has the claim keeps it until
	// it names another hardware profile or the reservation ends.
	// +optional
	OpenShiftAI bool `json:"openshiftAI,omitempty"`
}

// WholeCards reports whether the reservation asks for whole cards (no
// spec.memory) and how many: spec.cards, else one.
func (s GPUReservationSpec) WholeCards() (int32, bool) {
	switch {
	case s.Memory != nil:
		return 0, false
	case s.Cards != nil:
		return *s.Cards, true
	}
	return 1, true
}

// SliceSize is spec.memory, or zero on a request of whole cards.
func (s GPUReservationSpec) SliceSize() resource.Quantity {
	if s.Memory == nil {
		return resource.Quantity{}
	}
	return s.Memory.DeepCopy()
}

// GPUReservationPhase is the lifecycle phase of a GPUReservation.
// +kubebuilder:validation:Enum=Pending;Reserved;Expired;Releasing;Failed
type GPUReservationPhase string

const (
	// PhasePending means the claim has been created but no device is allocated yet.
	PhasePending GPUReservationPhase = "Pending"
	// PhaseReserved means a device is allocated and reserved for the assignment.
	PhaseReserved GPUReservationPhase = "Reserved"
	// PhaseExpired means the duration has elapsed.
	PhaseExpired GPUReservationPhase = "Expired"
	// PhaseReleasing means the claim is being released.
	PhaseReleasing GPUReservationPhase = "Releasing"
	// PhaseFailed means the assignment cannot be fulfilled.
	PhaseFailed GPUReservationPhase = "Failed"
)

// Condition types of a GPUReservation.
const (
	// ConditionReserved is true while a device is reserved for the assignment.
	ConditionReserved = "Reserved"
	// ConditionExpired is true once the duration has elapsed.
	ConditionExpired = "Expired"
	// ConditionReleased is false while a deleted assignment still holds its claim.
	ConditionReleased = "Released"
	// ConditionReclaimed is True (reason Reclaimed, message "Reclaimed now:
	// <reason>") once the controller applied a reclaim (AnnotationReclaim) to
	// the deleted reservation: it moved the stop date to now. Only the
	// controller writes it; the end reason Reclaimed and the portal's notice
	// follow it, never the annotation alone.
	ConditionReclaimed = "Reclaimed"
	// ConditionTeamAccess tells whether the assignment's namespace still
	// gives it GPU access through its team: the namespace carries the team
	// label with the value status.team, and the team is not switched off. It
	// is set on admitted assignments only. An assignment that lost access
	// keeps running until it expires and cannot be renewed. Unknown
	// (SettingsUnreadable, TeamUnreadable) while the key or the team's
	// GPUTeams cannot be read.
	ConditionTeamAccess = "TeamAccess"
	// ConditionPoolEnabled tells whether the assignment's pool is switched on
	// (GPUPool spec.enabled; a missing GPUPool counts as on). It is set on
	// admitted assignments only. An assignment of a pool switched off keeps
	// running until it expires.
	ConditionPoolEnabled = "PoolEnabled"
	// ConditionPoolAccess tells whether the pool is open to the assignment's
	// team: a default pool the team has not switched off, or a pool granted
	// to it. True (PoolOpen); False (SwitchedOff, NotGranted, NoLevel,
	// BelowLevel); Unknown
	// (AccessUnreadable) while the GPUPool or GPUTeam list cannot be read.
	// Set on admitted assignments only. Renewal is held while it is False.
	ConditionPoolAccess = "PoolAccess"
	// ConditionWithinQuota tells whether the team's holdings in the pool are
	// within its limit. True (WithinQuota); False (OverQuota, or
	// OverNamespaceCap when the namespace's own cap is passed). Renewal is
	// held while it is False.
	ConditionWithinQuota = "WithinQuota"
	// ConditionLifetime is set on kind Lifetime only. True (LifetimeActive):
	// approved and activated within the team's lifetime limit, it never
	// expires. False: AwaitingApproval, ApprovalRefused, OverLifetimeLimit
	// (approved, no room yet) or NotRenewable (approved while a team, pool or
	// level rule is broken); it runs as Timed meanwhile. RequestClosed: the
	// reservation was released for inactivity or its Expired grace ended
	// before the request became active.
	ConditionLifetime = "Lifetime"
	// ConditionDurationAllowed tells whether the reservation's end date is
	// within the maximum of the namespace's level, counted as its duration. True
	// (WithinMaximum); False (MaximumLowered: the maximum was lowered below
	// it, so the reservation keeps its end date and cannot be extended;
	// NodeLeftPool: more time is stored and not granted while the GPU's node
	// is out of the pool);
	// Unknown (SettingsUnreadable: no level, or its maximum not known). Set
	// on admitted reservations that are not active Lifetimes. Renewal is held
	// while it is not True.
	ConditionDurationAllowed = "DurationAllowed"
	// ConditionIdle tells whether the reservation's GPU has had no activity
	// for the idle threshold (the setting idleThreshold). True (NoActivity);
	// False (Active); Unknown (SourceUnavailable) while its usage cannot be
	// measured. Absent when the controller has no activity source. The flag
	// itself releases nothing (see IdleReleaseScheduled).
	ConditionIdle = "Idle"
	// ConditionIdleReleaseScheduled tells whether an idle reservation will be
	// released for inactivity (the settings idleRelease and
	// idleReleaseDelay): True (ReleaseScheduled) from the warning, a lead
	// before status.usage.releaseAt; False (IdleReleaseCancelled) once a
	// scheduled release is withdrawn, the message saying why (GPU activity,
	// usage unknown, the release switched off, an active Lifetime, a timed
	// expiry first). Absent until a release is first scheduled. An active
	// Lifetime reservation is never released for inactivity.
	ConditionIdleReleaseScheduled = "IdleReleaseScheduled"
	// ConditionDevicePublished is False (DeviceNotPublished) on a Reserved
	// reservation whose device the driver no longer publishes (a re-cut of
	// the card and a restart of the driver, or a card fault), and
	// True (DevicePublished) once it is published again. Absent while the
	// device was always published. Nothing is deleted or placed again; the
	// reservation counts until deleted and cannot be renewed while False.
	ConditionDevicePublished = "DevicePublished"
	// ConditionPodsStopWarning is True (StopSoon) once the users were warned
	// that the pods still using the claim are stopped at status.podsStopAt:
	// a lead before that date (half the stop delay, at most a day), and only
	// while pods use the claim. It is set once, with a Warning event, and
	// removed with the date (a renewal). Absent until the warning.
	ConditionPodsStopWarning = "PodsStopWarning"
	// ConditionCardHealthy is False on a Reserved reservation whose card the
	// driver reports unhealthy (a NoSchedule or NoExecute taint on a device
	// of the card: MemoryErrors, OffBus, Other) or of which no device is
	// published any more (Gone: off the bus; a re-cut is DevicePublished
	// alone), and True (Recovered) once it is healthy again and its device is
	// published. Absent
	// while the card was always healthy. Nothing is deleted or placed again;
	// the reservation counts until deleted and cannot be renewed while False.
	ConditionCardHealthy = "CardHealthy"
)

// Reasons of condition CardHealthy (False: the card's health, as
// inventory.Health names it; True: Recovered), and its events.
const (
	ReasonCardMemoryErrors = "MemoryErrors"
	ReasonCardOffBus       = "OffBus"
	ReasonCardOther        = "Other"
	ReasonCardGone         = "Gone"
	ReasonCardRecovered    = "Recovered"
	// EventCardUnhealthy (Warning) and EventCardRecovered (Normal) are the
	// reasons of the events on the transitions.
	EventCardUnhealthy = "CardUnhealthy"
	EventCardRecovered = "CardRecovered"
)

// ConditionOpenShiftAIReady tells whether OpenShift AI offers the
// reservation's hardware profile. True (ProfileReady): a user finds it in
// OpenShift AI. False: why not, and what is done about it. Absent on a
// reservation that is not marked (spec.openshiftAI).
const ConditionOpenShiftAIReady = "OpenShiftAIReady"

// Reasons of condition OpenShiftAIReady.
const (
	ReasonProfileReady = "ProfileReady"
	// ReasonProfilePending: the profile is made in a moment.
	ReasonProfilePending = "ProfilePending"
	// ReasonProfileNotReserved: the reservation has no GPU yet.
	ReasonProfileNotReserved = "NotReserved"
	// ReasonProfileEnded: the reservation expired or is being released.
	ReasonProfileEnded = "ReservationEnded"
	// ReasonOptionOff: the OpenShift AI option is off, or not installed yet.
	ReasonOptionOff = "OptionOff"
	// ReasonProfilePoolNotOpen: the reservation's pool is not open to OpenShift
	// AI (GPUPool spec.openshiftAI), or has no GPUPool. Of this condition; the
	// same word on condition Reserved is about the team (ReasonPoolNotOpen).
	ReasonProfilePoolNotOpen = "PoolNotOpen"
	// ReasonKueueProject: Kueue manages the project, and OpenShift AI then
	// lists the hardware profiles of queues only.
	ReasonKueueProject = "KueueProject"
	// ReasonNotMarked: the mark is gone, but the profile could not be disabled
	// yet. Once it is, the condition goes.
	ReasonNotMarked = "NotMarked"
	// ReasonProfileNameTaken: a profile of that name exists which the
	// controller did not make for this reservation.
	ReasonProfileNameTaken = "NameTaken"
	// ReasonProfileWriteFailed: the profile is not offered yet and could not be
	// read or written; it is tried again. One that is offered stays so (True)
	// while it cannot be read or repaired, and one that is to be disabled gives
	// the reason for that.
	ReasonProfileWriteFailed = "WriteFailed"
)

// ConditionMaintenance is True on a reservation that holds a device of a
// card in maintenance (GPUPool spec.maintenance) and runs past the date:
// Scheduled before it, InProgress from it; False (Cleared) once the entry
// is removed or no longer concerns it. Absent on a reservation never
// concerned. Nothing is stopped: the reservation keeps running and its
// renewals end at the date at the latest.
const ConditionMaintenance = "Maintenance"

// Reasons of condition Maintenance, and its events.
const (
	ReasonMaintenanceScheduled  = "Scheduled"
	ReasonMaintenanceInProgress = "InProgress"
	ReasonMaintenanceCleared    = "Cleared"
	// EventMaintenanceScheduled (Warning: set or the date moved),
	// EventMaintenanceStarted (Warning: the date passed while it runs) and
	// EventMaintenanceCleared (Normal).
	EventMaintenanceScheduled = "MaintenanceScheduled"
	EventMaintenanceStarted   = "MaintenanceStarted"
	EventMaintenanceCleared   = "MaintenanceCleared"
)

// Reasons of condition DevicePublished.
const (
	ReasonDevicePublished    = "DevicePublished"
	ReasonDeviceNotPublished = "DeviceNotPublished"
)

// Reasons of condition Idle.
const (
	ReasonNoActivity        = "NoActivity"
	ReasonActive            = "Active"
	ReasonSourceUnavailable = "SourceUnavailable"
)

// Reasons of condition IdleReleaseScheduled, and of condition Expired for a
// reservation released for inactivity.
const (
	ReasonReleaseScheduled     = "ReleaseScheduled"
	ReasonIdleReleaseCancelled = "IdleReleaseCancelled"
	// ReasonIdleReleased: Expired True because the reservation was released
	// for inactivity at status.usage.releaseAt; its deletion date is that
	// date, with no grace added, and a renewal does not undo it.
	ReasonIdleReleased = "IdleReleased"
)

// Condition reasons of a GPUReservation.
const (
	// ReasonAllocated means the claim has an allocated device.
	ReasonAllocated = "Allocated"
	// ReasonUnschedulable means no device matches the request.
	ReasonUnschedulable = "Unschedulable"
	// ReasonDurationElapsed means the duration has passed.
	ReasonDurationElapsed = "DurationElapsed"
	// ReasonRejected means the controller refused the assignment, for example
	// because the duration is too long.
	ReasonRejected = "Rejected"
	// ReasonWaitingForAllocation means the claim exists but no device is allocated
	// yet, or the node has not let go of the controller's allocation pod yet.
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
	// ReasonNoDevicePublished is a pending reason of condition Reserved: the
	// pool's driver publishes no device at all right now (a GPU node down or
	// restarting), so the size cannot be judged; the reservation waits for
	// the driver to publish again (decision 50).
	ReasonNoDevicePublished = "NoDevicePublished"
	// ReasonNoCapacity means the pool offers the size but no device of that
	// size is free now; the reservation waits for a release.
	ReasonNoCapacity = "NoCapacity"
	// ReasonDeviceClassNotFound means the DeviceClass of the pool does not exist.
	ReasonDeviceClassNotFound = "DeviceClassNotFound"
	// ReasonNameConflict means an object with the claim or allocation pod name
	// exists and is not controlled by the reservation.
	ReasonNameConflict = "NameConflict"
	// ReasonPodRejected means the API server refused the allocation pod, for
	// example because of the namespace's quota or LimitRange.
	ReasonPodRejected = "PodRejected"
	// ReasonQueued means another request for the same pool is being placed;
	// the assignment waits its turn, in creation order, before its claim is
	// created (--serialize-per-pool).
	ReasonQueued = "Queued"
	// ReasonMarkingTooLarge means the cards of the pool reserved for
	// whole-card use (spec.wholeCardOnlyCards of its GPUPool) are too many to
	// rule out in one claim selector, so no claim is created until an
	// administrator shortens the list.
	ReasonMarkingTooLarge = "MarkingTooLarge"
	// ReasonUnmanagedCardUnnamed means a card of the pool on a node outside
	// OpenGPUaaS (label opengpuaas.io/managed=false) lacks the card
	// attribute, so a claim cannot rule it out: no claim is created on the
	// pool until the card can be named or its node is back (decision 88).
	ReasonUnmanagedCardUnnamed = "UnmanagedCardUnnamed"
	// ReasonClaimInUse means pods still use the claim of a deleted assignment.
	ReasonClaimInUse = "ClaimInUse"
	// ReasonStopSoon (PodsStopWarning True): the pods still using the claim
	// are stopped at status.podsStopAt, within the warning lead.
	ReasonStopSoon = "StopSoon"
	// ReasonWaitingForClaimDeletion means the reservation is removed and the
	// claim is being deleted.
	ReasonWaitingForClaimDeletion = "WaitingForClaimDeletion"
	// ReasonClaimOrphaned (Released False) means the claim of a deleted
	// assignment lost its owner reference (a delete with orphan propagation)
	// but still holds the assignment's reservation: the controller may no
	// longer release it, so the assignment stays, billed and counted, until a
	// cluster administrator frees the claim and removes the finalizer
	// (decision 54).
	ReasonClaimOrphaned = "ClaimOrphaned"
	// ReasonTeamMember (TeamAccess True) means the namespace carries the team
	// label with the value status.team and the team is switched on.
	ReasonTeamMember = "TeamMember"
	// ReasonNoTeamLabel means the namespace carries no team label, or an
	// empty one: a new assignment is refused (condition Reserved, phase
	// Failed); an admitted one runs until it expires and cannot be renewed
	// (TeamAccess False).
	ReasonNoTeamLabel = "NoTeamLabel"
	// ReasonTeamChanged (TeamAccess False) means the namespace's team label
	// now holds another team than status.team: the assignment runs until it
	// expires and cannot be renewed. It clears if the namespace moves back.
	ReasonTeamChanged = "TeamChanged"
	// ReasonTeamDisabled means a GPUTeam of the team has spec.enabled false:
	// a reserved assignment runs until it expires and cannot be renewed
	// (TeamAccess False), and a pending one waits (condition Reserved) until
	// the team is switched on.
	ReasonTeamDisabled = "TeamDisabled"
	// ReasonSettingsUnreadable means the controller cannot read the team
	// label key (the policy parameters): nothing is flagged as broken, a
	// renewal is held and a new placement waits until it can be read
	// (TeamAccess Unknown; condition Reserved of an assignment not yet
	// admitted).
	ReasonSettingsUnreadable = "SettingsUnreadable"
	// ReasonTeamUnreadable means the key was read but the team's GPUTeams
	// cannot be: whether the team is switched on is not known (TeamAccess
	// Unknown). A renewal is held and a new placement waits (condition
	// Reserved of an assignment not yet placed); nothing is flagged as broken.
	ReasonTeamUnreadable = "TeamUnreadable"
	// ReasonPoolEnabled means the assignment's pool is switched on.
	ReasonPoolEnabled = "PoolEnabled"
	// ReasonPoolDisabled means an administrator switched the pool off: a
	// reserved assignment runs until it expires and cannot be renewed, and a
	// pending one waits (condition Reserved) until the pool is switched on.
	ReasonPoolDisabled = "PoolDisabled"
	// ReasonNoPriceInForce means that a managed pool is closed because no price
	// is in force for what the assignment asks (0, written, is one): it waits,
	// or runs until it expires, as in a pool switched off.
	ReasonNoPriceInForce = "NoPriceInForce"
	// ReasonCurrencyUnread is ReasonNoPriceInForce while there is a price whose
	// currency is not known yet.
	ReasonCurrencyUnread = "CurrencyUnread"
	// ReasonPoolBeingRemoved means the assignment's pool is being removed (its
	// GPUPoolClass is deleted): a reserved assignment runs until it expires and
	// cannot be renewed; a pending one never gets a GPU there, so its user
	// deletes it (condition Reserved).
	ReasonPoolBeingRemoved = "PoolBeingRemoved"
	// ReasonPoolUnreadable means the pool's GPUPool cannot be read: whether
	// the pool is switched on is not known, and a renewal is held until it is.
	ReasonPoolUnreadable = "PoolUnreadable"
	// ReasonPoolOpen (PoolAccess True) means the pool is open to the team.
	ReasonPoolOpen = "PoolOpen"
	// ReasonSwitchedOff (PoolAccess False) means the team's GPUTeam has
	// access Off for the pool.
	ReasonSwitchedOff = "SwitchedOff"
	// ReasonNotGranted (PoolAccess False) means the pool is not a default
	// pool and the team has not been granted it.
	ReasonNotGranted = "NotGranted"
	// ReasonAccessUnreadable (PoolAccess Unknown) means the GPUPool or
	// GPUTeam list cannot be read.
	ReasonAccessUnreadable = "AccessUnreadable"
	// ReasonWithinQuota (WithinQuota True) means the team is within its limit.
	ReasonWithinQuota = "WithinQuota"
	// ReasonOverQuota is the reason of condition WithinQuota False, and the
	// terminal (Failed) reason of condition Reserved: the request would take
	// the team past its limit in the pool. No queue for quota.
	ReasonOverQuota = "OverQuota"
	// ReasonOverNamespaceCap (WithinQuota False) means the namespace passed
	// the cap its team's administrator set on it. It is also a terminal
	// (Failed) reason of condition Reserved: the request would take the
	// namespace past its cap in the pool. No queue for quota.
	ReasonOverNamespaceCap = "OverNamespaceCap"
	// ReasonOverCreationLimit is a terminal (Failed) reason of condition
	// Reserved: the namespace created the administrator's limit of
	// reservations in the hour before this one (decision 32). Final: the
	// controller never admits it later.
	ReasonOverCreationLimit = "OverCreationLimit"
	// ReasonOverStock is a terminal (Failed) reason of condition Reserved:
	// the namespace already holds the administrator's limit of
	// reservations (reservationsPerNamespace, F3). Final: the controller
	// never admits it later, and deletes it after refusedReservationTTL.
	ReasonOverStock = "OverStock"
	// ReasonOverWaitingLimit is a terminal (Failed) reason of condition
	// Reserved: the request would join its pool's waiting list past its
	// team's limit there, the team's quota counting its requests already
	// waiting in that list, or the administrator's count waitingPerTeam
	// (decision 80). No queue for it, as for quota.
	ReasonOverWaitingLimit = "OverWaitingLimit"
	// ReasonPoolNotOpen is a pending reason of condition Reserved: the pool is
	// not open to the team; it waits until an administrator opens it.
	ReasonPoolNotOpen = "PoolNotOpen"
	// ReasonNamespaceResourceQuota is a pending reason of condition Reserved:
	// a ResourceQuota of the site on the device class made the API server
	// refuse the claim; the controller retries.
	ReasonNamespaceResourceQuota = "NamespaceResourceQuota"
	// ReasonQuotaHeldByUnpublished is a pending reason of condition Reserved:
	// the request is over its team's quota or its namespace's cap only
	// because of the team's reservations flagged DevicePublished False (their
	// node gone, a re-cut or a card fault). They still count, so it waits
	// until they are deleted or expire instead of failing OverQuota
	// (decision 71).
	ReasonQuotaHeldByUnpublished = "QuotaHeldByUnpublished"
	// ReasonRenewed is the reason of the Normal event recorded when a change
	// of spec.duration moves the expiry later, and of the Expired condition
	// turned False when an expired assignment is renewed.
	ReasonRenewed = "Renewed"
	// ReasonShortened is the reason of the Normal event recorded when a
	// change of spec.duration moves the expiry earlier.
	ReasonShortened = "Shortened"
	// ReasonRenewalCapped is the reason of the Warning event recorded when an
	// extension asks for more than the level's maximum allows and the
	// expiry, already at that bound or later, does not move.
	ReasonRenewalCapped = "RenewalCapped"
	// ReasonTooManyCards is a terminal (Failed) reason of condition Reserved:
	// no node of the whole-card pool holds spec.cards cards.
	ReasonTooManyCards = "TooManyCards"
	// ReasonPoolModeMismatch is a terminal (Failed) reason of condition
	// Reserved for a reservation without a claim: it asks for a size on a
	// whole-card pool, or for cards on a sliced pool (a pool whose mode
	// changed, or a write admission did not see).
	ReasonPoolModeMismatch = "PoolModeMismatch"
	// ReasonCardMemoryUnknown is a pending reason of condition Reserved: the
	// cards of the whole-card pool differ in memory, so what a request of
	// whole cards counts against the quota is not known; it waits.
	ReasonCardMemoryUnknown = "CardMemoryUnknown"
	// ReasonMIGModeMismatch is a pending reason of condition Reserved: the
	// cluster's MIG mode and what the pool's driver publishes disagree (or
	// the driver publishes both), so no new reservation is placed on the
	// pool; it waits until an administrator aligns them.
	ReasonMIGModeMismatch = "MIGModeMismatch"
	// ReasonNoLevel means the namespace carries no GPU service level, or one
	// that is not configured: a new reservation is refused (condition
	// Reserved, phase Failed); for an admitted one it is the PoolAccess False
	// reason, and it cannot be renewed.
	ReasonNoLevel = "NoLevel"
	// ReasonBelowLevel (PoolAccess False) means the pool opens at a higher
	// service level than the namespace's, and the team was not granted it.
	ReasonBelowLevel = "BelowLevel"
	// ReasonLifetimeActive (Lifetime True) means an administrator approved
	// the Lifetime request and it fits the team's lifetime limit: it never
	// expires.
	ReasonLifetimeActive = "LifetimeActive"
	// ReasonAwaitingApproval (Lifetime False) means no administrator has
	// decided yet: it runs as Timed until its end date meanwhile.
	ReasonAwaitingApproval = "AwaitingApproval"
	// ReasonApprovalRefused (Lifetime False) means an administrator refused
	// the request (the message is the reason): it runs as Timed to its end.
	ReasonApprovalRefused = "ApprovalRefused"
	// ReasonOverLifetimeLimit means the team's active Lifetime reservations
	// in the pool leave no room: an approved request runs as Timed until
	// there is (Lifetime False); on an active Lifetime after the limit was
	// lowered it is information only (WithinQuota False).
	ReasonOverLifetimeLimit = "OverLifetimeLimit"
	// ReasonNotRenewable (Lifetime False) means the request was approved
	// while a team, pool or level rule is broken; the message names the rule.
	ReasonNotRenewable = "NotRenewable"
	// ReasonRequestClosed (Lifetime False) means the request, not active,
	// was closed because its reservation was released for inactivity or its
	// Expired grace ended (decision 28); the message says which. Nothing
	// decides or activates it any more.
	ReasonRequestClosed = "RequestClosed"
	// ReasonWithinMaximum (DurationAllowed True) means the end date is
	// within the maximum of the namespace's level.
	ReasonWithinMaximum = "WithinMaximum"
	// ReasonMaximumLowered (DurationAllowed False) means the end date is
	// beyond the level's current maximum, lowered since: the reservation
	// keeps its end date (decision 20) and cannot be extended.
	ReasonMaximumLowered = "MaximumLowered"
	// ReasonNodeLeftPool (DurationAllowed False) means that a longer duration
	// is stored and not granted: the reservation's GPU is on a node that is
	// no longer in its pool. The end date stays; the time is granted when the
	// node is in the pool again.
	ReasonNodeLeftPool = "NodeLeftPool"
	// ReasonNoExpiry (Expired False) means the reservation is an active
	// Lifetime: it has no end date.
	ReasonNoExpiry = "NoExpiry"
	// ReasonStoppingPods means the assignment's deletion date has passed
	// and the controller is stopping the pods that still use its claim
	// (condition Released false), before it releases the claim.
	ReasonStoppingPods = "StoppingPods"
	// ReasonReclaimed (Released False, Reclaimed True) means the controller
	// applied a reclaim of the deleted reservation (AnnotationReclaim): its
	// stop date is now, and the pods that use its claim are stopped at once.
	ReasonReclaimed = "Reclaimed"
)

// AnnotationReclaim on a GPUReservation asks, once the reservation is
// deleted, that the pods using its claim be stopped now rather than at the
// usual stop date ("Reclaim now", docs/architecture.md, section 5). Its value
// is JSON {"at": RFC 3339 time, "reason": one line of at most 200
// characters}. It counts only for the deletion it was written for: when "at"
// is at most 10 minutes before the deletion, or after it. On a reservation
// that is not deleted, or with an older "at", it does nothing.
const AnnotationReclaim = "opengpuaas.io/reclaim"

// PoolDisabledMessage says that a pool is switched off; %s is the pool's
// name. The controller and the portal give this reason in the same words
// (gpureservation-pool-policy writes its own copy).
const PoolDisabledMessage = "pool %s is switched off by an administrator"

// TeamDisabledMessage says that a team is switched off; %s is the team. The
// controller and the portal give this reason in the same words
// (gpureservation-team-policy writes its own copy).
const TeamDisabledMessage = "team %s is switched off by an administrator"

// GPUReservationStatus is the observed state of a GPUReservation.
type GPUReservationStatus struct {
	// Phase is the lifecycle phase.
	// +optional
	Phase GPUReservationPhase `json:"phase,omitempty"`

	// ClaimName is the name of the ResourceClaim created for the assignment.
	// +optional
	ClaimName string `json:"claimName,omitempty"`

	// OpenShiftAIProfile names the OpenShift AI hardware profile, in this
	// namespace, that the controller keeps enabled for the reservation. It
	// is set before the profile is made or enabled and cleared after it is
	// disabled: a reservation without it has no enabled profile. Whether
	// OpenShift AI offers the profile is condition OpenShiftAIReady.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	OpenShiftAIProfile string `json:"openshiftAIProfile,omitempty"`

	// Device is the name of the allocated device. It is informational.
	// +optional
	Device string `json:"device,omitempty"`

	// Devices are every allocated device, for a reservation of several
	// whole cards; device, resourcePool, model and card keep the first one.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=128
	Devices []string `json:"devices,omitempty"`

	// ResourcePool is the driver's resource pool that holds the allocated
	// device, usually the node. Device names are unique only within a
	// resource pool, so a node-local driver reuses them on every node.
	// On assignments reserved before the field existed it fills in on their
	// next reconcile while reserved, which sets it every time.
	// +optional
	ResourcePool string `json:"resourcePool,omitempty"`

	// Node is the node of the allocated devices (all on one node), read
	// from the driver's ResourceSlices at placement; informational, display
	// data. Absent when the driver names no single node.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Node string `json:"node,omitempty"`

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

	// Team is the value of the namespace's team label when the controller
	// admitted the assignment. It is never changed afterwards: a namespace
	// that moves to another team keeps its assignments bound to this one,
	// and they can then no longer be renewed (condition TeamAccess).
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Team string `json:"team,omitempty"`
	// ReadableDevice names the allocated device the way the portal does, for
	// example "SIM-A-80GB #1, 20 GB slice": the pool's display name or model,
	// the card's number in the pool, and the size. It is recomputed on each
	// reconcile while reserved, so a renumbering of the cards or a new
	// display name shows after the next one.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	ReadableDevice string `json:"readableDevice,omitempty"`

	// Notified holds up to eight local notice markers, oldest
	// first. The served marker, latest idle stretch and current stop markers
	// survive eviction. A marker records its cause, not a webhook delivery result.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=8
	Notified []string `json:"notified,omitempty"`

	// ExpiresAt is when the assignment ends.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// ReservedAt is when the reservation first held a device (condition
	// Reserved first True), set once when the controller counts durations
	// from Reserved (reservationDurationFrom, decision 85): the duration and
	// the level maximum then count from it. Never moved, not even by a lost
	// and re-placed hold. Absent: they count from the creation, as for a
	// reservation that held before the setting.
	// +optional
	ReservedAt *metav1.Time `json:"reservedAt,omitempty"`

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

	// PodsStopAt is when the controller stops the pods that still use the
	// claim (decision 65). After a release: the release plus the
	// controller's --release-stop-delay, or an earlier stop date already
	// published. After an expiry: expiresAt plus --expiry-stop-delay, at
	// most deleteAfter; the reservation stays, renewable and counted in its
	// team's quota, until deleteAfter. An expiry's date only moves later
	// once published, and a renewal clears it. Absent when no stop is
	// scheduled.
	// +optional
	PodsStopAt *metav1.Time `json:"podsStopAt,omitempty"`

	// HoldEndedAt is when the reservation last stopped holding a device
	// (condition Reserved turned False). It stays when the reservation is
	// placed again. Absent while the reservation never stopped holding.
	//
	// Deprecated: replaced by pendingCloses (decision 86). Still written and
	// read for one release, so that a downgraded controller closes a missed
	// hold there (decision 78).
	// +optional
	HoldEndedAt *metav1.Time `json:"holdEndedAt,omitempty"`

	// PendingCloses are the holds that ended (condition Reserved turned from
	// True) and that the billing record may not show yet. Each is added in
	// the status write that ends its hold and dropped once the record shows
	// it. The record writes them in the order held when its store answers, so
	// every hold of a store outage is billed and the time between two holds
	// is not (decision 86). At most 16 (MaxPendingCloses): a later end is not
	// kept, and a BillingHoldNotRecorded Warning (reason pending_full) says
	// so.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	PendingCloses []PendingClose `json:"pendingCloses,omitempty"`

	// BillingPausedAt is when the billing of a hold last paused because its
	// card turned unhealthy (condition CardHealthy False, billing setting
	// billingPauseWhileCardUnhealthy, decision 85): its interval closed there
	// (close reason CardUnhealthy) and the next opens when CardHealthy turns
	// True. It belongs to the current or last hold, whatever its date says (the
	// controller's clock can change during a hold): it goes when condition
	// Reserved turns True. Absent while that hold never paused.
	// Of several whole cards only the unhealthy ones pause (cardStates): it is
	// when the number of billed cards last changed downwards or upwards, the
	// end of the interval before, and billedSince is the start of the next.
	// +optional
	BillingPausedAt *metav1.Time `json:"billingPausedAt,omitempty"`

	// CardStates are the cards of a reservation of several whole cards, in the
	// order of devices, as the billing pause follows them. Absent for one card
	// or a slice, whose billing follows condition CardHealthy.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=8
	CardStates []CardState `json:"cardStates,omitempty"`

	// BilledSince is when the current number of billed cards of a reservation
	// of several whole cards began: the start of its interval in the billing
	// record. Absent while the number never changed since condition Reserved
	// turned True.
	// +optional
	BilledSince *metav1.Time `json:"billedSince,omitempty"`

	// ClaimCreated is when the claim of the current or last hold was created,
	// by the API server's clock: the hold started after it, whatever the
	// controller's clock says (decision 103).
	// +optional
	ClaimCreated *metav1.Time `json:"claimCreated,omitempty"`

	// Undated is true when the current or last billed hold began or ended while
	// the controller had no time of the API server to check its own clock with
	// (decision 103): its hours are not charged. Absent otherwise: when the
	// controller's clock is wrong, the turns have the API server's time.
	// +optional
	Undated bool `json:"undated,omitempty"`

	// Consumers lists the pods currently using the claim.
	// +optional
	// +listType=set
	Consumers []string `json:"consumers,omitempty"`

	// Usage is what the reservation does with its GPU, as the controller's
	// activity source measures it. Absent when no source is configured.
	// +optional
	Usage *GPUReservationUsage `json:"usage,omitempty"`

	// Waiting is the reservation's place in the waiting list of its pool and
	// size (or the pool's whole cards) while it waits for capacity (Reserved
	// False, NoCapacity); absent otherwise. The list is in creation order.
	// Informational and best effort: it is output only, never read back.
	// +optional
	Waiting *GPUReservationWaiting `json:"waiting,omitempty"`

	// JoinedWaitingListAt is when the reservation first had a place on a
	// waiting list. Set once by the controller and never cleared: a
	// reservation that had a place is never judged again by the bound on a
	// team's waiting requests (decision 80), whatever made it leave the list
	// for a while. Absent while it never waited for capacity.
	// +optional
	JoinedWaitingListAt *metav1.Time `json:"joinedWaitingListAt,omitempty"`

	// ObservedGeneration is the generation the status was computed from.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions describe the assignment in detail.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// MaxPendingCloses bounds status.pendingCloses (its MaxItems).
const MaxPendingCloses = 16

// PendingClose is a hold that ended, [Start, End), for the billing record.
type PendingClose struct {
	// Start is when the hold began: the last turn of condition Reserved to
	// True before it ended, or the card's recovery after a pause.
	Start metav1.Time `json:"start"`
	// End is when condition Reserved turned from True, or when the billing
	// paused for an unhealthy card (status.billingPausedAt).
	End metav1.Time `json:"end"`
	// Reason is the close reason of its interval in the billing record:
	// Released, AllocationLost, CardUnhealthy or CardRecovered.
	// +kubebuilder:validation:MaxLength=64
	Reason string `json:"reason"`
	// ClaimCreated is the creation of the hold's claim (status.claimCreated),
	// and Undated tells that its start or its end is not sure
	// (status.undated).
	// +optional
	ClaimCreated *metav1.Time `json:"claimCreated,omitempty"`
	// +optional
	Undated bool `json:"undated,omitempty"`
	// PausedCards is how many of several whole cards were not billed during
	// the hold (pausedCards of its interval).
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=7
	PausedCards int32 `json:"pausedCards,omitempty"`
}

// CardState is one card of a reservation of several whole cards.
type CardState struct {
	// Device is the allocated device, as in status.devices.
	// +kubebuilder:validation:MaxLength=128
	Device string `json:"device"`
	// Card is its physical card (as status.card), kept when the device leaves
	// the driver's ResourceSlices.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	Card string `json:"card,omitempty"`
	// Unhealthy is true from its fault until it is healthy and published again.
	// +optional
	Unhealthy bool `json:"unhealthy,omitempty"`
	// UnhealthySince is when an unhealthy card that is still billed failed
	// during the hold: the billing setting was off, and the card pauses from
	// here if it is turned on. Absent for a card that was unhealthy when it was
	// given: that one is billed until it has recovered once.
	// +optional
	UnhealthySince *metav1.Time `json:"unhealthySince,omitempty"`
	// BillingPaused is true while the card is not billed.
	// +optional
	BillingPaused bool `json:"billingPaused,omitempty"`
}

// GPUReservationWaiting is a place in a waiting list: Position 1 is the next
// in line, Length counts the reservations of the list, this one included, as
// of the last time this reservation was reconciled: another one joining or
// leaving does not rewrite it, so Length may be out of date. The portal shows
// the position only.
type GPUReservationWaiting struct {
	// +kubebuilder:validation:Minimum=1
	Position int32 `json:"position"`
	// +kubebuilder:validation:Minimum=1
	Length int32 `json:"length"`
}

// GPUReservationUsage is the GPU use of a reservation over its life. The
// figures are written at most every 5 minutes, and at once when the idle
// state, a peak or the suggested size changes.
type GPUReservationUsage struct {
	// PeakGPUPercent is the highest GPU activity seen, in percent.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	PeakGPUPercent *int32 `json:"peakGPUPercent,omitempty"`
	// AverageGPUPercent is the mean GPU activity over the time measured.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	AverageGPUPercent *int32 `json:"averageGPUPercent,omitempty"`
	// PeakMemory is the highest GPU memory used.
	// +optional
	PeakMemory *resource.Quantity `json:"peakMemory,omitempty"`
	// GPUSeconds is the activity-weighted time measured (mean percent times
	// the time, over 100). Best effort: a controller restart loses at most 5
	// minutes of it.
	// +optional
	GPUSeconds int64 `json:"gpuSeconds,omitempty"`
	// ObservedSeconds is the time measured.
	// +optional
	ObservedSeconds int64 `json:"observedSeconds,omitempty"`
	// LastActivity is the end of the last measured window with GPU activity
	// (a peak of 1 % or more).
	// +optional
	LastActivity *metav1.Time `json:"lastActivity,omitempty"`
	// IdleSince is when the current stretch without GPU activity began;
	// absent while the GPU is in use. A gap in the measurements restarts it.
	// +optional
	IdleSince *metav1.Time `json:"idleSince,omitempty"`
	// SuggestedSize is the smallest size the pool offers that holds
	// peakMemory, when it is smaller than the reserved size. Absent before
	// any GPU activity.
	// +optional
	SuggestedSize *resource.Quantity `json:"suggestedSize,omitempty"`
	// SampledAt is the end of the last measured window.
	// +optional
	SampledAt *metav1.Time `json:"sampledAt,omitempty"`
	// UnknownSince is when the measurements of this reservation stopped:
	// the source is unavailable or reports nothing for its device.
	// +optional
	UnknownSince *metav1.Time `json:"unknownSince,omitempty"`
	// ReleaseAt is when this idle Timed reservation will be released for
	// inactivity unless its GPU is used: published a warning lead before it
	// (condition IdleReleaseScheduled), it only moves later while it stands,
	// and it is removed when the release is withdrawn.
	// +optional
	ReleaseAt *metav1.Time `json:"releaseAt,omitempty"`
}

// GPUReservation assigns a GPU slice to a namespace for a limited time.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=gpur
// +kubebuilder:selectablefield:JSONPath=`.status.claimName`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Team",type=string,JSONPath=`.status.team`
// +kubebuilder:printcolumn:name="Kind",type=string,JSONPath=`.spec.kind`
// +kubebuilder:printcolumn:name="Approval",type=string,JSONPath=`.spec.approval.decision`,priority=1
// +kubebuilder:printcolumn:name="Pool",type=string,JSONPath=`.spec.pool`
// +kubebuilder:printcolumn:name="Memory",type=string,JSONPath=`.spec.memory`
// +kubebuilder:printcolumn:name="Cards",type=integer,JSONPath=`.spec.cards`
// +kubebuilder:printcolumn:name="Model",type=string,JSONPath=`.status.model`,priority=1
// +kubebuilder:printcolumn:name="GPU",type=string,JSONPath=`.status.readableDevice`
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.status.node`
// +kubebuilder:printcolumn:name="Device",type=string,JSONPath=`.status.device`,priority=1
// +kubebuilder:printcolumn:name="Expires",type=string,JSONPath=`.status.expiresAt`
// +kubebuilder:printcolumn:name="Idle",type=string,JSONPath=`.status.conditions[?(@.type=="Idle")].status`,priority=1
// +kubebuilder:printcolumn:name="Peak",type=string,JSONPath=`.status.usage.peakMemory`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type GPUReservation struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GPUReservationSpec   `json:"spec"`
	Status GPUReservationStatus `json:"status,omitempty"`
}

// GPUReservationList is a list of GPUReservation.
// +kubebuilder:object:root=true
type GPUReservationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GPUReservation `json:"items"`
}

func init() {
	SchemeBuilder.Register(addKnownTypes)
}
