package portal

import (
	"cmp"
	"net/url"
	"strconv"
	"strings"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// The words of the Problems list of Observe (F3): one table, keyed by the
// controller's reasons and by those the portal finds itself. A reason has a
// hint or the mark notProblem; TestProblemHintsCoverEveryReason fails for one
// that has neither.

// problemLevel is how bad a problem is; the zero value is no level.
type problemLevel int

const (
	levelWarning problemLevel = iota + 1
	levelError
)

func (l problemLevel) String() string {
	if l == levelError {
		return "Error"
	}
	return "Warning"
}

// toldBy is what tells that a problem exists, for the events: one the status
// tells too is read from the status, which also says when it is over.
type toldBy int

const (
	byStatus toldBy = iota
	// byEvent: only an event tells it, while its object exists.
	byEvent
	// byEventAfterEnd: the same, and it outlives its reservation.
	byEventAfterEnd
)

// problemHint is what the list says for a reason.
type problemHint struct {
	// What is the plain sentence; empty in the table when the History has one
	// for the reason (eventSentences).
	What string
	// Fix is what the administrator does about it.
	Fix   string
	Level problemLevel
	Told  toldBy
}

// notProblem marks a reason that the list leaves out: normal life, a choice
// of an administrator, or a state another page shows.
var notProblem = problemHint{}

// The problems the portal finds itself, from what it reads.
const (
	problemXidReported      = "XidReported"
	problemMemoryErrors     = "UncorrectedMemoryErrors"
	problemFiguresMissing   = "FiguresMissing"
	problemMIGLayoutFailed  = "MIGLayoutFailed"
	problemNodeNotReady     = "NodeNotReady"
	problemNodeWithoutCards = "NodeWithoutCards"
	problemNodeReturning    = "NodeReturning"
	problemPoolNotShown     = "PoolNotShown"
	problemPoolEmptied      = "PoolEmptied"
)

// maxRawReasonChars bounds an unknown reason, which an event's writer chooses.
const maxRawReasonChars = 64

// restartPlugin is the fix of a node whose driver publishes nothing.
const restartPlugin = "Check that the node is up, then restart the GPU driver's plugin pod on it."

// problemHints is the table. The controller's own event reasons are not
// exported: they are written as the events carry them.
var problemHints = map[string]problemHint{
	// Cards.
	v1alpha1.ReasonCardMemoryErrors: {Level: levelError,
		Fix: "Tell the teams that use the card, then put it in maintenance on Pools and cards. Reset or replace it once its reservations have ended."},
	v1alpha1.ReasonCardOffBus: {Level: levelError,
		Fix: "The node no longer sees the card. Restart the node once its reservations can stop. If the card does not come back, have it replaced."},
	v1alpha1.ReasonCardOther: {Level: levelError,
		Fix: "Read the GPU driver's log on the node to find the fault, then put the card in maintenance if it needs work."},
	v1alpha1.ReasonCardGone: {Level: levelError, Fix: restartPlugin},
	v1alpha1.PoolReasonCardsUnhealthy: {Level: levelError, What: eventSentences[v1alpha1.EventCardUnhealthy],
		Fix: "Open the pool on Pools and cards to see which card and why. The card takes no new reservation until it is healthy."},
	v1alpha1.ReasonDeviceNotPublished: {Level: levelWarning,
		Fix: "Put any unhealthy card of the node in maintenance first, then restart the GPU driver's plugin pod on it once its card layout is back. If the slice stays away, ask the team to reserve again."},
	problemXidReported: {Level: levelWarning, What: "Last GPU error reported",
		Fix: "Look up the code and its action in NVIDIA's Xid list: it can come from the program, the driver or the card."},
	problemMemoryErrors: {Level: levelError, What: "Memory errors that the card could not correct, in the last 24 hours",
		Fix: "The program using that memory may have failed. If it happens again, put the card in maintenance and have it checked."},

	// Usage figures.
	v1alpha1.ReasonSourceUnavailable: {Level: levelError, What: "No GPU has a usage reading",
		Fix: "Check that the DCGM exporter pods run and that the monitoring route is on."},
	problemFiguresMissing: {Level: levelWarning, What: "DCGM figures are missing",
		Fix: "Check that the DCGM exporter pod runs on the node and that the monitoring route is on."},

	// Nodes.
	problemNodeNotReady: {Level: levelError, What: "The node is not ready",
		Fix: "Check the node in the cluster's console: it is down, restarting or cut off from the network."},
	problemMIGLayoutFailed: {Level: levelError, What: "MIG Manager could not apply the card layout",
		Fix: "Read the log of the MIG Manager pod on the node. Wait until no reservation uses the node's cards, then apply the layout again: it cuts their slices anew."},
	problemNodeWithoutCards: {Level: levelWarning, What: "No card of this node is in a pool",
		Fix: "If its card model has a pool, restart the GPU driver's plugin pod on the node. If not, create a pool for the model, or take the node out of OpenGPUaaS."},
	problemNodeReturning: {Level: levelWarning, What: "A node coming back to OpenGPUaaS is not in its pools yet",
		Fix: "Open the nodes on Pools and cards: the node's line says what it waits for."},
	"NoDevicesPublished": {Level: levelError, Told: byEvent,
		Fix: "Once the node's card layout is back, restart the GPU driver's plugin pod on it. After a node restart, the pod often starts too early."},
	"DevicePluginGPUs": {Level: levelWarning, Told: byEvent,
		Fix: "Switch the old device plugin off on the node: with it, a pod can take a card without a reservation."},
	"GPUStackStuck": {Level: levelWarning, Told: byEvent,
		Fix: "Open the nodes on Pools and cards: the node's line names the step that waits and what to check."},
	"GPUStackSwitch": notProblem, // a step done

	// Pools.
	v1alpha1.PoolReasonDeviceClassNotFound: {Level: levelError, What: "The pool's device class is missing from the cluster",
		Fix: "Create the device class again as the installation guide says. To drop the pool instead, end its reservations first, then take it off the installation's pool list."},
	v1alpha1.PoolReasonDeviceClassPreparing: {Level: levelWarning, What: "The pool is being prepared",
		Fix: "OpenGPUaaS is preparing this pool. If it lasts more than ten minutes, read the pool with oc describe gpupoolclass."},
	v1alpha1.PoolReasonNoDevices: {Level: levelError, What: "The pool has no card",
		Fix: "Check that the pool's GPU nodes are up, then restart the GPU driver's plugin pod on a node that shows no card."},
	v1alpha1.PoolReasonNotInPoolList: {Level: levelWarning, What: "The pool is not in the installation's pool list, so it is ignored",
		Fix: "Add the pool to the installation's pool list. To drop it instead, end its reservations first, then delete it."},
	problemPoolEmptied: {Level: levelWarning, What: "Every node of the pool is outside OpenGPUaaS",
		Fix: "Bring a node back on Pools and cards, or ask the team to choose another pool."},
	v1alpha1.PoolReasonDriverConfig: {Level: levelError, What: "The pool shares cards without MIG",
		Fix: "Remove time-slicing or MPS from the pool's device class: only MIG slices keep teams apart."},
	v1alpha1.PoolReasonSharedDevices: {Level: levelError, What: "The driver may give one card or slice to several teams",
		Fix: "Turn off shared devices in the GPU driver once no reservation uses its cards: only MIG slices keep teams apart."},
	v1alpha1.PoolReasonAppliedWeightChanged: {Level: levelWarning, What: "A price already in force was edited, and the change is ignored",
		Fix: "Put the old price back, and add the new one from a later date."},
	v1alpha1.PoolReasonPriceOfUnknownLevel: {Level: levelWarning, What: "A price has a factor for a service level that does not exist",
		Fix: "Correct the name of the level: in the price if it is not in force yet, else in a new price from a later date."},
	v1alpha1.PoolReasonCurrencyUnread: {Level: levelError, What: "New prices wait: the currency is not known",
		Fix: "Set the currency of the installation to three capital letters, or to nothing for cost units. Until then an hour costs the lower of the price before and the new one, and hours without a price before stay without."},
	problemPoolNotShown: {Level: levelError, What: "The pool cannot be read",
		Fix: "Check the pool's device class: it is missing, or its card selection is not valid."},
	v1alpha1.MIGReasonSettingStatic: {Level: levelError, What: eventSentences[v1alpha1.ReasonMIGModeMismatch],
		Fix: "The setting is Static, the driver cuts slices on demand. Change the driver only once no reservation uses its cards, or set Dynamic in Settings. No new reservation until they match."},
	v1alpha1.MIGReasonSettingDynamic: {Level: levelError, What: eventSentences[v1alpha1.ReasonMIGModeMismatch],
		Fix: "The setting is Dynamic, the driver offers fixed slices. Set Static in Settings. Change the driver instead only once no reservation uses its cards: it deletes the fixed slices."},
	v1alpha1.MIGReasonMixed: {Level: levelError, What: "The pool's driver offers fixed and on-demand slices at once",
		Fix: "Give the driver one MIG mode on every node. Change a node only once its reservations have ended: its slices can be deleted. The pool takes no new reservation until then."},
	"OldWholeCardKey": {Level: levelWarning, Told: byEvent, What: "An old whole-card setting is ignored",
		Fix: "Mark the pool's cards for whole-card use on Pools and cards, then remove the old setting."},
	v1alpha1.PoolReasonDeviceClassFound: notProblem,
	v1alpha1.PoolReasonSlicesSeen:       notProblem,
	v1alpha1.PoolReasonInPoolList:       notProblem,
	v1alpha1.PoolReasonSharingSafe:      notProblem,
	v1alpha1.PoolReasonPricingApplied:   notProblem,
	v1alpha1.PoolReasonCardsHealthy:     notProblem,
	v1alpha1.MIGReasonAligned:           notProblem,

	// Requests refused or held back: the team, its access and its limits.
	v1alpha1.ReasonNoTeamLabel: {Level: levelWarning,
		Fix: "Give the namespace a team on Teams and namespaces."},
	v1alpha1.ReasonTeamDisabled: {Level: levelWarning,
		Fix: "Switch the team on again on Teams and namespaces if it should use GPUs."},
	v1alpha1.ReasonNoLevel: {Level: levelWarning,
		Fix: "Give the namespace an access level on Teams and namespaces."},
	v1alpha1.ReasonBelowLevel: {Level: levelWarning,
		Fix: "Raise the namespace's access level, or open the pool to the team, on Teams and namespaces."},
	v1alpha1.ReasonPoolDisabled: {Level: levelWarning,
		Fix: "Switch the pool on again on Pools and cards when it may take requests."},
	v1alpha1.ReasonNoPriceInForce: {Level: levelWarning,
		Fix: "Set a price of the pool on Pools and cards. For free use, set the price 0."},
	v1alpha1.ReasonPoolBeingRemoved: {Level: levelWarning,
		Fix: "The pool goes once its reservations have ended. Ask users with a waiting request to delete it and choose another pool."},
	v1alpha1.ReasonSwitchedOff: {Level: levelWarning,
		Fix: "Open the pool to the team on Teams and namespaces if it needs it."},
	v1alpha1.ReasonNotGranted: {Level: levelWarning,
		Fix: "Open the pool to the team on Teams and namespaces if it needs it."},
	v1alpha1.ReasonPoolNotOpen: {Level: levelWarning,
		Fix: "Open the pool to the team on Teams and namespaces if it needs it."},
	v1alpha1.ReasonOverQuota: {Level: levelWarning,
		Fix: "Ask the team to release a reservation, or raise its limit in this pool."},
	v1alpha1.ReasonOverNamespaceCap: {Level: levelWarning,
		Fix: "Ask the namespace's users to release a reservation, or raise the namespace's limit in this pool."},
	v1alpha1.ReasonOverLifetimeLimit: {Level: levelWarning,
		Fix: "Ask the team to release a Lifetime reservation, or raise its Lifetime limit in this pool."},
	v1alpha1.ReasonOverCreationLimit: {Level: levelWarning, What: "The namespace creates reservations too fast",
		Fix: "Find what creates them, often a script. Raise the hourly limit if this is expected."},
	// The History's sentence ("More than the pool holds") says another thing
	// than the controller's reason: the namespace is at reservationsPerNamespace.
	v1alpha1.ReasonOverStock: {Level: levelWarning, What: "The namespace holds its maximum number of reservations",
		Fix: "Ask the namespace's users to delete reservations they no longer need, or raise the maximum per namespace."},
	v1alpha1.ReasonOverWaitingLimit: {Level: levelWarning,
		Fix: "Ask the team to cancel requests it no longer needs, or raise the limit for waiting requests."},
	v1alpha1.ReasonNamespaceResourceQuota: {Level: levelWarning,
		Fix: "The cluster's own quota on the namespace limits GPU claims. Raise it, or ask for a reservation to be released."},
	v1alpha1.ReasonQuotaHeldByUnpublished: {Level: levelWarning,
		Fix: "Bring the missing node back, or ask the team to delete the reservations whose card is gone."},

	// Requests refused or held back: the request, the pool, the cluster.
	v1alpha1.ReasonRejected: {Level: levelWarning,
		Fix: "The request breaks a rule, for example the longest duration. Open the reservation to read which one."},
	v1alpha1.ReasonUnknownPool: {Level: levelWarning, What: "The request names a pool that does not exist",
		Fix: "Ask the team to choose a pool of the list. If the pool should exist, add it to the installation's pool list."},
	v1alpha1.ReasonUnknownSize: {Level: levelWarning, What: "The pool does not offer the size asked for",
		Fix: "Ask the team to choose a size the pool offers, or cut a card that holds no reservation to offer it."},
	v1alpha1.ReasonTooManyCards: {Level: levelWarning, What: "No node holds as many cards as asked for",
		Fix: "Ask the team for fewer cards: the cards of one request are on one node."},
	v1alpha1.ReasonPoolModeMismatch: {Level: levelWarning, What: "The request does not match how the pool gives its cards",
		Fix: "The pool gives whole cards and the request asks for a slice, or the reverse. Ask the team to reserve again."},
	v1alpha1.ReasonNoDevicePublished: {Level: levelError,
		Fix: "Check that the pool's GPU nodes are up, then restart the GPU driver's plugin pod on a node that shows no card."},
	v1alpha1.ReasonUnschedulable: {Level: levelError,
		Fix: "Check that the pool's GPU nodes are ready and accept pods."},
	v1alpha1.ReasonNameConflict: {Level: levelWarning,
		Fix: "Ask the team to reserve again under another name. The object of that name may belong to a running reservation: delete it only if nothing uses it."},
	v1alpha1.ReasonPodRejected: {Level: levelWarning,
		Fix: "The namespace's own limits refuse the small pod that takes the GPU. Check its quota and its limit range."},
	v1alpha1.ReasonMarkingTooLarge: {Level: levelError,
		Fix: "Too many cards are left out: marked for whole-card use, unhealthy, in maintenance or on a node outside. Bring some back on Pools and cards. New requests wait until then."},
	v1alpha1.ReasonUnmanagedCardUnnamed: {Level: levelError,
		Fix: "The driver gives no identifier for that card. Bring its node back, or make the driver publish it. New requests wait until then."},
	v1alpha1.ReasonCardMemoryUnknown: {Level: levelError,
		Fix: "The pool's cards differ in memory. Put each card model in its own pool."},
	v1alpha1.ReasonMIGModeMismatch: {Level: levelError,
		Fix: "Set in Settings the mode the driver uses. Change the driver instead only once no reservation uses its cards. New requests wait until they match."},
	v1alpha1.ReasonSettingsUnreadable: {Level: levelError, What: "The controller cannot read the team settings",
		Fix: "Check that the installation's settings exist and are valid. New requests wait until then."},
	v1alpha1.ReasonTeamUnreadable: {Level: levelError, What: "The controller cannot read the team",
		Fix: "Check the controller's log: the cluster refuses or fails its reads. New requests wait until then."},
	v1alpha1.ReasonPoolUnreadable: {Level: levelError, What: "The controller cannot read the pool",
		Fix: "Check the controller's log: the cluster refuses or fails its reads. Renewals wait until then."},
	v1alpha1.ReasonAccessUnreadable: {Level: levelError, What: "The controller cannot read who may use the pool",
		Fix: "Check the controller's log: the cluster refuses or fails its reads. Renewals wait until then."},

	// The end of a reservation, billing and the webhook.
	v1alpha1.ReasonClaimOrphaned: {Level: levelError,
		Fix: "OpenGPUaaS can no longer free this GPU by itself. A cluster administrator frees it by hand: see Operations in the guide."},
	"PodStopFailed": {Level: levelError, Told: byEvent,
		Fix: "Check that the pod's node is up. The controller tries again; the GPU stays in use until the pod is gone."},
	"BillingSplitsExhausted": {Level: levelWarning, Told: byEventAfterEnd,
		Fix: "Check this reservation by hand in the billing export: its record takes no more changes."},
	"BillingRecordOrphaned": {Level: levelWarning, Told: byEventAfterEnd,
		Fix: "Check the end in the billing export: the reservation was removed by hand, so its end is an estimate."},
	"BillingHoldNotRecorded": {Level: levelError, Told: byEventAfterEnd,
		Fix: "The time this GPU was held is not billed. Read the controller's log for the cause, and correct the month's report by hand."},
	"MaintenanceWebhookFailed": {Level: levelWarning, Told: byEvent,
		Fix: "Check the webhook's address and that it answers, then warn the teams yourself."},
	"ReservationWebhookFailed": {Level: levelWarning, Told: byEvent,
		Fix: "Read the cause in the message. Check that the webhook answers, or change the name it cannot send. My reservations still shows the notice."},
	v1alpha1.ReasonProfileNameTaken: {Level: levelWarning, Told: byEvent,
		Fix: "Delete the hardware profile of that name in the project, which was made by hand. The reservation keeps its GPU."},

	// OpenShift AI (condition OpenShiftAIReady): the reservation's own
	// condition says it, and its GPU is not concerned.
	v1alpha1.ReasonProfileReady:       notProblem,
	v1alpha1.ReasonProfilePending:     notProblem,
	v1alpha1.ReasonProfileNotReserved: notProblem,
	v1alpha1.ReasonProfileEnded:       notProblem,
	v1alpha1.ReasonOptionOff:          notProblem,
	v1alpha1.ReasonKueueProject:       notProblem,
	v1alpha1.ReasonNotMarked:          notProblem,
	v1alpha1.ReasonProfileWriteFailed: notProblem,

	// Waiting its turn, starting, running, renewed.
	v1alpha1.ReasonNoCapacity:           notProblem,
	v1alpha1.ReasonQueued:               notProblem,
	v1alpha1.ReasonWaitingForAllocation: notProblem,
	"PreparationLate":                   notProblem, // not listed yet: docs/follow-ups.md
	v1alpha1.ReasonAllocated:            notProblem,
	v1alpha1.ReasonReserved:             notProblem,
	v1alpha1.ReasonDevicePublished:      notProblem,
	v1alpha1.ReasonCardRecovered:        notProblem,
	v1alpha1.ReasonRenewed:              notProblem,
	v1alpha1.ReasonShortened:            notProblem,
	v1alpha1.ReasonRenewalCapped:        notProblem,
	v1alpha1.ReasonTeamMember:           notProblem,
	v1alpha1.ReasonPoolEnabled:          notProblem,
	v1alpha1.PoolReasonOpen:             notProblem,
	v1alpha1.PoolReasonNobodyHasAccess:  notProblem, // of condition Open only
	v1alpha1.PoolReasonNotReady:         notProblem,
	v1alpha1.ReasonPoolOpen:             notProblem,
	v1alpha1.ReasonWithinQuota:          notProblem,
	v1alpha1.ReasonWithinMaximum:        notProblem,
	v1alpha1.ReasonActive:               notProblem,
	v1alpha1.EventCardRecovered:         notProblem,
	"DurationStarted":                   notProblem,
	"RenewalHeld":                       notProblem,
	"PlacementFallback":                 notProblem,
	"PositionFallback":                  notProblem,
	"ClaimRecreated":                    notProblem,
	"ClaimDeleted":                      notProblem, // made again by the controller, but in a pool being removed
	"AllocationLost":                    notProblem, // allocated again by the controller
	"StaleConsumerPruned":               notProblem,
	// Told by the card, with its cause.
	v1alpha1.EventCardUnhealthy: notProblem,
	// Runs to its end date; Reservations shows it.
	v1alpha1.ReasonTeamChanged:    notProblem,
	v1alpha1.ReasonMaximumLowered: notProblem,
	v1alpha1.ReasonNodeLeftPool:   notProblem,
	"StoredTimeGranted":           notProblem,

	// Maintenance is planned; Pools and cards shows it.
	v1alpha1.ReasonMaintenanceScheduled:  notProblem,
	v1alpha1.ReasonMaintenanceInProgress: notProblem,
	v1alpha1.ReasonMaintenanceCleared:    notProblem,
	v1alpha1.EventMaintenanceScheduled:   notProblem,
	v1alpha1.EventMaintenanceStarted:     notProblem,
	v1alpha1.EventMaintenanceCleared:     notProblem,

	// Idle, Lifetime: Reservations and Approvals show them.
	v1alpha1.ReasonNoActivity:           notProblem,
	v1alpha1.ReasonReleaseScheduled:     notProblem,
	v1alpha1.ReasonIdleReleaseCancelled: notProblem,
	v1alpha1.ReasonIdleReleased:         notProblem,
	"IdleReleaseScheduled":              notProblem,
	v1alpha1.ReasonLifetimeActive:       notProblem,
	v1alpha1.ReasonAwaitingApproval:     notProblem,
	v1alpha1.ReasonApprovalRefused:      notProblem,
	v1alpha1.ReasonNotRenewable:         notProblem,
	v1alpha1.ReasonRequestClosed:        notProblem,
	v1alpha1.ReasonNoExpiry:             notProblem,
	"LifetimeApproved":                  notProblem,

	// The normal end.
	v1alpha1.ReasonDurationElapsed:         notProblem,
	v1alpha1.ReasonClaimInUse:              notProblem, // its pods stop at their date
	v1alpha1.ReasonStopSoon:                notProblem,
	v1alpha1.ReasonStoppingPods:            notProblem,
	v1alpha1.ReasonWaitingForClaimDeletion: notProblem,
	v1alpha1.ReasonReclaimed:               notProblem,
	"Expired":                              notProblem,
	"Released":                             notProblem,
	"PodsStopSoon":                         notProblem,
	"PodStopped":                           notProblem,
	"ForcedStop":                           notProblem,
	"DeletedAfterExpiry":                   notProblem,
	"DeletedAfterIdleRelease":              notProblem,
	"DeletedAfterRefusal":                  notProblem,

	// Conditions of a team; Teams and namespaces shows them.
	v1alpha1.ReasonNoNamespaces:           notProblem,
	v1alpha1.ReasonDuplicateTeam:          notProblem,
	v1alpha1.ReasonTooManyNamespaces:      notProblem,
	v1alpha1.ReasonTooManyOrganisations:   notProblem,
	v1alpha1.ReasonDiscountsApplied:       notProblem,
	v1alpha1.ReasonAppliedDiscountChanged: notProblem,
}

// hintFor is the hint of a reason with its sentence: the History's when the
// table has none, the card's fault for a card's health. notProblem for a
// reason that is none; a general hint for one the table does not know.
func hintFor(reason string) problemHint {
	h, ok := problemHints[reason]
	switch {
	case !ok:
		return problemHint{Level: levelWarning, Told: byEvent, What: "Reported as " + strconv.Quote(cleanText(reason, maxRawReasonChars)),
			Fix: "This version has no advice for this reason. Read the controller's log for the details."}
	case h == notProblem || h.What != "":
		return h
	}
	switch health := inventory.Health(reason); health {
	case inventory.HealthMemoryErrors, inventory.HealthOffBus, inventory.HealthOther, inventory.HealthGone:
		h.What = eventWords(v1alpha1.EventCardUnhealthy) + ": " + pools.HealthText(health)
	default:
		h.What = eventWords(reason)
	}
	return h
}

// managedPoolAdvice changes the advice that is for pools made by hand: the
// operator makes the device class of a managed pool, and its place in the
// list. It returns the page of the pool when that says what the pool waits for.
func (s *Server) managedPoolAdvice(p *problem) (page string) {
	switch p.Reason {
	case v1alpha1.PoolReasonDeviceClassNotFound, v1alpha1.PoolReasonDeviceClassPreparing, v1alpha1.PoolReasonNotInPoolList:
		if s.managed(p.poolName) {
			p.Fix = "The page of the pool says what it waits for."
			return routeAdminPools + "/" + url.PathEscape(p.poolName)
		}
	case v1alpha1.ReasonUnknownPool:
		if s.cfg.ManagedPoolsSet {
			p.Fix = "Ask the team to choose a pool of the list. If the pool should exist, create it on Pools and cards."
		}
	}
	return ""
}

// The fixes that several Xid codes share.
const (
	xidProgram  = "This code comes most often from the program that was running. Ask the team to check its job first."
	xidFirmware = "The GPU's firmware stopped answering the driver. Restart the node once its reservations can stop. If it comes back, update the driver."
	xidMemory   = "The card found a memory error it could not correct. Put it in maintenance on Pools and cards, and reset it once its reservations have ended."
	xidReset    = "The card needs a reset. Put it in maintenance on Pools and cards, then restart the node once its reservations can stop. If it comes back, ask the vendor's support."
	xidSupport  = "NVIDIA asks to contact support for this code. Put the card in maintenance on Pools and cards meanwhile."
)

// xidHints are the codes that point somewhere more precise than the general
// hint of problemXidReported, after the actions of NVIDIA's Xid catalog
// (docs.nvidia.com/deploy/xid-errors, read 22 Dec 2026).
var xidHints = map[int32]problemHint{
	13: {Level: levelWarning, Fix: xidProgram},
	31: {Level: levelWarning, Fix: xidProgram},
	43: {Level: levelWarning, Fix: xidProgram},
	45: {Level: levelWarning, Fix: "The driver ended a program's work on the GPU, often after another error or when a pod is stopped. Ask the team to check its job first."},
	46: {Level: levelError, Fix: xidReset},
	48: {Level: levelError, Fix: xidMemory},
	54: {Level: levelError, Fix: xidSupport},
	62: {Level: levelError, Fix: xidReset},
	63: {Level: levelWarning, Fix: "The card set a bad part of its memory aside. The repair ends with its next reset: plan one for when its reservations have ended."},
	64: {Level: levelError, Fix: xidReset},
	74: {Level: levelError, Fix: "The link between two cards had an error. Work on several cards may fail: check the link with the vendor's tools."},
	79: {Level: levelError, Fix: "The node lost contact with the card. Restart the node once its reservations can stop. If it comes back, have the card and its power checked."},
	94: {Level: levelWarning, Fix: "A memory error ended one program and touched no other. If it comes back, put the card in maintenance and have it checked."},
	95: {Level: levelError, Fix: "A memory error may have touched every program on the card. Restart the node once its reservations can stop, and have the card checked."},

	110: {Level: levelError, Fix: xidReset},
	119: {Level: levelError, Fix: xidFirmware},
	120: {Level: levelError, Fix: xidFirmware},
	136: {Level: levelError, Fix: xidReset},
	140: {Level: levelError, Fix: xidReset},
	143: {Level: levelError, Fix: xidReset},
	// It comes after another code and can hide it: never less than an error.
	154: {Level: levelError, Fix: "The driver asks for an action on the card, often after another error. The driver's log on the node names both. Put the card in maintenance on Pools and cards meanwhile."},
	155: {Level: levelError, Fix: xidReset},
	156: {Level: levelError, Fix: xidReset},
	158: {Level: levelError, Fix: xidReset},
	160: {Level: levelError, Fix: xidReset},
	167: {Level: levelError, Fix: xidReset},
	169: {Level: levelError, Fix: xidReset},
	173: {Level: levelError, Fix: xidSupport},
	175: {Level: levelError, Fix: xidReset},
	179: {Level: levelError, Fix: xidReset},
	182: {Level: levelError, Fix: xidSupport},
	184: {Level: levelError, Fix: xidReset},
}

// xidHint is the hint of the last Xid code a card reported: the code, never a
// number of errors (owner, 21 Dec 2026).
func xidHint(code int32) problemHint {
	general := problemHints[problemXidReported]
	h := xidHints[code]
	return problemHint{
		What:  general.What + ": Xid " + strconv.Itoa(int(code)),
		Fix:   cmp.Or(h.Fix, general.Fix),
		Level: cmp.Or(h.Level, general.Level),
	}
}

// cleanText is s on one line of at most n characters, with no control or
// invisible character: for text whose writer is not known.
func cleanText(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if controller.InvisibleRune(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, " "))
	return shorten(strings.Join(strings.Fields(s), " "), n)
}
