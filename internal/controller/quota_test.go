package controller

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The team quota of step 6 (docs/architecture.md section 5): the controller
// decides it under the pool's lock, by claim existence, per team and pool.

// quotaResource is the name under which a site's ResourceQuota counts the
// devices of a DeviceClass; the controller no longer reads it.
func quotaResource(className string) corev1.ResourceName {
	return corev1.ResourceName(className + ".deviceclass.resource.k8s.io/devices")
}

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
		q.Status = *status
		if err := k8sClient.Status().Update(ctx, q); err != nil {
			t.Fatalf("set status of quota %s: %v", q.Name, err)
		}
	}
	return q
}

func reservedMessage(g *v1alpha1.GPUReservation) string {
	if c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved); c != nil {
		return c.Message
	}
	return ""
}

// namespaceOfTeam creates a namespace of the team.
func namespaceOfTeam(t *testing.T, team string) string {
	t.Helper()
	ns := newNamespace(t, true)
	labelNamespace(t, ns, map[string]string{testTeamLabel: team, testLevelLabel: testLevel})
	return ns
}

// newTeamName is a team value no other test uses.
func newTeamName(t *testing.T) string { return "team-" + randomSuffix(t) }

// teamPool is a team's setting for a pool: a quota ("" for none) and caps
// as namespace, memory pairs.
func teamPool(pool, quota string, caps ...string) v1alpha1.TeamPool {
	tp := v1alpha1.TeamPool{Pool: pool}
	if quota != "" {
		q := resource.MustParse(quota)
		tp.Quota = &q
	}
	for i := 0; i+1 < len(caps); i += 2 {
		tp.NamespaceCaps = append(tp.NamespaceCaps, v1alpha1.NamespaceCap{Namespace: caps[i],
			Memory: resource.MustParse(caps[i+1])})
	}
	return tp
}

// setTeamPools sets the pools of the team's GPUTeam, as an administrator
// does, creating it the first time (deleted when the test ends).
func setTeamPools(t *testing.T, team string, pools ...v1alpha1.TeamPool) {
	t.Helper()
	ctx := testCtx(t)
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var gt v1alpha1.GPUTeam
		err := adminClient.Get(ctx, client.ObjectKey{Name: team}, &gt)
		if apierrors.IsNotFound(err) {
			gt = v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: team},
				Spec: v1alpha1.GPUTeamSpec{Team: team, Enabled: true, Pools: pools}}
			if err := adminClient.Create(ctx, &gt); err != nil {
				return err
			}
			t.Cleanup(func() {
				cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				defer cancel()
				_ = adminClient.Delete(cctx, &gt)
			})
			return nil
		}
		if err != nil {
			return err
		}
		gt.Spec.Pools = pools
		return adminClient.Update(ctx, &gt)
	})
	if err != nil {
		t.Fatalf("set the pools of GPUTeam %s: %v", team, err)
	}
}

// serializeOff turns --serialize-per-pool off until the test ends, so that
// claims waiting for the scheduler, which envtest has not got, do not queue
// the next request of the pool.
func serializeOff(t *testing.T) {
	t.Helper()
	testReconciler.setSerializePerPool(false)
	t.Cleanup(func() { testReconciler.setSerializePerPool(true) })
}

// waitHeld waits until the assignment's claim exists (it holds memory).
func waitHeld(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	waitForAssignment(t, ga, "claim created", func(g *v1alpha1.GPUReservation) bool {
		_, err := getClaim(testCtx(t), g)
		return err == nil
	})
}

// waitOverQuota waits for Failed with reason OverQuota and a message
// containing every part, and checks that no claim exists.
func waitOverQuota(t *testing.T, ga *v1alpha1.GPUReservation, parts ...string) *v1alpha1.GPUReservation {
	t.Helper()
	return waitRefused(t, ga, v1alpha1.ReasonOverQuota, parts...)
}

// waitRefused waits for Failed with the reason and a message containing
// every part, and checks that no claim exists.
func waitRefused(t *testing.T, ga *v1alpha1.GPUReservation, reason string, parts ...string) *v1alpha1.GPUReservation {
	t.Helper()
	got := waitForAssignment(t, ga, "phase Failed, reason "+reason, func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, reason)
	})
	for _, p := range parts {
		if !strings.Contains(reservedMessage(got), p) {
			t.Errorf("OverQuota message %q does not contain %q", reservedMessage(got), p)
		}
	}
	// The refusal's own reconcile writes no verdict of the rules from
	// before it: no WithinQuota or PoolAccess True on a refused request.
	for _, typ := range []string{v1alpha1.ConditionWithinQuota, v1alpha1.ConditionPoolAccess} {
		if meta.IsStatusConditionTrue(got.Status.Conditions, typ) {
			t.Errorf("refused request carries %s=True: %s", typ, describe(got))
		}
	}
	assertNoClaim(t, ga)
	return got
}

