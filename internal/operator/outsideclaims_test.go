package operator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// pagesKube serves claims and reservations as the API server does: no more
// than the limit asked for, then a token for the rest.
type pagesKube struct {
	classKube
	claims       []resourcev1.ResourceClaim
	reservations []v1alpha1.GPUReservation
	// failAt fails this read ("claims 2" is the second page of the claims).
	// It fails with failWith, or with an error of no known reason.
	failAt   string
	failWith error
	// hangAt is the read that gets no answer.
	hangAt string
	after  func(read string)
	reads  []string
}

func (k *pagesKube) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	var o client.ListOptions
	o.ApplyOptions(opts)
	if o.Limit <= 0 || o.Limit > claimPage {
		return fmt.Errorf("a list with the limit %d", o.Limit)
	}
	from := 0
	if o.Continue != "" {
		if _, err := fmt.Sscan(o.Continue, &from); err != nil {
			return err
		}
	}
	kind, all := "claims", len(k.claims)
	if _, ok := list.(*v1alpha1.GPUReservationList); ok {
		kind, all = "reservations", len(k.reservations)
	}
	read := fmt.Sprintf("%s %d", kind, from/int(o.Limit)+1)
	k.reads = append(k.reads, read)
	if read == k.failAt {
		return cmp.Or(k.failWith, errors.New("not now"))
	}
	if read == k.hangAt {
		<-ctx.Done()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if k.after != nil {
		defer k.after(read)
	}
	to := min(all, from+int(o.Limit))
	switch l := list.(type) {
	case *resourcev1.ResourceClaimList:
		l.Items = k.claims[from:to]
	case *v1alpha1.GPUReservationList:
		l.Items = k.reservations[from:to]
	default:
		return fmt.Errorf("list %T", list)
	}
	if to < all {
		list.SetContinue(fmt.Sprint(to))
	}
	return nil
}

func poolClaim(ns, name, class string) resourcev1.ResourceClaim {
	return resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{
			{Name: "gpu", Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: class}}}}},
	}
}

// reserved is a reservation of the pool mine and its claim.
func reserved(i int) (v1alpha1.GPUReservation, resourcev1.ResourceClaim) {
	name := fmt.Sprintf("r%d", i)
	ga := v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: name, UID: types.UID("uid-" + name)}}
	ga.Spec.Pool, ga.Status.ClaimName = "mine", "gpur-"+name
	claim := poolClaim("team-a", "gpur-"+name, "mine")
	claim.OwnerReferences = []metav1.OwnerReference{{Kind: "GPUReservation", Name: name, UID: ga.UID, Controller: new(true)}}
	return ga, claim
}

func newClaimsRig(k *pagesKube, pools ...string) (*Reconciler, *v1alpha1.OpenGPUaaS) {
	cr := &v1alpha1.OpenGPUaaS{}
	cr.Status.AppliedSpec = &v1alpha1.OpenGPUaaSSpec{Pools: pools}
	cr.Status.PolicySettings = &v1alpha1.OpenGPUaaSSettings{Pools: pools}
	return &Reconciler{Kube: k}, cr
}

func poolClaims(t *testing.T, r *Reconciler, cr *v1alpha1.OpenGPUaaS) metav1.Condition {
	t.Helper()
	r.reportOutsideClaims(t.Context(), cr)
	c := meta.FindStatusCondition(cr.Status.Conditions, ConditionPoolClaimsReserved)
	if c == nil || len(cr.Status.Conditions) != 1 {
		t.Fatalf("conditions %+v", cr.Status.Conditions)
	}
	return *c
}

// manyClaims are two pages of reservations, their claims, one of no pool and
// one, on the third page of the claims, that nobody reserved.
func manyClaims() *pagesKube {
	k := &pagesKube{}
	for i := range 2*claimPage - 1 {
		ga, claim := reserved(i)
		k.reservations, k.claims = append(k.reservations, ga), append(k.claims, claim)
	}
	k.claims = append(k.claims, poolClaim("team-c", "nic", "nic.example.com"), poolClaim("team-b", "early", "mine"))
	return k
}

