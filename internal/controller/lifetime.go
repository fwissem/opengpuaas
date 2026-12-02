package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// Lifetime reservations (docs/architecture.md section 5, "Service levels and
// reservation kinds"). A Lifetime request runs as Timed until an
// administrator approves it and the controller activates it under its pool's
// turn, within the team's lifetime limit in the pool; then it never expires.
// Over the limit is a wait, not a refusal: the GPUPool and GPUTeam watches
// and the release of a claim of the team in the pool requeue it.

// Event reasons of the Lifetime condition.
const (
	eventLifetimeActive    = v1alpha1.ReasonLifetimeActive
	eventApprovalRefused   = v1alpha1.ReasonApprovalRefused
	eventOverLifetimeLimit = v1alpha1.ReasonOverLifetimeLimit
)

// noExpiryMessage is the Expired condition's message on an active Lifetime.
const noExpiryMessage = "an active Lifetime reservation never expires"

// applyLifetime sets the Lifetime condition of a Lifetime request and
// activates an approved one that holds its claim, under the pool's turn,
// when it fits its team's lifetime limit. blocked names the team, pool or
// quota rule that holds a renewal ("" when none does): an approved request
// is not activated meanwhile. It runs after applyDuration, so an activation
// takes the expiry off; it changes the status in memory, which the caller
// writes. A request whose kind went back to Timed loses the condition.
func (r *GPUReservationReconciler) applyLifetime(ctx context.Context, ga *v1alpha1.GPUReservation, blocked string) error {
	if ga.Spec.Kind != v1alpha1.KindLifetime {
		meta.RemoveStatusCondition(&ga.Status.Conditions, v1alpha1.ConditionLifetime)
		return nil
	}
	if ga.Status.Phase == v1alpha1.PhaseFailed || reservation.LifetimeActive(ga) {
		return nil
	}
	timed := "it runs as Timed until " + expiryText(ga)
	a := ga.Spec.Approval
	switch {
	case a == nil:
		setCondition(ga, v1alpha1.ConditionLifetime, metav1.ConditionFalse, v1alpha1.ReasonAwaitingApproval,
			"runs as Timed until "+expiryText(ga)+" unless an administrator approves it")
		return nil
	case a.Decision == v1alpha1.DecisionRefused:
		// The requester reads it: the reason, not the administrator.
		r.lifetimeWaits(ga, v1alpha1.ReasonApprovalRefused, eventApprovalRefused,
			fmt.Sprintf("Lifetime refused: %s; %s", a.Reason, timed))
		return nil
	case blocked != "":
		setCondition(ga, v1alpha1.ConditionLifetime, metav1.ConditionFalse, v1alpha1.ReasonNotRenewable,
			fmt.Sprintf("approved, but %s: %s and becomes Lifetime once the rule allows it", blocked, timed))
		return nil
	}
	// Counted against the limit only while it holds its claim; until then
	// the condition stays as it is (the claim's creation requeues it).
	held, err := claimHeld(ctx, r.client)(ga)
	if err != nil || !held {
		return err
	}
	access, req, d, err := r.lifetimeTurn(ctx, ga)
	switch {
	case err != nil:
		return err
	case !access.Open:
		setCondition(ga, v1alpha1.ConditionLifetime, metav1.ConditionFalse, v1alpha1.ReasonNotRenewable,
			fmt.Sprintf("approved, but pool %s is not open to team %s (%s): %s", ga.Spec.Pool, req.Team, access.Why, timed))
		return nil
	case !d.Allowed:
		if reason := lifetimeReason(ga); reason != v1alpha1.ReasonOverLifetimeLimit {
			r.count(func() { countRejection(v1alpha1.ReasonOverLifetimeLimit) })
		}
		r.lifetimeWaits(ga, v1alpha1.ReasonOverLifetimeLimit, eventOverLifetimeLimit, d.Message(req))
		return nil
	}
	st := &ga.Status
	st.ExpiresAt, st.DeleteAfter = nil, nil
	if st.Phase == v1alpha1.PhaseExpired {
		st.Phase = v1alpha1.PhaseReserved
	}
	setCondition(ga, v1alpha1.ConditionExpired, metav1.ConditionFalse, v1alpha1.ReasonNoExpiry, noExpiryMessage)
	setCondition(ga, v1alpha1.ConditionLifetime, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive, fmt.Sprintf(
		"an administrator approved it and it fits the lifetime limit of team %s in pool %s: it never expires", req.Team, req.Pool))
	r.recorder.Eventf(ga, corev1.EventTypeNormal, eventLifetimeActive,
		"approved by %s and within the lifetime limit of team %s in pool %s: the reservation never expires",
		a.By, req.Team, req.Pool)
	return nil
}

