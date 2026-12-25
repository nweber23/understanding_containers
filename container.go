//go:build linux

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// reexecMarker distinguishes "I am the outer launcher" from "I am the re-exec'd copy running as PID 1 inside the new namespace"
const reexecMarker = "__namespace_init__"

// Exit codes for failures that are not the container's own. Same as docker's.
const (
	exitUsage         = 2
	exitSetupFailed   = 125
	exitNotExecutable = 126
	exitNotFound      = 127
)

// main only calls os.Exit, which skips deferred calls. All cleanup is deferred inside run.
func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) > 0 && args[0] == reexecMarker {
		return runInsideNamespace(args[1:])
	}
	cfg, err := parseArgs(args, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		return exitUsage
	}
	if os.Geteuid() != 0 {
		return fail(exitSetupFailed, "must be run as root: namespaces, mounts and cgroups need it")
	}
	code, err := spawn(cfg)
	if err != nil {
		return fail(exitSetupFailed, "%v", err)
	}
	return code
}

// fail prints a message to stderr and returns code, so callers can write "return fail(...)".
func fail(code int, format string, args ...any) int {
	_, _ = fmt.Fprintf(os.Stderr, "container-from-scratch: "+format+"\n", args...)
	return code
}

// spawn re-executes this same binary via /proc/self/exe inside fresh namespaces and waits for it.
// exec.Cmd + Cloneflags creates the child with clone(2), so the new process is born into the namespace rather than joining in later.
// It returns the container's exit code.
func spawn(cfg config) (int, error) {
	unlock, err := lockLayers(cfg.layersDir)
	if err != nil {
		return 0, err
	}
	defer unlock()

	// From here on a signal no longer kills us, so the deferred cleanup always runs.
	// Signals that arrive before the container exists wait in the channel.
	signals := notifyForwarded()
	// Go exits on SIGPIPE when a write to stdout or stderr hits a closed pipe, which would also
	// skip the cleanup. Catching the signal turns that into an ordinary write error.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

	cg, err := newCgroup(cgroupRoot, fmt.Sprintf("container-from-scratch-%d", os.Getpid()), cfg.limits)
	if err != nil {
		return 0, fmt.Errorf("cgroup setup: %w", err)
	}
	defer func() {
		if err := cg.destroy(); err != nil {
			fail(0, "removing cgroup: %v", err)
		}
	}()
	cgroupDir, err := cg.open()
	if err != nil {
		return 0, fmt.Errorf("opening cgroup: %w", err)
	}
	defer cgroupDir.Close()

	// Our controlling terminal, or -1 (which makes the ioctls below fail harmlessly).
	tty, _ := unix.Open("/dev/tty", unix.O_RDWR|unix.O_CLOEXEC, 0)
	ttyFile := os.NewFile(uintptr(tty), "/dev/tty") // nil if there is none, which Close accepts
	defer ttyFile.Close()
	// In "container | less" or a script's "container </dev/null &" someone else needs the terminal,
	// although we are in the foreground group too. Only take it if we are using it on both ends.
	cfg.foreground = inForeground(tty) && isTerminal(0) && isTerminal(1)
	if cfg.foreground {
		// The command becomes the foreground group. Without taking the terminal back at the
		// end, a script that called us could no longer read from it.
		defer takeForeground(tty)
	}

	cmd := exec.Command("/proc/self/exe", append([]string{reexecMarker}, initArgs(cfg)...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// The host's environment may hold secrets and paths that mean nothing in the container.
	cmd.Env = containerEnv(cfg.hostname, os.Getenv("TERM"))
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWPID | syscall.CLONE_NEWNS | syscall.CLONE_NEWUTS | syscall.CLONE_NEWNET | syscall.CLONE_NEWIPC,
		// CLONE_INTO_CGROUP: the child is born inside the cgroup, so it never runs without limits.
		UseCgroupFD: true,
		CgroupFD:    int(cgroupDir.Fd()),
		// If we are SIGKILLed we cannot clean up, but the kernel then kills the container's
		// PID 1, and with it every process in the PID namespace.
		Pdeathsig: syscall.SIGKILL,
		// kill(0) signals the caller's process group and ignores namespaces, so sharing our group
		// lets the container kill us. With a terminal PID 1 has to start out in our group, see
		// startCommand.
		Setpgid: tty < 0,
	}

	// Pdeathsig fires when the parent *thread* exits, and Go may retire threads.
	// Pin this goroutine to its thread until the container is gone.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if cfg.foreground {
		cmd.ExtraFiles = []*os.File{ttyFile} // becomes ttyFD
	}

	// The kernel drops signals sent to a PID 1 that has no handler for them yet. Blocked
	// signals are kept pending instead, and the mask is inherited, so block them across the
	// clone. PID 1 unblocks them once its handlers are in place.
	restoreMask, err := blockForwarded()
	if err != nil {
		return 0, fmt.Errorf("blocking signals: %w", err)
	}
	err = cmd.Start()
	restoreMask()
	if err != nil {
		return 0, fmt.Errorf("starting container: %w", err)
	}

	go func() {
		for sig := range signals {
			// Ctrl-C and Ctrl-\ go to the whole foreground process group. If that is still
			// ours, the container is in it too and forwarding would deliver them twice.
			if (sig == syscall.SIGINT || sig == syscall.SIGQUIT) && inForeground(tty) {
				continue
			}
			// Safe against PID reuse: os.Process knows when Wait has reaped the child.
			_ = cmd.Process.Signal(sig)
		}
	}()

	var exitErr *exec.ExitError
	if err := cmd.Wait(); err != nil && !errors.As(err, &exitErr) {
		return 0, fmt.Errorf("waiting for container: %w", err)
	}
	status := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if status.Signaled() {
		// PID 1 turns the death of the command into an exit code, so this was PID 1 itself.
		fail(0, "the container's init was killed (%v), possibly by the memory limit", status.Signal())
	}
	return exitCode(status), nil
}

