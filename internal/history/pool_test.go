package history

import (
	"slices"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const hour = time.Hour

// The hourly sample is the time-weighted mean of the publisher's samples:
// each value holds until the next sample, and the last one to the hour's
// end.
func TestPoolSamplerHourlyRollUp(t *testing.T) {
	s := NewPoolSampler(hour)
	s.Sample("a", t0, PoolValues{80, 0, 0, 0})
	s.Sample("a", t0.Add(15*time.Minute), PoolValues{80, 40, 20, 0})
	s.Sample("a", t0.Add(45*time.Minute), PoolValues{80, 40, 0, 10})
	s.Close(t0.Add(hour))
	got := s.Take()["a"]
	// held: 0 for 15 min, then 40 for 45 min = 30; idle 20 for 30 min = 10;
	// unavailable 10 for 15 min = 2.5, rounded 3.
	if len(got) != 1 || !got[0].Slot.Equal(t0) || got[0].Values != [4]int32{80, 30, 10, 3} {
		t.Fatalf("closed %+v, want slot %v with 80, 30, 10, 3", got, t0)
	}
	// The next hour starts with the last value, without a new sample.
	s.Close(t0.Add(2 * hour))
	if got := s.Take()["a"]; len(got) != 1 || got[0].Values != [4]int32{80, 40, 0, 10} {
		t.Fatalf("next hour %+v, want the last value held", got)
	}
}

func TestPutHourlyBounded(t *testing.T) {
	var h *v1alpha1.PoolHourly
	for i := range 1000 {
		PutHourly(&h, hour, t0.Add(time.Duration(i)*hour), [4]int32{int32(i), 1, 2, 3})
	}
	if len(h.CapacityMiB) != v1alpha1.PoolHistoryHours || len(h.UnavailableMiB) != v1alpha1.PoolHistoryHours ||
		!h.End.Time.Equal(t0.Add(999*hour)) || h.CapacityMiB[0] != 1000-v1alpha1.PoolHistoryHours {
		t.Fatalf("hourly: %d slots, end %v, first %d", len(h.CapacityMiB), h.End, h.CapacityMiB[0])
	}
	if PutHourly(&h, hour, t0.Add(999*hour), [4]int32{9, 9, 9, 9}) {
		t.Fatal("an hour already stored is not rewritten")
	}
}

// The daily deltas are added once: a write that fails gives them back
// (Requeue), and only the stored sum counts.
func TestDaysNotDoubleCounted(t *testing.T) {
	d := NewDays([]string{"a"}, []string{"OverQuota", "UnknownSize"})
	d.Refuse("a", "OverQuota", t0)
	d.Refuse("a", "OverQuota", t0)
	d.Refuse("b", "OverQuota", t0)  // not a configured pool
	d.Refuse("a", "NotAReason", t0) // not a known reason
	d.Wait("a", 45*time.Second, t0) // bucket le 60
	d.Wait("a", 48*time.Hour, t0)   // above the last bound
	deltas := d.Take("a")
	var daily *v1alpha1.PoolDaily
	// A conflict: the write fails, the deltas go back, the next take has them.
	d.Requeue("a", deltas)
	d.Refuse("a", "UnknownSize", t0.Add(time.Hour))
	for _, dd := range d.Take("a") {
		AddDay(&daily, dd)
	}
	if len(d.Take("a")) != 0 {
		t.Fatal("Take clears the deltas")
	}
	day := t0.Truncate(24 * time.Hour)
	if !daily.End.Time.Equal(day) || len(daily.Refused) != 2 {
		t.Fatalf("daily %+v", daily)
	}
	if r := daily.Refused[0]; r.Reason != "OverQuota" || !slices.Equal(r.Counts, []int32{2}) {
		t.Fatalf("refused %+v, want OverQuota 2", r)
	}
	if len(daily.Waits) != len(v1alpha1.WaitBucketSeconds)+1 || daily.Waits[5].Counts[0] != 1 || daily.Waits[15].Counts[0] != 1 {
		t.Fatalf("waits %+v", daily.Waits)
	}
}

// At most three days are kept per pool; a day older than all three is not
// kept and an evicted day is never the one just counted: every loss is
// counted as dropped, none is silent.
func TestDaysBoundNeverOrphans(t *testing.T) {
	d := NewDays([]string{"a"}, []string{"OverQuota"})
	for i := 1; i <= 3; i++ {
		d.Refuse("a", "OverQuota", t0.Add(time.Duration(i)*24*time.Hour))
	}
	// A failed write gives back an older day.
	d.Requeue("a", []*DayDelta{{Day: t0.Truncate(24 * time.Hour), Refused: map[string]int32{"OverQuota": 5}}})
	if n := d.TakeDropped(); n != 1 {
		t.Errorf("dropped %d, want the older day counted once", n)
	}
	// A newer day evicts the oldest kept, not itself.
	d.Refuse("a", "OverQuota", t0.Add(4*24*time.Hour))
	got := d.Take("a")
	if len(got) != 3 || !got[2].Day.Equal(t0.Add(4*24*time.Hour).Truncate(24*time.Hour)) || got[2].Refused["OverQuota"] != 1 {
		t.Fatalf("days %+v, want the three newest with the new day counted", got)
	}
	if n := d.TakeDropped(); n != 1 {
		t.Errorf("dropped %d, want the evicted day counted", n)
	}
}

func TestAddDayWindow(t *testing.T) {
	var daily *v1alpha1.PoolDaily
	day := t0.Truncate(24 * time.Hour)
	for i := range 40 {
		dd := &DayDelta{Day: day.Add(time.Duration(i) * 24 * time.Hour), Refused: map[string]int32{"OverQuota": int32(i)}}
		AddDay(&daily, dd)
	}
	if n := len(daily.Refused[0].Counts); n != v1alpha1.PoolHistoryDays || daily.Refused[0].Counts[0] != 10 {
		t.Fatalf("refused %v, want 30 days from day 10", daily.Refused[0].Counts)
	}
	for _, w := range daily.Waits {
		if len(w.Counts) != v1alpha1.PoolHistoryDays {
			t.Fatalf("wait counts %d, want one per day", len(w.Counts))
		}
	}
	// A day before the window is ignored; a count saturates.
	if AddDay(&daily, &DayDelta{Day: day, Refused: map[string]int32{"OverQuota": 1}}) {
		t.Fatal("a day before the window changes nothing")
	}
	AddDay(&daily, &DayDelta{Day: daily.End.Time, Refused: map[string]int32{"OverQuota": 2 * v1alpha1.MaxPoolDayCount}})
	if c := daily.Refused[0].Counts; c[len(c)-1] != v1alpha1.MaxPoolDayCount {
		t.Fatalf("count %d, want saturated at %d", c[len(c)-1], v1alpha1.MaxPoolDayCount)
	}
}

// The median is interpolated inside its bucket, as histogram_quantile does.
func TestMedianWait(t *testing.T) {
	counts := make([]int32, len(v1alpha1.WaitBucketSeconds)+1)
	if _, ok := MedianWait(counts); ok {
		t.Fatal("no wait, no median")
	}
	counts[0] = 2 // le 1 s
	counts[4] = 2 // 10 to 30 s
	// Rank 2 of 4: the end of the first bucket.
	if m, ok := MedianWait(counts); !ok || m != time.Second {
		t.Fatalf("median %v, want 1s", m)
	}
	counts[0] = 0
	// Rank 1 of 2, inside 10..30 s: half way, 20 s.
	if m, _ := MedianWait(counts); m != 20*time.Second {
		t.Fatalf("median %v, want 20s", m)
	}
	counts[4], counts[15] = 0, 3
	// Above the last bound: the last bound.
	if m, _ := MedianWait(counts); m != 24*time.Hour {
		t.Fatalf("median %v, want 24h", m)
	}
}
