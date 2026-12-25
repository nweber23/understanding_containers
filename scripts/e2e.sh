#!/usr/bin/env bash
# End-to-end tests: run the real binary against a real kernel.
#
# usage: sudo scripts/e2e.sh <binary> <layers-dir>
#
# Only <layers-dir>/lower is used, and only as a copy, so your own upper layer
# stays as it is. The copy lives inside <layers-dir> because OverlayFS needs a
# suitable filesystem, and that one evidently is.
#
# Inside the container the tests use shell builtins plus sh, cat, ls and sleep.
# That keeps them independent of which tools the layers contain.
#
# SC2016: the single-quoted scripts are meant to expand inside the container.
# SC2317, SC2329: some functions are only called by name, through check.
# shellcheck disable=SC2016,SC2317,SC2329
set -uo pipefail

die() {
	echo "e2e: $*" >&2
	exit 2
}

[ $# -eq 2 ] || die "usage: e2e.sh <binary> <layers-dir>"
if [ ! -f "$1" ] || [ ! -x "$1" ]; then
	die "$1 is not an executable file"
fi
bin=$(realpath "$1")
layers=$(realpath "$2") || die "no layers directory at $2"
[ "$(id -u)" -eq 0 ] || die "must run as root"
[ -f /sys/fs/cgroup/cgroup.controllers ] || die "/sys/fs/cgroup is not cgroup v2"
for tool in sh cat ls sleep; do
	[ -e "$layers/lower/bin/$tool" ] || [ -L "$layers/lower/bin/$tool" ] ||
		die "$layers/lower/bin/$tool is missing, run scripts/setup-rootfs.sh first"
done

tmp=$(mktemp -d "$layers/.e2e-XXXXXX") || die "cannot create a temporary directory in $layers"
pids=() # launchers started and not yet collected

# stop ends one launcher that will not end by itself, with its container.
stop() {
	local children
	children=$(pgrep -P "$1")
	kill -TERM "$1" 2>/dev/null
	for _ in {1..50}; do
		kill -0 "$1" 2>/dev/null || break
		sleep 0.1
	done
	kill -KILL "$1" 2>/dev/null
	# The direct child is PID 1 of the container. Killing it makes the kernel
	# kill everything else in that PID namespace.
	local child
	for child in $children; do
		kill -KILL "$child" 2>/dev/null
	done
	wait "$1" 2>/dev/null
}

cleanup() {
	local pid
	for pid in "${pids[@]}"; do
		stop "$pid"
	done
	rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

passed=0
failed=0
# check <description> <command...>: the command decides whether it passed.
check() {
	local what=$1
	shift
	if "$@"; then
		echo "ok   $what"
		passed=$((passed + 1))
	else
		echo "FAIL $what"
		echo "     check: $*"
		echo "     exit code: $rc"
		head -n 10 "$out" | cat -v | sed "s/^/     stdout: /"
		head -n 10 "$err" | cat -v | sed "s/^/     stderr: /"
		failed=$((failed + 1))
	fi
}
eq() { [ "$1" = "$2" ]; }

# new_layers <name> prints a fresh layers directory with an empty upper.
new_layers() {
	mkdir "$tmp/$1" "$tmp/$1"/{upper,work,merged}
	cp -a "$layers/lower" "$tmp/$1/lower"
	echo "$tmp/$1"
}

# start <args...> launches the binary in the background and sets pid, out, err.
runs=0
start() {
	runs=$((runs + 1))
	out=$tmp/out.$runs err=$tmp/err.$runs rc=running
	"$bin" "$@" </dev/null >"$out" 2>"$err" &
	pid=$!
	pids+=("$pid")
}

# finish <pid> waits for a launcher and sets rc. A hang becomes rc=timeout, so
# it fails the test instead of blocking the whole script.
finish() {
	local deadline=$((SECONDS + 30)) p rest=()
	rc=running
	while kill -0 "$1" 2>/dev/null; do
		if [ $SECONDS -ge $deadline ]; then
			stop "$1"
			rc=timeout
			break
		fi
		sleep 0.05
	done
	if [ "$rc" != timeout ]; then
		wait "$1"
		rc=$?
	fi
	for p in "${pids[@]}"; do
		[ "$p" = "$1" ] || rest+=("$p")
	done
	pids=("${rest[@]}")
}

run() {
	start "$@"
	finish "$pid"
}

# wait_for <command...> polls until the command succeeds, for up to 10 seconds.
wait_for() {
	for _ in {1..200}; do
		"$@" && return 0
		sleep 0.05
	done
	return 1
}
has_line() { grep -qx -- "$2" "$1"; }

# cgroup_of <launcher pid> prints the cgroup directory of its container. The
# path in /proc is not always relative to /sys/fs/cgroup, so search by name.
cgroup_of() {
	local child path
	child=$(pgrep -P "$1" | head -n 1)
	[ -n "$child" ] || return 1
	path=$(sed -n 's/^0:://p' "/proc/$child/cgroup")
	if [ -z "$path" ] || [ "$path" = / ]; then
		return 1
	fi
	find /sys/fs/cgroup -type d -name "$(basename "$path")" -print -quit 2>/dev/null
}
cgroup_list() { find /sys/fs/cgroup -maxdepth 1 -type d -name "$prefix*" | sort; }

main=$(new_layers main)

# --- output, exit codes, command line ---------------------------------------

run "$main" /bin/sh -c 'echo hello'
check "stdout holds only the command's output" eq "$(cat "$out"; echo "rc=$rc")" $'hello\nrc=0'
check "stderr is empty by default" eq "$(cat "$err")" ""

run -v "$main" /bin/sh -c 'echo hello'
check "-v leaves stdout clean" eq "$(cat "$out")" hello
check "-v reports progress on stderr" grep -q 'pid namespace' "$err"

run "$main" /bin/sh -c 'echo "$1"' sh -v
check "flags after the layers dir belong to the command" eq "$(cat "$out")" -v

run "$main" /bin/sh -c 'exit 42'
check "exit code is passed through" eq "$rc" 42

run "$main" /bin/sh -c 'kill -9 $$'
check "SIGKILLed command gives 137" eq "$rc" 137
run "$main" /bin/sh -c 'kill -15 $$'
check "SIGTERMed command gives 143" eq "$rc" 143

run "$main" /no/such/command
check "missing command (path) gives 127" eq "$rc" 127
run "$main" no-such-command
check "missing command (PATH lookup) gives 127" eq "$rc" 127

echo data >"$main/lower/not-executable"
chmod 644 "$main/lower/not-executable"
run "$main" /not-executable
check "non-executable command gives 126" eq "$rc" 126

run
check "no arguments is usage error 2" eq "$rc" 2
check "usage goes to stderr" grep -qi usage "$err"
run -no-such-flag "$main" /bin/sh -c 'exit 0'
check "unknown flag is usage error 2" eq "$rc" 2

# --- namespaces --------------------------------------------------------------

host_name=$(cat /proc/sys/kernel/hostname)
run "$main" /bin/cat /proc/sys/kernel/hostname
check "default hostname is container" eq "$(cat "$out")" container
run -hostname e2e-box "$main" /bin/cat /proc/sys/kernel/hostname
check "-hostname sets the hostname" eq "$(cat "$out")" e2e-box
check "host's hostname is unchanged" eq "$(cat /proc/sys/kernel/hostname)" "$host_name"

run "$main" /bin/sh -c 'set -- /proc/[0-9]*; echo $#; echo "$1"'
check "only init and the command are visible in /proc" eq "$(cat "$out")" $'2\n/proc/1'

for ns in pid mnt uts net; do
	run "$main" /bin/ls -l "/proc/self/ns/$ns"
	inside=$(grep -o "$ns:\[[0-9]*\]" "$out")
	check "$ns namespace differs from the host's" \
		test -n "$inside" -a "$inside" != "$(readlink "/proc/self/ns/$ns")"
done

# Two header lines, then one "name: counters" line per interface.
run "$main" /bin/cat /proc/net/dev
check "network namespace has only lo" \
	eq "$(tail -n +3 "$out" | cut -d: -f1 | tr -d ' ')" lo

E2E_SECRET=leaked run "$main" /bin/sh -c 'echo "${E2E_SECRET-unset}"'
check "host environment does not reach the command" eq "$(cat "$out")" unset
# PID 1 shares the PID namespace, so root in the container can read its
# environment too.
E2E_SECRET=leaked run "$main" /bin/cat /proc/1/environ
check "host environment is not visible through /proc/1/environ" \
	eq "$rc:$(grep -ac E2E_SECRET "$out")" 0:0

# --- filesystem --------------------------------------------------------------

echo original >"$main/lower/e2e-base"
run "$main" /bin/sh -c 'echo new >/e2e-new; echo changed >/e2e-base; cat /e2e-new /e2e-base'
check "container sees its own writes" eq "$(cat "$out")" $'new\nchanged'
check "new file is in upper" eq "$(cat "$main/upper/e2e-new" 2>&1)" new
check "new file is not in lower" test ! -e "$main/lower/e2e-new"
check "changed file is copied up" eq "$(cat "$main/upper/e2e-base" 2>&1)" changed
check "original in lower is untouched" eq "$(cat "$main/lower/e2e-base")" original

run "$main" /bin/sh -c 'if [ -e "$1" ]; then echo visible; else echo hidden; fi' sh "$bin"
check "host files are out of reach" eq "$(cat "$out")" hidden

run "$main" /bin/sh -c 'echo x >/dev/null && echo written; while read -r dev at rest; do
	case $at in /dev/*) set -- $rest; echo "$at ${2%%,*}" ;; esac
done </proc/mounts'
check "/dev/null is writable as a device" grep -qx written "$out"
check "the host's device nodes are mounted read-only" \
	eq "$(grep -c '^/dev/.* ro$' "$out"):$(grep -c '^/dev/.* rw$' "$out")" 6:0

# --- limits ------------------------------------------------------------------

# Doubling a string reaches 32 MiB in 25 steps: over the 20 MiB default, well
# under 200 MiB. The second run proves that the limit is what kills the first.
hog='x=a; i=0; while [ $i -lt 25 ]; do x=$x$x; i=$((i+1)); done; echo survived'
run -cpus 1 "$main" /bin/sh -c "$hog"
check "memory hog is OOM-killed" eq "$rc:$(cat "$out")" 137:
run -cpus 1 -memory 200m "$main" /bin/sh -c "$hog"
check "same hog survives with -memory 200m" eq "$rc:$(cat "$out")" 0:survived

# The loop runs in a subshell because a shell exits when it cannot fork. Memory
# is raised so that 100 processes are stopped by the pids limit or not at all.
forks='(i=0; while [ $i -lt 100 ]; do sleep 60 & i=$((i+1)); done) 2>/dev/null
set -- /proc/[0-9]*; echo $#'
run -cpus 1 -memory 200m "$main" /bin/sh -c "$forks"
count=$(cat "$out")
check "pids limit caps forks at 64 (got ${count:-nothing})" \
	test "$rc" = 0 -a "${count:-0}" -gt 10 -a "${count:-0}" -le 64
run -cpus 1 -memory 200m -pids 200 "$main" /bin/sh -c "$forks"
count=$(cat "$out")
check "same forks succeed with -pids 200 (got ${count:-nothing})" \
	test "$rc" = 0 -a "${count:-0}" -ge 100

# cgroup_values prints the limits of the running container's cgroup.
cgroup_values() { (cd "${cg:-/nonexistent}" && cat cpu.max memory.max pids.max) 2>&1; }

start "$main" /bin/sh -c 'echo ready; sleep 1; exit 0'
wait_for has_line "$out" ready
cg=$(cgroup_of "$pid")
check "default limits are written to the cgroup" eq "$(cgroup_values)" $'10000 100000\n20971520\n64'
finish "$pid"
check "cgroup is removed after success" test "$rc" = 0 -a -n "$cg" -a ! -d "$cg"

# Containers that fail at once are gone before their cgroup can be looked up,
# so compare the list of cgroups with this name prefix instead.
prefix=$(basename "${cg:-container}")
prefix=${prefix%%[0-9]*}
before=$(cgroup_list)

start -cpus 0.5 -memory 0 -pids 0 "$main" /bin/sh -c 'echo ready; sleep 1; exit 3'
wait_for has_line "$out" ready
cg=$(cgroup_of "$pid")
check "-cpus 0.5 is written, 0 means max" eq "$(cgroup_values)" $'50000 100000\nmax\nmax'
finish "$pid"
check "cgroup is removed after a failing command" test "$rc" = 3 -a -n "$cg" -a ! -d "$cg"

run "$main" /no/such/command
check "cgroup is removed after a missing command" eq "$(cgroup_list)" "$before"

mkdir "$tmp/broken"
cp -a "$layers/lower" "$tmp/broken/lower"
touch "$tmp/broken/upper" # a file where a directory is needed
run "$tmp/broken" /bin/sh -c 'exit 0'
check "setup failure gives 125" eq "$rc" 125
check "cgroup is removed after a setup failure" eq "$(cgroup_list)" "$before"

# The launcher reports a killed init on stderr. If nobody reads that, it must
# still get to remove the cgroup. fd 3 is a pipe whose reader has already gone.
exec 3> >(:)
sleep 0.2
out=$tmp/out.pipe err=$tmp/err.pipe
: >"$err"
"$bin" "$main" /bin/sh -c 'echo ready; sleep 300' </dev/null >"$out" 2>&3 &
pid=$!
pids+=("$pid")
exec 3>&-
wait_for has_line "$out" ready
kill -KILL "$(pgrep -P "$pid" | head -n 1)"
finish "$pid"
check "killed init gives 137, even if stderr is a closed pipe" eq "$rc" 137
check "cgroup is removed although stderr is a closed pipe" eq "$(cgroup_list)" "$before"

# --- PID 1 duties and lifetime -----------------------------------------------

run "$main" /bin/sh -c 'sleep 300 & exit 4'
check "background process does not keep the container alive" eq "$rc" 4

# The subshell exits at once, so its sleep is orphaned to PID 1. Fields of
# /proc/<pid>/stat: pid (comm) state ppid ... List all but PID 1 and the shell.
run -cpus 1 "$main" /bin/sh -c '
list() {
	for f in /proc/[0-9]*/stat; do
		read -r p comm state ppid rest <"$f" || continue
		[ "$p" = 1 ] || [ "$p" = $$ ] || echo "$1 $state $ppid"
	done 2>/dev/null
}
(sleep 0.5 & sleep 0.5 & sleep 0.5 &)
list early
sleep 1.5
list late
echo done'
check "orphans are adopted by PID 1" eq "$(grep -c '^early [A-Z] 1$' "$out")" 3
check "orphans are reaped, no zombies stay" eq "$(grep -v '^early' "$out")" "done"

start "$main" /bin/sh -c 'echo ready; sleep 300'
wait_for has_line "$out" ready
cg=$(cgroup_of "$pid")
init=$(pgrep -P "$pid" | head -n 1)
kill -TERM "$pid"
finish "$pid"
check "SIGTERM to the launcher gives 143" eq "$rc" 143
check "SIGTERM ends the container" test -n "$init" -a ! -d "/proc/$init"
check "SIGTERM removes the cgroup" test -n "$cg" -a ! -d "$cg"

# --- two at once -------------------------------------------------------------

a=$(new_layers a)
b=$(new_layers b)
script='echo "$1" >/who; echo ready; sleep 2; cat /who; exit "$2"'
start "$a" /bin/sh -c "$script" sh first 11
pid_a=$pid out_a=$out err_a=$err
start "$b" /bin/sh -c "$script" sh second 12
pid_b=$pid out_b=$out err_b=$err
wait_for has_line "$out_a" ready
wait_for has_line "$out_b" ready
cg_a=$(cgroup_of "$pid_a")
cg_b=$(cgroup_of "$pid_b")
check "two containers run at once in separate cgroups" \
	test -n "$cg_a" -a -n "$cg_b" -a "$cg_a" != "$cg_b"
out=$out_a err=$err_a
finish "$pid_a"
check "first of two finishes with its own files and code" eq "$rc:$(cat "$out")" $'11:ready\nfirst'
out=$out_b err=$err_b
finish "$pid_b"
check "second of two finishes with its own files and code" eq "$rc:$(cat "$out")" $'12:ready\nsecond'
start "$a" /bin/sh -c 'echo ready; sleep 2; exit 0'
pid_a=$pid out_a=$out err_a=$err
wait_for has_line "$out_a" ready
run "$a" /bin/sh -c 'exit 0'
check "layers directory in use is refused with 125" eq "$rc:$(grep -c 'in use' "$err")" 125:1
out=$out_a err=$err_a
finish "$pid_a"
check "the container holding it is not disturbed" eq "$rc" 0
check "both cgroups are removed" test ! -d "$cg_a" -a ! -d "$cg_b"

echo
echo "$passed passed, $failed failed"
[ "$failed" -eq 0 ]
