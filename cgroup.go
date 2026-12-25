//go:build linux

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// cgroupRoot is where the cgroup v2 hierarchy is normally mounted.
const cgroupRoot = "/sys/fs/cgroup"

// cpuPeriodUsec is the window over which the CPU quota is counted. The kernel
// rejects quotas below 1000us. With a 100ms period the smallest limit we can
// express, 1 percent, is exactly 1000us, so every positive percentage is valid.
const cpuPeriodUsec = 100_000

// destroyTimeout bounds how long destroy waits for killed processes to exit.
const destroyTimeout = 2 * time.Second

// limits caps what a container may use. Zero in any field means unlimited.
type limits struct {
	memoryBytes int64
	cpuPercent  int // 100 is one full core
	pids        int
}

func defaultLimits() limits {
	return limits{memoryBytes: 20 << 20, cpuPercent: 10, pids: 64}
}

func (l limits) validate() error {
	if l.memoryBytes < 0 || l.cpuPercent < 0 || l.pids < 0 {
		return fmt.Errorf("limits must not be negative (memory %d, cpu %d%%, pids %d)", l.memoryBytes, l.cpuPercent, l.pids)
	}
	// The kernel rounds memory.max down to whole pages, so anything smaller
	// becomes 0 and the container is OOM-killed before it can start.
	if page := int64(os.Getpagesize()); l.memoryBytes > 0 && l.memoryBytes < page {
		return fmt.Errorf("memory limit of %d bytes is smaller than one page (%d bytes)", l.memoryBytes, page)
	}
	return nil
}

// cgroup is one directory in the cgroup v2 filesystem. Making the directory
// creates the group, and the files the kernel puts in it are its settings.
type cgroup struct {
	path string
}

// newCgroup creates the cgroup root/name and applies l to it. The name must be
// unique per container. On error nothing is left behind.
func newCgroup(root, name string, l limits) (*cgroup, error) {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return nil, fmt.Errorf("invalid cgroup name %q", name)
	}
	if err := l.validate(); err != nil {
		return nil, err
	}
	if err := enableControllers(root); err != nil {
		return nil, err
	}

	c := &cgroup{path: filepath.Join(root, name)}
	// Mkdir and not MkdirAll: if the name is taken we must fail instead of
	// sharing, and later deleting, another container's cgroup.
	if err := os.Mkdir(c.path, 0755); err != nil {
		return nil, fmt.Errorf("creating cgroup: %w", err)
	}
	if err := c.apply(l); err != nil {
		return nil, errors.Join(err, c.destroy())
	}
	return c, nil
}

// enableControllers makes sure children of root get the cpu, memory and pids
// files. A cgroup only has a controller's files if its parent lists that
// controller in cgroup.subtree_control.
func enableControllers(root string) error {
	// cgroup.controllers exists in every v2 cgroup and nowhere in v1.
	available, err := os.ReadFile(filepath.Join(root, "cgroup.controllers"))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s is not a cgroup v2 mount: boot with systemd.unified_cgroup_hierarchy=1 or mount cgroup2 there", root)
	}
	if err != nil {
		return fmt.Errorf("reading available controllers: %w", err)
	}
	control := filepath.Join(root, "cgroup.subtree_control")
	enabled, err := os.ReadFile(control)
	if err != nil {
		return fmt.Errorf("reading enabled controllers: %w", err)
	}

	// Only ask for what is missing, so that no write access to the parent's
	// settings is needed when the init system has already enabled everything.
	var missing []string
	for _, name := range []string{"cpu", "memory", "pids"} {
		if slices.Contains(strings.Fields(string(enabled)), name) {
			continue
		}
		if !slices.Contains(strings.Fields(string(available)), name) {
			return fmt.Errorf("the %s controller is not available in %s: it may be disabled on the kernel command line, in use by cgroup v1, or not delegated by the parent cgroup", name, root)
		}
		missing = append(missing, "+"+name)
	}
	if len(missing) == 0 {
		return nil
	}

	request := strings.Join(missing, " ")
	err = writeControl(control, request)
	switch {
	case errors.Is(err, syscall.EBUSY):
		// Except in the real root, a cgroup may hold processes or hand out
		// controllers to children, not both.
		return fmt.Errorf("enabling controllers %q: processes live directly in %s, move them to a child cgroup first: %w", request, root, err)
	case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.EROFS):
		return fmt.Errorf("enabling controllers %q: run as root with a writable cgroup mount: %w", request, err)
	case err != nil:
		return fmt.Errorf("enabling controllers %q: %w", request, err)
	}
	return nil
}

// apply writes the limits into the cgroup's control files.
func (c *cgroup) apply(l limits) error {
	cpuQuota := "max"
	if l.cpuPercent > 0 {
		cpuQuota = strconv.FormatInt(int64(l.cpuPercent)*cpuPeriodUsec/100, 10)
	}
	settings := []struct{ file, value string }{
		{"memory.max", maxOr(l.memoryBytes)},
		{"cpu.max", fmt.Sprintf("%s %d", cpuQuota, cpuPeriodUsec)},
		{"pids.max", maxOr(int64(l.pids))},
	}
	for _, s := range settings {
		if err := writeControl(filepath.Join(c.path, s.file), s.value); err != nil {
			return fmt.Errorf("setting %s to %q: %w", s.file, s.value, err)
		}
	}

	// memory.max does not count swap, so without this a container at its limit
	// would be swapped out instead of stopped. Kernels without swap accounting
	// do not have the file, and there is nothing to limit then.
	if l.memoryBytes > 0 {
		err := writeControl(filepath.Join(c.path, "memory.swap.max"), "0")
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("disabling swap: %w", err)
		}
	}
	return nil
}

// open returns a descriptor for the cgroup directory. clone3 takes it with
// CLONE_INTO_CGROUP, so that the child is born inside the cgroup and never runs
// without limits.
func (c *cgroup) open() (*os.File, error) {
	return os.Open(c.path)
}

// destroy kills whatever is still in the cgroup and removes it. Calling it on an
// empty or already removed cgroup is fine.
func (c *cgroup) destroy() error {
	// cgroup.kill (Linux 5.14) sends SIGKILL to every member at once, so a
	// process cannot escape by forking while we work through a list of PIDs.
	// Failure only matters if the cgroup then turns out not to be removable.
	killErr := writeControl(filepath.Join(c.path, "cgroup.kill"), "1")

	// The killed processes exit in their own time, and until then rmdir reports
	// EBUSY. The control files need no deleting: they go with the directory.
	deadline := time.Now().Add(destroyTimeout)
	for {
		err := os.Remove(c.path)
		if err == nil || errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if !errors.Is(err, syscall.EBUSY) || time.Now().After(deadline) {
			return errors.Join(fmt.Errorf("removing cgroup: %w", err), killErr)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// maxOr formats a limit, using the kernel's word for "no limit" when it is 0.
func maxOr(n int64) string {
	if n == 0 {
		return "max"
	}
	return strconv.FormatInt(n, 10)
}

// writeControl writes to an existing control file. os.WriteFile is unsuitable
// because it passes O_CREAT, and the cgroup filesystem then answers EACCES for a
// file it does not have, where we need to see ENOENT.
func writeControl(path, value string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(value)
	return errors.Join(err, f.Close())
}
