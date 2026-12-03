// Package churn counts the GPUReservations each namespace created over the
// last window, for the limit on reservation churn (decision 32). The log
// lives in the controller's memory: it is fed with every creation the
// controller sees (added or deleted: a deletion never removes an entry) and
// rebuilt at a start; it does no I/O.
package churn

import (
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/internal/reservation"
)

// Window is the rolling window of the limit.
const Window = time.Hour

const (
	// keep is how long an entry is kept: long enough that reservations
	// first decided after an outage still count each other. Entries go in
	// the hourly sweep only, never while a decision is made.
	keep = 24 * time.Hour
	// maxEntries bounds a namespace's log. A namespace at the cap is at or
	// above any limit; a decision that lost entries to it fails closed.
	maxEntries = reservation.MaxCreationsPerHour + 1
)

type entry struct {
	uid     types.UID
	created time.Time
	seq     uint64 // the order the log saw it: same-second creations
}

// nsLog is one namespace's entries and dropped, the newest creation time the
// cap dropped (zero: none).
type nsLog struct {
	entries []entry
	dropped time.Time
}

// Log is the creation log of every namespace. It is safe for concurrent
// use.
type Log struct {
	now func() time.Time

	mu        sync.Mutex
	seq       uint64
	byNS      map[string]*nsLog
	lastSweep time.Time
}

// New returns an empty log reading the time from now.
func New(now func() time.Time) *Log {
	return &Log{now: now, byNS: map[string]*nsLog{}}
}

// Observe records that uid was created in ns at created. It is idempotent per
// uid, keeps the earlier of two times for one uid (a time seeded from the
// billing ledger is later than the creation) and never forgets on a deletion.
func (l *Log) Observe(ns string, uid types.UID, created time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.observe(ns, uid, created)
}

// Check observes the reservation uid, created in ns at created, and counts
// the other creations of ns in the window before it: those created after
// created-window and before created, and those of the same instant seen
// before it. With limit > 0 a count at the limit refuses it, and so does a
// window that lost entries to the cap (fail closed); retryAt is when the
// next creation would pass, rounded up to the minute.
func (l *Log) Check(
	ns string,
	uid types.UID,
	created time.Time,
	limit int,
	window time.Duration,
) (refuse bool, count int, retryAt time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	self := l.observe(ns, uid, created)
	nl := l.byNS[ns]
	from := created.Add(-window)
	kept := false
	for _, e := range nl.entries {
		if e.uid == uid {
			kept = true
			continue
		}
		earlier := e.created.Before(created) || e.created.Equal(created) && e.seq < self.seq
		if e.created.After(from) && earlier {
			count++
		}
	}
	if limit <= 0 {
		return false, count, time.Time{}
	}
	lost := !kept || nl.dropped.After(from)
	if !lost && count < limit {
		return false, count, time.Time{}
	}
	retryAt = l.retryAt(nl, limit, window)
	if lost {
		count = max(count, limit)
		if t := roundUp(nl.dropped.Add(window)); t.After(retryAt) {
			retryAt = t
		}
	}
	return true, count, retryAt
}

// retryAt is when only limit-1 creations of the namespace are left in the
// window: the (m-limit+1)-th of the m creations in the window now, plus the
// window; now when fewer are left. Rounded up to the minute.
func (l *Log) retryAt(nl *nsLog, limit int, window time.Duration) time.Time {
	now := l.now()
	var in []time.Time
	for _, e := range nl.entries {
		if e.created.After(now.Add(-window)) {
			in = append(in, e.created)
		}
	}
	if len(in) < limit {
		return roundUp(now)
	}
	slices.SortFunc(in, func(a, b time.Time) int { return a.Compare(b) })
	return roundUp(in[len(in)-limit].Add(window))
}

func roundUp(t time.Time) time.Time {
	if r := t.Truncate(time.Minute); !r.Equal(t) {
		return r.Add(time.Minute)
	}
	return t
}

// observe adds the entry unless uid is known, keeping the earlier time, and
// returns it. Over the cap the oldest entry goes and raises the namespace's
// watermark. The caller holds mu.
func (l *Log) observe(ns string, uid types.UID, created time.Time) entry {
	l.sweep()
	nl := l.byNS[ns]
	if nl == nil {
		nl = &nsLog{}
		l.byNS[ns] = nl
	}
	if i := slices.IndexFunc(nl.entries, func(e entry) bool { return e.uid == uid }); i >= 0 {
		if created.Before(nl.entries[i].created) {
			nl.entries[i].created = created
		}
		return nl.entries[i]
	}
	l.seq++
	e := entry{uid: uid, created: created, seq: l.seq}
	nl.entries = append(nl.entries, e)
	if len(nl.entries) > maxEntries {
		oldest := 0
		for i := range nl.entries {
			if nl.entries[i].created.Before(nl.entries[oldest].created) {
				oldest = i
			}
		}
		if c := nl.entries[oldest].created; c.After(nl.dropped) {
			nl.dropped = c
		}
		nl.entries = slices.Delete(nl.entries, oldest, oldest+1)
	}
	return e
}

// sweep drops, at most once a window, the entries older than keep; a
// namespace with nothing left to remember goes. The caller holds mu.
func (l *Log) sweep() {
	now := l.now()
	if now.Sub(l.lastSweep) < Window {
		return
	}
	l.lastSweep = now
	cut := now.Add(-keep)
	for ns, nl := range l.byNS {
		nl.entries = slices.DeleteFunc(nl.entries, func(e entry) bool { return e.created.Before(cut) })
		if len(nl.entries) == 0 && !nl.dropped.After(cut) {
			delete(l.byNS, ns)
		}
	}
}
