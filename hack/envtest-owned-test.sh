#!/usr/bin/env bash
# Tests of hack/envtest-owned.sh with disposable fake servers (copies of sleep named
# kube-apiserver and job.test): no envtest, no cluster. Run by make scripts-check.
# Every process is followed by its operating-system id and start time (a record
# "id start", as the tool's owner records), and the test's own cleanup stops only
# the processes whose id still has that start time.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
tool="$here/envtest-owned.sh"
# shellcheck source=hack/envtest-owned.sh
. "$tool"

work=$(mktemp -d)
export TOOL="$tool" ENVTEST_RUN_ROOT="$work/root" ENVTEST_LOCK_POLL_SECONDS=1 EXE=""
is_windows && EXE=.exe
export FAKE="$work/fake/kube-apiserver$EXE"
mkdir -p "$work/fake" "$ENVTEST_RUN_ROOT"
# A copy of sleep keeps its own name only on Windows (Git's sleep.exe): a multi-call coreutils on Linux
# picks its tool by name and a renamed copy exits at once. On Linux the fake is a script, whose process
# name is its file name; it waits in 1 s steps so nothing outlives it by more than a second.
if is_windows; then
	cp "$(command -v sleep)" "$FAKE"
else
	# shellcheck disable=SC2016 # the script text, expanded when the fake runs
	printf '#!/bin/sh\nend=$(($(date +%%s) + $1))\nwhile [ "$(date +%%s)" -lt "$end" ]; do sleep 1; done\n' > "$FAKE"
	chmod +x "$FAKE"
fi
# the fake envtest job: a server inside its run folder (as envtest's etcd and API server), then by mode;
# OUT.own gets the server's record, OUT.foreign the record of a same-name server outside the folder
job="$work/job.sh"
cat > "$job" <<'EOF'
#!/usr/bin/env bash
. "$TOOL" # os_pid, start_of
rec() { # as the test's record(): the start time asked up to 3 times
	local w s i; w=$(os_pid "$1")
	for i in 1 2 3; do s=$(start_of "$w"); [ -n "$s" ] && break; sleep 1; done
	echo "$w ${s:-?}"
}
cp "$FAKE" "$TMPDIR/kube-apiserver$EXE"; "$TMPDIR/kube-apiserver$EXE" 600 >/dev/null 2>&1 &
p=$!; sleep 1; rec $p > "$OUT.own"
case $1 in
foreign) "$FAKE" 600 >/dev/null 2>&1 & f=$!; sleep 1; rec $f > "$OUT.foreign"; echo "$TMPDIR $GOTMPDIR" > "$OUT.env"; exit 3 ;;
check) sleep 3; kill -0 $p ;;
# a test binary that hangs (go test leaves one when it is killed)
hang) cp "$FAKE" "$TMPDIR/job.test$EXE"; echo $$ > "$OUT.job"; exec "$TMPDIR/job.test$EXE" 600 ;;
esac
EOF
fails=0

