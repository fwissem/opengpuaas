package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// A team's access to a pool and its quota there (docs/architecture.md
// section 5): the controller is the only authority. It decides a new
// placement under the pool's lock (ensureClaim) and reports both rules on
// every admitted reservation with the PoolAccess and WithinQuota conditions,
// which hold a renewal while False. A rule change deletes, stops or shortens
// nothing.

// gpuReservationPoolField indexes GPUReservations by spec.pool, so that the
// usage of a pool is read from the reservations of that pool only.
const gpuReservationPoolField = "spec.pool"

// eventPoolNotOpen is the Warning event of a request held by PoolNotOpen.
const eventPoolNotOpen = v1alpha1.ReasonPoolNotOpen

// poolAccess resolves a team's access to a pool (pools.ForTeam) for a
// namespace of rank nsRank (namespaceLevel) under the settings s the
// reconcile read, from the cached GPUPools and the team's GPUTeams, and gives
// the level that opens the pool. A listed pool without a GPUPool takes the
// newPoolsDefault setting, a managed one is closed; a kind the API server
// does not serve counts as no object.
func (r *GPUReservationReconciler) poolAccess(ctx context.Context, s Settings, pool, team string,
	nsRank int) (pools.Access, string, error) {
	a, level, _, err := r.accessFrom(ctx, r.client, s, pool, team, nsRank, client.MatchingFields{gpuTeamTeamField: team})
	return a, level, err
}

// lastAccess is the access just before a claim, under the pool's lock, so that
// a grant taken away or a team switched off since this reconcile's read is seen
// (teamHeldError). Of a managed pool it comes from the API server
// (poolAccessNow), of one made by hand from the copy, at the namespace's team
// and level that this reconcile read.
func (r *GPUReservationReconciler) lastAccess(ctx context.Context, ga *v1alpha1.GPUReservation, managed bool,
	rules poolRulesState) (pools.Access, pools.LevelFacts, error) {
	if managed {
		return r.poolAccessNow(ctx, rules.settings, ga)
	}
	f, team := rules.facts, ga.Status.Team
	a, level, on, err := r.accessFrom(ctx, r.client, rules.settings, ga.Spec.Pool, team, rules.rank, client.MatchingFields{gpuTeamTeamField: team})
	if err == nil && !on {
		err = &teamHeldError{teamAccessState{reason: v1alpha1.ReasonTeamDisabled}}
	}
	f.PoolLevel = level
	return a, f, err
}

// accessFrom is poolAccess with rd, which lists the GPUTeams with ofTeam; those of
// other teams do not count. It also tells whether the team is switched on.
func (r *GPUReservationReconciler) accessFrom(ctx context.Context, rd client.Reader, s Settings, pool, team string,
	nsRank int, ofTeam ...client.ListOption) (a pools.Access, level string, teamOn bool, err error) {
	var gps v1alpha1.GPUPoolList
	if err := rd.List(ctx, &gps); err != nil && !meta.IsNoMatchError(err) {
		return pools.Access{}, "", false, fmt.Errorf("list GPUPools: %w", err)
	}
	var gts v1alpha1.GPUTeamList
	if err := rd.List(ctx, &gts, ofTeam...); err != nil && !meta.IsNoMatchError(err) {
		return pools.Access{}, "", false, fmt.Errorf("list the GPUTeams of team %s: %w", team, err)
	}
	opts := pools.CatalogOptions{NewPoolsDefault: s.NewPoolsDefault, Levels: s.Levels, Managed: r.cfg.ManagedPools}
	p, _ := pools.NewCatalog(r.cfg.Pools, gps.Items, nil, opts).Pool(pool)
	p.Name = pool
	policy := teams.Lookup(gts.Items, team)
	return pools.ForTeam(p, policy, nsRank), p.Level, policy.Enabled, nil
}

// namespaceLevel is the rank of the namespace's service level under the
// settings s (teams.NoRank for none, or one not configured) and the facts a
// closed pool's message names.
func namespaceLevel(s Settings, ns *corev1.Namespace) (int, pools.LevelFacts) {
	level := s.Keys.LevelOf(ns.Labels)
	return s.Levels.Rank(level), pools.LevelFacts{Namespace: ns.Name, Level: level, Key: s.Keys.Level}
}