func TestReportOutsideClaims(t *testing.T) {
	t.Parallel()
	t.Run("named from the last page", func(t *testing.T) {
		k := manyClaims()
		r, cr := newClaimsRig(k, "mine")
		c := poolClaims(t, r, cr)
		if c.Status != metav1.ConditionFalse || c.Reason != ReasonNoConfirmedReservation || !strings.HasPrefix(c.Message, "1 ResourceClaim ") ||
			!strings.Contains(c.Message, "team-b/early") || strings.Contains(c.Message, "gpur-r") || strings.Contains(c.Message, "nic") || strings.Contains(c.Message, "oc delete") {
			t.Errorf("%+v", c)
		}
		// Before and after the claims: a reservation may end or begin meanwhile.
		if want := []string{"reservations 1", "reservations 2", "claims 1", "claims 2", "claims 3", "reservations 1", "reservations 2"}; !slices.Equal(k.reads, want) {
			t.Errorf("read %v, want %v", k.reads, want)
		}
	})
	t.Run("all reserved", func(t *testing.T) {
		k := manyClaims()
		k.claims = k.claims[:len(k.claims)-1]
		r, cr := newClaimsRig(k, "mine")
		if c := poolClaims(t, r, cr); c.Status != metav1.ConditionTrue || c.Reason != "Reserved" || len(k.reads) != 4 {
			t.Errorf("%+v after %v", c, k.reads)
		}
	})
	t.Run("a reservation that ends or begins meanwhile", func(t *testing.T) {
		old, oldClaim := reserved(1)
		young, youngClaim := reserved(2)
		k := &pagesKube{claims: []resourcev1.ResourceClaim{oldClaim, youngClaim}, reservations: []v1alpha1.GPUReservation{old}}
		k.after = func(read string) {
			if read == "claims 1" {
				k.reservations = []v1alpha1.GPUReservation{young}
			}
		}
		r, cr := newClaimsRig(k, "mine")
		if c := poolClaims(t, r, cr); c.Status != metav1.ConditionTrue {
			t.Errorf("%+v", c)
		}
	})
	t.Run("no pool made by hand", func(t *testing.T) {
		k := manyClaims()
		r, cr := newClaimsRig(k)
		if c := poolClaims(t, r, cr); c.Status != metav1.ConditionTrue || c.Reason != "NoPools" || len(k.reads) != 0 {
			t.Errorf("%+v after %v", c, k.reads)
		}
	})
	t.Run("nothing applied yet", func(t *testing.T) {
		cr := &v1alpha1.OpenGPUaaS{}
		(&Reconciler{Kube: manyClaims()}).reportOutsideClaims(t.Context(), cr)
		if len(cr.Status.Conditions) != 0 {
			t.Errorf("%+v", cr.Status.Conditions)
		}
	})
	t.Run("bounded", func(t *testing.T) {
		k := &pagesKube{}
		for i := range 5000 {
			k.claims = append(k.claims, poolClaim(fmt.Sprintf("%063d", i), strings.Repeat("x", 253), "mine"))
		}
		r, cr := newClaimsRig(k, "mine")
		if c := poolClaims(t, r, cr); len(c.Message) > maxConditionMessage || !strings.HasPrefix(c.Message, "5000 ResourceClaims ") || !strings.Contains(c.Message, " more") || !strings.Contains(c.Message, "Check 20") || !strings.Contains(c.Message, "Only when it is nobody's, stop its pods, then delete it.") || len(c.Message) > 4000 {
			t.Errorf("%d characters: %.400s", len(c.Message), c.Message)
		}
	})
}

