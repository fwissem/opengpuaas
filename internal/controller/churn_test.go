package controller

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/churn"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The churn limit (decision 32): at most N new GPUReservations per namespace
// per rolling hour, decided by the controller.

func windowOf(d time.Duration) *atomic.Int64 {
	w := &atomic.Int64{}
	w.Store(int64(d))
	return w
}

// TestAdmitCreationLimit: admit refuses a creation that has the limit's
// number of others in the hour before it, with the message that names the
// namespace, the count, the limit and when to try again; a churn refusal is
// final whatever the limit says later.
func TestAdmitCreationLimit(t *testing.T) {
	created := time.Date(2026, 12, 3, 14, 7, 30, 0, time.UTC)
	const refusal = "namespace ns created 3 reservations in the last hour; the limit set by the administrator is 3 per hour; try again after 2026-12-03 15:08 UTC"
	for _, tc := range []struct {
		name    string
		limit   string
		earlier int
		gap     time.Duration // how long before the reservation the last earlier creation was
		refused bool          // the reservation already carries a churn refusal
		reason  string
		msg     string
	}{
		{name: "under the limit", limit: "3", earlier: 2, gap: time.Second},
		{name: "at the limit", limit: "3", earlier: 3, gap: time.Second, reason: v1alpha1.ReasonOverCreationLimit, msg: refusal},
		{name: "limit 0", limit: "0", earlier: 5, gap: time.Second},
		{name: "after the window", limit: "3", earlier: 3, gap: time.Hour},
		{name: "a refusal is final", limit: "0", refused: true, reason: v1alpha1.ReasonOverCreationLimit, msg: refusal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := paramsWithLevels()
			data[reservation.ParamCreationsPerHour] = tc.limit
			p := NewTeamPublisher(nil, nil, policyParamsKey)
			p.reader = &paramsReader{data: data}
			if !p.readSettings(testCtx(t)) {
				t.Fatal("the settings were not read")
			}
			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns",
				Labels: map[string]string{testTeamKey: "ns", testLevelLabel: testLevel}}}
			log := churn.New(func() time.Time { return created })
			for i := range tc.earlier {
				log.Observe("ns", types.UID(fmt.Sprint("e", i)), created.Add(-tc.gap-time.Duration(i)*time.Second))
			}
			r := &GPUReservationReconciler{client: namespaceGetter{ns: ns}, teamPublisher: p,
				cfg: Config{Pools: []string{testDeviceClass}}, creations: log, creationWindow: windowOf(time.Hour)}
			ga := &v1alpha1.GPUReservation{
				ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", UID: "r", CreationTimestamp: metav1.NewTime(created)},
				Spec:       v1alpha1.GPUReservationSpec{Pool: testDeviceClass, Duration: &metav1.Duration{Duration: time.Hour}}}
			if tc.refused {
				setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonOverCreationLimit, refusal)
			}
			reason, msg, err := r.admit(testCtx(t), ga)
			if err != nil || reason != tc.reason || msg != tc.msg {
				t.Errorf("admit = %q, %q, %v; want %q, %q", reason, msg, err, tc.reason, tc.msg)
			}
		})
	}
}

// TestOverCreationLimitIsARejectionReason: the metric's series starts at zero.
func TestOverCreationLimitIsARejectionReason(t *testing.T) {
	if !slices.Contains(rejectionReasons, v1alpha1.ReasonOverCreationLimit) {
		t.Errorf("rejectionReasons lacks %s", v1alpha1.ReasonOverCreationLimit)
	}
}

