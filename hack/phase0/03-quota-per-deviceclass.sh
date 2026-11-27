#!/usr/bin/env bash
# Check 3: ResourceQuota per device class works for ResourceClaims.
#
# Quota resource name, Kubernetes release-1.36:
#   staging/src/k8s.io/api/core/v1/types.go:7785-7786
#     // resource.k8s.io devices requested with a certain DeviceClass, number
#     ResourceClaimsPerClass string = ".deviceclass.resource.k8s.io/devices"
#   pkg/quota/v1/evaluator/core/resource_claims.go:49-52
#     // V1ResourceByDeviceClass returns a quota resource name by device class.
#     // gpuclass -> gpuclass.deviceclass.resource.k8s.io/devices
#     func V1ResourceByDeviceClass(className string) corev1.ResourceName {
#         return corev1.ResourceName(className + corev1.ResourceClaimsPerClass)
#   pkg/quota/v1/evaluator/core/resource_claims.go:234-235 and 269-284 (Usage):
#     the claim object itself is charged (count/resourceclaims.resource.k8s.io)
#     and, for an `exactly` request in ExactCount mode, `request.Exactly.Count`
#     devices of `<deviceClassName>.deviceclass.resource.k8s.io/devices`.
#     Usage is computed from the claim spec, i.e. at claim creation, before any
#     allocation happens.
set -euo pipefail
. "$(dirname "$0")/lib.sh"
phase0_init quota-per-deviceclass 3

QUOTA_RES="${DEVICE_CLASS}.deviceclass.resource.k8s.io/devices"
COUNT_RES="count/resourceclaims.resource.k8s.io"

phase0_cleanup() { cleanup_ns "$NS"; }

quota_manifest() {
  cat <<YAML
apiVersion: v1
kind: ResourceQuota
metadata:
  name: gpu-quota
  namespace: ${NS}
  labels:
    ${TEST_LABEL_KEY}: "true"
spec:
  hard:
    ${QUOTA_RES}: "2"
    ${COUNT_RES}: "3"
YAML
}

quota_used() {
  "$OC" get resourcequota gpu-quota -n "$NS" \
    -o go-template="{{with .status.used}}{{index . \"$1\"}}{{end}}" 2>/dev/null
}
quota_hard_set() {
  [ -n "$("$OC" get resourcequota gpu-quota -n "$NS" \
    -o go-template="{{with .status.hard}}{{index . \"${QUOTA_RES}\"}}{{end}}" 2>/dev/null)" ]
}
quota_used_is() { [ "$(quota_used "$1")" = "$2" ]; }

create_ns "$NS"
quota_manifest | apply_manifest
# The quota admission plugin only enforces a quota whose status.hard has been
# filled in by the resourcequota controller.
if ! wait_for 60 quota_hard_set; then
  fail 3 "ResourceQuota status.hard not populated within 60s"
  phase0_finish
fi
info 3 "quota resource name: ${QUOTA_RES} (hard 2), ${COUNT_RES} (hard 3)"

ok=1
for c in claim-1 claim-2; do
  if ! claim_manifest "$NS" "$c" | apply_manifest; then ok=0; fi
done
if [ "$ok" = 1 ]; then
  pass 3 "two 1-device claims accepted under a 2-device quota"
else
  fail 3 "a claim within the quota was rejected (see log)"
fi

create_claim() { claim_manifest "$NS" "$1" | "$OC" create -f -; }
out=""
if capture out create_claim claim-3; then
  fail 3 "third claim accepted although the device quota is exhausted"
elif printf '%s' "$out" | grep -qi "exceeded quota"; then
  pass 3 "third claim rejected with an exceeded-quota error"
else
  fail 3 "third claim rejected, but not by quota (see log)"
fi

run "$OC" get resourcequota gpu-quota -n "$NS" -o yaml || true
run "$OC" describe resourcequota gpu-quota -n "$NS" || true

# Usage is charged at creation: no pod references the claims, so none of them
# is allocated, yet status.used already counts their devices.
if wait_for 30 quota_used_is "$QUOTA_RES" 2; then
  unallocated=0
  for c in claim-1 claim-2; do
    if claim_not_allocated "$NS" "$c"; then unallocated=$((unallocated + 1)); fi
  done
  info 3 "status.used ${QUOTA_RES}=2, ${COUNT_RES}=$(quota_used "$COUNT_RES") while ${unallocated}/2 claims are unallocated: quota is charged at claim creation"
else
  info 3 "status.used ${QUOTA_RES}=$(quota_used "$QUOTA_RES") (expected 2) after 30s"
fi

phase0_finish
