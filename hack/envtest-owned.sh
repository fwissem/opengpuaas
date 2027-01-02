#!/usr/bin/env bash
# envtest-owned.sh <command...>: run an envtest command so that it stops only what it started.
#
# - One run at a time on this machine (a lock in ENVTEST_RUN_ROOT, default <GOTMPDIR (also from go env)
#   or TMPDIR or /tmp>/opengpuaas-envtest); a run waits for the lock up to ENVTEST_LOCK_WAIT_SECONDS (default
#   3600), polling every ENVTEST_LOCK_POLL_SECONDS (default 5).
# - The command gets its own temporary folder (TMPDIR, TMP, TEMP, GOTMPDIR). envtest puts etcd's
#   data and the API server's certificates there and go test builds the test binary there, so their
#   command lines name the folder: that name is the ownership record of the processes.
# - At the end, also on INT or TERM: stop the kube-apiserver, etcd and *.test processes whose command
#   line names this run's folder (envtest cannot stop them on Windows), remove the folder, free the lock.
# - At the start: a run folder whose owner is gone is cleaned the same way. The owner is a process id
#   and its start time: a reused process id is not the owner. "Gone" needs proof that no process has
#   that id and start time; when the check itself fails, the owner counts as alive. A folder or lock
#   whose record cannot be read is left alone and reported (a lock only when its record is old).
#
# Sourced (tests), it only defines the functions.
set -uo pipefail

is_windows() { [ -r /proc/$$/winpid ]; }
ROOT=${ENVTEST_RUN_ROOT:-}
if [ -z "$ROOT" ]; then
	# GOTMPDIR may come from go's own settings file: a machine that keeps Go's temporary files off the system disk
	base=${GOTMPDIR:-$(go env GOTMPDIR 2>/dev/null)}
	base=${base:-${TMPDIR:-/tmp}}
	is_windows && base=$(cygpath -u "$base")
	ROOT=$base/opengpuaas-envtest
fi
LOCK="$ROOT/lock"
RUN=""
CHILD=""
MYREC=""

# os_pid <shell pid>: the operating system's id of a process started by this shell
os_pid() { if is_windows; then cat "/proc/$1/winpid"; else echo "$1"; fi; }
# proc_state <os pid>: "live <start time>", "gone" (proven: no such process) or "unknown" (the check failed)
proc_state() {
	local out
	if is_windows; then
		out=$(powershell.exe -NoProfile -NonInteractive -Command \
			"\$p = Get-Process -Id $1 -ErrorAction SilentlyContinue; if (-not \$p) { 'gone' } else { try { 'live ' + \$p.StartTime.ToUniversalTime().Ticks } catch { 'unknown' } }" 2>/dev/null | tr -d '\r')
	elif [ ! -e "/proc/$1" ]; then
		out=gone
	else
		out="live $(sed 's/.*) //' "/proc/$1/stat" 2>/dev/null | cut -d' ' -f20)"
	fi
	[[ $out =~ ^(gone|live\ [0-9]+)$ ]] || out=unknown
	echo "$out"
}
# start_of <os pid>: the start time of a live process, else empty
start_of() { local s; s=$(proc_state "$1"); [ "${s%% *}" = live ] && echo "${s#live }"; return 0; }
# owner_state <folder>: live, gone, unknown (counts as live) or unreadable
owner_state() {
	local rec s
	rec=$(cat "$1/owner" 2>/dev/null)
	[[ $rec =~ ^([0-9]+)\ ([0-9]+)$ ]] || { echo unreadable; return; }
	s=$(proc_state "${BASH_REMATCH[1]}")
	case $s in
	"live ${BASH_REMATCH[2]}") echo live ;;
	live* | gone) echo gone ;; # live with another start time: the id was reused
	*) echo unknown ;;
	esac
}
age() { echo $(($(date +%s) - $(stat -c %Y "$1" 2>/dev/null || date +%s))); }

# stop_owned <folder name>: stop the servers and test binaries whose command line names the folder
stop_owned() {
	if is_windows; then
		powershell.exe -NoProfile -NonInteractive -Command \
			"Get-CimInstance Win32_Process -Filter \"Name='kube-apiserver.exe' OR Name='etcd.exe' OR Name LIKE '%.test.exe'\" |
			Where-Object { \$_.CommandLine -like '*$1*' } | ForEach-Object { \$p = Get-Process -Id \$_.ProcessId -ErrorAction SilentlyContinue;
			if (\$p) { \$p.Kill(); [void]\$p.WaitForExit(15000) } }" >/dev/null 2>&1
	else
		ps -eo pid=,comm=,args= | awk -v m="$1" '($2 == "kube-apiserver" || $2 == "etcd" || $2 ~ /\.test$/) && index($0, m) { print $1 }' |
			xargs -r kill -9 2>/dev/null
	fi
	return 0
}
# report_unowned: envtest servers that no run folder names are never stopped, only counted
report_unowned() {
	local n
	if is_windows; then
		n=$(powershell.exe -NoProfile -NonInteractive -Command \
			"@(Get-CimInstance Win32_Process -Filter \"Name='kube-apiserver.exe' OR Name='etcd.exe'\" | Where-Object { \$_.CommandLine -notlike '*opengpuaas-envtest*' }).Count" 2>/dev/null | tr -d '\r')
	else
		n=$(ps -eo comm=,args= | awk '($1 == "kube-apiserver" || $1 == "etcd") && !index($0, "opengpuaas-envtest")' | wc -l)
	fi
	[ "${n:-0}" -gt 0 ] 2>/dev/null && echo "envtest-owned: $n kube-apiserver/etcd process(es) run without an owner record (not started by this tool): left alone"
	return 0
}

