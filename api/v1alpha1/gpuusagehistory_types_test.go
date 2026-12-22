package v1alpha1

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// worst fills n slots with the widest value each column allows.
func worst(n int, v int32) []int32 { return slices.Repeat([]int32{v}, n) }

// worstMeta is the largest metadata the controller writes: the longest name
// and namespace, one owner reference, two labels.
func worstMeta() metav1.ObjectMeta {
	name := strings.Repeat("n", 253)
	return metav1.ObjectMeta{
		Name: name, Namespace: strings.Repeat("s", 63), UID: "0b7a1f6e-3c1d-4a51-9a59-3f1a2b3c4d5e", ResourceVersion: "123456789012",
		Labels: map[string]string{"opengpuaas.io/pool-hash": strings.Repeat("f", 16), "app.kubernetes.io/part-of": "opengpuaas"},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: GroupVersion.String(), Kind: "GPUReservation", Name: name,
			UID: "0b7a1f6e-3c1d-4a51-9a59-3f1a2b3c4d5e", Controller: new(true)}},
		CreationTimestamp: metav1.NewTime(time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)),
	}
}

func worstSeries(n int, step time.Duration) *UsageSeries {
	return &UsageSeries{
		StepSeconds: int32(step / time.Second), End: metav1.NewTime(time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)),
		MemoryMiB: worst(n, MaxHistoryMemoryMiB), UtilizationPercent: worst(n, 100), PowerWatts: worst(n, MaxHistoryPowerWatts),
		TemperatureCelsius: worst(n, MaxHistoryTemperature), State: worst(n, CardStateUnhealthy|CardStateMaintenance),
		XidCode: worst(n, MaxHistoryXidCode), ECCUncorrected: worst(n, MaxHistoryECCErrors),
	}
}

// TestUsageHistoryMaxSize: a full worst-case history, every array at its
// bound with the widest values, serialises under 24 KiB (docs/architecture.md
// section 5): 20 KiB before the Xid and ECC arrays of feature F3.
func TestUsageHistoryMaxSize(t *testing.T) {
	h := GPUUsageHistory{
		TypeMeta:   metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "GPUUsageHistory"},
		ObjectMeta: worstMeta(),
		Spec: GPUUsageHistorySpec{
			Card: &HistoryCardRef{ID: strings.Repeat("c", 128), Node: strings.Repeat("w", 253)},
			Pool: strings.Repeat("p", 253),
			Fine: worstSeries(HistoryFinePoints, HistoryFineStep), Coarse: worstSeries(HistoryCoarsePoints, HistoryCoarseStep),
		},
	}
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) >= 24<<10 {
		t.Errorf("worst-case GPUUsageHistory is %d bytes, want under 24 KiB", len(b))
	}
	t.Logf("worst-case GPUUsageHistory: %d bytes", len(b))
}

// TestPoolHistoryMaxSize: a full worst-case pool history serialises under
// 64 KiB, far from etcd's limit.
func TestPoolHistoryMaxSize(t *testing.T) {
	days := func() []int32 { return worst(PoolHistoryDays, MaxPoolDayCount) }
	d := &PoolDaily{End: metav1.NewTime(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))}
	for i := range MaxPoolRefusalReasons {
		d.Refused = append(d.Refused, PoolReasonDays{Reason: strings.Repeat("R", 30) + string(rune('A'+i%26)), Counts: days()})
	}
	for range len(WaitBucketSeconds) + 1 {
		d.Waits = append(d.Waits, PoolDayCounts{Counts: days()})
	}
	meta := worstMeta()
	meta.Namespace = ""
	h := GPUPoolHistory{
		TypeMeta:   metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "GPUPoolHistory"},
		ObjectMeta: meta,
		Spec: GPUPoolHistorySpec{
			Hourly: &PoolHourly{StepSeconds: 3600, End: d.End,
				CapacityMiB: worst(PoolHistoryHours, MaxPoolMemoryMiB), HeldMiB: worst(PoolHistoryHours, MaxPoolMemoryMiB),
				IdleMiB: worst(PoolHistoryHours, MaxPoolMemoryMiB), UnavailableMiB: worst(PoolHistoryHours, MaxPoolMemoryMiB),
				Unmeasured: &PoolUnmeasured{End: d.End, MemoryMiB: worst(PoolHistoryHours, MaxPoolMemoryMiB)}},
			Daily: d,
		},
	}
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) >= 64<<10 {
		t.Errorf("worst-case GPUPoolHistory is %d bytes, want under 64 KiB", len(b))
	}
	t.Logf("worst-case GPUPoolHistory: %d bytes", len(b))
}
