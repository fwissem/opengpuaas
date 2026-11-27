#!/usr/bin/env bash
# Check 5: the simulated DRA driver's kubelet plugin runs under OpenShift's
# constraints (SCC) and publishes devices. Read-only: creates nothing.
set -euo pipefail
. "$(dirname "$0")/lib.sh"
phase0_init driver-runs 5

SIM_DRIVER_NS="${SIM_DRIVER_NS:-dra-sim-driver}"
DS="${SIM_DRIVER_DS:-dra-example-driver-kubeletplugin}"

# 1. DaemonSet desired == ready
if run "$OC" get daemonset "$DS" -n "$SIM_DRIVER_NS" -o wide; then
  desired="$("$OC" get daemonset "$DS" -n "$SIM_DRIVER_NS" -o jsonpath='{.status.desiredNumberScheduled}')"
  ready="$("$OC" get daemonset "$DS" -n "$SIM_DRIVER_NS" -o jsonpath='{.status.numberReady}')"
  if [ -n "$desired" ] && [ "$desired" -gt 0 ] && [ "$desired" = "${ready:-0}" ]; then
    pass 5 "daemonset ${SIM_DRIVER_NS}/${DS} ready ${ready}/${desired}"
  else
    fail 5 "daemonset ${SIM_DRIVER_NS}/${DS} ready ${ready:-0}/${desired:-0}"
  fi

  # 2. SCC that admitted the plugin pods
  selector="$("$OC" get daemonset "$DS" -n "$SIM_DRIVER_NS" \
    -o go-template='{{range $k, $v := .spec.selector.matchLabels}}{{$k}}={{$v}},{{end}}')"
  selector="${selector%,}"
  run "$OC" get pods -n "$SIM_DRIVER_NS" -l "$selector" -o wide || true
  sccs="$("$OC" get pods -n "$SIM_DRIVER_NS" -l "$selector" \
    -o go-template='{{range .items}}{{.metadata.name}}={{index .metadata.annotations "openshift.io/scc"}} {{end}}' 2>/dev/null || true)"
  info 5 "plugin pod SCC (expected privileged): ${sccs:-<none>}"
else
  fail 5 "daemonset ${SIM_DRIVER_NS}/${DS} not found"
fi

# 3. ResourceSlices published by the driver
devices="$("$OC" get resourceslices \
  -o jsonpath="{range .items[?(@.spec.driver==\"${DRIVER_NAME}\")]}{range .spec.devices[*]}{.name}{\"\\n\"}{end}{end}" 2>/dev/null || true)"
run "$OC" get resourceslices -o wide || true
log "devices of driver ${DRIVER_NAME}:"
printf '%s\n' "$devices" >&3
n_part="$(printf '%s\n' "$devices" | grep -c -- '-partition-' || true)"
n_full="$(printf '%s\n' "$devices" | grep -c -- '-full$' || true)"
if [ "$n_part" -gt 0 ] && [ "$n_full" -gt 0 ]; then
  pass 5 "resourceslices for ${DRIVER_NAME}: ${n_part} partition and ${n_full} full devices"
else
  fail 5 "resourceslices for ${DRIVER_NAME}: ${n_part} partition and ${n_full} full devices (need >= 1 of each)"
fi

# 4. DeviceClass
if run "$OC" get deviceclass "$DEVICE_CLASS" -o yaml; then
  pass 5 "deviceclass ${DEVICE_CLASS} exists"
else
  fail 5 "deviceclass ${DEVICE_CLASS} not found"
fi

phase0_finish
