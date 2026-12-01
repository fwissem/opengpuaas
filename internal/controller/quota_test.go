package controller

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

var deviceQuotaName = quotaResource(testDeviceClass)

func devices(n int64) resource.Quantity { return *resource.NewQuantity(n, resource.DecimalSI) }

// createQuota creates a quota with the given spec and plays the quota
// controller, which envtest lacks, by writing status when it is not nil.
func createQuota(t *testing.T, ns, name string, spec corev1.ResourceQuotaSpec, status *corev1.ResourceQuotaStatus) *corev1.ResourceQuota {
	t.Helper()
	ctx := testCtx(t)
	q := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: spec}
	if err := k8sClient.Create(ctx, q); err != nil {
		t.Fatalf("create quota %s: %v", name, err)
	}
	if status != nil {
		setQuotaStatus(t, q, *status)
	}
	return q
}

func setQuotaStatus(t *testing.T, q *corev1.ResourceQuota, status corev1.ResourceQuotaStatus) {
	t.Helper()
	q.Status = status
	if err := k8sClient.Status().Update(testCtx(t), q); err != nil {
		t.Fatalf("set status of quota %s: %v", q.Name, err)
	}
}

func deviceSpec(hard int64) corev1.ResourceQuotaSpec {
	return corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{deviceQuotaName: devices(hard)}}
}

func deviceStatus(hard, used int64) corev1.ResourceQuotaStatus {
	return corev1.ResourceQuotaStatus{
		Hard: corev1.ResourceList{deviceQuotaName: devices(hard)},
		Used: corev1.ResourceList{deviceQuotaName: devices(used)},
	}
}

func reservedMessage(g *v1alpha1.GPUReservation) string {
	if c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved); c != nil {
		return c.Message
	}
	return ""
}

func waitQuotaExceeded(t *testing.T, ga *v1alpha1.GPUReservation, messageContains string) {
	t.Helper()
	waitForAssignment(t, ga, "QuotaExceeded with "+messageContains, func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonQuotaExceeded) &&
			strings.Contains(reservedMessage(g), messageContains)
	})
}

// TestAssignmentQuotaPending: a quota whose usage is not computed yet holds
// the assignment back with its own message, and releases it once computed.
func TestAssignmentQuotaPending(t *testing.T) {
	ns := newNamespace(t, true)
	q := createQuota(t, ns, "gpus", deviceSpec(1), &corev1.ResourceQuotaStatus{
		Hard: corev1.ResourceList{deviceQuotaName: devices(1)},
	})
	ga := createAssignment(t, ns, "pending-quota", time.Hour)
	waitQuotaExceeded(t, ga, "is being computed; the assignment waits")
	assertNoClaim(t, ga)

	setQuotaStatus(t, q, deviceStatus(1, 0))
	reserve(t, ga)
}

// TestAssignmentQuotaWithScopesIgnored: a scoped quota never charges claims.
func TestAssignmentQuotaWithScopesIgnored(t *testing.T) {
	ns := newNamespace(t, true)
	createQuota(t, ns, "scoped", corev1.ResourceQuotaSpec{
		Hard:   corev1.ResourceList{corev1.ResourcePods: resource.MustParse("100")},
		Scopes: []corev1.ResourceQuotaScope{corev1.ResourceQuotaScopeNotTerminating},
	}, &corev1.ResourceQuotaStatus{
		Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("100"), deviceQuotaName: devices(1)},
		Used: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("0"), deviceQuotaName: devices(1)},
	})
	ga := createAssignment(t, ns, "scoped-quota", time.Hour)
	reserve(t, ga)
}

// TestAssignmentTwoQuotasOnTheSameKey: one used-up quota holds the assignment
// back whichever order the quotas are listed in.
func TestAssignmentTwoQuotasOnTheSameKey(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		firstUsed, secondUse int64
	}{
		{"used up first", 1, 0},
		{"used up second", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := newNamespace(t, true)
			a := deviceStatus(1, tc.firstUsed)
			b := deviceStatus(1, tc.secondUse)
			createQuota(t, ns, "a-quota", deviceSpec(1), &a)
			createQuota(t, ns, "b-quota", deviceSpec(1), &b)
			ga := createAssignment(t, ns, "two-quotas", time.Hour)
			waitQuotaExceeded(t, ga, "(1 of 1 devices of class "+testDeviceClass+")")
			assertNoClaim(t, ga)
		})
	}
}

