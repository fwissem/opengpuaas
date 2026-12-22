package controller

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Envtest tests of the GPUUsageHistory and GPUPoolHistory CRDs' own rules
// (decision 38): they bind every writer, cluster administrators included.

func historySeries(n int, step time.Duration) *v1alpha1.UsageSeries {
	fill := func(v int32) []int32 { return slices.Repeat([]int32{v}, n) }
	return &v1alpha1.UsageSeries{StepSeconds: int32(step / time.Second), End: recordT0, MemoryMiB: fill(1), UtilizationPercent: fill(2)}
}

func newUsageHistory(name string) *v1alpha1.GPUUsageHistory {
	return &v1alpha1.GPUUsageHistory{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1alpha1.GPUUsageHistorySpec{
			Reservation: &v1alpha1.HistoryReservationRef{Name: name, UID: "0b7a1f6e-3c1d-4a51-9a59-3f1a2b3c4d5e"},
			Pool:        testDeviceClass,
			Fine:        historySeries(3, v1alpha1.HistoryFineStep),
		},
	}
}

func TestGPUUsageHistoryCreate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, tc := range []struct {
		name    string
		mutate  func(*v1alpha1.GPUUsageHistory)
		message string // empty: accepted
	}{
		{"a reservation's history", func(*v1alpha1.GPUUsageHistory) {}, ""},
		{"a card's history with power, temperature and state", func(h *v1alpha1.GPUUsageHistory) {
			h.Spec.Reservation, h.Spec.Card = nil, &v1alpha1.HistoryCardRef{ID: "node-a/gpu-0", Node: "node-a"}
			h.Spec.Fine.PowerWatts, h.Spec.Fine.TemperatureCelsius, h.Spec.Fine.State = []int32{-1, 300, 250}, []int32{40, 41, -1}, []int32{0, 1, 3}
		}, ""},
		{"full windows", func(h *v1alpha1.GPUUsageHistory) {
			h.Spec.Fine = historySeries(v1alpha1.HistoryFinePoints, v1alpha1.HistoryFineStep)
			h.Spec.Coarse = historySeries(v1alpha1.HistoryCoarsePoints, v1alpha1.HistoryCoarseStep)
		}, ""},
		{"no subject", func(h *v1alpha1.GPUUsageHistory) { h.Spec.Reservation = nil }, "exactly one subject"},
		{"two subjects", func(h *v1alpha1.GPUUsageHistory) { h.Spec.Card = &v1alpha1.HistoryCardRef{ID: "x"} }, "exactly one subject"},
		{"289 fine slots", func(h *v1alpha1.GPUUsageHistory) {
			h.Spec.Fine = historySeries(v1alpha1.HistoryFinePoints+1, v1alpha1.HistoryFineStep)
		}, "fine holds at most 288 slots"},
		{"337 coarse slots", func(h *v1alpha1.GPUUsageHistory) {
			h.Spec.Coarse = historySeries(v1alpha1.HistoryCoarsePoints+1, v1alpha1.HistoryCoarseStep)
		}, "Too many"},
		{"a coarse step not hourly", func(h *v1alpha1.GPUUsageHistory) {
			h.Spec.Coarse = historySeries(1, v1alpha1.HistoryFineStep)
		}, "coarse holds hourly slots"},
		{"a fine step under 30 s", func(h *v1alpha1.GPUUsageHistory) { h.Spec.Fine.StepSeconds = 10 }, "should be greater than or equal to 30"},
		{"a utilisation above 100", func(h *v1alpha1.GPUUsageHistory) { h.Spec.Fine.UtilizationPercent[0] = 101 }, "should be less than or equal to 100"},
		{"a memory below -1", func(h *v1alpha1.GPUUsageHistory) { h.Spec.Fine.MemoryMiB[0] = -2 }, "should be greater than or equal to -1"},
		{"unequal lengths", func(h *v1alpha1.GPUUsageHistory) { h.Spec.Fine.UtilizationPercent = []int32{1} }, "same length"},
		{"a power array of another length", func(h *v1alpha1.GPUUsageHistory) { h.Spec.Fine.PowerWatts = []int32{1} }, "same length"},
		{"a card's history with errors, at the bounds", func(h *v1alpha1.GPUUsageHistory) {
			h.Spec.Reservation, h.Spec.Card = nil, &v1alpha1.HistoryCardRef{ID: "node-a/gpu-0", Node: "node-a"}
			h.Spec.Fine.XidCode = []int32{-1, 0, v1alpha1.MaxHistoryXidCode}
			h.Spec.Fine.ECCUncorrected = []int32{-1, 0, v1alpha1.MaxHistoryECCErrors}
		}, ""},
		{"an Xid array of another length", func(h *v1alpha1.GPUUsageHistory) { h.Spec.Fine.XidCode = []int32{79} }, "same length"},
		{"an ECC array of another length", func(h *v1alpha1.GPUUsageHistory) { h.Spec.Fine.ECCUncorrected = []int32{1} }, "same length"},
		{"an Xid code above the bound", func(h *v1alpha1.GPUUsageHistory) {
			h.Spec.Fine.XidCode = []int32{1, 1, v1alpha1.MaxHistoryXidCode + 1}
		}, "should be less than or equal to 9999"},
		{"an ECC count below -1", func(h *v1alpha1.GPUUsageHistory) { h.Spec.Fine.ECCUncorrected = []int32{0, 0, -2} }, "should be greater than or equal to -1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUsageHistory("h-" + randomSuffix(t))
			tc.mutate(h)
			err := adminClient.Create(ctx, h)
			if err == nil {
				t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), h) })
			}
			if tc.message == "" {
				if err != nil {
					t.Fatalf("create: %v", err)
				}
				return
			}
			wantRuleRefused(t, err, tc.message)
		})
	}
}

