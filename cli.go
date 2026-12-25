//go:build linux

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

// minPids is the smallest process limit we accept. Threads count too, and the Go runtime of the
// container's init crashes if it cannot start the handful it wants.
const minPids = 16

// minMemory is the smallest memory limit we accept. The container's init is a Go program and is
// charged to the same limit, so below this it dies before it can report what went wrong.
const minMemory = 4 << 20

// config describes one container run.
type config struct {
	layersDir string
	command   []string
	hostname  string
	limits    limits
	verbose   bool

	// foreground is not a flag. spawn sets it if we were started in the foreground of a terminal,
	// which the command then gets to control.
	foreground bool
}

// parseArgs parses the command line, without the program name.
// Errors and the usage text are written to output. It returns flag.ErrHelp for -h.
func parseArgs(args []string, output io.Writer) (config, error) {
	cfg := config{limits: defaultLimits()}
	def := cfg.limits

	fs := flag.NewFlagSet("container-from-scratch", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(output, "Usage: container-from-scratch [flags] <layers-dir> [cmd [args...]]")
		_, _ = fmt.Fprintln(output, "The default command is /bin/sh. Flags:")
		fs.PrintDefaults()
	}
	fs.Func("memory", fmt.Sprintf("memory limit in bytes or with a k, m or g suffix, 0 = unlimited (default %dm)", def.memoryBytes>>20),
		func(s string) (err error) {
			cfg.limits.memoryBytes, err = parseSize(s)
			return err
		})
	fs.Func("cpus", fmt.Sprintf("CPU limit in cores, 0 = unlimited (default %g)", float64(def.cpuPercent)/100),
		func(s string) (err error) {
			cfg.limits.cpuPercent, err = parseCPUs(s)
			return err
		})
	fs.IntVar(&cfg.limits.pids, "pids", def.pids, "limit on processes and threads, 0 = unlimited")
	fs.StringVar(&cfg.hostname, "hostname", "container", "hostname inside the container")
	fs.BoolVar(&cfg.verbose, "v", false, "print progress to stderr")

	// The flag package stops at the first non-flag, so flags of the
	// container's command are left alone.
	if err := fs.Parse(args); err != nil {
		return config{}, err // already reported by the flag package
	}

	err := func() error {
		switch {
		case cfg.limits.pids < 0:
			return errors.New("-pids must not be negative")
		case cfg.limits.pids > 0 && cfg.limits.pids < minPids:
			return fmt.Errorf("-pids must be 0 or at least %d, the container's init needs about 10 threads itself", minPids)
		case cfg.limits.memoryBytes > 0 && cfg.limits.memoryBytes < minMemory:
			return fmt.Errorf("-memory must be 0 or at least %dm, the container's init needs some itself", minMemory>>20)
		case cfg.hostname == "" || len(cfg.hostname) > 64: // the kernel's limit
			return errors.New("-hostname must be 1 to 64 bytes long")
		case fs.Arg(0) == "":
			return errors.New("missing <layers-dir>")
		}
		return nil
	}()
	if err != nil {
		_, _ = fmt.Fprintln(output, err)
		fs.Usage()
		return config{}, err
	}

	cfg.layersDir = fs.Arg(0)
	cfg.command = fs.Args()[1:]
	if len(cfg.command) == 0 {
		cfg.command = []string{"/bin/sh"}
	}
	return cfg, nil
}

// parseSize parses a byte count with an optional k, m or g suffix (powers of 1024).
func parseSize(s string) (int64, error) {
	digits, shift := strings.ToLower(s), 0
	for suffix, bits := range map[string]int{"k": 10, "m": 20, "g": 30} {
		if d, ok := strings.CutSuffix(digits, suffix); ok {
			digits, shift = d, bits
			break
		}
	}
	n, err := strconv.ParseUint(digits, 10, 63)
	if err != nil {
		return 0, errors.New("want a size such as 20m, 512k, 1g or a number of bytes")
	}
	if n > math.MaxInt64>>shift {
		return 0, errors.New("size is too large")
	}
	return int64(n) << shift, nil
}

// parseCPUs converts a number of cores into percent of one core: 0.1 is 10.
func parseCPUs(s string) (int, error) {
	cores, err := strconv.ParseFloat(s, 64)
	// The negated range check also rejects NaN.
	if err != nil || !(cores >= 0 && cores <= 10000) {
		return 0, errors.New("want a number of cores such as 0.1 or 2")
	}
	// Rounding this down to 0 would silently mean "unlimited".
	if cores > 0 && cores < 0.01 {
		return 0, errors.New("the smallest limit is 0.01 cores")
	}
	return int(math.Round(cores * 100)), nil
}
