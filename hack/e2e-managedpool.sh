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
# without changes, and an image that was built from the same tree.
set -u
expected="TestManagedPool
TestManagedPool/a_binding_that_is_taken_away_comes_back
TestManagedPool/a_second_pool_closes_nothing
TestManagedPool/its_DeviceClass_is_nobody_else's"

cd "$(dirname "$0")/.." || exit 1
record="${E2E_RESULT_FILE:-}"
oc="${E2E_OC:-oc}"
no_record() { echo "FAIL: no result for the release check: $1" >&2; exit 1; }

# installed prints the one image digest that the operator, the controller and
# the portal run, once they are rolled out. The pods do not count: each managed
# pool that comes or goes replaces them.
installed() {
  local operator=opengpuaas-operator ns d image digest=""
  ns="$("$oc" get opengpuaas cluster -o 'jsonpath={.spec.namespace}')"
  [ -n "$ns" ] || no_record "no application that the operator installed (OpenGPUaaS cluster)"
  for d in "$operator $operator" "$ns opengpuaas-controller" "$ns opengpuaas-portal"; do
    "$oc" -n "${d% *}" rollout status "deployment/${d#* }" --timeout=180s > /dev/null || no_record "${d#* } is not rolled out"
    image="$("$oc" -n "${d% *}" get deployment "${d#* }" -o 'jsonpath={.spec.template.spec.containers[*].image}')"
    [[ $image =~ ^[^\ ]+@(sha256:[0-9a-f]{64})$ ]] || no_record "${d#* } does not run one image by its digest: $image"
    [ "${digest:=${BASH_REMATCH[1]}}" = "${BASH_REMATCH[1]}" ] || no_record "${d#* } runs another image than the operator: $image"
  done
  echo "$digest"
}

# candidate prints what the result is about: "tree":..,"image":..,"cluster":..
candidate() {
  local changed tree image cluster
  changed="$(git status --porcelain)" || no_record "git status failed"
  [ -z "$changed" ] || no_record "the worktree has changes"
  tree="$(git rev-parse --verify 'HEAD^{tree}')" || no_record "the tree of HEAD is not known"
  image="$(installed)" || exit 1
  cluster="$("$oc" get namespace kube-system -o 'jsonpath={.metadata.uid}')"
  [[ $cluster =~ ^[0-9a-f-]{36}$ ]] || no_record "the cluster does not say which one it is"
  printf '"tree":"%s","image":"%s","cluster":"%s"' "$tree" "$image" "$cluster"
}

# built_here refuses an image that was not built from this tree. The operator says
# at its start from which commit it was. Asked once: the digest is compared later.
built_here() {
  local version built
  version="$("$oc" -n opengpuaas-operator logs deployment/opengpuaas-operator | sed -n 's/.*"msg":"starting operator","version":"\([^"]*\)".*/\1/p' | head -n 1)"
  [[ $version =~ ^[^\ ]+\ \(commit\ ([0-9a-f]{7,64})\)$ && $version != *-dirty* ]] ||
    no_record "the operator's log does not say from which commit its image was built: ${version:-no start line, restart the operator}"
  built="$(git rev-parse --verify "${BASH_REMATCH[1]}^{tree}")"
  [ -n "$built" ] && [[ $before == "\"tree\":\"$built\","* ]] ||
    no_record "the image was not built from this tree, or its commit is not in this clone: $version"
}

if [ -n "$record" ]; then
  [ ! -e "$record" ] || no_record "$record is there already, give each run a new file"
  [ -d "$(dirname "$record")" ] || no_record "the folder of $record is not there"
  before="$(candidate)" || exit 1
  built_here
fi
out="$(mktemp)" || exit 1
trap 'rm -f "$out"' EXIT
go test -tags e2e,managedpool -count=1 -v -run '^TestManagedPool' -timeout "${E2E_TIMEOUT:-90m}" ./test/e2e/ 2>&1 | tee "$out"
rc=${PIPESTATUS[0]}
# results <PASS|FAIL|SKIP>: the tests that ended so, one per line.
results() { tr -d '\r' < "$out" | sed -n "s/^ *--- $1: \\(.*\\) ([0-9.]*s)\$/\\1/p" | LC_ALL=C sort; }
passed="$(results PASS)"
count() { grep -c . <<< "$1"; }
summary="managed pools: $(count "$passed") of $(count "$expected") expected tests passed, $(count "$(results FAIL)") failed, $(count "$(results SKIP)") skipped"
echo "$summary"
[ "$rc" -eq 0 ] || exit 1
if [ "$passed" != "$(LC_ALL=C sort <<< "$expected")" ]; then
  echo "FAIL: not the expected tests:"
  diff <(LC_ALL=C sort <<< "$expected") <(echo "$passed")
  exit 1
fi
[ -z "$(results SKIP)" ] || exit 1
[ -n "$record" ] || exit 0

after="$(candidate)" || exit 1
[ "$before" = "$after" ] || no_record "the tree, the image or the cluster changed during the test: $before, then $after"
printf '{%s,"finished":"%s","result":"%s"}\n' "$after" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$summary" > "$record" || no_record "cannot write $record"
echo "the result for the release check: $record"
