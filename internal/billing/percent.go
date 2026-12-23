package billing

import (
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

// Percent is a team's discount in hundredths of a percent.
type Percent int64

const (
	percentScale = 100
	// wholePercent is 100 %.
	wholePercent = 100 * percentScale
)

// percentPattern is the pattern of the CRDs' percent.
var percentPattern = regexp.MustCompile(`^(100(\.0{1,2})?|[1-9]?[0-9](\.[0-9]{1,2})?)$`)

// ParsePercent reads a discount: a decimal from 0 to 100 with at most 2
// decimals, without a sign or a unit.
func ParsePercent(s string) (Percent, error) {
	if !percentPattern.MatchString(s) {
		return 0, fmt.Errorf("percent %q is not a decimal from 0 to 100 with at most 2 decimals", s)
	}
	whole, frac, _ := strings.Cut(s, ".")
	w, _ := strconv.ParseInt(whole, 10, 64) // the pattern bounds both parts
	f, _ := strconv.ParseInt(frac+strings.Repeat("0", 2-len(frac)), 10, 64)
	return Percent(w*percentScale + f), nil
}

// left is the part of a price that remains after p.
func (p Percent) left() *big.Rat { return big.NewRat(wholePercent-int64(p), wholePercent) }

// String is the shortest decimal that parses back to p.
func (p Percent) String() string {
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%d.%02d", p/percentScale, p%percentScale), "0"), ".")
}

// SmallerDiscount tells whether a takes less off than b, percents as the CRD
// writes them; "" is nothing off.
func SmallerDiscount(a, b string) bool {
	x, _ := ParsePercent(a) // 0 for one that cannot be read: nothing off
	y, _ := ParsePercent(b)
	return x < y
}
