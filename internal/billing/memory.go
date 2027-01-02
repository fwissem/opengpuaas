package billing

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"

	"k8s.io/apimachinery/pkg/types"
)

// Memory is a Store in memory, for the callers' tests. Its zero value is
// empty and ready to use.
type Memory struct {
	mu      sync.Mutex
	records map[types.UID]Record
	version int
}

var _ Store = (*Memory)(nil)

// Get returns a copy of the record of uid.
func (m *Memory) Get(_ context.Context, uid types.UID) (Record, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[uid]
	return clone(r), ok, nil
}

// Put creates or updates r under the optimistic lock of its Version.
func (m *Memory) Put(_ context.Context, r Record) (Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.records[r.UID]
	if !ok && r.Version != "" {
		return Record{}, fmt.Errorf("billing record %s: %w, %w", r.UID, ErrConflict, ErrGone)
	}
	if cur.Version != r.Version {
		return Record{}, fmt.Errorf("billing record %s: %w", r.UID, ErrConflict)
	}
	if m.records == nil {
		m.records = map[types.UID]Record{}
	}
	m.version++
	r = clone(r)
	r.Version = strconv.Itoa(m.version)
	if n := len(r.Intervals); r.Written.IsZero() && n > 0 {
		r.Written = r.Intervals[n-1].End // written in time, unless the test says when
	}
	m.records[r.UID] = r
	return clone(r), nil
}

// List returns copies of the records q selects, by UID.
func (m *Memory) List(_ context.Context, q Query) ([]Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Record
	for _, r := range m.records {
		if q.matches(r) {
			out = append(out, clone(r))
		}
	}
	slices.SortFunc(out, byUID)
	return out, nil
}

// Delete removes r if it ended and is stored at r.Version; a record already
// gone is no error.
func (m *Memory) Delete(_ context.Context, r Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.records[r.UID]
	switch {
	case !ok:
		return nil
	case cur.Version != r.Version:
		return fmt.Errorf("billing record %s: %w", r.UID, ErrConflict)
	case !cur.Ended():
		return fmt.Errorf("billing record %s has not ended", r.UID)
	}
	delete(m.records, r.UID)
	return nil
}

// Count counts the records not ended and those ended.
func (m *Memory) Count(context.Context) (open, ended int, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.records {
		if r.Ended() {
			ended++
		} else {
			open++
		}
	}
	return open, ended, nil
}

// clone copies the record's intervals and the weights they point to, so
// that no caller shares them.
func clone(r Record) Record {
	r.Intervals, r.Overruns = slices.Clone(r.Intervals), slices.Clone(r.Overruns)
	for i := range r.Intervals {
		w := &r.Intervals[i].Weights
		w.PerGBHour, w.PerCardHour, w.Factor = clonePtr(w.PerGBHour), clonePtr(w.PerCardHour), clonePtr(w.Factor)
		w.Discount = clonePtr(w.Discount)
	}
	return r
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
