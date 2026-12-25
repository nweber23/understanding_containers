//go:build linux

package main

import (
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
)

func TestInitArgsRoundTrip(t *testing.T) {
	want := config{verbose: true, foreground: true, hostname: "h", layersDir: "-dir with space", command: []string{"sh", "-c", "", "a b"}}
	got, err := parseInitArgs(initArgs(want))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("round trip = %+v, %v, want %+v", got, err, want)
	}
	if _, err := parseInitArgs([]string{"true", "false", "h", "dir"}); err == nil {
		t.Error("parseInitArgs accepted a missing command")
	}
}

func TestStartErrorCode(t *testing.T) {
	dir := t.TempDir()
	script := func(name, content string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Setenv("PATH", dir)

	for name, tt := range map[string]struct {
		command string
		want    int
	}{
		"not in PATH":         {"no-such-command", exitNotFound},
		"no such file":        {filepath.Join(dir, "missing"), exitNotFound},
		"missing interpreter": {script("badinterp", "#!/no/such/interpreter\n", 0755), exitNotFound},
		"directory":           {dir, exitNotExecutable},
		"not executable":      {script("plain", "x", 0644), exitNotExecutable},
		"unknown format":      {script("garbage", "x", 0755), exitNotExecutable},
	} {
		if _, err := startCommand([]string{tt.command}, false); err == nil {
			t.Errorf("%s: started", name)
		} else if got := startErrorCode(err); got != tt.want {
			t.Errorf("%s: code for %v = %d, want %d", name, err, got, tt.want)
		}
	}
	if got := startErrorCode(syscall.EAGAIN); got != exitSetupFailed {
		t.Errorf("code for EAGAIN = %d, want %d", got, exitSetupFailed)
	}
}

func TestRunInsideNamespaceRefusesOutsideContainer(t *testing.T) {
	if os.Getpid() == 1 {
		t.Skip("running as PID 1, which is exactly what the guard accepts")
	}
	if got := runInsideNamespace(initArgs(config{hostname: "h", layersDir: "d", command: []string{"sh"}})); got != exitSetupFailed {
		t.Errorf("exit code = %d, want %d", got, exitSetupFailed)
	}
}
