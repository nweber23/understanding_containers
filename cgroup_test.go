//go:build linux

package main

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeDir returns a temp directory with the given files, standing in for a
// cgroup. It has none of the kernel's behaviour, only the file names.
func fakeDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func readControl(t *testing.T, dir, file string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestLimitsValidate(t *testing.T) {
	for _, tc := range []struct {
		name string
		l    limits
		ok   bool
	}{
		{"defaults", defaultLimits(), true},
		{"unlimited", limits{}, true},
		{"smallest cpu", limits{cpuPercent: 1}, true},
		{"negative memory", limits{memoryBytes: -1}, false},
		{"negative cpu", limits{cpuPercent: -1}, false},
		{"negative pids", limits{pids: -1}, false},
		{"memory below one page", limits{memoryBytes: 100}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.l.validate(); (err == nil) != tc.ok {
				t.Errorf("validate() = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

func TestApply(t *testing.T) {
	const untouched = "untouched"
	for _, tc := range []struct {
		name                    string
		l                       limits
		memory, swap, cpu, pids string
	}{
		{"defaults", defaultLimits(), "20971520", "0", "10000 100000", "64"},
		{"unlimited keeps swap", limits{}, "max", untouched, "max 100000", "max"},
		{"kernel minimum cpu quota", limits{cpuPercent: 1}, "max", untouched, "1000 100000", "max"},
		{"two and a half cores", limits{cpuPercent: 250}, "max", untouched, "250000 100000", "max"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := fakeDir(t, map[string]string{"memory.max": "", "cpu.max": "", "pids.max": "", "memory.swap.max": ""})
			if tc.swap == untouched {
				if err := os.WriteFile(filepath.Join(dir, "memory.swap.max"), []byte(untouched), 0644); err != nil {
					t.Fatal(err)
				}
			}
			if err := (&cgroup{path: dir}).apply(tc.l); err != nil {
				t.Fatal(err)
			}
			for file, want := range map[string]string{
				"memory.max": tc.memory, "memory.swap.max": tc.swap, "cpu.max": tc.cpu, "pids.max": tc.pids,
			} {
				if got := readControl(t, dir, file); got != want {
					t.Errorf("%s = %q, want %q", file, got, want)
				}
			}
		})
	}
}

func TestApplyMissingFiles(t *testing.T) {
	dir := fakeDir(t, map[string]string{"memory.max": "", "cpu.max": "", "pids.max": ""})
	if err := (&cgroup{path: dir}).apply(defaultLimits()); err != nil {
		t.Errorf("missing memory.swap.max should be tolerated, got %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "pids.max")); err != nil {
		t.Fatal(err)
	}
	if err := (&cgroup{path: dir}).apply(defaultLimits()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing pids.max: got %v, want ErrNotExist", err)
	}
}

func TestEnableControllers(t *testing.T) {
	const all = "cpuset cpu io memory pids"
	for _, tc := range []struct {
		name, available, enabled, want string
	}{
		{"none enabled", all, "", "+cpu +memory +pids"},
		{"only the missing ones", all, "cpu", "+memory +pids"},
		{"cpuset is not cpu", all, "cpuset", "+cpu +memory +pids"},
		{"nothing missing, nothing written", all, "cpu memory pids", "cpu memory pids"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := fakeDir(t, map[string]string{"cgroup.controllers": tc.available, "cgroup.subtree_control": tc.enabled})
			if err := enableControllers(root); err != nil {
				t.Fatal(err)
			}
			if got := readControl(t, root, "cgroup.subtree_control"); got != tc.want {
				t.Errorf("subtree_control = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEnableControllersErrors(t *testing.T) {
	err := enableControllers(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "not a cgroup v2 mount") {
		t.Errorf("plain directory: got %v", err)
	}
	root := fakeDir(t, map[string]string{"cgroup.controllers": "cpu pids", "cgroup.subtree_control": ""})
	err = enableControllers(root)
	if err == nil || !strings.Contains(err.Error(), "memory controller is not available") {
		t.Errorf("no memory controller: got %v", err)
	}
}

func TestNewCgroupErrors(t *testing.T) {
	root := fakeDir(t, map[string]string{"cgroup.controllers": "cpu memory pids", "cgroup.subtree_control": "cpu memory pids"})

	for _, name := range []string{"", ".", "..", "a/b"} {
		if _, err := newCgroup(root, name, defaultLimits()); err == nil {
			t.Errorf("name %q was accepted", name)
		}
	}

	// No kernel fills the new directory here, so applying the limits fails.
	if _, err := newCgroup(root, "broken", defaultLimits()); err == nil {
		t.Error("expected an error without control files")
	}
	if _, err := os.Stat(filepath.Join(root, "broken")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("cgroup left behind after error: %v", err)
	}

	// A cgroup that belongs to someone else must survive the collision.
	taken := filepath.Join(root, "taken")
	if err := os.Mkdir(taken, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := newCgroup(root, "taken", defaultLimits()); !errors.Is(err, fs.ErrExist) {
		t.Errorf("name collision: got %v, want ErrExist", err)
	}
	if _, err := os.Stat(taken); err != nil {
		t.Errorf("existing cgroup was removed: %v", err)
	}
}

// TestRealCgroup checks what a temp directory cannot: that the kernel accepts
// our values, that a child can be born in the cgroup, and that destroy kills it.
func TestRealCgroup(t *testing.T) {
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err != nil {
		t.Skipf("no cgroup v2 at %s: %v", cgroupRoot, err)
	}
	const wOK = 2 // W_OK from access(2)
	if err := syscall.Access(cgroupRoot, wOK); err != nil {
		t.Skipf("%s is not writable: %v", cgroupRoot, err)
	}

	name := "cfs-test-" + strconv.Itoa(os.Getpid())
	for i, l := range []limits{{}, {cpuPercent: 1}} {
		c, err := newCgroup(cgroupRoot, name+"-"+strconv.Itoa(i), l)
		if err != nil {
			t.Fatalf("%+v: %v", l, err)
		}
		if err := c.destroy(); err != nil {
			t.Fatalf("%+v: %v", l, err)
		}
	}

	c, err := newCgroup(cgroupRoot, name, defaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.destroy() })
	for file, want := range map[string]string{"memory.max": "20971520", "cpu.max": "10000 100000", "pids.max": "64"} {
		if got := readControl(t, c.path, file); got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}

	// Tolerating a missing memory.swap.max depends on this exact error.
	if err := writeControl(filepath.Join(c.path, "memory.no-such-file"), "0"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("writing a missing control file: got %v, want ErrNotExist", err)
	}

	dir, err := c.open()
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	// The shell forks, so there is also a grandchild that nobody waits for.
	cmd := exec.Command("/bin/sh", "-c", "sleep 60 & wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(dir.Fd())}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	procs := strings.Fields(readControl(t, c.path, "cgroup.procs"))
	if !slices.Contains(procs, strconv.Itoa(cmd.Process.Pid)) {
		t.Errorf("cgroup.procs = %v, want it to contain %d", procs, cmd.Process.Pid)
	}

	start := time.Now()
	if err := c.destroy(); err != nil {
		t.Fatal(err)
	}
	t.Logf("destroy took %v", time.Since(start))
	_ = cmd.Wait()
	if ws := cmd.ProcessState.Sys().(syscall.WaitStatus); !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Errorf("child ended with %v, want SIGKILL", cmd.ProcessState)
	}
	if _, err := os.Stat(c.path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("cgroup still there: %v", err)
	}
	if err := c.destroy(); err != nil {
		t.Errorf("second destroy: %v", err)
	}
}
