//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// reexecMarker distinguishes "I am the outer launcher" from "I am the re-exec'd copy running as PID 1 inside the new namespace"
const reexecMarker = "__namespace_init__"

func main() {
	if len(os.Args) > 1 && os.Args[1] == reexecMarker {
		if len(os.Args) < 4 {
			_, _ = fmt.Fprintln(os.Stderr, "Usage: <marker> <rootfs> <cmd> [args]")
			os.Exit(1)
		}
		runInsideNamespace(os.Args[2], os.Args[3:])
		return
	}
	if len(os.Args) < 2 {
		_, _ = fmt.Fprintln(os.Stderr, "Usage: container-from-scratch <rootfs> <cmd> [args]")
	}
	rootfs := os.Args[1]
	cmd := os.Args[2:]
	if len(cmd) == 0 {
		cmd = []string{"/bin/sh"}
	}
	spawn(rootfs, cmd)
}

// spawn re-executes this same binary via /proc/self/exe inside a fresh PID namespace.
// exec.Cmd + Cloneflags creates the child with clone(2), so the new process is born into the namespace rather than joining in later.
func spawn(rootfs string, args []string) {
	argv := append([]string{reexecMarker, rootfs}, args...)
	cmd := exec.Command("/proc/self/exe", argv...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWPID | syscall.CLONE_NEWNS | syscall.CLONE_NEWUTS | syscall.CLONE_NEWNET,
	}
	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "namespace child exited with error:", err)
		os.Exit(1)
	}
	cleanup, err := setupCgroup(cmd.Process.Pid)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "cgroup setup failed:", err)
		os.Exit(1)
	}
	if err := cmd.Wait(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "cgroup wait failed:", err)
		os.Exit(1)
	}
}
