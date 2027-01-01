package reservation

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// MaxNameLength bounds the names and label values the controller derives. It
// is the limit of a DNS label and of a label value.
const MaxNameLength = 63

// NamePrefix starts the name of every object the controller creates.
const NamePrefix = "gpur-"

// BoundedName returns base+suffix when it fits in MaxNameLength. Otherwise it
// truncates base and appends a hash of the full base, so that two long names
// with a common prefix still map to different results.
func BoundedName(base, suffix string) string {
	if len(base)+len(suffix) <= MaxNameLength {
		return base + suffix
	}
	sum := sha256.Sum256([]byte(base))
	hash := hex.EncodeToString(sum[:])[:8]
	keep := MaxNameLength - len(suffix) - len(hash) - 1
	return strings.TrimRight(base[:keep], "-.") + "-" + hash + suffix
}

// ClaimName is the name of the ResourceClaim of the named reservation.
func ClaimName(name string) string {
	return BoundedName(NamePrefix+name, "")
}