// TestReportOutsideClaimsAfterAConflict: a reservation is Failed with no claim
// noted when its claim is not right, and also when another pod has the name of
// its allocation pod. Then the claim is its own, so the text must not call it
// anybody's. Both are named, and so is a claim that nobody reserved.
func TestReportOutsideClaimsAfterAConflict(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ why, named string }{
		"the allocation pod": {why: "pod gpur-r1-alloc exists and is not controlled by this reservation", named: "team-a/gpur-r1"},
		"the claim":          {why: "claim gpur-r1 does not match the reservation: it has another request", named: "team-a/gpur-r1"},
		"no reservation":     {named: "team-b/early"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k := &pagesKube{claims: []resourcev1.ResourceClaim{poolClaim("team-b", "early", "mine")}}
			if tc.why != "" {
				ga, claim := reserved(1)
				ga.Status.Phase, ga.Status.ClaimName = v1alpha1.PhaseFailed, ""
				ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonNameConflict, Message: tc.why}}
				k.reservations, k.claims = []v1alpha1.GPUReservation{ga}, []resourcev1.ResourceClaim{claim}
			}
			r, cr := newClaimsRig(k, "mine")
			c := poolClaims(t, r, cr)
			if c.Status != metav1.ConditionFalse || c.Reason != ReasonNoConfirmedReservation || !strings.Contains(c.Message, tc.named) {
				t.Errorf("%+v", c)
			}
			if !strings.Contains(c.Message, "no confirmed reservation") || strings.Contains(c.Message, "to no reservation") ||
				!strings.Contains(c.Message, "can still be a reservation's own") || !strings.Contains(c.Message, "look at the reservation first") {
				t.Errorf("the text is too sure: %s", c.Message)
			}
		})
	}
}

// TestPoolsByHand: a pool made by hand counts as long as anything of the
// application still has it; a managed pool or a class only protected does not.
func TestPoolsByHand(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status v1alpha1.OpenGPUaaSStatus
		want   []string
		known  bool
	}{
		"settled": {v1alpha1.OpenGPUaaSStatus{
			PolicySettings: &v1alpha1.OpenGPUaaSSettings{Pools: []string{"new"}}, ObservedPools: []string{"new"}}, []string{"new"}, true},
		"held, the policies keep the old one": {v1alpha1.OpenGPUaaSStatus{
			PolicySettings: &v1alpha1.OpenGPUaaSSettings{Pools: []string{"old"}}, ObservedPools: []string{"old"}}, []string{"new", "old"}, true},
		"only the Deployments have the old one": {v1alpha1.OpenGPUaaSStatus{
			PolicySettings: &v1alpha1.OpenGPUaaSSettings{Pools: []string{"new"}}, ObservedPools: []string{"old"}}, []string{"new", "old"}, true},
		"only the policies have the old one": {v1alpha1.OpenGPUaaSStatus{
			PolicySettings: &v1alpha1.OpenGPUaaSSettings{Pools: []string{"new", "old"}}, ObservedPools: []string{"new"}}, []string{"new", "old"}, true},
		"managed and protected": {v1alpha1.OpenGPUaaSStatus{
			PolicySettings: &v1alpha1.OpenGPUaaSSettings{Pools: []string{"new", "managed"}, ManagedPools: []string{"managed"}, ProtectedDeviceClasses: []string{"guarded"}},
			ObservedPools:  []string{"managed", "new"}}, []string{"new"}, true},
		"no settings written": {v1alpha1.OpenGPUaaSStatus{}, []string{"new"}, false},
	} {
		tc.status.AppliedSpec = &v1alpha1.OpenGPUaaSSpec{Pools: []string{"new"}}
		if got, known := poolsByHand(&tc.status); !slices.Equal(got, tc.want) || known != tc.known {
			t.Errorf("%s: %v, %v, want %v, %v", name, got, known, tc.want, tc.known)
		}
	}
}

