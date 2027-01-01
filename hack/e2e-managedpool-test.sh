#!/usr/bin/env bash
# Tests hack/e2e-managedpool.sh with a go that only prints a result: it is green for
# exactly the expected tests, and for nothing else. Run by make scripts-check.
set -u
# Nothing here may reach a cluster, also when a stand-in is missing. So what the
# wrapper, the suite (TestMain) and their clients read from the environment goes
# first: E2E_* with E2E_USER_PASSWORD, E2E_MANAGED_MODELS, E2E_MANAGED_MEMORY,
# E2E_OC, E2E_BASH, E2E_RESULT_FILE, E2E_RECOVERY_WAIT and E2E_TIMEOUT; the
# client configuration, also the one of a pod, and the address that a client takes
# without one (KUBERNETES_MASTER); and what makes bash read another file or folder
# first.
unset "${!E2E_@}" KUBERNETES_MASTER KUBERNETES_SERVICE_HOST KUBERNETES_SERVICE_PORT BASH_ENV CDPATH
export KUBECONFIG=/dev/null
cd "$(dirname "$0")/.." || exit 1
# Each case starts many small programs, slow on Windows: eight copies of this
# script (its argument: which one), each with its own folder, share the cases.
# set -m: without it a program in the background ignores the interrupt of one case.
shard="${1:-}"
# Three more arguments, for the cases of the stand-ins themselves: setup runs these
# cases, cases is the whole without them, ready ends after the first case.
[[ $shard =~ ^([0-7]|setup|cases|ready)?$ ]] || { echo "e2e-managedpool-test: no copy $shard, it would run no case"; exit 1; }
if [ -z "$shard" ] || [ "$shard" = cases ]; then
  copies=(0 1 2 3 4 5 6 7)
  [ "$shard" = cases ] || copies+=(setup)
  set -m
  pids=() bad=0
  for shard in "${copies[@]}"; do bash hack/e2e-managedpool-test.sh "$shard" & pids+=("$!"); done
  for p in "${pids[@]}"; do wait "$p" || bad=1; done
  [ "$bad" -eq 0 ] || { echo "e2e-managedpool-test: failed"; exit 1; }
  echo "e2e-managedpool-test: ok"
  exit 0
fi
turn=0 ran=no
# mine counts the case, and says whether this copy runs it.
mine() { turn=$((turn + 1)); ran=no; [[ $shard = ready || $((turn % 8)) = "$shard" ]] && ran=yes; }
dir="$(mktemp -d)" || exit 1
trap 'rm -rf "$dir"' EXIT
# With a trap bash waits for the wrapper to end, and only then goes and takes the
# stand-ins away. Without one it goes at once, and the wrapper calls the real tools.
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
no_stand_in() { echo "FAIL: the stand-in for $1 is not ready, so no further case is run"; exit 1; }
: > "$dir/kubeconfig" || no_stand_in "the client configuration"
export KUBECONFIG="$dir/kubeconfig" STUB_KUBECONFIG="$dir/kubeconfig"
# Each stand-in answers to stand-in, which shows that it works, and notes every other
# call in one list.
cat > "$dir/go" <<'GO' || no_stand_in go
#!/usr/bin/env bash
[ "$*" != stand-in ] || { echo "go is a stand-in"; exit; }
echo "go $*" >> "$STUB_CALLS"
[ "$KUBECONFIG" = "$STUB_KUBECONFIG" ] && [ -z "${E2E_USER_PASSWORD+set}${E2E_MANAGED_MODELS+set}${KUBERNETES_SERVICE_HOST+set}${KUBERNETES_MASTER+set}" ] || { echo "live settings reached go test"; exit 1; }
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
  cat > "$dir/broken/$tool" <<TOOL || no_stand_in "$tool"
