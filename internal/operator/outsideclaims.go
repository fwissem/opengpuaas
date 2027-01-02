package operator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

const (
	// ConditionPoolClaimsReserved tells whether the last look found a
	// ResourceClaim that names a pool made by hand and has no confirmed
	// reservation (reportOutsideClaims). Ready does not wait for it, and nothing
	// is held or deleted for it.
	ConditionPoolClaimsReserved = "PoolClaimsReserved"
	// ReasonNoOutsideClaimFound: none was found, by the marks of each claim. It
	// is no proof: marks can be false (OutsideClaims).
	ReasonNoOutsideClaimFound = "NoOutsideClaimFound"
	// ReasonNoConfirmedReservation: for some nothing confirms it. Most were made
	// before the pool was protected, and hold or get a GPU without a reservation.
	// But the claim named here can be a reservation's own: when that failed, also
	// if only its allocation pod met a name conflict, when the claim lost its
	// label, and while it is being deleted.
	ReasonNoConfirmedReservation = "NoConfirmedReservation"

	// ReasonNotProtectedYet: the last look found none, but one can still have
	// come after it (seeClaimGuards).
	ReasonNotProtectedYet = "NotProtectedYet"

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

// claimsState is what the result of a look rests on, beside the names of the
// pools: a change of it makes the next pass look again at once.
type claimsState struct {
	known   bool   // the names are all those in force (poolsByHand)
	guards  string // the version of the policies that refuse others' claims; empty: not in force for all these pools
	settled bool   // they were so for classProtected before the look began
}

// seeClaimGuards reads back the policies, with their bindings, that refuse the
// claims of others, and notes since when they are as they are (claimGuards). It
// tells whether they are in force for all these pools. The answer to a write
// proves less: the API servers follow a policy a moment later, and somebody may
// have changed it since. A fault keeps what was noted, as the version tells
// whether anything was changed meanwhile.
func (r *Reconciler) seeClaimGuards(ctx context.Context, cr *v1alpha1.OpenGPUaaS, names []string) (bool, error) {
	want, err := r.appliedLast(cr)
	if err != nil {
		return false, err
	}
	version := ""
	for _, name := range slices.Sorted(maps.Keys(namePolicies)) {
		if namePolicies[name] != managedNamesList {
			continue
		}
		live, err := r.livePolicyAndBinding(ctx, name)
		if err != nil {
			return false, err
		}
		rules := classRules{want: want, removalRules: removalRules{denial: map[[2]string]*unstructured.Unstructured{}}}
		for _, kind := range []string{vapGVK.Kind, vapGVK.Kind + "Binding"} {
			key := [2]string{kind, name}
			if rules.denial[key] = live[kind]; !rules.refuses(key) {
				return false, nil
			}
			version += fmt.Sprintf("%s/%d ", live[kind].GetUID(), live[kind].GetGeneration())
		}
		done, warnings := TypeCheckResult(live[vapGVK.Kind])
		if !done || len(warnings) > 0 || slices.ContainsFunc(names, func(pool string) bool { return !rules.lists(name, "pools", pool) }) {
			return false, nil
		}
	}
	if version != r.claimGuards.version {
		r.claimGuards = guardSight{version: version, since: r.now()}
	}
	return true, nil
}

// reportOutsideClaims names the claims for the pools made by hand (poolsByHand)
// that no reservation is confirmed for, on ConditionPoolClaimsReserved. Managed
// pools need no such look: their DeviceClass is not made while there is such a
// claim (NextClassStep). Between two looks it says the last result again, as the
// write of the status that had it may have been lost.
//
// A result is only as good as the protection was before its look: a claim can
// come as long as an API server does not refuse it. So a change of the
// protection makes it look at once, and it says that none was found only after
// a look that began classProtected later. That says what the look found, not
// what is true of every claim: one made with false marks while the protection
// was away is not found. It returns when that look is due; 0: the next pass is
// soon enough.
func (r *Reconciler) reportOutsideClaims(ctx context.Context, cr *v1alpha1.OpenGPUaaS) time.Duration {
	if cr.Status.AppliedSpec == nil {
		return 0
	}
	began := r.now()
	names, known := poolsByHand(&cr.Status)
	state := claimsState{known: known}
	var again time.Duration
	if len(names) > 0 {
		inForce, err := r.seeClaimGuards(ctx, cr, names)
		if err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "cannot read the policies that refuse the claims outside every reservation")
			again = waitAssignment // or the look that is due could be missed
		}
		if inForce {
			left := r.claimGuards.since.Add(classProtected).Sub(began)
			state.guards, state.settled = r.claimGuards.version, left <= 0
			if !state.settled {
				again = max(left, time.Second)
			}
		}
	}
	if said := r.claimsSaid; said.Type != "" && slices.Equal(names, r.claimsPools) && state == r.claimsState && began.Sub(r.claimsLooked) < claimsEvery {
		setCondition(cr, said.Type, said.Status == metav1.ConditionTrue, said.Reason, said.Message)
		return again
	}
	defer func() { r.claimsSaid = *meta.FindStatusCondition(cr.Status.Conditions, ConditionPoolClaimsReserved) }()
	r.claimsPools, r.claimsState, r.claimsLooked = names, state, began
	if len(names) == 0 && known {
		setCondition(cr, ConditionPoolClaimsReserved, true, "NoPools", "no pool is made by hand")
		return 0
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
			"A claim can still be a reservation's own when its owner is a GPUReservation that exists and it is called gpur-<reservation>, a long name shortened, also without the label " + reservation.LabelPartOf + "=" + reservation.PartOfValue + " or while it is being deleted. One cause is another pod with the name of the allocation pod. " +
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
	case !state.settled:
		setCondition(cr, ConditionPoolClaimsReserved, false, ReasonNotProtectedYet, "cannot tell yet whether a ResourceClaim for a pool made by hand has no reservation: the last look found none, but the policies that refuse such claims are not known to be in force for all these pools, unchanged, for "+classProtected.String()+", or cannot be read (see the log of the operator). Until then one can still be made. The operator looks again by itself")
	default:
		setCondition(cr, ConditionPoolClaimsReserved, true, ReasonNoOutsideClaimFound, "no claim without a reservation was found for the pools made by hand at the last look, which can be some minutes old. It goes by the label, owner, name and pool of each claim, not by what the claim asks for. A claim made with false marks while the protection was away is not found by this look: after such a time a cluster administrator compares the claims with their reservations (administrator guide, Pools and sizes, \"After a time without protection\")")
	}
	return again
}

// sooner is the result with the next pass no later than again; 0: as it is. One
// with no time is that of an error, which is tried again soon.
func sooner(res ctrl.Result, again time.Duration) ctrl.Result {
	if again > 0 && res.RequeueAfter > again {
		res.RequeueAfter = again
	}
	return res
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
