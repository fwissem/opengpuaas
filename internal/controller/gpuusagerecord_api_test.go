package controller

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Envtest tests of the GPUUsageRecord CRD's own rules (decision 16): they
// bind every writer, cluster administrators included.

var recordT0 = metav1.NewTime(time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC))

func recordAt(d time.Duration) *metav1.Time {
	t := metav1.NewTime(recordT0.Add(d))
	return &t
}

func usageInterval(start time.Duration, end *time.Duration) v1alpha1.UsageInterval {
	iv := v1alpha1.UsageInterval{Start: *recordAt(start), Team: "red", Level: "default", Kind: v1alpha1.KindTimed}
	if end != nil {
		iv.End = recordAt(*end)
		iv.CloseReason = v1alpha1.UsageCloseTeamChanged
	}
	return iv
}

func hours(h int) *time.Duration {
	d := time.Duration(h) * time.Hour
	return &d
}

// newUsageRecord is a record with one closed interval [0h, 1h) and one open
// from 1h.
func newUsageRecord(name string) *v1alpha1.GPUUsageRecord {
	return &v1alpha1.GPUUsageRecord{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1alpha1.GPUUsageRecordSpec{
			Reservation: v1alpha1.UsageReservationRef{Namespace: "ns-a", Name: "r1", UID: "0b7a1f6e-3c1d-4a51-9a59-3f1a2b3c4d5e"},
			Pool:        "gpu-a.example.com",
			Model:       "SIM-A-80GB",
			Memory:      resource.MustParse("20Gi"),
			QuotaTeam:   "red",
			Intervals:   []v1alpha1.UsageInterval{usageInterval(0, hours(1)), usageInterval(time.Hour, nil)},
		},
	}
}

// createRecord creates r and removes it at the end of the test.
func createRecord(t *testing.T, ctx context.Context, r *v1alpha1.GPUUsageRecord) {
	t.Helper()
	if err := adminClient.Create(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	// The cleanup runs after the test's cancel: keep the values, drop the cancel.
	t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), r) })
}

// updateRecord applies mutate to the stored record and returns the update's error.
func updateRecord(t *testing.T, ctx context.Context, name string, mutate func(*v1alpha1.GPUUsageRecord)) error {
	t.Helper()
	var r v1alpha1.GPUUsageRecord
	if err := adminClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: name}, &r); err != nil {
		t.Fatalf("get: %v", err)
	}
	mutate(&r)
	return adminClient.Update(ctx, &r)
}

func wantRuleRefused(t *testing.T, err error, message string) {
	t.Helper()
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), message) {
		t.Errorf("got %v, want an invalid error with %q", err, message)
	}
}

func TestGPUUsageRecordCreate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, tc := range []struct {
		name    string
		mutate  func(*v1alpha1.GPUUsageRecord)
		message string // empty: accepted
	}{
		{"one closed and one open", func(*v1alpha1.GPUUsageRecord) {}, ""},
		{"two open intervals", func(r *v1alpha1.GPUUsageRecord) {
			r.Spec.Intervals = append(r.Spec.Intervals, usageInterval(2*time.Hour, nil))
		}, "at most one open interval"},
		{"an ended record with an open interval", func(r *v1alpha1.GPUUsageRecord) {
			r.Spec.EndReason = v1alpha1.UsageEndDeleted
		}, "an ended record has no open interval"},
		{"an end before the start", func(r *v1alpha1.GPUUsageRecord) {
			r.Spec.Intervals[0].End = recordAt(-time.Minute)
		}, "end is not before start"},
		{"two intervals with one start", func(r *v1alpha1.GPUUsageRecord) {
			r.Spec.Intervals[1].Start = r.Spec.Intervals[0].Start
		}, "Duplicate value"},
		{"an unknown close reason", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Intervals[0].CloseReason = "Whim" }, "Unsupported value"},
		{"an unknown end reason", func(r *v1alpha1.GPUUsageRecord) { r.Spec.EndReason = "Whim" }, "Unsupported value"},
		{"an unknown kind", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Intervals[0].Kind = "Forever" }, "Unsupported value"},
		{"a weight with an exponent", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Intervals[0].CostPerGBHour = "1e3" }, "should match"},
		{"a priced interval", func(r *v1alpha1.GPUUsageRecord) {
			r.Spec.Intervals[0].CostPerGBHour, r.Spec.Intervals[0].PriceFrom = "0.5", recordAt(-time.Hour)
		}, ""},
		{"128 intervals", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Intervals = manyIntervals(128) }, ""},
		{"129 intervals", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Intervals = manyIntervals(129) }, "Too many"},
		{"no interval list", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Intervals = nil }, "Required value"},
		{"an empty interval list", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Intervals = []v1alpha1.UsageInterval{} }, "should have at least 1 items"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUsageRecord(fmt.Sprintf("create-%d", time.Now().UnixNano()))
			tc.mutate(r)
			err := adminClient.Create(ctx, r)
			if tc.message == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				_ = adminClient.Delete(ctx, r)
				return
			}
			wantRuleRefused(t, err, tc.message)
		})
	}
}

