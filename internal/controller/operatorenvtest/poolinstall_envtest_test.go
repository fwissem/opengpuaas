package operatorenvtest

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/operator"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// installedKube shows the operator an OpenGPUaaS without any pool made by hand
// where there is none: no pool is accepted without one, and a real one would
// put its own pools on the lists that these tests compare.
type installedKube struct {
	operator.Kube
	// cr has the spec and the status of that OpenGPUaaS; nil: an empty spec,
	// applied.
	cr *v1alpha1.OpenGPUaaS
}

func (k installedKube) Get(ctx context.Context, key client.ObjectKey, obj client.Object) error {
	err := k.Kube.Get(ctx, key, obj)
	cr, ok := obj.(*v1alpha1.OpenGPUaaS)
	if !ok || !apierrors.IsNotFound(err) {
		return err
	}
	*cr = v1alpha1.OpenGPUaaS{Status: v1alpha1.OpenGPUaaSStatus{AppliedSpec: &v1alpha1.OpenGPUaaSSpec{}}}
	if k.cr != nil {
		*cr = *k.cr.DeepCopy()
	}
	cr.ObjectMeta = metav1.ObjectMeta{Name: key.Name, UID: "envtest-installed", Generation: 1,
		CreationTimestamp: metav1.NewTime(time.Now().Add(time.Hour))} // made after every repair, so trusted
	return nil
}

// TestPoolWaitsForInstall: without an OpenGPUaaS on the API server, or with one
// whose spec was never applied, no pool is accepted, and its name is not used
// up; after that it is, by itself.
func TestPoolWaitsForInstall(t *testing.T) {
	judgeRig(t)
	installed := rec.Kube
	rec.Kube = installed.(installedKube).Kube
	const name = "waits.example.com"
	createdPoolClass(t, name)
	judge(t)
	wantVerdict(t, "not installed", name, metav1.ConditionFalse, operator.ReasonPoolWaitingForInstall)
	wantUsedNames(t, "not installed")
	rec.Kube = installedKube{Kube: rec.Kube, cr: &v1alpha1.OpenGPUaaS{}}
	judge(t)
	wantVerdict(t, "no spec applied", name, metav1.ConditionFalse, operator.ReasonPoolWaitingForInstall)
	wantUsedNames(t, "no spec applied")
	rec.Kube = installed
	judge(t)
	wantVerdict(t, "installed", name, metav1.ConditionTrue, operator.ReasonPoolAccepted)
	wantUsedNames(t, "installed", name)
}

// testPoolsHoldUninstall: with its own rights the operator removes nothing
// while a managed pool exists: one that is accepted, and a DeviceClass of its
// own whose class is gone. No pool can come meanwhile.
func testPoolsHoldUninstall(t *testing.T) {
	publishCards(t)
	const inUse, late = "holds.example.com", "too-late.example.com"
	settleJudge(t)
	createdPoolClass(t, inUse)
	judge(t)
	wantVerdict(t, "installed", inUse, metav1.ConditionTrue, operator.ReasonPoolAccepted)
	testManagedPoolInLists(t, inUse)
	var ahead time.Duration
	rec.Now = func() time.Time { return time.Now().Add(ahead) }
	t.Cleanup(func() { rec.Now = nil })
	testManagedPoolOpens(t, inUse, &ahead)
	testForeignActionsInALook(t, inUse)

	if err := admin.Delete(ctx, getCR(t)); err != nil {
		t.Fatal(err)
	}
	held := func(when, says string) {
		t.Helper()
		if res := reconcile(t); res.RequeueAfter == 0 {
			t.Errorf("%s: does not look again", when)
		}
		if c := condition(t, operator.ConditionDeleting); c == nil || c.Reason != operator.ReasonPoolsExist || !strings.Contains(c.Message, says) {
			t.Fatalf("%s: Deleting condition %+v, want %q", when, c, says)
		}
		if !exists(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, client.ObjectKey{Name: "gpu-claim-write-protection"}) ||
			!exists(t, &corev1.Namespace{}, client.ObjectKey{Name: appNS}) {
			t.Errorf("%s: something was removed", when)
		}
	}
	held("a pool in use", "1 managed pool still exists")
	// What a removal waits for is put back, as no install pass runs now.
	closing := client.ObjectKey{Name: "gpureservation-static-policy"}
	for _, gone := range []client.Object{&admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, &admissionregistrationv1.ValidatingAdmissionPolicy{}} {
		gone.SetName(closing.Name)
		if err := admin.Delete(ctx, gone); err != nil {
			t.Fatal(err)
		}
	}
	back := func() bool {
		return exists(t, &admissionregistrationv1.ValidatingAdmissionPolicy{}, closing) && exists(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, closing)
	}
	for try := 0; !back(); try++ {
		if try == 10 {
			t.Fatal("the uninstall does not put a policy back while a pool exists")
		}
		held("a policy is gone", "1 managed pool still exists")
	}
	// Of another card model: nothing but the uninstall may be what holds it.
	other := newPoolClass(late)
	other.Spec.Model = "Another card"
	installObjects(t, other)
	judge(t)
	wantVerdict(t, "being uninstalled", late, metav1.ConditionFalse, operator.ReasonPoolWaitingForInstall)
	if err := conditionIs(judged(t, inUse), metav1.ConditionTrue, operator.ReasonPoolAccepted); err != nil {
		t.Errorf("being uninstalled: %v", err)
	}
	if err := admin.Delete(ctx, newPoolClass(inUse)); err != nil {
		t.Fatal(err)
	}
	held("being deleted, held by the operator's finalizer", "1 managed pool is still being removed")
	letGo(t, inUse)
	held("its class is gone, its DeviceClass is not", "1 managed pool is still being removed")
	// It is the last trace of the pool, so it goes at the end of the removal.
	start := ahead
	for exists(t, &resourcev1.DeviceClass{}, client.ObjectKey{Name: inUse}) {
		if ahead-start > 10*time.Minute {
			t.Fatal("the operator does not delete the DeviceClass that is left")
		}
		judge(t)
		ahead += 20 * time.Second
	}
	if ahead-start < 3*time.Minute {
		t.Errorf("deleted after %s", ahead-start)
	}
}

