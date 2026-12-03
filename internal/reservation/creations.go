package reservation

import (
	"fmt"
	"strconv"
)

// The limit on new reservations a namespace may create per rolling hour
// (decision 32; OpenGPUaaS spec.reservations.creationsPerHour) and its policy
// parameter key. 0 is no limit.
const (
	ParamCreationsPerHour   = "reservationCreationsPerHour"
	DefaultCreationsPerHour = 30
	MaxCreationsPerHour     = 1000
)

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