// TestReportOutsideClaimsPoolsUnknown: before the settings in force are
// written, nothing says that all is reserved, and nothing is kept of it.
func TestReportOutsideClaimsPoolsUnknown(t *testing.T) {
	t.Parallel()
	k := &pagesKube{}
	r, cr := newClaimsRig(k)
	cr.Status.PolicySettings = nil
	if c := poolClaims(t, r, cr); c.Reason != "PoolsUnknown" {
		t.Errorf("no pool in the spec: %+v", c)
	}
	k.reads = nil
	r, cr = newClaimsRig(k, "mine")
	settings := cr.Status.PolicySettings
	cr.Status.PolicySettings = nil
	if c := poolClaims(t, r, cr); c.Status != metav1.ConditionFalse || c.Reason != "PoolsUnknown" || !strings.HasPrefix(c.Message, "cannot tell ") {
		t.Errorf("%+v", c)
	}
	cr.Status.PolicySettings = settings
	if c := poolClaims(t, r, cr); c.Reason != "Reserved" || len(k.reads) == 0 {
		t.Errorf("once they are known: %+v after %v", c, k.reads)
	}
	// A claim is named also while they are not known.
	k.claims = []resourcev1.ResourceClaim{poolClaim("team-b", "early", "mine")}
	r, cr = newClaimsRig(k, "mine")
	cr.Status.PolicySettings = nil
	if c := poolClaims(t, r, cr); c.Reason != ReasonNoConfirmedReservation || !strings.HasPrefix(c.Message, "at least 1 ") || !strings.Contains(c.Message, "team-b/early") {
		t.Errorf("%+v", c)
	}
}

// TestReportOutsideClaimsCut: what was proven before a read failed is said, as
// the least there is; without any it is said that nothing is known.
func TestReportOutsideClaimsCut(t *testing.T) {
	t.Parallel()
	early := func(first bool) *pagesKube {
		k := manyClaims()
		if first {
			k.claims = slices.Insert(k.claims[:len(k.claims)-1], 0, k.claims[len(k.claims)-1])
		}
		return k
	}
	for name, tc := range map[string]struct {
		kube   *pagesKube
		failAt string
		named  bool
	}{
		"the first page":                           {early(true), "claims 1", false},
		"after the claim":                          {early(true), "claims 3", true},
		"before the claim":                         {early(false), "claims 3", false},
		"the reservations, the claim has no owner": {early(false), "reservations 2", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tc.kube.failAt = tc.failAt
			r, cr := newClaimsRig(tc.kube, "mine")
			c := poolClaims(t, r, cr)
			if c.Status != metav1.ConditionFalse || strings.Contains(c.Message, "gpur-r") {
				t.Errorf("%+v", c)
			}
			if tc.named && (c.Reason != ReasonNoConfirmedReservation || !strings.HasPrefix(c.Message, "at least 1 ResourceClaim ") || !strings.Contains(c.Message, "team-b/early") || !strings.Contains(c.Message, "not everything could be read")) {
				t.Errorf("%+v", c)
			}
			if !tc.named && (c.Reason != "Unreadable" || !strings.HasPrefix(c.Message, "cannot tell ")) {
				t.Errorf("%+v", c)
			}
		})
	}
	unreadable := func(t *testing.T, k *pagesKube, why string) {
		t.Helper()
		r, cr := newClaimsRig(k, "mine")
		if c := poolClaims(t, r, cr); c.Reason != "Unreadable" || !strings.Contains(c.Message, why) || !strings.Contains(c.Message, "check 20 of scripts/preflight.sh") {
			t.Errorf("%+v, want %q in it", c, why)
		}
	}
	t.Run("the list expired", func(t *testing.T) {
		k := early(false)
		k.failAt, k.failWith = "claims 2", apierrors.NewResourceExpired("too old")
		unreadable(t, k, "Expired")
	})
	t.Run("an API server that never answers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			k := early(true)
			k.hangAt = "claims 1"
			unreadable(t, k, "it took more than 30s")
		})
	})
	t.Run("an API server that does not answer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			k := early(true)
			k.hangAt = "claims 2"
			r, cr := newClaimsRig(k, "mine")
			began := time.Now()
			c := poolClaims(t, r, cr)
			if c.Reason != ReasonNoConfirmedReservation || !strings.HasPrefix(c.Message, "at least 1 ") || time.Since(began) != claimsLimit {
				t.Errorf("after %s: %+v", time.Since(began), c)
			}
		})
	})
}

