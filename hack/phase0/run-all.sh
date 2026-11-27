#!/usr/bin/env bash
# Run every numbered phase 0 script in order, continue on failure, and print
# a summary table. Exit 0 only if every script exited 0.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
export PHASE0_LOG_DIR="${PHASE0_LOG_DIR:-/tmp}"
mkdir -p "$PHASE0_LOG_DIR"

rows=()
overall=0
for script in "$here"/[0-9][0-9]-*.sh; do
  name="$(basename "$script")"
  echo "=== ${name}"
  out_file="$(mktemp "${PHASE0_LOG_DIR}/phase0-run-all.XXXXXX")"
  set +e
  bash "$script" 2>&1 | tee "$out_file"
  rc="${PIPESTATUS[0]}"
  set -e
  p="$(grep -c '^PASS ' "$out_file" || true)"
  f="$(grep -c '^FAIL ' "$out_file" || true)"
  i="$(grep -c '^INFO ' "$out_file" || true)"
  s="$(grep -c '^SKIP ' "$out_file" || true)"
  logp="$(sed -n 's/^log: //p' "$out_file" | tail -1)"
  rm -f "$out_file"
  if [ "$rc" -eq 0 ]; then result=ok; else result=FAILED; overall=1; fi
  rows+=("$(printf '%-36s %-7s %4s %4s %4s %4s  %s' "$name" "$result" "$p" "$f" "$i" "$s" "${logp:--}")")
  echo
done

echo "=== summary"
printf '%-36s %-7s %4s %4s %4s %4s  %s\n' SCRIPT RESULT PASS FAIL INFO SKIP LOG
for r in "${rows[@]}"; do printf '%s\n' "$r"; done
exit "$overall"