#!/bin/bash
[ "\${STUB_BROKEN_FIRST:-} $tool" != "ln ln" ] || exit 1
[ "\${STUB_BROKEN:-} $tool" != "ln ln" ] || [ ! -e "\$STUB_ARGS" ] || exit 1
"$real" "\$@" || exit
[ "\${STUB_BROKEN_FIRST:-}" != "$tool stopped" ] || kill -s TERM "\$PPID"
[ "\${STUB_BROKEN_FIRST:-}" != $tool ] || exit 1
[ "\${STUB_BROKEN:-}" != $tool ] || [ ! -e "\$STUB_ARGS" ]
TOOL
done
cat > "$dir/sleep" <<'SLEEP' || no_stand_in sleep
#!/usr/bin/env bash
[ "$*" != stand-in ] || { echo "sleep is a stand-in"; exit; }
echo "sleep $*" >> "$STUB_CALLS"
touch "$STUB_SLEPT" # it only notes that it was asked
SLEEP
# An oc and a git that answer from the variables of record, below.
cat > "$dir/oc" <<'OC' || no_stand_in oc
#!/usr/bin/env bash
[ "$*" != stand-in ] || { echo "oc is a stand-in"; exit; }
echo "oc $*" >> "$STUB_CALLS"
# Once go test has run: STUB_LATER is the image of all three, and STUB_LOG_LOST
# takes the operator's start line away.
[ -z "$STUB_LOG_LOST" ] || [ ! -e "$STUB_ARGS" ] || STUB_LOG=""
[ -z "$STUB_LATER" ] || [ ! -e "$STUB_ARGS" ] || STUB_OPERATOR="$STUB_LATER" STUB_CONTROLLER="$STUB_LATER" STUB_PORTAL="$STUB_LATER"
# STUB_AFTER is one more VAR=value from then on, until STUB_BACK=yes and a wait.
if [ -n "$STUB_AFTER" ] && [ -e "$STUB_ARGS" ] && { [ -z "$STUB_BACK" ] || [ ! -e "$STUB_SLEPT" ]; }; then export "${STUB_AFTER?}"; fi
case "$*" in
  *"rollout status"*) [ "$STUB_ROLLOUT" = 0 ] || exit 1 ;;
  "get namespace kube-system "*) printf '%s' "$STUB_CLUSTER" ;;
  "get opengpuaas cluster "*minimumDuration*) printf '%s' "$STUB_NAMESPACE $STUB_ASKED" ;;
  "get opengpuaas cluster "*) printf '%s' "$STUB_NAMESPACE" ;;
  "-n opengpuaas get configmap opengpuaas-policy-params "* | "-n elsewhere get configmap opengpuaas-policy-params "*) printf '%s' "$STUB_MINIMUM" ;;
  "get validatingadmissionpolicybindings --field-selector metadata.name=gpu-claim-write-protection "*) printf '%s' "$STUB_BINDING" ;;
  "get namespaces "*) printf '%s' "$STUB_NAMESPACES" ;;
  "get gpupoolclasses.opengpuaas.io "*) printf '%s' "$STUB_POOLS" ;;
  "get deviceclasses.resource.k8s.io "*) printf '%s' "$STUB_CLASSES" ;;
  *"logs deployment/opengpuaas-operator") printf '%s\n' '{"level":"INFO","msg":"other"}' "$STUB_LOG" ;;
  "-n opengpuaas-operator get deployment opengpuaas-operator "*) printf '%s' "$STUB_OPERATOR" ;;
  "-n opengpuaas get deployment opengpuaas-controller "* | "-n elsewhere get deployment opengpuaas-controller "*) printf '%s' "$STUB_CONTROLLER" ;;
  "-n opengpuaas get deployment opengpuaas-portal "* | "-n elsewhere get deployment opengpuaas-portal "*) printf '%s' "$STUB_PORTAL" ;;
  *) echo "oc was asked: $*" >&2; exit 1 ;;
esac
# A read that gives its answer and then fails: STUB_FAILS=<part of it>, from the
# start or, with STUB_FAILS_LATER, once go test has run.
[ -z "$STUB_FAILS" ] || [[ "$*" != *"$STUB_FAILS"* ]] || exit 1
[ -z "$STUB_FAILS_LATER" ] || [ ! -e "$STUB_ARGS" ] || [[ "$*" != *"$STUB_FAILS_LATER"* ]] || exit 1
OC
cat > "$dir/git" <<'GIT' || no_stand_in git
#!/usr/bin/env bash
[ "$*" != stand-in ] || { echo "git is a stand-in"; exit; }
echo "git $*" >> "$STUB_CALLS"
# As git does: with GIT_DIR it speaks of that checkout, here one with another tree.
[ -z "${GIT_DIR:-}" ] || STUB_TREE="$STUB_OTHER_TREE" STUB_IMAGE_TREE="$STUB_OTHER_TREE"
case "$*" in
  "status --porcelain") printf '%s' "$STUB_CHANGED" ;; # a new file may be hidden by a setting
  "status --porcelain --untracked-files=all") printf '%s' "$STUB_CHANGED$STUB_HIDDEN" ;;
  "rev-parse --verify HEAD^{tree}") echo "$STUB_TREE" ;;
  "rev-parse --verify abc1234^{tree}") echo "$STUB_IMAGE_TREE" ;;
  *) echo "git was asked: $*" >&2; exit 1 ;;
