// Package inventory computes what a GPU pool offers and what of it is free,
// from the pool's DeviceClass, the ResourceSlices the DRA driver publishes and
// the allocated ResourceClaims.
//
// The sizes a pool offers are the distinct memory capacities of its devices,
// as the driver publishes them. Whether a device is free is decided only from
// allocation results and counters: a device is free when no allocated claim
// names it and every counter it consumes fits in what the allocated devices
// of its counter set leave. Free memory is never added up: on a partitionable
// card (MIG) the placement rules make free memory a wrong measure of fit.
package inventory
