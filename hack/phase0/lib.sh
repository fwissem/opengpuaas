#!/usr/bin/env bash
# Shared helpers for the phase 0 experiments. Source it, do not execute it:
#   . "$(dirname "$0")/lib.sh"
#   phase0_init <name>
#
# Conventions:
#   - stdout gets one verdict line per check: PASS|FAIL|INFO|SKIP [<check>] <text>
#   - everything else (commands, manifests, object dumps) goes to "$LOG" via fd 3
#   - the EXIT trap calls phase0_cleanup (if the script defines it) and then
#     prints "log: <path>" as the very last line
#   - exit code 0 if no FAIL verdict was printed, 1 otherwise
# shellcheck disable=SC2034  # variables are used by the scripts sourcing this file

OC="${OC:-oc}"
DEVICE_CLASS="${DEVICE_CLASS:-gpu.example.com}"
# The simulated driver uses the same string for driver name, attribute domain
# and DeviceClass name. Kept separate so another driver can be plugged in.
DRIVER_NAME="${DRIVER_NAME:-$DEVICE_CLASS}"
TEST_LABEL_KEY="dra-gpu-portal/test"
TEST_IMAGE="${TEST_IMAGE:-registry.access.redhat.com/ubi9/ubi-minimal:latest}"

FAILED=0
_PHASE0_FINISHED=0
PHASE0_NAME=""
PHASE0_CHECK="?"
NS=""
LOG=""

# phase0_init <name> [check-number]: sets NS=phase0-<name>, opens the log on
# fd 3 and installs the EXIT trap.
phase0_init() {
  PHASE0_NAME="$1"
  PHASE0_CHECK="${2:-?}"
  NS="phase0-${PHASE0_NAME}"
  local dir="${PHASE0_LOG_DIR:-/tmp}"
  mkdir -p "$dir"
  LOG="${dir}/phase0-${PHASE0_NAME}-$(date +%Y%m%d-%H%M%S).log"
  exec 3>>"$LOG"
  log "phase0 ${PHASE0_NAME} started; OC=${OC} DEVICE_CLASS=${DEVICE_CLASS} DRIVER_NAME=${DRIVER_NAME}"
  if [ -z "${KUBECONFIG:-}" ]; then
    log "WARNING: KUBECONFIG is not set, oc falls back to its default config"
  fi
  trap _phase0_on_exit EXIT
}

_phase0_on_exit() {
  local rc=$?
  set +e
  if declare -F phase0_cleanup >/dev/null; then
    log "---- cleanup ----"
    phase0_cleanup >&3 2>&1
  fi
  if [ "$rc" -ne 0 ] && [ "$_PHASE0_FINISHED" != 1 ]; then
    echo "FAIL [${PHASE0_CHECK}] script aborted unexpectedly (rc=${rc}), see log"
    log "aborted with rc=${rc}"
    FAILED=1
  fi
  log "finished; FAILED=${FAILED}"
  echo "log: ${LOG}"
  if [ "$FAILED" = 0 ] && [ "$rc" -eq 0 ]; then exit 0; fi
  exit 1
}

# phase0_finish: call as the last statement of a script.
phase0_finish() {
  _PHASE0_FINISHED=1
  exit "$FAILED"
}

log() { printf '%s %s\n' "$(date +%H:%M:%S)" "$*" >&3; }

_verdict() {
  local v="$1" n="$2"; shift 2
  printf '%s [%s] %s\n' "$v" "$n" "$*"
  log "${v} [${n}] $*"
}
pass() { _verdict PASS "$@"; }
fail() { _verdict FAIL "$@"; FAILED=1; }
info() { _verdict INFO "$@"; }
skip() { _verdict SKIP "$@"; }
# check <n> <text> <command...>: PASS if the command succeeds, FAIL otherwise.
check() {
  local n="$1" text="$2"; shift 2
  if "$@"; then pass "$n" "$text"; else fail "$n" "$text"; fi
}

# run <cmd...>: log the command and its output; returns the command's status.
run() {
  log "+ $*"
  "$@" >&3 2>&1
}

# capture <var> <cmd...>: run the command, store combined output in <var>,
# log both; returns the command's status (use it in `if`, never bare).
capture() {
  local __var="$1"; shift
  local __out __rc=0
  log "+ $*"
  __out="$("$@" 2>&1)" || __rc=$?
  printf '%s\n' "$__out" >&3
  log "  (rc=${__rc})"
  printf -v "$__var" '%s' "$__out"
  return "$__rc"
}

# wait_for <seconds> <cmd...>: poll every 3s until the command succeeds.
wait_for() {
  local timeout="$1"; shift
  local deadline=$(( $(date +%s) + timeout ))
  while true; do
    if "$@" >/dev/null 2>&1; then
      log "wait_for ok: $*"
      return 0
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      log "wait_for TIMEOUT after ${timeout}s: $*"
      return 1
    fi
    sleep 3
  done
}