// TestTeamQuotaSharedAcrossNamespaces: two namespaces of one team share its
// limit; the third request is refused with both namespaces in the message,
// one Warning event, and stays Failed.
func TestTeamQuotaSharedAcrossNamespaces(t *testing.T) {
	serializeOff(t)
	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testDeviceClass, "40Gi"))
	ns1, ns2 := namespaceOfTeam(t, team), namespaceOfTeam(t, team)
	waitHeld(t, createAssignment(t, ns1, "first", time.Hour))
	waitHeld(t, createAssignment(t, ns2, "second", time.Hour))

	third := createAssignment(t, ns1, "third", time.Hour)
	waitOverQuota(t, third, "team "+team+" is over its GPU quota in pool "+testDeviceClass+": it holds 40Gi of 40Gi",
		ns1+" 20Gi", ns2+" 20Gi", "this request of 20Gi would bring it to 60Gi")
	waitForEvent(t, third, corev1.EventTypeWarning, eventRejected)
	if n := countEvents(t, third, corev1.EventTypeWarning, eventRejected); n != 1 {
		t.Errorf("Rejected events = %d, want 1", n)
	}
}

// TestTeamQuotaConcurrentCreates: with serialization off, two requests of
// one team created at once in two namespaces, with room for one: exactly one
// claim, and the other Failed OverQuota.
func TestTeamQuotaConcurrentCreates(t *testing.T) {
	serializeOff(t)
	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testDeviceClass, "20Gi"))
	nss := []string{namespaceOfTeam(t, team), namespaceOfTeam(t, team)}
	gas := make([]*v1alpha1.GPUReservation, len(nss))
	var wg sync.WaitGroup
	for i, ns := range nss {
		wg.Go(func() {
			ga := &v1alpha1.GPUReservation{
				ObjectMeta: metav1.ObjectMeta{Name: "racer", Namespace: ns},
				Spec: v1alpha1.GPUReservationSpec{Pool: testDeviceClass, Memory: sliceOf("20Gi"),
					Duration: &metav1.Duration{Duration: time.Hour}, Requester: "tester"},
			}
			if err := k8sClient.Create(context.Background(), ga); err != nil {
				t.Errorf("create in %s: %v", ns, err)
			}
			gas[i] = ga
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	eventually(t, waitTimeout, "one claim, one OverQuota", func(ctx context.Context) (bool, string) {
		claims, refused := 0, 0
		for _, ga := range gas {
			if _, err := getClaim(ctx, ga); err == nil {
				claims++
			}
			if got, err := getAssignment(ctx, ga); err == nil && got.Status.Phase == v1alpha1.PhaseFailed &&
				hasCondition(got, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonOverQuota) {
				refused++
			}
		}
		return claims == 1 && refused == 1, fmt.Sprintf("claims=%d refused=%d", claims, refused)
	})
}

// TestNamespaceCapWithinTeamRoom: a cap refuses its namespace while the
// team still has room, and another namespace of the team is admitted.
func TestNamespaceCapWithinTeamRoom(t *testing.T) {
	serializeOff(t)
	team := newTeamName(t)
	capped, other := namespaceOfTeam(t, team), namespaceOfTeam(t, team)
	setTeamPools(t, team, teamPool(testDeviceClass, "60Gi", capped, "20Gi"))
	waitHeld(t, createAssignment(t, capped, "first", time.Hour))
	second := createAssignment(t, capped, "second", time.Hour)
	waitRefused(t, second, v1alpha1.ReasonOverNamespaceCap,
		"namespace "+capped+" is capped at 20Gi in pool "+testDeviceClass+" by team "+team+": it holds 20Gi",
		"this request of 20Gi would bring it to 40Gi")
	waitHeld(t, createAssignment(t, other, "third", time.Hour))
}

// TestPoolNotOpenWaitsForDefaultOrGrant: a pool that is not default and
// not granted holds a request Pending (PoolNotOpen, PoolAccess=False/
// NotGranted, no claim); marking the pool default places it; a grant (access
// On) places the request of another team while the pool is not default.
func TestPoolNotOpenWaitsForDefaultOrGrant(t *testing.T) {
	serializeOff(t)
	// A test before may have deleted the GPUPool, which the controller makes again.
	waitGPUPool(t, testPoolB, "GPUPool of pool b, enabled and default", func(gp *v1alpha1.GPUPool) bool {
		return gp.Spec.SwitchedOn(false) && gp.Spec.OpenToEveryTeam(false)
	})
	t.Cleanup(func() { patchPoolSpec(t, testPoolB, map[string]any{"default": true}) })
	patchPoolSpec(t, testPoolB, map[string]any{"default": false})
	onB := func(g *v1alpha1.GPUReservation) { g.Spec.Pool, g.Spec.Memory = testPoolB, sliceOf("40Gi") }
	waitNotOpen := func(ga *v1alpha1.GPUReservation) {
		t.Helper()
		got := waitForAssignment(t, ga, "Pending PoolNotOpen, PoolAccess=False/NotGranted",
			func(g *v1alpha1.GPUReservation) bool {
				return g.Status.Phase == v1alpha1.PhasePending &&
					hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonPoolNotOpen) &&
					hasCondition(g, v1alpha1.ConditionPoolAccess, metav1.ConditionFalse, v1alpha1.ReasonNotGranted)
			})
		if want := "pool " + testPoolB + " is not open to team " + got.Status.Team; !strings.Contains(reservedMessage(got), want) {
			t.Errorf("PoolNotOpen message %q does not contain %q", reservedMessage(got), want)
		}
		assertNoClaim(t, ga)
	}

	waiting := createAssignment(t, newNamespace(t, true), "not-open", time.Hour, onB)
	waitNotOpen(waiting)
	patchPoolSpec(t, testPoolB, map[string]any{"default": true})
	waitHeld(t, waiting)
	waitForAssignment(t, waiting, "PoolAccess=True/PoolOpen", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionPoolAccess, metav1.ConditionTrue, v1alpha1.ReasonPoolOpen)
	})

	patchPoolSpec(t, testPoolB, map[string]any{"default": false})
	team := newTeamName(t)
	granted := createAssignment(t, namespaceOfTeam(t, team), "granted", time.Hour, onB)
	waitNotOpen(granted)
	setTeamPools(t, team, v1alpha1.TeamPool{Pool: testPoolB, Access: v1alpha1.PoolAccessOn})
	waitHeld(t, granted)
}