// manyIntervals are n closed intervals of a minute, but the last, open.
func manyIntervals(n int) []v1alpha1.UsageInterval {
	out := make([]v1alpha1.UsageInterval, 0, n)
	for i := range n {
		start := time.Duration(i) * time.Minute
		iv := usageInterval(start, nil)
		if i < n-1 {
			end := start + 30*time.Second
			iv = usageInterval(start, &end)
		}
		out = append(out, iv)
	}
	return out
}

func TestGPUUsageRecordUpdate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, tc := range []struct {
		name    string
		mutate  func(*v1alpha1.GPUUsageRecord)
		message string // empty: accepted
	}{
		{"the open interval changes", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Intervals[1].Team = "blue" }, ""},
		{"the open interval closes and a new one opens", func(r *v1alpha1.GPUUsageRecord) {
			r.Spec.Intervals[1].End, r.Spec.Intervals[1].CloseReason = recordAt(2*time.Hour), v1alpha1.UsageCloseTeamChanged
			r.Spec.Intervals = append(r.Spec.Intervals, usageInterval(2*time.Hour, nil))
		}, ""},
		{"a closed interval changes team", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Intervals[0].Team = "blue" }, "a closed interval is final"},
		{"a closed interval's end moves", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Intervals[0].End = recordAt(30 * time.Minute) }, "a closed interval is final"},
		{"a closed interval reopens", func(r *v1alpha1.GPUUsageRecord) {
			r.Spec.Intervals[0].End, r.Spec.Intervals[0].CloseReason = nil, ""
		}, "a closed interval is final"},
		{"an interval is removed", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Intervals = r.Spec.Intervals[1:] }, "an interval is never removed"},
		{"a closed interval is replaced", func(r *v1alpha1.GPUUsageRecord) {
			r.Spec.Intervals[0] = usageInterval(-time.Hour, hours(1))
		}, "an interval is never removed"},
		{"the reservation changes", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Reservation.Name = "r2" }, "reservation is immutable"},
		{"the pool changes", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Pool = "gpu-b.example.com" }, "pool is immutable"},
		{"the memory changes", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Memory = resource.MustParse("40Gi") }, "memory is immutable"},
		{"the model is removed", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Model = "" }, "model, cards and quotaTeam are immutable"},
		{"cards are added", func(r *v1alpha1.GPUUsageRecord) { r.Spec.Cards = 2 }, "model, cards and quotaTeam are immutable"},
		{"the quota team changes", func(r *v1alpha1.GPUUsageRecord) { r.Spec.QuotaTeam = "blue" }, "model, cards and quotaTeam are immutable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUsageRecord(fmt.Sprintf("update-%d", time.Now().UnixNano()))
			createRecord(t, ctx, r)
			err := updateRecord(t, ctx, r.Name, tc.mutate)
			if tc.message == "" {
				if err != nil {
					t.Errorf("refused: %v", err)
				}
				return
			}
			wantRuleRefused(t, err, tc.message)
		})
	}
}

// TestGPUUsageRecordUpdateFull runs the list rules at their largest: an
// update of a record of 128 intervals, the no-removal rule comparing 128
// with 128.
func TestGPUUsageRecordUpdateFull(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	r := newUsageRecord("full")
	r.Spec.Intervals = manyIntervals(128)
	createRecord(t, ctx, r)
	if err := updateRecord(t, ctx, r.Name, func(r *v1alpha1.GPUUsageRecord) {
		last := &r.Spec.Intervals[127]
		last.End, last.CloseReason = recordAt(200*time.Minute), v1alpha1.UsageCloseReleased
		r.Spec.EndReason = v1alpha1.UsageEndDeleted
	}); err != nil {
		t.Fatalf("closing the last of 128 intervals: %v", err)
	}
	wantRuleRefused(t, updateRecord(t, ctx, r.Name, func(r *v1alpha1.GPUUsageRecord) {
		r.Spec.Intervals = r.Spec.Intervals[1:]
	}), "an interval is never removed")
}

func TestGPUUsageRecordEndReasonIsFinal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	r := newUsageRecord("end-reason")
	createRecord(t, ctx, r)
	if err := updateRecord(t, ctx, r.Name, func(r *v1alpha1.GPUUsageRecord) {
		r.Spec.Intervals[1].End, r.Spec.Intervals[1].CloseReason = recordAt(2*time.Hour), v1alpha1.UsageCloseReleased
		r.Spec.EndReason = v1alpha1.UsageEndDeleted
	}); err != nil {
		t.Fatalf("ending the record: %v", err)
	}
	wantRuleRefused(t, updateRecord(t, ctx, r.Name, func(r *v1alpha1.GPUUsageRecord) { r.Spec.EndReason = v1alpha1.UsageEndExpired }), "a record's end reason is final")
	wantRuleRefused(t, updateRecord(t, ctx, r.Name, func(r *v1alpha1.GPUUsageRecord) { r.Spec.EndReason = "" }), "a record's end reason is final")
	wantRuleRefused(t, updateRecord(t, ctx, r.Name, func(r *v1alpha1.GPUUsageRecord) {
		r.Spec.Intervals = append(r.Spec.Intervals, usageInterval(3*time.Hour, nil))
	}), "an ended record has no open interval")
}