esac
[ -z "$STUB_FAILS" ] || [[ "$*" != *"$STUB_FAILS"* ]] || exit 1
[ -z "$STUB_FAILS_LATER" ] || [ ! -e "$STUB_ARGS" ] || [[ "$*" != *"$STUB_FAILS_LATER"* ]] || exit 1
GIT
for tool in go oc git sleep broken/{tee,tr,sed,sort,date,cat,mktemp,ln}; do
  chmod +x "$dir/$tool" || no_stand_in "$tool"
done
unset STUB_APPEARS STUB_SIGNAL STUB_BROKEN STUB_BROKEN_FIRST
# A link to nothing must be a link in Git Bash too, not a copy.
export MSYS="${MSYS:-} winsymlinks:lnk" CYGWIN="${CYGWIN:-} winsymlinks:lnk"
export STUB_CALLS="$dir/calls" STUB_ARGS="$dir/args" STUB_OUT="$dir/out" STUB_SLEPT="$dir/slept" STUB_NOWHERE="$dir/nowhere" STUB_RC=0
# The wrapper calls by name what comes first on the PATH, and a file that is not
# there, cannot be run, or is in a folder that the PATH cannot name is passed over
# for the real tool. So each must be found, be the own one and answer before any case,
# and be there again before each. One that goes in the middle of a case is not seen:
# then the settings that are cleared above are what keeps a real tool from a cluster.
is_first() { # <folder> <tool>: with that folder first on the PATH
  local PATH="$1:$PATH"
  [ -f "$1/$2" ] && [ -x "$1/$2" ] && [ "$(command -v "$2")" = "$1/$2" ] || no_stand_in "$2"
}
for tool in go oc git sleep; do is_first "$dir" "$tool"; done
for tool in tee tr sed sort date cat mktemp ln; do is_first "$dir/broken" "$tool"; done
path="$PATH" # as it came
pause="$(command -v sleep)" || exit 1 # the real one
export PATH="$dir:$PATH"
for tool in go oc git sleep; do [ "$("$tool" stand-in)" = "$tool is a stand-in" ] || no_stand_in "$tool"; done

one="    --- PASS: TestManagedPool/its_DeviceClass_is_nobody_else's (2.10s)"
two="    --- PASS: TestManagedPool/a_binding_that_is_taken_away_comes_back (31.00s)"
three="    --- PASS: TestManagedPool/a_second_pool_closes_nothing (270.40s)"
all="--- PASS: TestManagedPool (900.00s)"
failures=0
# check <what> <exit code wanted> <exit code of go test> <its lines>...
check() { mine || return 0; run_case "$@"; }
run_case() {
  local what="$1" want="$2" rc first="" tool
  [ -z "${STUB_BROKEN:-}${STUB_BROKEN_FIRST:-}" ] || first="$dir/broken:"
  STUB_RC="$3"
  shift 3
  printf '%s\n' "=== RUN   TestManagedPool" "$@" > "$STUB_OUT"
  for tool in go oc git sleep; do is_first "$dir" "$tool"; done
  { PATH="$first$PATH" TMPDIR="$dir/tmp" bash hack/e2e-managedpool.sh > "$dir/said" 2>&1; } 2> /dev/null # no word about a stopped one
  rc=$?
  [ -z "$(ls -A "$dir/tmp")" ] || { echo "FAIL $what: it left its temporary file"; failures=$((failures + 1)); rm -f "$dir/tmp"/*; }
  [ "$rc" -eq "$want" ] && return
  echo "FAIL $what: exit code $rc, want $want"
  sed 's/^/    /' "$dir/said"
  failures=$((failures + 1))
}

# Setup: a stand-in that is not there or cannot be run stops a copy, and the whole,
# before the wrapper is called. The tools behind it on the PATH only note a call.
if [ "$shard" = setup ]; then
  fakes="$dir/fakes" behind="$dir/behind"
  mkdir "$fakes" "$behind" || exit 1
  for tool in go oc git; do
    printf '#!/usr/bin/env bash\necho "%s $*" >> "%s"\nexit 1\n' "$tool" "$dir/called" > "$behind/$tool" && chmod +x "$behind/$tool" || exit 1
  done
  # chmod does its work, and then spoils the stand-in that SPOILED names.
  cat > "$fakes/chmod" <<CHMOD || exit 1
#!/bin/bash
PATH=/usr/bin:/bin
chmod "\$@" || exit
[ "\${2##*/}" = "\${SPOILED#* }" ] || exit 0
case "\$SPOILED" in
  missing*) rm -f "\$2" ;;
  modeless*) chmod a-x "\$2" ;;
  failed*) exit 1 ;;
