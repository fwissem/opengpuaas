package billing

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Weight is a price in cost units with 6 decimals, counted in millionths.
// Never money.
type Weight int64

const weightScale = 1_000_000

// weightPattern is the pattern of the CRD's costPerGBHour and costPerCardHour.
var weightPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})(\.[0-9]{1,6})?$`)

// ParseWeight reads a weight as GPUPool spec.pricing writes it: at most 9
// integer digits and 6 decimals, no sign, exponent or suffix.
func ParseWeight(s string) (Weight, error) {
	if !weightPattern.MatchString(s) {
		return 0, fmt.Errorf("weight %q is not a decimal with at most 9 digits and 6 decimals", s)
	}
	whole, frac, _ := strings.Cut(s, ".")
	frac += strings.Repeat("0", 6-len(frac))
	w, _ := strconv.ParseInt(whole, 10, 64) // the pattern bounds both parts
	f, _ := strconv.ParseInt(frac, 10, 64)
	return Weight(w*weightScale + f), nil
}

// String is the shortest decimal that parses back to w.
func (w Weight) String() string {
	s := strconv.FormatInt(int64(w)/weightScale, 10)
	if frac := int64(w) % weightScale; frac != 0 {
		s += "." + strings.TrimRight(fmt.Sprintf("%06d", frac), "0")
	}
	return s
}
