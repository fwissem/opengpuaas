package usage

import (
	"fmt"
	"strings"
	"time"
)

// The idle release: the params keys idleRelease (On or Off) and
// idleReleaseDelay, read live.
const (
	ParamIdleRelease      = "idleRelease"
	ParamIdleReleaseDelay = "idleReleaseDelay"
	DefaultReleaseDelay   = 48 * time.Hour
	MinReleaseDelay       = 2 * time.Minute
	MaxReleaseDelay       = 720 * time.Hour
	// MaxReleaseLead is the longest warning before a release.
	MaxReleaseLead = 24 * time.Hour

	releaseOn  = "On"
	releaseOff = "Off"
)

// Settings are the live idle settings.
type Settings struct {
	// Threshold is how long without activity flags a reservation idle.
	Threshold time.Duration
	// Release switches the release of idle reservations.
	Release bool
	// ReleaseDelay is how long without activity releases one.
	ReleaseDelay time.Duration
}

// DefaultSettings are the settings of an install that sets none: idle after
// 4h, released after 48h.
func DefaultSettings() Settings {
	return Settings{Threshold: DefaultThreshold, Release: true, ReleaseDelay: DefaultReleaseDelay}
}

// Delay is the effective release delay: never shorter than the threshold.
func (s Settings) Delay() time.Duration { return max(s.ReleaseDelay, s.Threshold) }

// Lead is how long before its release a reservation is warned: a day, or
// half the delay when that is shorter.
func (s Settings) Lead() time.Duration { return min(MaxReleaseLead, s.Delay()/2) }

// ParseRelease reads the idleRelease setting: empty is On (decision 25),
// else On or Off in any case.
func ParseRelease(s string) (bool, error) {
	switch v := strings.TrimSpace(s); {
	case v == "", strings.EqualFold(v, releaseOn):
		return true, nil
	case strings.EqualFold(v, releaseOff):
		return false, nil
	}
	return false, fmt.Errorf("%s is %q, want %s or %s", ParamIdleRelease, s, releaseOn, releaseOff)
}

// FormatRelease writes the idleRelease setting.
func FormatRelease(on bool) string {
	if on {
		return releaseOn
	}
	return releaseOff
}

// ParseReleaseDelay reads the idleReleaseDelay setting: empty is the
// default, else a Go duration from MinReleaseDelay to MaxReleaseDelay.
func ParseReleaseDelay(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return DefaultReleaseDelay, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < MinReleaseDelay || d > MaxReleaseDelay {
		return 0, fmt.Errorf("%s is %q, want a duration from %s to %s", ParamIdleReleaseDelay, s, MinReleaseDelay, MaxReleaseDelay)
	}
	return d, nil
}

// Candidate is what the idle release needs to know of a reservation beyond
// its figures.
type Candidate struct {
	// Exempt says why the reservation is not released for inactivity now
	// ("" when it may be): an active Lifetime, or a phase other than Reserved.
	Exempt string
	// ExpiresAt is its timed expiry; zero when it has none.
	ExpiresAt time.Time
	// ReleaseAt is the release date stored (zero: none) and PublishedAt when
	// it was first published.
	ReleaseAt, PublishedAt time.Time
}

// Decision is the idle release of a reservation.
type Decision struct {
	// ReleaseAt is the release date to publish; zero when none is scheduled.
	ReleaseAt time.Time
	// Release is true when the stored date has passed and still stands:
	// the reservation is released now.
	Release bool
	// Delay is the effective delay the date was computed with.
	Delay time.Duration
	// Why says why no release is scheduled; "" with one, or when the warning
	// time has not come.
	Why string
}

// Decide tells whether an idle reservation's release is scheduled, and
// when. Once the warning time (idle since + delay − lead) has passed, the
// date is the latest of idle since + the delay, the first publication + the
// lead (rounded up to the second) and the date already published: it only
// moves later, and the user always gets the lead as notice. The release
// itself happens only on the stored date as read (c.ReleaseAt), when this
// decision leaves it unchanged, it has passed, and the figures were sampled
// at or after it (older figures may miss activity since): never on a date it
// sets or moves. A stored date with no known first publication counts as
// first published now, so the lead is never skipped. Release off, an exempt reservation, unknown usage, activity, or a
// timed expiry at or before the date schedule nothing, and Why says which.
func (f Figures) Decide(s Settings, c Candidate, now time.Time) Decision {
	text := func(t time.Time) string { return t.UTC().Truncate(time.Second).Format(time.RFC3339) }
	state := f.State(s.Threshold, now)
	switch {
	case !s.Release:
		return Decision{Why: "the release of idle reservations is switched off"}
	case c.Exempt != "":
		return Decision{Why: c.Exempt}
	case state == StateUnknown:
		why := "the usage is unknown, and nothing is released while it cannot be measured"
		if !f.UnknownSince.IsZero() {
			why = "the usage is unknown since " + text(f.UnknownSince) + ", and nothing is released while it cannot be measured"
		}
		return Decision{Why: why}
	case state == StateActive && f.IdleSince.IsZero():
		return Decision{Why: "GPU activity at " + text(f.LastActivity)}
	case state == StateActive:
		return Decision{Why: "no GPU activity since " + text(f.IdleSince) + ", not yet idle for " + s.Threshold.String()}
	}
	delay, lead := s.Delay(), s.Lead()
	if c.ReleaseAt.IsZero() && now.Before(f.IdleSince.Add(delay-lead)) {
		return Decision{} // before the warning time
	}
	at := f.IdleSince.Add(delay).Truncate(time.Second)
	first := now
	if !c.ReleaseAt.IsZero() {
		at = latest(at, c.ReleaseAt.Truncate(time.Second))
		if !c.PublishedAt.IsZero() {
			first = c.PublishedAt
		}
	}
	at = latest(at, ceilSecond(first.Add(lead)))
	if !c.ExpiresAt.IsZero() && !c.ExpiresAt.After(at) {
		return Decision{Why: "it expires at " + text(c.ExpiresAt) + ", before the release for inactivity"}
	}
	release := !c.ReleaseAt.IsZero() && at.Equal(c.ReleaseAt) && !now.Before(at) && !f.SampledAt.Before(at)
	return Decision{ReleaseAt: at, Release: release, Delay: delay}
}

// ceilSecond rounds t up to the second.
func ceilSecond(t time.Time) time.Time {
	s := t.Truncate(time.Second)
	if s.Before(t) {
		return s.Add(time.Second)
	}
	return s
}
