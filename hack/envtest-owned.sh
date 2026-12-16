#!/usr/bin/env bash
# envtest-owned.sh <command...>: run an envtest command so that it stops only what it started.
#
# - One run at a time on this machine (a lock in ENVTEST_RUN_ROOT); a run waits for the lock up to
#   ENVTEST_LOCK_WAIT_SECONDS (default 3600), polling every ENVTEST_LOCK_POLL_SECONDS (default 5).
# - The command gets its own temporary folder (TMPDIR, TMP, TEMP). envtest puts etcd's data and the
#   API server's certificates there and go test builds the test binary there, so their command lines
#   name the folder: that name is the ownership record of the servers.
# - At the end, also on INT or TERM: stop the kube-apiserver, etcd and *.test processes whose command
#   line names this run's folder (envtest cannot stop them on Windows), remove the folder, free the lock.
# - At the start: a run folder whose owner is gone is cleaned the same way. The owner is a process id
#   and its start time: a reused process id is not the owner. A folder or lock whose record cannot be
#   read is left alone and reported (a lock is taken over only when its record is old and unreadable).
#
# Sourced (tests), it only defines the functions.
set -uo pipefail

ROOT=${ENVTEST_RUN_ROOT:-${TMPDIR:-/tmp}/opengpuaas-envtest}
LOCK="$ROOT/lock"
RUN=""
CHILD=""

is_windows() { [ -r /proc/$$/winpid ]; }
# os_pid <shell pid>: the operating system's id of a process started by this shell
os_pid() { if is_windows; then cat "/proc/$1/winpid"; else echo "$1"; fi; }
# start_of <os pid>: the process start time, empty when no such process runs
start_of() {
	if is_windows; then
		powershell.exe -NoProfile -NonInteractive -Command \
			"(Get-Process -Id $1 -ErrorAction SilentlyContinue).StartTime.ToUniversalTime().Ticks" 2>/dev/null | tr -d '\r'
	else
		[ -r "/proc/$1/stat" ] && sed 's/.*) //' "/proc/$1/stat" | cut -d' ' -f20
	fi
}
my_record() { local p; p=$(os_pid $$); echo "$p $(start_of "$p")"; }
# owner_state <folder>: live, gone, or unreadable
owner_state() {
	local rec pid start
	rec=$(cat "$1/owner" 2>/dev/null)
	[[ $rec =~ ^([0-9]+)\ ([0-9]+)$ ]] || { echo unreadable; return; }
	pid=${BASH_REMATCH[1]}; start=${BASH_REMATCH[2]}
	if [ "$(start_of "$pid")" = "$start" ]; then echo live; else echo gone; fi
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
	local waited=0 wait=${ENVTEST_LOCK_WAIT_SECONDS:-3600} poll=${ENVTEST_LOCK_POLL_SECONDS:-5} state
	until mkdir "$LOCK" 2>/dev/null; do
		state=$(owner_state "$LOCK")
		if [ "$state" = gone ] || { [ "$state" = unreadable ] && [ "$(age "$LOCK")" -gt 120 ]; }; then
			# shortcut: two takers racing on one dead lock can both run; runs are isolated, so the cost is memory only
			echo "envtest-owned: taking over the lock of a stopped run ($state)"
			mv "$LOCK" "$LOCK.stale.$$" 2>/dev/null && rm -rf "$LOCK.stale.$$"
			continue
		fi
		if [ "$waited" -ge "$wait" ]; then
			echo "envtest-owned: another envtest run holds $LOCK (owner: $(cat "$LOCK/owner" 2>/dev/null)); gave up after ${waited}s" >&2
			return 1
		fi
		[ "$waited" = 0 ] && echo "envtest-owned: waiting for another envtest run to end (one at a time on this machine)"
		sleep "$poll"; waited=$((waited + poll))
	done
	my_record > "$LOCK/owner"
}
free_lock() { [ "$(cat "$LOCK/owner" 2>/dev/null)" = "$(my_record)" ] && rm -rf "$LOCK"; return 0; }

recover() {
	local d
	for d in "$ROOT"/run.*; do
		[ -d "$d" ] || continue
		case $(owner_state "$d") in
		live) ;;
		gone)
			stop_owned "$(basename "$d")"
			remove "$d" && echo "envtest-owned: cleaned $(basename "$d"), left by a stopped run" ;;
		unreadable)
			[ "$(age "$d")" -gt 120 ] && echo "envtest-owned: $d has no readable owner record: left alone (nothing stopped); remove it by hand once unused" ;;
		esac
	done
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
	mkdir -p "$ROOT" || return 1
	take_lock || return 1
	trap 'finish; exit 130' INT
	trap 'finish; exit 143' TERM
	recover
	RUN=$(mktemp -d "$ROOT/run.XXXXXXXXXX") || { free_lock; return 1; }
	my_record > "$RUN/owner"
	local tmp="$RUN"
	is_windows && tmp=$(cygpath -w "$RUN")
	# only the command gets the folder: PowerShell, used by this script, writes to TEMP
	TMPDIR="$RUN" TMP="$tmp" TEMP="$tmp" "$@" &
	CHILD=$!
	wait "$CHILD"; local rc=$?
	CHILD=""
	finish
	return "$rc"
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then main "$@"; exit $?; fi
