// Package version exposes build information injected with -ldflags -X.
package version

import "fmt"

// Version and Commit are set at build time.
var (
	Version = "dev"
	Commit  = "unknown"
)

// String returns a human readable version string.
func String() string {
	return fmt.Sprintf("%s (commit %s)", Version, Commit)
}
