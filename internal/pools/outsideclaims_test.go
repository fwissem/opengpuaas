package pools

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

func inNamespace(ns string) func(*resourcev1.ResourceClaim) {
	return func(c *resourcev1.ResourceClaim) { c.Namespace = ns }
}

func named(name string) func(*resourcev1.ResourceClaim) {
	return func(c *resourcev1.ResourceClaim) { c.Name = name }
}

func TestOutsideClaims(t *testing.T) {
	t.Parallel()
	noted := removalReservation("r1", v1alpha1.PhaseReserved, nil)
	fresh := removalReservation("r1", v1alpha1.PhasePending, func(ga *v1alpha1.GPUReservation) { ga.Status.ClaimName = "" })
	other := removalReservation("r1", v1alpha1.PhaseReserved, func(ga *v1alpha1.GPUReservation) { ga.Spec.Pool = "pool-b" })
	refused := removalReservation("r1", v1alpha1.PhaseFailed, func(ga *v1alpha1.GPUReservation) { ga.Status.ClaimName = "" })
	ending := removalReservation("r1", v1alpha1.PhaseReleasing, deleted)
	overQuota := removalReservation("r1", v1alpha1.PhaseFailed, nil) // the claim name is noted before the quota is looked at
	waiting := removalReservation("r1", v1alpha1.PhasePending, nil)
	let := removalReservation("r1", v1alpha1.PhaseReleasing, func(ga *v1alpha1.GPUReservation) {
		deleted(ga)
		ga.Finalizers = []string{"example.com/somebody"} // released, but somebody else keeps the object
	})
	unadmitted := removalReservation("r1", "", func(ga *v1alpha1.GPUReservation) { ga.Finalizers, ga.Status.ClaimName = nil, "" })
	noLabel := func(c *resourcev1.ResourceClaim) { ownedBy("r1")(c); c.Labels = nil }
	deletedClaim := func(c *resourcev1.ResourceClaim) { c.DeletionTimestamp = ending.DeletionTimestamp }
	const early = "ns-a/gpur-r1"
	for name, tc := range map[string]struct {
		claim        resourcev1.ResourceClaim
		reservations []v1alpha1.GPUReservation
		want         string
	}{
		"nobody's":   {claim: removalClaim("r1", nil, exactly(removalPool)), want: early},
		"with a GPU": {claim: removalClaim("r1", allocated, exactly(removalPool)), want: early},
		"with admin access": {claim: removalClaim("r1", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests[0].Exactly.AdminAccess = new(true)
		}, exactly(removalPool)), want: early},
		"an alternative":                     {claim: removalClaim("r1", nil, exactly("nic"), firstAvailable("nic", removalPool)), want: early},
		"another class":                      {claim: removalClaim("r1", nil, exactly("nic"))},
		"no request":                         {claim: removalClaim("r1", nil)},
		"the reservation's":                  {claim: removalClaim("r1", ownedBy("r1"), exactly(removalPool)), reservations: []v1alpha1.GPUReservation{noted}},
		"its name not noted yet":             {claim: removalClaim("r1", ownedBy("r1"), exactly(removalPool)), reservations: []v1alpha1.GPUReservation{fresh}},
		"being released":                     {claim: removalClaim("r1", ownedBy("r1"), exactly(removalPool)), reservations: []v1alpha1.GPUReservation{ending}},
		"deleted, its reservation is not":    {claim: removalClaim("r1", both(ownedBy("r1"), deletedClaim), exactly(removalPool)), reservations: []v1alpha1.GPUReservation{waiting}, want: early},
		"deleted with its reservation":       {claim: removalClaim("r1", both(ownedBy("r1"), deletedClaim), exactly(removalPool)), reservations: []v1alpha1.GPUReservation{ending}},
		"of a refused reservation":           {claim: removalClaim("r1", ownedBy("r1"), exactly(removalPool)), reservations: []v1alpha1.GPUReservation{refused}, want: early},
		"a second claim, no name noted":      {claim: removalClaim("r1", both(ownedBy("r1"), named("second")), exactly(removalPool)), reservations: []v1alpha1.GPUReservation{fresh}, want: "ns-a/second"},
		"of one refused with the name noted": {claim: removalClaim("r1", ownedBy("r1"), exactly(removalPool)), reservations: []v1alpha1.GPUReservation{overQuota}, want: early},
		"of one that waits, no label":        {claim: removalClaim("r1", noLabel, exactly(removalPool)), reservations: []v1alpha1.GPUReservation{waiting}, want: early},
		"put in the place of a running one":  {claim: removalClaim("r1", noLabel, exactly(removalPool)), reservations: []v1alpha1.GPUReservation{noted}, want: early},
		"of one that was let go":             {claim: removalClaim("r1", ownedBy("r1"), exactly(removalPool)), reservations: []v1alpha1.GPUReservation{let}, want: early},
		"of one not admitted yet": {claim: removalClaim("r1", ownedBy("r1"), exactly(removalPool)),
			reservations: []v1alpha1.GPUReservation{unadmitted}, want: early},
		"with another pool beside its own": {claim: removalClaim("r1", ownedBy("r1"), exactly(removalPool), exactly("pool-b")), reservations: []v1alpha1.GPUReservation{noted}, want: early},
		"only the label": {claim: removalClaim("r1", func(c *resourcev1.ResourceClaim) {
			c.Labels = map[string]string{"app.kubernetes.io/part-of": "opengpuaas"}
		}, exactly(removalPool)), reservations: []v1alpha1.GPUReservation{noted}, want: early},
		"the UID of another reservation": {claim: removalClaim("r1", func(c *resourcev1.ResourceClaim) { ownedBy("r1")(c); c.OwnerReferences[0].UID = "uid-r2" }, exactly(removalPool)), reservations: []v1alpha1.GPUReservation{noted}, want: early},
		"an owner that is no controller": {claim: removalClaim("r1", func(c *resourcev1.ResourceClaim) { ownedBy("r1")(c); c.OwnerReferences[0].Controller = nil }, exactly(removalPool)), reservations: []v1alpha1.GPUReservation{noted}, want: early},
		"a second claim of the owner":    {claim: removalClaim("r1", both(ownedBy("r1"), named("second")), exactly(removalPool)), reservations: []v1alpha1.GPUReservation{noted}, want: "ns-a/second"},
		"in another namespace":           {claim: removalClaim("r1", both(ownedBy("r1"), inNamespace("ns-b")), exactly(removalPool)), reservations: []v1alpha1.GPUReservation{noted}, want: "ns-b/gpur-r1"},
		"a reservation of another pool":  {claim: removalClaim("r1", ownedBy("r1"), exactly(removalPool)), reservations: []v1alpha1.GPUReservation{other}, want: early},
		"a reservation that is gone":     {claim: removalClaim("r1", ownedBy("r1"), exactly(removalPool)), want: early},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := NewOutsideClaims([]string{"pool-b", removalPool})
			o.AddClaims([]resourcev1.ResourceClaim{tc.claim})
			o.AddReservations(tc.reservations)
			if got := strings.Join(o.Names(true), " "); got != tc.want {
				t.Errorf("named %q with the reservations read after the claims, want %q", got, tc.want)
			}
			o = NewOutsideClaims([]string{"pool-b", removalPool})
			o.AddReservations(tc.reservations)
			o.AddClaims([]resourcev1.ResourceClaim{tc.claim})
			if got := strings.Join(o.Names(true), " "); got != tc.want {
				t.Errorf("named %q with the reservations read before the claims, want %q", got, tc.want)
			}
		})
	}
}

