package reservation

import (
	"fmt"
	"strconv"
	"time"
)

// The stock of reservations (F3): a namespace may hold at most
// ReservationsPerNamespace GPUReservations, 0 no limit; a reservation
// refused for good at admission (OverCreationLimit, OverStock) is deleted
// RefusedReservationTTL after its refusal. Policy parameter keys the
// controller reads live; absent means the default.
const (
	ParamReservationsPerNamespace   = "reservationsPerNamespace"
	DefaultReservationsPerNamespace = 100
	MaxReservationsPerNamespace     = 10000

	ParamRefusedReservationTTL   = "refusedReservationTTL"
	DefaultRefusedReservationTTL = 15 * time.Minute
	MinRefusedReservationTTL     = time.Minute
	MaxRefusedReservationTTL     = 168 * time.Hour
)

// ParseReservationsPerNamespace reads reservationsPerNamespace: empty is the
// default; else a number from 0 (no limit) to MaxReservationsPerNamespace.
func ParseReservationsPerNamespace(v string) (int, error) {
	if v == "" {
		return DefaultReservationsPerNamespace, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > MaxReservationsPerNamespace {
		return 0, fmt.Errorf("%s is %q, want a number from 0 (no limit) to %d", ParamReservationsPerNamespace, v, MaxReservationsPerNamespace)
	}
	return n, nil
}

// ParseRefusedReservationTTL reads refusedReservationTTL: empty is the
// default; else a duration from MinRefusedReservationTTL to
// MaxRefusedReservationTTL. There is no "off": a refused reservation that is
// never deleted is the unbounded stock this bounds.
func ParseRefusedReservationTTL(v string) (time.Duration, error) {
	if v == "" {
		return DefaultRefusedReservationTTL, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < MinRefusedReservationTTL || d > MaxRefusedReservationTTL {
		return 0, fmt.Errorf("%s is %q, want a duration from %s to %s", ParamRefusedReservationTTL, v, MinRefusedReservationTTL, MaxRefusedReservationTTL)
	}
	return d, nil
}

// The waiting list per team (decision 80): at most WaitingPerTeam of a team's
// requests wait on the waiting lists of one pool, 0 (the default) no count
// limit; a team's quota bounds them anyway. A policy parameter key the
// controller reads live.
const (
	ParamWaitingPerTeam = "waitingPerTeam"
	MaxWaitingPerTeam   = 10000
)

// ParseWaitingPerTeam reads waitingPerTeam: empty is 0 (no count limit);
// else a number from 0 to MaxWaitingPerTeam.
func ParseWaitingPerTeam(v string) (int, error) {
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > MaxWaitingPerTeam {
		return 0, fmt.Errorf("%s is %q, want a number from 0 (no limit) to %d", ParamWaitingPerTeam, v, MaxWaitingPerTeam)
	}
	return n, nil
}

// The limit on new reservations a namespace may create per rolling hour
// (decision 32; OpenGPUaaS spec.reservations.creationsPerHour) and its policy
// parameter key. 0 is no limit.
const (
	ParamCreationsPerHour   = "reservationCreationsPerHour"
	DefaultCreationsPerHour = 30
	MaxCreationsPerHour     = 1000
)

// ParamDurationFrom is the policy parameter of OpenGPUaaS
// spec.reservations.durationFrom (decision 85): Creation (the default) or
// Reserved, where a reservation's duration and its level maximum count from.
// The controller reads it live.
const (
	ParamDurationFrom    = "reservationDurationFrom"
	DurationFromCreation = "Creation"
	DurationFromReserved = "Reserved"
)

// ParseDurationFrom reads reservationDurationFrom: true for Reserved; empty
// or Creation is false; anything else is an error naming the key.
func ParseDurationFrom(v string) (fromReserved bool, err error) {
	switch v {
	case "", DurationFromCreation:
		return false, nil
	case DurationFromReserved:
		return true, nil
	}
	return false, fmt.Errorf("%s is %q, want %s or %s", ParamDurationFrom, v, DurationFromCreation, DurationFromReserved)
}

// ParseCreationsPerHour reads reservationCreationsPerHour: empty is the
// default; else a number from 0 to MaxCreationsPerHour, or an error naming
// the key.
func ParseCreationsPerHour(v string) (int, error) {
	if v == "" {
		return DefaultCreationsPerHour, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > MaxCreationsPerHour {
		return 0, fmt.Errorf("%s is %q, want a number from 0 (no limit) to %d", ParamCreationsPerHour, v, MaxCreationsPerHour)
	}
	return n, nil
}
