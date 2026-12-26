package billing

import (
	"context"
	"fmt"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// Ledger is the leader's in-memory copy of the records with an interval in
// the current or the previous month, open ones included. It is rebuilt from
// the store at election and updated after each write; it is a cache of the
// store, never a source: a restart rebuilds it. Its zero value is empty and
// not ready.
type Ledger struct {
	mu      sync.RWMutex
	records map[types.UID]Record
	ready   bool
}

// Rebuild replaces the ledger's records with those of the store that have an
// interval in the month of now or the one before. On an error the ledger is
// left as it was.
func (l *Ledger) Rebuild(ctx context.Context, s Store, now time.Time) error {
	cur := MonthOf(now)
	prev := cur.Prev()
	records := map[types.UID]Record{}
	for _, m := range []Month{prev, cur} {
		rs, err := s.List(ctx, Query{Month: &m})
		if err != nil {
			return fmt.Errorf("rebuild the billing ledger: %w", err)
		}
		for _, r := range rs {
			records[r.UID] = r
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records, l.ready = records, true
	return nil
}

// Ready tells whether the ledger has been rebuilt once.
func (l *Ledger) Ready() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.ready
}

// Get returns a copy of the record of uid.
func (l *Ledger) Get(uid types.UID) (Record, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	r, ok := l.records[uid]
	return clone(r), ok
}

// StartedAfter returns copies of the records whose first interval started
// after t: the reservations that held a GPU since then (the churn limit's
// seed at a start).
func (l *Ledger) StartedAfter(t time.Time) []Record {
	l.mu.RLock()
	defer l.mu.RUnlock()
	var out []Record
	for _, r := range l.records {
		if len(r.Intervals) > 0 && r.Intervals[0].Start.After(t) {
			out = append(out, clone(r))
		}
	}
	return out
}

// Forget drops the record of uid, gone from the store.
func (l *Ledger) Forget(uid types.UID) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.records, uid)
}

// Prune drops the ended records whose last interval ended, and was written,
// before the instant before (the start of the previous month): the ledger holds the
// current and previous month only. It returns how many it dropped.
func (l *Ledger) Prune(before time.Time) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for uid, r := range l.records {
		if r.Ended() && len(r.Intervals) > 0 && r.lastSeen().Before(before) {
			delete(l.records, uid)
			n++
		}
	}
	return n
}

// Totals are the figures of the month of now and of the one before, open
// intervals up to now, grouped by group: what the billing metrics serve. A
// closed month's lines change only when a record is forgotten.
func (l *Ledger) Totals(now time.Time, group func(Key) Key) map[Month][]Line {
	l.mu.RLock()
	rs := make([]Record, 0, len(l.records))
	for _, r := range l.records {
		rs = append(rs, r) // read outside the lock: Set replaces a record, never changes one in place
	}
	l.mu.RUnlock()
	cur := MonthOf(now)
	prev := cur.Prev()
	return map[Month][]Line{prev: Figures(rs, prev, now, group), cur: Figures(rs, cur, now, group)}
}

// Open counts the records with an open interval, by pool.
func (l *Ledger) Open() map[string]int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := map[string]int{}
	for _, r := range l.records {
		if r.open() >= 0 {
			out[r.Pool]++
		}
	}
	return out
}

// LastPrice is when the latest price that a record of the pool took came
// into force; zero: none did. It proves that this time was reached, even
// when the clock was set back since.
func (l *Ledger) LastPrice(pool string) time.Time {
	return l.last(func(r Record, w Weights) time.Time {
		if r.Pool != pool {
			return time.Time{}
		}
		return w.From
	})
}

// LastDiscount is LastPrice for the discounts of a team.
func (l *Ledger) LastDiscount(team string) time.Time {
	return l.last(func(r Record, w Weights) time.Time {
		if r.Team() != team {
			return time.Time{}
		}
		return w.DiscountFrom
	})
}

// last is the latest of the times that of gives for the last interval of each
// record.
func (l *Ledger) last(of func(r Record, w Weights) time.Time) time.Time {
	l.mu.RLock()
	defer l.mu.RUnlock()
	var last time.Time
	for _, r := range l.records {
		if n := len(r.Intervals); n > 0 {
			last = later(last, of(r, r.Intervals[n-1].Weights))
		}
	}
	return last
}

// Set stores a copy of r, as written to the store.
func (l *Ledger) Set(r Record) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.records == nil {
		l.records = map[types.UID]Record{}
	}
	l.records[r.UID] = clone(r)
}