// lockLayers makes sure only one container uses a layers directory at a time. Two overlay mounts sharing an
// upper directory corrupt each other's view, and the kernel by default only logs a warning about it.
// The lock belongs to the open file, so it goes away with the launcher however that ends.
func lockLayers(dir string) (unlock func(), err error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("opening layers directory: %w", err)
	}
	err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		err = errors.New("in use by another container, give each one its own layers directory")
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("locking %s: %w", dir, err)
	}
	return func() { _ = f.Close() }, nil
}

// exitCode maps a wait status to a shell-style exit code: 128+n for death by signal n.
func exitCode(status syscall.WaitStatus) int {
	if status.Signaled() {
		return 128 + int(status.Signal())
	}
	return status.ExitStatus()
}

// containerEnv is the complete environment of the container's processes.
func containerEnv(hostname, term string) []string {
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root",
		"HOSTNAME=" + hostname,
	}
	if term != "" {
		env = append(env, "TERM="+term)
	}
	return env
}

// initArgs encodes what PID 1 needs to know as arguments for the re-exec'd binary.
func initArgs(cfg config) []string {
	return append([]string{strconv.FormatBool(cfg.verbose), strconv.FormatBool(cfg.foreground), cfg.hostname, cfg.layersDir}, cfg.command...)
}

// forwarded lists the signals that are passed on, by the launcher to PID 1 and by PID 1 to the command.
var forwarded = []syscall.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM}

// notifyForwarded catches the forwarded signals. A signal we were told to ignore, for example by nohup, stays ignored.
func notifyForwarded() chan os.Signal {
	c := make(chan os.Signal, 16)
	for _, sig := range forwarded {
		if !signal.Ignored(sig) {
			signal.Notify(c, sig)
		}
	}
	return c
}

func forwardedSet() *unix.Sigset_t {
	var set unix.Sigset_t
	for _, sig := range forwarded {
		set.Val[0] |= 1 << (sig - 1) // all of them are below 32, so they fit the first word
	}
	return &set
}

// blockForwarded blocks the forwarded signals on the calling thread and returns a function that undoes it.
func blockForwarded() (restore func(), err error) {
	var old unix.Sigset_t
	if err := unix.PthreadSigmask(unix.SIG_BLOCK, forwardedSet(), &old); err != nil {
		return nil, err
	}
	return func() { _ = unix.PthreadSigmask(unix.SIG_SETMASK, &old, nil) }, nil
}

// inForeground reports whether our process group is the one the terminal sends Ctrl-C to.
func inForeground(tty int) bool {
	pgrp, err := unix.IoctlGetUint32(tty, unix.TIOCGPGRP)
	return err == nil && int(pgrp) == unix.Getpgrp()
}

// isTerminal reports whether fd is a terminal.
func isTerminal(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	return err == nil
}

// takeForeground makes our process group the terminal's foreground group again.
func takeForeground(tty int) {
	// A background process that touches the terminal settings is stopped by SIGTTOU unless it ignores it.
	signal.Ignore(syscall.SIGTTOU)
	_ = unix.IoctlSetPointerInt(tty, unix.TIOCSPGRP, unix.Getpgrp())
}