// TestOutsideClaimsNamesAreFair: a team with many claims does not push the
// names of the others out of a bounded text.
func TestOutsideClaimsNamesAreFair(t *testing.T) {
	t.Parallel()
	o := NewOutsideClaims([]string{removalPool})
	for i := range 1000 {
		o.AddClaims([]resourcev1.ResourceClaim{removalClaim("", both(inNamespace("aaa"), named(fmt.Sprintf("%0253d", i))), exactly(removalPool))})
	}
	o.AddClaims([]resourcev1.ResourceClaim{
		removalClaim("", both(inNamespace("team-b"), named("two")), exactly(removalPool)),
		removalClaim("", both(inNamespace("team-b"), named("one")), exactly(removalPool)),
		removalClaim("", both(inNamespace("team-c"), named("one")), exactly(removalPool)),
	})
	names := o.Names(true)
	if len(names) != 1003 {
		t.Fatalf("%d names, want 1003", len(names))
	}
	if got := names[1:3]; !slices.Equal(got, []string{"team-b/one", "team-c/one"}) || !strings.HasPrefix(names[0], "aaa/") || names[4] != "team-b/two" {
		t.Errorf("the order begins with %.700q", names[:5])
	}
	if text := NameList(names); !strings.Contains(text, "team-c/one") || !strings.HasSuffix(text, " more") {
		t.Errorf("the text hides another team: %.300s", text)
	}
}

