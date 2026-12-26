package billing

import (
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

// Weight is a price with 6 decimals, counted in millionths. Its unit is told
// apart (Weights.Currency).
type Weight int64

// currencyPattern is the pattern of the CRDs' currency.
var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

// ParseCurrency reads the code of a currency, three capitals; "" is cost
// units, which is what the parameter billingCurrency says when it is empty.
func ParseCurrency(s string) (string, error) {
	if s != "" && !currencyPattern.MatchString(s) {
		return "", fmt.Errorf("currency %q is not a code of three capital letters", s)
	}
	return s, nil
}

const weightScale = 1_000_000

// weightPattern is the pattern of the CRD's costPerGBHour and costPerCardHour.
var weightPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})(\.[0-9]{1,6})?$`)

// factorPattern is the pattern of the CRDs' level factor.
var factorPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,2})(\.[0-9]{1,6})?$`)

// ParseFactor reads the factor of a service level: at most 3 integer digits
// and 6 decimals; 0 is free.
func ParseFactor(s string) (Weight, error) {
	if !factorPattern.MatchString(s) {
		return 0, fmt.Errorf("factor %q is not a decimal from 0 to 999.999999 with at most 6 decimals", s)
	}
	return ParseWeight(s)
}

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

// rat is w, exact.
func (w Weight) rat() *big.Rat { return big.NewRat(int64(w), weightScale) }

// String is the shortest decimal that parses back to w.
func (w Weight) String() string {
	s := strconv.FormatInt(int64(w)/weightScale, 10)
	if frac := int64(w) % weightScale; frac != 0 {
		s += "." + strings.TrimRight(fmt.Sprintf("%06d", frac), "0")
	}
	return s
}
