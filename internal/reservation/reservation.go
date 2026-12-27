// Package reservation holds the life of a reservation: the Timed durations of
// each service level, how a change of spec.duration moves the expiry
// (decision 20: a lower maximum applies to new requests and extensions only),
// and what an active Lifetime is. The controller, the portal and the operator
// read the same policy parameters through it.
package reservation

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The policy parameter keys of a level's Timed durations are these prefixes
// followed by the level, for example timedMaximum.gold.
const (
	DefaultKeyPrefix = "timedDefault."
	MaximumKeyPrefix = "timedMaximum."
)

// The minimum duration of a reservation (decision 66): the policy
// parameter minimumDuration, the same for every level. When absent it is
// DefaultMinimum; an explicit value is from 1s to MaxMinimumDuration and at
// most every level's maximum. gpureservation-policy refuses a request or
// extension below it, and the controller refuses such a request too.
const (
	ParamMinimumDuration   = "minimumDuration"
	DefaultMinimumDuration = 10 * time.Minute
	MaxMinimumDuration     = 24 * time.Hour
)

// DefaultMinimum is the minimum duration when none is set: the shorter of
// DefaultMinimumDuration and the smallest configured (positive) maximum, so
// a level with a maximum under 10m stays valid (gpureservation-policy's
// variable minimum computes the same).
func DefaultMinimum(maxima ...time.Duration) time.Duration {
	m := DefaultMinimumDuration
	for _, d := range maxima {
		if d > 0 && d < m {
			m = d
		}
	}
	return m
}

// Timed are a level's durations for Timed reservations; 0: not configured.
// Minimum is the minimum duration (ParamMinimumDuration), 0 for none.
type Timed struct{ Default, Maximum, Minimum time.Duration }

// Settings are the Timed durations by level.
type Settings struct{ Timed map[string]Timed }

// ParseSettings reads timedDefault.<level> and timedMaximum.<level> for each
// level. A missing key leaves that duration unconfigured (Admit refuses at a
// level without a maximum); an invalid value, or a default above the maximum,
// is an error naming the key: the caller keeps the last valid settings.
func ParseSettings(data map[string]string, levels []string) (Settings, error) {
	s := Settings{Timed: make(map[string]Timed, len(levels))}
	var errs []error
	read := func(key string) time.Duration {
		v, ok := data[key]
		if !ok {
			return 0
		}
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("%s is %q, want a positive duration such as 72h", key, v))
			return 0
		}
		return d
	}
	maxima := make([]time.Duration, 0, len(levels))
	for _, l := range levels {
		t := Timed{Default: read(DefaultKeyPrefix + l), Maximum: read(MaximumKeyPrefix + l)}
		if t.Default > 0 && t.Maximum > 0 && t.Default > t.Maximum {
			errs = append(errs, fmt.Errorf("%s%s is %s, above %s%s %s", DefaultKeyPrefix, l, Format(t.Default), MaximumKeyPrefix, l, Format(t.Maximum)))
		}
		s.Timed[l] = t
		maxima = append(maxima, t.Maximum)
	}
	// Only an explicit minimum is checked: the default is at most every maximum.
	minimum := DefaultMinimum(maxima...)
	if _, ok := data[ParamMinimumDuration]; ok {
		minimum = read(ParamMinimumDuration)
		if minimum > 0 && (minimum < time.Second || minimum > MaxMinimumDuration) {
			errs = append(errs, fmt.Errorf("%s is %s, want from 1s to %s", ParamMinimumDuration, Format(minimum), Format(MaxMinimumDuration)))
		}
		for _, l := range levels {
			if m := s.Timed[l].Maximum; m > 0 && minimum > m {
				errs = append(errs, fmt.Errorf("%s is %s, above %s%s %s", ParamMinimumDuration, Format(minimum), MaximumKeyPrefix, l, Format(m)))
			}
		}
	}
	for l, t := range s.Timed {
		t.Minimum = minimum
		s.Timed[l] = t
	}
	if err := errors.Join(errs...); err != nil {
		return Settings{}, err
	}
	return s, nil
}

// Admit is the create-time rule at a namespace's level: the level has a
// maximum, and the duration is positive and at most that maximum. The message
// says what to fix and names the level's default and maximum.
func (s Settings) Admit(level string, d *time.Duration) error {
	if level == "" {
		return errors.New("the namespace has no GPU service level: ask an administrator to set it")
	}
	t := s.Timed[level]
	if t.Maximum <= 0 {
		return fmt.Errorf("the Timed durations of level %s are not configured: ask an administrator", level)
	}
	// A level without a default (0) never shows "0s".
	proposes, def := "proposes "+Format(t.Default), "the default is "+Format(t.Default)
	if t.Default <= 0 {
		proposes, def = "has no default", "the default is not set"
	}
	if d == nil || *d <= 0 {
		return fmt.Errorf("a reservation needs a positive spec.duration: level %s %s, at most %s", level, proposes, Format(t.Maximum))
	}
	if *d < t.Minimum {
		return fmt.Errorf("spec.duration %s is below the minimum of %s: request at least %s", Format(*d), Format(t.Minimum), Format(t.Minimum))
	}
	if *d > t.Maximum {
		return fmt.Errorf("spec.duration %s exceeds the maximum of level %s (%s; %s): request at most %s in total",
			Format(*d), level, Format(t.Maximum), def, Format(t.Maximum))
	}
	return nil
}