func TestGPUUsageHistoryImmutable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, tc := range []struct {
		name    string
		mutate  func(*v1alpha1.GPUUsageHistory)
		message string
	}{
		{"the reservation's uid", func(h *v1alpha1.GPUUsageHistory) { h.Spec.Reservation.UID = "another" }, "reservation is immutable"},
		{"the subject", func(h *v1alpha1.GPUUsageHistory) {
			h.Spec.Reservation, h.Spec.Card = nil, &v1alpha1.HistoryCardRef{ID: "x"}
		}, "reservation is immutable"},
		{"the pool", func(h *v1alpha1.GPUUsageHistory) { h.Spec.Pool = testPoolB }, "pool is immutable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUsageHistory("h-" + randomSuffix(t))
			if err := adminClient.Create(ctx, h); err != nil {
				t.Fatalf("create: %v", err)
			}
			t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), h) })
			tc.mutate(h)
			wantRuleRefused(t, adminClient.Update(ctx, h), tc.message)
		})
	}
	// The series themselves change: that is the writer's job.
	h := newUsageHistory("h-" + randomSuffix(t))
	if err := adminClient.Create(ctx, h); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), h) })
	h.Spec.Fine.MemoryMiB, h.Spec.Fine.UtilizationPercent = append(h.Spec.Fine.MemoryMiB, 5), append(h.Spec.Fine.UtilizationPercent, 6)
	if err := adminClient.Update(ctx, h); err != nil {
		t.Errorf("appending a slot: %v", err)
	}
}

