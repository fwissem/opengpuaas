#!/usr/bin/env bash
# Check 9: the RHOAI minimal Jupyter workbench image can be pulled and started
# on the node (pull time, image size, start-up, memory footprint).
# Set SKIP_NOTEBOOK=1 to skip; NOTEBOOK_IMAGE overrides the image reference.
set -euo pipefail

if [ "${SKIP_NOTEBOOK:-0}" = 1 ]; then
  echo "SKIP [9] notebook image check skipped (SKIP_NOTEBOOK=1)"
  exit 0
fi

. "$(dirname "$0")/lib.sh"
phase0_init notebook 9

NOTEBOOK_IMAGE="${NOTEBOOK_IMAGE:-registry.redhat.io/rhoai/odh-workbench-jupyter-minimal-cpu-py312-rhel9@sha256:70f68dd3b4a8bd38acad560f37977fa3b690af504c9871d7bea7f4e914161f60}"
DIGEST="${NOTEBOOK_IMAGE##*@}"
POD=notebook

phase0_cleanup() { cleanup_ns "$NS"; }

notebook_pod_manifest() {
  cat <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: ${POD}
  namespace: ${NS}
  labels:
    ${TEST_LABEL_KEY}: "true"
spec:
  terminationGracePeriodSeconds: 5
  containers:
  - name: notebook
    image: ${NOTEBOOK_IMAGE}
    ports:
    - name: notebook
      containerPort: 8888
      protocol: TCP
    securityContext:
      allowPrivilegeEscalation: false
      capabilities:
        drop: ["ALL"]
      seccompProfile:
        type: RuntimeDefault
    resources:
      requests:
        cpu: 50m
        memory: 256Mi
      limits:
        cpu: "1"
        memory: 1Gi
YAML
}

create_ns "$NS"
t0="$(date +%s)"
notebook_pod_manifest | apply_manifest

if wait_for 600 pod_running "$NS" "$POD"; then
  t1="$(date +%s)"
  info 9 "Pending->Running in $(( t1 - t0 ))s (includes image pull)"
else
  fail 9 "notebook pod not Running within 600s (phase $(pod_phase "$NS" "$POD"))"
  run "$OC" get events -n "$NS" --sort-by=.lastTimestamp || true
  run "$OC" describe pod "$POD" -n "$NS" || true
  phase0_finish
fi
pulled="$("$OC" get events -n "$NS" --field-selector "involvedObject.name=${POD},reason=Pulled" \
  -o jsonpath='{range .items[*]}{.message}{"\n"}{end}' 2>/dev/null || true)"
if [ -n "$pulled" ]; then info 9 "kubelet: ${pulled}"; fi
run "$OC" get events -n "$NS" --sort-by=.lastTimestamp || true

node="$("$OC" get pod "$POD" -n "$NS" -o jsonpath='{.spec.nodeName}')"
size="$("$OC" get node "$node" -o jsonpath='{range .status.images[*]}{.sizeBytes}{" "}{.names}{"\n"}{end}' \
  | grep -F "$DIGEST" | awk '{print $1; exit}' || true)"
if [ -n "$size" ]; then
  info 9 "image size on ${node}: $(mib "$size") (${size} bytes)"
else
  info 9 "image ${DIGEST} not listed in ${node} status.images (list is capped)"
fi

jupyter_ready() { pod_log "$NS" "$POD" | grep -i jupyter | grep -qi http; }
if wait_for 180 jupyter_ready; then
  pass 9 "notebook Running and Jupyter announced its URL: $(pod_log "$NS" "$POD" | grep -i jupyter | grep -i http | head -1 | cut -c1-120)"
else
  fail 9 "no Jupyter ready line (jupyter + http) in the log within 180s"
fi
log "notebook log:"; pod_log "$NS" "$POD" >&3 || true

# memory after 60s of idling
end=$(( $(date +%s) + 60 ))
while [ "$(date +%s)" -lt "$end" ]; do sleep 5; done
mem="$("$OC" adm top pod "$POD" -n "$NS" --no-headers 2>/dev/null | awk '{print $3}' || true)"
info 9 "memory usage after 60s: ${mem:-n/a (metrics not available)}"

phase0_finish