# holds_for <seconds> <cmd...>: succeed only if the command keeps succeeding
# (polled every 10s) for the whole period.
holds_for() {
  local duration="$1"; shift
  local deadline=$(( $(date +%s) + duration ))
  while true; do
    if ! "$@" >/dev/null 2>&1; then
      log "holds_for BROKEN: $*"
      return 1
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      log "holds_for ok for ${duration}s: $*"
      return 0
    fi
    sleep 10
  done
}

# to_bytes <quantity>: Kubernetes quantity -> integer bytes (prints NaN on error).
to_bytes() {
  awk -v q="$1" 'BEGIN {
    n = q; sub(/[A-Za-z]+$/, "", n); u = substr(q, length(n) + 1)
    if (u == "Ki") m = 1024; else if (u == "Mi") m = 1048576; else if (u == "Gi") m = 1073741824
    else if (u == "Ti") m = 1099511627776; else if (u == "k") m = 1e3; else if (u == "M") m = 1e6
    else if (u == "G") m = 1e9; else if (u == "T") m = 1e12; else if (u == "m") m = 0.001
    else if (u == "") m = 1; else { print "NaN"; exit 1 }
    printf "%.0f\n", n * m }'
}
# mib <bytes>: bytes -> "<n>Mi"
mib() { awk -v b="$1" 'BEGIN { printf "%.0fMi", b / 1048576 }'; }

# ---------------------------------------------------------------- namespaces

# release_claims <ns> [force]: drop every reservedFor entry of every claim in
# the namespace; with "force" also strip the claim finalizers. Needed when a
# claim carries a non-pod reservedFor entry: the resourceclaim controller only
# removes the resource.kubernetes.io/delete-protection finalizer of a deleted
# claim when no reservedFor entry remains
# (pkg/controller/resourceclaim/controller.go, syncClaim:
#  "} else if builtinControllerFinalizer >= 0 && claim.DeletionTimestamp != nil && len(remaining) == 0 {").
release_claims() {
  local ns="$1" force="${2:-}" c
  for c in $("$OC" get resourceclaims -n "$ns" -o name 2>/dev/null); do
    "$OC" patch "$c" -n "$ns" --subresource=status --type=merge \
      -p '{"status":{"reservedFor":null}}' >&3 2>&1 || true
    if [ "$force" = force ]; then
      "$OC" patch "$c" -n "$ns" --type=merge -p '{"metadata":{"finalizers":null}}' >&3 2>&1 || true
    fi
  done
}

# cleanup_ns <ns>...: delete namespaces and wait (bounded). If a namespace is
# stuck, release its claims, then strip claim finalizers.
cleanup_ns() {
  local ns
  for ns in "$@"; do
    "$OC" get ns "$ns" >/dev/null 2>&1 || continue
    log "deleting namespace ${ns}"
    "$OC" delete pods --all -n "$ns" --ignore-not-found --wait=true --timeout=90s >&3 2>&1 || true
    if "$OC" delete ns "$ns" --ignore-not-found --wait=true --timeout=120s >&3 2>&1; then
      continue
    fi
    log "namespace ${ns} not gone after 120s; releasing claims"
    release_claims "$ns"
    if "$OC" wait --for=delete "ns/${ns}" --timeout=60s >&3 2>&1; then
      continue
    fi
    log "namespace ${ns} still not gone; removing claim finalizers"
    release_claims "$ns" force
    "$OC" wait --for=delete "ns/${ns}" --timeout=60s >&3 2>&1 || log "WARNING: namespace ${ns} still terminating"
  done
}

# create_ns <ns> [key=value ...]: (re)create a test namespace with
# dra-gpu-portal/test=true plus the given labels.
create_ns() {
  local ns="$1"; shift
  cleanup_ns "$ns"
  ns_manifest "$ns" "$@" | apply_manifest
}

ns_manifest() {
  local ns="$1" kv; shift
  printf 'apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n  labels:\n    %s: "true"\n' "$ns" "$TEST_LABEL_KEY"
  for kv in "$@"; do printf '    %s: "%s"\n' "${kv%%=*}" "${kv#*=}"; done
}

# apply_manifest [extra oc args]: `oc create` objects from stdin, logging the
# manifest and the output. Returns oc's status.
apply_manifest() {
  local m
  m="$(cat)"
  log "+ ${OC} create $* -f - <<EOF"
  printf '%s\nEOF\n' "$m" >&3
  printf '%s\n' "$m" | "$OC" create "$@" -f - >&3 2>&1
}

# ----------------------------------------------------------------- manifests

