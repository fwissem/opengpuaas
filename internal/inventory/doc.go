// Package inventory computes what a GPU pool offers and what of it is free,
// from the pool's DeviceClass, the ResourceSlices the DRA driver publishes and
// the allocated ResourceClaims.
//
// The sizes a pool offers are the distinct memory capacities of its devices,
// as the driver publishes them. Whether a device is free is decided only from
// allocation results and counters: a device is free when no allocated claim
// names it and every counter it consumes fits in what the allocated devices
// of its counter set leave (on static MIG no device consumes counters: free
// is not allocated). Free memory is never added up to decide fit: on a
// partitionable card (MIG) the placement rules make free memory a wrong
// measure of it; the sum Card.Memory gives is for the pages only.
package inventory
