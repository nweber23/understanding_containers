//go:build linux

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// setupRootfs gives the calling process, PID 1 in fresh namespaces, its own root filesystem built from layersRoot.
//
// /proc and /dev are mounted before pivot_root: the device nodes are bind mounts of the host's, and those are out of reach
// once the old root is detached.
func setupRootfs(layersRoot string) error {
	if err := makeMountsPrivate(); err != nil {
		return err
	}
	merged, err := mountOverlay(layersRoot)
	if err != nil {
		return err
	}
	if err := mountProc(merged); err != nil {
		return err
	}
	if err := mountDev(merged); err != nil {
		return err
	}
	return pivotRoot(merged)
}

// makeMountsPrivate stops mount events from propagating between this mount namespace and the host's.
// A new mount namespace is a copy, but systemd marks / as shared, so without this every mount below would also appear on the host.
func makeMountsPrivate() error {
	if err := unix.Mount("none", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("making mounts private: %w", err)
	}
	return nil
}

// mountOverlay combines layersRoot/lower with layersRoot/upper into layersRoot/merged and returns the absolute path of merged.
func mountOverlay(layersRoot string) (string, error) {
	root, err := filepath.Abs(layersRoot)
	if err != nil {
		return "", fmt.Errorf("resolving %s: %w", layersRoot, err)
	}
	lower := filepath.Join(root, "lower")
	upper := filepath.Join(root, "upper")
	work := filepath.Join(root, "work")
	merged := filepath.Join(root, "merged")

	if err := checkLower(lower); err != nil {
		return "", err
	}
	opts, err := overlayOptions(lower, upper, work)
	if err != nil {
		return "", err
	}
	for _, dir := range []string{upper, work, merged} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return "", fmt.Errorf("creating layer directory: %w", err)
		}
	}
	if err := unix.Mount("overlay", merged, "overlay", 0, opts); err != nil {
		return "", fmt.Errorf("mounting overlay on %s (dmesg may say why): %w", merged, err)
	}
	return merged, nil
}

// checkLower rejects a missing or empty base layer. Overlayfs would accept an empty one, and the only symptom would be a
// confusing "sh not found" much later.
func checkLower(lower string) error {
	const hint = "build it with scripts/setup-rootfs.sh"
	entries, err := os.ReadDir(lower)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("base layer %s does not exist: %s", lower, hint)
	}
	if err != nil {
		return fmt.Errorf("reading base layer: %w", err)
	}
	if len(entries) == 0 {
		return fmt.Errorf("base layer %s is empty: %s", lower, hint)
	}
	return nil
}

// overlayOptions builds the option string for an overlay mount.
func overlayOptions(lower, upper, work string) (string, error) {
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s",
		escapeOverlayPath(lower), escapeOverlayPath(upper), escapeOverlayPath(work))
	// mount(2) copies one page of options, NUL included, and silently cuts off the rest.
	if len(opts) >= os.Getpagesize() {
		return "", fmt.Errorf("overlay options are %d bytes, the kernel accepts %d: use a shorter layers path", len(opts), os.Getpagesize()-1)
	}
	return opts, nil
}