// TestAssignmentQuotaDeletedReleasesAssignment: removing the quota lets a
// waiting assignment proceed.
func TestAssignmentQuotaDeletedReleasesAssignment(t *testing.T) {
	ns := newNamespace(t, true)
	q := createQuota(t, ns, "gpus", deviceSpec(1), ptrStatus(deviceStatus(1, 1)))
	ga := createAssignment(t, ns, "quota-deleted", time.Hour)
	waitQuotaExceeded(t, ga, "used up")

	if err := k8sClient.Delete(testCtx(t), q); err != nil {
		t.Fatalf("delete quota: %v", err)
	}
	reserve(t, ga)
}

// TestAssignmentQuotaNoRepeatedEvent: going back to QuotaExceeded from the
// same reason with another message records no second event.
func TestAssignmentQuotaNoRepeatedEvent(t *testing.T) {
	ns := newNamespace(t, true)
	q := createQuota(t, ns, "gpus", deviceSpec(1), ptrStatus(deviceStatus(1, 1)))
	ga := createAssignment(t, ns, "no-repeat", time.Hour)
	waitQuotaExceeded(t, ga, "(1 of 1 devices")
	waitForEvent(t, ga, corev1.EventTypeWarning, eventQuotaExceeded)

	setQuotaStatus(t, q, corev1.ResourceQuotaStatus{Hard: corev1.ResourceList{deviceQuotaName: devices(1)}})
	waitQuotaExceeded(t, ga, "is being computed")
	setQuotaStatus(t, q, deviceStatus(1, 1))
	waitQuotaExceeded(t, ga, "(1 of 1 devices")
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventQuotaExceeded); n != 1 {
		t.Errorf("QuotaExceeded events = %d, want 1", n)
	}
}

func ptrStatus(s corev1.ResourceQuotaStatus) *corev1.ResourceQuotaStatus { return &s }

// TestQuotaMapperEnqueuesOnlyWaitingAssignments: a quota change requeues the
// assignments the quota holds back, not those that already have a device.
func TestQuotaMapperEnqueuesOnlyWaitingAssignments(t *testing.T) {
	r := &GPUReservationReconciler{client: k8sClient}

	nsWait := newNamespace(t, true)
	qWait := createQuota(t, nsWait, "gpus", deviceSpec(1), ptrStatus(deviceStatus(1, 1)))
	waiting := createAssignment(t, nsWait, "waiting", time.Hour)
	waitQuotaExceeded(t, waiting, "used up")
	if got := r.waitingAssignmentsInNamespace(testCtx(t), qWait); len(got) != 1 || got[0].Name != "waiting" {
		t.Errorf("requests for the waiting namespace = %v, want [waiting]", got)
	}

	nsDone := newNamespace(t, true)
	qDone := createQuota(t, nsDone, "gpus", deviceSpec(2), ptrStatus(deviceStatus(2, 0)))
	done := createAssignment(t, nsDone, "done", time.Hour)
	reserve(t, done)
	if got := r.waitingAssignmentsInNamespace(testCtx(t), qDone); len(got) != 0 {
		t.Errorf("requests for the namespace of a reserved assignment = %v, want none", got)
	}
	if got := r.assignmentsInNamespace(testCtx(t), &corev1.Namespace{}); got != nil {
		t.Errorf("requests for an empty namespace = %v, want none", got)
	}
}

func quotaWith(spec, status corev1.ResourceList, used corev1.ResourceList) *corev1.ResourceQuota {
	return &corev1.ResourceQuota{
		Spec:   corev1.ResourceQuotaSpec{Hard: spec},
		Status: corev1.ResourceQuotaStatus{Hard: status, Used: used},
	}
}

