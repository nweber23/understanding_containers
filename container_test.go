//go:build linux

package main

import (
	"errors"
	"flag"
	"io"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestParseArgs(t *testing.T) {
	base := config{layersDir: "layers", command: []string{"/bin/sh"}, hostname: "container", limits: defaultLimits()}
	tests := []struct {
		args []string
		want func(*config)
	}{
		{[]string{"layers"}, func(*config) {}},
		{[]string{"layers", "ls", "-v", "-memory", "x"}, func(c *config) { c.command = []string{"ls", "-v", "-memory", "x"} }},
		{[]string{"-memory", "1g", "-cpus=1.5", "-pids", "0", "-hostname", "h", "-v", "layers"}, func(c *config) {
			c.limits = limits{memoryBytes: 1 << 30, cpuPercent: 150, pids: 0}
			c.hostname, c.verbose = "h", true
		}},
		{[]string{"--", "-odd"}, func(c *config) { c.layersDir = "-odd" }},
	}
	for _, tt := range tests {
		want := base
		tt.want(&want)
		got, err := parseArgs(tt.args, io.Discard)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("parseArgs(%q) = %+v, %v, want %+v", tt.args, got, err, want)
		}
	}
}

func TestParseArgsErrors(t *testing.T) {
	for _, args := range [][]string{
		{},
		{""},
		{"-v"},
		{"-nope", "layers"},
		{"-pids", "-1", "layers"},
		{"-pids", "x", "layers"},
		{"-pids", "15", "layers"},
		{"-memory", "lots", "layers"},
		{"-memory", "1m", "layers"},
		{"-cpus", "-1", "layers"},
		{"-hostname", "", "layers"},
		{"-hostname", strings.Repeat("a", 65), "layers"},
	} {
		var out strings.Builder
		if _, err := parseArgs(args, &out); err == nil {
			t.Errorf("parseArgs(%q) succeeded, want an error", args)
		}
		if !strings.Contains(out.String(), "Usage:") {
			t.Errorf("parseArgs(%q) printed no usage: %q", args, out.String())
		}
	}
	if _, err := parseArgs([]string{"-h"}, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("parseArgs(-h) = %v, want ErrHelp", err)
	}
}

func TestParseSize(t *testing.T) {
	good := map[string]int64{
		"0": 0, "4096": 4096, "512k": 512 << 10, "20m": 20 << 20, "20M": 20 << 20, "1g": 1 << 30,
		"9223372036854775807": 1<<63 - 1,
	}
	for in, want := range good {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v, want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "m", "-1", "-1m", "1.5g", "20mb", "20 m", "9223372036854775808", "9223372036854775807k"} {
		if got, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q) = %d, want an error", in, got)
		}
	}
}

func TestParseCPUs(t *testing.T) {
	for in, want := range map[string]int{"0": 0, "0.01": 1, "0.1": 10, "0.29": 29, "1": 100, "2.5": 250} {
		if got, err := parseCPUs(in); err != nil || got != want {
			t.Errorf("parseCPUs(%q) = %d, %v, want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "x", "-0.5", "0.001", "NaN", "Inf", "1e30"} {
		if got, err := parseCPUs(in); err == nil {
			t.Errorf("parseCPUs(%q) = %d, want an error", in, got)
		}
	}
}

func TestExitCode(t *testing.T) {
	// Linux wait status: exit code in bits 8-15, or the signal in bits 0-6 and a core dump flag in bit 7.
	for status, want := range map[syscall.WaitStatus]int{
		0:                                   0,
		7 << 8:                              7,
		255 << 8:                            255,
		syscall.WaitStatus(syscall.SIGKILL): 137,
		syscall.WaitStatus(syscall.SIGTERM): 143,
		syscall.WaitStatus(syscall.SIGSEGV) | 0x80: 139,
	} {
		if got := exitCode(status); got != want {
			t.Errorf("exitCode(%#x) = %d, want %d", uint32(status), got, want)
		}
	}
}

func TestContainerEnv(t *testing.T) {
	t.Setenv("SECRET", "leaked")
	env := containerEnv("box", "xterm")
	var names []string
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		names = append(names, name)
	}
	if want := []string{"PATH", "HOME", "HOSTNAME", "TERM"}; !slices.Equal(names, want) {
		t.Errorf("variables = %q, want %q", names, want)
	}
	if !slices.Contains(env, "HOSTNAME=box") || !slices.Contains(env, "TERM=xterm") {
		t.Errorf("env = %q", env)
	}
	if env := containerEnv("box", ""); len(env) != 3 {
		t.Errorf("env without a terminal = %q, want no TERM", env)
	}
}

func TestLockLayers(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockLayers(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockLayers(dir); err == nil {
		t.Error("second lock on the same directory succeeded")
	}
	unlock()
	unlock, err = lockLayers(dir)
	if err != nil {
		t.Fatalf("lock after unlock: %v", err)
	}
	unlock()
}
