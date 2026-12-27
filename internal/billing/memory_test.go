package billing

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func TestMemoryPutAndGet(t *testing.T) {
	ctx := context.Background()
	var m Memory
	r := opened(t)
	stored, err := m.Put(ctx, r)
	if err != nil || stored.Version == "" {
		t.Fatalf("create: %v, version %q", err, stored.Version)
	}
	if _, err := m.Put(ctx, r); !errors.Is(err, ErrConflict) {
		t.Errorf("a second create: %v, want ErrConflict", err)
	}
	got, found, err := m.Get(ctx, r.UID)
	if err != nil || !found || got.Version != stored.Version || len(got.Intervals) != 1 {
		t.Fatalf("get %+v %v %v", got, found, err)
	}
	got.Intervals[0].Team = "mutated"
	if again, _, _ := m.Get(ctx, r.UID); again.Intervals[0].Team != "red" {
		t.Error("Get returned the store's own intervals")
	}
	updated, err := m.Put(ctx, got)
	if err != nil || updated.Version == stored.Version {
		t.Fatalf("update: %v, version %q", err, updated.Version)
	}
	if _, err := m.Put(ctx, got); !errors.Is(err, ErrConflict) {
		t.Errorf("a stale update: %v, want ErrConflict", err)
	}
	gone := got
	gone.UID = "never-stored"
	if _, err := m.Put(ctx, gone); !errors.Is(err, ErrGone) {
		t.Errorf("an update of a record not stored: %v, want ErrGone", err)
	}
	if _, found, _ := m.Get(ctx, "other"); found {
		t.Error("found a record never stored")
	}
}

