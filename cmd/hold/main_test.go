package main

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestHoldReturnsWhenStopped: hold blocks until its context ends, then
// returns at once, logging one line at start and one at stop.
func TestHoldReturnsWhenStopped(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var out strings.Builder
	done := make(chan struct{})
	go func() { hold(ctx, &out); close(done) }()
	select {
	case <-done:
		t.Fatal("hold returned before it was stopped")
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("hold did not return within a second of being stopped")
	}
	if lines := strings.Split(strings.TrimSpace(out.String()), "\n"); len(lines) != 2 {
		t.Fatalf("want one line at start and one at stop, got %q", out.String())
	}
}

// TestHoldExitsZeroOnSIGTERM runs the binary's main in a child process and
// stops it with SIGTERM, as the kubelet does: it must exit 0 within a second.
func TestHoldExitsZeroOnSIGTERM(t *testing.T) {
	if os.Getenv("HOLD_TEST_CHILD") == "1" {
		main()
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM cannot be sent to a process on Windows")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHoldExitsZeroOnSIGTERM$")
	cmd.Env = append(os.Environ(), "HOLD_TEST_CHILD=1")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The start line is written once the signal handler is in place.
	if _, err := bufio.NewReader(stderr).ReadString('\n'); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("no start line: %v", err)
	}
	// Wait must not run before every read of the pipe is done.
	go func() { _, _ = io.Copy(io.Discard, stderr) }()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("want exit 0 on SIGTERM, got %v", err)
		}
	case <-time.After(time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("did not exit within a second of SIGTERM")
	}
}
