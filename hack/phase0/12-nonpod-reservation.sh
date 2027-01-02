#!/usr/bin/env bash
# Check 12: can a claim stay reserved by a non-pod consumer (an entry for a
# GPUReservation in status.reservedFor) once no pod uses it?
#
# API validation, Kubernetes release-1.36, pkg/apis/resource/validation/validation.go:
#   420-425 validateResourceClaimStatusUpdate:
#       validateSet(status.ReservedFor, resource.ResourceClaimReservedForMaxSize,
#           validateResourceClaimUserReference, <unique by UID>, ...)
#     -> at most 256 entries (pkg/apis/resource/types.go:1547
#        "const ResourceClaimReservedForMaxSize = 256"), UIDs unique.
#   472-483 validateResourceClaimUserReference:
#       resource, name and uid are Required; apiGroup is optional (empty = core).
#   442-444:
#       if len(status.ReservedFor) > 0 {
#           if status.Allocation == nil {
#               field.Forbidden(..."reservedFor"), "may not be specified when `allocated` is not set")
#   446-453: while the claim is being deleted entries may be removed, not added.
#
# resourceclaim controller, pkg/controller/resourceclaim/controller.go, syncClaim:
#   1360-1362 // Check if the ReservedFor entries are all still valid. Essentially we are
#             // validating and potentially removing pod references, but just leaving any
#             // non-pod references in the list.
#   1468-1471 // We don't know how to check this entry, so we just keep it to avoid
#             // accidentally removing a reservation for an unknown consumer type ...
#             remaining = append(remaining, reservedFor)
#   1476-1506 deallocation (Allocation = nil) happens only inside
#             `if len(remaining) < len(claim.Status.ReservedFor)` and `len(remaining) == 0`,
#             i.e. only when the CONTROLLER removes the last (pod) entry. If a client
#             removes the last entry itself, the controller sees nothing to remove and
#             leaves status.allocation in place (comment at 1489-1491: "This has to be
#             triggered by the transition from 'was being used' to 'is not used anymore'").
#   1525-1541 when the claim is deleted and no entry remains, the controller clears
#             the allocation and removes the resource.kubernetes.io/delete-protection
#             finalizer; with a non-pod entry left the claim deletion hangs.
set -euo pipefail
. "$(dirname "$0")/lib.sh"
phase0_init nonpod 12

CLAIM=held
PRE=prealloc

phase0_cleanup() {
  # pods first, then our non-pod entries (else the finalizer blocks deletion)
  "$OC" delete pods --all -n "$NS" --ignore-not-found --wait=true --timeout=60s || true
  release_claims "$NS"
  cleanup_ns "$NS"
}
# leftovers from an aborted run
if "$OC" get ns "$NS" >/dev/null 2>&1; then phase0_cleanup >&3 2>&1; fi

create_ns "$NS"
NS_UID="$("$OC" get ns "$NS" -o jsonpath='{.metadata.uid}')"
entry() {  # entry <name> -> JSON consumer reference for a GPUReservation
  printf '{"apiGroup":"opengpuaas.example.com","resource":"gpureservations","name":"%s","uid":"%s"}' "$1" "$NS_UID"
}
has_our_entry() { claim_reserved_uids "$NS" "$1" | grep -qx "$NS_UID"; }
only_our_entry() { claim_reserved_is "$NS" "$1" 1 && has_our_entry "$1"; }

claim_manifest "$NS" "$CLAIM" "$(partition_selector)" | apply_manifest
pod_manifest "$NS" holder "$CLAIM" no | apply_manifest
if ! wait_for 120 claim_allocated "$NS" "$CLAIM"; then
  fail 12 "claim ${CLAIM} not allocated within 120s via holder pod"
  run "$OC" get events -n "$NS" --sort-by=.lastTimestamp || true
  phase0_finish
fi
dump_claim "$NS" "$CLAIM"

# [12] add a non-pod consumer
out=""
if capture out "$OC" patch resourceclaim "$CLAIM" -n "$NS" --subresource=status --type=json \
     -p "[{\"op\":\"add\",\"path\":\"/status/reservedFor/-\",\"value\":$(entry "$CLAIM")}]" \
   && has_our_entry "$CLAIM"; then
  pass 12 "status patch adding a gpureservations reservedFor entry accepted"
else
  fail 12 "status patch adding a non-pod reservedFor entry rejected"
  phase0_finish
fi

# [12] holder goes: the controller drops the pod entry, keeps ours, keeps the allocation
run "$OC" delete pod holder -n "$NS" --wait=true --timeout=60s || true
if wait_for 60 only_our_entry "$CLAIM" && holds_for 120 claim_allocated "$NS" "$CLAIM" \
   && only_our_entry "$CLAIM"; then
  pass 12 "no pod left: claim still allocated after 120s, reservedFor = our entry only"
