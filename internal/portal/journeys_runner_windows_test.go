//go:build journeys && windows

package portal

import "os/exec"

// CommandContext kills the direct child on Windows.
func configureJourneyCancel(_ *exec.Cmd) {}
