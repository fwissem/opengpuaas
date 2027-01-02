//go:build journeys && linux

package portal

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Playwright starts Chromium in a separate session. Give each journey its
// own Linux subreaper, so even detached descendants are adopted here rather
// than by the test suite or the host. Keep the original CommandContext and
// WaitDelay. The caller still sets the restricted environment after this.
func configureJourneyCancel(cmd *exec.Cmd) {
	cmd.Path = "/proc/self/exe"
	cmd.Args = append([]string{cmd.Path, "-test.run=^TestJourneySupervisor$", "--", "journey-supervisor"}, cmd.Args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
}

func TestJourneySupervisor(t *testing.T) {
	if len(os.Args) < 5 || os.Args[2] != "--" || os.Args[3] != "journey-supervisor" {
		return
	}
	ctx, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM)
	defer stop()
	if _, err := os.ReadFile("/proc/thread-self/children"); err != nil {
		t.Fatal("cannot enumerate journey children")
	}
	const setChildSubreaper = 36 // PR_SET_CHILD_SUBREAPER in linux/prctl.h
	if _, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, setChildSubreaper, 1, 0, 0, 0, 0); errno != 0 {
		t.Fatal("cannot enable journey subreaper")
	}
	// Kill the direct child through its process handle. Once Wait returns,
	// every surviving branch has a direct child in this isolated supervisor.
	child := exec.CommandContext(ctx, os.Args[4], os.Args[5:]...)
	err := child.Run()
	if !reapJourneyChildren(time.Now().Add(5 * time.Second)) {
		t.Fatal("could not reap journey descendants")
	}
	if err != nil {
		t.Fatal("journey runner failed")
	}
}

// No other goroutine waits for children in this dedicated subprocess.
// A direct child that exits between enumeration and Kill stays a zombie,
// pinning its PID until the next Wait4. Never signal an unverified PID
// from a host-wide scan. Reparenting may expose another generation.
func reapJourneyChildren(deadline time.Time) bool {
	for time.Now().Before(deadline) {
		pid, err := syscall.Wait4(-1, nil, syscall.WNOHANG, nil)
		if errors.Is(err, syscall.ECHILD) {
			return true
		}
		if errors.Is(err, syscall.EINTR) || pid > 0 {
			continue
		}
		if err != nil {
			return false
		}
		paths, err := filepath.Glob("/proc/self/task/*/children")
		if err != nil {
			return false
		}
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				continue // A worker thread may have exited.
			}
			for _, field := range strings.Fields(string(data)) {
				child, err := strconv.Atoi(field)
				if err != nil || child <= 0 {
					return false
				}
				if err := syscall.Kill(child, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
					return false
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// The detached process stands in for a browser launched in its own session.
// It expires on its own even if the cancellation implementation regresses.
func TestJourneyDetachedChild(t *testing.T) {
	const marker = "journey-detach"
	if len(os.Args) >= 3 && os.Args[len(os.Args)-2] == marker {
		child := exec.Command("/bin/sleep", "30")
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			t.Fatal("cannot start detached child")
		}
		if err := os.WriteFile(os.Args[len(os.Args)-1], []byte(strconv.Itoa(child.Process.Pid)), 0600); err != nil {
			t.Fatal("cannot signal readiness")
		}
		if err := child.Wait(); err != nil {
			t.Fatal("child exited unexpectedly")
		}
		return
	}
	file := filepath.Join(t.TempDir(), "ready")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/proc/self/exe", "-test.run=^TestJourneyDetachedChild$", "--", marker, file)
	cmd.WaitDelay = 10 * time.Second
	configureJourneyCancel(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal("cannot start test runner")
	}
	var pid int
	for ctx.Err() == nil {
		data, err := os.ReadFile(file)
		if err == nil {
			pid, _ = strconv.Atoi(string(data))
			if pid > 0 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	err := cmd.Wait()
	if pid <= 0 || err == nil {
		t.Fatal("expected cancellation after the detached child started")
	}
	if !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		t.Error("detached child still present after cancellation")
	}
}
