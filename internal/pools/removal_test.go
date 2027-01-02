package pools

import (
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

const removalPool = "pool-a"

// removalReservation is a reservation of the pool with its own UID and a
// claim named gpur-<name>, as removalClaim names it.
func removalReservation(name string, phase v1alpha1.GPUReservationPhase, change func(*v1alpha1.GPUReservation)) v1alpha1.GPUReservation {
	ga := v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: name, UID: types.UID("uid-" + name), Finalizers: []string{reservation.Finalizer}},
		Spec:       v1alpha1.GPUReservationSpec{Pool: removalPool},
		Status:     v1alpha1.GPUReservationStatus{Phase: phase, ClaimName: "gpur-" + name},
	}
	if change != nil {
		change(&ga)
	}
	return ga
}

func removalClaim(name string, change func(*resourcev1.ResourceClaim), requests ...resourcev1.DeviceRequest) resourcev1.ResourceClaim {
	claim := resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "gpur-" + name, UID: types.UID("claim-" + name)},
		Spec:       resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: requests}},
	}
	if change != nil {
		change(&claim)
	}
	return claim
}

func exactly(class string) resourcev1.DeviceRequest {
	return resourcev1.DeviceRequest{Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: class}}
}

func firstAvailable(classes ...string) resourcev1.DeviceRequest {
	var r resourcev1.DeviceRequest
	for _, class := range classes {
		r.FirstAvailable = append(r.FirstAvailable, resourcev1.DeviceSubRequest{DeviceClassName: class})
	}
	return r
}

// ownedBy makes the claim the reservation's own, as the controller makes it.
func ownedBy(name string) func(*resourcev1.ResourceClaim) {
	yes := true
	return func(c *resourcev1.ResourceClaim) {
		c.Labels = map[string]string{reservation.LabelPartOf: reservation.PartOfValue}
		c.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUReservation",
			Name: name, UID: types.UID("uid-" + name), Controller: &yes,
		}}
	}
}

func allocated(c *resourcev1.ResourceClaim) {
	c.Status.Allocation = &resourcev1.AllocationResult{}
}

// both applies two changes to one claim.
func both(a, b func(*resourcev1.ResourceClaim)) func(*resourcev1.ResourceClaim) {
	return func(c *resourcev1.ResourceClaim) { a(c); b(c) }
}

func deleted(ga *v1alpha1.GPUReservation) {
	now := metav1.NewTime(time.Unix(1, 0))
	ga.DeletionTimestamp = &now
}

func lifetime(ga *v1alpha1.GPUReservation) {
	ga.Spec.Kind = v1alpha1.KindLifetime
	ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved}
	ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionLifetime, Status: metav1.ConditionTrue}}
}