// TestDeviceQuotaPredicate: only changes of the device resource pass.
func TestDeviceQuotaPredicate(t *testing.T) {
	p := deviceQuotaPredicate(deviceQuotaName)
	cpu := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}
	cpu2 := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}
	dev := func(n int64) corev1.ResourceList { return corev1.ResourceList{deviceQuotaName: devices(n)} }

	cpuOnly := quotaWith(cpu, cpu, cpu2)
	if p.Create(event.CreateEvent{Object: cpuOnly}) || p.Delete(event.DeleteEvent{Object: cpuOnly}) {
		t.Error("create or delete of a CPU-only quota passed")
	}
	if !p.Create(event.CreateEvent{Object: quotaWith(dev(1), nil, nil)}) {
		t.Error("create of a quota with the device resource in spec.hard did not pass")
	}
	if !p.Delete(event.DeleteEvent{Object: quotaWith(nil, dev(1), dev(0))}) {
		t.Error("delete of a quota with the device resource in status.hard did not pass")
	}

	update := func(o, n *corev1.ResourceQuota) bool {
		return p.Update(event.UpdateEvent{ObjectOld: o, ObjectNew: n})
	}
	if update(quotaWith(cpu, cpu, cpu2), quotaWith(cpu, cpu, cpu)) {
		t.Error("CPU usage change passed")
	}
	if update(quotaWith(dev(1), dev(1), dev(0)), quotaWith(dev(1), dev(1), dev(0))) {
		t.Error("no-op update passed")
	}
	if !update(quotaWith(dev(1), dev(1), dev(1)), quotaWith(dev(1), dev(1), dev(0))) {
		t.Error("device usage change did not pass")
	}
	if !update(quotaWith(dev(1), dev(1), dev(0)), quotaWith(dev(2), dev(2), dev(0))) {
		t.Error("device hard change did not pass")
	}
	if !update(quotaWith(dev(1), dev(1), nil), quotaWith(dev(1), dev(1), dev(0))) {
		t.Error("device usage appearing did not pass")
	}
}

func noPoolAccessMessage(ns, pool string) string {
	return "namespace " + ns + " has no GPU quota for pool " + pool +
		"; ask an administrator to grant access by creating a ResourceQuota with " + string(quotaResource(pool))
}

// waitNoPoolAccess waits for Failed with reason NoPoolAccess and the exact
// message, and checks that no claim exists.
func waitNoPoolAccess(t *testing.T, ga *v1alpha1.GPUReservation, pool string) {
	t.Helper()
	got := waitForAssignment(t, ga, "phase Failed, reason NoPoolAccess", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNoPoolAccess)
	})
	if want := noPoolAccessMessage(ga.Namespace, pool); reservedMessage(got) != want {
		t.Errorf("message = %q, want %q", reservedMessage(got), want)
	}
	if _, err := getClaim(testCtx(t), ga); !apierrors.IsNotFound(err) {
		t.Errorf("claim of an assignment without pool access: got %v, want not found", err)
	}
}

// TestAssignmentNoPoolAccess: a namespace without a quota for the pool is
// refused with one event and no claim, and creating the quota recovers it.
func TestAssignmentNoPoolAccess(t *testing.T) {
	ns := newNamespaceWithoutPools(t, true)
	ga := createAssignment(t, ns, "no-access", time.Hour)
	waitNoPoolAccess(t, ga, testDeviceClass)
	waitForEvent(t, ga, corev1.EventTypeWarning, eventRejected)
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventRejected); n != 1 {
		t.Errorf("Warning events = %d, want 1", n)
	}

	grantPool(t, ns, testDeviceClass, 5)
	reserve(t, ga)
}

// TestAssignmentPoolAccessPerPool: a quota for pool a gives no access to pool b.
func TestAssignmentPoolAccessPerPool(t *testing.T) {
	ns := newNamespaceWithoutPools(t, true)
	grantPool(t, ns, testDeviceClass, 5)
	// A scoped quota naming pool b is not access.
	createQuota(t, ns, "scoped-b", corev1.ResourceQuotaSpec{
		Hard:   corev1.ResourceList{quotaResource(testPoolB): devices(5)},
		Scopes: []corev1.ResourceQuotaScope{corev1.ResourceQuotaScopeNotTerminating},
	}, nil)
	a := createAssignment(t, ns, "pool-a", time.Hour)
	b := createAssignment(t, ns, "pool-b", time.Hour, func(g *v1alpha1.GPUReservation) { g.Spec.Pool = testPoolB })
	waitNoPoolAccess(t, b, testPoolB)
	reserve(t, a)
}
