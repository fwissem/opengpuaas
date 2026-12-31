#!/usr/bin/env bash
# Tests hack/e2e-managedpool.sh with a go that only prints a result: it is green for
# exactly the expected tests, and for nothing else. Run by make scripts-check.
set -u
cd "$(dirname "$0")/.." || exit 1
# Each case starts many small programs, slow on Windows: eight copies of this
# script (its argument: which one), each with its own folder, share the cases.
# set -m: without it a program in the background ignores the interrupt of one case.
shard="${1:-}"
[[ $shard =~ ^[0-7]?$ ]] || { echo "e2e-managedpool-test: no copy $shard, it would run no case"; exit 1; }
if [ -z "$shard" ]; then
  set -m
  pids=() bad=0
  for shard in 0 1 2 3 4 5 6 7; do bash hack/e2e-managedpool-test.sh "$shard" & pids+=("$!"); done
  for p in "${pids[@]}"; do wait "$p" || bad=1; done
  [ "$bad" -eq 0 ] || { echo "e2e-managedpool-test: failed"; exit 1; }
  echo "e2e-managedpool-test: ok"
  exit 0
fi
turn=0 ran=no
# mine counts the case, and says whether this copy runs it.
mine() { turn=$((turn + 1)); ran=no; [ $((turn % 8)) -eq "$shard" ] && ran=yes; }
dir="$(mktemp -d)" || exit 1
trap 'rm -rf "$dir"' EXIT
cat > "$dir/go" <<'GO'
#!/usr/bin/env bash
echo "$*" > "$STUB_ARGS"
cat "$STUB_OUT"
case "${STUB_APPEARS:-}" in # what another run puts at the place of the result
  file) echo "another result" > "$E2E_RESULT_FILE" ;;
  link) ln -s "$STUB_NOWHERE" "$E2E_RESULT_FILE" ;;
  folder) mkdir "$E2E_RESULT_FILE" ;;
esac
[ -z "${STUB_SIGNAL:-}" ] || kill -s "$STUB_SIGNAL" "$PPID"
exit "$STUB_RC"
GO
# These do their work, and STUB_BROKEN=<name> then says that it failed, once go
# test has run (STUB_BROKEN_FIRST: from the start). A broken ln makes nothing.
# They are on the PATH only for a case that asks for one: each costs a process.
mkdir "$dir/tmp" "$dir/broken" || exit 1
for tool in tee tr sed sort date cat mktemp ln; do
  real="$(command -v "$tool")" || exit 1
  cat > "$dir/broken/$tool" <<TOOL