// TestOutsideClaimsUnsure: while a reservation may not have been read, a claim
// that can be that of one is not named. By its name, "second" is of none.
func TestOutsideClaimsUnsure(t *testing.T) {
	t.Parallel()
	o := NewOutsideClaims([]string{removalPool})
	o.AddClaims([]resourcev1.ResourceClaim{
		removalClaim("r1", ownedBy("r1"), exactly(removalPool)),
		removalClaim("r1", both(ownedBy("r1"), named("second")), exactly(removalPool)),
		removalClaim("r2", nil, exactly(removalPool)),
	})
	if got := o.Names(false); !slices.Equal(got, []string{"ns-a/gpur-r2", "ns-a/second"}) {
		t.Errorf("named %q", got)
	}
}

// TestOutsideClaimsKeepNoLongOwner: the API server puts no limit on the texts of
// an owner, so none of them may stay in the memory of the operator.
func TestOutsideClaimsKeepNoLongOwner(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 1<<20)
	for name, change := range map[string]func(*resourcev1.ResourceClaim){
		"name":                 func(c *resourcev1.ResourceClaim) { c.OwnerReferences[0].Name = long },
		"UID":                  func(c *resourcev1.ResourceClaim) { c.OwnerReferences[0].UID = types.UID(long) },
		"kind":                 func(c *resourcev1.ResourceClaim) { c.OwnerReferences[0].Kind = long },
		"name of another kind": func(c *resourcev1.ResourceClaim) { c.OwnerReferences[0].Kind, c.OwnerReferences[0].Name = "Pod", long },
		// A user can work out the claim name for an owner name of any length.
		"name that fits the claim": func(c *resourcev1.ResourceClaim) {
			c.OwnerReferences[0].Name, c.Name = long, reservation.ClaimName(long)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := NewOutsideClaims([]string{removalPool})
			claim := removalClaim("r1", both(ownedBy("r1"), change), exactly(removalPool))
			o.AddClaims([]resourcev1.ResourceClaim{claim})
			if len(o.found) != 1 || len(o.found[0].claim.OwnerReferences) != 0 {
				t.Errorf("the owner is kept, or the claim is not (%d claims)", len(o.found))
			}
			if got := o.Names(false); !slices.Equal(got, []string{"ns-a/" + claim.Name}) {
				t.Errorf("named %q", got)
			}
		})
	}
	// Of an owner that can be the reservation, the version is not needed.
	o := NewOutsideClaims([]string{removalPool})
	o.AddClaims([]resourcev1.ResourceClaim{removalClaim("r1", func(c *resourcev1.ResourceClaim) {
		ownedBy("r1")(c)
		c.OwnerReferences[0].APIVersion = long
	}, exactly(removalPool))})
	if len(o.found) != 1 || len(o.found[0].claim.OwnerReferences) != 1 || o.found[0].claim.OwnerReferences[0].APIVersion != "" {
		t.Error("the version of the owner is kept, or the owner is not")
	}
}