# partition_selector: CEL expression that matches one partition, never a full card.
partition_selector() {
  printf 'device.attributes["%s"].partitionable == true && !has(device.attributes["%s"].full)' \
    "$DRIVER_NAME" "$DRIVER_NAME"
}

# claim_spec_yaml <indent> [cel]: a ResourceClaimSpec body, indented.
claim_spec_yaml() {
  local ind="$1" cel="${2:-}"
  {
    printf 'devices:\n'
    printf '  requests:\n'
    printf '  - name: gpu\n'
    printf '    exactly:\n'
    printf '      deviceClassName: %s\n' "$DEVICE_CLASS"
    printf '      allocationMode: ExactCount\n'
    printf '      count: 1\n'
    if [ -n "$cel" ]; then
      printf '      selectors:\n'
      printf '      - cel:\n'
      printf '          expression: |-\n'
      printf '            %s\n' "$cel"
    fi
  } | sed "s/^/${ind}/"
}

# claim_manifest <ns> <name> [cel-selector]
claim_manifest() {
  local ns="$1" name="$2" cel="${3:-}"
  cat <<YAML
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: ${name}
  namespace: ${ns}
  labels:
    ${TEST_LABEL_KEY}: "true"
spec:
$(claim_spec_yaml '  ' "$cel")
YAML
}

# claim_template_manifest <ns> <name> [cel-selector]
claim_template_manifest() {
  local ns="$1" name="$2" cel="${3:-}"
  cat <<YAML
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: ${name}
  namespace: ${ns}
  labels:
    ${TEST_LABEL_KEY}: "true"
spec:
  metadata:
    labels:
      ${TEST_LABEL_KEY}: "true"
  spec:
$(claim_spec_yaml '    ' "$cel")
YAML
}

# pod_manifest <ns> <name> <claim-name> <attach: yes|no> [source: claim|template]
#   attach=yes: the container lists the claim in resources.claims (device injected)
#   attach=no : the claim is only listed in spec.resourceClaims (pod reserves it,
#               no container gets the device)
#   source=template: <claim-name> is a ResourceClaimTemplate name
pod_manifest() {
  local ns="$1" name="$2" claim="$3" attach="$4" source="${5:-claim}"
  local ref="resourceClaimName"
  [ "$source" = template ] && ref="resourceClaimTemplateName"
  cat <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: ${name}
  namespace: ${ns}
  labels:
    ${TEST_LABEL_KEY}: "true"
spec:
  terminationGracePeriodSeconds: 2
  resourceClaims:
  - name: gpu
    ${ref}: ${claim}
  containers:
  - name: main
    image: ${TEST_IMAGE}
    command: ["sh", "-c", "env | grep -E '^(GPU_DEVICE|DRA_)' ; sleep infinity"]
    securityContext:
      allowPrivilegeEscalation: false
      capabilities:
        drop: ["ALL"]
      seccompProfile:
        type: RuntimeDefault
    resources:
      requests:
        cpu: 5m
        memory: 8Mi
      limits:
        cpu: 50m
        memory: 32Mi
YAML
  if [ "$attach" = yes ]; then
    printf '      claims:\n      - name: gpu\n'
  fi
}

# ------------------------------------------------------------------- queries
# All queries use jsonpath (missing fields print nothing) so that no jq is needed.

pod_phase()       { "$OC" get "pod/$2" -n "$1" -o jsonpath='{.status.phase}' 2>/dev/null; }
pod_running()     { [ "$(pod_phase "$1" "$2")" = Running ]; }
pod_log()         { "$OC" logs -n "$1" "$2" 2>/dev/null; }
pod_gone()        { ! "$OC" get "pod/$2" -n "$1" >/dev/null 2>&1; }
claim_exists()    { "$OC" get "resourceclaim/$2" -n "$1" >/dev/null 2>&1; }
claim_gone()      { ! claim_exists "$1" "$2"; }
claim_device()    { "$OC" get "resourceclaim/$2" -n "$1" -o jsonpath='{.status.allocation.devices.results[0].device}' 2>/dev/null; }
claim_allocated() { [ -n "$(claim_device "$1" "$2")" ]; }
# true only if the claim exists and has no allocation
claim_not_allocated() { claim_exists "$1" "$2" && ! claim_allocated "$1" "$2"; }
claim_reserved_uids() {
  "$OC" get "resourceclaim/$2" -n "$1" -o jsonpath='{range .status.reservedFor[*]}{.uid}{"\n"}{end}' 2>/dev/null
}
claim_reserved_count() { claim_reserved_uids "$1" "$2" | grep -c . || true; }
claim_reserved_is()    { [ "$(claim_reserved_count "$1" "$2")" = "$3" ]; }
dump_claim()      { run "$OC" get "resourceclaim/$2" -n "$1" -o yaml || true; }
