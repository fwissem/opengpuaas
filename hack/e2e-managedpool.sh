#!/usr/bin/env bash
# Runs the end-to-end test of the managed pools on the cluster in KUBECONFIG and
# fails unless exactly the tests listed here ran and passed: none fewer (go test
# is green when nothing ran, and when a test was skipped), none that is not
# listed. A test that is added, renamed or taken away changes this list. What
# the cluster needs is said in test/e2e/managedpool_test.go. Run by make
# e2e-managedpool; its own test is hack/e2e-managedpool-test.sh.
# With E2E_RESULT_FILE=<new file, outside the repository> a whole pass is written
# there for make release-check: the tree of this worktree, the image the
# application runs, and the cluster. It needs git and oc (E2E_OC), a worktree
# without changes, and an image that was built from the same tree. It is written
# only once the cluster was seen as the test must leave it, for which it waits up
# to E2E_RECOVERY_WAIT seconds; it only looks, and never replaces a file.
set -uo pipefail
expected="TestManagedPool
TestManagedPool/a_binding_that_is_taken_away_comes_back
TestManagedPool/a_second_pool_closes_nothing
TestManagedPool/its_DeviceClass_is_nobody_else's"
# The one namespace the suite changes the policy parameters in (policyNamespace in
# test/e2e/policies_test.go; a test in hack/release-check holds the two together).
namespace=opengpuaas

# The checkout is the one this script is in, whatever these name: with GIT_DIR the
# record would have the tree of another one.
unset CDPATH GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE
cd "$(dirname "$0")/.." || exit 1
record="${E2E_RESULT_FILE:-}"
oc="${E2E_OC:-oc}"
fail() { echo "FAIL: $1" >&2; exit 1; }
no_record() { fail "no result for the release check: $1"; }

