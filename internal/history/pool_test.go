package history

import (
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const hour = time.Hour

// The hourly sample is the time-weighted mean of the publisher's samples:
// each value holds until the next sample, and the last one to the hour's
// end.
func TestPoolSamplerHourlyRollUp(t *testing.T) {
	s := NewPoolSampler(hour)
	s.Sample("a", t0, PoolValues{80, 0, 0, 0, 0})
	s.Sample("a", t0.Add(15*time.Minute), PoolValues{80, 40, 20, 0, 0})
	s.Sample("a", t0.Add(45*time.Minute), PoolValues{80, 40, 0, 10, 20})
	s.Close(t0.Add(hour))
	got := s.Take()["a"]
	// held: 0 for 15 min, then 40 for 45 min = 30; idle 20 for 30 min = 10;
	// unavailable 10 for 15 min = 2.5, rounded 3; unmeasured 20 for 15 min.
	if len(got) != 1 || !got[0].Slot.Equal(t0) || got[0].Values != [5]int32{80, 30, 10, 3, 5} {
		t.Fatalf("closed %+v, want slot %v with 80, 30, 10, 3, 5", got, t0)
	}
	// The next hour starts with the last value, without a new sample.
	s.Close(t0.Add(2 * hour))
	if got := s.Take()["a"]; len(got) != 1 || got[0].Values != [5]int32{80, 40, 0, 10, 20} {
		t.Fatalf("next hour %+v, want the last value held", got)
	}
}

func TestPutHourlyBounded(t *testing.T) {
	var h *v1alpha1.PoolHourly
	for i := range 1000 {
		PutHourly(&h, hour, t0.Add(time.Duration(i)*hour), [5]int32{int32(i), 1, 2, 3, int32(i)})
	}
	if len(h.CapacityMiB) != v1alpha1.PoolHistoryHours || len(h.UnavailableMiB) != v1alpha1.PoolHistoryHours ||
		!h.End.Time.Equal(t0.Add(999*hour)) || h.CapacityMiB[0] != 1000-v1alpha1.PoolHistoryHours {
		t.Fatalf("hourly: %d slots, end %v, first %d", len(h.CapacityMiB), h.End, h.CapacityMiB[0])
	}
	if u := h.Unmeasured; u == nil || !u.End.Equal(&h.End) || !slices.Equal(u.MemoryMiB, h.CapacityMiB) {
		t.Fatalf("unmeasured %+v, want the same hours as the others", u)
	}
	if PutHourly(&h, hour, t0.Add(999*hour), [5]int32{9, 9, 9, 9, 9}) {
		t.Fatal("an hour already stored is not rewritten")
	}
}

// putUnaware stores an hour as a controller that does not know the unmeasured
// memory: it neither sees nor touches it.
func putUnaware(h *v1alpha1.PoolHourly, slot time.Time) {
	r := ring{end: &h.End, cols: []*[]int32{&h.CapacityMiB, &h.HeldMiB, &h.IdleMiB, &h.UnavailableMiB}, optional: make([]bool, 4)}
	r.put(time.Duration(h.StepSeconds)*time.Second, v1alpha1.PoolHistoryHours, slot, []int32{80, 40, 0, 0})
}

// TestUnmeasuredHours: an hour nobody recorded the unmeasured memory of reads
// -1, never 0, and every value stays at its hour: in a history begun before it
// was kept, after a gap, and when a controller that does not know it wrote in
// between, also once the ring is full and slides.
func TestUnmeasuredHours(t *testing.T) {
	at := func(i int) time.Time { return t0.Add(time.Duration(i) * hour) }
	known := func(i int, v int32) func(*v1alpha1.PoolHourly) {
		return func(h *v1alpha1.PoolHourly) { PutHourly(&h, hour, at(i), [5]int32{80, 40, 0, 0, v}) }
	}
	unaware := func(from, n int) func(*v1alpha1.PoolHourly) {
		return func(h *v1alpha1.PoolHourly) {
			for i := range n {
				putUnaware(h, at(from+i))
			}
		}
	}
	const full = v1alpha1.PoolHistoryHours
	for _, tc := range []struct {
		name  string
		steps []func(*v1alpha1.PoolHourly)
		hours int
		// last are the newest values; every older one is -1.
		last []int32
	}{
		{"never kept", []func(*v1alpha1.PoolHourly){unaware(0, 3)}, 3, nil},
		{"begun before it was kept", []func(*v1alpha1.PoolHourly){unaware(0, 3), known(3, 0), known(4, 40)}, 5, []int32{0, 40}},
		{"a gap", []func(*v1alpha1.PoolHourly){known(0, 7), known(3, 0)}, 4, []int32{7, -1, -1, 0}},
		{"an unaware writer after it", []func(*v1alpha1.PoolHourly){known(0, 7), known(1, 0), unaware(2, 2)}, 4, []int32{7, 0, -1, -1}},
		{"an unaware writer in between", []func(*v1alpha1.PoolHourly){known(0, 7), unaware(1, 2), known(3, 5)}, 4, []int32{7, -1, -1, 5}},
		{"full, then an unaware writer", []func(*v1alpha1.PoolHourly){unaware(0, full-1), known(full-1, 7), unaware(full, 2)}, full, []int32{7, -1, -1}},
		{"gone from the ring under an unaware writer", []func(*v1alpha1.PoolHourly){known(0, 7), unaware(1, full)}, full, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &v1alpha1.PoolHourly{StepSeconds: 3600}
			for _, step := range tc.steps {
				step(h)
			}
			want := append(fill(tc.hours-len(tc.last)), tc.last...)
			if got := UnmeasuredHours(h); len(h.CapacityMiB) != tc.hours || !slices.Equal(got, want) {
				t.Errorf("%d hours, unmeasured ends %v (%d values), want %v after -1", len(h.CapacityMiB), got[max(len(got)-6, 0):], len(got), tc.last)
			}
		})
	}
	if got := UnmeasuredHours(nil); len(got) != 0 {
		t.Errorf("no history: %v", got)
	}
}

