package pagescript

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

var shownPrice = regexp.MustCompile(`^(\S+) a GB-hour, (\S+) a card-hour(?:, in (.+?))?(?: since (\S+?))?((?:, x \S+ for level \S+?)*)( where that costs less)?(?: by the other clock)?$`)

// ReadPrices reads the prices that restore-pools.sh shows by the rule of the page, for
// an hour of a whole card of 20 GB, or of a slice, at the service level level: what
// was charged.
func ReadPrices(shown, level string, whole bool) string {
	type price struct {
		cost                  float64 // of one hour; -1: none
		text, currency, since string
	}
	var lists []price
	for _, part := range strings.Split(shown, ", or ") {
		if strings.TrimSuffix(part, " by the other clock") == "no price" {
			lists = append(lists, price{cost: -1, text: "no price"})
			continue
		}
		m := shownPrice.FindStringSubmatch(part)
		if m == nil {
			return "cannot read " + part
		}
		p := price{-1, "no price", m[3], m[4]}
		if m[3] == "a currency that is not known" {
			m[1], m[2] = "none", "none"
		}
		amount, unit, size := m[1], " a GB-hour", 1.0
		if whole {
			size = 20
			if m[2] != "none" {
				amount, unit, size = m[2], " a card-hour", 1
			}
		}
		if amount != "none" {
			f, err := strconv.ParseFloat(amount, 64)
			if err != nil {
				return err.Error()
			}
			p.cost, p.text = f*size, amount+unit
			if x := regexp.MustCompile(", x (\\S+) for level " + regexp.QuoteMeta(level) + "(?:,|$)").FindStringSubmatch(m[5]); x != nil {
				if f, err = strconv.ParseFloat(x[1], 64); err != nil {
					return err.Error()
				}
				if p.cost *= f; f != 1 {
					p.text += " x " + x[1]
				}
			}
		}
		if m[6] == "" {
			lists = append(lists, p)
			continue
		}
		if before := &lists[len(lists)-1]; p.cost < before.cost {
			p.currency = before.currency
			*before = p
		}
	}
	paid := lists[0]
	for _, other := range lists[1:] {
		if math.Min(paid.cost, other.cost) > 0 && paid.currency != other.currency {
			if other.since < paid.since {
				paid = other
			}
		} else if other.cost < paid.cost {
			paid = other
		}
	}
	if paid.cost < 0 {
		return paid.text
	}
	return paid.text + " in " + paid.currency
}
