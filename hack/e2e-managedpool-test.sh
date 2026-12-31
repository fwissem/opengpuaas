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
unset E2E_RESULT_FILE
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

# The result file for make release-check (E2E_RESULT_FILE), with an oc and a git
# that answer from the variables below: written after a whole pass, about a known
# image, tree and cluster, and in no other case.
cat > "$dir/oc" <<'OC'
#!/usr/bin/env bash
# Once go test has run: STUB_LATER is the image of all three, and STUB_LOG_LOST
# takes the operator's start line away.
[ -z "$STUB_LOG_LOST" ] || [ ! -e "$STUB_ARGS" ] || STUB_LOG=""
[ -z "$STUB_LATER" ] || [ ! -e "$STUB_ARGS" ] || STUB_OPERATOR="$STUB_LATER" STUB_CONTROLLER="$STUB_LATER" STUB_PORTAL="$STUB_LATER"
case "$*" in
  *"rollout status"*) exit "$STUB_ROLLOUT" ;;
  "get namespace kube-system "*) printf '%s' "$STUB_CLUSTER" ;;
  "get opengpuaas cluster "*) printf '%s' opengpuaas ;;
  *"logs deployment/opengpuaas-operator") printf '%s\n' '{"level":"INFO","msg":"other"}' "$STUB_LOG" ;;
  "-n opengpuaas-operator get deployment opengpuaas-operator "*) printf '%s' "$STUB_OPERATOR" ;;
  "-n opengpuaas get deployment opengpuaas-controller "*) printf '%s' "$STUB_CONTROLLER" ;;
  "-n opengpuaas get deployment opengpuaas-portal "*) printf '%s' "$STUB_PORTAL" ;;
  *) echo "oc was asked: $*" >&2; exit 1 ;;
esac
OC
cat > "$dir/git" <<'GIT'
#!/usr/bin/env bash
case "$*" in
  "status --porcelain") printf '%s' "$STUB_CHANGED" ;;
  "rev-parse --verify HEAD^{tree}") echo "$STUB_TREE" ;;
  "rev-parse --verify abc1234^{tree}") echo "$STUB_IMAGE_TREE" ;;
  *) echo "git was asked: $*" >&2; exit 1 ;;
esac
GIT
chmod +x "$dir/oc" "$dir/git"
tree=7ee0000000000000000000000000000000000000
digest="sha256:$(printf '1%.0s' {1..64})"
other="quay.io/example/app@sha256:$(printf '2%.0s' {1..64})"
cluster=0a000000-0000-4000-8000-000000000001
export E2E_OC=oc E2E_RESULT_FILE="$dir/result.json"
# record <what> <exit code wanted> <is go test started: yes|no> [VAR=value]...
# runs a whole pass with one answer changed; a file may be there only at exit code 0.
record() {
  local v what="$1" want="$2" starts="$3" image="quay.io/example/app@$digest" got=no
  shift 3
  rm -f "$STUB_ARGS" "$E2E_RESULT_FILE"
  export STUB_ROLLOUT=0 STUB_CLUSTER=$cluster STUB_OPERATOR="$image" STUB_CONTROLLER="$image" STUB_PORTAL="$image" STUB_LATER="" STUB_LOG_LOST="" \
    STUB_CHANGED="" STUB_TREE=$tree STUB_IMAGE_TREE=$tree STUB_TWO="$two" \
    STUB_LOG='{"level":"INFO","msg":"starting operator","version":"v0.3.0-1-gabc1234 (commit abc1234)","namespace":"x"}'
  for v in "$@"; do export "${v?}"; done
  check "$what" "$want" 0 "$all" "$one" "$STUB_TWO" "$three" PASS
  [ -e "$STUB_ARGS" ] && got=yes
  [ "$got" = "$starts" ] || { echo "FAIL $what: go test started: $got, want $starts"; failures=$((failures + 1)); }
  if [ "$want" -ne 0 ] && [ -e "$E2E_RESULT_FILE" ]; then echo "FAIL $what: it left a result file"; failures=$((failures + 1)); fi
}
record "a whole pass is recorded" 0 yes
want="^\\{\"tree\":\"$tree\",\"image\":\"$digest\",\"cluster\":\"$cluster\",\"finished\":\"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:]{8}Z\",\"result\":\"managed pools: 4 of 4 expected tests passed, 0 failed, 0 skipped\"\\}\$"
grep -qE "$want" "$E2E_RESULT_FILE" || { echo "FAIL: the result file: $(cat "$E2E_RESULT_FILE" 2>&1)"; failures=$((failures + 1)); }
record "a skipped test is not recorded" 1 yes STUB_TWO="${two/PASS/SKIP}"
record "a start line that is gone after the test" 0 yes STUB_LOG_LOST=yes
record "a changed worktree" 1 no STUB_CHANGED=" M go.mod"
record "an image of another tree" 1 no STUB_IMAGE_TREE=9990000000000000000000000000000000000000
record "an image of a changed worktree" 1 no STUB_LOG='{"msg":"starting operator","version":"v0.3.0-1-gabc1234-dirty (commit abc1234)"}'
record "no start line in the operator's log" 1 no STUB_LOG=""
record "a commit that is not in this clone" 1 no STUB_LOG='{"msg":"starting operator","version":"v0.3.0-1-gdef5678 (commit def5678)"}'
grep -q "or its commit is not in this clone" "$dir/said" || { echo "FAIL: it does not say that the commit may be missing: $(cat "$dir/said")"; failures=$((failures + 1)); }
record "the controller has another image" 1 no STUB_CONTROLLER="$other"
record "the operator has another image" 1 no STUB_OPERATOR="$other"
record "the portal has another image" 1 no STUB_PORTAL="$other"
record "an image without a digest" 1 no STUB_OPERATOR=quay.io/example/app:v1 STUB_CONTROLLER=quay.io/example/app:v1 STUB_PORTAL=quay.io/example/app:v1
record "a Deployment that is not rolled out" 1 no STUB_ROLLOUT=1
record "a cluster that does not answer" 1 no STUB_CLUSTER=""
record "another image after the test" 1 yes STUB_LATER="$other"
record "a folder that is not there" 1 no E2E_RESULT_FILE="$dir/none/result.json"
E2E_RESULT_FILE="$dir/result.json"
rm -f "$STUB_ARGS"
echo "an earlier result" > "$E2E_RESULT_FILE"
check "a result file that is there already" 1 0 "$all" "$one" "$two" "$three" PASS
[ ! -e "$STUB_ARGS" ] && [ "$(cat "$E2E_RESULT_FILE")" = "an earlier result" ] || { echo "FAIL: an earlier result file is not left alone"; failures=$((failures + 1)); }

[ "$failures" -eq 0 ] || { echo "e2e-managedpool-test: $failures failed"; exit 1; }
echo "e2e-managedpool-test: ok"