// poolNotOpen holds back a request for a pool that is not open to its team
// at its namespace's level (f). The GPUPool, GPUTeam and Namespace watches
// requeue it. A new cause (the PoolAccess reason of the last verdict) is
// announced and counted like a new refusal.
func (r *GPUReservationReconciler) poolNotOpen(ga *v1alpha1.GPUReservation, a pools.Access, f pools.LevelFacts) {
	msg := poolNotOpenMessage(ga, a, f)
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionPoolAccess)
	sameCause := prev != nil && prev.Status == metav1.ConditionFalse && prev.Reason == a.Why
	if reservedReason(ga) != v1alpha1.ReasonPoolNotOpen || !sameCause {
		r.recorder.Event(ga, corev1.EventTypeWarning, eventPoolNotOpen, msg)
		// The levels count under their own reasons.
		reason := v1alpha1.ReasonPoolNotOpen
		switch a.Why {
		case v1alpha1.UsageAccessNoLevel:
			reason = v1alpha1.ReasonNoLevel
		case v1alpha1.UsageAccessBelowLevel:
			reason = v1alpha1.ReasonBelowLevel
		}
		r.count(func() { countRejection(ga.Spec.Pool, reason) })
	}
	r.setPending(ga, v1alpha1.ReasonPoolNotOpen, msg)
}

func poolNotOpenMessage(ga *v1alpha1.GPUReservation, a pools.Access, f pools.LevelFacts) string {
	return pools.NotOpenMessage(ga.Spec.Pool, ga.Status.Team, a.Why, f)
}

// overQuota refuses a request over its team's quota (ReasonOverQuota) or its
// namespace's cap (ReasonOverNamespaceCap): Failed, for good (no queue for
// quota), unless it is over only because of reservations flagged
// DevicePublished False (quotaHeldByUnpublished).
func (r *GPUReservationReconciler) overQuota(ga *v1alpha1.GPUReservation, reason, msg string) {
	r.reject(ga, reason, msg)
	clearDevice(&ga.Status)
}

// quotaHeldByUnpublished holds back a request over its team's quota or its
// namespace's cap only because of the team's reservations flagged
// DevicePublished False (decision 71): Pending, retried after quotaRequeue
// or when a claim of the pool goes, with one Warning event and one count
// when it starts to wait.
func (r *GPUReservationReconciler) quotaHeldByUnpublished(ga *v1alpha1.GPUReservation, msg string) {
	if reservedReason(ga) != v1alpha1.ReasonQuotaHeldByUnpublished {
		r.recorder.Event(ga, corev1.EventTypeWarning, v1alpha1.ReasonQuotaHeldByUnpublished, msg)
		r.count(func() { countRejection(ga.Spec.Pool, v1alpha1.ReasonQuotaHeldByUnpublished) })
	}
	r.setPending(ga, v1alpha1.ReasonQuotaHeldByUnpublished, msg)
}

// namespaceResourceQuota holds back a request whose claim a site's own
// ResourceQuota refused; it is retried after quotaRequeue.
func (r *GPUReservationReconciler) namespaceResourceQuota(ga *v1alpha1.GPUReservation, apiMsg string) {
	msg := fmt.Sprintf("a ResourceQuota of namespace %s refuses the claim: %s; the request waits and is retried",
		ga.Namespace, apiMsg)
	if reservedReason(ga) != v1alpha1.ReasonNamespaceResourceQuota {
		r.recorder.Event(ga, corev1.EventTypeWarning, v1alpha1.ReasonNamespaceResourceQuota, msg)
		r.count(func() { countRejection(ga.Spec.Pool, v1alpha1.ReasonNamespaceResourceQuota) })
	}
	r.setPending(ga, v1alpha1.ReasonNamespaceResourceQuota, msg)
}

