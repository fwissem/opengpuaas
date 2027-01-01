package operator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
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
	// policies are those that refuse the claims of others, as applied, and
	// unchecked is the status of one in place of a finished type check.
	policies  Rendered
	unchecked map[string]map[string]any
}

func (k *pagesKube) Get(_ context.Context, key client.ObjectKey, obj client.Object) error {
	live := k.policies.Find(kindOf(obj), key.Name)
	u, ok := obj.(*unstructured.Unstructured)
	if live == nil || !ok {
		return apierrors.NewNotFound(schema.GroupResource{Resource: kindOf(obj)}, key.Name)
	}
	live.DeepCopyInto(u)
	u.SetUID(types.UID("uid-" + key.Name))
	u.SetGeneration(1)
	u.Object["status"] = map[string]any{"observedGeneration": int64(1), "typeChecking": map[string]any{}}
	if status, ok := k.unchecked[key.Name]; ok && kindOf(obj) == vap {
		u.Object["status"] = status
	}
	return nil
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
	ga := v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: name, UID: types.UID("uid-" + name), Finalizers: []string{reservation.Finalizer}}}
	ga.Spec.Pool, ga.Status.ClaimName = "mine", "gpur-"+name
	claim := poolClaim("team-a", "gpur-"+name, "mine")
	claim.Labels = map[string]string{reservation.LabelPartOf: reservation.PartOfValue}
	claim.OwnerReferences = []metav1.OwnerReference{{Kind: "GPUReservation", Name: name, UID: ga.UID, Controller: new(true)}}
	return ga, claim
}

