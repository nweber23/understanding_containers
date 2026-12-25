//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEscapeOverlayPath(t *testing.T) {
	for in, want := range map[string]string{
		"/plain/path": "/plain/path",
		"/with space": "/with space",
		"/a,b":        `/a\,b`,
		"/a:b":        `/a\:b`,
		`/a\b`:        `/a\\b`,
		`/a\,b`:       `/a\\\,b`,
	} {
		if got := escapeOverlayPath(in); got != want {
			t.Errorf("escapeOverlayPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOverlayOptions(t *testing.T) {
	got, err := overlayOptions("/l:1/lower", "/l:1/upper", "/l:1/work")
	if err != nil {
		t.Fatal(err)
	}
	if want := `lowerdir=/l\:1/lower,upperdir=/l\:1/upper,workdir=/l\:1/work`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestOverlayOptionsTooLong(t *testing.T) {
	long := "/" + strings.Repeat("x", os.Getpagesize())
	if _, err := overlayOptions(long, "/upper", "/work"); err == nil {
		t.Error("options longer than a page were accepted")
	}
}

func TestCheckLower(t *testing.T) {
	lower := filepath.Join(t.TempDir(), "lower")
	wantHint := func(when string) {
		t.Helper()
		if err := checkLower(lower); err == nil || !strings.Contains(err.Error(), "scripts/setup-rootfs.sh") {
			t.Errorf("%s: got %v, want an error naming scripts/setup-rootfs.sh", when, err)
		}
	}

	wantHint("missing")
	if _, err := os.Stat(lower); !os.IsNotExist(err) {
		t.Error("checkLower created the missing directory")
	}
	if err := os.Mkdir(lower, 0755); err != nil {
		t.Fatal(err)
	}
	wantHint("empty")
	if err := os.Mkdir(filepath.Join(lower, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := checkLower(lower); err != nil {
		t.Errorf("populated: %v", err)
	}
}

func TestEnsureMountpoint(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "proc")
	for _, when := range []string{"missing", "existing"} {
		if err := ensureMountpoint(path); err != nil {
			t.Errorf("%s: %v", when, err)
		}
	}
	link := filepath.Join(dir, "dev")
	if err := os.Symlink("/dev", link); err != nil {
		t.Fatal(err)
	}
	if err := ensureMountpoint(link); err == nil {
		t.Error("a symlink was accepted as mountpoint")
	}
}