// TestSeedCreationsFromLedger: at a start the records of reservations that
// held a GPU within the window count as creations, so deleting them before
// a restart does not lower the count.
func TestSeedCreationsFromLedger(t *testing.T) {
	now := time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC)
	var l billing.Ledger
	l.Set(billing.Record{UID: "held", Namespace: "ns", Intervals: []billing.Interval{{Start: now.Add(-10 * time.Minute)}}})
	l.Set(billing.Record{UID: "old", Namespace: "ns", Intervals: []billing.Interval{{Start: now.Add(-2 * time.Hour)}}})
	synced := false
	r := &GPUReservationReconciler{creations: churn.New(func() time.Time { return now }), creationWindow: windowOf(time.Hour),
		creationsSynced: func() bool { return synced }}
	// Before the informer has synced, the seed waits: a Reserved time must
	// never stand for a creation time the informer has not reported yet.
	if r.seedCreations(&l, now) {
		t.Fatal("seeded before the informer synced")
	}
	synced = true
	if !r.seedCreations(&l, now) {
		t.Fatal("not seeded once the informer synced")
	}
	if _, count, _ := r.creations.Check("ns", "new", now, 1, time.Hour); count != 1 {
		t.Errorf("count after the seed = %d, want 1 (the record of the last hour)", count)
	}
}

// The envtest scenarios. Their reservations ask for a pool the controller
// does not offer: past the churn check they are refused UnknownPool, so they
// never take a device or a pool's turn.

const unofferedPool = "gpu-unoffered.example.com"

func churnAssignment(t *testing.T, ns, name string) *v1alpha1.GPUReservation {
	t.Helper()
	return createAssignment(t, ns, name, time.Hour, func(g *v1alpha1.GPUReservation) { g.Spec.Pool = unofferedPool })
}

// setCreationLimit sets reservationCreationsPerHour until the test ends and
// waits until the controller reads it.
func setCreationLimit(t *testing.T, value string, want int) {
	t.Helper()
	// Registered first, so it runs after setParamKey's restore: the next
	// test starts with the installed limit read back.
	t.Cleanup(func() {
		installed, err := reservation.ParseCreationsPerHour(initialParams[reservation.ParamCreationsPerHour])
		if err != nil {
			t.Errorf("the installed limit: %v", err)
			return
		}
		eventually(t, waitTimeout, "the controller reads the installed creation limit", func(context.Context) (bool, string) {
			got := testReconciler.teamPublisher.Settings().CreationsPerHour
			return got == installed, fmt.Sprint(got)
		})
	})
	setParamKey(t, reservation.ParamCreationsPerHour, value)
	eventually(t, waitTimeout, "the controller reads the creation limit "+value, func(context.Context) (bool, string) {
		got := testReconciler.teamPublisher.Settings().CreationsPerHour
		return got == want, fmt.Sprint(got)
	})
}

// setCreationWindow shortens the window of the controller under test until
// the test ends: a test-only seam, never a product setting.
func setCreationWindow(t *testing.T, d time.Duration) {
	t.Helper()
	old := testReconciler.creationWindow.Swap(int64(d))
	t.Cleanup(func() { testReconciler.creationWindow.Store(old) })
}

func waitReason(t *testing.T, ga *v1alpha1.GPUReservation, reason string) *v1alpha1.GPUReservation {
	t.Helper()
	return waitForAssignment(t, ga, "phase Failed, reason "+reason, func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed && hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, reason)
	})
}

// touchNamespace changes a label of the namespace, which requeues every
// reservation in it (assignmentsInNamespace).
func touchNamespace(t *testing.T, name string) {
	t.Helper()
	var ns corev1.Namespace
	if err := adminClient.Get(testCtx(t), client.ObjectKey{Name: name}, &ns); err != nil {
		t.Fatal(err)
	}
	labels := maps.Clone(ns.Labels)
	labels["envtest.opengpuaas.io/touched"] = randomSuffix(t)
	labelNamespace(t, name, labels)
}

// annotate changes an annotation of the reservation, which requeues it.
func annotate(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	patch := mustJSON(map[string]any{"metadata": map[string]any{"annotations": map[string]string{
		"envtest.opengpuaas.io/touched": randomSuffix(t)}}})
	if err := k8sClient.Patch(testCtx(t), ga.DeepCopy(), client.RawPatch(types.MergePatchType, patch)); err != nil {
		t.Fatal(err)
	}
}

