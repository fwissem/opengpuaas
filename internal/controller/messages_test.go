package controller

import (
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// TestConditionMessagesSayReservationWithUTCTimes: the condition messages a
// person reads say "reservation", never "assignment", and carry every time
// as a full UTC date-time, also when the held-back renewal time is not UTC.
func TestConditionMessagesSayReservationWithUTCTimes(t *testing.T) {
	pending := time.Date(2026, 12, 3, 12, 0, 0, 0, time.FixedZone("plus2", 2*3600))
	const pendingText = "an expiry at 2026-12-03T10:00:00Z"
	expires := metav1.NewTime(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))
	newGA := func() *v1alpha1.GPUReservation {
		return &v1alpha1.GPUReservation{
			ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
			Spec:       v1alpha1.GPUReservationSpec{Pool: "p"},
			Status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved, ExpiresAt: &expires, Team: "t",
				Conditions: []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonReserved}}},
		}
	}
	for _, tc := range []struct {
		name  string
		apply func(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation)
		cond  string
		want  string
	}{
		{"team access off", func(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation) {
			r.applyTeamState(ga, teamAccessState{status: metav1.ConditionFalse, reason: v1alpha1.ReasonTeamDisabled}, &pending)
		}, v1alpha1.ConditionTeamAccess, "this reservation keeps running until it expires at 2026-12-03T09:00:00Z; it cannot be renewed and new reservations wait"},
		{"pool access off", func(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation) {
			r.applyPoolRules(ga, poolRulesState{team: "t", access: pools.Access{Why: "none"}}, &pending)
		}, v1alpha1.ConditionPoolAccess, "this reservation keeps running until it expires at 2026-12-03T09:00:00Z; it cannot be renewed"},
		{"pool off", func(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation) {
			r.applyPoolState(ga, false, poolGate{}, nil, &pending)
		}, v1alpha1.ConditionPoolEnabled, "this reservation keeps running until it expires at 2026-12-03T09:00:00Z; it cannot be renewed and new reservations wait"},
		{"expired", func(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation) {
			r.applyExpiry(ga, true)
		}, v1alpha1.ConditionExpired, "the reservation expired at 2026-12-03T09:00:00Z; unless renewed, it will be deleted at "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGraceReconciler(DefaultExpiryGrace)
			r.recorder = record.NewFakeRecorder(16)
			ga := newGA()
			tc.apply(r, ga)
			c := meta.FindStatusCondition(ga.Status.Conditions, tc.cond)
			if c == nil {
				t.Fatalf("no %s condition", tc.cond)
			}
			if !strings.Contains(c.Message, tc.want) {
				t.Errorf("message %q lacks %q", c.Message, tc.want)
			}
			if strings.Contains(strings.ToLower(c.Message), "assignment") {
				t.Errorf("message %q says assignment", c.Message)
			}
			if tc.name != "expired" && !strings.Contains(c.Message, pendingText) {
				t.Errorf("message %q lacks the UTC time %q", c.Message, pendingText)
			}
		})
	}
}
