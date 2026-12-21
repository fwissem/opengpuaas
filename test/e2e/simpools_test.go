package e2e

// No build tag: make test-unit runs this pure helper's test without a
// cluster; the e2e build uses it in allPoolsAligned and waitMIGHeld.

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// simPoolsState reports whether gps hold every pool of want (pool: the mode
// its driver must be detected at) at that mode, with MIGModeMismatch True
// with reason when the mode is held, else False Aligned; an empty want
// never passes. Any other GPUPool must be one the controller reports
// unlisted (Listed False NotInPoolList for its generation): it writes no MIG
// status for those. On the labs that is the A100 pool of the lab's own
// install, kept beside the gate's install, whose pool list does not name it.
// A pool is never left out for publishing nothing.
func simPoolsState(gps []v1alpha1.GPUPool, want map[string]string, held, reason string) (bool, string) {
	ok := len(want) > 0
	var seen []string
	got := map[string]*v1alpha1.GPUPool{}
	for i := range gps {
		gp := &gps[i]
		if _, sim := want[gp.Name]; sim {
			got[gp.Name] = gp
			continue
		}
		l := meta.FindStatusCondition(gp.Status.Conditions, v1alpha1.PoolConditionListed)
		if l == nil || l.Status != metav1.ConditionFalse || l.Reason != v1alpha1.PoolReasonNotInPoolList || l.ObservedGeneration != gp.Generation {
			ok = false
			seen = append(seen, fmt.Sprintf("%s=not simulated, not reported unlisted (Listed %v)", gp.Name, l))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		gp := got[name]
		if gp == nil {
			ok = false
			seen = append(seen, name+"=missing")
			continue
		}
		c := meta.FindStatusCondition(gp.Status.Conditions, v1alpha1.ConditionMIGModeMismatch)
		seen = append(seen, fmt.Sprintf("%s=%s/%v", name, gp.Status.MIGMode, c))
		status, why := metav1.ConditionFalse, v1alpha1.MIGReasonAligned
		if want[name] == held {
			status, why = metav1.ConditionTrue, reason
		}
		if gp.Status.MIGMode != want[name] || c == nil || c.Status != status || c.Reason != why {
			ok = false
		}
	}
	return ok, strings.Join(seen, " ")
}

func TestSimPoolsState(t *testing.T) {
	const (
		poolA = "gpu-a.example.com"
		poolB = "gpu-b.example.com"
		poolC = "gpu-c.example.com"
		a100  = "nvidia-a100-sxm4-80gb.gpu.nvidia.com"
	)
	st, dy, none := v1alpha1.MIGModeStatic, v1alpha1.MIGModeDynamic, v1alpha1.MIGModeNone
	setDyn, setSt := v1alpha1.MIGReasonSettingDynamic, v1alpha1.MIGReasonSettingStatic
	// The simulated inventory of simPoolModes, by the mode the drivers run.
	wantStatic := map[string]string{poolA: st, poolB: st, poolC: none}
	wantDynamic := map[string]string{poolA: dy, poolB: dy, poolC: dy}

	mismatch := func(s metav1.ConditionStatus, reason string) *metav1.Condition {
		return &metav1.Condition{Type: v1alpha1.ConditionMIGModeMismatch, Status: s, Reason: reason}
	}
	aligned := mismatch(metav1.ConditionFalse, v1alpha1.MIGReasonAligned)
	listed := func(s metav1.ConditionStatus, reason string, generation int64) *metav1.Condition {
		return &metav1.Condition{Type: v1alpha1.PoolConditionListed, Status: s, Reason: reason, ObservedGeneration: generation}
	}
	pool := func(name, mode string, conds ...*metav1.Condition) v1alpha1.GPUPool {
		gp := v1alpha1.GPUPool{}
		gp.Name, gp.Generation, gp.Status.MIGMode = name, 1, mode
		for _, c := range conds {
			gp.Status.Conditions = append(gp.Status.Conditions, *c)
		}
		return gp
	}
	// The lab's own A100 pool as the controller reports it during a gate.
	labPool := pool(a100, "", listed(metav1.ConditionFalse, v1alpha1.PoolReasonNotInPoolList, 1))
	pools := func(gps ...v1alpha1.GPUPool) []v1alpha1.GPUPool { return gps }
	staticOK := pools(pool(poolA, st, aligned), pool(poolB, st, aligned), pool(poolC, none, aligned))
	dynamicOK := pools(pool(poolA, dy, aligned), pool(poolB, dy, aligned), pool(poolC, dy, aligned))
	allNone := pools(pool(poolA, none, aligned), pool(poolB, none, aligned), pool(poolC, none, aligned))
	with := func(gps []v1alpha1.GPUPool, extra ...v1alpha1.GPUPool) []v1alpha1.GPUPool {
		return append(slices.Clone(gps), extra...)
	}

	tests := []struct {
		name         string
		gps          []v1alpha1.GPUPool
		want         map[string]string
		held, reason string
		expected     bool
	}{
		{name: "static aligned beside the unlisted lab pool", gps: with(staticOK, labPool), want: wantStatic, expected: true},
		{name: "dynamic aligned beside the unlisted lab pool", gps: with(dynamicOK, labPool), want: wantDynamic, expected: true},
		{name: "dynamic asked, every pool none", gps: with(allNone, labPool), want: wantDynamic},
		{name: "static asked, every pool none", gps: allNone, want: wantStatic},
		{name: "no pool at all", gps: nil, want: wantStatic},
		{name: "empty inventory", gps: staticOK, want: map[string]string{}},
		{name: "pool b missing", gps: with(pools(staticOK[0], staticOK[2]), labPool), want: wantStatic},
		{name: "pool a without status", gps: with(pools(pool(poolA, "")), staticOK[1:]...), want: wantStatic},
		{name: "pool a without mismatch condition", gps: with(pools(pool(poolA, st)), staticOK[1:]...), want: wantStatic},
		{name: "pool c static where none is expected", gps: pools(staticOK[0], staticOK[1], pool(poolC, st, aligned)), want: wantStatic},
		{name: "pool a aligned with another reason", gps: with(pools(pool(poolA, st, mismatch(metav1.ConditionFalse, setDyn))), staticOK[1:]...), want: wantStatic},
		{
			name: "extra pool listed", want: wantStatic,
			gps: with(staticOK, pool(a100, "", listed(metav1.ConditionTrue, v1alpha1.PoolReasonInPoolList, 1))),
		},
		{name: "extra pool without listed condition", gps: with(staticOK, pool(a100, "")), want: wantStatic},
		{
			name: "extra pool unlisted for an old generation", want: wantStatic,
			gps: with(staticOK, pool(a100, "", listed(metav1.ConditionFalse, v1alpha1.PoolReasonNotInPoolList, 0))),
		},
		{
			name: "static held by the dynamic setting", want: wantStatic, held: st, reason: setDyn, expected: true,
			gps: pools(pool(poolA, st, mismatch(metav1.ConditionTrue, setDyn)), pool(poolB, st, mismatch(metav1.ConditionTrue, setDyn)),
				pool(poolC, none, aligned), labPool),
		},
		{
			name: "static held, pool b stuck at dynamic", want: wantStatic, held: st, reason: setDyn,
			gps: pools(pool(poolA, st, mismatch(metav1.ConditionTrue, setDyn)), pool(poolB, dy, aligned), pool(poolC, none, aligned), labPool),
		},
		{
			name: "static held, pool c held too", want: wantStatic, held: st, reason: setDyn,
			gps: pools(pool(poolA, st, mismatch(metav1.ConditionTrue, setDyn)), pool(poolB, st, mismatch(metav1.ConditionTrue, setDyn)),
				pool(poolC, none, mismatch(metav1.ConditionTrue, setDyn)), labPool),
		},
		{
			name: "dynamic held by the static setting", want: wantDynamic, held: dy, reason: setSt, expected: true,
			gps: pools(pool(poolA, dy, mismatch(metav1.ConditionTrue, setSt)), pool(poolB, dy, mismatch(metav1.ConditionTrue, setSt)),
				pool(poolC, dy, mismatch(metav1.ConditionTrue, setSt)), labPool),
		},
		{name: "dynamic held asked, every pool none", gps: with(allNone, labPool), want: wantDynamic, held: dy, reason: setSt},
		{
			name: "static held with the wrong reason", want: wantStatic, held: st, reason: setDyn,
			gps: pools(pool(poolA, st, mismatch(metav1.ConditionTrue, v1alpha1.MIGReasonMixed)), pool(poolB, st, mismatch(metav1.ConditionTrue, setDyn)),
				pool(poolC, none, aligned)),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, seen := simPoolsState(tt.gps, tt.want, tt.held, tt.reason)
			if got != tt.expected {
				t.Errorf("simPoolsState = %v, want %v (%s)", got, tt.expected, seen)
			}
		})
	}
}
