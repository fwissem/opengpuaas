#!/usr/bin/env bash
# Checks 8 and 11: one claim shared by a "holder" pod (claim listed in
# spec.resourceClaims only) and a "client" pod (claim attached to its
# container); the device is injected only into the client; the claim is
# deallocated when the last consumer is gone.
#
# Deallocation source, Kubernetes release-1.36,
# pkg/controller/resourceclaim/controller.go (syncClaim): pod entries in
# status.reservedFor whose pod is gone or done are dropped, and
#   if len(remaining) < len(claim.Status.ReservedFor) { ...
#       if len(remaining) == 0 { ... claim.Status.Allocation = nil
# i.e. the controller deallocates when it removes the last entry itself.
set -euo pipefail
. "$(dirname "$0")/lib.sh"
phase0_init shared 8

CLAIM=shared
phase0_cleanup() { cleanup_ns "$NS"; }

create_ns "$NS"
claim_manifest "$NS" "$CLAIM" "$(partition_selector)" | apply_manifest
pod_manifest "$NS" holder "$CLAIM" no | apply_manifest
pod_manifest "$NS" client "$CLAIM" yes | apply_manifest

if ! "$OC" wait --for=jsonpath='{.status.phase}'=Running pod/holder pod/client -n "$NS" --timeout=120s >&3 2>&1; then
  fail 8 "holder and client not Running within 120s"
  run "$OC" get pods -n "$NS" -o wide || true
  run "$OC" get events -n "$NS" --sort-by=.lastTimestamp || true
  dump_claim "$NS" "$CLAIM"
  phase0_finish
fi
pass 8 "holder (attach=no) and client (attach=yes) Running with one shared claim"
dump_claim "$NS" "$CLAIM"

device="$(claim_device "$NS" "$CLAIM")"
count="$(claim_reserved_count "$NS" "$CLAIM")"
if [ -n "$device" ] && [ "$count" = 2 ]; then
  pass 8 "claim allocated (${device}) and reservedFor has 2 entries"
else
  fail 8 "claim allocation='${device}' reservedFor entries=${count} (want allocated and 2)"
fi

client_has_device() { pod_log "$NS" client | grep -Eq "^GPU_DEVICE_[A-Za-z0-9_]*=${device}\$"; }
if [ -n "$device" ] && wait_for 30 client_has_device; then
  pass 8 "client pod sees GPU_DEVICE env for ${device}"
else
  fail 8 "client pod log has no GPU_DEVICE_*=${device} line"
fi
log "client log:"; pod_log "$NS" client >&3 || true

# [11] the holder reserves the claim but gets no device.
holder_uid="$("$OC" get pod holder -n "$NS" -o jsonpath='{.metadata.uid}')"
log "holder log:"; pod_log "$NS" holder >&3 || true
if pod_running "$NS" holder \
   && claim_reserved_uids "$NS" "$CLAIM" | grep -qx "$holder_uid" \
   && ! pod_log "$NS" holder | grep -q '^GPU_DEVICE_'; then
  pass 11 "holder Running and in reservedFor, but no GPU_DEVICE_ env (device not attached)"
else
  fail 11 "holder: running=$(pod_phase "$NS" holder) reserved=$(claim_reserved_uids "$NS" "$CLAIM" | grep -cx "$holder_uid" || true) GPU_DEVICE_ lines=$(pod_log "$NS" holder | grep -c '^GPU_DEVICE_' || true)"
fi

# status.devices is only written by drivers that support it
# (DRAResourceClaimDeviceStatus; simulated driver: GPU_DEVICE_STATUS).
devstatus="$("$OC" get resourceclaim "$CLAIM" -n "$NS" -o jsonpath='{.status.devices}' 2>/dev/null || true)"
if [ -n "$devstatus" ]; then
  info 8 "status.devices: ${devstatus}"
else
  info 8 "status.devices empty (driver does not publish device status)"
fi

# Release step 1: client goes, holder keeps the claim allocated.
run "$OC" delete pod client -n "$NS" --wait=true --timeout=60s || true
if wait_for 60 claim_reserved_is "$NS" "$CLAIM" 1 && claim_allocated "$NS" "$CLAIM"; then
  pass 8 "after deleting client: reservedFor has 1 entry, claim still allocated"
else
  fail 8 "after deleting client: reservedFor=$(claim_reserved_count "$NS" "$CLAIM") allocated=$(claim_device "$NS" "$CLAIM")"
fi

# Release step 2: last consumer goes, claim is deallocated.
run "$OC" delete pod holder -n "$NS" --wait=true --timeout=60s || true
if wait_for 90 claim_not_allocated "$NS" "$CLAIM"; then
  pass 8 "after deleting holder: status.allocation cleared (claim released with its last consumer)"
else
  fail 8 "after deleting holder: claim still allocated after 90s"
fi
dump_claim "$NS" "$CLAIM"

phase0_finish
