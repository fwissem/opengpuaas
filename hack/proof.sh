#!/usr/bin/env bash
# Proof branch only. want <green|red> <name> <command...>: one line per proof; the exit status is the number of surprises.
set -uo pipefail
bad=0
want() {
  local w=$1 n=$2 got=green s=$SECONDS; shift 2
  "$@" > /tmp/proof.log 2>&1 || got=red
  echo "PROOF $n: $got (want $w) in $((SECONDS - s))s; pass $(grep -c '^ *--- PASS' /tmp/proof.log) fail $(grep -c '^ *--- FAIL' /tmp/proof.log)"
  grep -E '_test\.go:[0-9]+: |build failed|DATA RACE|panic:' /tmp/proof.log | cut -c1-200 | sort | uniq -c | head -n 4
  [ "$got" = "$w" ] || bad=$((bad + 1))
  # A red without a failed test, or a green without a passed one, proves nothing.
  if [ "$got" = red ]; then grep -q "^ *--- FAIL" /tmp/proof.log; else grep -q "^ *--- PASS" /tmp/proof.log; fi || { echo "  VOID: no test ran"; tail -n 5 /tmp/proof.log | cut -c1-200; bad=$((bad + 1)); }
}
dev=$(git merge-base HEAD origin/dev)
T=internal/controller/billing_test.go
export KUBEBUILDER_ASSETS; KUBEBUILDER_ASSETS=$(bin/setup-envtest use 1.36.2 --bin-dir "$PWD/bin/k8s" -p path)
bill() { go test -race -v -count="$1" -timeout 20m -run '^TestBillingKeysUnknownAtRelease$' ./internal/controller/; }
# The store answers 100 ms late: the race of the old test, every time.
slow() { perl -0pi -e 's/(Put\(ctx context\.Context, r billing\.Record\) \(billing\.Record, error\) \{\n)/$1\ttime.Sleep(100 * time.Millisecond)\n/' $T; git diff --stat -- $T | tail -n 1; }

want green "billing test, 20 runs with -race" bill 20
slow
want green "billing test, slow store, 5 runs" bill 5
git show "$dev:$T" > $T; slow
want red "OLD billing test, slow store, 3 runs" bill 3
git checkout -q HEAD -- $T
perl -pi -e 's/nsErr != nil \|\| !keysKnown \|\|/nsErr != nil || (false && !keysKnown) ||/' internal/controller/billing.go
git diff --stat | tail -n 1
want red "billing test, product no longer waits for the keys" bill 1
git checkout -q HEAD -- internal/controller

echo "surprises: $bad"
exit "$bad"
