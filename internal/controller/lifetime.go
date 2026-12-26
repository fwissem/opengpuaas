package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// Lifetime reservations (docs/architecture.md section 5, "Service levels and
// reservation kinds"). A Lifetime request runs as Timed until an
// administrator approves it and the controller activates it, once it is
// Reserved, under its pool's lock, within the team's lifetime limit in the
// pool; then it never expires. Over the limit is a wait, not a refusal: the
// GPUPool and GPUTeam watches, the release of a claim of the team in the
// pool and a timed requeue look again.

// eventLifetimeApproved is the Normal event of an approval, recorded when the
// controller first sees it.
const eventLifetimeApproved = "LifetimeApproved"

// noExpiryMessage is the Expired condition's message on an active Lifetime.
const noExpiryMessage = "an active Lifetime reservation never expires"

// lifetimeOutcome is what applyLifetime did besides the status.
type lifetimeOutcome struct {
	// activated: an activation was recorded in the pool's queue; the caller
	// forgets it when the status write fails.
	activated bool
	// requeue: when to look again (an approved request over the limit).
	requeue time.Duration
}

// activation is a Lifetime this process activated, counted against its
// team's lifetime limit until createdClaimTTL has passed, whatever the cache
// shows meanwhile.
type activation struct {
	at      time.Time
	team    string
	holding quota.Holding
	// unanswered: a write of it got no certain answer, so it may be stored
	// (forgetActivation).
	unanswered bool
}

// applyLifetime sets the Lifetime condition of a Lifetime request and
// activates an approved one that is Reserved (in its Expired grace too) when
// it fits its team's lifetime limit (decideLifetime). blocked names the team,
// pool or quota rule that holds a renewal ("" when none does); rules carries
// the team and the access this reconcile read. It runs after applyDuration,
// so an activation takes the expiry off; it changes the status in memory,
// which the caller writes. A request whose kind went back to Timed loses the
// condition. A request whose reservation was released for inactivity or
// ended its Expired grace at now is left to closeLifetimeRequest.
func (r *GPUReservationReconciler) applyLifetime(ctx context.Context, ga *v1alpha1.GPUReservation, blocked string,
	rules poolRulesState, now time.Time) (lifetimeOutcome, error) {
	if ga.Spec.Kind != v1alpha1.KindLifetime {
		meta.RemoveStatusCondition(&ga.Status.Conditions, v1alpha1.ConditionLifetime)
		return lifetimeOutcome{}, nil
	}
	// Released for inactivity or past its grace, it is being deleted: an
	// approval does not revive it.
	closed := reservation.LifetimeRequestClosed(ga, now) != ""
	if ga.Status.Phase == v1alpha1.PhaseFailed || reservation.LifetimeActive(ga) || closed {
		return lifetimeOutcome{}, nil
	}
	timed := "it runs as Timed until " + expiryText(ga)
	// The copy or, for an approved request, the API server says so.
	removed := rules.poolRemoved || rules.longerHeld == poolRemovedHold(ga.Spec.Pool)
	a := ga.Spec.Approval
	switch {
	case a == nil:
		msg := "runs as Timed until " + expiryText(ga)
		if removed {
			msg += "; it cannot become Lifetime: " + poolRemovedHold(ga.Spec.Pool)
		} else {
			msg += " unless an administrator approves it"
		}
		r.turn(ga, v1alpha1.ConditionLifetime, metav1.ConditionFalse, v1alpha1.ReasonAwaitingApproval, msg)
		return lifetimeOutcome{}, nil
	case a.Decision == v1alpha1.DecisionRefused:
		// The requester reads it: the reason, not the administrator.
		r.lifetimeWaits(ga, v1alpha1.ReasonApprovalRefused, fmt.Sprintf("Lifetime refused: %s; %s", a.Reason, timed))
		return lifetimeOutcome{}, nil
	}
	if prev := lifetimeReason(ga); prev == "" || prev == v1alpha1.ReasonAwaitingApproval {
		r.recorder.Eventf(ga, corev1.EventTypeNormal, eventLifetimeApproved, "Lifetime request approved by %s", a.By)
	}
	notYet := func(msg string) (lifetimeOutcome, error) {
		r.turn(ga, v1alpha1.ConditionLifetime, metav1.ConditionFalse, v1alpha1.ReasonNotRenewable, msg)
		return lifetimeOutcome{}, nil
	}
	if removed { // before the rules that can end: this one cannot
		return notYet(fmt.Sprintf("approved, but %s: %s and never becomes Lifetime", poolRemovedHold(ga.Spec.Pool), timed))
	}
	if blocked != "" {
		return notYet(fmt.Sprintf("approved, but %s: %s and becomes Lifetime once the rule allows it", blocked, timed))
	}
	if !isReserved(ga) {
		return notYet("approved: it becomes Lifetime once it holds its GPU; until then " + timed)
	}
	access, req, d, err := r.decideLifetime(ctx, ga, rules)
	var held lifetimeHeldError
	switch {
	case errors.As(err, &held):
		out, _ := notYet(fmt.Sprintf("approved, but %s: %s and becomes Lifetime once the rule allows it", string(held), timed))
		out.requeue = noCapacityRequeue // as for longerHeld
		return out, nil
	case errors.Is(err, errCopyBehind):
		// Said, so that the approval is not announced again at each try. What
		// it was told before stays: a warning would come a second time.
		if prev := lifetimeReason(ga); prev != v1alpha1.ReasonOverLifetimeLimit && prev != v1alpha1.ReasonNotRenewable {
			r.turn(ga, v1alpha1.ConditionLifetime, metav1.ConditionFalse, v1alpha1.ReasonNotRenewable,
				"approved: it becomes Lifetime as soon as the GPU controller, which has just started, sees the whole cluster; until then "+timed)
		}
		return lifetimeOutcome{requeue: copyRetry(err)}, nil
	case errors.Is(err, errCardMemoryUnknown):
		return notYet(fmt.Sprintf("approved, but the card memory of pool %s is not known: %s", ga.Spec.Pool, timed))
	case err != nil:
		return lifetimeOutcome{}, err
	case !access.Open:
		return notYet(fmt.Sprintf("approved, but %s: %s", notOpenRule(ga.Spec.Pool, req.Team, access.Why), timed))
	case !d.Allowed:
		warned, key := r.warned, "lifetime-limit-counted/"+string(ga.UID)
		r.count(func() {
			// Once per request, however often it waits for room again.
			if _, seen := warned.LoadOrStore(key, struct{}{}); !seen {
				countRejection(ga.Spec.Pool, v1alpha1.ReasonOverLifetimeLimit)
			}
		})
		r.lifetimeWaits(ga, v1alpha1.ReasonOverLifetimeLimit, d.Message(req))
		return lifetimeOutcome{requeue: createdClaimTTL}, nil
	}
	r.turn(ga, v1alpha1.ConditionLifetime, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive, fmt.Sprintf(
		"an administrator approved it and it fits the lifetime limit of team %s in pool %s: it never expires", req.Team, req.Pool))
	r.applyExpiry(ga, false)
	r.recorder.Eventf(ga, corev1.EventTypeNormal, v1alpha1.ReasonLifetimeActive,
		"within the lifetime limit of team %s in pool %s: the reservation never expires", req.Team, req.Pool)
	return lifetimeOutcome{activated: true}, nil
}

