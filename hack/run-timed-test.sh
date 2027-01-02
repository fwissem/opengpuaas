#!/usr/bin/env bash
# Tests make verify, make fast and make verify-after-fast on stub checks, with a failure at every
# position: a failed quick check stops the run, a failed long check does not stop the other long
# checks, and any failure ends with a non-zero exit code. Run by make scripts-check.
set -u
cd "$(dirname "$0")/.." || exit 1
# The caller's make may carry its own settings (TIMINGS_FILE in CI).
unset MAKEFLAGS MFLAGS MAKELEVEL KEEP_GOING TIMINGS_FILE
dir="$(mktemp -d)" || exit 1
trap 'rm -rf "$dir"' EXIT
cat > "$dir/stubs.mk" <<'MK'
.PHONY: q1 q2 l1 l2 l3
q1 q2 l1 l2 l3:
	@echo $@ >> "$$STUB_RAN"; case " $$STUB_FAILING " in *" $@ "*) exit 1;; esac
MK
# MAKEFILES reaches every nested make, so the real targets run with the stubs.
export MAKEFILES="$dir/stubs.mk" STUB_RAN="$dir/ran" STUB_FAILING=""

failures=0
# check <target> <failing checks> <checks that must run> <failures listed at the end>
check() {
  local rc ran listed want_rc=0
  [ -z "$2" ] || want_rc=1
  STUB_FAILING="$2"
  : > "$STUB_RAN"
  make --no-print-directory "$1" FAST_CHECKS="q1 q2" FULL_CHECKS="l1 l2 l3" > "$dir/out" 2>&1
  rc=$?
  [ "$rc" -eq 0 ] || rc=1
  ran="$(tr -d '\r' < "$STUB_RAN" | xargs)"
  listed="$(tr -d '\r' < "$dir/out" | sed -n 's/^FAILED checks: //p')"
  if [ "$rc" = "$want_rc" ] && [ "$ran" = "$3" ] && [ "$listed" = "$4" ]; then return; fi
  echo "FAIL make $1, failing \"$2\": failed=$rc ran \"$ran\" listed \"$listed\"; want failed=$want_rc ran \"$3\" listed \"$4\""
  failures=$((failures + 1))
}

check verify "" "q1 q2 l1 l2 l3" ""
check verify "q1" "q1" ""
check verify "q2" "q1 q2" ""
check verify "l1" "q1 q2 l1 l2 l3" "l1"
check verify "l2" "q1 q2 l1 l2 l3" "l2"
check verify "l3" "q1 q2 l1 l2 l3" "l3"
check fast "q1" "q1" ""
check verify-after-fast "l1 l3" "l1 l2 l3" "l1 l3"

[ "$failures" -eq 0 ] || { echo "run-timed-test: $failures failed"; exit 1; }
echo "run-timed-test: ok"
