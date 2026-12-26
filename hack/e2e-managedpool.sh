#!/usr/bin/env bash
# Runs the end-to-end test of the managed pools on the cluster in KUBECONFIG and
# fails unless exactly the tests listed here ran and passed: none fewer (go test
# is green when nothing ran, and when a test was skipped), none that is not
# listed. A test that is added, renamed or taken away changes this list. What
# the cluster needs is said in test/e2e/managedpool_test.go. Run by make
# e2e-managedpool; its own test is hack/e2e-managedpool-test.sh.
set -u
expected="TestManagedPool
TestManagedPool/a_binding_that_is_taken_away_comes_back
TestManagedPool/a_second_pool_closes_nothing
TestManagedPool/its_DeviceClass_is_nobody_else's"

cd "$(dirname "$0")/.." || exit 1
out="$(mktemp)" || exit 1
trap 'rm -f "$out"' EXIT
go test -tags e2e,managedpool -count=1 -v -run '^TestManagedPool' -timeout "${E2E_TIMEOUT:-90m}" ./test/e2e/ 2>&1 | tee "$out"
rc=${PIPESTATUS[0]}
# results <PASS|FAIL|SKIP>: the tests that ended so, one per line.
results() { tr -d '\r' < "$out" | sed -n "s/^ *--- $1: \\(.*\\) ([0-9.]*s)\$/\\1/p" | LC_ALL=C sort; }
passed="$(results PASS)"
count() { grep -c . <<< "$1"; }
echo "managed pools: $(count "$passed") of $(count "$expected") expected tests passed, $(count "$(results FAIL)") failed, $(count "$(results SKIP)") skipped"
[ "$rc" -eq 0 ] || exit 1
if [ "$passed" != "$(LC_ALL=C sort <<< "$expected")" ]; then
  echo "FAIL: not the expected tests:"
  diff <(LC_ALL=C sort <<< "$expected") <(echo "$passed")
  exit 1
fi
[ -z "$(results SKIP)" ] || exit 1
