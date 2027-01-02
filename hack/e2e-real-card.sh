#!/usr/bin/env bash
# Runs one group of the scenarios for one real card, and is green only when each of
# them ran and passed: go test alone is green when one was skipped or none was
# found. Run by make e2e-real-card, which has the lists; its own test is
# TestRealCardScript in test/e2e/realcard_list_test.go.
#
#   e2e-real-card.sh <go> <group> <number> <names> <number> <left out> <number> <parts>
#
# Names are separated by spaces. A/B is part B of the test A, as one browser
# journey. left out: parts that are not started. parts: parts that must each be
# seen to pass beside their test, as a part that is gone says nothing.
# Every list is checked against its number, and both patterns are built, before go
# is started: go test with an empty -run would run the whole suite.
set -uo pipefail
fail() { echo "FAIL: $1"; exit 1; }
[ $# -eq 8 ] || fail "want 8 arguments, got $#: run make e2e-real-card GROUP=..."
go="$1" group="$2" want="$3" timeout="${E2E_TIMEOUT:-}" parallel="${E2E_PARALLEL:-}"
[ -n "$go" ] || fail "no go command"
# The right to change the cluster's settings (outage: to stop its exporter and its
# controller): these groups need it, each its own, and no other group runs with it.
right=""
case "$group" in settings | idle | outage) right="$group" ;; esac
[ "${E2E_CHANGE_SETTINGS:-}" = "$right" ] || fail "E2E_CHANGE_SETTINGS is '${E2E_CHANGE_SETTINGS:-}', want '$right' for the group $group"
[[ $timeout =~ ^[1-9][0-9]*[hms]([0-9]+[ms])*$ ]] || fail "E2E_TIMEOUT is '$timeout', want a time as 120m"
[[ $parallel =~ ^[1-9][0-9]*$ ]] || fail "E2E_PARALLEL is '$parallel', want a number"

# check <what> <number> <name>...: the names are names, each once, and so many.
check() {
  local what="$1" number="$2" name seen=" "
  shift 2
  [[ $number =~ ^(0|[1-9][0-9]*)$ ]] || fail "the number of $what is '$number'"
  [ $# -eq "$number" ] || fail "$what: $# names, and the number says $number"
  for name in "$@"; do
    [[ $name =~ ^Test[A-Za-z0-9_]+(/[A-Za-z0-9_-]+)*$ ]] || fail "$what: '$name' is no name of a test"
    [[ $seen != *" $name "* ]] || fail "$what: $name is there twice"
    seen+="$name "
  done
}
# The lists are checked word by word; a * in one must not become the files here.
set -f
# shellcheck disable=SC2206
names=($4) left=($6) parts=($8)
set +f
check "the list of $group" "$want" ${names[@]+"${names[@]}"}
check "what $group leaves out" "$5" ${left[@]+"${left[@]}"}
check "the parts of $group" "$7" ${parts[@]+"${parts[@]}"}
[ "$want" -gt 0 ] || fail "the list of $group is empty: nothing would be shown"
# has <name> <name>...: whether the first is one of the others.
has() { local n="$1" m; shift; for m in "$@"; do [ "$n" != "$m" ] || return 0; done; return 1; }
for n in ${left[@]+"${left[@]}"}; do
  ! has "$n" "${names[@]}" ${parts[@]+"${parts[@]}"} || fail "$n is asked for and left out"
done
for n in ${parts[@]+"${parts[@]}"}; do
  has "${n%%/*}" "${names[@]}" || fail "$n is a part of a test that $group does not run"
done

# pattern <name>...: go test matches -run and -skip level by level, so the name
# A/B is the pattern ^A$/^B$.
pattern() {
  local n all=""
  for n in "$@"; do all+="|^${n//\//$'$/^'}$"; done
  echo "${all#|}"
}
args=(-run "$(pattern "${names[@]}")") || fail "the pattern of the names could not be built"
[ "${#left[@]}" -eq 0 ] || args+=(-skip "$(pattern "${left[@]}")") || fail "the pattern of what is left out could not be built"
for ((i = 1; i < ${#args[@]}; i += 2)); do
  [[ ${args[i]} =~ ^\^Test[^|]*\$(\|\^Test[^|]*\$)*$ ]] || fail "the pattern after ${args[i - 1]} is '${args[i]}'"
done

[ "${#left[@]}" -eq 0 ] || echo "e2e-real-card $group: left out by name: ${left[*]}"
out="$(mktemp)" || fail "no temporary file"
trap 'rm -f -- "$out"' EXIT
E2E_REAL_CARD=1 "$go" test -tags e2e,realcard -count=1 -v ./test/e2e/ -timeout "$timeout" -parallel "$parallel" "${args[@]}" 2>&1 | tee -- "$out"
rc=("${PIPESTATUS[@]}")
echo "e2e-real-card: go test ended with ${rc[0]}"

# results <PASS|FAIL|SKIP>: the tests that ended so, one per line.
results() { tr -d '\r' < "$out" | sed -n "s/^ *--- $1: \\(.*\\) ([0-9.]*s)\$/\\1/p"; }
unread="the results of the test cannot be read"
passed="$(results PASS)" || fail "$unread"
failed="$(results FAIL)" || fail "$unread"
skipped="$(results SKIP)" || fail "$unread"
# asked <test>: whether it is a test of the list, a part of one, or a journey of it
# (or the test that holds its journeys).
asked() {
  local top="${1%%/*}" rest
  ! has "$top" "${names[@]}" || return 0
  [ "$top" != "$1" ] || { [[ " ${names[*]}" == *" $top/"* ]]; return; }
  rest="${1#*/}"
  has "$top/${rest%%/*}" "${names[@]}"
}
declare -A ok=()
extra=""
while IFS= read -r n; do
  [ -n "$n" ] || continue
  ok[$n]=1
  asked "$n" && ! has "$n" ${left[@]+"${left[@]}"} || extra+=" $n"
done <<< "$passed"
count=0 bad=""
for n in "${names[@]}"; do
  if [ -n "${ok[$n]:-}" ]; then count=$((count + 1)); else bad+=" $n"; fi
done
for n in ${parts[@]+"${parts[@]}"}; do [ -n "${ok[$n]:-}" ] || bad+=" $n"; done
echo "e2e-real-card $group: $count of $want scenarios passed"
[ -z "$bad" ] || fail "did not pass, was skipped or did not run:$bad"
[ -z "$extra" ] || fail "ran without being asked for:$extra"
[ -z "$failed$skipped" ] || fail "a part failed or was skipped: $failed $skipped"
[ "${rc[0]}" -eq 0 ] || fail "go test was not green"
[ "${rc[1]}" -eq 0 ] || fail "the output of the test was not kept whole"