# installed prints the one image digest that the operator, the controller and
# the portal run, once they are rolled out. The pods do not count: each managed
# pool that comes or goes replaces them.
installed() {
  local operator=opengpuaas-operator ns d image digest=""
  ns="$("$oc" get opengpuaas cluster -o 'jsonpath={.spec.namespace}')" || no_record "cannot read the OpenGPUaaS cluster"
  [ -n "$ns" ] || no_record "no application that the operator installed (OpenGPUaaS cluster)"
  [ "$ns" = "$namespace" ] || no_record "the application is in the namespace $ns, and the suite uses $namespace"
  for d in "$operator $operator" "$ns opengpuaas-controller" "$ns opengpuaas-portal"; do
    "$oc" -n "${d% *}" rollout status "deployment/${d#* }" --timeout=180s > /dev/null || no_record "${d#* } is not rolled out"
    image="$("$oc" -n "${d% *}" get deployment "${d#* }" -o 'jsonpath={.spec.template.spec.containers[*].image}')" || no_record "cannot read the image of ${d#* }"
    [[ $image =~ ^[^\ ]+@(sha256:[0-9a-f]{64})$ ]] || no_record "${d#* } does not run one image by its digest: $image"
    [ "${digest:=${BASH_REMATCH[1]}}" = "${BASH_REMATCH[1]}" ] || no_record "${d#* } runs another image than the operator: $image"
  done
  echo "$digest"
}

# candidate prints what the result is about: "tree":..,"image":..,"cluster":..
candidate() {
  local changed tree image cluster
  changed="$(git status --porcelain --untracked-files=all)" || no_record "git status failed"
  [ -z "$changed" ] || no_record "the worktree has changes"
  tree="$(git rev-parse --verify 'HEAD^{tree}')" || no_record "the tree of HEAD is not known"
  image="$(installed)" || exit 1
  cluster="$("$oc" get namespace kube-system -o 'jsonpath={.metadata.uid}')" || no_record "cannot read which cluster it is"
  [[ $cluster =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ ]] || no_record "the cluster does not say which one it is"
  printf '"tree":"%s","image":"%s","cluster":"%s"' "$tree" "$image" "$cluster"
}

# built_here refuses an image that was not built from this tree. The operator says
# at its start from which commit it was. Asked once: the digest is compared later.
built_here() {
  local log version built
  log="$("$oc" -n opengpuaas-operator logs deployment/opengpuaas-operator)" || no_record "cannot read the operator's log"
  version="$(sed -n '/.*"msg":"starting operator","version":"\([^"]*\)".*/{s//\1/p;q;}' <<< "$log")" || no_record "cannot search the operator's log"
  [[ $version =~ ^[^\ ]+\ \(commit\ ([0-9a-f]{7,64})\)$ && $version != *-dirty* ]] ||
    no_record "the operator's log does not say from which commit its image was built: ${version:-no start line, restart the operator}"
  built="$(git rev-parse --verify "${BASH_REMATCH[1]}^{tree}")" || built=""
  [ -n "$built" ] && [[ $before == "\"tree\":\"$built\","* ]] ||
    no_record "the image was not built from this tree, or its commit is not in this clone: $version"
}

# not_as_left prints what is not as the test must leave the cluster; nothing: all
# of it was read, and is. The setting is the one the test needs (1s): the suite
# takes it away at its end, and the operator puts it back at its next look. The
# binding is the one the test deletes. The names are those that the test gives
# (test/e2e/managedpool_test.go, main_test.go). The settings of a pool (GPUPool)
# are not looked at: the product keeps them when the pool goes.
not_as_left() {
  local spec ns seen kind names name binding=gpu-claim-write-protection
  spec="$("$oc" get opengpuaas cluster -o 'jsonpath={.spec.namespace} {.spec.reservations.minimumDuration}')" || no_record "cannot read the OpenGPUaaS cluster"
  ns="${spec%% *}"
  [ "$ns" = "$namespace" ] || no_record "the application is in the namespace $ns, and the suite uses $namespace"
  [ "${spec#* }" = 1s ] || echo "the minimumDuration of the OpenGPUaaS is '${spec#* }', not 1s"
  seen="$("$oc" -n "$ns" get configmap opengpuaas-policy-params -o 'jsonpath={.data.minimumDuration}')" || no_record "cannot read the policy parameters"
  [ "$seen" = 1s ] || echo "the minimumDuration in force is '$seen', not 1s"
  seen="$("$oc" get validatingadmissionpolicybindings --field-selector "metadata.name=$binding" -o 'jsonpath={range .items[*]}{.spec.policyName} {.spec.validationActions[*]} {.spec.matchResources}{.spec.paramRef}{.metadata.deletionTimestamp}{end}')" || no_record "cannot read the binding $binding"
  [ "$seen" = "$binding Deny " ] || echo "the binding $binding is not there, whole: '$seen'"
  for kind in namespaces gpupoolclasses.opengpuaas.io deviceclasses.resource.k8s.io; do
    names="$("$oc" get "$kind" -o 'jsonpath={.items[*].metadata.name} end')" || no_record "cannot list the $kind"
    [[ $names == *" end" && ( $kind != namespaces || " $names" == *" kube-system "* ) ]] || no_record "the list of the $kind is not whole: $names"
    for name in ${names% end}; do
      [[ ! $name =~ ^(managed-[0-9a-f]{8}|min-probe-) ]] || echo "$kind: $name is still there"
    done
  done
}

# Its own files, which clean takes away whatever ends the script. The trial folder
# is named before it is made, and the names in it are fixed, so nothing else goes.
# mktemp names the other two: a stop at that very moment leaves an empty file,
# never at the place of the result.
out="" # what the test says
own="" # the result while it is being written
trial="" # a folder to try a hard link in
clean() {
  [ -z "$out$own" ] || rm -f -- ${out:+"$out"} ${own:+"$own"}
  [ -z "$trial" ] || [ ! -d "$trial" ] || { rm -f -- "$trial/file" "$trial/link" && rmdir -- "$trial"; }
}
trap clean EXIT
trap 'exit 130' INT

if [ -n "$record" ]; then
  wait="${E2E_RECOVERY_WAIT:-900}"
  [[ $wait =~ ^(0|[1-9][0-9]{0,3})$ ]] || no_record "E2E_RECOVERY_WAIT is not a number of seconds: $wait"
  [ ! -e "$record" ] && [ ! -L "$record" ] || no_record "$record is there already, give each run a new file"
  folder="$(cd "$(dirname "$record")" 2> /dev/null && pwd -P)" || no_record "the folder of $record is not there"
  # Each folder above it is compared as a folder: Windows spells one in many ways.
  while [ ! "$folder" -ef . ] && [ "$folder" != / ]; do folder="${folder%/*}" folder="${folder:-/}"; done
  [ ! "$folder" -ef . ] || no_record "$record is inside the repository, which is public"
  # The end needs a hard link: a file system without them is found now, not after the test.
  trial="$record.trial.$$.$RANDOM$RANDOM"
  mkdir -- "$trial" || { trial=""; no_record "cannot write beside $record"; }
  : > "$trial/file" || no_record "cannot write beside $record"
  ln -T -- "$trial/file" "$trial/link" || no_record "cannot make a hard link in the folder of $record"
  clean || no_record "cannot remove $trial again"
  trial=""
  before="$(candidate)" || exit 1
  built_here
  left="$(not_as_left)" || exit 1
  [ -z "$left" ] || no_record "the cluster is not ready for the test: $left"
fi
out="$(mktemp)" || exit 1
go test -tags e2e,managedpool -count=1 -v -run '^TestManagedPool' -timeout "${E2E_TIMEOUT:-90m}" ./test/e2e/ 2>&1 | tee "$out"
rc=("${PIPESTATUS[@]}")
# results <PASS|FAIL|SKIP>: the tests that ended so, one per line.
results() { tr -d '\r' < "$out" | sed -n "s/^ *--- $1: \\(.*\\) ([0-9.]*s)\$/\\1/p" | LC_ALL=C sort; }
count() { local -a l=(); [ -z "$1" ] || mapfile -t l <<< "$1"; echo "${#l[@]}"; }
unread="cannot read the results of the test"
passed="$(results PASS)" || fail "$unread"
failed="$(results FAIL)" || fail "$unread"
skipped="$(results SKIP)" || fail "$unread"
wanted="$(LC_ALL=C sort <<< "$expected")" || fail "$unread"
summary="managed pools: $(count "$passed") of $(count "$expected") expected tests passed, $(count "$failed") failed, $(count "$skipped") skipped"
echo "$summary"
[ "${rc[0]}" -eq 0 ] || exit 1
[ "${rc[1]}" -eq 0 ] || fail "the output of the test was not kept whole"
if [ "$passed" != "$wanted" ]; then
  echo "FAIL: not the expected tests:"
  diff <(echo "$wanted") <(echo "$passed")
  exit 1
fi
[ -z "$failed$skipped" ] || fail "a test failed or was skipped: $failed $skipped"
[ -n "$record" ] || exit 0

until="$((SECONDS + wait))"
while left="$(not_as_left)" || exit 1; [ -n "$left" ]; do
  [ "$SECONDS" -lt "$until" ] || no_record "the cluster is not as the test must leave it, $wait seconds after it: $left"
  sleep 10 || no_record "stopped while it waited for: $left"
done
after="$(candidate)" || exit 1
[ "$before" = "$after" ] || no_record "the tree, the image or the cluster changed during the test: $before, then $after"
finished="$(date -u +%Y-%m-%dT%H:%M:%SZ)" || no_record "cannot read the time"
result="{$after,\"finished\":\"$finished\",\"result\":\"$summary\"}"
# Written whole beside its place, then put there by a link, which never replaces
# anything: no file that came during the test, and no link.
own="$(mktemp -- "$record.XXXXXXXX")" || no_record "cannot write beside $record"
echo "$result" > "$own" || no_record "cannot write $own"
written="$(cat -- "$own")" || no_record "cannot read $own again"
[ "$written" = "$result" ] || no_record "$own is not what was written"
ln -T -- "$own" "$record" || no_record "cannot put the result at $record; what is there was left alone"
echo "the result for the release check: $record. It counts only once the lab is recovered, stopped and released: this script does not see that"
