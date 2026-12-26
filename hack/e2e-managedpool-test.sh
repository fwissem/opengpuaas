#!/usr/bin/env bash
# Tests hack/e2e-managedpool.sh with a go that only prints a result: it is green for
# exactly the expected tests, and for nothing else. Run by make scripts-check.
set -u
cd "$(dirname "$0")/.." || exit 1
dir="$(mktemp -d)" || exit 1
trap 'rm -rf "$dir"' EXIT
cat > "$dir/go" <<'GO'
#!/usr/bin/env bash
echo "$*" > "$STUB_ARGS"
cat "$STUB_OUT"
exit "$STUB_RC"
GO
chmod +x "$dir/go"
export STUB_ARGS="$dir/args" STUB_OUT="$dir/out" STUB_RC=0 PATH="$dir:$PATH"

one="    --- PASS: TestManagedPool/its_DeviceClass_is_nobody_else's (2.10s)"
two="    --- PASS: TestManagedPool/a_binding_that_is_taken_away_comes_back (31.00s)"
three="    --- PASS: TestManagedPool/a_second_pool_closes_nothing (270.40s)"
all="--- PASS: TestManagedPool (900.00s)"
failures=0
# check <what> <exit code wanted> <exit code of go test> <its lines>...
check() {
  local what="$1" want="$2" rc
  STUB_RC="$3"
  shift 3
  printf '%s\n' "=== RUN   TestManagedPool" "$@" > "$STUB_OUT"
  bash hack/e2e-managedpool.sh > "$dir/said" 2>&1
  rc=$?
  [ "$rc" -eq "$want" ] && return
  echo "FAIL $what: exit code $rc, want $want"
  sed 's/^/    /' "$dir/said"
  failures=$((failures + 1))
}

check "all passed" 0 0 "$all" "$one" "$two" "$three" PASS
grep -q -- "-tags e2e,managedpool .*-run ^TestManagedPool " "$STUB_ARGS" || { echo "FAIL: go was asked: $(cat "$STUB_ARGS")"; failures=$((failures + 1)); }
check "nothing ran" 1 0 "testing: warning: no tests to run" PASS
check "one did not run" 1 0 "$all" "$one" "$two" PASS
check "one was skipped" 1 0 "$all" "$one" "$two" "${three/PASS/SKIP}" PASS
check "one more was skipped" 1 0 "$all" "$one" "$two" "$three" "--- SKIP: TestManagedPoolMore (0.00s)" PASS
check "one that is not listed" 1 0 "$all" "$one" "$two" "$three" "--- PASS: TestManagedPoolMore (0.00s)" PASS
check "go test failed after all passed" 1 1 "$all" "$one" "$two" "$three" FAIL
check "one failed" 1 1 "${all/PASS/FAIL}" "$one" "${two/PASS/FAIL}" "$three" FAIL

[ "$failures" -eq 0 ] || { echo "e2e-managedpool-test: $failures failed"; exit 1; }
echo "e2e-managedpool-test: ok"
