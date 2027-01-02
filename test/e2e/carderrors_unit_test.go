//go:build !e2e

package e2e

// Without the e2e tag only: the suite's list of scenarios holds no unit test
// of its helpers.

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

var cardErrorsT0 = time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

// cardErrorSlot is the start of slot i of the series of these tests.
func cardErrorSlot(i int) time.Time { return cardErrorsT0.Add(time.Duration(i) * 30 * time.Second) }

func cardErrorSeries(mem, xid, ecc []int32) *v1alpha1.UsageSeries {
	return &v1alpha1.UsageSeries{StepSeconds: 30, End: metav1.NewTime(cardErrorSlot(len(mem) - 1)),
		MemoryMiB: mem, UtilizationPercent: mem, XidCode: xid, ECCUncorrected: ecc}
}

func TestSlotWithXid(t *testing.T) {
	// An earlier run left 79 on the card, then nothing, then this run's.
	f := cardErrorSeries([]int32{1024, -1, 1024, 1024}, []int32{79, -1, 79, 79}, []int32{-1, -1, -1, 0})
	for _, tc := range []struct {
		name string
		from time.Time
		want int // -1: none
	}{
		// The slot of the change can hold both readings: never the base.
		{"the first after the change, not the newest", cardErrorSlot(1), 2},
		{"a slot that began before the change does not count", cardErrorSlot(3).Add(time.Second), -1},
		{"a slot that began at the change counts", cardErrorSlot(3), 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := slotWithXid(f, tc.from, 79, 1024)
			if ok != (tc.want >= 0) || (ok && !got.Equal(cardErrorSlot(tc.want))) {
				t.Errorf("slot %v, %v; want slot %d", got, ok, tc.want)
			}
		})
	}
	old := cardErrorSeries([]int32{1024, -1, -1}, []int32{79, -1, -1}, nil)
	if got, ok := slotWithXid(old, cardErrorSlot(1), 79, 1024); ok {
		t.Errorf("slot %v of the earlier run taken for this one's", got)
	}
	if got, ok := slotWithXid(cardErrorSeries([]int32{1024}, nil, nil), cardErrorSlot(0), 79, 1024); ok {
		t.Errorf("slot %v without any Xid array", got)
	}
}

// TestJudgeCardErrors: slot 1 is the base, the errors stand alone from slot
// 3 on, slot 2 is the change (partly read before it). Slot 0 is an older
// run's.
func TestJudgeCardErrors(t *testing.T) {
	mem := []int32{9216, 1024, 1024, -1, -1}
	xid := []int32{43, 79, 79, 79, 79}
	for _, tc := range []struct {
		name          string
		mem, xid, ecc []int32
		full          int
		wrong         string // "": right
	}{
		{"seen in the slot of the change", mem, xid, []int32{9, 5, 2, 0, 0}, 2, ""},
		{"seen in the slot after it", mem, xid, []int32{9, -1, 0, 2, 0}, 2, ""},
		{"too early", mem[:4], xid[:4], []int32{9, 5, 0, 0}, 1, ""},
		{"the counter stored as errors", mem, xid, []int32{9, 5, 7, 7, 7}, 2, "21 new ECC errors"},
		{"counted twice", mem, xid, []int32{9, 5, 2, 2, 0}, 2, "4 new ECC errors"},
		{"not counted", mem, xid, []int32{9, 5, 0, 0, 0}, 2, "0 new ECC errors"},
		{"the count lost with the activity", mem, xid, []int32{9, 5, -1, -1, -1}, 2, "0 new ECC errors"},
		{"no ECC array", mem, xid, nil, 2, "ECC"},
		{"the code lost with the activity", mem, []int32{43, 79, 79, -1, -1}, []int32{9, 5, 2, 0, 0}, 2, "Xid -1"},
		{"no Xid array", mem, nil, []int32{9, 5, 2, 0, 0}, 2, "Xid"},
		{"another code", mem, []int32{43, 79, 79, 79, 0}, []int32{9, 5, 2, 0, 0}, 2, "Xid 0"},
		{"no activity shown as 0", []int32{9216, 1024, 1024, 0, 0}, xid, []int32{9, 5, 2, 0, 0}, 2, "memory 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full, err := judgeCardErrors(cardErrorSeries(tc.mem, tc.xid, tc.ecc), cardErrorSlot(1), cardErrorSlot(3), 79, 2)
			if full != tc.full {
				t.Errorf("%d slots of errors alone, want %d", full, tc.full)
			}
			if (err == nil) != (tc.wrong == "") || (err != nil && !strings.Contains(err.Error(), tc.wrong)) {
				t.Errorf("judged %v, want %q", err, tc.wrong)
			}
		})
	}
}