// isReserved reports whether the reservation holds its device: Reserved, or
// Expired in its grace, with the Reserved condition True.
func isReserved(ga *v1alpha1.GPUReservation) bool {
	phase := ga.Status.Phase
	return (phase == v1alpha1.PhaseReserved || phase == v1alpha1.PhaseExpired) &&
		meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionReserved)
}

// lifetimeWaits sets the Lifetime condition False with reason, and records
// one Warning event of that reason when the reason is new.
func (r *GPUReservationReconciler) lifetimeWaits(ga *v1alpha1.GPUReservation, reason, msg string) {
	if lifetimeReason(ga) != reason {
		r.recorder.Event(ga, corev1.EventTypeWarning, reason, msg)
	}
	r.turn(ga, v1alpha1.ConditionLifetime, metav1.ConditionFalse, reason, msg)
}

// closeLifetimeRequest closes a Lifetime request, not active and not
// refused, whose reservation was released for inactivity or ended its
// Expired grace at now (reservation.LifetimeRequestClosed, decisions 28 and
// 77): the Lifetime condition False with reason RequestClosed and the why,
// and one Normal event, the trail, when it closes. It runs after the expiry
// of this reconcile is applied, so a renewal that moves the deletion date
// later keeps the request open.
func (r *GPUReservationReconciler) closeLifetimeRequest(ga *v1alpha1.GPUReservation, now time.Time) {
	refused := ga.Spec.Approval != nil && ga.Spec.Approval.Decision != v1alpha1.DecisionApproved
	if ga.Spec.Kind != v1alpha1.KindLifetime || reservation.LifetimeActive(ga) || refused {
		return
	}
	why := reservation.LifetimeRequestClosed(ga, now)
	if why == "" {
		return
	}
	msg := "Lifetime request closed: " + why
	if lifetimeReason(ga) != v1alpha1.ReasonRequestClosed {
		r.recorder.Event(ga, corev1.EventTypeNormal, v1alpha1.ReasonRequestClosed, msg)
	}
	r.turn(ga, v1alpha1.ConditionLifetime, metav1.ConditionFalse, v1alpha1.ReasonRequestClosed, msg)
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
// does. The caller has checked that every read succeeded.
func renewalBlocker(pool string, team teamAccessState, poolOn bool, rules poolRulesState) string {
	switch {
	case !team.renewable():
		return teamHold(team)
	case rules.poolRemoved:
		return poolRemovedHold(pool)
	case !poolOn && rules.tellsGate():
		return rules.gate.holds(pool)
	case !rules.access.Open:
		return notOpenRule(pool, rules.team, rules.access.Why)
	case rules.cardMemoryUnknown:
		return "the card memory of pool " + pool + " is not known"
	case rules.longerHeld != "":
		return rules.longerHeld
	case !rules.renewable():
		return fmt.Sprintf("team %s is over its limit in pool %s (%s)", rules.team, pool, rules.over)
	}
	return ""
}

func teamHold(team teamAccessState) string {
	return "the namespace's team access is not granted (" + team.reason + ")"
}

// notOpenRule says that the pool is not open to the team, and why.
func notOpenRule(pool, team, why string) string {
	return fmt.Sprintf("pool %s is not open to team %s (%s)", pool, team, why)
}

// lifetimeHoldings are the active Lifetimes (reservation.LifetimeActive) by
// pool and by the current team of their namespace, judged from their status
// whether their claim exists or not: a claim being made again frees no room
// in the lifetime limit. A namespace without a team counts for none, and a
// Lifetime being deleted for none: its deletion is final, and the release of
// its claim, which requeues the requests waiting for room
// (heldOfTeamForClaim), comes before the object is gone.
// Whole cards count their number times the pool's card memory (cardMemory by
// pool); one whose card memory is not known is errCardMemoryUnknown when
// strict (a decision), else counts 0 (figures only shown), as holdings does.
func lifetimeHoldings(teamOf func(ns string) (string, error), gas []v1alpha1.GPUReservation,
	cardMemory map[string]*resource.Quantity, strict bool) (map[string]map[string][]quota.Holding, error) {
	out := map[string]map[string][]quota.Holding{}
	for i := range gas {
		a := &gas[i]
		if !reservation.LifetimeActive(a) || !a.DeletionTimestamp.IsZero() {
			continue
		}
		team, err := teamOf(a.Namespace)
		if err != nil {
			return nil, err
		}
		if team == "" {
			continue
		}
		h, known := quota.HoldingOf(a, true, cardMemory[a.Spec.Pool])
		if !known && strict {
			return nil, fmt.Errorf("%w: pool %s, reservation %s/%s", errCardMemoryUnknown, a.Spec.Pool, a.Namespace, a.Name)
		}
		if out[a.Spec.Pool] == nil {
			out[a.Spec.Pool] = map[string][]quota.Holding{}
		}
		out[a.Spec.Pool][team] = append(out[a.Spec.Pool][team], h)
	}
	return out, nil
}

// lifetimeHeldError is why a managed pool starts no Lifetime now.
type lifetimeHeldError string

func (e lifetimeHeldError) Error() string { return "the Lifetime does not start: " + string(e) }

// decideLifetime decides whether an approved request of team fits the
// team's lifetime limit in its pool. It first counts the active Lifetimes
// the cache shows, without the pool's lock and with the access this
// reconcile read: a request that does not fit waits without taking the lock.
// One that would fit is decided again under the pool's lock (the lock of
// placements), on the same list, with the access read again and the
// activations recorded in the pool's queue, and is recorded there when it
// fits. An activation counts until createdClaimTTL has passed, so a list
// read before the lock cannot miss one. Under the lock only a managed pool
// calls the API server, within slotTimeout for each read as a claim does: what
// may make a reservation longer is asked again there, and the access with its
// limit is the one of now (longerHoldLocked); a hold is a lifetimeHeldError. The
// caller writes the status after it and forgets the activation when that write
// fails (forgetActivation). rules carries the team, the settings, the
// namespace's level and the access this reconcile read. Whole cards whose card
// memory is not known are errCardMemoryUnknown.
func (r *GPUReservationReconciler) decideLifetime(ctx context.Context, ga *v1alpha1.GPUReservation,
	rules poolRulesState) (pools.Access, quota.Request, quota.Decision, error) {
	pool, team, access := ga.Spec.Pool, rules.team, rules.access
	req := quota.Request{Team: team, Pool: pool, Namespace: ga.Namespace}
	if !access.Open {
		return access, req, quota.Decision{}, nil
	}
	if err := r.decide(ctx); err != nil {
		return access, req, quota.Decision{}, err
	}
	keys, known := r.teamPublisher.Keys()
	if !known {
		return access, req, quota.Decision{}, fmt.Errorf("the team label key is not known")
	}
	var gps v1alpha1.GPUPoolList
	if err := r.client.List(ctx, &gps); err != nil && !meta.IsNoMatchError(err) {
		return access, req, quota.Decision{}, fmt.Errorf("list GPUPools: %w", err)
	}
	cardMemory := pools.ChargedCardMemories(gps.Items)
	own, known := quota.HoldingOf(ga, true, cardMemory[pool])
	if !known {
		return access, req, quota.Decision{}, fmt.Errorf("%w: pool %s", errCardMemoryUnknown, pool)
	}
	req.Memory = own.Memory
	var list v1alpha1.GPUReservationList
	if err := r.client.List(ctx, &list, client.MatchingFields{gpuReservationPoolField: pool}); err != nil {
		return access, req, quota.Decision{}, fmt.Errorf("list the reservations of pool %s: %w", pool, err)
	}
	life, err := lifetimeHoldings(namespaceTeams(ctx, r.client, keys), list.Items, cardMemory, true)
	if err != nil {
		return access, req, quota.Decision{}, err
	}
	held := life[pool][team]
	if d := quota.LifetimeCheck(req, access.LifetimeLimit, held); !d.Allowed {
		return access, req, d, nil
	}
	shown := map[types.UID]bool{}
	for i := range list.Items {
		if reservation.LifetimeActive(&list.Items[i]) {
			shown[list.Items[i].UID] = true
		}
	}

	q := r.queues.pool(pool)
	q.mu.Lock()
	defer q.mu.Unlock()
	if r.slots.manages(pool) {
		var why string
		if access, why = r.longerHoldLocked(ctx, ga, rules); why != "" {
			return access, req, quota.Decision{}, lifetimeHeldError(why)
		}
	} else if access, _, err = r.poolAccess(ctx, rules.settings, pool, team, rules.rank); err != nil || !access.Open {
		return access, req, quota.Decision{}, err
	}
	now := time.Now()
	for uid, act := range q.activated {
		switch {
		case now.Sub(act.at) > createdClaimTTL:
			delete(q.activated, uid)
		case uid != ga.UID && act.team == team && !shown[uid]:
			held = append(held, act.holding)
		}
	}
	d := quota.LifetimeCheck(req, access.LifetimeLimit, held)
	if d.Allowed {
		q.activated[ga.UID] = activation{at: now, team: team, holding: own, unanswered: q.activated[ga.UID].unanswered}
	}
	return access, req, d, nil
}

// forgetActivation drops the activation of ga from its pool's queue: its
// status write failed, so it must not hold the team's lifetime limit.
// activationNotWritten asks first whether it may be stored all the same.
func (r *GPUReservationReconciler) forgetActivation(ga *v1alpha1.GPUReservation) {
	q := r.queues.pool(ga.Spec.Pool)
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.activated, ga.UID)
}

// activationNotWritten forgets the activation of ga, whose status write
// failed, unless this try or one before it got no certain answer: then it may
// be stored, and it counts for createdClaimTTL, or the team could pass its
// lifetime limit until the copy shows it. A later try that is refused (the
// copy is older than the write that was stored) says nothing about that.
func (r *GPUReservationReconciler) activationNotWritten(ga *v1alpha1.GPUReservation, unanswered bool) {
	q := r.queues.pool(ga.Spec.Pool)
	q.mu.Lock()
	defer q.mu.Unlock()
	act, ok := q.activated[ga.UID]
	if ok && (unanswered || act.unanswered) {
		act.unanswered = true
		q.activated[ga.UID] = act
		return
	}
	delete(q.activated, ga.UID)
}