else
  fail 12 "after holder deletion: reservedFor=$(claim_reserved_count "$NS" "$CLAIM") allocated=$(claim_device "$NS" "$CLAIM")"
fi
dump_claim "$NS" "$CLAIM"

# [12] a client can still use the (already allocated) claim
device="$(claim_device "$NS" "$CLAIM")"
pod_manifest "$NS" client "$CLAIM" yes | apply_manifest
client_has_device() { pod_log "$NS" client | grep -Eq "^GPU_DEVICE_[A-Za-z0-9_]*=${device}\$"; }
if wait_for 120 pod_running "$NS" client && wait_for 30 client_has_device \
   && claim_reserved_is "$NS" "$CLAIM" 2; then
  pass 12 "client Running, sees ${device}, reservedFor has 2 entries"
else
  fail 12 "client: phase=$(pod_phase "$NS" client) reservedFor=$(claim_reserved_count "$NS" "$CLAIM") (device ${device})"
fi
log "client log:"; pod_log "$NS" client >&3 || true

# [12] client goes: still allocated thanks to our entry
run "$OC" delete pod client -n "$NS" --wait=true --timeout=60s || true
if wait_for 60 only_our_entry "$CLAIM" && holds_for 60 claim_allocated "$NS" "$CLAIM"; then
  pass 12 "after client deletion: claim still allocated after 60s"
else
  fail 12 "after client deletion: reservedFor=$(claim_reserved_count "$NS" "$CLAIM") allocated=$(claim_device "$NS" "$CLAIM")"
fi

# [12] remove our entry (re-read its index; `test` guards against races)
idx="$(claim_reserved_uids "$NS" "$CLAIM" | grep -nx "$NS_UID" | cut -d: -f1 | head -1 || true)"
idx=$(( ${idx:-1} - 1 ))
if capture out "$OC" patch resourceclaim "$CLAIM" -n "$NS" --subresource=status --type=json \
     -p "[{\"op\":\"test\",\"path\":\"/status/reservedFor/${idx}/uid\",\"value\":\"${NS_UID}\"},{\"op\":\"remove\",\"path\":\"/status/reservedFor/${idx}\"}]"; then
  log "removed our entry at index ${idx}"
else
  fail 12 "could not remove our reservedFor entry"
fi
if wait_for 90 claim_not_allocated "$NS" "$CLAIM"; then
  fail 12 "after removing our entry: the controller cleared status.allocation (unexpected; the design assumes the controller leaves it)"
else
  # Verified on 27 Nov 2026 and expected from the controller source (see
  # header): it only deallocates when it removes the last entry itself.
  pass 12 "after removing our entry: claim still allocated after 90s, the resourceclaim controller does not deallocate for us"
  # [12-c] the owner of the non-pod entry can deallocate itself
  if capture out "$OC" patch resourceclaim "$CLAIM" -n "$NS" --subresource=status --type=json \
       -p '[{"op":"remove","path":"/status/allocation"}]' \
     && wait_for 30 claim_not_allocated "$NS" "$CLAIM"; then
    pass 12-c "clearing status.allocation (with reservedFor empty) is accepted: the controller must deallocate itself"
  else
    fail 12-c "clearing status.allocation by a status patch was rejected"
  fi
fi
dump_claim "$NS" "$CLAIM"

# [12-b] non-pod entry on a claim that was never allocated
claim_manifest "$NS" "$PRE" "$(partition_selector)" | apply_manifest
if capture out "$OC" patch resourceclaim "$PRE" -n "$NS" --subresource=status --type=merge \
     -p "{\"status\":{\"reservedFor\":[$(entry "$PRE")]}}"; then
  info 12-b "reservedFor accepted on an unallocated claim (validation.go:442-444 should forbid it)"
  pod_manifest "$NS" client-b "$PRE" yes | apply_manifest
  if wait_for 120 pod_running "$NS" client-b && claim_allocated "$NS" "$PRE"; then
    pass 12-b "client pod still got the pre-reserved claim allocated and runs"
  else
    info 12-b "client pod did not run with the pre-reserved claim within 120s"
  fi
else
  if printf '%s' "$out" | grep -q "may not be specified when"; then
    info 12-b "reservedFor rejected before allocation: 'may not be specified when \`allocated\` is not set' (validation.go:442-444)"
  else
    info 12-b "reservedFor rejected before allocation (see log)"
  fi
fi
dump_claim "$NS" "$PRE"

phase0_finish
