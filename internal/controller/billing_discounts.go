package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// The discounts of the teams (decision 106): the team publisher applies
// spec.discounts of a GPUTeam into its status as the pools' prices are
// (applyDated), under the same lock and the same guards, and each write of a
// billing record reads them live, for the team its last interval has and for
// the one its namespace has.

// teamPriceKey is the key of a team in what the publisher keeps by pool:
// no pool has a slash in its name.
func teamPriceKey(team string) string { return teamPricePrefix + team }

const teamPricePrefix = "team/"

// lastTaken is when the latest price of a pool, or discount of a team
// (teamPriceKey), that a record of the ledger took came into force.
func lastTaken(ledger *billing.Ledger) func(key string) time.Time {
	return func(key string) time.Time {
		if team, ok := strings.CutPrefix(key, teamPricePrefix); ok {
			return ledger.LastDiscount(team)
		}
		return ledger.LastPrice(key)
	}
}

// datedDiscounts are the discounts of gt's spec and those stored as applied.
func datedDiscounts(gt *v1alpha1.GPUTeam) (spec, stored []datedEntry[string]) {
	for _, d := range gt.Spec.Discounts {
		spec = append(spec, datedEntry[string]{from: d.From.Time, value: d.Percent})
	}
	for _, a := range gt.Status.AppliedDiscounts {
		stored = append(stored, datedEntry[string]{from: a.From.Time, effective: a.EffectiveFrom.Time, value: a.Percent})
	}
	return spec, stored
}

// discountsOf are entries as the status has them.
func discountsOf(entries []datedEntry[string]) []v1alpha1.AppliedTeamDiscount {
	var out []v1alpha1.AppliedTeamDiscount
	for _, d := range entries {
		out = append(out, v1alpha1.AppliedTeamDiscount{
			TeamDiscount: v1alpha1.TeamDiscount{From: metav1.NewTime(d.from), Percent: d.value}, EffectiveFrom: metav1.NewTime(d.effective)})
	}
	return out
}

func sameDiscount(a, b string) bool { return a == b }

// applyDiscounts sets st.appliedDiscounts from gt's spec.discounts and the
// stored applied entries, seen at now, and the DiscountsApplied condition
// (only for a team that has or had one), False when an edit of a discount in
// force is ignored.
func applyDiscounts(gt *v1alpha1.GPUTeam, st *v1alpha1.GPUTeamStatus, now time.Time) {
	spec, stored := datedDiscounts(gt)
	out, ignored, _ := applyDated(spec, stored, now, sameDiscount, billing.SmallerDiscount,
		func(percent string, _ *string) (string, bool) { return percent, true })
	st.AppliedDiscounts = discountsOf(out)
	if len(out) == 0 {
		meta.RemoveStatusCondition(&st.Conditions, v1alpha1.GPUTeamDiscountsApplied)
		return
	}
	c := metav1.Condition{Type: v1alpha1.GPUTeamDiscountsApplied, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonDiscountsApplied,
		ObservedGeneration: gt.Generation}
	if ignored {
		c.Status, c.Reason = metav1.ConditionFalse, v1alpha1.ReasonAppliedDiscountChanged
		c.Message = "spec.discounts edits or removes a discount already in force; the change is ignored, the past keeps its discount: " +
			"restore the entry, and add one with a later date (0 to end it)"
	}
	st.Conditions = withCondition(gt.Status.Conditions, st.Conditions, c)
}