// lifetimeWaits sets the Lifetime condition False with reason, and records
// one Warning event when the reason is new.
func (r *GPUReservationReconciler) lifetimeWaits(ga *v1alpha1.GPUReservation, reason, event, msg string) {
	if lifetimeReason(ga) != reason {
		r.recorder.Event(ga, corev1.EventTypeWarning, event, msg)
	}
	setCondition(ga, v1alpha1.ConditionLifetime, metav1.ConditionFalse, reason, msg)
}

// lifetimeReason is the reason of the Lifetime condition, or "".
func lifetimeReason(ga *v1alpha1.GPUReservation) string {
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionLifetime); c != nil {
		return c.Reason
	}
	return ""
}

// renewalBlocker names the rule that holds a renewal, as the TeamAccess,
// PoolEnabled, PoolAccess and WithinQuota conditions report it; "" when none
// does.
func renewalBlocker(pool string, team teamAccessState, poolOn bool, poolErr error, rules poolRulesState) string {
	switch {
	case !team.renewable():
		return "the namespace's team access is not granted (" + team.reason + ")"
	case poolErr != nil:
		return "whether pool " + pool + " is switched on is not known"
	case !poolOn:
		return "pool " + pool + " is switched off"
	case rules.err != nil:
		return "the access to pool " + pool + " or the team's quota there is not known"
	case !rules.access.Open && !rules.skip:
		return fmt.Sprintf("pool %s is not open to team %s (%s)", pool, rules.team, rules.access.Why)
	case !rules.renewable():
		return fmt.Sprintf("team %s is over its limit in pool %s (%s)", rules.team, pool, rules.over)
	}
	return ""
}

// lifetimeHeld are the active Lifetime holdings among held.
func lifetimeHeld(held []quota.Holding) []quota.Holding {
	var out []quota.Holding
	for _, h := range held {
		if h.Lifetime {
			out = append(out, h)
		}
	}
	return out
}

// lifetimeTurn decides, under the pool's turn, whether an approved Lifetime
// request fits its team's lifetime limit in the pool, and records the
// activation in the turn when it does, so that the next holder counts it
// before the cache shows it. The access is read again under the turn: a
// closed pool returns access.Open false and no decision. Nothing under the
// turn calls the API server; the caller writes the status after it.
func (r *GPUReservationReconciler) lifetimeTurn(ctx context.Context,
	ga *v1alpha1.GPUReservation) (pools.Access, quota.Request, quota.Decision, error) {
	turn, v, err := r.enterPool(ctx, ga, ga.Spec.Pool)
	if err != nil {
		return pools.Access{}, quota.Request{}, quota.Decision{}, err
	}
	defer turn.done()
	team := ga.Status.Team
	access, err := r.poolAccess(ctx, ga.Spec.Pool, team)
	if err != nil {
		return pools.Access{}, quota.Request{}, quota.Decision{}, err
	}
	req := quota.Request{Team: team, Pool: ga.Spec.Pool, Namespace: ga.Namespace, Memory: quota.HoldingOf(ga, true).Memory}
	if !access.Open {
		return access, req, quota.Decision{}, nil
	}
	d := quota.LifetimeCheck(req, access.LifetimeLimit, v.Held[team])
	if d.Allowed {
		turn.lifetimeActivated(ga)
	}
	return access, req, d, nil
}
