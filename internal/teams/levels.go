package teams

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Levels are the GPU service levels, lowest first: a namespace at a level
// opens the pools of that level and of every lower one. The first is where
// every namespace starts.
type Levels []string

// DefaultLevels are the levels an install starts with (the OpenGPUaaS CRD's
// default and deploy/base's levels parameter carry the same names).
func DefaultLevels() Levels { return Levels{"default", "gold", "premium"} }

// ParseLevels reads the comma-separated levels of the policy parameters. Each
// is a label value; an empty list, an empty item, a duplicate or more than
// v1alpha1.MaxServiceLevels is an error.
func ParseLevels(csv string) (Levels, error) {
	if csv == "" {
		return nil, errors.New("the levels parameter is not set")
	}
	var out Levels
	for item := range strings.SplitSeq(csv, ",") {
		name := strings.TrimSpace(item)
		switch {
		case name == "":
			return nil, fmt.Errorf("levels %q: a level name is empty", csv)
		case slices.Contains(out, name):
			return nil, fmt.Errorf("levels %q: %s is listed twice", csv, name)
		}
		if msgs := validation.IsValidLabelValue(name); len(msgs) > 0 {
			return nil, fmt.Errorf("levels %q: %q is not a label value: %s", csv, name, strings.Join(msgs, "; "))
		}
		out = append(out, name)
	}
	if len(out) > v1alpha1.MaxServiceLevels {
		return nil, fmt.Errorf("levels %q: %d levels, at most %d", csv, len(out), v1alpha1.MaxServiceLevels)
	}
	return out, nil
}

// NoRank is the rank of no level: "" or a level that is not configured.
const NoRank = -1

// Rank is the position of a level, from 0 for the lowest; NoRank for "" or a
// level that is not configured.
func (l Levels) Rank(name string) int {
	if name == "" {
		return NoRank
	}
	return slices.Index(l, name) // -1 (NoRank) when absent
}

// HighestRank is the rank of a team-wide view (the GPUTeam status, the
// metrics) of a team whose namespaces carry these levels: the highest rank
// among them, and the first level's (0) when none has a configured level, so
// that a team view never answers NoLevel, which is per namespace (the
// reservation's PoolAccess).
func (l Levels) HighestRank(levels ...string) int {
	rank := 0
	for _, name := range levels {
		rank = max(rank, l.Rank(name))
	}
	return rank
}