// TestPoolNotOpenBeforeSize: a pool closed to the team is said so before
// anything is read of it: a size it does not offer still gives PoolNotOpen,
// not UnknownSize with the closed pool's sizes.
func TestPoolNotOpenBeforeSize(t *testing.T) {
	waitGPUPool(t, testPoolB, "GPUPool of pool b, enabled and default", func(gp *v1alpha1.GPUPool) bool {
		return gp.Spec.SwitchedOn(false) && gp.Spec.OpenToEveryTeam(false)
	})
	t.Cleanup(func() { patchPoolSpec(t, testPoolB, map[string]any{"default": true}) })
	patchPoolSpec(t, testPoolB, map[string]any{"default": false})
	ga := createAssignment(t, newNamespace(t, true), "closed-odd-size", time.Hour, func(g *v1alpha1.GPUReservation) {
		g.Spec.Pool, g.Spec.Memory = testPoolB, sliceOf("30Gi")
	})
	got := waitForAssignment(t, ga, "Pending PoolNotOpen", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonPoolNotOpen) ||
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonUnknownSize)
	})
	if got.Status.Phase != v1alpha1.PhasePending || reservedReason(got) != v1alpha1.ReasonPoolNotOpen {
		t.Errorf("closed pool, unknown size: %s, want Pending PoolNotOpen", describe(got))
	}
}

// withinQuota is the WithinQuota condition, or nil.
func withinQuota(g *v1alpha1.GPUReservation) *metav1.Condition {
	return meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionWithinQuota)
}

// TestQuotaLoweredKeepsRunning: lowering a team's quota below what it holds
// flags its reserved reservations WithinQuota=False/OverQuota, holds their
// renewal and stops nothing; raising it clears the flag and applies the
// renewal.
func TestQuotaLoweredKeepsRunning(t *testing.T) {
	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testDeviceClass, "40Gi"))
	ns := namespaceOfTeam(t, team)
	first := reserve(t, createAssignment(t, ns, "first", time.Hour))
	second := reserve(t, createAssignment(t, ns, "second", time.Hour))
	for _, ga := range []*v1alpha1.GPUReservation{first, second} {
		waitForAssignment(t, ga, "WithinQuota=True", func(g *v1alpha1.GPUReservation) bool {
			return hasCondition(g, v1alpha1.ConditionWithinQuota, metav1.ConditionTrue, v1alpha1.ReasonWithinQuota)
		})
	}

	setTeamPools(t, team, teamPool(testDeviceClass, "20Gi"))
	for _, ga := range []*v1alpha1.GPUReservation{first, second} {
		got := waitForAssignment(t, ga, "WithinQuota=False/OverQuota", func(g *v1alpha1.GPUReservation) bool {
			return hasCondition(g, v1alpha1.ConditionWithinQuota, metav1.ConditionFalse, v1alpha1.ReasonOverQuota)
		})
		if msg := withinQuota(got).Message; !strings.Contains(msg, "holds 40Gi") || !strings.Contains(msg,
			"limit of 20Gi") {
			t.Errorf("WithinQuota message %q does not give the usage and the limit", msg)
		}
		if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != ga.Status.Device {
			t.Errorf("after lowering the quota: %s, want Reserved as before", describe(got))
		}
	}
	waitForEvent(t, first, corev1.EventTypeWarning, v1alpha1.ReasonOverQuota)

	before := first.DeepCopy()
	if err := updateAssignment(testCtx(t), first, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
	}); err != nil {
		t.Fatalf("edit duration: %v", err)
	}
	got := waitForAssignment(t, first, "renewal pending while over quota", func(g *v1alpha1.GPUReservation) bool {
		c := withinQuota(g)
		return g.Status.ObservedGeneration == g.Generation && g.Generation > before.Generation &&
			c != nil && strings.Contains(c.Message, "renewal pending")
	})
	if !got.Status.ExpiresAt.Equal(before.Status.ExpiresAt) {
		t.Errorf("expiresAt = %s after a renewal over quota, want %s", got.Status.ExpiresAt, before.Status.ExpiresAt)
	}

	setTeamPools(t, team, teamPool(testDeviceClass, "40Gi"))
	renewed := heldDurationAnchor(t, before).Add(2 * time.Hour)
	waitForAssignment(t, first, "WithinQuota=True and the renewal applied", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionWithinQuota, metav1.ConditionTrue, v1alpha1.ReasonWithinQuota) &&
			g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(renewed) && g.Status.Phase == v1alpha1.PhaseReserved
	})
	waitForEvent(t, first, corev1.EventTypeNormal, v1alpha1.ReasonWithinQuota)
}