// Change is what NextExpiry did.
type Change int

const (
	// None: the stored expiry stays.
	None Change = iota
	// First: the first expiry.
	First
	// Renewed: a renewal moved the expiry later.
	Renewed
	// Shortened: a shorter spec.duration moved the expiry earlier.
	Shortened
	// Deferred: a renewal is held (not renewable); the time returned is the
	// expiry it would give, not one to store.
	Deferred
	// Capped: a renewal asked for more than the longest duration allows and
	// the stored expiry is already at that bound or later: nothing moves.
	Capped
)

// NextExpiry is decision 20 for a Timed reservation created at created: prev
// is the stored expiry (nil before the first), spec its spec.duration, longest
// its level's maximum now. The result is the expiry to store, to the second
// (the precision the API stores):
//   - the first is created+spec, at most created+longest (when known);
//   - a shortening (created+spec before prev) applies, even above a lower
//     longest;
//   - a renewal (created+spec after prev) gives min(created+spec,
//     created+longest), Renewed when that is later than prev, Capped
//     otherwise; not renewable, it is Deferred; with no longest known
//     (0) there is no cap (the caller holds the renewal);
//   - a lower longest never moves prev earlier.
func NextExpiry(created time.Time, prev *time.Time, spec, longest time.Duration, renewable bool) (time.Time, Change) {
	want := created.Add(spec).Truncate(time.Second)
	bound := created.Add(longest).Truncate(time.Second)
	if prev == nil {
		if longest > 0 && want.After(bound) {
			return bound, First
		}
		return want, First
	}
	p := prev.Truncate(time.Second)
	switch {
	case want.Equal(p):
		return p, None
	case want.Before(p):
		return want, Shortened
	}
	next := want
	if longest > 0 && next.After(bound) {
		next = bound
	}
	switch {
	case !next.After(p):
		return p, Capped
	case !renewable:
		return next, Deferred
	}
	return next, Renewed
}

// Format writes a duration the way the parameters and the messages give it:
// 8h, 1h30m, 90s.
func Format(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// LifetimeActive tells whether a reservation is an active Lifetime: kind
// Lifetime, approved, and activated by the controller (condition Lifetime
// True). Only such a reservation never expires and is never released for
// idleness; a request not yet approved, refused or not yet activated is
// Timed in every respect.
func LifetimeActive(ga *v1alpha1.GPUReservation) bool {
	return ga != nil && ga.Spec.Kind == v1alpha1.KindLifetime &&
		ga.Spec.Approval != nil && ga.Spec.Approval.Decision == v1alpha1.DecisionApproved &&
		meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionLifetime)
}

// The reasons LifetimeRequestClosed gives.
const (
	ClosedIdleReleased = "released for inactivity"
	ClosedExpired      = "expired"
)

// LifetimeRequestClosed tells why a reservation takes no Lifetime decision
// and no activation any more (decisions 28 and 77): ClosedIdleReleased once
// it was released for inactivity, ClosedExpired once its Expired grace has
// ended (its deletion date has passed); "" otherwise, in the Expired grace
// too, where an approval still activates it. The controller closes a request
// not active with it (Lifetime=False/RequestClosed) and the portal refuses a
// decision on it: one rule for both.
func LifetimeRequestClosed(ga *v1alpha1.GPUReservation, now time.Time) string {
	st := &ga.Status
	switch {
	case IdleReleased(ga):
		return ClosedIdleReleased
	case st.Phase == v1alpha1.PhaseExpired && st.DeleteAfter != nil && !now.Before(st.DeleteAfter.Time):
		return ClosedExpired
	}
	return ""
}

// IdleReleased reports whether the reservation was released for
// inactivity: Expired True with reason IdleReleased. It stays so: a renewal
// does not undo it.
func IdleReleased(ga *v1alpha1.GPUReservation) bool {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionExpired)
	return c != nil && c.Status == metav1.ConditionTrue && c.Reason == v1alpha1.ReasonIdleReleased
}

// End is when a reservation stops holding its device, as card maintenance
// judges it (Part B): never (endless) for an active Lifetime or a
// reservation without a duration; its deletion date in the Expired grace;
// its expiry; before the first expiry is set, creation + spec.duration.
func End(ga *v1alpha1.GPUReservation) (end time.Time, endless bool) {
	st := &ga.Status
	switch {
	case LifetimeActive(ga):
		return time.Time{}, true
	case st.Phase == v1alpha1.PhaseExpired && st.DeleteAfter != nil:
		return st.DeleteAfter.Time, false
	case st.ExpiresAt != nil:
		return st.ExpiresAt.Time, false
	case ga.Spec.Duration != nil:
		return DurationAnchor(ga).Add(ga.Spec.Duration.Duration), false
	}
	return time.Time{}, true
}

// DurationAnchor is where the duration and the level maximum of ga count
// from: status.reservedAt when set (reservationDurationFrom Reserved,
// decision 85), else the creation. The controller and the portal use it
// alike, so a page states the end the controller sets.
func DurationAnchor(ga *v1alpha1.GPUReservation) time.Time {
	if at := ga.Status.ReservedAt; at != nil {
		return at.Time
	}
	return ga.CreationTimestamp.Time
}

// HoldsPast reports whether the reservation still holds its device after t
// (End): one that ends at t does not.
func HoldsPast(ga *v1alpha1.GPUReservation, t time.Time) bool {
	end, endless := End(ga)
	return endless || end.After(t)
}