func TestCountRemoval(t *testing.T) {
	t.Parallel()
	type reservations = []v1alpha1.GPUReservation
	type claims = []resourcev1.ResourceClaim
	for _, tc := range []struct {
		name         string
		reservations reservations
		claims       claims
		want         RemovalCount
		held         bool
	}{
		{name: "nothing left"},
		{
			name:         "running",
			reservations: reservations{removalReservation("a", v1alpha1.PhaseReserved, nil)},
			claims:       claims{removalClaim("a", both(ownedBy("a"), allocated), exactly(removalPool))},
			want:         RemovalCount{Running: 1}, held: true,
		},
		{
			name:         "expired and not yet released",
			reservations: reservations{removalReservation("a", v1alpha1.PhaseExpired, nil)},
			want:         RemovalCount{Running: 1}, held: true,
		},
		{
			name:         "without an end date, once in each of the two numbers",
			reservations: reservations{removalReservation("a", v1alpha1.PhaseReserved, lifetime), removalReservation("b", v1alpha1.PhaseReserved, nil)},
			want:         RemovalCount{Running: 2, NoEndDate: 1}, held: true,
		},
		{
			name: "a Lifetime that is asked for and not active has an end date",
			reservations: reservations{removalReservation("a", v1alpha1.PhaseReserved, func(ga *v1alpha1.GPUReservation) {
				ga.Spec.Kind = v1alpha1.KindLifetime
			})},
			want: RemovalCount{Running: 1}, held: true,
		},
		{
			name: "being released, by its phase or by its deletion",
			reservations: reservations{
				removalReservation("a", v1alpha1.PhaseReleasing, nil),
				removalReservation("b", v1alpha1.PhaseReserved, func(ga *v1alpha1.GPUReservation) { lifetime(ga); deleted(ga) }),
				removalReservation("c", v1alpha1.PhaseFailed, deleted),
			},
			want: RemovalCount{Releasing: 3}, held: true,
		},
		{
			name: "waiting, before the first look of the controller too",
			reservations: reservations{
				removalReservation("a", v1alpha1.PhasePending, nil),
				removalReservation("b", "", nil),
			},
			want: RemovalCount{Waiting: 2}, held: true,
		},
		{
			name:         "a claim without a card yet is the waiting request's own",
			reservations: reservations{removalReservation("a", v1alpha1.PhasePending, nil)},
			claims:       claims{removalClaim("a", ownedBy("a"), exactly(removalPool))},
			want:         RemovalCount{Waiting: 1}, held: true,
		},
		{
			name:         "a card the status does not show yet",
			reservations: reservations{removalReservation("a", v1alpha1.PhasePending, nil)},
			claims:       claims{removalClaim("a", both(ownedBy("a"), allocated), exactly(removalPool))},
			want:         RemovalCount{Running: 1}, held: true,
		},
		{
			name:         "failed without a claim is listed and holds nothing",
			reservations: reservations{removalReservation("a", v1alpha1.PhaseFailed, nil)},
			want:         RemovalCount{Failed: 1},
		},
		{
			name:         "failed with a claim holds",
			reservations: reservations{removalReservation("a", v1alpha1.PhaseFailed, nil)},
			claims:       claims{removalClaim("a", ownedBy("a"), exactly(removalPool))},
			want:         RemovalCount{Waiting: 1}, held: true,
		},
		{
			name:         "failed with a claim that has a card",
			reservations: reservations{removalReservation("a", v1alpha1.PhaseFailed, nil)},
			claims:       claims{removalClaim("a", both(ownedBy("a"), allocated), exactly(removalPool))},
			want:         RemovalCount{Running: 1}, held: true,
		},
		{
			name: "claims outside a reservation: exact, every alternative, one of several requests, being deleted",
			claims: claims{
				removalClaim("a", nil, exactly(removalPool)),
				removalClaim("b", nil, firstAvailable("pool-ab", removalPool)),
				removalClaim("c", nil, exactly("pool-ab"), exactly(removalPool), exactly(removalPool)),
				removalClaim("d", func(c *resourcev1.ResourceClaim) {
					now := metav1.NewTime(time.Unix(1, 0))
					c.DeletionTimestamp = &now
				}, exactly(removalPool)),
			},
			want: RemovalCount{OutsideClaims: 4}, held: true,
		},
		{
			name:         "a claim that lost its owner is outside, also when it is still kept for the reservation",
			reservations: reservations{removalReservation("a", v1alpha1.PhaseReleasing, deleted)},
			claims: claims{removalClaim("a", func(c *resourcev1.ResourceClaim) {
				c.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{{APIGroup: "opengpuaas.io", Resource: "gpureservations", Name: "a", UID: "uid-a"}}
			}, exactly(removalPool))},
			want: RemovalCount{Releasing: 1, OutsideClaims: 1}, held: true,
		},
		{
			name: "the product's labels prove nothing: a claim from before the installation can carry them",
			claims: claims{removalClaim("a", func(c *resourcev1.ResourceClaim) {
				c.Labels = map[string]string{"app.kubernetes.io/part-of": "opengpuaas", "opengpuaas.io/reservation": "a"}
			}, exactly(removalPool))},
			want: RemovalCount{OutsideClaims: 1}, held: true,
		},
		{
			name:   "a claim whose reservation is gone",
			claims: claims{removalClaim("a", ownedBy("a"), exactly(removalPool))},
			want:   RemovalCount{OutsideClaims: 1}, held: true,
		},
		{
			name:         "a second claim that says it is the reservation's, by another name",
			reservations: reservations{removalReservation("a", v1alpha1.PhaseFailed, nil)},
			claims:       claims{removalClaim("b", ownedBy("a"), exactly(removalPool))},
			want:         RemovalCount{Failed: 1, OutsideClaims: 1}, held: true,
		},
		{
			name:         "an owner that is not the controlling one",
			reservations: reservations{removalReservation("a", v1alpha1.PhaseFailed, nil)},
			claims: claims{removalClaim("a", both(ownedBy("a"), func(c *resourcev1.ResourceClaim) {
				c.OwnerReferences[0].Controller = nil
			}), exactly(removalPool))},
			want: RemovalCount{Failed: 1, OutsideClaims: 1}, held: true,
		},
		{
			name:         "an owner of another kind",
			reservations: reservations{removalReservation("a", v1alpha1.PhaseFailed, nil)},
			claims: claims{removalClaim("a", both(ownedBy("a"), func(c *resourcev1.ResourceClaim) {
				c.OwnerReferences[0].Kind = "Pod"
			}), exactly(removalPool))},
			want: RemovalCount{Failed: 1, OutsideClaims: 1}, held: true,
		},
		{
			name: "a claim the status does not name yet",
			reservations: reservations{removalReservation("a", v1alpha1.PhasePending, func(ga *v1alpha1.GPUReservation) {
				ga.Status.ClaimName = ""
			})},
			claims: claims{removalClaim("a", ownedBy("a"), exactly(removalPool))},
			want:   RemovalCount{Waiting: 1, OutsideClaims: 1}, held: true,
		},
		{
			name:         "the right owner name and the wrong UID: a claim of an earlier reservation",
			reservations: reservations{removalReservation("a", v1alpha1.PhaseFailed, func(ga *v1alpha1.GPUReservation) { ga.UID = "uid-again" })},
			claims:       claims{removalClaim("a", ownedBy("a"), exactly(removalPool))},
			want:         RemovalCount{Failed: 1, OutsideClaims: 1}, held: true,
		},
		{
			name: "a claim of a reservation of another pool, and one of another namespace, are outside",
			reservations: reservations{
				removalReservation("a", v1alpha1.PhaseReserved, func(ga *v1alpha1.GPUReservation) { ga.Spec.Pool = "pool-ab" }),
				removalReservation("b", v1alpha1.PhaseFailed, func(ga *v1alpha1.GPUReservation) { ga.Namespace = "ns-b" }),
			},
			claims: claims{
				removalClaim("a", ownedBy("a"), exactly(removalPool)),
				removalClaim("b", ownedBy("b"), exactly(removalPool)),
			},
			want: RemovalCount{Failed: 1, OutsideClaims: 2}, held: true,
		},
		{
			name:         "other pools do not count",
			reservations: reservations{removalReservation("a", v1alpha1.PhaseReserved, func(ga *v1alpha1.GPUReservation) { ga.Spec.Pool = "pool-ab" })},
			claims:       claims{removalClaim("a", nil, exactly("pool-ab"), firstAvailable("pool-ab")), removalClaim("b", nil)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := CountRemoval(removalPool, tc.reservations, tc.claims)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("count = %+v, want %+v", got, tc.want)
			}
			if got.Held() != tc.held {
				t.Errorf("held = %v, want %v", got.Held(), tc.held)
			}
			// What is kept of them, page by page, counts the same.
			names := []string{"another", removalPool}
			var ofReservations reservations
			for i := range tc.reservations {
				ofReservations = KeepReservations(ofReservations, tc.reservations[i:i+1], names)
			}
			var ofClaims claims
			for i := range tc.claims {
				ofClaims = KeepClaims(ofClaims, tc.claims[i:i+1], names)
			}
			if kept, err := CountRemoval(removalPool, ofReservations, ofClaims); err != nil || kept != tc.want {
				t.Errorf("count of what is kept = %+v, %v, want %+v", kept, err, tc.want)
			}
		})
	}
	if _, err := CountRemoval("", nil, nil); err == nil {
		t.Error("an empty pool name was accepted")
	}
}