// TestExpiredReservationCountsUntilDeleted: an expired reservation keeps its
// claim, so it counts against its team until it is deleted.
func TestExpiredReservationCountsUntilDeleted(t *testing.T) {
	serializeOff(t)
	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testDeviceClass, "20Gi"))
	ns := namespaceOfTeam(t, team)
	expired := createAssignment(t, ns, "expired", 2*time.Second)
	waitHeld(t, expired)
	waitForAssignment(t, expired, "phase Expired", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired
	})
	// A refusal is judged again at each reconcile, so the refused request
	// could take the room the deletion frees before "admitted": it goes first.
	releaseAssignment(t, waitOverQuota(t, createAssignment(t, ns, "refused", time.Hour), "it holds 20Gi of 20Gi"))

	if err := k8sClient.Delete(testCtx(t), expired); err != nil {
		t.Fatal(err)
	}
	eventually(t, waitTimeout, "expired reservation gone", func(ctx context.Context) (bool, string) {
		_, err := getAssignment(ctx, expired)
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	waitHeld(t, createAssignment(t, ns, "admitted", time.Hour))
}

// TestNamespaceMovedCountsAgainstNewTeam: what a namespace holds counts
// against its current team once it moves.
func TestNamespaceMovedCountsAgainstNewTeam(t *testing.T) {
	serializeOff(t)
	from, to := newTeamName(t), newTeamName(t)
	setTeamPools(t, to, teamPool(testDeviceClass, "20Gi"))
	moved := namespaceOfTeam(t, from)
	waitHeld(t, createAssignment(t, moved, "held", time.Hour))
	labelNamespace(t, moved, map[string]string{testTeamLabel: to, testLevelLabel: testLevel})

	waitOverQuota(t, createAssignment(t, namespaceOfTeam(t, to), "refused", time.Hour),
		"team "+to+" is over its GPU quota", moved+" 20Gi")
}

// TestNamespaceResourceQuotaRefusesClaim: a site's own ResourceQuota on the
// pool's devices, which the API server enforces when the claim is created,
// holds the request Pending with reason NamespaceResourceQuota and the API
// server's message.
func TestNamespaceResourceQuotaRefusesClaim(t *testing.T) {
	ns := newNamespace(t, true)
	name := quotaResource(testDeviceClass)
	createQuota(t, ns, "site-gpus", corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{name: devices(1)}},
		&corev1.ResourceQuotaStatus{Hard: corev1.ResourceList{name: devices(1)},
			Used: corev1.ResourceList{name: devices(1)}})

	ga := createAssignment(t, ns, "site-quota", time.Hour)
	got := waitForAssignment(t, ga, "phase Pending, reason NamespaceResourceQuota",
		func(g *v1alpha1.GPUReservation) bool {
			return g.Status.Phase == v1alpha1.PhasePending &&
				hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNamespaceResourceQuota)
		})
	if msg := reservedMessage(got); !strings.Contains(msg, "exceeded quota") || !strings.Contains(msg,
		"a ResourceQuota of namespace "+ns) {
		t.Errorf("NamespaceResourceQuota message %q does not carry the API server's refusal", msg)
	}
	assertNoClaim(t, ga)
	waitForEvent(t, ga, corev1.EventTypeWarning, v1alpha1.ReasonNamespaceResourceQuota)
}
