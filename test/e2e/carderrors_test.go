package e2e

// No build tag: make test-unit checks these pure helpers without a cluster
// (carderrors_unit_test.go); the e2e build uses them in TestCardErrorHistory.

import (
	"fmt"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// slotStart is the start of slot i of a series.
func slotStart(f *v1alpha1.UsageSeries, i int) time.Time {
	return f.End.Add(-time.Duration(len(f.MemoryMiB)-1-i) * time.Duration(f.StepSeconds) * time.Second)
}

// slotWithXid is the start of the first slot that began at from or later and
// holds the Xid code and the memory: every poll in it read what was set
// before from. An older slot of the card, whatever it holds, is not it.
func slotWithXid(f *v1alpha1.UsageSeries, from time.Time, xid, mib int32) (time.Time, bool) {
	for i := range f.XidCode {
		if start := slotStart(f, i); !start.Before(from) && f.XidCode[i] == xid && f.MemoryMiB[i] == mib {
			return start, true
		}
	}
	return time.Time{}, false
}

// judgeCardErrors judges the slots after base (a slot whose polls read the
// counter before it rose) of a card whose activity series went away before
// alone, its error series staying. It returns how many slots began at alone
// or later, and what is wrong: the Xid code must be in every slot, the slots
// from alone on must have no memory and no use, and the new ECC errors must
// add up to ecc. With fewer than two slots from alone on it is too early to
// judge.
func judgeCardErrors(f *v1alpha1.UsageSeries, base, alone time.Time, xid, ecc int32) (int, error) {
	full := 0
	for i := range f.MemoryMiB {
		if !slotStart(f, i).Before(alone) {
			full++
		}
	}
	if full < 2 {
		return full, nil
	}
	if n := len(f.MemoryMiB); len(f.XidCode) != n || len(f.ECCUncorrected) != n {
		return full, fmt.Errorf("%d Xid and %d ECC slots, want %d of each", len(f.XidCode), len(f.ECCUncorrected), n)
	}
	var sum int32
	for i := range f.MemoryMiB {
		start := slotStart(f, i)
		if !start.After(base) {
			continue
		}
		if f.XidCode[i] != xid {
			return full, fmt.Errorf("slot %s has Xid %d, want %d", start.Format(time.TimeOnly), f.XidCode[i], xid)
		}
		if !start.Before(alone) && (f.MemoryMiB[i] != v1alpha1.NoReading || f.UtilizationPercent[i] != v1alpha1.NoReading) {
			return full, fmt.Errorf("slot %s has memory %d and use %d without any activity series, want no reading",
				start.Format(time.TimeOnly), f.MemoryMiB[i], f.UtilizationPercent[i])
		}
		sum += max(f.ECCUncorrected[i], 0)
	}
	if sum != ecc {
		return full, fmt.Errorf("%d new ECC errors since %s, want %d", sum, base.Format(time.TimeOnly), ecc)
	}
	return full, nil
}