// newClaimsRig is an operator that has long seen these pools protected.
func newClaimsRig(t *testing.T, k *pagesKube, pools ...string) (*Reconciler, *v1alpha1.OpenGPUaaS) {
	t.Helper()
	spec := customSpec()
	spec.Pools = pools
	settings := FromSpec(spec, Images{}).PolicySettings()
	cr := &v1alpha1.OpenGPUaaS{}
	cr.Status.AppliedSpec, cr.Status.PolicySettings = &spec, &settings
	r := &Reconciler{Kube: k}
	if len(pools) == 0 {
		return r, cr
	}
	var err error
	if k.policies, err = r.appliedLast(cr); err != nil {
		t.Fatal(err)
	}
	if inForce, err := r.seeClaimGuards(t.Context(), cr, pools); err != nil || !inForce {
		t.Fatalf("the policies are in force: %v, %v", inForce, err)
	}
	r.claimGuards.since = time.Time{}
	return r, cr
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
		r, cr := newClaimsRig(t, k, "mine")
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
	t.Run("none found", func(t *testing.T) {
		k := manyClaims()
		k.claims = k.claims[:len(k.claims)-1]
		r, cr := newClaimsRig(t, k, "mine")
		if c := poolClaims(t, r, cr); c.Status != metav1.ConditionTrue || c.Reason != ReasonNoOutsideClaimFound || len(k.reads) != 4 {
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
		r, cr := newClaimsRig(t, k, "mine")
		if c := poolClaims(t, r, cr); c.Status != metav1.ConditionTrue {
			t.Errorf("%+v", c)
		}
	})
	t.Run("no pool made by hand", func(t *testing.T) {
		k := manyClaims()
		r, cr := newClaimsRig(t, k)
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
		r, cr := newClaimsRig(t, k, "mine")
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
			r, cr := newClaimsRig(t, k, "mine")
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
// written, nothing says that none was found, and nothing is kept of it.
func TestReportOutsideClaimsPoolsUnknown(t *testing.T) {
	t.Parallel()
	k := &pagesKube{}
	r, cr := newClaimsRig(t, k)
	cr.Status.PolicySettings = nil
	if c := poolClaims(t, r, cr); c.Reason != "PoolsUnknown" {
		t.Errorf("no pool in the spec: %+v", c)
	}
	k.reads = nil
	r, cr = newClaimsRig(t, k, "mine")
	settings := cr.Status.PolicySettings
	cr.Status.PolicySettings = nil
	if c := poolClaims(t, r, cr); c.Status != metav1.ConditionFalse || c.Reason != "PoolsUnknown" || !strings.HasPrefix(c.Message, "cannot tell ") {
		t.Errorf("%+v", c)
	}
	cr.Status.PolicySettings = settings
	if c := poolClaims(t, r, cr); c.Reason != ReasonNoOutsideClaimFound || len(k.reads) == 0 {
		t.Errorf("once they are known: %+v after %v", c, k.reads)
	}
	// A claim is named also while they are not known.
	k.claims = []resourcev1.ResourceClaim{poolClaim("team-b", "early", "mine")}
	r, cr = newClaimsRig(t, k, "mine")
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
			r, cr := newClaimsRig(t, tc.kube, "mine")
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
		r, cr := newClaimsRig(t, k, "mine")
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
			r, cr := newClaimsRig(t, k, "mine")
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
	r, cr := newClaimsRig(t, k, "mine")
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
	r, _ = newClaimsRig(t, k, "mine", "new")
	r.Now = func() time.Time { return now }
	look("the operator started again", true)
}

// TestReportOutsideClaimsLostWrite: the write of the status can meet a conflict.
// The next pass, which starts from the old status, says the result all the same.
func TestReportOutsideClaimsLostWrite(t *testing.T) {
	t.Parallel()
	k := &pagesKube{}
	r, cr := newClaimsRig(t, k, "mine")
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
	r, cr := newClaimsRig(t, k, "mine")
	if c := poolClaims(t, r, cr); c.Reason != ReasonNoOutsideClaimFound {
		t.Fatalf("%+v", c)
	}
	// The finalizer is gone, so this pass ends at once.
	if _, err := r.uninstall(t.Context(), cr); !errors.Is(err, errFinalizerRemoved) {
		t.Fatal(err)
	}
	k.claims = []resourcev1.ResourceClaim{poolClaim("team-b", "early", "mine")}
	_, next := newClaimsRig(t, k, "mine")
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
	want("the policies were written just now", ReasonNotProtectedYet, "cannot tell yet")
	g.later(classProtected)
	reconcile()
	want("before the pool", ReasonNoOutsideClaimFound, "no claim without a reservation was found")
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
	want("untrusted", ReasonNoOutsideClaimFound, "no claim without a reservation was found")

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
	pass("changed just now", ReasonNotProtectedYet, "cannot tell yet")
	g.later(classProtected)
	pass("changed", ReasonNoOutsideClaimFound, "no claim without a reservation was found")
	if st := g.cr().Status; slices.Contains(st.PolicySettings.Pools, "old") || slices.Contains(st.ObservedPools, "old") {
		t.Errorf("the change is not made: %v, %v", st.PolicySettings.Pools, st.ObservedPools)
	}
}

// claimsPassRig is a pass rig in which the spec is trusted and the pool mine is
// served.
type claimsPassRig struct{ *passRig }

func newClaimsPassRig(t *testing.T) claimsPassRig {
	t.Helper()
	g := claimsPassRig{newPassRig(t)}
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Finalizers = []string{Finalizer} })
	if _, err := g.r.Protect(g.ctx); err != nil {
		t.Fatal(err)
	}
	g.objs[vap+"/"+WriteProtectionPolicy].SetAnnotations(nil) // nothing is untrusted
	return g
}

// pass is one pass, when the operator would make the next one, and what the
// condition says after it. Its error is no matter here: the condition is.
func (g claimsPassRig) pass() (time.Duration, metav1.Condition) {
	g.t.Helper()
	res, _ := g.r.Reconcile(g.ctx, installRequest(g.ctx, nil)[0])
	c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionPoolClaimsReserved)
	if c == nil {
		g.t.Fatal("no condition")
	}
	return res.RequeueAfter, *c
}

// names checks that the condition names the claim team-b/early.
func (g claimsPassRig) names(when string, c metav1.Condition) {
	g.t.Helper()
	if c.Reason != ReasonNoConfirmedReservation || !strings.Contains(c.Message, "team-b/early") {
		g.t.Errorf("%s: %+v", when, c)
	}
}

// TestPassNamesOutsideClaimsWhenTheHoldEnds: a pool is in the spec while the
// change is held, so no policy refuses a claim for it. One made after the last
// look is named by the very pass that ends the hold, however young that look is.
func TestPassNamesOutsideClaimsWhenTheHoldEnds(t *testing.T) {
	t.Parallel()
	g := newClaimsPassRig(t)
	g.pass()
	// So that no wait for the policies hides what the held pass says.
	g.later(classProtected)
	if _, c := g.pass(); c.Reason != ReasonNoOutsideClaimFound {
		t.Fatalf("before the change: %+v", c)
	}
	g.put(labelledClass("other", `device.driver == "gpu.example.com"`, nil))
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.Pools = append(cr.Spec.Pools, "new") })
	_, c := g.pass()
	if st := g.cr().Status; !slices.Contains(st.AppliedSpec.Pools, "new") || slices.Contains(st.PolicySettings.Pools, "new") {
		t.Fatalf("the change is not held: %v, %v", st.AppliedSpec.Pools, st.PolicySettings.Pools)
	}
	if c.Reason != ReasonNotProtectedYet {
		t.Errorf("held, so a claim for new can come at any time: %+v", c)
	}
	early := poolClaim("team-b", "early", "new")
	g.put(&early)
	delete(g.objs, "DeviceClass/other")
	g.put(labelledClass("new", `device.driver == "gpu.example.com"`, nil))
	g.later(claimsEvery / 5)
	_, c = g.pass()
	if st := g.cr().Status; !slices.Contains(st.PolicySettings.Pools, "new") {
		t.Fatalf("still held: %v", st.PolicySettings.Pools)
	}
	g.names("the hold ended", c)
}

