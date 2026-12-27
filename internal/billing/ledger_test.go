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

// TestLedgerTotals: the totals cover the month of now and the one before,
// never an older one the ledger still holds; the previous month's lines stay
// constant while the current month's grow with the open interval; a group
// that drops the organisation leaves none in any line.
func TestLedgerTotals(t *testing.T) {
	oct := time.Date(2026, time.October, 5, 0, 0, 0, 0, time.UTC)
	nov := time.Date(2026, time.November, 5, 0, 0, 0, 0, time.UTC)
	var l Ledger
	l.Set(closedRecord("old", "ns-a", gi, 0, redAttrs(), oct, oct.Add(time.Hour)))
	l.Set(closedRecord("prev", "ns-a", 10*gi, 0, redAttrs(), nov, nov.Add(time.Hour)))
	l.Set(opened(t)) // 20Gi open since t0, 3 December

	byTeam := func(k Key) Key { return Key{Team: k.Team, Organisation: k.Organisation} }
	dec, novM := MonthOf(t0), MonthOf(nov)

	first := l.Totals(t0.Add(time.Hour), byTeam)
	if len(first) != 2 || first[dec] == nil || first[novM] == nil {
		t.Fatalf("totals over %d months %v, want %s and %s only", len(first), first, novM, dec)
	}
	for m, want := range map[Month]string{novM: "10", dec: "20"} {
		got := first[m]
		if len(got) != 1 || got[0].Team != "red" || got[0].Organisation != "north" || got[0].GBHours().Cmp(rat(t, want)) != 0 {
			t.Errorf("%s: %+v, want red/north with %s GB-hours", m, got, want)
		}
	}

	later := l.Totals(t0.Add(2*time.Hour), byTeam)
	if !reflect.DeepEqual(later[novM], first[novM]) {
		t.Errorf("the closed month moved: %+v, then %+v", first[novM], later[novM])
	}
	if got := later[dec]; len(got) != 1 || got[0].GBHours().Cmp(rat(t, "40")) != 0 {
		t.Errorf("the current month after another hour: %+v, want 40 GB-hours", got)
	}

	for m, lines := range l.Totals(t0.Add(time.Hour), func(k Key) Key { return Key{Team: k.Team} }) {
		for _, line := range lines {
			if line.Organisation != "" {
				t.Errorf("%s: organisation %q in a line grouped without it", m, line.Organisation)
			}
		}
	}
}

// TestLedgerOpen: the records with an open interval, by pool.
func TestLedgerOpen(t *testing.T) {
	var l Ledger
	if got := l.Open(); len(got) != 0 {
		t.Errorf("empty ledger: %v", got)
	}
	l.Set(opened(t))
	b := opened(t)
	b.UID, b.Pool = "uid-2", "gpu-b"
	l.Set(b)
	l.Set(closedRecord("closed", "ns-a", gi, 0, redAttrs(), t0, t0.Add(time.Hour)))
	if got, want := l.Open(), map[string]int{"gpu-a": 1, "gpu-b": 1}; !reflect.DeepEqual(got, want) {
		t.Errorf("open = %v, want %v", got, want)
	}
}

// TestLedgerLastPrice: the latest price of the pool's records, by pool.
func TestLedgerLastPrice(t *testing.T) {
	var l Ledger
	if got := l.LastPrice("gpu-a"); !got.IsZero() {
		t.Errorf("empty ledger: %s", got)
	}
	for uid, from := range map[types.UID]time.Time{"a": t0.Add(-time.Hour), "b": t0, "c": t0.Add(-2 * time.Hour), "unpriced": {}} {
		r := opened(t)
		r.UID, r.Intervals[0].Weights.From = uid, from
		l.Set(r)
	}
	other := opened(t)
	other.UID, other.Pool, other.Intervals[0].Weights.From = "other", "gpu-b", t0.Add(time.Hour)
	l.Set(other)
	if got := l.LastPrice("gpu-a"); !got.Equal(t0) {
		t.Errorf("last price %s, want %s", got, t0)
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