// poolRulesState is what the pool's access and the team's quota say of an
// admitted assignment, read without the pool's lock: it is for display and
// renewal, never for a placement.
type poolRulesState struct {
	// skip: no team now; the conditions stay as they are and hold nothing
	// (TeamAccess does).
	skip bool
	team string
	// access is read once per reconcile, without the lock: for the
	// conditions and for the check before the pool's inventory is read.
	access pools.Access
	// usageRead: the team's usage was read (the reservation holds a claim)
	// or taken from the holdings under the pool's lock; else WithinQuota is
	// left as it is.
	usageRead bool
	// over is "", ReasonOverQuota or ReasonOverNamespaceCap; overMsg gives
	// the figures.
	over, overMsg string
	// accessErr and usageErr are failed reads; the reconcile returns them.
	accessErr, usageErr error
	err                 error
	// settings are the ones this reconcile read, once, for the read without
	// the lock and the one under it.
	settings Settings
	// rank is the namespace's service level (namespaceLevel; teams.NoRank
	// until read), and facts what a pool closed by the levels names.
	rank  int
	facts pools.LevelFacts
	// cardMemoryUnknown: whole cards held in the pool cannot be counted
	// (nothing published for the pool), so the quota is not judged:
	// WithinQuota is left as it is and a renewal is held.
	cardMemoryUnknown bool
	// strictOrder: the pool serves its whole-card waiting list in strict
	// order (decision 83), read with its switch (poolEnabled).
	strictOrder bool
	// poolRemoved: the pool is a managed one that is being removed.
	poolRemoved bool
	// gate is what the settings of a managed pool say.
	gate poolGate
	// longerHeld is why a managed pool makes no reservation longer now
	// (longerHold), "" when it does or was not asked.
	longerHeld string
	// live is the access that longerHold read from the API server, nil when it
	// read none: a Lifetime begins by this one.
	live *pools.Access
}

// renewable reports whether the rules allow a renewal: the pool is open and
// the team is not over (used > limit, strictly), both known.
func (s poolRulesState) renewable() bool {
	return s.skip || (s.err == nil && s.access.Open && s.over == "" && !s.cardMemoryUnknown)
}

// poolRules reads the access of the namespace's current team to the pool at
// the namespace's current level and, for a reservation that holds a claim,
// the team's usage there (claim-based holdings, as under the lock). A
// reservation that holds nothing gets its usage from the pool's lock if it
// is placed now.
func (r *GPUReservationReconciler) poolRules(ctx context.Context, ga *v1alpha1.GPUReservation,
	ns *corev1.Namespace, team teamAccessState) poolRulesState {
	if team.current == "" || team.err != nil || ns == nil {
		return poolRulesState{skip: true, rank: teams.NoRank}
	}
	s := poolRulesState{team: team.current, settings: r.teamPublisher.Settings()}
	s.rank, s.facts = namespaceLevel(s.settings, ns)
	s.access, s.facts.PoolLevel, s.accessErr = r.poolAccess(ctx, s.settings, ga.Spec.Pool, team.current, s.rank)
	if s.accessErr == nil && quota.HeldByStatus(ga) {
		s.over, s.overMsg, s.usageErr = r.overLimit(ctx, ga, team.current, s.access)
		s.usageRead = true
		if errors.Is(s.usageErr, errCardMemoryUnknown) {
			s.usageErr, s.usageRead, s.cardMemoryUnknown = nil, false, true
		}
	}
	s.err = errors.Join(s.accessErr, s.usageErr)
	return s
}