// TestPassLooksAgainOnceProtected: an API server follows a policy a moment
// after it was written. So the pass that wrote it does not say that all is
// reserved, and the operator comes back by itself, once, and names a claim that
// slipped in, though it is Ready and the next pass would be 10 minutes away.
func TestPassLooksAgainOnceProtected(t *testing.T) {
	t.Parallel()
	settle := func(when string, g claimsPassRig, after func()) metav1.Condition {
		t.Helper()
		began, looks := g.now, 0
		again, c := g.pass()
		after()
		for ; again < resyncPeriod; looks++ {
			if c.Status == metav1.ConditionTrue {
				t.Fatalf("%s: %s after the policies were seen: %+v", when, g.now.Sub(began), c)
			}
			if g.now.Sub(began) > 2*classProtected {
				t.Fatalf("%s: no end: %+v", when, c)
			}
			g.later(again)
			again, c = g.pass()
		}
		if looks != 1 || g.now.Sub(began) < classProtected {
			t.Errorf("%s: %d more passes in %s", when, looks, g.now.Sub(began))
		}
		if ready := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionReady); ready == nil || ready.Status != metav1.ConditionTrue {
			t.Errorf("%s: Ready %+v", when, ready)
		}
		return c
	}
	nothing := func() {}
	g := newClaimsPassRig(t)
	if c := settle("the install", g, nothing); c.Reason != ReasonNoOutsideClaimFound || !strings.Contains(c.Message, "at the last look") {
		t.Errorf("the install: %+v", c)
	}
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.Pools = append(cr.Spec.Pools, "new") })
	g.put(labelledClass("new", `device.driver == "gpu.example.com"`, nil))
	early := poolClaim("team-b", "early", "new")
	g.names("it slipped in", settle("a new pool", g, func() { g.put(&early) }))

	// A new process does not know whether the old one wrote a policy just now.
	delete(g.objs, "ResourceClaim/early")
	g.restart()
	g.names("after a restart", settle("a restart", g, func() { g.put(&early) }))
}