// TestGPUPoolDatesAreReadable: a date of spec.pricing or spec.maintenance
// that the API server takes, the controller reads. One it cannot read (the
// date-time format alone allows a lower-case t or z) would stop every read
// of the pool, and with it the billing records and the finalizers.
func TestGPUPoolDatesAreReadable(t *testing.T) {
	ctx := testCtx(t)
	for field, entry := range map[string]map[string]any{
		"pricing": {"costPerGBHour": "0.5"}, "maintenance": {"card": "GPU-0"},
	} {
		for date, ok := range map[string]bool{
			"2030-12-23T00:00:00Z": true, "2030-12-23T01:02:03.5Z": true, "2030-12-23T01:02:03+05:30": true, "2030-12-23T23:59:59-23:59": true,
			"2030-12-23t00:00:00Z": false, "2030-12-23T00:00:00z": false, "2030-12-23t00:00:00z": false, "2030-12-23 00:00:00Z": false,
			"2030-12-23T24:00:00Z": false, "2030-12-23T00:00:60Z": false, "2030-02-30T00:00:00Z": false, "2030-12-23T00:00:00+24:00": false,
			"2030-12-23T00:00:00": false, "2030-12-23": false,
		} {
			t.Run(field+" "+date, func(t *testing.T) {
				name := fmt.Sprintf("gpu-date-%d.example.com", time.Now().UnixNano())
				item := maps.Clone(entry)
				item["from"] = date
				gp := &unstructured.Unstructured{Object: map[string]any{
					"spec": map[string]any{"deviceClassName": name, "enabled": true, field: []any{item}}}}
				gp.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("GPUPool"))
				gp.SetName(name)
				err := adminClient.Create(ctx, gp)
				if err == nil {
					defer func() { _ = adminClient.Delete(context.WithoutCancel(ctx), gp) }()
					if rerr := adminClient.Get(ctx, client.ObjectKey{Name: name}, &v1alpha1.GPUPool{}); rerr != nil {
						t.Errorf("taken, and not readable: %v", rerr)
					}
				}
				if ok != (err == nil) || err != nil && !apierrors.IsInvalid(err) {
					t.Errorf("create: %v, want taken %v", err, ok)
				}
			})
		}
	}
}

func TestGPUPoolPricing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	from := metav1.NewTime(time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC))
	for _, tc := range []struct {
		name    string
		pricing []v1alpha1.PriceWeight
		message string // empty: accepted
	}{
		{"a GB weight", []v1alpha1.PriceWeight{{From: from, CostPerGBHour: "0.5"}}, ""},
		{"both weights", []v1alpha1.PriceWeight{{From: from, CostPerGBHour: "0.5", CostPerCardHour: "12.75"}}, ""},
		{"the largest weight", []v1alpha1.PriceWeight{{From: from, CostPerCardHour: "999999999.999999"}}, ""},
		{"no cost", []v1alpha1.PriceWeight{{From: from}}, "set costPerGBHour, costPerCardHour or both"},
		{"seven decimals", []v1alpha1.PriceWeight{{From: from, CostPerGBHour: "0.1234567"}}, "should match"},
		{"an exponent", []v1alpha1.PriceWeight{{From: from, CostPerGBHour: "1e3"}}, "should match"},
		{"a negative weight", []v1alpha1.PriceWeight{{From: from, CostPerCardHour: "-1"}}, "should match"},
		{"a leading zero", []v1alpha1.PriceWeight{{From: from, CostPerCardHour: "01"}}, "should match"},
		{"a quantity suffix", []v1alpha1.PriceWeight{{From: from, CostPerGBHour: "5k"}}, "should match"},
		{"two entries from one date", []v1alpha1.PriceWeight{
			{From: from, CostPerGBHour: "0.5"}, {From: from, CostPerGBHour: "0.6"},
		}, "Duplicate value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := fmt.Sprintf("gpu-price-%d.example.com", time.Now().UnixNano())
			gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(true), Default: new(false), Pricing: tc.pricing}}
			err := adminClient.Create(ctx, gp)
			if tc.message != "" {
				wantRuleRefused(t, err, tc.message)
				return
			}
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
			t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), gp) })
			// The controller's copy in the status, with its effective time.
			gp.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{{PriceWeight: tc.pricing[0], EffectiveFrom: from}}
			if err := adminClient.Status().Update(ctx, gp); err != nil {
				t.Errorf("status appliedPricing: %v", err)
			}
		})
	}
}
