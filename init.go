//go:build linux

package main

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// ttyFD is where the launcher passes PID 1 its controlling terminal if cfg.foreground is set:
// the first descriptor after stdin, stdout and stderr.
const ttyFD = 3

// runInsideNamespace is the code that runs AS PID 1 of the new namespaces, after clone() but before we hand off to the real target program.
// args is what initArgs produced. It returns the exit code for the whole container.
func runInsideNamespace(args []string) int {
	// Run by hand on the host, this would rearrange the host's own mounts.
	if os.Getpid() != 1 {
		return fail(exitSetupFailed, "%s is internal and only works as PID 1 of a container", reexecMarker)
	}
	cfg, err := parseInitArgs(args)
	if err != nil {
		return fail(exitSetupFailed, "init arguments: %v", err)
	}
	progress := func(format string, args ...any) {
		if cfg.verbose {
			_, _ = fmt.Fprintf(os.Stderr, format+"\n", args...)
		}
	}
	progress("[pid namespace] my pid in here: %d (should be 1)", os.Getpid())

	// Namespaces and signal masks belong to a thread. Stay on one, so that the command
	// started from it below inherits what is set up here.
	runtime.LockOSThread()

	// A cgroup namespace makes the caller's current cgroup look like the root, hiding the host's
	// hierarchy in /proc/self/cgroup. It cannot be a clone flag here: the kernel would then use the
	// launcher's cgroup as the root, not the one CLONE_INTO_CGROUP puts us in.
	if err := unix.Unshare(unix.CLONE_NEWCGROUP); err != nil {
		return fail(exitSetupFailed, "cgroup namespace: %v", err)
	}
	if err := unix.Sethostname([]byte(cfg.hostname)); err != nil {
		return fail(exitSetupFailed, "setting hostname: %v", err)
	}
	if err := setupRootfs(cfg.layersDir); err != nil {
		return fail(exitSetupFailed, "rootfs setup: %v", err)
	}
	progress("[rootfs] pivoted into %s, about to run %q", cfg.layersDir, cfg.command)

	return runAsInit(cfg.command, cfg.foreground)
}

// parseInitArgs is the inverse of initArgs.
func parseInitArgs(args []string) (config, error) {
	if len(args) < 5 {
		return config{}, fmt.Errorf("got %d, want at least 5", len(args))
	}
	verbose, err := strconv.ParseBool(args[0])
	if err != nil {
		return config{}, err
	}
	foreground, err := strconv.ParseBool(args[1])
	if err != nil {
		return config{}, err
	}
	return config{verbose: verbose, foreground: foreground, hostname: args[2], layersDir: args[3], command: args[4:]}, nil
}

// runAsInit starts the target command as a child instead of exec'ing
// directly into it, so this process stays PID 1 and can reap zombies.
// Any process that gets orphaned and reparented to PID 1 must be
// wait()'d or it lingers forever as a <defunct> entry.
//
// It returns as soon as the command itself exits. When PID 1 then exits, the
// kernel kills whatever is left in the PID namespace.
func runAsInit(args []string, foreground bool) int {
	// Install the handlers before the child exists, so neither its exit nor a signal can be missed.
	signals := notifyForwarded()
	childExited := make(chan os.Signal, 1)
	signal.Notify(childExited, syscall.SIGCHLD)
	// The launcher blocked these signals until now. The command must not inherit the blocked mask.
	if err := unix.PthreadSigmask(unix.SIG_UNBLOCK, forwardedSet(), nil); err != nil {
		return fail(exitSetupFailed, "unblocking signals: %v", err)
	}

	mainPid, err := startCommand(args, foreground)
	if err != nil {
		return fail(startErrorCode(err), "%v", err)
	}

	// If the command shares our process group, leave the group to it. The terminal's Ctrl-C then
	// reaches the command but not us, so every signal we do get was sent on purpose and is forwarded.
	_ = unix.Setpgid(0, 0)

	// Reaping and forwarding share one goroutine, so mainPid cannot have been reaped, and its
	// number reused, by the time it is signalled.
	for {
		select {
		case sig := <-signals:
			_ = syscall.Kill(mainPid, sig.(syscall.Signal))
		case <-childExited:
			if code, done := reap(mainPid, foreground); done {
				return code
			}
		}
	}
}

// startCommand looks the command up in the container's filesystem and starts it. It uses ForkExec
// rather than exec.Cmd because reap collects every child, which would conflict with Cmd.Wait.
//
// With foreground the command gets its own process group, which becomes the terminal's foreground
// group. A shell needs that: on exit it hands the terminal back to the group it started in, and
// fails if that is the launcher's, which has no ID in this PID namespace. Started in the background
// ("&") the command stays in the launcher's group, so that the user's shell can stop and resume both.
func startCommand(args []string, foreground bool) (pid int, err error) {
	path, err := exec.LookPath(args[0])
	if err != nil {
		return 0, err
	}
	// Files that whoever ran the launcher left open would otherwise be a way back to the host.
	if err := unix.CloseRange(3, math.MaxUint32, unix.CLOSE_RANGE_CLOEXEC); err != nil {
		return 0, fmt.Errorf("closing inherited files: %w", err)
	}
	pid, err = syscall.ForkExec(path, args, &syscall.ProcAttr{
		Env:   os.Environ(), // already the container's: the launcher chose it
		Files: []uintptr{0, 1, 2},
		Sys:   &syscall.SysProcAttr{Foreground: foreground, Ctty: ttyFD},
	})
	if err != nil {
		return 0, fmt.Errorf("starting %s: %w", path, err)
	}
	return pid, nil
}

// startErrorCode picks the exit code for a command that could not be started.
func startErrorCode(err error) int {
	switch {
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist):
		return exitNotFound
	case errors.Is(err, syscall.EAGAIN), errors.Is(err, syscall.ENOMEM):
		return exitSetupFailed // fork hit a limit, the command itself is fine
	default:
		return exitNotExecutable
	}
}

// reap collects all children that have exited so far. One SIGCHLD can stand for several of them.
// done is true once mainPid is among them.
//
// With foreground, Ctrl-Z would stop only the command, and the user's shell would never notice and
// take over. So resume the command at once, which makes Ctrl-Z a no-op as in docker.
func reap(mainPid int, foreground bool) (code int, done bool) {
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG|syscall.WUNTRACED, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil || pid == 0 {
			return 0, false // no children left, or none that have exited
		}
		if status.Stopped() {
			if pid == mainPid && foreground && status.StopSignal() == syscall.SIGTSTP {
				_ = syscall.Kill(-mainPid, syscall.SIGCONT)
			}
			continue
		}
		if pid == mainPid {
			return exitCode(status), true
		}
	}
}