func TestGPUPoolHistoryCreate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hours := func(n int) []int32 { return slices.Repeat([]int32{1}, n) }
	for _, tc := range []struct {
		name    string
		mutate  func(*v1alpha1.GPUPoolHistory)
		message string
	}{
		{"full", func(*v1alpha1.GPUPoolHistory) {}, ""},
		{"721 hours", func(h *v1alpha1.GPUPoolHistory) {
			for _, c := range []*[]int32{&h.Spec.Hourly.CapacityMiB, &h.Spec.Hourly.HeldMiB, &h.Spec.Hourly.IdleMiB, &h.Spec.Hourly.UnavailableMiB} {
				*c = hours(v1alpha1.PoolHistoryHours + 1)
			}
		}, "Too many"},
		{"unequal lengths", func(h *v1alpha1.GPUPoolHistory) { h.Spec.Hourly.IdleMiB = hours(1) }, "same length"},
		{"unmeasured memory, at the bounds", func(h *v1alpha1.GPUPoolHistory) {
			h.Spec.Hourly.Unmeasured = &v1alpha1.PoolUnmeasured{End: recordT0, MemoryMiB: append(hours(717), -1, 0, v1alpha1.MaxPoolMemoryMiB)}
		}, ""},
		{"unmeasured memory of fewer hours, ending before", func(h *v1alpha1.GPUPoolHistory) {
			h.Spec.Hourly.Unmeasured = &v1alpha1.PoolUnmeasured{End: metav1.NewTime(recordT0.Add(-time.Hour)), MemoryMiB: hours(3)}
		}, ""},
		{"721 unmeasured hours", func(h *v1alpha1.GPUPoolHistory) {
			h.Spec.Hourly.Unmeasured = &v1alpha1.PoolUnmeasured{End: recordT0, MemoryMiB: hours(v1alpha1.PoolHistoryHours + 1)}
		}, "Too many"},
		{"an unmeasured memory below -1", func(h *v1alpha1.GPUPoolHistory) {
			h.Spec.Hourly.Unmeasured = &v1alpha1.PoolUnmeasured{End: recordT0, MemoryMiB: []int32{-2}}
		}, "should be greater than or equal to -1"},
		{"an unmeasured memory above the bound", func(h *v1alpha1.GPUPoolHistory) {
			h.Spec.Hourly.Unmeasured = &v1alpha1.PoolUnmeasured{End: recordT0, MemoryMiB: []int32{v1alpha1.MaxPoolMemoryMiB + 1}}
		}, "should be less than or equal to 268435455"},
		{"31 days", func(h *v1alpha1.GPUPoolHistory) {
			h.Spec.Daily.Refused[0].Counts = hours(v1alpha1.PoolHistoryDays + 1)
		}, "Too many"},
		{"a reason that is not a word", func(h *v1alpha1.GPUPoolHistory) { h.Spec.Daily.Refused[0].Reason = "a b" }, "should match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &v1alpha1.GPUPoolHistory{
				ObjectMeta: metav1.ObjectMeta{Name: "pool-" + randomSuffix(t)},
				Spec: v1alpha1.GPUPoolHistorySpec{
					Hourly: &v1alpha1.PoolHourly{StepSeconds: 3600, End: recordT0, CapacityMiB: hours(720), HeldMiB: hours(720),
						IdleMiB: hours(720), UnavailableMiB: hours(720)},
					Daily: &v1alpha1.PoolDaily{End: recordT0, Refused: []v1alpha1.PoolReasonDays{{Reason: "OverQuota", Counts: hours(30)}},
						Waits: []v1alpha1.PoolDayCounts{{Counts: hours(30)}}},
				},
			}
			tc.mutate(h)
			err := adminClient.Create(ctx, h)
			if err == nil {
				t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), h) })
			}
			if tc.message == "" {
				if err != nil {
					t.Fatalf("create: %v", err)
				}
				return
			}
			wantRuleRefused(t, err, tc.message)
		})
	}
}

// TestGPUUsageRecordNodeImmutable: the node of a record never changes.
func TestGPUUsageRecordNodeImmutable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r := newUsageRecord("node-" + randomSuffix(t))
	r.Spec.Node = "worker-1"
	createRecord(t, ctx, r)
	wantRuleRefused(t, updateRecord(t, ctx, r.Name, func(r *v1alpha1.GPUUsageRecord) { r.Spec.Node = "worker-2" }), "node is immutable")
	wantRuleRefused(t, updateRecord(t, ctx, r.Name, func(r *v1alpha1.GPUUsageRecord) { r.Spec.Node = "" }), "node is immutable")
}

// TestGPUReservationNodeColumn: oc get gpureservation shows the node by
// default (decision 38).
func TestGPUReservationNodeColumn(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "base", "crd", "opengpuaas.io_gpureservations.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	for _, v := range crd.Spec.Versions {
		i := slices.IndexFunc(v.AdditionalPrinterColumns, func(c apiextensionsv1.CustomResourceColumnDefinition) bool { return c.Name == "Node" })
		if i < 0 || v.AdditionalPrinterColumns[i].JSONPath != ".status.node" || v.AdditionalPrinterColumns[i].Priority != 0 {
			t.Errorf("CRD %s: printer columns %+v, want Node at .status.node shown by default", v.Name, v.AdditionalPrinterColumns)
		}
	}
}