// escapeOverlayPath escapes the characters overlayfs treats as syntax: ',' separates options, ':' separates stacked lower
// directories and '\' is the escape character itself.
func escapeOverlayPath(path string) string {
	return strings.NewReplacer(`\`, `\\`, `,`, `\,`, `:`, `\:`).Replace(path)
}

// mountProc mounts a proc for the new PID namespace, so that ps sees the container's processes and not the host's.
func mountProc(root string) error {
	proc := filepath.Join(root, "proc")
	if err := ensureMountpoint(proc); err != nil {
		return err
	}
	const flags = unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC
	if err := unix.Mount("proc", proc, "proc", flags, ""); err != nil {
		return fmt.Errorf("mounting /proc: %w", err)
	}

	// These entries control the whole host, not just this container: a write to sysrq-trigger can reboot the machine. The
	// container runs as real root, so file permissions do not stop it. Read-only mounts prevent accidents, but not an
	// attacker, who still has CAP_SYS_ADMIN and can unmount them.
	for _, name := range []string{"sys", "sysrq-trigger", "irq", "bus", "fs"} {
		path := filepath.Join(proc, name)
		err := unix.Mount(path, path, "", unix.MS_BIND, "")
		if errors.Is(err, unix.ENOENT) {
			continue // depends on the kernel configuration
		}
		if err != nil {
			return fmt.Errorf("bind mounting /proc/%s: %w", name, err)
		}
		// The kernel ignores MS_RDONLY while creating a bind mount, so it takes a second call.
		if err := unix.Mount("", path, "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY|flags, ""); err != nil {
			return fmt.Errorf("making /proc/%s read-only: %w", name, err)
		}
	}
	return nil
}

// mountDev mounts a small tmpfs on /dev holding only the devices ordinary programs expect. They are bind mounts of the
// host's nodes, so no disks or other hardware show up in the container.
func mountDev(root string) error {
	dev := filepath.Join(root, "dev")
	if err := ensureMountpoint(dev); err != nil {
		return err
	}
	if err := unix.Mount("tmpfs", dev, "tmpfs", unix.MS_NOSUID|unix.MS_NOEXEC, "mode=755,size=64k"); err != nil {
		return fmt.Errorf("mounting /dev: %w", err)
	}

	for _, name := range []string{"null", "zero", "full", "random", "urandom", "tty"} {
		source, target := filepath.Join("/dev", name), filepath.Join(dev, name)
		if _, err := os.Stat(source); errors.Is(err, fs.ErrNotExist) {
			continue // the host lacks it
		}
		// Binding a file needs an existing file to cover.
		if err := os.WriteFile(target, nil, 0644); err != nil {
			return fmt.Errorf("creating mountpoint for /dev/%s: %w", name, err)
		}
		if err := unix.Mount(source, target, "", unix.MS_BIND, ""); err != nil {
			return fmt.Errorf("bind mounting /dev/%s: %w", name, err)
		}
		// These are the host's own nodes, so a chmod in here would change the host's /dev/null. Read-only stops
		// that. It covers the node's metadata only, reading from and writing to the device still works.
		const flags = unix.MS_REMOUNT | unix.MS_BIND | unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NOEXEC
		if err := unix.Mount("", target, "", flags, ""); err != nil {
			return fmt.Errorf("making /dev/%s read-only: %w", name, err)
		}
	}

	for name, target := range map[string]string{
		"fd":     "/proc/self/fd",
		"stdin":  "/proc/self/fd/0",
		"stdout": "/proc/self/fd/1",
		"stderr": "/proc/self/fd/2",
	} {
		if err := os.Symlink(target, filepath.Join(dev, name)); err != nil {
			return fmt.Errorf("linking /dev/%s: %w", name, err)
		}
	}
	return nil
}

// ensureMountpoint creates path if it is missing. It refuses a symlink: before pivot_root an absolute link in the base layer
// still resolves against the host's root, so the mount would land outside the container.
func ensureMountpoint(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.Mkdir(path, 0755); err != nil {
			return fmt.Errorf("creating mountpoint: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking mountpoint: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("mountpoint %s is not a directory", path)
	}
	return nil
}

// pivotRoot makes newRoot the process's root filesystem and unmounts the old root, so nothing outside newRoot is reachable anymore.
// newRoot must be a mount point. The overlay already is one, so the usual bind mount of newRoot onto itself is not needed.
func pivotRoot(newRoot string) error {
	const oldRoot = "/.pivot_root_old"
	putOld := filepath.Join(newRoot, oldRoot)
	if err := os.MkdirAll(putOld, 0700); err != nil {
		return fmt.Errorf("creating old root dir: %w", err)
	}
	if err := unix.PivotRoot(newRoot, putOld); err != nil {
		return fmt.Errorf("pivot_root: %w", err)
	}
	if err := unix.Chdir("/"); err != nil {
		return fmt.Errorf("chdir to /: %w", err)
	}
	// MNT_DETACH, because this process's own binary still keeps the old root busy.
	if err := unix.Unmount(oldRoot, unix.MNT_DETACH); err != nil {
		return fmt.Errorf("unmounting old root: %w", err)
	}
	// Remove, not RemoveAll: if the host were somehow still mounted here, this fails instead of deleting it.
	if err := os.Remove(oldRoot); err != nil {
		return fmt.Errorf("removing old root dir: %w", err)
	}
	return nil
}
