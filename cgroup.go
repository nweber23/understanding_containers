//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

const (
	cgroupPath       = "/sys/fs/cgroup/container-from-scratch"
	memoryLimitBytes = "20971520"
	cpuMax           = "10000 100000"
	pidsMax          = "64"
)

// setupCgroup creates a fresh cgroup caps its memory and CPU, and moves PID into it.
func setupCgroup(pid int) (cleanup func(), err error) {
	if err := os.MkdirAll(cgroupPath, 0755); err != nil {
		return nil, fmt.Errorf("creating group: %w", err)
	}
	cleanup = func() { _ = os.Remove(cgroupPath) }

	if err := os.WriteFile(filepath.Join(cgroupPath, "memory.max"), []byte(memoryLimitBytes), 0644); err != nil {
		return cleanup, fmt.Errorf("setting memory limit: %w", err)
	}

	if err := os.WriteFile(filepath.Join(cgroupPath, "memory.swap.max"), []byte("0"), 0644); err != nil {
		return cleanup, fmt.Errorf("setting memory swap: %w", err)
	}

	if err := os.WriteFile(filepath.Join(cgroupPath, "cpu.max"), []byte(cpuMax), 0644); err != nil {
		return cleanup, fmt.Errorf("setting cpu max: %w", err)
	}

	if err := os.WriteFile(filepath.Join(cgroupPath, "pids.max"), []byte(pidsMax), 0644); err != nil {
		return cleanup, fmt.Errorf("setting pids max: %w", err)
	}

	if err := os.WriteFile(filepath.Join(cgroupPath, "cgroup.procs"), []byte(strconv.Itoa(pid)), 0644); err != nil {
		return cleanup, fmt.Errorf("setting cgroup.procs: %w", err)
	}
	return cleanup, nil
}
