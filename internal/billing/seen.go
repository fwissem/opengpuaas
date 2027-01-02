package billing

import (
	"slices"
	"sync"
	"time"
)

// SeenDiscounts keeps what each team was seen to have off, so that the dates of
// a GPUTeam that is deleted are not lost with it: a record can be behind them,
// as while the controller's clock is. It is of this process: what went while
// no controller ran is not known. Its zero value is ready.
type SeenDiscounts struct {
	mu    sync.Mutex
	teams map[string]seenTeam
}

// seenTeam is a team's discounts: past those of GPUTeams that are gone, up to an
// end of 0 %, which is missing while open; all with those of the ones there are.
type seenTeam struct {
	past, all []discount
	open      bool
}

// Complete adds to the discounts that t has of team those of its GPUTeams that
// are gone. exists tells whether t has them from one that exists. end is asked
// for the time by which the last one surely went, by either of two clocks:
// until it knows (zero), its discounts go on.
func (s *SeenDiscounts) Complete(t *Tariff, team string, exists bool, end func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, now := s.teams[team], t.discounts[team]
	if !exists && len(k.all) > len(k.past) {
		k.past, k.open = k.all, true
	}
	if len(now) > 0 { // the dates of a new one count from its first
		k.past, k.open = before(k.past, now[0].From), false
	} else if k.open {
		if at := toSecond(end()); !at.IsZero() {
			k.past, k.open = append(before(k.past, at), discount{From: at}), false
		}
	}
	k.all = slices.Concat(k.past, now)
	if s.teams == nil {
		s.teams = map[string]seenTeam{}
	}
	s.teams[team] = k
	t.discounts[team] = k.all
}

// before are those of ds from before at.
func before(ds []discount, at time.Time) []discount {
	return slices.DeleteFunc(slices.Clone(ds), func(d discount) bool { return !d.From.Before(at) })
}