#!/bin/bash
[ "\${STUB_BROKEN_FIRST:-} $tool" != "ln ln" ] || exit 1
[ "\${STUB_BROKEN:-} $tool" != "ln ln" ] || [ ! -e "\$STUB_ARGS" ] || exit 1
"$real" "\$@" || exit
[ "\${STUB_BROKEN_FIRST:-}" != $tool ] || exit 1
[ "\${STUB_BROKEN:-}" != $tool ] || [ ! -e "\$STUB_ARGS" ]
TOOL
done
cat > "$dir/sleep" <<'SLEEP'
#!/usr/bin/env bash
touch "$STUB_SLEPT" # it only notes that it was asked
SLEEP
chmod +x "$dir/go" "$dir/sleep" "$dir/broken"/*
unset E2E_RESULT_FILE STUB_APPEARS STUB_SIGNAL STUB_BROKEN STUB_BROKEN_FIRST
# A link to nothing must be a link in Git Bash too, not a copy.
export MSYS="${MSYS:-} winsymlinks:lnk" CYGWIN="${CYGWIN:-} winsymlinks:lnk"
export STUB_ARGS="$dir/args" STUB_OUT="$dir/out" STUB_SLEPT="$dir/slept" STUB_NOWHERE="$dir/nowhere" STUB_RC=0 PATH="$dir:$PATH"

one="    --- PASS: TestManagedPool/its_DeviceClass_is_nobody_else's (2.10s)"
two="    --- PASS: TestManagedPool/a_binding_that_is_taken_away_comes_back (31.00s)"
three="    --- PASS: TestManagedPool/a_second_pool_closes_nothing (270.40s)"
all="--- PASS: TestManagedPool (900.00s)"
failures=0
# check <what> <exit code wanted> <exit code of go test> <its lines>...
check() { mine || return 0; run_case "$@"; }
run_case() {
  local what="$1" want="$2" rc path="$PATH"
  [ -z "${STUB_BROKEN:-}${STUB_BROKEN_FIRST:-}" ] || path="$dir/broken:$PATH"
  STUB_RC="$3"
  shift 3
  printf '%s\n' "=== RUN   TestManagedPool" "$@" > "$STUB_OUT"
  { PATH="$path" TMPDIR="$dir/tmp" bash hack/e2e-managedpool.sh > "$dir/said" 2>&1; } 2> /dev/null # no word about a stopped one
  rc=$?
  [ -z "$(ls -A "$dir/tmp")" ] || { echo "FAIL $what: it left its temporary file"; failures=$((failures + 1)); rm -f "$dir/tmp"/*; }
  [ "$rc" -eq "$want" ] && return
  echo "FAIL $what: exit code $rc, want $want"
  sed 's/^/    /' "$dir/said"
  failures=$((failures + 1))
}

check "all passed" 0 0 "$all" "$one" "$two" "$three" PASS
[ "$ran" = no ] || grep -q -- "-tags e2e,managedpool .*-run ^TestManagedPool " "$STUB_ARGS" || { echo "FAIL: go was asked: $(cat "$STUB_ARGS")"; failures=$((failures + 1)); }
check "nothing ran" 1 0 "testing: warning: no tests to run" PASS
check "one did not run" 1 0 "$all" "$one" "$two" PASS
check "one was skipped" 1 0 "$all" "$one" "$two" "${three/PASS/SKIP}" PASS
check "one more was skipped" 1 0 "$all" "$one" "$two" "$three" "--- SKIP: TestManagedPoolMore (0.00s)" PASS
check "one that is not listed" 1 0 "$all" "$one" "$two" "$three" "--- PASS: TestManagedPoolMore (0.00s)" PASS
check "go test failed after all passed" 1 1 "$all" "$one" "$two" "$three" FAIL
check "one failed" 1 1 "${all/PASS/FAIL}" "$one" "${two/PASS/FAIL}" "$three" FAIL
check "one more failed, and go test says ok" 1 0 "$all" "$one" "$two" "$three" "--- FAIL: TestManagedPoolMore (0.00s)" PASS
for tool in tee tr sed sort; do
  rm -f "$STUB_ARGS"
  STUB_BROKEN=$tool check "$tool failed, with all passed in what it gave" 1 0 "$all" "$one" "$two" "$three" PASS
done

# The result file for make release-check (E2E_RESULT_FILE), with an oc and a git
# that answer from the variables below: written after a whole pass, about a known
# image, tree and cluster, and in no other case.
cat > "$dir/oc" <<'OC'
#!/usr/bin/env bash
# Once go test has run: STUB_LATER is the image of all three, and STUB_LOG_LOST
# takes the operator's start line away.
[ -z "$STUB_LOG_LOST" ] || [ ! -e "$STUB_ARGS" ] || STUB_LOG=""
[ -z "$STUB_LATER" ] || [ ! -e "$STUB_ARGS" ] || STUB_OPERATOR="$STUB_LATER" STUB_CONTROLLER="$STUB_LATER" STUB_PORTAL="$STUB_LATER"
# STUB_AFTER is one more VAR=value from then on, until STUB_BACK=yes and a wait.
if [ -n "$STUB_AFTER" ] && [ -e "$STUB_ARGS" ] && { [ -z "$STUB_BACK" ] || [ ! -e "$STUB_SLEPT" ]; }; then export "${STUB_AFTER?}"; fi
case "$*" in
  *"rollout status"*) [ "$STUB_ROLLOUT" = 0 ] || exit 1 ;;
  "get namespace kube-system "*) printf '%s' "$STUB_CLUSTER" ;;
  "get opengpuaas cluster "*minimumDuration*) printf '%s' "opengpuaas $STUB_ASKED" ;;
  "get opengpuaas cluster "*) printf '%s' opengpuaas ;;
  "-n opengpuaas get configmap opengpuaas-policy-params "*) printf '%s' "$STUB_MINIMUM" ;;
  "get validatingadmissionpolicybindings --field-selector metadata.name=gpu-claim-write-protection "*) printf '%s' "$STUB_BINDING" ;;
  "get namespaces "*) printf '%s' "$STUB_NAMESPACES" ;;
  "get gpupoolclasses.opengpuaas.io "*) printf '%s' "$STUB_POOLS" ;;
  "get deviceclasses.resource.k8s.io "*) printf '%s' "$STUB_CLASSES" ;;
  *"logs deployment/opengpuaas-operator") printf '%s\n' '{"level":"INFO","msg":"other"}' "$STUB_LOG" ;;
  "-n opengpuaas-operator get deployment opengpuaas-operator "*) printf '%s' "$STUB_OPERATOR" ;;
  "-n opengpuaas get deployment opengpuaas-controller "*) printf '%s' "$STUB_CONTROLLER" ;;
  "-n opengpuaas get deployment opengpuaas-portal "*) printf '%s' "$STUB_PORTAL" ;;
  *) echo "oc was asked: $*" >&2; exit 1 ;;
esac
# A read that gives its answer and then fails: STUB_FAILS=<part of it>, from the
# start or, with STUB_FAILS_LATER, once go test has run.
[ -z "$STUB_FAILS" ] || [[ "$*" != *"$STUB_FAILS"* ]] || exit 1
[ -z "$STUB_FAILS_LATER" ] || [ ! -e "$STUB_ARGS" ] || [[ "$*" != *"$STUB_FAILS_LATER"* ]] || exit 1
OC
cat > "$dir/git" <<'GIT'
#!/usr/bin/env bash
case "$*" in
  "status --porcelain") printf '%s' "$STUB_CHANGED" ;;
  "rev-parse --verify HEAD^{tree}") echo "$STUB_TREE" ;;
  "rev-parse --verify abc1234^{tree}") echo "$STUB_IMAGE_TREE" ;;
  *) echo "git was asked: $*" >&2; exit 1 ;;
esac
[ -z "$STUB_FAILS" ] || [[ "$*" != *"$STUB_FAILS"* ]] || exit 1
[ -z "$STUB_FAILS_LATER" ] || [ ! -e "$STUB_ARGS" ] || [[ "$*" != *"$STUB_FAILS_LATER"* ]] || exit 1
GIT
chmod +x "$dir/oc" "$dir/git"
tree=7ee0000000000000000000000000000000000000
digest="sha256:$(printf '1%.0s' {1..64})"
other="quay.io/example/app@sha256:$(printf '2%.0s' {1..64})"
cluster=0a000000-0000-4000-8000-000000000001
binding="gpu-claim-write-protection Deny "
export E2E_OC=oc E2E_RESULT_FILE="$dir/result.json"
# record <what> <exit code wanted> <is go test started: yes|no> [VAR=value]...
# runs a whole pass with one answer changed; a file may be there only at exit code 0.
record() {
  mine || return 0
  local v what="$1" want="$2" starts="$3" image="quay.io/example/app@$digest" got=no
  shift 3
  rm -rf "$STUB_ARGS" "$STUB_SLEPT" "$E2E_RESULT_FILE"
  export STUB_ROLLOUT=0 STUB_CLUSTER=$cluster STUB_OPERATOR="$image" STUB_CONTROLLER="$image" STUB_PORTAL="$image" STUB_LATER="" STUB_LOG_LOST="" \
    STUB_ASKED=1s STUB_MINIMUM=1s STUB_BINDING="$binding" STUB_NAMESPACES="default kube-system managed-by-hand end" STUB_POOLS=" end" STUB_CLASSES="sim-a end" \
    STUB_AFTER="" STUB_BACK="" STUB_FAILS="" STUB_FAILS_LATER="" STUB_APPEARS="" STUB_SIGNAL="" STUB_BROKEN="" STUB_BROKEN_FIRST="" E2E_RECOVERY_WAIT=0 \
    STUB_CHANGED="" STUB_TREE=$tree STUB_IMAGE_TREE=$tree STUB_TWO="$two" \
    STUB_LOG='{"level":"INFO","msg":"starting operator","version":"v0.3.0-1-gabc1234 (commit abc1234)","namespace":"x"}'
  for v in "$@"; do export "${v?}"; done
  run_case "$what" "$want" 0 "$all" "$one" "$STUB_TWO" "$three" PASS
  [ -e "$STUB_ARGS" ] && got=yes
  [ "$got" = "$starts" ] || { echo "FAIL $what: go test started: $got, want $starts"; failures=$((failures + 1)); }
  [ -z "$(compgen -G "$dir/result.json.*")" ] || { echo "FAIL $what: it left a part of a result"; failures=$((failures + 1)); rm -f "$dir"/result.json.*; }
  [ -z "$STUB_APPEARS" ] || return 0
  if [ "$want" -ne 0 ] && [ -e "$E2E_RESULT_FILE" ]; then echo "FAIL $what: it left a result file"; failures=$((failures + 1)); fi
}
record "a whole pass is recorded" 0 yes
want="^\\{\"tree\":\"$tree\",\"image\":\"$digest\",\"cluster\":\"$cluster\",\"finished\":\"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:]{8}Z\",\"result\":\"managed pools: 4 of 4 expected tests passed, 0 failed, 0 skipped\"\\}\$"
[ "$ran" = no ] || grep -qE "$want" "$E2E_RESULT_FILE" || { echo "FAIL: the result file: $(cat "$E2E_RESULT_FILE" 2>&1)"; failures=$((failures + 1)); }
record "a skipped test is not recorded" 1 yes STUB_TWO="${two/PASS/SKIP}"
record "a start line that is gone after the test" 0 yes STUB_LOG_LOST=yes
record "a changed worktree" 1 no STUB_CHANGED=" M go.mod"
record "an image of another tree" 1 no STUB_IMAGE_TREE=9990000000000000000000000000000000000000
record "an image of a changed worktree" 1 no STUB_LOG='{"msg":"starting operator","version":"v0.3.0-1-gabc1234-dirty (commit abc1234)"}'
record "no start line in the operator's log" 1 no STUB_LOG=""
record "a commit that is not in this clone" 1 no STUB_LOG='{"msg":"starting operator","version":"v0.3.0-1-gdef5678 (commit def5678)"}'
[ "$ran" = no ] || grep -q "or its commit is not in this clone" "$dir/said" || { echo "FAIL: it does not say that the commit may be missing: $(cat "$dir/said")"; failures=$((failures + 1)); }
record "the controller has another image" 1 no STUB_CONTROLLER="$other"
record "the operator has another image" 1 no STUB_OPERATOR="$other"
record "the portal has another image" 1 no STUB_PORTAL="$other"
record "an image without a digest" 1 no STUB_OPERATOR=quay.io/example/app:v1 STUB_CONTROLLER=quay.io/example/app:v1 STUB_PORTAL=quay.io/example/app:v1
record "a Deployment that is not rolled out" 1 no STUB_ROLLOUT=1
record "a cluster that does not answer" 1 no STUB_CLUSTER=""
for v in "${cluster^^}" "$cluster " " $cluster" "${cluster//-/}" "0a0000000-000-4000-8000-000000000001" "------------------------------------" "{$cluster}" "$cluster$cluster"; do
  record "a cluster named '$v'" 1 no STUB_CLUSTER="$v"
done
record "another image after the test" 1 yes STUB_LATER="$other"
record "a place inside the repository" 1 no E2E_RESULT_FILE=hack/result.json
ln -s "$PWD/hack" "$dir/way-in" || exit 1
record "a place inside the repository, through a link" 1 no E2E_RESULT_FILE="$dir/way-in/result.json"
record "a folder that is not there" 1 no E2E_RESULT_FILE="$dir/none/result.json"
E2E_RESULT_FILE="$dir/result.json"
rm -f "$STUB_ARGS"
echo "an earlier result" > "$E2E_RESULT_FILE"
check "a result file that is there already" 1 0 "$all" "$one" "$two" "$three" PASS
[ ! -e "$STUB_ARGS" ] && [ "$(cat "$E2E_RESULT_FILE")" = "an earlier result" ] || { echo "FAIL: an earlier result file is not left alone"; failures=$((failures + 1)); }


# What another run put there in the meantime stays, and so does a link to nothing.
stays() { # <what> <true when it is as it was>...
  [ "$ran" = yes ] || return 0
  local what="$1"
  shift
  "$@" || { echo "FAIL $what: it was not left alone"; failures=$((failures + 1)); }
}
record "a result that appears during the test" 1 yes STUB_APPEARS=file
stays "a result that appears" [ "$(cat "$E2E_RESULT_FILE")" = "another result" ]
record "a link that appears during the test" 1 yes STUB_APPEARS=link
stays "a link that appears" [ -L "$E2E_RESULT_FILE" ]
stays "what that link names" [ ! -e "$STUB_NOWHERE" ]
record "a folder that appears during the test" 1 yes STUB_APPEARS=folder
stays "a folder that appears" [ -z "$(ls -A "$E2E_RESULT_FILE")" ]
rm -rf "$E2E_RESULT_FILE" "$STUB_ARGS"
ln -s "$STUB_NOWHERE" "$E2E_RESULT_FILE" || exit 1
STUB_APPEARS="" check "a link to nothing that is there already" 1 0 "$all" "$one" "$two" "$three" PASS
stays "a link that is there" [ -L "$E2E_RESULT_FILE" ]
stays "the test after a link" [ ! -e "$STUB_ARGS" ]
stays "what a link that is there names" [ ! -e "$STUB_NOWHERE" ]

# A command that fails after a good answer.
for v in tee tr sed sort date mktemp cat ln; do record "$v fails after the test" 1 yes STUB_BROKEN="$v"; done
record "sed fails before the test" 1 no STUB_BROKEN_FIRST=sed
record "a folder without hard links" 1 no STUB_BROKEN_FIRST=ln
for v in "status --porcelain" "HEAD^{tree}" "{.spec.namespace}" "rollout status deployment/opengpuaas-portal" "get deployment opengpuaas-controller" \
  "get namespace kube-system" "minimumDuration}" "get configmap" "get validatingadmissionpolicybindings" "get namespaces" "get gpupoolclasses" "get deviceclasses"; do
  record "a failed '$v' after the test" 1 yes STUB_FAILS_LATER="$v"
done
for v in "status --porcelain" "get deployment opengpuaas-operator" "get configmap" "get namespaces"; do
  record "a failed '$v' before the test" 1 no STUB_FAILS="$v"
done
record "a failed log of the operator" 1 no STUB_FAILS="logs deployment"
record "a failed look for the commit" 1 no STUB_FAILS="abc1234^{tree}"

# What the test must leave: seen as it must be before a result counts.
for v in STUB_MINIMUM="" STUB_MINIMUM=10m STUB_ASKED=10m STUB_BINDING="" STUB_BINDING="gpu-claim-write-protection Warn " \
  STUB_BINDING="gpu-claim-write-protection Deny Audit " STUB_BINDING='gpu-claim-write-protection Deny {"namespaceSelector":{}}' STUB_BINDING="${binding}2026-12-31T00:00:00Z" \
  STUB_NAMESPACES="kube-system min-probe-0a1b2c3d end" STUB_NAMESPACES="kube-system managed-0a1b2c3d end" STUB_NAMESPACES="kube-system" STUB_NAMESPACES=" end" \
  STUB_POOLS="managed-0a1b2c3d end" STUB_POOLS="other managed-0a1b2c3d-b end" STUB_POOLS="" \
  STUB_CLASSES="sim-a managed-0a1b2c3d end" STUB_CLASSES="managed-0a1b2c3d-other end" STUB_CLASSES="sim-a"; do
  record "after the test $v" 1 yes STUB_AFTER="$v"
done
record "another minimum before the test" 1 no STUB_ASKED=10m
record "a pool of an earlier run" 1 no STUB_POOLS="managed-0a1b2c3d end"
record "the setting comes back a little later" 0 yes STUB_AFTER=STUB_MINIMUM="" STUB_BACK=yes E2E_RECOVERY_WAIT=60
stays "the wait for the setting" [ -e "$STUB_SLEPT" ]
record "the second pool goes a little later" 0 yes STUB_AFTER="STUB_POOLS=managed-0a1b2c3d-b end" STUB_BACK=yes E2E_RECOVERY_WAIT=60
record "the binding stays away" 1 yes STUB_AFTER=STUB_BINDING="" E2E_RECOVERY_WAIT=1
record "a time to wait that is no number" 1 no E2E_RECOVERY_WAIT=1m
record "the test is stopped" 143 yes STUB_SIGNAL=TERM
record "the test is interrupted, and go test says ok" 130 yes STUB_SIGNAL=INT
# The names that are looked for are those that the test gives.
stays "the name of the test's namespace and pools" grep -qF 'newTestNamespace(t, "managed")' test/e2e/managedpool_test.go
stays "the name of the suite's own namespace" grep -qF 'name := "min-probe-" + ' test/e2e/main_test.go

[ "$failures" -eq 0 ]