// overLimit says whether the team is over its limit in the pool, or the
// namespace over its cap, with the figures.
func (r *GPUReservationReconciler) overLimit(ctx context.Context, ga *v1alpha1.GPUReservation, team string,
	a pools.Access) (string, string, error) {
	if a.Limit == nil && len(a.Caps) == 0 && !reservation.LifetimeActive(ga) {
		return "", "", nil
	}
	keys, known := r.teamPublisher.Keys()
	if !known {
		return "", "", nil
	}
	var list v1alpha1.GPUReservationList
	if err := r.client.List(ctx, &list, client.MatchingFields{gpuReservationPoolField: ga.Spec.Pool}); err != nil {
		return "", "", fmt.Errorf("list the reservations of pool %s: %w", ga.Spec.Pool, err)
	}
	var gps v1alpha1.GPUPoolList
	if err := r.client.List(ctx, &gps); err != nil && !meta.IsNoMatchError(err) {
		return "", "", fmt.Errorf("list GPUPools: %w", err)
	}
	// A whole card is charged at least what it holds (ChargedCardMemories);
	// when nothing is published, the quota is not judged (strict).
	rd := onceListed(ctx, r.client)
	teamOf, cardMemory := namespaceTeams(ctx, rd, keys), pools.ChargedCardMemories(gps.Items)
	held, err := holdings(teamOf, ga.Spec.Pool, list.Items, "", claimHeld(ctx, rd), cardMemory, true)
	if err != nil {
		return "", "", err
	}
	life, err := lifetimeHoldings(teamOf, list.Items, cardMemory, true)
	if err != nil {
		return "", "", err
	}
	over, msg := overFrom(ga, team, a, held[ga.Spec.Pool][team], life[ga.Spec.Pool][team])
	return over, msg, nil
}

// overFrom judges a team's holdings in the pool against its limits, and its
// active Lifetimes (life) against its lifetime limit.
func overFrom(ga *v1alpha1.GPUReservation, team string, a pools.Access, held, life []quota.Holding) (string, string) {
	used, over, by := quota.Usage(quota.Limits{Team: a.Limit, Caps: a.Caps}, held)
	if over {
		return v1alpha1.ReasonOverQuota, fmt.Sprintf("team %s holds %s in pool %s, over its limit of %s",
			team, used.String(), ga.Spec.Pool, a.Limit.String())
	}
	for _, n := range by {
		if n.Namespace == ga.Namespace && n.Cap != nil && n.Used.Cmp(*n.Cap) > 0 {
			msg := fmt.Sprintf("namespace %s holds %s in pool %s, over its cap of %s set by team %s",
				ga.Namespace, n.Used.String(), ga.Spec.Pool, n.Cap.String(), team)
			return v1alpha1.ReasonOverNamespaceCap, msg
		}
	}
	// An active Lifetime is also judged against the lifetime limit, which an
	// administrator may lower below what the team's Lifetimes hold.
	if reservation.LifetimeActive(ga) {
		limit := a.LifetimeLimit
		if used, over, _ := quota.Usage(quota.Limits{Team: &limit}, life); over {
			return v1alpha1.ReasonOverLifetimeLimit, fmt.Sprintf(
				"the active Lifetime reservations of team %s hold %s in pool %s, over its lifetime limit of %s",
				team, used.String(), ga.Spec.Pool, limit.String())
		}
	}
	return "", ""
}

// placed records the usage the pool's lock saw when this reconcile created
// the reservation's claim: the team's other holdings and its own, counted
// with the card memory the lock counted it with (known: it was placed). A
// new placement is never an active Lifetime, so no lifetime use is judged.
func (s *poolRulesState) placed(ga *v1alpha1.GPUReservation, a pools.Access, others []quota.Holding, cardMemory *resource.Quantity) {
	own, _ := quota.HoldingOf(ga, reservation.LifetimeActive(ga), cardMemory)
	held := append(slices.Clone(others), own)
	s.over, s.overMsg = overFrom(ga, s.team, a, held, nil)
	s.usageRead = true
}

