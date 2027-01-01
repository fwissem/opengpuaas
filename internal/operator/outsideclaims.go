package operator

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

const (
	// ConditionPoolClaimsReserved tells whether every ResourceClaim that names a
	// pool made by hand belongs to a reservation (reportOutsideClaims). Ready
	// does not wait for it, and nothing is held or deleted for it.
	ConditionPoolClaimsReserved = "PoolClaimsReserved"
	// ReasonNoConfirmedReservation: for some nothing confirms it. Most were made
	// before the pool was protected, and hold or get a GPU without a reservation.
	// But a reservation that failed notes no claim, also when only its allocation
	// pod met a name conflict: then the claim named here is its own.
	ReasonNoConfirmedReservation = "NoConfirmedReservation"

	// claimPage is how many claims or reservations are read at once: 5, because
	// a user can make one object as large as the API server stores (1.5 MiB),
	// which takes several times that to read, and the operator has 256 MiB.
	claimPage = 5
	// claimsLimit is the time for one look: users choose how many claims there
	// are, and everything else the operator does waits for it.
	claimsLimit = 30 * time.Second
	// claimsEvery is the time between two looks, less than resyncPeriod.
	claimsEvery = 5 * time.Minute
)

// poolsByHand are the pools made by hand that are in force, sorted: those of the
// last valid spec, and those that the policies or the running Deployments still
// have, while a change is held or rolls out. Without the settings that the
// operator writes with the policies, there may be others (known is false).
func poolsByHand(st *v1alpha1.OpenGPUaaSStatus) (names []string, known bool) {
	names = slices.Clone(st.AppliedSpec.Pools)
	if known = st.PolicySettings != nil; known {
		for _, name := range slices.Concat(st.PolicySettings.Pools, st.ObservedPools) {
			if !slices.Contains(st.PolicySettings.ManagedPools, name) {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names), known
}

// reportOutsideClaims names the claims for the pools made by hand (poolsByHand)
// that no reservation is confirmed for, on ConditionPoolClaimsReserved. Managed
// pools need no such look: their DeviceClass is not made while there is such a
// claim (NextClassStep). Between two looks it says the last result again, as the
// write of the status that had it may have been lost.
func (r *Reconciler) reportOutsideClaims(ctx context.Context, cr *v1alpha1.OpenGPUaaS) {
	if cr.Status.AppliedSpec == nil {
		return
	}
	names, known := poolsByHand(&cr.Status)
	if said := r.claimsSaid; said.Type != "" && slices.Equal(names, r.claimsPools) && known == r.claimsPoolsKnown && r.now().Sub(r.claimsLooked) < claimsEvery {
		setCondition(cr, said.Type, said.Status == metav1.ConditionTrue, said.Reason, said.Message)
		return
	}
	defer func() { r.claimsSaid = *meta.FindStatusCondition(cr.Status.Conditions, ConditionPoolClaimsReserved) }()
	r.claimsPools, r.claimsPoolsKnown, r.claimsLooked = names, known, r.now()
	if len(names) == 0 && known {
		setCondition(cr, ConditionPoolClaimsReserved, true, "NoPools", "no pool is made by hand")
		return
	}
	outside, err := r.outsideClaims(ctx, names)
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "cannot read all claims and reservations to find the claims outside every reservation")
	}
	switch {
	case len(outside) > 0:
		msg := pools.CountText(len(outside), "ResourceClaim for a pool made by hand has", "ResourceClaims for the pools made by hand have") +
			" no confirmed reservation and may hold or get a GPU without one: " + pools.NameList(outside) +
			". This list can be some minutes old, and a platform component may need a claim: a cluster administrator looks at each one before deleting it. " +
			"oc -n <namespace> get resourceclaim <name> -o yaml shows its owner and, in status.reservedFor, the pods that use it. " +
			"A claim can still be a reservation's own when its owner is a GPUReservation that exists and it is called gpur-<reservation>, a long name shortened. One cause is another pod with the name of the allocation pod. " +
			"Then look at the reservation first: being in this list is no reason to delete the claim. Only when it is nobody's, stop its pods, then delete it. " +
			"Check 20 of scripts/preflight.sh gives a list with no limit of length, but leaves out a claim that carries the label and the owner of a reservation"
		if err != nil || !known {
			msg = "at least " + msg
		}
		if err != nil {
			msg += "; not everything could be read here, and check 20 has no limit of time"
		}
		setCondition(cr, ConditionPoolClaimsReserved, false, ReasonNoConfirmedReservation, msg)
	case err != nil:
		why := cmp.Or(string(apierrors.ReasonForError(err)), "see the log of the operator")
		if errors.Is(err, context.DeadlineExceeded) {
			why = "it took more than " + claimsLimit.String()
		}
		setCondition(cr, ConditionPoolClaimsReserved, false, "Unreadable", "cannot tell whether every ResourceClaim for a pool made by hand belongs to a reservation: the claims and the reservations cannot all be read: "+why+"; check 20 of scripts/preflight.sh reads them with no limit of time")
	case !known:
		setCondition(cr, ConditionPoolClaimsReserved, false, "PoolsUnknown", "cannot tell whether every ResourceClaim for a pool made by hand belongs to a reservation: the operator has not written the settings of the policies yet, so another pool may be in force")
	default:
		setCondition(cr, ConditionPoolClaimsReserved, true, "Reserved", "every ResourceClaim for a pool made by hand belongs to a reservation")
	}
}

// outsideClaims gives the claims for these pools that no reservation is
// confirmed for, also beside an error, which says that there may be more. The
// reservations are read before the claims, and again after them when a claim is
// left: a name in the text must not be that of a claim in use.
func (r *Reconciler) outsideClaims(ctx context.Context, names []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, claimsLimit)
	defer cancel()
	found := pools.NewOutsideClaims(names)
	addReservations := func(l *v1alpha1.GPUReservationList) { found.AddReservations(l.Items) }
	reservationsErr := eachPage(ctx, r.Kube, addReservations)
	claimsErr := eachPage(ctx, r.Kube, func(l *resourcev1.ResourceClaimList) { found.AddClaims(l.Items) })
	if len(found.Names(true)) > 0 {
		reservationsErr = errors.Join(reservationsErr, eachPage(ctx, r.Kube, addReservations))
	}
	return found.Names(reservationsErr == nil), errors.Join(reservationsErr, claimsErr)
}

// eachPage reads a list in pages of claimPage. Each page is a new list, so that
// the one before it can go.
func eachPage[L any, P interface {
	*L
	client.ObjectList
}](ctx context.Context, k Kube, look func(P)) error {
	return pagesOf(ctx, k, func() P { return new(L) }, look)
}

// pagesOf is eachPage for a list that needs more than its type, as its kind.
func pagesOf[P client.ObjectList](ctx context.Context, k Kube, empty func() P, look func(P)) error {
	opts := []client.ListOption{client.Limit(claimPage)}
	for {
		list := empty()
		if err := k.List(ctx, list, opts...); err != nil {
			return err
		}
		look(list)
		if list.GetContinue() == "" {
			return nil
		}
		opts = []client.ListOption{client.Limit(claimPage), client.Continue(list.GetContinue())}
	}
}