func TestMemoryListNotEnded(t *testing.T) {
	ctx := context.Background()
	var m Memory
	ended := closedRecord("ended", "ns-a", gi, 0, redAttrs(), t0, t0.Add(time.Hour))
	ended.EndReason = v1alpha1.UsageEndDeleted
	closed := closedRecord("closed", "ns-a", gi, 0, redAttrs(), t0, t0.Add(time.Hour))
	closed.Intervals[0].CloseReason = v1alpha1.UsageCloseAllocationLost
	for _, r := range []Record{ended, closed, opened(t)} {
		if _, err := m.Put(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := m.List(ctx, Query{NotEnded: true})
	if err != nil {
		t.Fatal(err)
	}
	var uids []string
	for _, r := range rs {
		uids = append(uids, string(r.UID))
	}
	if want := []string{"closed", "uid-1"}; !slices.Equal(uids, want) {
		t.Errorf("records not ended = %v, want %v", uids, want)
	}
}

// TestMemoryCount: the records not ended (closed intervals included) and
// those ended.
func TestMemoryCount(t *testing.T) {
	ctx := context.Background()
	var m Memory
	if open, ended, err := m.Count(ctx); open != 0 || ended != 0 || err != nil {
		t.Errorf("empty: %d open, %d ended, %v", open, ended, err)
	}
	ended := closedRecord("ended", "ns-a", gi, 0, redAttrs(), t0, t0.Add(time.Hour))
	ended.EndReason = v1alpha1.UsageEndDeleted
	closed := closedRecord("closed", "ns-a", gi, 0, redAttrs(), t0, t0.Add(time.Hour))
	closed.Intervals[0].CloseReason = v1alpha1.UsageCloseAllocationLost
	for _, r := range []Record{ended, closed, opened(t)} {
		if _, err := m.Put(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if open, ended, err := m.Count(ctx); open != 2 || ended != 1 || err != nil {
		t.Errorf("%d open, %d ended, %v; want 2 and 1", open, ended, err)
	}
}

func TestMemoryListAndDelete(t *testing.T) {
	ctx := context.Background()
	var m Memory
	nov := time.Date(2026, time.November, 10, 0, 0, 0, 0, time.UTC)
	ended := closedRecord("ended-nov", "ns-a", gi, 0, redAttrs(), nov, nov.Add(time.Hour))
	ended.EndReason = v1alpha1.UsageEndDeleted
	stillOpen := closedRecord("open-oct", "ns-a", gi, 0, redAttrs(), nov.AddDate(0, -1, 0), time.Time{})
	stillOpen.Intervals[0].CloseReason = ""
	dec := closedRecord("dec", "ns-a", gi, 0, redAttrs(), t0, t0.Add(time.Hour))
	for _, r := range []Record{ended, stillOpen, dec} {
		if _, err := m.Put(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	list := func(q Query) []string {
		t.Helper()
		rs, err := m.List(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		var uids []string
		for _, r := range rs {
			uids = append(uids, string(r.UID))
		}
		return uids
	}
	novM, decM := MonthOf(nov), MonthOf(t0)
	for name, tc := range map[string]struct {
		q    Query
		want []string
	}{
		"November":         {Query{Month: &novM}, []string{"ended-nov", "open-oct"}},
		"December":         {Query{Month: &decM}, []string{"dec", "open-oct"}},
		"ended before Dec": {Query{EndedBefore: &decM}, []string{"ended-nov"}},
		"ended before Nov": {Query{EndedBefore: &novM}, nil},
		"everything":       {Query{}, []string{"dec", "ended-nov", "open-oct"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := list(tc.q); !slices.Equal(got, tc.want) {
				t.Errorf("List = %v, want %v", got, tc.want)
			}
		})
	}

	open, _, _ := m.Get(ctx, "open-oct")
	if err := m.Delete(ctx, open); err == nil {
		t.Error("deleted a record that has not ended")
	}
	old, _, _ := m.Get(ctx, "ended-nov")
	stale := old
	stale.Version = "stale"
	if err := m.Delete(ctx, stale); !errors.Is(err, ErrConflict) {
		t.Errorf("a stale delete: %v, want ErrConflict", err)
	}
	if err := m.Delete(ctx, old); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := m.Get(ctx, "ended-nov"); found {
		t.Error("the deleted record is still there")
	}
}

func TestApply(t *testing.T) {
	ctx := context.Background()
	var m Memory
	o := holding(t0, t0.Add(time.Minute), redAttrs())

	created, err := Apply(ctx, &m, newRecord(), o)
	if err != nil || created.Version == "" || len(created.Intervals) != 1 {
		t.Fatalf("create: %+v, %v", created, err)
	}
	// A caller still holding the record as it was before the create: the
	// conflict re-reads it, and there is nothing left to write.
	again, err := Apply(ctx, &m, newRecord(), o)
	if err != nil || again.Version != created.Version {
		t.Fatalf("stale apply: %+v, %v", again, err)
	}
	// Another writer split the record meanwhile; a close from the stale copy
	// is applied to the record as stored.
	blue := holding(t0, t0.Add(30*time.Minute), redAttrs())
	blue.Attrs.Team = "blue"
	if _, err := Apply(ctx, &m, created, blue); err != nil {
		t.Fatal(err)
	}
	closeAt := t0.Add(time.Hour)
	closed, err := Apply(ctx, &m, created, Observation{Now: closeAt, HeldSince: closeAt, Released: true, Tariff: &Tariff{}})
	if err != nil || len(closed.Intervals) != 2 || !closed.Intervals[0].End.Equal(t0.Add(30*time.Minute)) || !closed.Intervals[1].End.Equal(closeAt) {
		t.Fatalf("close: %+v, %v", closed, err)
	}
	if got, _, _ := m.Get(ctx, closed.UID); got.Version != closed.Version {
		t.Errorf("stored version %q, returned %q", got.Version, closed.Version)
	}
}

// racingStore is a Memory where every write finds the record changed, and
// where the record may have vanished.
type racingStore struct {
	Memory
	vanished bool
}

func (s *racingStore) Put(context.Context, Record) (Record, error) { return Record{}, ErrConflict }

func (s *racingStore) Get(ctx context.Context, uid types.UID) (Record, bool, error) {
	if s.vanished {
		return Record{}, false, nil
	}
	return s.Memory.Get(ctx, uid)
}

func TestApplyGivesUp(t *testing.T) {
	ctx := context.Background()
	closeAt := t0.Add(time.Hour)
	closing := Observation{Now: closeAt, HeldSince: closeAt, Released: true, Tariff: &Tariff{}}
	for _, tc := range []struct {
		name     string
		vanished bool
	}{
		{"after a second conflict", false},
		{"after the record vanished", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &racingStore{vanished: tc.vanished}
			stored, err := s.Memory.Put(ctx, opened(t))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Apply(ctx, s, stored, closing); !errors.Is(err, ErrConflict) {
				t.Errorf("Apply = %v, want ErrConflict", err)
			}
		})
	}
}

// TestCloneCopiesWeights: a clone shares no weight with the record it was
// made from.
func TestCloneCopiesWeights(t *testing.T) {
	w := Weight(500_000)
	r := opened(t)
	r.Intervals[0].Weights.PerGBHour = &w
	c := clone(r)
	*c.Intervals[0].Weights.PerGBHour = 1
	if w != 500_000 || r.Intervals[0].Weights.PerCardHour != nil || c.Intervals[0].Weights.PerCardHour != nil {
		t.Errorf("the clone changed the record's weight: %v", w)
	}
}
