//go:build journeys && unix && !linux

package portal

import (
	"os/exec"
	"syscall"
)

func configureJourneyCancel(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
