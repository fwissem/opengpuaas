package controller

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// TestRefusedCarriesNoPoolRules: a request that waited, so that an earlier
// reconcile wrote PoolAccess or WithinQuota, and is then refused keeps neither.
// The verdict is from before the refusal, and nothing judges it again while
// the request is refused.
func TestRefusedCarriesNoPoolRules(t *testing.T) {
	var (
		open   = poolRulesState{team: "red", access: pools.Access{Open: true, Why: v1alpha1.UsageAccessDefault}}
		closed = poolRulesState{team: "red", access: pools.Access{Why: v1alpha1.UsageAccessNotGranted}}
		unread = poolRulesState{team: "red", accessErr: errCopyBehind}
		over   = poolRulesState{team: "red", access: open.access, usageRead: true, over: v1alpha1.ReasonOverQuota, overMsg: "over"}
	)
	type change func(*GPUReservationReconciler, *v1alpha1.GPUReservation)
	silent := func(*GPUReservationReconciler, *v1alpha1.GPUReservation) {} // the controller's copy is behind: no phase, no word (copyBehind)
	pending := func(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation) {
		r.setPending(ga, v1alpha1.ReasonNoDevicePublished, "waits")
	}
	shape := func(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation) {
		r.refuseShape(ga, v1alpha1.ReasonTooManyCards, "too many")
	}
	// step is one reconcile from the stored status, as reconcile ends it. A
	// refusal of admission ends before the pool rules (rules nil).
	step := func(t *testing.T, p *billedPath, from *v1alpha1.GPUReservation, do change, rules *poolRulesState) {
		t.Helper()
		r := *p.r
		r.events = &eventBuffer{target: r.recorder}
		ga := from.DeepCopy()
		do(&r, ga)
		if rules != nil {
			r.applyPoolRules(ga, *rules, nil)
		}
		if _, err := r.finish(t.Context(), from, ga, ctrl.Result{}, nil); err != nil {
			t.Fatal(err)
		}
	}
	check := func(t *testing.T, ga *v1alpha1.GPUReservation) {
		t.Helper()
		if ga.Status.Phase != v1alpha1.PhaseFailed {
			t.Fatalf("not refused: %s", describe(ga))
		}
		for _, typ := range []string{v1alpha1.ConditionPoolAccess, v1alpha1.ConditionWithinQuota} {
			if c := meta.FindStatusCondition(ga.Status.Conditions, typ); c != nil {
				t.Errorf("refused request carries %s=%s: %s", typ, c.Status, describe(ga))
			}
		}
	}
	for _, tc := range []struct {
		name   string
		wait   change
		waited poolRulesState
		refuse change
		rules  *poolRulesState
	}{
		{"held without a word, then a shape no node has", silent, open, shape, &open},
		{"pending, then a shape no node has", pending, open, shape, &open},
		{"pool closed, then opened and refused", pending, closed, shape, &open},
		{"access unreadable, then refused", pending, unread, shape, &open},
		{"over quota, then refused", pending, over, func(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation) {
			r.overQuota(ga, v1alpha1.ReasonOverQuota, "over")
		}, &over},
		{"another's claim of its name", pending, over, func(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation) {
			r.conflict(ga, "taken")
		}, &over},
		{"refused by admission on the next look", silent, open, func(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation) {
			r.reject(ga, v1alpha1.ReasonNoLevel, "no level")
		}, nil},
		{"refused, its namespace without a team", pending, open, shape, &poolRulesState{skip: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newBilledPath(t, [3]time.Duration{})
			step(t, p, p.api.ga, tc.wait, &tc.waited)
			if meta.FindStatusCondition(p.api.ga.Status.Conditions, v1alpha1.ConditionPoolAccess) == nil {
				t.Fatalf("no PoolAccess while it waits: %s", describe(p.api.ga))
			}
			step(t, p, p.api.ga, tc.refuse, tc.rules)
			check(t, p.api.ga)
		})
	}

	t.Run("the write of the refusal conflicts", func(t *testing.T) {
		p := newBilledPath(t, [3]time.Duration{})
		step(t, p, p.api.ga, pending, &open)
		stale := p.api.ga.DeepCopy()
		p.api.stamp(p.api.ga, "kubectl", "", "{}") // edited meanwhile
		step(t, p, stale, shape, &open)
		if p.api.ga.Status.Phase != v1alpha1.PhasePending {
			t.Fatalf("written over a change: %s", describe(p.api.ga))
		}
		step(t, p, p.api.ga, shape, &open)
		check(t, p.api.ga)
	})
	t.Run("a refusal stored before a restart", func(t *testing.T) {
		p := newBilledPath(t, [3]time.Duration{})
		p.r.overQuota(p.api.ga, v1alpha1.ReasonOverQuota, "over")
		setCondition(p.api.ga, v1alpha1.ConditionPoolAccess, metav1.ConditionTrue, v1alpha1.ReasonPoolOpen, "open")
		step(t, p, p.api.ga, silent, &open) // final: the reconcile leaves the refusal as it is
		check(t, p.api.ga)
	})
	t.Run("refused, then it fits", func(t *testing.T) {
		p := newBilledPath(t, [3]time.Duration{})
		step(t, p, p.api.ga, pending, &open)
		step(t, p, p.api.ga, shape, &open)
		step(t, p, p.api.ga, pending, &open)
		if !hasCondition(p.api.ga, v1alpha1.ConditionPoolAccess, metav1.ConditionTrue, v1alpha1.ReasonPoolOpen) {
			t.Errorf("no PoolAccess once it waits again: %s", describe(p.api.ga))
		}
	})
}
