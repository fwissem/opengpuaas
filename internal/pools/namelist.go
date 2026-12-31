package pools

import (
	"fmt"
	"strings"
)

// maxListedNames is how many bytes of names NameList gives. A condition takes
// 32,768 characters, and a longer one makes the API server refuse the whole
// status. The longest message (checkPools) holds eight such lists.
const maxListedNames = 3000

// NameList joins names for a condition or a status: the names that fit, whole
// and in order, then how many are left out.
func NameList(names []string) string {
	fit, left := FitNames(names)
	if left > 0 {
		fit = append(fit, fmt.Sprintf("and %d more", left))
	}
	return strings.Join(fit, ", ")
}

// FitNames gives the names that fit in a condition and how many do not.
func FitNames(names []string) (fit []string, left int) {
	size := 0
	for _, name := range names {
		if size+len(name) <= maxListedNames {
			fit = append(fit, name)
			size += len(name) + len(", ")
		}
	}
	return fit, len(names) - len(fit)
}
