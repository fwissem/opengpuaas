package teams

import (
	"cmp"
	"maps"
	"slices"
)

// Move is a namespace whose team or organisation differs between two
// snapshots. A zero Member is "no team".
type Move struct {
	Namespace string
	From, To  Member
}

// Diff lists the namespaces whose Member differs between from and to,
// sorted by namespace: the effect of a change of keys (the Settings preview)
// or of a label edit (a billing interval split in a later step).
func Diff(from, to *Teams) []Move {
	seen := map[string]bool{}
	var moves []Move
	for _, snap := range []*Teams{from, to} {
		if snap == nil {
			continue
		}
		for ns := range maps.Keys(snap.members) {
			if seen[ns] {
				continue
			}
			seen[ns] = true
			f, _ := from.Of(ns)
			t, _ := to.Of(ns)
			if f != t {
				moves = append(moves, Move{Namespace: ns, From: f, To: t})
			}
		}
	}
	slices.SortFunc(moves, func(a, b Move) int { return cmp.Compare(a.Namespace, b.Namespace) })
	return moves
}
