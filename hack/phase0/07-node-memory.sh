#!/usr/bin/env bash
# Check 7: node memory headroom. Prints allocatable memory, the sum of memory
# requests of scheduled pods (from `oc describe node`, "Allocated resources")
# and the actual usage (`oc adm top node`). PASS if allocatable - requests
# exceeds MIN_HEADROOM (default 256Mi) on every node. Read-only.
set -euo pipefail
. "$(dirname "$0")/lib.sh"
phase0_init node-memory 7

MIN_HEADROOM="${MIN_HEADROOM:-256Mi}"
min_bytes="$(to_bytes "$MIN_HEADROOM")"

nodes="$("$OC" get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')"
if [ -z "$nodes" ]; then
  fail 7 "no nodes found"
  phase0_finish
fi

run "$OC" adm top node || info 7 "oc adm top node failed (metrics not available?)"

for node in $nodes; do
  alloc_q="$("$OC" get node "$node" -o jsonpath='{.status.allocatable.memory}')"
  alloc_b="$(to_bytes "$alloc_q")"
  desc="$("$OC" describe node "$node")"
  printf '%s\n' "$desc" | sed -n '/^Allocated resources:/,/^Events:/p' >&3
  req_q="$(printf '%s\n' "$desc" | awk '/^Allocated resources:/ {s = 1} s && $1 == "memory" {print $2; exit}')"
  if [ -z "$req_q" ]; then
    fail 7 "${node}: could not parse memory requests from oc describe node"
    continue
  fi
  req_b="$(to_bytes "$req_q")"
  usage="$("$OC" adm top node "$node" --no-headers 2>/dev/null | awk '{print $4 " (" $5 ")"}' || true)"
  headroom=$(( alloc_b - req_b ))
  info 7 "${node}: allocatable $(mib "$alloc_b"), requested $(mib "$req_b"), usage ${usage:-n/a}"
  if [ "$headroom" -gt "$min_bytes" ]; then
    pass 7 "${node}: request headroom $(mib "$headroom") > ${MIN_HEADROOM}"
  else
    fail 7 "${node}: request headroom $(mib "$headroom") <= ${MIN_HEADROOM}"
  fi
done

phase0_finish
