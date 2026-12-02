package controller

import (
	"context"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
)

// Lifetime reservations (docs/architecture.md section 5, "Service levels and
// reservation kinds"). A Lifetime request runs as Timed until an
// administrator approves it and the controller activates it under its pool's
// turn, within the team's lifetime limit in the pool; then it never expires.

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