// keepsRefusal checks for a few seconds that the reservation keeps its churn
// refusal, msg unchanged, and holds no claim.
func keepsRefusal(t *testing.T, ga *v1alpha1.GPUReservation, msg string) {
	t.Helper()
	consistently(t, 5*time.Second, ga.Name+" keeps its churn refusal", func(ctx context.Context) string {
		got, err := getAssignment(ctx, ga)
		if err != nil {
			return err.Error()
		}
		if !hasCondition(got, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonOverCreationLimit) ||
			reservedMessage(got) != msg || got.Status.Phase != v1alpha1.PhaseFailed || got.Status.ClaimName != "" {
			return describe(got)
		}
		return ""
	})
}

// withReleaseFinalizer sets the controller's finalizer at creation. Since
// gpureservation-policy rule (e2) only the controller and the break-glass
// (update on gpureservations/finalizers, a cluster administrator) may; a user
// is refused at admission (TestPolicyFinalizerAdd).
func withReleaseFinalizer(g *v1alpha1.GPUReservation) { g.Finalizers = []string{Finalizer} }

// TestCreationLimitFinalizerSetByUser: the controller's finalizer set by the
// creator does not skip the churn limit: a creation with it is still counted
// and refused, and a finalizer added to a refused reservation does not get
// it placed. The suite creates and patches as the envtest administrator, so
// this models the cluster-administrator (break-glass) path; the controller's
// check is the second line behind rule (e2), which refuses a user.
func TestCreationLimitFinalizerSetByUser(t *testing.T) {
	setCreationLimit(t, "1", 1)
	ns := newNamespace(t, true)
	waitReason(t, churnAssignment(t, ns, "first"), v1alpha1.ReasonUnknownPool)
	preset := waitReason(t, createAssignment(t, ns, "preset", time.Hour, withReleaseFinalizer), v1alpha1.ReasonOverCreationLimit)
	keepsRefusal(t, preset, reservedMessage(preset))

	refused := waitReason(t, createAssignment(t, ns, "patched", time.Hour), v1alpha1.ReasonOverCreationLimit)
	msg := reservedMessage(refused)
	setCreationLimit(t, "0", 0)
	patch := mustJSON(map[string]any{"metadata": map[string]any{"finalizers": []string{Finalizer}}})
	if err := k8sClient.Patch(testCtx(t), refused.DeepCopy(), client.RawPatch(types.MergePatchType, patch)); err != nil {
		t.Fatal(err)
	}
	keepsRefusal(t, refused, msg)
}

// TestCreationLimitKeepsAnAdmittedReservation: a reservation admitted with
// its claim made, whose status write was lost (finalizer, claim, no phase),
// is not judged again: a limit lowered since then does not refuse it, and
// its claim stays.
func TestCreationLimitKeepsAnAdmittedReservation(t *testing.T) {
	setCreationLimit(t, "0", 0)
	ns := newNamespace(t, true)
	waitReason(t, churnAssignment(t, ns, "first"), v1alpha1.ReasonUnknownPool)
	held := createAssignment(t, ns, "held", time.Hour)
	key := client.ObjectKey{Namespace: ns, Name: ClaimName(held.Name)}
	var claim resourcev1.ResourceClaim
	eventually(t, waitTimeout, "the claim of held", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, key, &claim)
		return err == nil, fmt.Sprint(err)
	})
	waitForAssignment(t, held, "a phase", func(g *v1alpha1.GPUReservation) bool { return g.Status.Phase != "" })
	setCreationLimit(t, "1", 1)

	// As a status write that lost a conflict leaves it: no phase.
	patch := mustJSON(map[string]any{"status": map[string]any{"phase": nil}})
	if err := adminClient.Status().Patch(testCtx(t), held.DeepCopy(), client.RawPatch(types.MergePatchType, patch)); err != nil {
		t.Fatal(err)
	}
	consistently(t, 5*time.Second, "held keeps its admission and its claim", func(ctx context.Context) string {
		got, err := getAssignment(ctx, held)
		if err != nil {
			return err.Error()
		}
		if got.Status.Phase == v1alpha1.PhaseFailed || reservedReason(got) == v1alpha1.ReasonOverCreationLimit {
			return describe(got)
		}
		var c resourcev1.ResourceClaim
		if err := k8sClient.Get(ctx, key, &c); err != nil || c.UID != claim.UID {
			return fmt.Sprintf("claim %v (uid %s, want %s)", err, c.UID, claim.UID)
		}
		return ""
	})
	waitForAssignment(t, held, "a phase again", func(g *v1alpha1.GPUReservation) bool { return g.Status.Phase != "" })
}