// TestReportOutsideClaimsIsRare: a roll-out or a hold goes round every few
// seconds, the look does not.
func TestReportOutsideClaimsIsRare(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 31, 5, 0, 0, 0, time.UTC)
	k := &pagesKube{}
	r, cr := newClaimsRig(k, "mine")
	r.Now = func() time.Time { return now }
	look := func(when string, want bool) {
		t.Helper()
		k.reads = nil
		poolClaims(t, r, cr)
		if got := len(k.reads) > 0; got != want {
			t.Errorf("%s: looked %v, want %v", when, got, want)
		}
	}
	look("at the start", true)
	look("at once again", false)
	now = now.Add(claimsEvery - time.Second)
	look("too soon", false)
	now = now.Add(time.Second)
	k.failAt = "claims 1"
	look("in time", true)
	k.failAt = ""
	look("after a failed look", false)
	cr.Status.AppliedSpec.Pools = []string{"mine", "new"}
	look("a new pool", true)
	cr.Status.Conditions = nil
	look("the condition is missing: said again", false)
	r, _ = newClaimsRig(k, "mine", "new")
	r.Now = func() time.Time { return now }
	look("the operator started again", true)
}

// TestReportOutsideClaimsLostWrite: the write of the status can meet a conflict.
// The next pass, which starts from the old status, says the result all the same.
func TestReportOutsideClaimsLostWrite(t *testing.T) {
	t.Parallel()
	k := &pagesKube{}
	r, cr := newClaimsRig(k, "mine")
	poolClaims(t, r, cr)
	k.claims = []resourcev1.ResourceClaim{poolClaim("team-b", "early", "new")}
	cr.Status.AppliedSpec.Pools = []string{"mine", "new"}
	lost := cr.DeepCopy()
	said := poolClaims(t, r, lost)
	k.reads = nil
	cr.Generation = 7
	c := poolClaims(t, r, cr)
	if said.Reason != ReasonNoConfirmedReservation || c.Status != said.Status || c.Reason != said.Reason || c.Message != said.Message || c.ObservedGeneration != 7 {
		t.Errorf("after the lost write %+v, want %+v", c, said)
	}
	if len(k.reads) != 0 {
		t.Errorf("read %v", k.reads)
	}
}

// TestReportOutsideClaimsAfterUninstall: nothing protects the pools between a
// removal and the next install, so the result of the old one does not count.
func TestReportOutsideClaimsAfterUninstall(t *testing.T) {
	t.Parallel()
	k := &pagesKube{}
	r, cr := newClaimsRig(k, "mine")
	if c := poolClaims(t, r, cr); c.Reason != "Reserved" {
		t.Fatalf("%+v", c)
	}
	// The finalizer is gone, so this pass ends at once.
	if _, err := r.uninstall(t.Context(), cr); !errors.Is(err, errFinalizerRemoved) {
		t.Fatal(err)
	}
	k.claims = []resourcev1.ResourceClaim{poolClaim("team-b", "early", "mine")}
	_, next := newClaimsRig(k, "mine")
	if c := poolClaims(t, r, next); c.Reason != ReasonNoConfirmedReservation || !strings.Contains(c.Message, "team-b/early") {
		t.Errorf("the next install says %+v", c)
	}
}