// applyPoolRules sets the PoolAccess and WithinQuota conditions
// (applySwitch), after the reconcile's own verdict: a request it refused
// (Failed) gets neither, and finish removes those of an earlier wait. pending
// is the expiry of a renewal held back; a False condition says so. A failed
// read leaves WithinQuota as it is and sets PoolAccess Unknown
// (AccessUnreadable) when the access could not be read; WithinQuota is also
// left as it is when no usage was read.
func (r *GPUReservationReconciler) applyPoolRules(ga *v1alpha1.GPUReservation, s poolRulesState, pending *time.Time) {
	if s.skip || ga.Status.Phase == v1alpha1.PhaseFailed {
		return
	}
	held := ""
	if pending != nil {
		held = fmt.Sprintf("; renewal pending: spec.duration asks for an expiry at %s, applied once the rule allows it",
			pending.UTC().Format(time.RFC3339))
	}
	pool := ga.Spec.Pool
	if s.accessErr != nil {
		setCondition(ga, v1alpha1.ConditionPoolAccess, metav1.ConditionUnknown, v1alpha1.ReasonAccessUnreadable,
			fmt.Sprintf("whether pool %s is open to team %s is not known: %v%s", pool, s.team, s.accessErr, held))
		return
	}
	runs := fmt.Sprintf("this reservation keeps running until it expires at %s; it cannot be renewed", expiryText(ga))
	if reservation.LifetimeActive(ga) {
		runs = "this Lifetime reservation keeps running and never expires"
	}
	off := fmt.Sprintf("pool %s is not open to team %s (%s): %s and new requests wait",
		pool, s.team, s.access.Why, runs)
	if reservedReason(ga) == v1alpha1.ReasonPoolNotOpen {
		off = poolNotOpenMessage(ga, s.access, s.facts)
	}
	r.applySwitch(ga, switchState{
		condition: v1alpha1.ConditionPoolAccess,
		onReason:  v1alpha1.ReasonPoolOpen, offReason: s.access.Why,
		onEvent: v1alpha1.ReasonPoolOpen, offEvent: s.access.Why,
		onMsg:  fmt.Sprintf("pool %s is open to team %s (%s)", pool, s.team, s.access.Why),
		offMsg: off + held,
	}, s.access.Open)
	if s.usageErr != nil || !s.usageRead {
		return
	}
	offReason := s.over
	if offReason == "" {
		offReason = v1alpha1.ReasonOverQuota
	}
	refused := " and new requests are refused"
	if offReason == v1alpha1.ReasonOverLifetimeLimit {
		refused = "; approved Lifetime requests of the team wait for room" // information only
	}
	r.applySwitch(ga, switchState{
		condition: v1alpha1.ConditionWithinQuota,
		onReason:  v1alpha1.ReasonWithinQuota, offReason: offReason,
		onEvent: v1alpha1.ReasonWithinQuota, offEvent: offReason,
		onMsg:  fmt.Sprintf("team %s is within its GPU quota in pool %s", s.team, pool),
		offMsg: s.overMsg + ": " + runs + refused + held,
	}, s.over == "")
}

// heldOfTeamForClaim maps a claim gone to the Reserved and Expired
// reservations of its pool in the current team of its namespace, and to
// those flagged WithinQuota=False whatever their phase, whose WithinQuota may
// clear now that the team holds less.
func (r *GPUReservationReconciler) heldOfTeamForClaim(ctx context.Context, obj client.Object) []reconcile.Request {
	claim, ok := obj.(*resourcev1.ResourceClaim)
	if !ok {
		return nil
	}
	pool := claimClass(claim)
	keys, known := r.teamPublisher.Keys()
	if pool == "" || !known {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, mapTimeout)
	defer cancel()
	log := logf.FromContext(ctx)
	teamOf := map[string]string{}
	team := func(ns string) string {
		t, seen := teamOf[ns]
		if !seen {
			var n corev1.Namespace
			if err := r.client.Get(ctx, client.ObjectKey{Name: ns}, &n); err == nil {
				t = keys.TeamOf(n.Labels)
			} else if !apierrors.IsNotFound(err) {
				log.Error(err, "get namespace", "namespace", ns)
			}
			teamOf[ns] = t
		}
		return t
	}
	want := team(claim.Namespace)
	if want == "" {
		return nil
	}
	var list v1alpha1.GPUReservationList
	if err := r.client.List(ctx, &list, client.MatchingFields{gpuReservationPoolField: pool}); err != nil {
		log.Error(err, "list the reservations of a pool: a quota freed is seen on their next reconcile", "pool", pool)
		return nil
	}
	var reqs []reconcile.Request
	for _, ga := range list.Items {
		held := ga.Status.Phase == v1alpha1.PhaseReserved || ga.Status.Phase == v1alpha1.PhaseExpired
		flagged := meta.IsStatusConditionFalse(ga.Status.Conditions, v1alpha1.ConditionWithinQuota)
		if (held || flagged) && team(ga.Namespace) == want {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&ga)})
		}
	}
	return reqs
}

// claimDeletedPredicate passes the deletion of a claim only.
func claimDeletedPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
	}
}