func refusalPattern(ns string, count, limit int) *regexp.Regexp {
	return regexp.MustCompile(fmt.Sprintf(`^namespace %s created %d reservations in the last hour; `+
		`the limit set by the administrator is %d per hour; try again after \d{4}-\d\d-\d\d \d\d:\d\d UTC$`, regexp.QuoteMeta(ns), count, limit))
}

// TestCreationLimitRefusesThe31st: with the default limit of 30, the 31st
// creation within the hour is refused (Failed, OverCreationLimit) with the
// message, a Warning event and the metric; it holds nothing. A requeue
// changes nothing: no new event, no new count, the same message.
func TestCreationLimitRefusesThe31st(t *testing.T) {
	setCreationLimit(t, "30", 30)
	before := rejections(t, v1alpha1.ReasonOverCreationLimit)
	ns := newNamespace(t, true)
	var made []*v1alpha1.GPUReservation
	for i := range 31 {
		made = append(made, churnAssignment(t, ns, fmt.Sprintf("c-%02d", i)))
	}
	last := waitReason(t, made[30], v1alpha1.ReasonOverCreationLimit)
	msg := reservedMessage(last)
	if !refusalPattern(ns, 30, 30).MatchString(msg) {
		t.Errorf("refusal message = %q", msg)
	}
	for _, ga := range made[:30] {
		waitReason(t, ga, v1alpha1.ReasonUnknownPool)
	}
	waitForEvent(t, last, corev1.EventTypeWarning, eventRejected)
	if controllerutil.ContainsFinalizer(last, Finalizer) || last.Status.ClaimName != "" {
		t.Errorf("the refused reservation holds something: %s", describe(last))
	}
	eventually(t, waitTimeout, "the refusal counted once", func(context.Context) (bool, string) {
		got := rejections(t, v1alpha1.ReasonOverCreationLimit)
		return got == before+1, fmt.Sprint(got)
	})

	// Final: with no limit any more, a reconcile (an annotation changed)
	// would admit it, and refuse it UnknownPool, if it were judged again.
	setCreationLimit(t, "0", 0)
	annotate(t, last)
	keepsRefusal(t, last, msg)
	if n, err := eventCount(testCtx(t), last, corev1.EventTypeWarning, eventRejected); err != nil || n != 1 {
		t.Errorf("Rejected events after a requeue = %d (%v), want 1", n, err)
	}
	if got := rejections(t, v1alpha1.ReasonOverCreationLimit); got != before+1 {
		t.Errorf("refusals counted %v, want %v", got, before+1)
	}
}

// TestCreationLimitCreateDeleteLoop: deleting reservations does not lower
// the count, also when one is deleted before any reconcile; another
// namespace is not affected.
func TestCreationLimitCreateDeleteLoop(t *testing.T) {
	setCreationLimit(t, "3", 3)
	ns := newNamespace(t, true)
	for i := range 3 {
		ga := churnAssignment(t, ns, fmt.Sprint("loop-", i))
		if err := k8sClient.Delete(testCtx(t), ga); err != nil {
			t.Fatal(err)
		}
	}
	fourth := waitReason(t, churnAssignment(t, ns, "fourth"), v1alpha1.ReasonOverCreationLimit)
	if msg := reservedMessage(fourth); !refusalPattern(ns, 3, 3).MatchString(msg) {
		t.Errorf("refusal message = %q", msg)
	}
	other := newNamespace(t, true)
	waitReason(t, churnAssignment(t, other, "first"), v1alpha1.ReasonUnknownPool)
}

