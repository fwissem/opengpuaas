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
	// keep is how long an entry is kept: twice the window, so that a
	// creation decided late (a busy queue) is still counted right.
	keep = 2 * Window
	// maxEntries bounds a namespace's log. A namespace at the cap is at or
	// above any limit, and the retry time needs the newest entries only.
	maxEntries = reservation.MaxCreationsPerHour + 1
)

type entry struct {
	uid     types.UID
	created time.Time
	seq     uint64 // the order the log saw it: same-second creations
}

// Log is the creation log of every namespace. It is safe for concurrent
// use.
type Log struct {
	now func() time.Time

	mu        sync.Mutex
	seq       uint64
	byNS      map[string][]entry
	lastSweep time.Time
}

// New returns an empty log reading the time from now.
func New(now func() time.Time) *Log {
	return &Log{now: now, byNS: map[string][]entry{}}
}

// Observe records that uid was created in ns at created. It is idempotent per
// uid and never forgets on a deletion.
func (l *Log) Observe(ns string, uid types.UID, created time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.observe(ns, uid, created)
}

// Check observes the reservation uid, created in ns at created, and counts
// the other creations of ns in the window before it: those created after
// created-window and before created, and those of the same instant seen
// before it. With limit > 0 a count at the limit refuses it, and retryAt is
// when the next creation would pass, rounded up to the minute.
func (l *Log) Check(ns string, uid types.UID, created time.Time, limit int, window time.Duration) (refuse bool, count int, retryAt time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	self := l.observe(ns, uid, created)
	from := created.Add(-window)
	for _, e := range l.byNS[ns] {
		earlier := e.created.Before(created) || e.created.Equal(created) && e.seq < self.seq
		if e.uid != uid && e.created.After(from) && earlier {
			count++
		}
	}
	if limit <= 0 || count < limit {
		return false, count, time.Time{}
	}
	return true, count, l.retryAt(ns, limit, window)
}

// retryAt is when the newest limit-1 creations of ns are the only ones left
// in the window: the (m-limit+1)-th of the m creations in the window now,
// plus the window, rounded up to the minute; now when fewer remain.
func (l *Log) retryAt(ns string, limit int, window time.Duration) time.Time {
	now := l.now()
	var in []time.Time
	for _, e := range l.byNS[ns] {
		if e.created.After(now.Add(-window)) {
			in = append(in, e.created)
		}
	}
	if len(in) < limit {
		return now
	}
	slices.SortFunc(in, func(a, b time.Time) int { return a.Compare(b) })
	t := in[len(in)-limit].Add(window)
	if r := t.Truncate(time.Minute); !r.Equal(t) {
		t = r.Add(time.Minute)
	}
	return t
}

// observe adds the entry unless uid is known and returns it. The caller
// holds mu.
func (l *Log) observe(ns string, uid types.UID, created time.Time) entry {
	l.prune(ns)
	es := l.byNS[ns]
	if i := slices.IndexFunc(es, func(e entry) bool { return e.uid == uid }); i >= 0 {
		return es[i]
	}
	l.seq++
	e := entry{uid: uid, created: created, seq: l.seq}
	es = append(es, e)
	if len(es) > maxEntries {
		oldest := 0
		for i := range es {
			if es[i].created.Before(es[oldest].created) {
				oldest = i
			}
		}
		es = slices.Delete(es, oldest, oldest+1)
	}
	l.byNS[ns] = es
	return e
}

// prune drops the entries of ns older than keep and, at most once a window,
// those of every namespace; an empty namespace goes. The caller holds mu.
func (l *Log) prune(ns string) {
	now := l.now()
	cut := now.Add(-keep)
	drop := func(n string) {
		es := slices.DeleteFunc(l.byNS[n], func(e entry) bool { return e.created.Before(cut) })
		if len(es) == 0 {
			delete(l.byNS, n)
			return
		}
		l.byNS[n] = es
	}
	if now.Sub(l.lastSweep) < Window {
		drop(ns)
		return
	}
	l.lastSweep = now
	for n := range l.byNS {
		drop(n)
	}
}

// len and namespaces are for the tests.
func (l *Log) len(ns string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.byNS[ns])
}

func (l *Log) namespaces() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.byNS)
}
