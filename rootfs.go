//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func makeMountsPrivate() error {
	return unix.Mount("none", "/", "", unix.MS_REC|unix.MS_PRIVATE, "")
}

func mountProc() error {
	return unix.Mount("proc", "/proc", "proc", 0, "")
}

// mountOverlay combines layersRoot/lower with layersRoot/upper into layersRoot/merged.
func mountOverlay(layersRoot string) (string, error) {
	lower := filepath.Join(layersRoot, "lower")
	upper := filepath.Join(layersRoot, "upper")
	work := filepath.Join(layersRoot, "work")
	merged := filepath.Join(layersRoot, "merged")

	for _, dir := range []string{lower, upper, work, merged} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return "", fmt.Errorf("creating %s: %w", dir, err)
		}
	}

	absLower, err := filepath.Abs(lower)
	if err != nil {
		return "", err
	}
	absUpper, err := filepath.Abs(upper)
	if err != nil {
		return "", err
	}
	absWork, err := filepath.Abs(work)
	if err != nil {
		return "", err
	}
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", absLower, absUpper, absWork)
	if err := unix.Mount("overlay", merged, "overlay", 0, opts); err != nil {
		return "", fmt.Errorf("mounting overlay: %w", err)
	}
	return merged, nil
}

// pivotRoot makes newRoot the process's root filesystem and unmounts the old root, so nothing outside newRoot is reachable anymore
func pivotRoot(newRoot string) error {
	if err := unix.Mount(newRoot, newRoot, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		return fmt.Errorf("bind-mounting new root: %w", err)
	}
	oldRootDir := filepath.Join(newRoot, ".pivot_root_old")
	if err := os.MkdirAll(oldRootDir, 0700); err != nil {
		return fmt.Errorf("creating old root dir: %w", err)
	}
	if err := unix.PivotRoot(newRoot, oldRootDir); err != nil {
		return fmt.Errorf("pivot-root: %w", err)
	}
	if err := unix.Chdir("/"); err != nil {
		return fmt.Errorf("chdir to /: %w", err)
	}
	oldRootInNewRoot := "/.pivot_root_old"
	if err := unix.Unmount(oldRootInNewRoot, unix.MNT_DETACH); err != nil {
		return fmt.Errorf("unmounting old root: %w", err)
	}
	return os.RemoveAll(oldRootInNewRoot)
}