esac
CHMOD
  # ls comes after each case: here it takes one stand-in away, before the next.
  cat > "$fakes/ls" <<LS || exit 1
#!/bin/bash
PATH=/usr/bin:/bin
[ "\${SPOILED% *}" != vanished ] || rm -f "\${KUBECONFIG%/*}/\${SPOILED#* }"
ls "\$@"
LS
  # mktemp without an argument is the wrapper's, just before it calls go: here the
  # copy that waits for this wrapper gets a signal, and time to go away.
  cat > "$fakes/mktemp" <<MKTEMP || exit 1
#!/bin/bash
PATH=/usr/bin:/bin
if [ "\$#" -eq 0 ] && [ "\${SPOILED% *}" = stopped ]; then
  kill -s "\${SPOILED#* }" "\$(cat "$dir/pid")"
  sleep 1
  export TMPDIR="$dir"
fi
mktemp "\$@"
MKTEMP
  chmod +x "$fakes"/* || exit 1
  # spoiled <what is spoiled> <argument for this script> <folder for its files>
  spoiled() {
    local rc
    rm -f "$dir/called"
    PATH="$fakes:$behind:$path" SPOILED="$1" TMPDIR="$3" E2E_RESULT_FILE="$dir/result.json" bash hack/e2e-managedpool-test.sh "$2" > "$dir/said" 2>&1
    rc=$?
    [ "$rc" -ne 0 ] || { echo "FAIL $1, argument $2: it is green"; failures=$((failures + 1)); }
    grep -q "^FAIL: the stand-in for .* is not ready" "$dir/said" || { echo "FAIL $1, argument $2: it does not say so: $(head -n 5 "$dir/said")"; failures=$((failures + 1)); }
    [ ! -e "$dir/called" ] || { echo "FAIL $1, argument $2: what is behind was called: $(head -n 5 "$dir/called")"; failures=$((failures + 1)); }
    [ ! -e "$dir/result.json" ] || { echo "FAIL $1, argument $2: it left a result file"; failures=$((failures + 1)); }
  }
  for tool in go oc git; do spoiled "missing $tool" 1 "$dir/tmp"; done
  spoiled "missing go" cases "$dir/tmp"
  spoiled "failed go" 1 "$dir/tmp"
  touch "$dir/modes" && chmod a-x "$dir/modes" || exit 1
  printf '#!/bin/bash\n' > "$dir/modes"
  if [ -x "$dir/modes" ]; then
    echo "e2e-managedpool-test: file modes do not hold here: a stand-in that cannot be run is not tried"
  else
    for tool in go oc git; do spoiled "modeless $tool" 1 "$dir/tmp"; done
    spoiled "modeless go" cases "$dir/tmp"
  fi
  mkdir "$dir/a:b" || exit 1
  spoiled "nothing, but a folder that the PATH cannot name" 1 "$dir/a:b"
  for tool in go oc git; do spoiled "vanished $tool" 1 "$dir/tmp"; done
  # A copy that is stopped while its wrapper runs keeps its stand-ins until that ends.
  for v in "HUP 129" "INT 130" "TERM 143"; do
    [[ $(trap -p "${v% *}") != *"''"* ]] || continue # ignored since the start (nohup): it stops no copy
    rm -f "$dir/called"
    PATH="$fakes:$behind:$path" SPOILED="stopped ${v% *}" TMPDIR="$dir/tmp" bash -c 'echo $$ > "$1/pid"; exec bash hack/e2e-managedpool-test.sh ready' - "$dir" > "$dir/said" 2>&1
    rc=$?
    "$pause" 3 # a wrapper that was left behind would call go by now
    [ "$rc" -eq "${v#* }" ] || { echo "FAIL a copy stopped by $v: exit code $rc: $(head -n 5 "$dir/said")"; failures=$((failures + 1)); }
    [ ! -e "$dir/called" ] || { echo "FAIL a copy stopped by $v: what is behind was called: $(head -n 5 "$dir/called")"; failures=$((failures + 1)); }
    [ -d "$dir/tmp" ] && [ -z "$(ls -A "$dir/tmp")" ] || { echo "FAIL a copy stopped by $v: it left its folder"; failures=$((failures + 1)); }
  done
  # The control: nothing spoiled, and live settings that must not get through.
  rm -f "$dir/called"
  PATH="$fakes:$behind:$path" SPOILED="" TMPDIR="$dir/tmp" E2E_RESULT_FILE="$dir/result.json" E2E_USER_PASSWORD=live E2E_MANAGED_MODELS=a,b \
    KUBERNETES_SERVICE_HOST=live KUBERNETES_MASTER=live KUBECONFIG="$dir/live" bash hack/e2e-managedpool-test.sh ready > "$dir/said" 2>&1 || { echo "FAIL the control: $(cat "$dir/said")"; failures=$((failures + 1)); }
  [ ! -e "$dir/called" ] || { echo "FAIL the control: what is behind was called: $(cat "$dir/called")"; failures=$((failures + 1)); }
  [ "$failures" -eq 0 ]
  exit
fi

check "all passed" 0 0 "$all" "$one" "$two" "$three" PASS
[ "$ran" = no ] || grep -q -- "-tags e2e,managedpool .*-run ^TestManagedPool " "$STUB_ARGS" || { echo "FAIL: go was asked: $(cat "$STUB_ARGS")"; failures=$((failures + 1)); }
[ "$shard" != ready ] || { [ "$failures" -eq 0 ]; exit; }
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

# The result file for make release-check (E2E_RESULT_FILE): written after a whole
# pass, about a known image, tree and cluster, and in no other case.
tree=7ee0000000000000000000000000000000000000
digest="sha256:$(printf '1%.0s' {1..64})"
other="quay.io/example/app@sha256:$(printf '2%.0s' {1..64})"
cluster=0a000000-0000-4000-8000-000000000001
binding="gpu-claim-write-protection Deny "
export E2E_OC="$dir/oc" E2E_RESULT_FILE="$dir/result.json"
# record <what> <exit code wanted> <is go test started: yes|no> [VAR=value]...
# runs a whole pass with one answer changed; a file may be there only at exit code 0.
record() {
  mine || return 0
  local v what="$1" want="$2" starts="$3" image="quay.io/example/app@$digest" got=no
  shift 3
  rm -rf "$STUB_ARGS" "$STUB_SLEPT" "$E2E_RESULT_FILE"
  export STUB_ROLLOUT=0 STUB_NAMESPACE=opengpuaas STUB_CLUSTER=$cluster STUB_OPERATOR="$image" STUB_CONTROLLER="$image" STUB_PORTAL="$image" STUB_LATER="" STUB_LOG_LOST="" \
    STUB_ASKED=1s STUB_MINIMUM=1s STUB_BINDING="$binding" STUB_NAMESPACES="default kube-system managed-by-hand end" STUB_POOLS=" end" STUB_CLASSES="sim-a end" \
    STUB_AFTER="" STUB_BACK="" STUB_FAILS="" STUB_FAILS_LATER="" STUB_APPEARS="" STUB_SIGNAL="" STUB_BROKEN="" STUB_BROKEN_FIRST="" E2E_RECOVERY_WAIT=0 \
    STUB_CHANGED="" STUB_HIDDEN="" STUB_TREE=$tree STUB_IMAGE_TREE=$tree STUB_TWO="$two" \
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
export STUB_OTHER_TREE=9990000000000000000000000000000000000000
record "another checkout is named by GIT_DIR" 0 yes GIT_DIR="$dir/other/.git" GIT_WORK_TREE="$dir/other"
[ "$ran" = no ] || grep -qE "$want" "$E2E_RESULT_FILE" || { echo "FAIL: the result file with GIT_DIR: $(cat "$E2E_RESULT_FILE" 2>&1)"; failures=$((failures + 1)); }
unset GIT_DIR GIT_WORK_TREE
record "a skipped test is not recorded" 1 yes STUB_TWO="${two/PASS/SKIP}"
record "a start line that is gone after the test" 0 yes STUB_LOG_LOST=yes
record "a changed worktree" 1 no STUB_CHANGED=" M go.mod"
record "a new file that a git setting hides" 1 no STUB_HIDDEN="?? test/e2e/new_test.go"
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
record "an application in another namespace, with a second ConfigMap" 1 no STUB_NAMESPACE=elsewhere
record "another namespace after the test" 1 yes STUB_AFTER=STUB_NAMESPACE=elsewhere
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
stays "a folder that appears" [ -d "$E2E_RESULT_FILE" ]
stays "what is in that folder" [ -z "$(ls -A "$E2E_RESULT_FILE")" ]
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
record "stopped while it tries a hard link" 143 no STUB_BROKEN_FIRST="ln stopped"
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

echo "copy $shard: answered by its stand-ins: go $(grep -c '^go ' "$STUB_CALLS"), oc $(grep -c '^oc ' "$STUB_CALLS"), git $(grep -c '^git ' "$STUB_CALLS"), sleep $(grep -c '^sleep ' "$STUB_CALLS")"
[ "$failures" -eq 0 ]