// TestPassLooksAgainAfterAGap: the pools are the same and the last look is
// young, but a policy did not refuse claims for a while. The first pass after it
// names the one that came, and while a policy cannot be written back nothing
// says that none was found.
func TestPassLooksAgainAfterAGap(t *testing.T) {
	t.Parallel()
	early := poolClaim("team-b", "early", "mine")
	for name, gap := range map[string]func(claimsPassRig){
		"the binding is gone": func(g claimsPassRig) { delete(g.objs, vapBinding+"/"+userPolicy) },
		"the policy is gone":  func(g claimsPassRig) { delete(g.objs, vap+"/"+userPolicy) },
		"the binding only warns, and is put right by hand": func(g claimsPassRig) {
			key := vapBinding + "/" + userPolicy
			right := g.objs[key].DeepCopy()
			g.changeSpec(key, warnOnly)
			g.store(key, right)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newClaimsPassRig(t)
			g.pass()
			g.later(classProtected)
			if _, c := g.pass(); c.Reason != ReasonNoOutsideClaimFound {
				t.Fatalf("%+v", c)
			}
			g.later(time.Second)
			gap(g)
			g.put(&early)
			_, c := g.pass()
			g.names("at once", c)
		})
	}
	t.Run("a policy cannot be written", func(t *testing.T) {
		t.Parallel()
		g := newClaimsPassRig(t)
		g.pass()
		g.later(classProtected)
		g.pass()
		delete(g.objs, vap+"/"+userPolicy)
		g.failOn("create " + vap + "/" + userPolicy) // as a policy that is not there is written
		for range 3 {
			g.later(claimsEvery)
			if _, c := g.pass(); c.Reason != ReasonNotProtectedYet {
				t.Errorf("not protected: %+v", c)
			}
		}
		g.failOn()
		if again, c := g.pass(); c.Reason != ReasonNotProtectedYet || again > classProtected+time.Second {
			t.Errorf("written just now, the next pass in %s: %+v", again, c)
		}
	})
	t.Run("a policy cannot be read for a moment", func(t *testing.T) {
		t.Parallel()
		g := newClaimsPassRig(t)
		g.pass()
		g.later(time.Minute)
		g.failOn("get " + vapBinding + "/" + userPolicy)
		if again, c := g.pass(); c.Reason != ReasonNotProtectedYet || again > waitAssignment {
			t.Errorf("not read in the first minutes, the next pass in %s: %+v", again, c)
		}
		g.failOn()
		for range 2 { // the second one says the same again, and still asks for the look
			if again, c := g.pass(); c.Reason != ReasonNotProtectedYet || again != classProtected-time.Minute {
				t.Errorf("read again, the next pass in %s: %+v", again, c)
			}
		}
		g.later(classProtected)
		g.pass()
		g.failOn("get " + vapBinding + "/" + userPolicy)
		if _, c := g.pass(); c.Reason != ReasonNotProtectedYet || !strings.Contains(c.Message, "see the log of the operator") {
			t.Errorf("not read: %+v", c)
		}
		g.failOn()
		if _, c := g.pass(); c.Reason != ReasonNoOutsideClaimFound {
			t.Errorf("read again, and nothing was changed: %+v", c)
		}
	})
	t.Run("a pool leaves and comes back", func(t *testing.T) {
		t.Parallel()
		g := newClaimsPassRig(t)
		both := func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.Pools = []string{"mine", "new"} }
		class := labelledClass("new", `device.driver == "gpu.example.com"`, nil)
		g.changeCR(both)
		g.put(class)
		g.pass()
		g.later(classProtected)
		if _, c := g.pass(); c.Reason != ReasonNoOutsideClaimFound {
			t.Fatalf("%+v", c)
		}
		g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.Pools = []string{"mine"} })
		delete(g.objs, "DeviceClass/new")
		g.pass()
		if st := g.cr().Status; slices.Contains(st.PolicySettings.Pools, "new") {
			t.Fatalf("it did not leave: %v", st.PolicySettings.Pools)
		}
		back := poolClaim("team-b", "early", "new")
		g.put(&back)
		g.changeCR(both)
		g.put(class)
		_, c := g.pass()
		g.names("it is back", c)
	})
}

// TestPassNamesTheClaimOfAnIdleReservation: in a gap a user makes the claim of
// his own reservation, which gets none from the controller: it was refused with
// the claim name noted, or waits. The controller's copy holds no claim without its
// label, so it may never judge this one. The text says it can still be one in use.
func TestPassNamesTheClaimOfAnIdleReservation(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		phase  v1alpha1.GPUReservationPhase
		reason string
	}{
		"over quota":   {v1alpha1.PhaseFailed, v1alpha1.ReasonOverQuota},
		"unknown size": {v1alpha1.PhaseFailed, v1alpha1.ReasonUnknownSize},
		"waiting":      {v1alpha1.PhasePending, v1alpha1.ReasonNoCapacity},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newClaimsPassRig(t)
			ga, claim := reserved(1)
			ga.Status.Phase = tc.phase
			ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: tc.reason}}
			claim.Labels = nil
			g.put(&ga)
			g.pass()
			g.later(classProtected)
			if _, c := g.pass(); c.Reason != ReasonNoOutsideClaimFound {
				t.Fatalf("before the gap: %+v", c)
			}
			delete(g.objs, vapBinding+"/"+userPolicy)
			g.put(&claim)
			for range 3 {
				if _, c := g.pass(); c.Reason != ReasonNoConfirmedReservation || !strings.Contains(c.Message, "team-a/gpur-r1") || !strings.Contains(c.Message, "also without the label "+reservation.LabelPartOf+"="+reservation.PartOfValue) {
					t.Errorf("%+v", c)
				}
				g.later(claimsEvery)
			}
		})
	}
}

