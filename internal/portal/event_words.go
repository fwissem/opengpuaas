package portal

// eventSentences are the reasons the controller and the portal write on
// their events, in the words of the History. The message beside a reason
// keeps the details; a sentence here says only what kind of event it is.
var eventSentences = map[string]string{
	// The reservation's life.
	"Reserved":             "Reservation made",
	"Rejected":             "Reservation refused",
	"Queued":               "Waiting for a free card",
	"Unschedulable":        "No node can run its pods",
	"NoCapacity":           "Waiting for a free GPU",
	"PreparationLate":      "The preparation of the GPU takes too long",
	"NoDevicePublished":    "The driver publishes no device for it",
	"Renewed":              "Reservation renewed",
	"Shortened":            "Reservation shortened",
	"DurationStarted":      "Duration counted from the first reservation",
	"RenewalHeld":          "Renewal held back",
	"RenewalCapped":        "Renewal cut short by a limit",
	"Expired":              "Reservation expired",
	"Released":             "Reservation released",
	"Reclaimed":            "Reclaimed by an administrator",
	"NameConflict":         "A claim of the same name already exists",
	"PodRejected":          "A pod was refused",
	"MarkingTooLarge":      "The card marking is too large to apply",
	"UnmanagedCardUnnamed": "A card outside OpenGPUaaS cannot be ruled out",

	// Claim and placement.
	"ClaimInUse":        "The claim is still used by pods",
	"ClaimDeleted":      "The claim is being deleted",
	"ClaimRecreated":    "The claim was created again",
	"ClaimOrphaned":     "The claim lost its reservation",
	"AllocationLost":    "The claim lost its card and is allocated again",
	"PlacementFallback": "Placed on another card than the one asked for",
	"PositionFallback":  "Placed at another position than the one asked for",

	// Stopping pods and deleting.
	"PodsStopSoon":            "Its pods will be stopped soon",
	"PodStopped":              "A pod was stopped",
	"PodStopFailed":           "A pod could not be stopped",
	"ForcedStop":              "A pod was stopped by force",
	"StaleConsumerPruned":     "Pods that no longer exist were removed from the claim's users",
	"DeletedAfterExpiry":      "Deleted after it expired",
	"DeletedAfterIdleRelease": "Deleted after it was released for inactivity",
	"DeletedAfterRefusal":     "Deleted after it was refused",

	// Idle release.
	"IdleReleaseScheduled": "Release for inactivity planned",
	"IdleReleaseCancelled": "Release for inactivity cancelled",
	"IdleReleased":         "Released for inactivity",

	// Lifetime.
	"LifetimeApproved":  "Lifetime approved",
	"LifetimeActive":    "Lifetime active",
	"AwaitingApproval":  "Lifetime waiting for approval",
	"ApprovalRefused":   "Lifetime refused",
	"RequestClosed":     "Lifetime request closed",
	"OverLifetimeLimit": "Over the Lifetime limit",

	// Access and limits.
	"TeamMember":             "Team access given",
	"TeamDisabled":           "Team switched off",
	"NoTeamLabel":            "The namespace has no team",
	"TeamChanged":            "The namespace changed team",
	"PoolOpen":               "Pool open to the team",
	"PoolEnabled":            "Pool switched on",
	"PoolDisabled":           "Pool switched off",
	"PoolBeingRemoved":       "Pool being removed",
	"NoPriceInForce":         "The pool has no price in force",
	"CurrencyUnread":         "The currency of the pool's price is not known yet",
	"SwitchedOff":            "Pool switched off for the team",
	"NotGranted":             "Pool not granted to the team",
	"NoLevel":                "The namespace has no access level",
	"BelowLevel":             "The namespace's access level is too low",
	"WithinQuota":            "Within the team's limit",
	"OverQuota":              "Over the team's limit",
	"OverNamespaceCap":       "Over the namespace's limit",
	"OverCreationLimit":      "Too many reservations in the namespace",
	"OverStock":              "More than the pool holds",
	"OverWaitingLimit":       "Over the team's limit for waiting requests",
	"PoolNotOpen":            "Pool not open to the team",
	"NamespaceResourceQuota": "Refused by the namespace's resource quota",
	"QuotaHeldByUnpublished": "Limit held by reservations whose card is gone",
	"WithinMaximum":          "Within the longest duration",
	"MaximumLowered":         "Longer than the longest duration now allowed",
	"NodeLeftPool":           "More time is stored, not granted: the GPU's node left the pool",
	"StoredTimeGranted":      "The stored time was granted: the GPU's node is in the pool again",
	"MIGModeMismatch":        "The pool's driver does not match the cluster's MIG mode",
	"NameTaken":              "The name of its OpenShift AI hardware profile is already used",

	// Cards, nodes and billing.
	"DeviceNotPublished":     "The driver no longer publishes the slice",
	"DevicePublished":        "The driver publishes the slice again",
	"CardUnhealthy":          "A card is unhealthy",
	"CardRecovered":          "A card is healthy again",
	"OldWholeCardKey":        "The team still uses an old whole-card setting",
	"DevicePluginGPUs":       "A node still advertises GPUs from the old device plugin",
	"NoDevicesPublished":     "A GPU node publishes no device",
	"GPUStackSwitch":         "A node outside OpenGPUaaS moved one step towards whole GPUs or back",
	"GPUStackStuck":          "A node's switch to whole GPUs or back is waiting too long",
	"BillingSplitsExhausted": "The billing record is full: later changes are not recorded",
	"BillingRecordOrphaned":  "A billing record lost its reservation",
	"BillingHoldNotRecorded": "A held reservation could not be written to the billing record",
	"MaintenanceScheduled":   "A card will go into maintenance",
	"MaintenanceStarted":     "A card is now in maintenance",
	"MaintenanceCleared":     "Maintenance of a card ended",
	"CardMemoryUnknown":      "The cards' memory is not known, so whole cards are held back",

	// The maintenance webhook, on a GPUPool.
	"MaintenanceWebhookFailed": "A maintenance warning could not be sent to the webhook",
	"ReservationWebhookFailed": "A reservation notice could not be sent to the webhook",

	// Written by the portal.
	reasonAdminDeleted:            "Deleted by an administrator",
	reasonAdminRenewed:            "Renewed by an administrator",
	reasonAdminReclaimed:          "Reclaimed by an administrator",
	reasonAdminPoolSaved:          "Pool settings saved",
	reasonAdminPoolCreated:        "Pool created by an administrator",
	reasonAdminPoolNodes:          "Nodes of the pool changed by an administrator",
	reasonAdminPoolDeleted:        "Deletion of the pool asked by an administrator",
	reasonAdminTeamSaved:          "Team settings saved",
	reasonAdminLifetimeApproved:   "Lifetime approved by an administrator",
	reasonAdminLifetimeRefused:    "Lifetime refused by an administrator",
	reasonAdminLifetimeSet:        "Lifetime set by an administrator",
	reasonAdminNamespaceLabelled:  "Namespace labels changed",
	reasonAdminNoticeChanged:      "Reservation notification settings changed",
	"NotificationTestSucceeded":   "The test notification was delivered",
	"NotificationTestFailed":      "The test notification could not be delivered",
	reasonAdminMIGModeChanged:     "MIG mode changed",
	reasonAdminNodeUnmanaged:      "Node taken out of OpenGPUaaS",
	reasonAdminNodeManaged:        "Node brought back to OpenGPUaaS",
	reasonPortalRenewed:           "Renewed by its owner",
	reasonPortalReleased:          "Released by its owner",
	reasonPortalExtended:          "Extended by its owner",
	reasonPortalLifetimeRequested: "Lifetime requested",
}

// eventWords is the plain sentence for the reason of an event, the reason
// itself when none is written for it.
func eventWords(reason string) string {
	if s, ok := eventSentences[reason]; ok {
		return s
	}
	return reason
}
