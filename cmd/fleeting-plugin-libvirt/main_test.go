package main

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestSIGQUITIgnoredAtStart(t *testing.T) {
	t.Cleanup(func() { signal.Reset(syscall.SIGQUIT) })
	if !signal.Ignored(syscall.SIGQUIT) {
		t.Fatal("SIGQUIT is not ignored")
	}
}

// A timer runs reap unattended, so only the exit status shows that it failed.
// main exits, hence the child process.
func TestReapExitStatusShowsFailure(t *testing.T) {
	const uriEnv = "FLEETING_LIBVIRT_TEST_REAP_URI"
	if uri := os.Getenv(uriEnv); uri != "" {
		os.Args = []string{"fleeting-plugin-libvirt", "reap", "-uri", uri}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), uriEnv+"=qemu+unix:///system?socket="+filepath.Join(t.TempDir(), "none"))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	var exit *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("reap without a libvirtd: %v, want exit status 1", err)
	}
	if !strings.Contains(stderr.String(), "connecting to qemu+unix:///system") {
		t.Fatalf("stderr %q does not say what failed", stderr.String())
	}
}