# remove <folder>: Windows frees a stopped process's files a moment after it ends
remove() {
	local i
	for i in 1 2 3 4 5; do
		rm -rf "$1" 2>/dev/null
		[ -e "$1" ] || return 0
		sleep "$i"
	done
	return 1
}

take_lock() {
	local waited=0 wait=${ENVTEST_LOCK_WAIT_SECONDS:-3600} poll=${ENVTEST_LOCK_POLL_SECONDS:-5} state seen
	until mkdir "$LOCK" 2>/dev/null; do
		seen=$(cat "$LOCK/owner" 2>/dev/null)
		state=$(owner_state "$LOCK")
		if [ "$state" = gone ] || { [ "$state" = unreadable ] && [ "$(age "$LOCK")" -gt 120 ]; }; then
			if mv "$LOCK" "$LOCK.stale.$$" 2>/dev/null; then
				if [ "$(cat "$LOCK.stale.$$/owner" 2>/dev/null)" = "$seen" ]; then
					echo "envtest-owned: took over the lock of a stopped run ($state)"
					rm -rf "$LOCK.stale.$$"
					continue
				fi
				# another run took the lock between the check and the move: give it back
				mv "$LOCK.stale.$$" "$LOCK" 2>/dev/null || rm -rf "$LOCK.stale.$$"
			fi
		fi
		if [ "$waited" -ge "$wait" ]; then
			echo "envtest-owned: another envtest run holds $LOCK (owner: $(cat "$LOCK/owner" 2>/dev/null), $state); gave up after ${waited}s" >&2
			return 1
		fi
		[ "$waited" = 0 ] && echo "envtest-owned: waiting for another envtest run to end (one at a time on this machine)"
		sleep "$poll"; waited=$((waited + poll))
	done
	echo "$MYREC" > "$LOCK/owner"
}
free_lock() { [ "$(cat "$LOCK/owner" 2>/dev/null)" = "$MYREC" ] && rm -rf "$LOCK"; return 0; }

recover() {
	local d
	for d in "$ROOT"/run.*; do
		[ -d "$d" ] || continue
		case $(owner_state "$d") in
		gone)
			stop_owned "$(basename "$d")"
			remove "$d" && echo "envtest-owned: cleaned $(basename "$d"), left by a stopped run" ;;
		unreadable)
			[ "$(age "$d")" -gt 120 ] && echo "envtest-owned: $d has no readable owner record: left alone (nothing stopped); remove it by hand once unused" ;;
		esac # live or unknown: another run's, untouched
	done
	report_unowned
}

finish() {
	trap '' INT TERM
	[ -n "$CHILD" ] && kill "$CHILD" 2>/dev/null && wait "$CHILD" 2>/dev/null
	if [ -n "$RUN" ]; then
		stop_owned "$(basename "$RUN")"
		remove "$RUN" || echo "envtest-owned: could not remove $RUN" >&2
	fi
	free_lock
}

main() {
	[ $# -gt 0 ] || { echo "usage: envtest-owned.sh <command...>" >&2; return 2; }
	local me tmp rc
	me=$(os_pid $$)
	MYREC="$me $(start_of "$me")"
	[[ $MYREC =~ ^[0-9]+\ [0-9]+$ ]] || { echo "envtest-owned: cannot read this run's own start time; nothing done" >&2; return 1; }
	mkdir -p "$ROOT" || return 1
	take_lock || return 1
	trap 'finish; exit 130' INT
	trap 'finish; exit 143' TERM
	recover
	RUN=$(mktemp -d "$ROOT/run.XXXXXXXXXX") || { free_lock; return 1; }
	echo "$MYREC" > "$RUN/owner"
	tmp="$RUN"
	is_windows && tmp=$(cygpath -w "$RUN")
	# only the command gets the folder: PowerShell, used by this script, writes to TEMP
	TMPDIR="$RUN" TMP="$tmp" TEMP="$tmp" GOTMPDIR="$tmp" "$@" &
	CHILD=$!
	wait "$CHILD"; rc=$?
	CHILD=""
	finish
	return "$rc"
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then main "$@"; exit $?; fi
