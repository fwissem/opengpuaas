// Package billing is the billing record of decision 16: the intervals a
// reservation held GPU memory or cards and what each was billed as, how they
// open, split and close from the reservation's stored times (Next), the exact
// figures of a month (Figures, Rows), their CSV and JSON export, and the
// store the records live in. It computes amounts, in cost units or in the
// currency of each price, never an invoice. Out of it: the collection of the
// observations (the controller), who may read whose figures (the portal) and
// the GPUUsageRecord adapter of the store.
package billing

import (
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// The retention of the records, in months after the month of their last
// interval (OpenGPUaaS spec.billing.retentionMonths), and its policy
// parameter key. The minimum keeps the two months the metrics show.
const (
	DefaultRetentionMonths = 13
	MinRetentionMonths     = 2
	MaxRetentionMonths     = 120
	ParamRetentionMonths   = "billingRetentionMonths"
)

// ParamCurrency is the policy parameter of OpenGPUaaS spec.billing.currency:
// the currency of the prices added from then on; empty: cost units. The
// controller reads it live (ParseCurrency).
const ParamCurrency = "billingCurrency"

// ParamPauseWhileCardUnhealthy is the policy parameter of OpenGPUaaS
// spec.billing.pauseWhileCardUnhealthy (decision 85): "true" pauses the
// billing of a hold while its card is unhealthy. The controller reads it live.
const ParamPauseWhileCardUnhealthy = "billingPauseWhileCardUnhealthy"

// ParsePauseWhileCardUnhealthy reads billingPauseWhileCardUnhealthy: empty
// is false for legacy parameter maps, otherwise "true" or "false", or an error naming the key.
func ParsePauseWhileCardUnhealthy(v string) (bool, error) {
	switch v {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	}
	return false, fmt.Errorf("%s is %q, want true or false", ParamPauseWhileCardUnhealthy, v)
}

// Month is a calendar month in UTC.
type Month struct {
	Year  int
	Month time.Month
}

var monthPattern = regexp.MustCompile(`^[0-9]{4}-(0[1-9]|1[0-2])$`)

// ParseMonth reads "2026-12"; anything else is an error.
func ParseMonth(s string) (Month, error) {
	if !monthPattern.MatchString(s) {
		return Month{}, fmt.Errorf("month %q is not YYYY-MM", s)
	}
	y, _ := strconv.Atoi(s[:4]) // the pattern makes both conversions succeed
	m, _ := strconv.Atoi(s[5:])
	return Month{Year: y, Month: time.Month(m)}, nil
}

// MonthOf is the UTC month of t.
func MonthOf(t time.Time) Month {
	u := t.UTC()
	return Month{Year: u.Year(), Month: u.Month()}
}

// Start is the first instant of the month, UTC.
func (m Month) Start() time.Time { return time.Date(m.Year, m.Month, 1, 0, 0, 0, 0, time.UTC) }

// End is the first instant of the next month.
func (m Month) End() time.Time { return m.Start().AddDate(0, 1, 0) }

// Prev is the month before.
func (m Month) Prev() Month { return MonthOf(m.Start().AddDate(0, -1, 0)) }

// String is the month as ParseMonth reads it, for example 2026-12.
func (m Month) String() string { return fmt.Sprintf("%04d-%02d", m.Year, int(m.Month)) }