// TestCreationLimitWindowAndFinal: with a test window of 5 s, the first
// creation after the window passes; the refused one stays refused.
func TestCreationLimitWindowAndFinal(t *testing.T) {
	setCreationLimit(t, "3", 3)
	setCreationWindow(t, 5*time.Second)
	ns := newNamespace(t, true)
	for i := range 3 {
		churnAssignment(t, ns, fmt.Sprint("w-", i))
	}
	refused := waitReason(t, churnAssignment(t, ns, "w-3"), v1alpha1.ReasonOverCreationLimit)
	msg := reservedMessage(refused)
	time.Sleep(6 * time.Second)
	touchNamespace(t, ns)
	waitReason(t, churnAssignment(t, ns, "after"), v1alpha1.ReasonUnknownPool)
	again, err := getAssignment(testCtx(t), refused)
	if err != nil {
		t.Fatal(err)
	}
	if !hasCondition(again, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonOverCreationLimit) ||
		reservedMessage(again) != msg {
		t.Errorf("the refusal after the window: %s, want it kept", describe(again))
	}
}

// TestCreationLimitZeroAndChange: limit 0 refuses nothing and keeps
// counting; a lower limit applies to the next decision.
func TestCreationLimitZeroAndChange(t *testing.T) {
	setCreationLimit(t, "0", 0)
	ns := newNamespace(t, true)
	var made []*v1alpha1.GPUReservation
	for i := range 5 {
		made = append(made, churnAssignment(t, ns, fmt.Sprint("z-", i)))
	}
	for _, ga := range made {
		waitReason(t, ga, v1alpha1.ReasonUnknownPool)
	}
	setCreationLimit(t, "3", 3)
	next := waitReason(t, churnAssignment(t, ns, "z-5"), v1alpha1.ReasonOverCreationLimit)
	if msg := reservedMessage(next); !refusalPattern(ns, 5, 3).MatchString(msg) {
		t.Errorf("refusal message = %q", msg)
	}
}

// TestNeverReservedLeavesNoRecord (decision 32, rule a): a reservation that
// never held a GPU leaves no billing record: refused for the churn limit,
// refused for another reason, or Pending and deleted. A keeper run creates
// none for them either.
func TestNeverReservedLeavesNoRecord(t *testing.T) {
	store := crStore(t)
	setCreationLimit(t, "1", 1)
	ns := newNamespace(t, true)
	pending := createAssignment(t, ns, "pending", time.Hour)
	waitForAssignment(t, pending, "phase Pending", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && controllerutil.ContainsFinalizer(g, Finalizer)
	})
	churned := waitReason(t, churnAssignment(t, ns, "churned"), v1alpha1.ReasonOverCreationLimit)
	unoffered := waitReason(t, churnAssignment(t, newNamespace(t, true), "unoffered"), v1alpha1.ReasonUnknownPool)
	for _, ga := range []*v1alpha1.GPUReservation{pending, churned, unoffered} {
		if err := k8sClient.Delete(testCtx(t), ga); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		eventually(t, waitTimeout, ga.Name+" gone", func(ctx context.Context) (bool, string) {
			_, err := getAssignment(ctx, ga)
			return apierrors.IsNotFound(err), fmt.Sprint(err)
		})
	}
	(&billingKeeper{r: testReconciler, now: time.Now}).run(testCtx(t))
	for _, ga := range []*v1alpha1.GPUReservation{pending, churned, unoffered} {
		if _, found, err := store.Get(testCtx(t), ga.UID); err != nil || found {
			t.Errorf("%s: a billing record (found %v, err %v), want none", ga.Name, found, err)
		}
	}
}
