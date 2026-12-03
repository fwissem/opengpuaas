package billing

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func TestLedgerRebuild(t *testing.T) {
	ctx := context.Background()
	var m Memory
	oct := time.Date(2026, time.October, 5, 0, 0, 0, 0, time.UTC)
	nov := time.Date(2026, time.November, 5, 0, 0, 0, 0, time.UTC)
	old := closedRecord("old", "ns-a", gi, 0, redAttrs(), oct, oct.Add(time.Hour))
	old.EndReason = v1alpha1.UsageEndDeleted
	prev := closedRecord("prev", "ns-a", gi, 0, redAttrs(), nov, nov.Add(time.Hour))
	prev.EndReason = v1alpha1.UsageEndDeleted
	lifetime := closedRecord("lifetime", "ns-a", gi, 0, redAttrs(), oct, time.Time{})
	lifetime.Intervals[0].CloseReason = ""
	for _, r := range []Record{old, prev, lifetime, opened(t)} {
		if _, err := m.Put(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	var l Ledger
	if l.Ready() {
		t.Fatal("ready before a rebuild")
	}
	if _, found := l.Get("prev"); found {
		t.Fatal("found a record before a rebuild")
	}
	if err := l.Rebuild(ctx, &m, t0); err != nil {
		t.Fatal(err)
	}
	if !l.Ready() {
		t.Fatal("not ready after a rebuild")
	}
	for uid, want := range map[types.UID]bool{"old": false, "prev": true, "lifetime": true, "uid-1": true} {
		got, found := l.Get(uid)
		if found != want {
			t.Errorf("%s: found %v, want %v", uid, found, want)
			continue
		}
		if !found {
			continue
		}
		stored, _, _ := m.Get(ctx, uid)
		if !reflect.DeepEqual(got, stored) {
			t.Errorf("%s: ledger %+v, store %+v", uid, got, stored)
		}
	}

	// Get hands out a copy; Set replaces.
	got, _ := l.Get("uid-1")
	got.Intervals[0].Team = "mutated"
	if again, _ := l.Get("uid-1"); again.Intervals[0].Team != "red" {
		t.Error("Get returned the ledger's own intervals")
	}
	l.Set(got)
	if again, _ := l.Get("uid-1"); again.Intervals[0].Team != "mutated" {
		t.Error("Set did not replace the record")
	}
	l.Forget("uid-1")
	if _, found := l.Get("uid-1"); found {
		t.Error("Forget kept the record")
	}
}

// TestLedgerPrune: ended records whose last interval ended before the
// previous month go; open records and recent ones stay.
func TestLedgerPrune(t *testing.T) {
	var l Ledger
	oct := time.Date(2026, time.October, 5, 0, 0, 0, 0, time.UTC)
	nov := time.Date(2026, time.November, 5, 0, 0, 0, 0, time.UTC)
	old := closedRecord("old", "ns-a", gi, 0, redAttrs(), oct, oct.Add(time.Hour))
	old.EndReason = v1alpha1.UsageEndDeleted
	closedNotEnded := closedRecord("closed", "ns-a", gi, 0, redAttrs(), oct, oct.Add(time.Hour))
	prev := closedRecord("prev", "ns-a", gi, 0, redAttrs(), nov, nov.Add(time.Hour))
	prev.EndReason = v1alpha1.UsageEndDeleted
	lifetime := closedRecord("lifetime", "ns-a", gi, 0, redAttrs(), oct, time.Time{})
	for _, r := range []Record{old, closedNotEnded, prev, lifetime} {
		l.Set(r)
	}
	if n := l.Prune(MonthOf(t0).Prev().Start()); n != 1 {
		t.Errorf("pruned %d records, want 1", n)
	}
	for uid, want := range map[types.UID]bool{"old": false, "closed": true, "prev": true, "lifetime": true} {
		if _, found := l.Get(uid); found != want {
			t.Errorf("%s: found %v, want %v", uid, found, want)
		}
	}
}

// TestLedgerStartedAfter: the records whose first interval started after the
// instant, ended or not (the churn limit's seed at a start).
func TestLedgerStartedAfter(t *testing.T) {
	var l Ledger
	early := closedRecord("early", "ns-a", gi, 0, redAttrs(), t0.Add(-2*time.Hour), t0.Add(-time.Hour))
	late := closedRecord("late", "ns-a", gi, 0, redAttrs(), t0.Add(-30*time.Minute), t0.Add(-20*time.Minute))
	late.EndReason = v1alpha1.UsageEndDeleted
	open := closedRecord("open", "ns-b", gi, 0, redAttrs(), t0.Add(-10*time.Minute), time.Time{})
	l.Set(early)
	l.Set(late)
	l.Set(open)
	l.Set(Record{UID: "empty", Namespace: "ns-a"})
	got := map[types.UID]time.Time{}
	for _, r := range l.StartedAfter(t0.Add(-time.Hour)) {
		got[r.UID] = r.Intervals[0].Start
	}
	want := map[types.UID]time.Time{"late": late.Intervals[0].Start, "open": open.Intervals[0].Start}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("StartedAfter = %v, want %v", got, want)
	}
}

func TestLedgerRebuildFails(t *testing.T) {
	var l Ledger
	if err := l.Rebuild(context.Background(), &failingStore{}, t0); err == nil || l.Ready() {
		t.Errorf("rebuild over a failing store: %v, ready %v", err, l.Ready())
	}
}

type failingStore struct{ Memory }

func (*failingStore) List(context.Context, Query) ([]Record, error) {
	return nil, errors.New("list refused")
}