// testManagedPoolOpens: with exactly its own rights, under its own policies,
// the operator makes the DeviceClass when the name was protected long enough,
// notes it and only then accepts the pool; and it makes a changed one again.
func testManagedPoolOpens(t *testing.T, pool string, ahead *time.Duration) {
	t.Helper()
	key := client.ObjectKey{Name: pool}
	want, err := pools.ManagedPool{Name: pool, UID: judged(t, pool).UID, Driver: "cards.example.com", Attribute: attributeOf(getCR(t)), Model: realModel}.DeviceClass()
	if err != nil {
		t.Fatal(err)
	}
	right := func() error {
		var live resourcev1.DeviceClass
		if err := admin.Get(ctx, key, &live); err != nil {
			return err
		}
		if diff := pools.DeviceClassDifference(&live, want); diff != "" {
			return errors.New("another " + diff)
		}
		return nil
	}
	opens := func(when string) (after time.Duration) {
		t.Helper()
		for start := *ahead; ; *ahead += 20 * time.Second {
			judge(t)
			class := judged(t, pool)
			if conditionIs(class, metav1.ConditionTrue, operator.ReasonPoolAccepted) == nil {
				if err := right(); err != nil {
					t.Fatalf("%s: accepted, and its DeviceClass: %v", when, err)
				}
				if p, b := usedNames(t); !strings.Contains(p, `"made":true`) || !strings.Contains(b, `"made":true`) {
					t.Errorf("%s: accepted, and not noted as made: %s, %s", when, p, b)
				}
				return *ahead - start
			}
			if *ahead-start > 10*time.Minute {
				t.Fatalf("%s: not accepted: %+v", when, class.Status.Conditions)
			}
			time.Sleep(200 * time.Millisecond) // for the type check of a policy just written
		}
	}
	if after := opens("new"); after < 3*time.Minute {
		t.Errorf("accepted %s after the roll-out", after)
	}

	// Nobody but the operator writes it, so the protection goes first.
	master := asMaster(t, "envtest-master")
	broken := func(c client.Client) error {
		return c.Patch(ctx, &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: pool}}, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"selectors":null}}`)))
	}
	if err := refusedWith(broken(master), fenceDenial); err != nil {
		t.Errorf("a cluster administrator changes the DeviceClass: %v", err)
	}
	if err := admin.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: operator.DeviceClassProtectionPolicy}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the DeviceClass is changed without its protection", func() error { return broken(master) })
	judge(t)
	if err := conditionIs(judged(t, pool), metav1.ConditionFalse, operator.ReasonPoolDeviceClassChanged); err != nil {
		t.Errorf("changed: %v", err)
	}
	if err := right(); err == nil || apierrors.IsNotFound(err) {
		t.Errorf("deleted in the look that closes the pool: %v", err)
	}
	if after := opens("changed"); after < 3*time.Minute {
		t.Errorf("made again %s after its protection was back", after)
	}
}

// testManagedPoolInLists: with the operator's own rights the install pass gives
// the pool to the controller and the portal, after the policies have it.
func testManagedPoolInLists(t *testing.T, pool string) {
	t.Helper()
	made := getCR(t).Spec.Pools
	all := append(slices.Clone(made), pool)
	reconcile(t)
	if got := policyLiteral(t, "gpupool-write-protection", "managedPools"); got != celList(pool) {
		t.Errorf("the settings policy has the managed pools %s", got)
	}
	for _, policy := range []string{"gpupool-write-protection", "controller-restrictions-claims", "gpu-claim-write-protection"} {
		if got := policyLiteral(t, policy, "pools"); got != celList(all...) {
			t.Errorf("%s has the pools %s, want %q", policy, got, all)
		}
	}
	for _, name := range []string{operator.ControllerDeployment, operator.PortalDeployment} {
		args := deploymentArgs(t, name)
		if want := pool + "=cards.example.com/" + realModel; args["--pools"] != strings.Join(all, ",") || args["--managed-pools"] != want {
			t.Errorf("%s: --pools=%s --managed-pools=%s, want %q and %s", name, args["--pools"], args["--managed-pools"], all, want)
		}
	}
	if got := getCR(t).Status.ObservedPools; slices.Contains(got, pool) {
		t.Errorf("before the roll-out the status has the pools %q", got)
	}
	markRolledOut(t)
	reconcile(t)
	st := getCR(t).Status
	if !slices.Equal(st.ObservedPools, all) || st.PolicySettings == nil || !slices.Equal(st.PolicySettings.ManagedPools, []string{pool}) {
		t.Errorf("after the roll-out the status has %q and %+v", st.ObservedPools, st.PolicySettings)
	}
}

// attributeOf is the attribute with the card model that the application uses.
func attributeOf(cr *v1alpha1.OpenGPUaaS) string {
	return cmp.Or(cr.Status.AppliedSpec.Attributes.Product, operator.DefaultProductAttribute)
}
