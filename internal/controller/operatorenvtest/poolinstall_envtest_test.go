package operatorenvtest

import (
	"context"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/operator"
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
	wantVerdict(t, "being uninstalled", inUse, metav1.ConditionTrue, operator.ReasonPoolAccepted)

	orphan := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: inUse,
		Labels:      map[string]string{operator.ManagedByLabel: operator.ManagedByValue},
		Annotations: map[string]string{operator.AnnotationPoolClassUID: string(judged(t, inUse).UID)}}}
	installObjects(t, orphan)
	if err := admin.Delete(ctx, newPoolClass(inUse)); err != nil {
		t.Fatal(err)
	}
	held("being deleted, held by the operator's finalizer", "1 managed pool is still being removed")
	letGo(t, inUse)
	held("its class is gone, its DeviceClass is not", "1 managed pool is still being removed")
	if err := admin.Delete(ctx, orphan); err != nil {
		t.Fatal(err)
	}
}
