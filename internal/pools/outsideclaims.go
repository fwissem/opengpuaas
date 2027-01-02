package pools

import (
	"slices"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// OutsideClaims finds, page by page, the ResourceClaims that name a pool and
// have no confirmed reservation of it: made before the pool was protected, most
// hold or get a GPU outside every rule. Users choose how many claims and
// reservations there are and how large, so only names, owners and pools stay.
type OutsideClaims struct {
	pools    []string
	reserved map[types.UID]v1alpha1.GPUReservation
	found    []outsideClaim
}

// maxOwnerText is the longest name of a Kubernetes object; a UID is shorter.
const maxOwnerText = 253

type outsideClaim struct {
	claim resourcev1.ResourceClaim // its namespace, name and an owner that can be its reservation
	pools []string                 // those of OutsideClaims that it names
}

// NewOutsideClaims looks for claims that name one of these pools.
func NewOutsideClaims(pools []string) *OutsideClaims {
	return &OutsideClaims{pools: pools, reserved: map[types.UID]v1alpha1.GPUReservation{}}
}

// AddReservations takes a page of the reservations. Those read before the
// claims and those read after them both count: one may end in between, and
// another begin.
func (o *OutsideClaims) AddReservations(reservations []v1alpha1.GPUReservation) {
	for i := range reservations {
		ga := &reservations[i]
		// One that is Failed was refused, or met a claim or pod that is not
		// its own, so it confirms no claim. The claim name it may note says
		// nothing: the controller notes it before it looks for the claim. The
		// claim of one whose allocation pod met a name conflict is its own all
		// the same: whoever shows the names must say so. Without the finalizer
		// the reservation is not admitted yet, or was let go: the controller
		// made no claim for it, or its claim is gone.
		looked := ga.Status.Phase != v1alpha1.PhaseFailed && slices.Contains(ga.Finalizers, reservation.Finalizer)
		if !looked || !slices.Contains(o.pools, ga.Spec.Pool) {
			continue
		}
		o.reserved[ga.UID] = v1alpha1.GPUReservation{
			ObjectMeta: metav1.ObjectMeta{Namespace: ga.Namespace, Name: ga.Name, UID: ga.UID, DeletionTimestamp: ga.DeletionTimestamp},
			Spec:       v1alpha1.GPUReservationSpec{Pool: ga.Spec.Pool},
		}
	}
}

// AddClaims takes a page of the claims.
func (o *OutsideClaims) AddClaims(claims []resourcev1.ResourceClaim) {
	for i := range claims {
		claim := &claims[i]
		var named []string
		for _, pool := range o.pools {
			if claimNames(claim, pool) {
				named = append(named, pool)
			}
		}
		if len(named) == 0 {
			continue
		}
		c := outsideClaim{pools: named}
		c.claim.Namespace, c.claim.Name, c.claim.DeletionTimestamp = claim.Namespace, claim.Name, claim.DeletionTimestamp
		// The controller labels every claim it makes, and its copy holds no
		// other. It reads one without the label only in a few cases, as when it
		// makes its own and the name is taken, so it may never judge it: such a
		// claim is named, and can be one in use that lost its label.
		labelled := claim.Labels[reservation.LabelPartOf] == reservation.PartOfValue
		// The texts of an owner are the user's, of any length: only an owner
		// that can be the reservation of this claim is kept. Without one the
		// claim has no confirmed reservation, whatever is read later.
		if owner := metav1.GetControllerOf(claim); labelled && owner != nil && owner.Kind == "GPUReservation" &&
			len(owner.Name) <= maxOwnerText && len(owner.UID) <= maxOwnerText && claim.Name == reservation.ClaimName(owner.Name) {
			c.claim.OwnerReferences = []metav1.OwnerReference{{Kind: owner.Kind, Name: owner.Name, UID: owner.UID, Controller: new(true)}}
		}
		if !o.isReserved(&c) {
			o.found = append(o.found, c)
		}
	}
}

// isReserved tells whether the claim has the marks of the one that the controller
// makes for a reservation: namespace, controlling owner and name, its pool and no
// other one, and the label (AddClaims). The label alone proves nothing, and an
// owner alone would cover any number of claims. The controller does not judge a
// claim that is being deleted, and a pod can keep it for long: it counts only
// while its reservation is being deleted too, as the release then ends it.
func (o *OutsideClaims) isReserved(c *outsideClaim) bool {
	owner := metav1.GetControllerOf(&c.claim)
	if owner == nil {
		return false
	}
	ga, ok := o.reserved[owner.UID]
	return ok && (c.claim.DeletionTimestamp == nil || ga.DeletionTimestamp != nil) && ga.Namespace == c.claim.Namespace && controls(&ga, &c.claim) &&
		slices.Equal(c.pools, []string{ga.Spec.Pool}) && c.claim.Name == reservation.ClaimName(ga.Name)
}

// Names gives the claims with no confirmed reservation as namespace/name. The first
// of each namespace comes before the second of any, so that one namespace with
// many claims does not push the others out of a bounded text. Unless all
// reservations were read, a claim that says it belongs to one is left out:
// nothing proves that it does not.
func (o *OutsideClaims) Names(allReservations bool) []string {
	byNamespace := map[string][]string{}
	for i := range o.found {
		c := &o.found[i]
		owner := metav1.GetControllerOf(&c.claim)
		unsure := !allReservations && owner != nil && owner.Kind == "GPUReservation"
		if unsure || o.isReserved(c) {
			continue
		}
		byNamespace[c.claim.Namespace] = append(byNamespace[c.claim.Namespace], c.claim.Name)
	}
	type place struct {
		turn int
		name string
	}
	var places []place
	for namespace, names := range byNamespace {
		slices.Sort(names)
		for turn, name := range names {
			places = append(places, place{turn, namespace + "/" + name})
		}
	}
	slices.SortFunc(places, func(a, b place) int {
		if a.turn != b.turn {
			return a.turn - b.turn
		}
		return strings.Compare(a.name, b.name)
	})
	names := make([]string, len(places))
	for i, p := range places {
		names[i] = p.name
	}
	return names
}