// writeTeamStatus writes the status of gt with the discounts seen now, unless
// it is that already. A change of the applied discounts is dated and written
// as the prices of a pool are (writePricedStatus): under the lock that the
// live read of a billing record shares, under the optimistic lock (a run from
// a stale cache must not date a discount again), and kept as uncertain when
// it gets no answer. As for a pool, nothing new is applied while this node's
// clock and the API server's differ, and an announced discount that the change
// takes back starts only when it is not smaller than the one before (heldBack).
// Any other change, as every change of use, takes no lock.
func (p *TeamPublisher) writeTeamStatus(ctx context.Context, gt *v1alpha1.GPUTeam, want v1alpha1.GPUTeamStatus) error {
	key := teamPriceKey(gt.Spec.Team)
	applyDiscounts(gt, &want, p.prices.datingTime(key))
	if equality.Semantic.DeepEqual(gt.Status, want) {
		return nil
	}
	before := gt.DeepCopy()
	if equality.Semantic.DeepEqual(gt.Status.AppliedDiscounts, want.AppliedDiscounts) &&
		(len(want.AppliedDiscounts) == 0 || !unjudged(gt.Status.Conditions, v1alpha1.GPUTeamDiscountsApplied, gt.Generation)) {
		gt.Status = want
		return p.writer.Status().Patch(ctx, gt, client.MergeFrom(before))
	}
	p.prices.pricing.Lock()
	defer p.prices.pricing.Unlock()
	ctx, cancel := context.WithTimeout(ctx, pricingTimeout)
	defer cancel()
	began := p.prices.now()
	applyDiscounts(before, &want, p.prices.datingTime(key))
	waits := false
	if agree, come := p.prices.clocks(ctx, began, time.Time{}); !agree {
		spec, stored := datedDiscounts(before)
		entries, left := heldBack(spec, stored, come, sameDiscount, billing.SmallerDiscount)
		held := discountsOf(entries)
		if left || !equality.Semantic.DeepEqual(held, want.AppliedDiscounts) || saysIgnored(want.Conditions, v1alpha1.ReasonAppliedDiscountChanged) {
			waits = true
			want.Conditions = withCondition(before.Status.Conditions, want.Conditions, metav1.Condition{Type: v1alpha1.GPUTeamDiscountsApplied,
				Status: metav1.ConditionFalse, Reason: v1alpha1.PoolReasonClocksDiffer, ObservedGeneration: gt.Generation,
				Message: "the change of spec.discounts waits: " + clocksDiffer + "; until then the discounts stay as applied, " + announcedStays})
		}
		want.AppliedDiscounts = held
	}
	waiting := fmt.Errorf("%w: the discounts of team %s", errPricesWait, gt.Spec.Team) // the publisher tries again
	if waits && equality.Semantic.DeepEqual(before.Status, want) {
		return waiting // said already
	}
	gt.Status = want
	err := p.writer.Status().Patch(ctx, gt, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	if err != nil && !refused(err) {
		p.prices.uncertain(teamPriceKey(gt.Name), before.ResourceVersion)
	}
	if err == nil && waits {
		return waiting
	}
	return err
}

// readDiscounts gives tariff the discounts of the teams as reader shows
// them. With live, the caller holds the lock (livePrices): a write of the
// publisher that may still land is an error, and the discount each team has
// at latest is noted.
func (p *SizesPublisher) readDiscounts(ctx context.Context, reader client.Reader, tariff *billing.Tariff, latest time.Time, live bool, names ...string) error {
	for _, team := range names {
		if team == "" {
			continue
		}
		gts, err := gpuTeamsOf(ctx, reader, team)
		if err != nil {
			return fmt.Errorf("%w: discounts of team %s: %w", errPricesUnread, team, err)
		}
		for _, gt := range gts {
			if live && p.mayStillLand(teamPriceKey(gt.Name), gt.ResourceVersion) {
				return fmt.Errorf("%w: GPUTeam %s: the last write of its discounts got no answer and may still arrive, until it changes", errPricesUnread, gt.Name)
			}
		}
		if err := tariff.SetTeam(team, gts); err != nil {
			return fmt.Errorf("%w: discounts of team %s: %w", errPricesUnread, team, err)
		}
		p.discounts.Complete(tariff, team, len(gts) > 0, func() time.Time { return p.latestTime(ctx) })
		if live {
			w, _ := tariff.At(latest, billing.Attrs{Team: team})
			p.took.note(teamPriceKey(team), w.DiscountFrom)
		}
	}
	return nil
}

// gpuTeamsOf are the GPUTeams that name team.
func gpuTeamsOf(ctx context.Context, reader client.Reader, team string) ([]v1alpha1.GPUTeam, error) {
	if billing.OneGPUTeam(team) {
		var gt v1alpha1.GPUTeam
		err := reader.Get(ctx, client.ObjectKey{Name: team}, &gt)
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return []v1alpha1.GPUTeam{gt}, err
	}
	var all v1alpha1.GPUTeamList
	if err := reader.List(ctx, &all); err != nil {
		return nil, err
	}
	var out []v1alpha1.GPUTeam
	for _, gt := range all.Items {
		if gt.Spec.Team == team {
			out = append(out, gt)
		}
	}
	return out, nil
}

// discountsChangedPredicate passes a GPUTeam whose applied discounts, or
// whose being the only one of its team, changed, and one deleted.
func discountsChangedPredicate() predicate.Predicate {
	unique := func(gt *v1alpha1.GPUTeam) metav1.Time {
		if c := meta.FindStatusCondition(gt.Status.Conditions, v1alpha1.GPUTeamUnique); c != nil {
			return c.LastTransitionTime
		}
		return metav1.Time{}
	}
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ook := e.ObjectOld.(*v1alpha1.GPUTeam)
			n, nok := e.ObjectNew.(*v1alpha1.GPUTeam)
			if !ook || !nok {
				return false
			}
			was, is := unique(o), unique(n)
			return !was.Equal(&is) || !equality.Semantic.DeepEqual(o.Status.AppliedDiscounts, n.Status.AppliedDiscounts)
		},
	}
}

// assignmentsBilledTo maps a GPUTeam to the reservations of the namespaces
// that carry its team now, whose records follow its discounts: not those
// admitted in the team (assignmentsOfTeam), since a namespace can move. A
// failed list is logged: the records follow at their next reconcile, each
// hour at its own discount.
func (r *GPUReservationReconciler) assignmentsBilledTo(ctx context.Context, obj client.Object) []reconcile.Request {
	gt, ok := obj.(*v1alpha1.GPUTeam)
	keys, known := r.teamPublisher.Keys()
	if !ok || gt.Spec.Team == "" || !known {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, mapTimeout)
	defer cancel()
	var nss corev1.NamespaceList
	if err := r.client.List(ctx, &nss, client.MatchingLabels{keys.Team: gt.Spec.Team}); err != nil {
		logf.FromContext(ctx).Error(err, "list the namespaces of a team: a change of its discounts is billed at the next reconcile of their reservations",
			"team", gt.Spec.Team)
		return nil
	}
	var reqs []reconcile.Request
	for i := range nss.Items {
		reqs = append(reqs, r.assignmentsInNamespace(ctx, &nss.Items[i])...)
	}
	return reqs
}