// TestPassNamesOutsideClaims: a claim made before its pool is named by the first
// pass that serves the pool, which goes on to Ready all the same; and an old
// text does not stay on the ways that end before the install.
func TestPassNamesOutsideClaims(t *testing.T) {
	t.Parallel()
	g := newPassRig(t)
	reconcile := func() {
		t.Helper()
		if _, err := g.r.Reconcile(g.ctx, installRequest(g.ctx, nil)[0]); err != nil {
			t.Fatal(err)
		}
	}
	want := func(when, reason, says string) {
		t.Helper()
		c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionPoolClaimsReserved)
		if c == nil || c.Reason != reason || !strings.Contains(c.Message, says) {
			t.Errorf("%s: %+v", when, c)
		}
	}
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Finalizers = []string{Finalizer} })
	early := poolClaim("team-b", "early", "new")
	g.put(&early)
	if _, err := g.r.Protect(g.ctx); err != nil {
		t.Fatal(err)
	}
	g.objs[vap+"/"+WriteProtectionPolicy].SetAnnotations(nil) // nothing is untrusted
	reconcile()
	want("before the pool", "Reserved", "every")
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.Pools = append(cr.Spec.Pools, "new") })
	g.put(labelledClass("new", `device.driver == "gpu.example.com"`, nil))
	reconcile()
	want("the pool is there", ReasonNoConfirmedReservation, "team-b/early")
	for range 3 {
		reconcile()
	}
	if c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready: %+v", c)
	}
	if g.objs["ResourceClaim/early"] == nil {
		t.Error("the claim was deleted")
	}

	delete(g.objs, "ResourceClaim/early")
	g.later(claimsEvery)
	delete(g.objs, vap+"/"+WriteProtectionPolicy) // so the spec is untrusted
	reconcile()
	if c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionSpecUntrusted); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("SpecUntrusted: %+v", c)
	}
	want("untrusted", "Reserved", "every")

	g.put(&early)
	g.later(claimsEvery)
	g.failOn("get " + vap + "/" + WriteProtectionPolicy)
	reconcile()
	want("not protected", ReasonNoConfirmedReservation, "team-b/early")
}

// TestPassNamesOutsideClaimsWhileHeld: a pool is replaced in the spec, but its
// DeviceClass is still there, so the change is held and the old pool is served.
// Its claim stays named until the change is really made.
func TestPassNamesOutsideClaimsWhileHeld(t *testing.T) {
	t.Parallel()
	g := newPassRig(t)
	pass := func(when, reason, says string) {
		t.Helper()
		if _, err := g.r.Reconcile(g.ctx, installRequest(g.ctx, nil)[0]); err != nil {
			t.Fatal(err)
		}
		c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionPoolClaimsReserved)
		if c == nil || c.Reason != reason || !strings.Contains(c.Message, says) {
			t.Errorf("%s: %+v", when, c)
		}
	}
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) {
		cr.Finalizers = []string{Finalizer}
		cr.Spec.Pools = []string{"old"}
	})
	delete(g.objs, "DeviceClass/mine")
	g.put(labelledClass("old", `device.driver == "gpu.example.com"`, nil))
	early := poolClaim("team-b", "early", "old")
	g.put(&early)
	if _, err := g.r.Protect(g.ctx); err != nil {
		t.Fatal(err)
	}
	g.objs[vap+"/"+WriteProtectionPolicy].SetAnnotations(nil) // nothing is untrusted
	pass("the old pool", ReasonNoConfirmedReservation, "team-b/early")
	g.put(labelledClass("new", `device.driver == "gpu.example.com"`, nil))
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.Pools = []string{"new"} })
	for range 3 {
		g.later(claimsEvery) // not behind the last pass: only the pools make the next one look
		pass("held", ReasonNoConfirmedReservation, "team-b/early")
		st := g.cr().Status
		if !slices.Equal(st.AppliedSpec.Pools, []string{"new"}) || !slices.Contains(st.PolicySettings.Pools, "old") || !slices.Contains(st.ObservedPools, "old") {
			t.Fatalf("the change is not held: %v, %v, %v", st.AppliedSpec.Pools, st.PolicySettings.Pools, st.ObservedPools)
		}
	}
	delete(g.objs, "DeviceClass/old")
	pass("changed", "Reserved", "every")
	if st := g.cr().Status; slices.Contains(st.PolicySettings.Pools, "old") || slices.Contains(st.ObservedPools, "old") {
		t.Errorf("the change is not made: %v, %v", st.PolicySettings.Pools, st.ObservedPools)
	}
}
