//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"

	"golang.org/x/sys/unix"
)

// runInsideNamespace is the code that runs AS PID 1 of the new namespace, after clone() but before we hand off to the real target program.
func runInsideNamespace(layersRoot string, args []string) {
	fmt.Printf("[pid namespace] my pid in here: %d (should be 1)\n", unix.Getpid())

	if err := makeMountsPrivate(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "mount setup failed", err)
		os.Exit(1)
	}

	if err := unix.Sethostname([]byte("container")); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "set hostname failed:", err)
		os.Exit(1)
	}

	merged, err := mountOverlay(layersRoot)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "overlay mount failed:", err)
		os.Exit(1)
	}

	if err := pivotRoot(merged); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "pivot root failed:", err)
		os.Exit(1)
	}

	if err := mountProc(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "mount failed:", err)
		os.Exit(1)
	}

	fmt.Printf("[rootfs] pivoted into %s, about to run %v\n", merged, args)

	runAsInit(args)
}

// runAsInit starts the target command as a child instead of exec'ing
// directly into it, so this process stays PID 1 and can reap zombies.
// Any process that gets orphaned and reparented to PID 1 must be
// wait()'d or it lingers forever as a <defunct> entry.
func runAsInit(args []string) {
	child := exec.Command(args[0], args[1:]...)
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := child.Start(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "starting", args, "failed:", err)
		os.Exit(1)
	}
	mainPid := child.Process.Pid

	exitCode := 0
	for {
		var ws unix.WaitStatus
		pid, err := unix.Wait4(-1, &ws, 0, nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			break // ECHILD: no children left to reap
		}
		if pid == mainPid {
			exitCode = ws.ExitStatus()
		}
	}
	os.Exit(exitCode)
}