// TestPutHourlyKeepsThePair: the unmeasured memory is stored only with the held
// memory of its own sample, so it never exceeds what the hour says was held: a
// late sample adds nothing to an hour stored without it, nor to one before the
// ring.
func TestPutHourlyKeepsThePair(t *testing.T) {
	h := &v1alpha1.PoolHourly{StepSeconds: 3600}
	putUnaware(h, t0) // 40 held
	late := [5]int32{80, 80, 0, 0, 80}
	for _, slot := range []time.Time{t0, t0.Add(-hour)} {
		if PutHourly(&h, hour, slot, late) {
			t.Errorf("the sample of %v changed the history", slot)
		}
	}
	if got := UnmeasuredHours(h); !slices.Equal(h.HeldMiB, []int32{40}) || !slices.Equal(got, []int32{-1}) || h.Unmeasured != nil {
		t.Errorf("held %v, unmeasured %v (%+v); want 40 held and nothing known", h.HeldMiB, got, h.Unmeasured)
	}
	// The same sample again gives the hour its figure, once.
	same := [5]int32{80, 40, 0, 0, 30}
	again := h.DeepCopy()
	if !PutHourly(&again, hour, t0, same) || PutHourly(&again, hour, t0, same) || !slices.Equal(UnmeasuredHours(again), []int32{30}) {
		t.Errorf("the hour's own sample: unmeasured %v, want 30 stored once", UnmeasuredHours(again))
	}
	// An end off the hours of the others tells no hour.
	again.Unmeasured.End = metav1.NewTime(t0.Add(50 * time.Minute))
	putUnaware(again, t0.Add(hour))
	if got := UnmeasuredHours(again); !slices.Equal(got, []int32{-1, -1}) {
		t.Errorf("an end off the hours: unmeasured %v, want -1 -1", got)
	}
	// An hour the ring filled as a gap takes the whole sample.
	putUnaware(h, t0.Add(2*hour))
	if !PutHourly(&h, hour, t0.Add(hour), late) || !slices.Equal(h.HeldMiB, []int32{40, 80, 40}) || !slices.Equal(UnmeasuredHours(h), []int32{-1, 80, -1}) {
		t.Errorf("a gap filled: held %v, unmeasured %v", h.HeldMiB, UnmeasuredHours(h))
	}
}

// TestUnmeasuredHoursOfAnotherStep: the hours of a pool are 6 minutes long on a
// development cluster, and a change of step starts every column again.
func TestUnmeasuredHoursOfAnotherStep(t *testing.T) {
	const short = 6 * time.Minute
	var h *v1alpha1.PoolHourly
	PutHourly(&h, hour, t0, [5]int32{80, 40, 0, 0, 9})
	for i, v := range []int32{1, 2, 3} {
		PutHourly(&h, short, t0.Add(hour+time.Duration(i)*short), [5]int32{80, 40, 0, 0, v})
	}
	if got := UnmeasuredHours(h); h.StepSeconds != 360 || !slices.Equal(got, []int32{1, 2, 3}) || !slices.Equal(h.Unmeasured.MemoryMiB, got) {
		t.Errorf("step %d s, unmeasured %v (%+v), want 1 2 3 alone", h.StepSeconds, got, h.Unmeasured)
	}
	// The ends now differ by less than an hour.
	putUnaware(h, t0.Add(hour+3*short))
	putUnaware(h, t0.Add(hour+4*short))
	if got := UnmeasuredHours(h); !slices.Equal(got, []int32{1, 2, 3, -1, -1}) {
		t.Errorf("after an unaware writer: %v, want 1 2 3 -1 -1", got)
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
