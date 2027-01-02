package usage

import (
	"strings"
	"time"
)

// The params keys idleRelease and idleReleaseDelay of the release of idle
// reservations, which has no effect since 0.3: nothing is released for
// inactivity. The operator still writes both, the release always Off.
const (
	ParamIdleRelease      = "idleRelease"
	ParamIdleReleaseDelay = "idleReleaseDelay"
	DefaultReleaseDelay   = 48 * time.Hour
	MinReleaseDelay       = 2 * time.Minute
	MaxReleaseDelay       = 720 * time.Hour
	// MaxReleaseLead is the longest warning before pods are stopped.
	MaxReleaseLead = 24 * time.Hour

	// ReleaseOff is the value of idleRelease the operator writes.
	ReleaseOff = "Off"
)

// Settings are the live idle settings.
type Settings struct {
	// Threshold is how long without activity flags a reservation idle.
	Threshold time.Duration
}

// DefaultSettings are the settings of an install that sets none: idle after
// 4h.
func DefaultSettings() Settings { return Settings{Threshold: DefaultThreshold} }

// ReleaseAsked tells whether the idleRelease setting says On, which has no
// effect: the log and the Settings page say so.
func ReleaseAsked(s string) bool { return strings.EqualFold(strings.TrimSpace(s), "On") }