check() { # check <name> <command...>
	local name=$1; shift
	if "$@"; then echo "ok   $name"; else echo "FAIL $name"; fails=$((fails + 1)); fi
}
# A process is its record, not its id: Windows gives a freed id to a new process within seconds when
# others start many (a build beside the test), and the id alone then names that process (18 Dec:
# "stopped job: its server stopped" failed in make verify).
# record <os pid>: "id start", the start read while the process runs ("?" when it cannot be read)
record() {
	local s i
	for i in 1 2 3; do s=$(start_of "$1"); [ -n "$s" ] && break; sleep 1; done
	echo "$1 ${s:-?}"
}
# state <record>: live, dead (proven: no process has the id, or another process has it) or unknown. An
# unknown answer (the query raced a process ending, or PowerShell failed) is asked again, never taken
# for dead.
state() {
	local s i
	[[ ${1#* } =~ ^[0-9]+$ ]] || { echo unknown; return; }
	for i in 1 2 3; do
		s=$(proc_state "${1% *}")
		case $s in
		"live ${1#* }") echo live; return ;;
		live* | gone) echo dead; return ;;
		esac
		[ "$i" = 3 ] || sleep 1
	done
	echo unknown
}
alive() { [ "$(state "$1")" = live ]; }
dead() { [ "$(state "$1")" = dead ]; }
empty() { [ -z "$(ls -A "$1")" ]; }
waitfile() { for _ in $(seq 30); do [ -s "$1" ] && return; sleep 1; done; }
# track <os pid>: prints its record and keeps it for the cleanup (a file: callers run in subshells)
track() { record "$1" | tee -a "$work/tracked"; }
# start <dir>: a fake server whose executable lies in dir (its command line names dir); prints its record
start() {
	mkdir -p "$1"; cp "$FAKE" "$1/kube-apiserver$EXE"
	"$1/kube-apiserver$EXE" 600 >/dev/null 2>&1 &
	sleep 1; track "$(os_pid $!)"
}
# helper: a live unrelated process; prints its record
helper() { sleep 600 >/dev/null 2>&1 & sleep 1; track "$(os_pid $!)"; }
kill_os() { # kill_os <record or os pid>
	if is_windows; then taskkill //F //PID "${1%% *}" >/dev/null 2>&1; else kill -9 "${1%% *}" 2>/dev/null; fi
}
finish() {
	local r
	cat "$work"/*.own "$work"/*.foreign "$work/tracked" 2>/dev/null | while read -r r; do
		# only a record with a start time, and only while that process still has it
		[[ ${r#* } =~ ^[0-9]+$ ]] && [ "$(start_of "${r% *}")" = "${r#* }" ] && kill_os "$r"
	done
	rm -rf "$work"
}
trap finish EXIT

# 0. the checks follow the record: an id another process has now is the old process stopped, and an
#    answer that cannot be read is neither stopped nor running
(
	proc_state() { echo "live 2"; }
	dead "7 1" && ! alive "7 1"
); rc=$?
check "a reused id: the recorded process counts as stopped" [ "$rc" = 0 ]
(
	proc_state() { echo unknown; }
	! dead "7 1" && ! alive "7 1" && ! dead "7 ?"
); rc=$?
check "an unreadable process state: neither stopped nor running" [ "$rc" = 0 ]

# 1. a run stops the servers it started, removes its folder and keeps the command's exit code;
#    a server of the same name that it did not start stays (old errors E61, E62)
out=$(OUT="$work/1" "$tool" bash "$job" foreign 2>&1)
rc=$?
check "exit code of the command kept (3)" [ "$rc" = 3 ]
check "own server stopped" dead "$(cat "$work/1.own")"
check "same-name server outside the run untouched" alive "$(cat "$work/1.foreign")"
check "own folder removed, lock released" empty "$ENVTEST_RUN_ROOT"
read -r run_tmp run_gotmp < "$work/1.env"
check "go builds the test binary in the run folder (GOTMPDIR)" grep -qF "$(basename "$run_tmp")" <<<"$run_gotmp"
[ "$rc" = 3 ] || printf '     | %s\n' "$out"

# 2. another job's live run is never touched; a stopped job's run is cleaned
live=$(helper)
mkdir -p "$ENVTEST_RUN_ROOT/run.live"; echo "$live" > "$ENVTEST_RUN_ROOT/run.live/owner"
live_srv=$(start "$ENVTEST_RUN_ROOT/run.live")
gone=$(helper); kill_os "$gone"
mkdir -p "$ENVTEST_RUN_ROOT/run.gone"; echo "$gone" > "$ENVTEST_RUN_ROOT/run.gone/owner"
gone_srv=$(start "$ENVTEST_RUN_ROOT/run.gone")
# 3. a reused process id: the record names a live process, but with another start time
reused=$(helper)
mkdir -p "$ENVTEST_RUN_ROOT/run.reused"; echo "${reused% *} 12345" > "$ENVTEST_RUN_ROOT/run.reused/owner"
reused_srv=$(start "$ENVTEST_RUN_ROOT/run.reused")
# 4. a malformed owner record: nothing stopped, the folder reported
mkdir -p "$ENVTEST_RUN_ROOT/run.bad"; echo "not a record" > "$ENVTEST_RUN_ROOT/run.bad/owner"
bad_srv=$(start "$ENVTEST_RUN_ROOT/run.bad")
touch -d '-10 minutes' "$ENVTEST_RUN_ROOT/run.bad"
out=$("$tool" true 2>&1); rc=$?
check "run passes" [ "$rc" = 0 ]
check "live run of another job: server alive" alive "$live_srv"
check "live run of another job: folder kept" [ -d "$ENVTEST_RUN_ROOT/run.live" ]
check "stopped job: its server stopped" dead "$gone_srv"
check "stopped job: its folder removed" [ ! -e "$ENVTEST_RUN_ROOT/run.gone" ]
check "reused id: the stale run's server stopped" dead "$reused_srv"
check "reused id: the live process with that id untouched" alive "$reused"
check "malformed record: server alive" alive "$bad_srv"
check "malformed record: folder kept" [ -d "$ENVTEST_RUN_ROOT/run.bad" ]
check "malformed record: reported" grep -q "run.bad" <<<"$out"
kill_os "$live_srv"; kill_os "$bad_srv"; sleep 1; rm -rf "$ENVTEST_RUN_ROOT"/run.*

# 5. locks: a live holder makes a run wait and give up at the limit; a dead or old malformed one is taken over
holder=$(helper)
mkdir "$ENVTEST_RUN_ROOT/lock"; echo "$holder" > "$ENVTEST_RUN_ROOT/lock/owner"
ENVTEST_LOCK_WAIT_SECONDS=0 "$tool" touch "$work/ran" >/dev/null 2>&1; rc=$?
check "live lock: refused at the wait limit" [ "$rc" != 0 ]
check "live lock: command not run" [ ! -e "$work/ran" ]
check "live lock: holder's lock kept" [ "$(cat "$ENVTEST_RUN_ROOT/lock/owner")" = "$holder" ]
kill_os "$holder"
check "dead holder: lock taken over, command run" "$tool" touch "$work/ran"
mkdir "$ENVTEST_RUN_ROOT/lock"; echo garbage > "$ENVTEST_RUN_ROOT/lock/owner"; touch -d '-10 minutes' "$ENVTEST_RUN_ROOT/lock"
check "old malformed lock: taken over" "$tool" true
mkdir "$ENVTEST_RUN_ROOT/lock"
ENVTEST_LOCK_WAIT_SECONDS=0 "$tool" true >/dev/null 2>&1; rc=$?
check "fresh lock without record (being written): waited for" [ "$rc" != 0 ]
rmdir "$ENVTEST_RUN_ROOT/lock"

# 6. two runs at once: the second waits for the first; neither stops the other's server
OUT="$work/6a" "$tool" bash "$job" check >/dev/null 2>&1 & a=$!
sleep 1
OUT="$work/6b" "$tool" bash "$job" check >/dev/null 2>&1 & b=$!
wait "$a"; ra=$?; wait "$b"; rb=$?
check "concurrent runs both pass (each server alive until its own run ends)" [ "$ra$rb" = 00 ]
check "concurrent runs leave nothing" empty "$ENVTEST_RUN_ROOT"

# 7. an interrupted run (TERM): the command and its server stopped, folder and lock removed
OUT="$work/7" "$tool" bash "$job" hang >/dev/null 2>&1 & r=$!
waitfile "$work/7.job"; sleep 1; cmd=$(track "$(os_pid "$(cat "$work/7.job")")")
kill -TERM "$r"; wait "$r"
check "interrupted: own server stopped" dead "$(cat "$work/7.own")"
check "interrupted: the command stopped" dead "$cmd"
check "interrupted: folder and lock removed" empty "$ENVTEST_RUN_ROOT"

# 8. a killed run (no trap runs): the next run stops its stranded test binary and server
OUT="$work/8" "$tool" bash "$job" hang >/dev/null 2>&1 & r=$!
waitfile "$work/8.job"; sleep 1; cmd=$(track "$(os_pid "$(cat "$work/8.job")")")
kill -KILL "$r"; wait "$r" 2>/dev/null
check "killed: its server still runs before the next run" alive "$(cat "$work/8.own")"
check "killed: its test binary still runs before the next run" alive "$cmd"
"$tool" true >/dev/null 2>&1
check "killed: the next run stopped its server" dead "$(cat "$work/8.own")"
check "killed: the next run stopped its test binary" dead "$cmd"
check "killed: the next run removed its folder and lock" empty "$ENVTEST_RUN_ROOT"

# 9. the owner check itself fails (PowerShell cannot start, access refused): the owner counts as alive
unk_srv=$(start "$ENVTEST_RUN_ROOT/run.unk"); echo "1 1" > "$ENVTEST_RUN_ROOT/run.unk/owner"
mkdir "$ENVTEST_RUN_ROOT/lock"; echo "1 1" > "$ENVTEST_RUN_ROOT/lock/owner"
(
	proc_state() { echo unknown; }
	ROOT=$ENVTEST_RUN_ROOT LOCK=$ENVTEST_RUN_ROOT/lock MYREC="2 2" ENVTEST_LOCK_WAIT_SECONDS=0
	recover >/dev/null 2>&1
	take_lock >/dev/null 2>&1 && exit 1
	exit 0
); rc=$?
check "failed owner check: the run waits, lock not taken over" [ "$rc:$(cat "$ENVTEST_RUN_ROOT/lock/owner")" = "0:1 1" ]
check "failed owner check: the run's server alive" alive "$unk_srv"
check "failed owner check: the run's folder kept" [ -d "$ENVTEST_RUN_ROOT/run.unk" ]
kill_os "$unk_srv"; sleep 1; rm -rf "$ENVTEST_RUN_ROOT"/run.unk "$ENVTEST_RUN_ROOT/lock"

# 10. the runs live under GOTMPDIR when it is set (a machine that keeps Go's temporary files off the system disk)
root=$(unset ENVTEST_RUN_ROOT; GOTMPDIR="$work/gotmp" TMPDIR=/elsewhere bash -c ". '$tool'; echo \"\$ROOT\"")
check "run root follows GOTMPDIR" [ "$root" = "$work/gotmp/opengpuaas-envtest" ]

echo "envtest-owned tests: $fails failed"
[ "$fails" = 0 ]