// TestPassNeedsEveryClaimPolicy: while the spec is untrusted nothing is put
// back, so a policy or binding that no longer refuses stays as it is. Then
// nothing says that none was found, whichever of them it is.
func TestPassNeedsEveryClaimPolicy(t *testing.T) {
	t.Parallel()
	ignoreFailures := func(spec map[string]any) { spec["failurePolicy"] = "Ignore" }
	for policy, list := range namePolicies {
		if list != managedNamesList {
			continue
		}
		for key, change := range map[string]func(map[string]any){vap + "/" + policy: ignoreFailures, vapBinding + "/" + policy: warnOnly} {
			t.Run(key, func(t *testing.T) {
				t.Parallel()
				g := newClaimsPassRig(t)
				g.pass()
				g.later(classProtected)
				if _, c := g.pass(); c.Reason != ReasonNoOutsideClaimFound {
					t.Fatalf("%+v", c)
				}
				g.changeSpec(key, change)
				delete(g.objs, vap+"/"+WriteProtectionPolicy) // so the spec is untrusted
				for range 3 {
					g.later(claimsEvery)
					if _, c := g.pass(); c.Reason != ReasonNotProtectedYet {
						t.Errorf("%+v", c)
					}
				}
			})
		}
	}
}

// TestReportOutsideClaimsTypeCheck: a policy that the API server has not checked,
// or warns about, is not known to refuse anything.
func TestReportOutsideClaimsTypeCheck(t *testing.T) {
	t.Parallel()
	for name, status := range map[string]map[string]any{
		"not checked": {},
		"a warning": {"observedGeneration": int64(1), "typeChecking": map[string]any{
			"expressionWarnings": []any{map[string]any{"fieldRef": "spec.validations[0].expression", "warning": "undeclared reference"}}}},
	} {
		k := &pagesKube{}
		r, cr := newClaimsRig(t, k, "mine")
		if c := poolClaims(t, r, cr); c.Reason != ReasonNoOutsideClaimFound {
			t.Fatalf("%s: before: %+v", name, c)
		}
		k.unchecked = map[string]map[string]any{userPolicy: status}
		if c := poolClaims(t, r, cr); c.Reason != ReasonNotProtectedYet {
			t.Errorf("%s: %+v", name, c)
		}
	}
}

// TestPassNamesADeletedClaimThatAPodKeeps: in a gap a user makes the claim of his
// own waiting reservation, all labels right, and deletes it while his pod runs.
// The controller judges no claim that is being deleted, so only this names it.
func TestPassNamesADeletedClaimThatAPodKeeps(t *testing.T) {
	t.Parallel()
	g := newClaimsPassRig(t)
	ga, claim := reserved(1)
	ga.Status.Phase = v1alpha1.PhasePending
	claim.DeletionTimestamp, claim.Finalizers = &metav1.Time{Time: g.now}, []string{resourcev1.Finalizer}
	claim.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{{Resource: "pods", Name: "user", UID: "u"}}
	g.put(&ga)
	g.pass()
	g.later(classProtected)
	g.pass()
	delete(g.objs, vapBinding+"/"+userPolicy)
	g.put(&claim)
	for range 3 {
		if _, c := g.pass(); c.Reason != ReasonNoConfirmedReservation || !strings.Contains(c.Message, "team-a/gpur-r1") {
			t.Errorf("%+v", c)
		}
		g.later(claimsEvery)
	}
}

// TestGoodAnswerPromisesOneLook: the condition is True for what one look found.
// It must not read as a proof, and the part of the guide that it names is there.
func TestGoodAnswerPromisesOneLook(t *testing.T) {
	t.Parallel()
	ga, claim := reserved(1)
	r, cr := newClaimsRig(t, &pagesKube{claims: []resourcev1.ResourceClaim{claim}, reservations: []v1alpha1.GPUReservation{ga}}, "mine")
	c := poolClaims(t, r, cr)
	if c.Status != metav1.ConditionTrue || c.Reason != "NoOutsideClaimFound" {
		t.Errorf("%+v", c)
	}
	const part = "After a time without protection"
	for _, says := range []string{"no claim without a reservation was found", "at the last look", "label, owner, name and pool", "false marks", "is not found by this look", part} {
		if !strings.Contains(c.Message, says) {
			t.Errorf("%q is not in: %s", says, c.Message)
		}
	}
	guide, err := os.ReadFile("../../docs/admin/pools-and-sizes.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(guide), "**"+part+".**") {
		t.Errorf("the guide has no part %q", part)
	}
}
