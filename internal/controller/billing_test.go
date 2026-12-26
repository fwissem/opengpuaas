package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Envtest tests of the billing record (decision 16): the controller writes
// each reservation's GPUUsageRecord from the times stored on it, closes it
// before the finalizer goes, and its keeper retires and closes records.

// faultyStore fails every Put while failPuts is set, every Get while
// failGets is: a store outage.
type faultyStore struct {
	billing.Store
	failPuts, failGets atomic.Bool
}

func (s *faultyStore) Put(ctx context.Context, r billing.Record) (billing.Record, error) {
	if s.failPuts.Load() {
		return billing.Record{}, errors.New("injected store failure")
	}
	return s.Store.Put(ctx, r)
}

func (s *faultyStore) Get(ctx context.Context, uid types.UID) (billing.Record, bool, error) {
	if s.failGets.Load() {
		return billing.Record{}, false, errors.New("injected store failure")
	}
	return s.Store.Get(ctx, uid)
}

// crStore is the store of the controller under test (the GPUUsageRecords of
// the application namespace), once its ledger is rebuilt.
func crStore(t *testing.T) billing.Store {
	t.Helper()
	eventually(t, waitTimeout, "billing ledger rebuilt", func(context.Context) (bool, string) {
		be := testReconciler.backend()
		return be != nil && be.ledger.Ready(), "not ready"
	})
	return testReconciler.backend().store
}

// useBillingStore makes the controller under test write its records to
// store, with a ledger rebuilt from it, until the test ends.
func useBillingStore(t *testing.T, store billing.Store) {
	t.Helper()
	crStore(t)
	ledger := useUnreadyStore(t, store)
	if err := ledger.Rebuild(testCtx(t), store, time.Now()); err != nil {
		t.Fatal(err)
	}
}

// useUnreadyStore is useBillingStore with a ledger not rebuilt yet, as at an
// election, until the test rebuilds the ledger it returns.
func useUnreadyStore(t *testing.T, store billing.Store) *billing.Ledger {
	t.Helper()
	return useBackend(t, &billingBackend{store: store, ledger: &billing.Ledger{}})
}

// useBackend makes be the billing backend of the controller under test until
// the test ends, and returns its ledger.
func useBackend(t *testing.T, be *billingBackend) *billing.Ledger {
	t.Helper()
	crStore(t)
	r := testReconciler
	prev := r.billing.Load()
	r.billing.Store(be)
	t.Cleanup(func() { r.billing.Store(prev) })
	return be.ledger
}

// useGraceStore makes the controller write to store, with a ledger rebuilt
// from it and a release deadline of grace past the deletion.
func useGraceStore(t *testing.T, store billing.Store, grace time.Duration) {
	t.Helper()
	ledger := useBackend(t, &billingBackend{store: store, ledger: &billing.Ledger{}, grace: grace})
	if err := ledger.Rebuild(testCtx(t), store, time.Now()); err != nil {
		t.Fatal(err)
	}
}

// nextSecond waits past the current second: stored times have a second's
// precision, and a change in the second an interval opened changes it in
// place instead of splitting it.
func nextSecond() { time.Sleep(1100 * time.Millisecond) }

// billingStores runs a test with the in-memory store and with the
// GPUUsageRecord store; each gets the store the controller writes to.
var billingStores = []struct {
	name  string
	store func(t *testing.T) billing.Store
}{
	{"memory", func(t *testing.T) billing.Store {
		m := &billing.Memory{}
		useBillingStore(t, m)
		return m
	}},
	{"crstore", crStore},
}

// forEachStore runs test once per store of billingStores, as a subtest.
func forEachStore(t *testing.T, test func(t *testing.T, store billing.Store)) {
	t.Helper()
	for _, tc := range billingStores {
		t.Run(tc.name, func(t *testing.T) { test(t, tc.store(t)) })
	}
}

// waitForRecord waits until check accepts the stored record of ga.
func waitForRecord(t *testing.T, store billing.Store, ga *v1alpha1.GPUReservation, what string, check func(billing.Record) bool) billing.Record {
	t.Helper()
	var got billing.Record
	eventually(t, waitTimeout, what, func(ctx context.Context) (bool, string) {
		r, found, err := store.Get(ctx, ga.UID)
		if err != nil || !found {
			return false, fmt.Sprintf("found %v, err %v", found, err)
		}
		got = r
		return check(r), fmt.Sprintf("%+v", r)
	})
	return got
}

// transition is the stored LastTransitionTime of a condition of ga.
func transition(t *testing.T, ga *v1alpha1.GPUReservation, condType string) time.Time {
	t.Helper()
	c := meta.FindStatusCondition(ga.Status.Conditions, condType)
	if c == nil {
		t.Fatalf("no condition %s: %s", condType, describe(ga))
	}
	return c.LastTransitionTime.UTC()
}

func intervals(n int, open bool) func(billing.Record) bool {
	return func(r billing.Record) bool {
		return len(r.Intervals) == n && r.Intervals[n-1].Open() == open
	}
}

// TestBillingReservedThenDeleted: a reservation reserved then deleted has
// one interval, from the stored Reserved=True time to the stored
// WaitingForClaimDeletion time, published before the claim is released;
// its record outlives it with the end reason Deleted.
func TestBillingReservedThenDeleted(t *testing.T) {
	for _, tc := range billingStores {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.store(t)
			ns := newNamespace(t, true)
			ga := reserve(t, createAssignment(t, ns, "billed", time.Hour))
			start := transition(t, ga, v1alpha1.ConditionReserved)
			rec := waitForRecord(t, store, ga, "one open interval", intervals(1, true))
			iv := rec.Intervals[0]
			if !iv.Start.Equal(start) || iv.Team != ns || iv.Level != testLevel || iv.Kind != v1alpha1.KindTimed || iv.Organisation != "" {
				t.Errorf("open interval %+v, want from %s for team %s", iv, start, ns)
			}
			if rec.Namespace != ns || rec.Name != ga.Name || rec.Pool != testDeviceClass || rec.Memory != 20<<30 || rec.Cards != 0 ||
				rec.QuotaTeam != ns || rec.Model != testModelA || !rec.Created.Equal(ga.CreationTimestamp.Time) {
				t.Errorf("record %+v", rec)
			}
			var claim resourcev1.ResourceClaim
			if err := k8sClient.Get(testCtx(t), client.ObjectKey{Namespace: ns, Name: ClaimName(ga.Name)}, &claim); err != nil ||
				!iv.ClaimCreated.Equal(claim.CreationTimestamp.Time) {
				t.Errorf("claim created %s in the record, %s in the cluster (err %v)", iv.ClaimCreated, claim.CreationTimestamp, err)
			}

			updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, testHoldFinalizer) })
			if err := k8sClient.Delete(testCtx(t), ga); err != nil {
				t.Fatalf("delete: %v", err)
			}
			held := waitForAssignment(t, ga, "the release published", func(g *v1alpha1.GPUReservation) bool {
				return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion)
			})
			end := transition(t, held, v1alpha1.ConditionReserved)
			updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.RemoveFinalizer(c, testHoldFinalizer) })
			waitForAssignmentGone(t, ga)

			rec = waitForRecord(t, store, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
			if len(rec.Intervals) != 1 || !rec.Intervals[0].Start.Equal(start) || !rec.Intervals[0].End.Equal(end) ||
				rec.Intervals[0].CloseReason != v1alpha1.UsageCloseReleased || rec.EndReason != v1alpha1.UsageEndDeleted {
				t.Errorf("ended record %+v, want one interval [%s, %s) Released, end reason Deleted", rec, start, end)
			}
		})
	}
}

func waitForAssignmentGone(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	eventually(t, waitTimeout, "assignment gone", func(ctx context.Context) (bool, string) {
		_, err := getAssignment(ctx, ga)
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
}

// TestBillingStoreFailsAtRelease: the store fails the close after the claim
// is released. The finalizer stays; once the store recovers the close
// carries the stored end, not the time of the retry.
func TestBillingStoreFailsAtRelease(t *testing.T) {
	for _, tc := range billingStores {
		t.Run(tc.name, func(t *testing.T) {
			faulty := &faultyStore{Store: tc.store(t)}
			useBillingStore(t, faulty)
			ga := reserve(t, createAssignment(t, newNamespace(t, true), "crash", time.Hour))
			waitForRecord(t, faulty, ga, "one open interval", intervals(1, true))

			faulty.failPuts.Store(true)
			if err := k8sClient.Delete(testCtx(t), ga); err != nil {
				t.Fatalf("delete: %v", err)
			}
			eventually(t, waitTimeout, "claim released", func(ctx context.Context) (bool, string) {
				_, err := getClaim(ctx, ga)
				return apierrors.IsNotFound(err), fmt.Sprint(err)
			})
			held := waitForAssignment(t, ga, "kept by its finalizer", func(g *v1alpha1.GPUReservation) bool {
				return controllerutil.ContainsFinalizer(g, Finalizer) &&
					hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion)
			})
			end := transition(t, held, v1alpha1.ConditionReserved)
			time.Sleep(2 * time.Second) // a close at the retry would now be later than the stored end
			if g, err := getAssignment(testCtx(t), ga); err != nil || !controllerutil.ContainsFinalizer(g, Finalizer) {
				t.Fatalf("the reservation went while its record could not be closed: %v", err)
			}

			faulty.failPuts.Store(false)
			waitForAssignmentGone(t, ga)
			rec := waitForRecord(t, faulty, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
			if len(rec.Intervals) != 1 || !rec.Intervals[0].End.Equal(end) {
				t.Errorf("record %+v, want its one interval closed at the stored end %s", rec, end)
			}
		})
	}
}

// TestBillingLedgerNotReady: a ledger that is never rebuilt (a large store,
// a rebuild that keeps failing) holds nothing: the reconciles read the
// record by name, so the hold is recorded from its stored start and the
// release goes through.
func TestBillingLedgerNotReady(t *testing.T) {
	for _, tc := range billingStores {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.store(t)
			useUnreadyStore(t, store)
			ga := reserve(t, createAssignment(t, newNamespace(t, true), "unready", time.Hour))
			start := transition(t, ga, v1alpha1.ConditionReserved)
			waitForRecord(t, store, ga, "one open interval while the ledger is not ready", intervals(1, true))
			nextSecond() // the end falls after the start
			if err := k8sClient.Delete(testCtx(t), ga); err != nil {
				t.Fatalf("delete: %v", err)
			}
			waitForAssignmentGone(t, ga)
			rec := waitForRecord(t, store, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
			if len(rec.Intervals) != 1 || !rec.Intervals[0].Start.Equal(start) || !rec.Intervals[0].End.After(start) ||
				rec.EndReason != v1alpha1.UsageEndDeleted {
				t.Errorf("record %+v, want one interval from the stored start %s, ended Deleted", rec, start)
			}
		})
	}
}

// holdAssignment adds the test's finalizer to ga, so that it stays once the
// controller lets it go and its last status can be read; let removes it.
// let is safe while the controller still holds its own finalizer: once the
// test's is gone it writes nothing, and an object deleted between the read
// and the write (the controller removed the last finalizer) has nothing left
// to let go.
func holdAssignment(t *testing.T, ga *v1alpha1.GPUReservation) (let func()) {
	t.Helper()
	update := func(mutate func(*v1alpha1.GPUReservation) bool) {
		ctx := testCtx(t)
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			cur, err := getAssignment(ctx, ga)
			if apierrors.IsNotFound(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if !mutate(cur) {
				return nil
			}
			return client.IgnoreNotFound(adminClient.Update(ctx, cur))
		})
		if err != nil {
			t.Fatalf("update the finalizers of %s: %v", ga.Name, err)
		}
	}
	update(func(g *v1alpha1.GPUReservation) bool { return controllerutil.AddFinalizer(g, testHoldFinalizer) })
	let = func() {
		update(func(g *v1alpha1.GPUReservation) bool { return controllerutil.RemoveFinalizer(g, testHoldFinalizer) })
	}
	t.Cleanup(let)
	return let
}

// waitForReleased waits until the controller removed its finalizer from ga,
// held by holdAssignment, and returns ga as it left it.
func waitForReleased(t *testing.T, ga *v1alpha1.GPUReservation) *v1alpha1.GPUReservation {
	t.Helper()
	return waitForAssignment(t, ga, "released by the controller", func(g *v1alpha1.GPUReservation) bool {
		return !controllerutil.ContainsFinalizer(g, Finalizer)
	})
}

// createSeen records, for each record created, whether its reservation was
// still stored as Reserved=True at that moment.
type createSeen struct {
	billing.Store
	mu       sync.Mutex
	reserved map[types.UID]bool
}

func (s *createSeen) Put(ctx context.Context, r billing.Record) (billing.Record, error) {
	if r.Version == "" {
		var ga v1alpha1.GPUReservation
		err := adminClient.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: r.Name}, &ga)
		s.mu.Lock()
		s.reserved[r.UID] = err == nil && meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionReserved)
		s.mu.Unlock()
	}
	return s.Store.Put(ctx, r)
}

// TestBillingHoldNeverRecordedBeforeRelease: the store fails during the
// whole hold, so no reconcile opens the record. The release waits (within
// its grace) and publishes no end; once the store recovers it opens the
// record at the stored start, then publishes: the record is written before
// the end, and no hold is lost.
func TestBillingHoldNeverRecordedBeforeRelease(t *testing.T) {
	seen := &createSeen{Store: &billing.Memory{}, reserved: map[types.UID]bool{}}
	faulty := &faultyStore{Store: seen}
	faulty.failPuts.Store(true)
	useGraceStore(t, faulty, time.Hour)
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "unrecorded", time.Hour))
	start := transition(t, ga, v1alpha1.ConditionReserved)
	if err := k8sClient.Delete(testCtx(t), ga); err != nil {
		t.Fatalf("delete: %v", err)
	}
	time.Sleep(2 * time.Second)
	held, err := getAssignment(testCtx(t), ga)
	if err != nil || !meta.IsStatusConditionTrue(held.Status.Conditions, v1alpha1.ConditionReserved) {
		t.Fatalf("the end was published while the record could not be written: %v %s", err, describe(held))
	}
	if _, err := getClaim(testCtx(t), ga); err != nil {
		t.Fatalf("the claim was released while the record could not be written: %v", err)
	}

	faulty.failPuts.Store(false)
	poke(t, ga) // a reconcile now, not at the next requeue
	waitForAssignmentGone(t, ga)
	rec := waitForRecord(t, faulty, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
	if len(rec.Intervals) != 1 || !rec.Intervals[0].Start.Equal(start) || !rec.Intervals[0].End.After(start) ||
		rec.EndReason != v1alpha1.UsageEndDeleted {
		t.Errorf("record %+v, want one interval from the stored start %s, ended Deleted", rec, start)
	}
	seen.mu.Lock()
	reserved, created := seen.reserved[ga.UID]
	seen.mu.Unlock()
	if !created || !reserved {
		t.Errorf("the record was created (%v) after the end was published (Reserved True then: %v)", created, reserved)
	}
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventBillingHoldNotRecorded); n != 0 {
		t.Errorf("%d %s events for a recorded hold", n, eventBillingHoldNotRecorded)
	}
}

// TestBillingStoreUnwritableReleasesAfterGrace: a store that refuses every
// write never holds a GPU past the grace: the end is published once the
// grace past the deletion is over, the claim is released, the reservation
// goes, and one BillingHoldNotRecorded Warning, the counter and the
// unwritable gauge say so.
func TestBillingStoreUnwritableReleasesAfterGrace(t *testing.T) {
	const grace = 3 * time.Second
	faulty := &faultyStore{Store: &billing.Memory{}}
	faulty.failPuts.Store(true)
	useGraceStore(t, faulty, grace)
	before := counterValue(t, billingHoldNotRecorded, holdStoreUnwritable)
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "unwritable", time.Hour))
	let := holdAssignment(t, ga)
	if err := k8sClient.Delete(testCtx(t), ga); err != nil {
		t.Fatalf("delete: %v", err)
	}
	released := waitForReleased(t, ga)
	if !hasCondition(released, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion) {
		t.Fatalf("released without a published end: %s", describe(released))
	}
	end := transition(t, released, v1alpha1.ConditionReserved)
	if earliest := released.DeletionTimestamp.Add(grace); end.Before(earliest.Truncate(time.Second)) {
		t.Errorf("the end was published at %s, before the grace past the deletion %s", end, earliest)
	}
	let()
	waitForAssignmentGone(t, ga)
	if _, err := getClaim(testCtx(t), ga); !apierrors.IsNotFound(err) {
		t.Errorf("the claim is still there: %v", err)
	}
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventBillingHoldNotRecorded); n != 1 {
		t.Errorf("%d %s events, want one", n, eventBillingHoldNotRecorded)
	}
	if d := counterValue(t, billingHoldNotRecorded, holdStoreUnwritable) - before; d != 1 {
		t.Errorf("%s{reason=%s} grew by %v, want 1", metricBillingHoldNotRecorded, holdStoreUnwritable, d)
	}
	if v, ok := gaugeValue(t, metricBillingStoreUnwritable); !ok || v != 1 {
		t.Errorf("%s = %v (served %v), want 1", metricBillingStoreUnwritable, v, ok)
	}
	if _, found, _ := faulty.Get(testCtx(t), ga.UID); found {
		t.Error("a record was written by a store that refuses writes")
	}
}

// TestBillingKeysUnknownAtRelease: the team keys are not read when the
// release comes (a start, a leader change): the release waits instead of
// losing the hold, and records it from the stored start once they are.
func TestBillingKeysUnknownAtRelease(t *testing.T) {
	faulty := &faultyStore{Store: &billing.Memory{}}
	faulty.failPuts.Store(true) // no reconcile records the hold
	useGraceStore(t, faulty, time.Hour)
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "keys-unknown", time.Hour))
	start := transition(t, ga, v1alpha1.ConditionReserved)

	// The keys are forgotten; no read of the parameters puts them back
	// meanwhile (readMu serialises the reads).
	tp := testReconciler.teamPublisher
	tp.readMu.Lock()
	saved := tp.settings.Load()
	tp.settings.Store(nil)
	keysRead := sync.OnceFunc(func() {
		tp.settings.Store(saved)
		tp.readMu.Unlock()
	})
	t.Cleanup(keysRead)
	if err := k8sClient.Delete(testCtx(t), ga); err != nil {
		t.Fatalf("delete: %v", err)
	}
	// A reconcile that read the keys before they were forgotten may still be
	// on its way to the store: were puts back before it ends, it would record
	// the hold and the release would rightly go on. The deletion raises the
	// generation, so a status of that generation is from a reconcile that
	// started after it, and a reservation is never reconciled twice at once:
	// every reconcile that knew the keys has ended by then.
	waitForAssignment(t, ga, "a status written after the deletion", func(g *v1alpha1.GPUReservation) bool {
		return g.DeletionTimestamp != nil && g.Status.ObservedGeneration == g.Generation
	})
	faulty.failPuts.Store(false)
	poke(t, ga) // the release is asked again, with a store that takes the record
	time.Sleep(2 * time.Second)
	held, err := getAssignment(testCtx(t), ga)
	if err != nil || !meta.IsStatusConditionTrue(held.Status.Conditions, v1alpha1.ConditionReserved) {
		t.Fatalf("the end was published while the keys were unknown: %v %s", err, describe(held))
	}

	keysRead()
	poke(t, ga)
	waitForAssignmentGone(t, ga)
	rec := waitForRecord(t, faulty, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
	if len(rec.Intervals) != 1 || !rec.Intervals[0].Start.Equal(start) {
		t.Errorf("record %+v, want one interval from the stored start %s", rec, start)
	}
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventBillingHoldNotRecorded); n != 0 {
		t.Errorf("%d %s events for a recorded hold", n, eventBillingHoldNotRecorded)
	}
}

// TestBillingNoTeamAtRelease: a hold that cannot be recorded (its namespace
// lost its team before the record opened) is released at once, with one
// BillingHoldNotRecorded Warning and the no_team counter.
func TestBillingNoTeamAtRelease(t *testing.T) {
	faulty := &faultyStore{Store: &billing.Memory{}}
	faulty.failPuts.Store(true)
	useGraceStore(t, faulty, time.Hour) // a wait would show as a timeout
	before := counterValue(t, billingHoldNotRecorded, holdNoTeam)
	ns := newNamespace(t, true)
	ga := reserve(t, createAssignment(t, ns, "no-team", time.Hour))
	labelNamespace(t, ns, map[string]string{testLevelLabel: testLevel})
	// A reconcile that read the namespace with its team before the label
	// went may still be on its way to the store: were puts back before it
	// ends, it would open the record with that team. TeamAccess=False is
	// written by a reconcile that read the namespace without it, and a
	// reservation is never reconciled twice at once: every reconcile that
	// saw the team has ended by then.
	waitForAssignment(t, ga, "TeamAccess=False after the label went", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionTeamAccess, metav1.ConditionFalse, v1alpha1.ReasonNoTeamLabel)
	})
	faulty.failPuts.Store(false)
	if err := k8sClient.Delete(testCtx(t), ga); err != nil {
		t.Fatalf("delete: %v", err)
	}
	waitForAssignmentGone(t, ga)
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventBillingHoldNotRecorded); n != 1 {
		t.Errorf("%d %s events, want one", n, eventBillingHoldNotRecorded)
	}
	if d := counterValue(t, billingHoldNotRecorded, holdNoTeam) - before; d != 1 {
		t.Errorf("%s{reason=%s} grew by %v, want 1", metricBillingHoldNotRecorded, holdNoTeam, d)
	}
	if rec, found, _ := faulty.Get(testCtx(t), ga.UID); found {
		t.Errorf("a record was written for a hold without a team: %+v", rec)
	}
}

// TestBillingClaimGoneWhileReserved: the claim is deleted behind the
// controller while the release waits for a consumer (Reserved still True):
// the release publishes the end, then closes the record at that stored time.
func TestBillingClaimGoneWhileReserved(t *testing.T) {
	forEachStore(t, func(t *testing.T, store billing.Store) {
		ga := reserve(t, createAssignment(t, newNamespace(t, true), "claim-gone", time.Hour))
		start := transition(t, ga, v1alpha1.ConditionReserved)
		waitForRecord(t, store, ga, "one open interval", intervals(1, true))
		entry := livePodEntry(t, ga, "user-pod")
		updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
			c.Status.ReservedFor = append(c.Status.ReservedFor, entry)
		})
		waitForAssignment(t, ga, "the consumer listed", func(g *v1alpha1.GPUReservation) bool { return len(g.Status.Consumers) == 1 })
		let := holdAssignment(t, ga)
		if err := k8sClient.Delete(testCtx(t), ga); err != nil {
			t.Fatalf("delete: %v", err)
		}
		waitForAssignment(t, ga, "waiting for the consumer, still Reserved", func(g *v1alpha1.GPUReservation) bool {
			return hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse) &&
				meta.IsStatusConditionTrue(g.Status.Conditions, v1alpha1.ConditionReserved)
		})

		claim, err := getClaim(testCtx(t), ga)
		if err != nil {
			t.Fatal(err)
		}
		// As the resource-claim controller, which the claim fence admits.
		if err := k8sClient.Delete(testCtx(t), claim); err != nil {
			t.Fatalf("delete the claim: %v", err)
		}
		released := waitForReleased(t, ga)
		if !hasCondition(released, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion) {
			t.Fatalf("released without a published end: %s", describe(released))
		}
		end := transition(t, released, v1alpha1.ConditionReserved)
		let()
		waitForAssignmentGone(t, ga)
		rec := waitForRecord(t, store, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
		if len(rec.Intervals) != 1 || !rec.Intervals[0].Start.Equal(start) || !rec.Intervals[0].End.Equal(end) ||
			rec.Intervals[0].CloseReason != v1alpha1.UsageCloseReleased {
			t.Errorf("record %+v, want one interval [%s, %s) Released", rec, start, end)
		}
	})
}

// setStoredCondition writes a condition of ga's status as stored, as
// another writer would.
func setStoredCondition(t *testing.T, ga *v1alpha1.GPUReservation, c metav1.Condition) {
	t.Helper()
	ctx := testCtx(t)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur, err := getAssignment(ctx, ga)
		if err != nil {
			return err
		}
		meta.SetStatusCondition(&cur.Status.Conditions, c)
		return k8sClient.Status().Update(ctx, cur)
	})
	if err != nil {
		t.Fatalf("write condition %s: %v", c.Type, err)
	}
}

// TestBillingConsumerAfterPublishedRelease: pods that take the claim after
// the end of the hold was published turn Reserved back to True; the hold is
// billed until the release that follows, not up to the first published end.
func TestBillingConsumerAfterPublishedRelease(t *testing.T) {
	for _, tc := range billingStores {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.store(t)
			ga := reserve(t, createAssignment(t, newNamespace(t, true), "late-pod", time.Hour))
			start := transition(t, ga, v1alpha1.ConditionReserved)
			waitForRecord(t, store, ga, "one open interval", intervals(1, true))
			entry := livePodEntry(t, ga, "user-pod")
			uid := entry.UID
			updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
				c.Status.ReservedFor = append(c.Status.ReservedFor, entry)
			})
			waitForAssignment(t, ga, "the consumer listed", func(g *v1alpha1.GPUReservation) bool { return len(g.Status.Consumers) == 1 })
			if err := k8sClient.Delete(testCtx(t), ga); err != nil {
				t.Fatalf("delete: %v", err)
			}
			waitForAssignment(t, ga, "waiting for the consumer", func(g *v1alpha1.GPUReservation) bool {
				return hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse)
			})

			// The end as a release published it before the pod took the claim.
			nextSecond()
			setStoredCondition(t, ga, metav1.Condition{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse,
				Reason: v1alpha1.ReasonWaitingForClaimDeletion, Message: "claim is being released"})
			published := time.Now().UTC().Truncate(time.Second)
			waitForAssignment(t, ga, "Reserved True again while the pod holds the claim", func(g *v1alpha1.GPUReservation) bool {
				return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonClaimInUse)
			})

			nextSecond()
			removeEntry(t, ga, uid)
			waitForAssignmentGone(t, ga)
			rec := waitForRecord(t, store, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
			last := rec.Intervals[len(rec.Intervals)-1]
			if !rec.Intervals[0].Start.Equal(start) || !last.End.After(published) {
				t.Errorf("record %+v, want the hold from %s billed past the first published end %s", rec, start, published)
			}
		})
	}
}

// TestCRStoreReadsItsNamespaceOnly: a record in another namespace (forged,
// or written by a cluster administrator) is never read.
func TestCRStoreReadsItsNamespaceOnly(t *testing.T) {
	ctx := testCtx(t)
	store := &billing.CRStore{Reader: adminClient, Writer: adminClient, Namespace: "opengpuaas"}
	forged := recordIn("default", "6a1c0f3e-0d6e-4f7a-9b1e-2f3a4b5c6d7e")
	forged.Spec.Reservation.UID = types.UID(forged.Name)
	createRecord(t, ctx, forged)
	if _, found, err := store.Get(ctx, types.UID(forged.Name)); err != nil || found {
		t.Errorf("Get of a record in another namespace: found %v, err %v", found, err)
	}
	all, err := store.List(ctx, billing.Query{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range all {
		if r.UID == types.UID(forged.Name) {
			t.Errorf("List returned the record of another namespace: %+v", r)
		}
	}
}

// TestBillingRecordDeletedByAdmin: a record a cluster administrator deleted
// holds no finalizer: the reservation still goes, and the hold it lost is
// told by one BillingHoldNotRecorded Warning (record_deleted).
func TestBillingRecordDeletedByAdmin(t *testing.T) {
	store := crStore(t)
	before := counterValue(t, billingHoldNotRecorded, holdRecordDeleted)
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "unrecorded", time.Hour))
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))
	rec := &v1alpha1.GPUUsageRecord{ObjectMeta: metav1.ObjectMeta{Namespace: "opengpuaas", Name: string(ga.UID)}}
	if err := adminClient.Delete(testCtx(t), rec); err != nil {
		t.Fatalf("delete the record: %v", err)
	}
	if err := k8sClient.Delete(testCtx(t), ga); err != nil {
		t.Fatalf("delete: %v", err)
	}
	waitForAssignmentGone(t, ga)
	waitForEvent(t, ga, corev1.EventTypeWarning, eventBillingHoldNotRecorded)
	time.Sleep(time.Second) // a second event would be recorded by now
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventBillingHoldNotRecorded); n != 1 {
		t.Errorf("%d %s events, want one", n, eventBillingHoldNotRecorded)
	}
	if d := counterValue(t, billingHoldNotRecorded, holdRecordDeleted) - before; d != 1 {
		t.Errorf("%s{reason=%s} grew by %v, want 1", metricBillingHoldNotRecorded, holdRecordDeleted, d)
	}
}

// TestBillingFaultDoesNotStopExpiry: a store that refuses every write, or
// one that cannot be read while the ledger is not rebuilt, never stops an
// expired reservation from being deleted and its GPU released (after the
// grace, with a BillingHoldNotRecorded Warning).
func TestBillingFaultDoesNotStopExpiry(t *testing.T) {
	testReconciler.setExpiryGrace(0)
	t.Cleanup(func() { testReconciler.setExpiryGrace(DefaultExpiryGrace) })
	for _, tc := range []struct {
		name  string
		fail  func(*faultyStore)
		ready bool
	}{
		{"writes refused", func(s *faultyStore) { s.failPuts.Store(true) }, true},
		{"reads refused, ledger not ready", func(s *faultyStore) { s.failGets.Store(true) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faulty := &faultyStore{Store: &billing.Memory{}}
			tc.fail(faulty)
			const duration, grace = 5 * time.Second, 3 * time.Second
			ledger := useBackend(t, &billingBackend{store: faulty, ledger: &billing.Ledger{}, grace: grace})
			if tc.ready {
				if err := ledger.Rebuild(testCtx(t), faulty, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			ga := createAssignment(t, newNamespace(t, true), "expires", duration)
			let := holdAssignment(t, ga) // its deletion time stays readable
			pod := waitForPod(t, ga)
			allocate(t, ga, pod)
			waitForPodGone(t, ga)
			removeEntry(t, ga, pod.UID)
			var released time.Time
			var deleting *v1alpha1.GPUReservation
			eventually(t, waitTimeout+duration+grace, "deleted at its expiry and its claim released", func(ctx context.Context) (bool, string) {
				_, cerr := getClaim(ctx, ga)
				g, gerr := getAssignment(ctx, ga)
				if gerr == nil && !g.DeletionTimestamp.IsZero() && apierrors.IsNotFound(cerr) {
					released, deleting = time.Now(), g
					return true, ""
				}
				return false, fmt.Sprintf("claim: %v, reservation: %v", cerr, gerr)
			})
			// Released within the grace past its deletion (and stop date),
			// with a margin for the polls: never at the workqueue's backoff.
			at := deleting.DeletionTimestamp.Time
			if d := deleting.Status.DeleteAfter; d != nil && d.After(at) {
				at = d.Time
			}
			if latest := at.Add(grace + 6*time.Second); released.After(latest) {
				t.Errorf("claim released at %s, later than the grace past the deletion allows (%s)", released, latest)
			}
			waitForEvent(t, ga, corev1.EventTypeNormal, eventDeletedAfterExpiry)
			waitForEvent(t, ga, corev1.EventTypeWarning, eventBillingHoldNotRecorded)
			// The close needs the store: once it answers, the reservation goes.
			faulty.failPuts.Store(false)
			faulty.failGets.Store(false)
			waitForReleased(t, ga)
			let()
			waitForAssignmentGone(t, ga)
		})
	}
}

// TestBillingRestart: a new manager (a restart or a new leader) rebuilds the
// ledger from the store, equal to the record, and writes nothing.
func TestBillingRestart(t *testing.T) {
	store := crStore(t)
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "restart", time.Hour))
	before := waitForRecord(t, store, ga, "one open interval", intervals(1, true))

	restartManager(t)
	store = crStore(t)
	// A reconcile of the reservation under the new manager, seen in its
	// status: an extension it applies (the bill call follows the write).
	patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"duration":"2h"}}`))
	if err := k8sClient.Patch(testCtx(t), ga.DeepCopy(), patch); err != nil {
		t.Fatalf("extend: %v", err)
	}
	waitForAssignment(t, ga, "the extension applied by the new manager", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ObservedGeneration == g.Generation && g.Status.ExpiresAt != nil &&
			g.Status.ExpiresAt.Time.Equal(heldDurationAnchor(t, ga).Add(2*time.Hour))
	})
	after, _, err := store.Get(testCtx(t), ga.UID)
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Errorf("record after the restart %+v (err %v), want unchanged %+v", after, err, before)
	}
	if got, found := testReconciler.backend().ledger.Get(ga.UID); !found || !reflect.DeepEqual(got, after) {
		t.Errorf("rebuilt ledger %+v (found %v), want the stored record %+v", got, found, after)
	}
}

// TestBillingTeamMove: a namespace relabelled to another team splits the
// record between the patch and the next reconcile; the quota team stays.
func TestBillingTeamMove(t *testing.T) {
	for _, tc := range billingStores {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.store(t)
			ns := newNamespace(t, true)
			ga := reserve(t, createAssignment(t, ns, "moved", time.Hour))
			waitForRecord(t, store, ga, "one open interval", intervals(1, true))

			other := "moved-" + randomSuffix(t)
			nextSecond()
			patched := time.Now().UTC().Truncate(time.Second)
			labelNamespace(t, ns, map[string]string{testTeamLabel: other, testLevelLabel: testLevel})
			rec := waitForRecord(t, store, ga, "two intervals, the second open", intervals(2, true))
			split := rec.Intervals[1].Start
			if split.Before(patched) || split.After(time.Now()) {
				t.Errorf("split at %s, want between the patch %s and now", split, patched)
			}
			first, second := rec.Intervals[0], rec.Intervals[1]
			if !first.End.Equal(split) || first.CloseReason != v1alpha1.UsageCloseTeamChanged || first.Team != ns || second.Team != other {
				t.Errorf("intervals %+v", rec.Intervals)
			}
			if rec.QuotaTeam != ns {
				t.Errorf("quota team %q, want %q", rec.QuotaTeam, ns)
			}
		})
	}
}

// setPricing writes pool's spec.pricing as a cluster administrator; at the
// end of the test the pricing and the applied pricing are removed.
func setPricing(t *testing.T, pool string, entries ...v1alpha1.PriceWeight) {
	t.Helper()
	updatePool(t, pool, func(p *v1alpha1.GPUPool) { p.Spec.Pricing = entries })
	t.Cleanup(func() {
		updatePool(t, pool, func(p *v1alpha1.GPUPool) { p.Spec.Pricing = nil })
		eventually(t, waitTimeout, "applied pricing removed", func(ctx context.Context) (bool, string) {
			var p v1alpha1.GPUPool
			if err := adminClient.Get(ctx, client.ObjectKey{Name: pool}, &p); err != nil {
				return false, err.Error()
			}
			if len(p.Status.AppliedPricing) == 0 && meta.FindStatusCondition(p.Status.Conditions, v1alpha1.PoolConditionPricingApplied) == nil {
				return true, ""
			}
			p.Status.AppliedPricing = nil
			meta.RemoveStatusCondition(&p.Status.Conditions, v1alpha1.PoolConditionPricingApplied)
			err := adminClient.Status().Update(ctx, &p)
			return false, fmt.Sprintf("cleared: %v", err)
		})
	})
}

func updatePool(t *testing.T, pool string, mutate func(*v1alpha1.GPUPool)) {
	t.Helper()
	ctx := testCtx(t)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var p v1alpha1.GPUPool
		if err := adminClient.Get(ctx, client.ObjectKey{Name: pool}, &p); err != nil {
			return err
		}
		mutate(&p)
		return adminClient.Update(ctx, &p)
	})
	if err != nil {
		t.Fatalf("update GPUPool %s: %v", pool, err)
	}
}

func waitForPool(t *testing.T, pool, what string, check func(*v1alpha1.GPUPool) bool) *v1alpha1.GPUPool {
	t.Helper()
	var got v1alpha1.GPUPool
	eventually(t, waitTimeout, what, func(ctx context.Context) (bool, string) {
		if err := adminClient.Get(ctx, client.ObjectKey{Name: pool}, &got); err != nil {
			return false, err.Error()
		}
		return check(&got), fmt.Sprintf("%+v", got.Status)
	})
	return &got
}

// TestBillingPricing: a backdated weight applies from its first sighting
// and the hours before keep the old weight; an applied weight edited in the
// spec is ignored with PricingApplied False; a weight dated in the future
// splits exactly at its date.
func TestBillingPricing(t *testing.T) { forEachStore(t, billingPricing) }

func billingPricing(t *testing.T, store billing.Store) {
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "priced", time.Hour))
	start := transition(t, ga, v1alpha1.ConditionReserved)
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))

	nextSecond()
	backdated := v1alpha1.PriceWeight{From: metav1.NewTime(start.Add(-time.Hour)), CostPerGBHour: "0.5"}
	setPricing(t, testDeviceClass, backdated)
	pool := waitForPool(t, testDeviceClass, "the backdated weight applied", func(p *v1alpha1.GPUPool) bool { return len(p.Status.AppliedPricing) == 1 })
	sighted := pool.Status.AppliedPricing[0].EffectiveFrom.UTC()
	if !sighted.After(start) {
		t.Fatalf("effectiveFrom %s, want the first sighting, after the start %s", sighted, start)
	}
	rec := waitForRecord(t, store, ga, "split at the first sighting", intervals(2, true))
	old, priced := rec.Intervals[0], rec.Intervals[1]
	if !old.Start.Equal(start) || !old.End.Equal(sighted) || old.Weights.PerGBHour != nil || old.CloseReason != v1alpha1.UsageClosePriceChanged {
		t.Errorf("the hours before the weight %+v, want [%s, %s) unpriced", old, start, sighted)
	}
	if !priced.Start.Equal(sighted) || priced.Weights.PerGBHour == nil || priced.Weights.PerGBHour.String() != "0.5" || !priced.Weights.From.Equal(sighted) {
		t.Errorf("the priced interval %+v, want from %s at 0.5", priced, sighted)
	}

	// An applied weight edited in the spec is ignored.
	edited := backdated
	edited.CostPerGBHour = "0.9"
	updatePool(t, testDeviceClass, func(p *v1alpha1.GPUPool) { p.Spec.Pricing = []v1alpha1.PriceWeight{edited} })
	pool = waitForPool(t, testDeviceClass, "PricingApplied False", func(p *v1alpha1.GPUPool) bool {
		c := meta.FindStatusCondition(p.Status.Conditions, v1alpha1.PoolConditionPricingApplied)
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.PoolReasonAppliedWeightChanged
	})
	if a := pool.Status.AppliedPricing; len(a) != 1 || a[0].CostPerGBHour != "0.5" {
		t.Errorf("applied pricing after the edit %+v, want the 0.5 weight kept", a)
	}

	// A weight dated in the future splits exactly at its date.
	from := time.Now().UTC().Truncate(time.Second).Add(4 * time.Second)
	future := v1alpha1.PriceWeight{From: metav1.NewTime(from), CostPerGBHour: "2"}
	updatePool(t, testDeviceClass, func(p *v1alpha1.GPUPool) { p.Spec.Pricing = []v1alpha1.PriceWeight{backdated, future} })
	rec = waitForRecord(t, store, ga, "split at the future weight's date", intervals(3, true))
	if iv := rec.Intervals[2]; !iv.Start.Equal(from) || iv.Weights.PerGBHour == nil || iv.Weights.PerGBHour.String() != "2" {
		t.Errorf("interval from the future weight %+v, want from %s at 2", iv, from)
	}
	if iv := rec.Intervals[1]; !iv.End.Equal(from) || iv.Weights.PerGBHour.String() != "0.5" {
		t.Errorf("the interval before it %+v, want closed at %s at 0.5", iv, from)
	}
}

// TestBillingPriceDatesPassWhileStopped: two price dates pass while the
// controller is stopped, and the first price is removed from the spec
// meanwhile. The controller that starts keeps both in the pool's status, and
// the record prices each stretch as it was.
func TestBillingPriceDatesPassWhileStopped(t *testing.T) {
	store := crStore(t)
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "stopped", time.Hour))
	start := transition(t, ga, v1alpha1.ConditionReserved)
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))

	first := time.Now().UTC().Truncate(time.Second).Add(20 * time.Second)
	second := first.Add(2 * time.Second)
	one := v1alpha1.PriceWeight{From: metav1.NewTime(first), CostPerGBHour: "1"}
	two := v1alpha1.PriceWeight{From: metav1.NewTime(second), CostPerGBHour: "2"}
	setPricing(t, testDeviceClass, one, two)
	both := func(p *v1alpha1.GPUPool) bool {
		a := p.Status.AppliedPricing
		return len(a) == 2 && a[0].EffectiveFrom.Time.Equal(first) && a[1].EffectiveFrom.Time.Equal(second)
	}
	waitForPool(t, testDeviceClass, "both prices in the status", both)

	if err := stopManager(); err != nil {
		t.Fatalf("stop the manager: %v", err)
	}
	stopManager = func() error { return nil } // restartManager stops it again
	late := time.Now().After(first)
	time.Sleep(time.Until(second.Add(time.Second)))
	updatePool(t, testDeviceClass, func(p *v1alpha1.GPUPool) { p.Spec.Pricing = []v1alpha1.PriceWeight{two} })
	restartManager(t)
	if late {
		t.Fatal("the manager took more than 20 s to stop: the first date passed while it ran, so this proves nothing")
	}

	rec := waitForRecord(t, crStore(t), ga, "three intervals, the last open", intervals(3, true))
	for i, want := range []struct {
		start, end time.Time
		gb         string
	}{{start, first, ""}, {first, second, "1"}, {second, time.Time{}, "2"}} {
		iv, gb := rec.Intervals[i], ""
		if iv.Weights.PerGBHour != nil {
			gb = iv.Weights.PerGBHour.String()
		}
		if !iv.Start.Equal(want.start) || !iv.End.Equal(want.end) || gb != want.gb {
			t.Errorf("interval %d %+v, want [%s, %s) at %q", i, iv, want.start, want.end, want.gb)
		}
	}
	waitForPool(t, testDeviceClass, "the removed price kept, nothing ignored", func(p *v1alpha1.GPUPool) bool {
		return both(p) && meta.IsStatusConditionTrue(p.Status.Conditions, v1alpha1.PoolConditionPricingApplied) && len(p.Spec.Pricing) == 1
	})
}

// poolView answers the Gets of a GPUPool with get, when set: the pool as the
// cache, or the API server, shows it.
type poolView struct {
	client.Client
	get func(*v1alpha1.GPUPool) error
}

func (c *poolView) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if pool, ok := obj.(*v1alpha1.GPUPool); ok && c.get != nil {
		return c.get(pool)
	}
	if _, ok := obj.(*v1alpha1.GPUTeam); ok && c.Client == nil { // no team has a GPUTeam
		return apierrors.NewNotFound(v1alpha1.GroupVersion.WithResource("gputeams").GroupResource(), key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func unreadPool(*v1alpha1.GPUPool) error { return errors.New("injected read failure") }

func missingPool(*v1alpha1.GPUPool) error {
	return apierrors.NewNotFound(v1alpha1.GroupVersion.WithResource("gpupools").GroupResource(), testDeviceClass)
}

func pricedPool(prices ...v1alpha1.AppliedPriceWeight) func(*v1alpha1.GPUPool) error {
	return func(p *v1alpha1.GPUPool) error {
		p.Status.AppliedPricing = prices
		return nil
	}
}

// TestBillingWritesAtTheLivePrices: a closed interval is final, so a record
// is written from the prices the API server has, whatever the cache still
// shows: an older list, none yet, or no pool. Price A, then B an hour before
// now; the hold ended half an hour ago. While it still runs nothing is taken
// back, and when the live read fails nothing is written.
func TestBillingWritesAtTheLivePrices(t *testing.T) {
	ctx := testCtx(t)
	base := time.Now().UTC().Truncate(time.Second)
	at := base.Add
	applied := func(gb string, from time.Time) v1alpha1.AppliedPriceWeight {
		return v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{From: metav1.NewTime(from), CostPerGBHour: gb}, EffectiveFrom: metav1.NewTime(from)}
	}
	a, b := applied("1", at(-10*time.Hour)), applied("3", at(-time.Hour))
	start, end := at(-3*time.Hour), at(-30*time.Minute)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{testTeamLabel: "red", testLevelLabel: testLevel}}}
	one, _ := billing.ParseWeight("1")
	// setup is a reconciler with its own store, a reservation known to no
	// other, and its record open since start at price A.
	setup := func(t *testing.T, cached, live func(*v1alpha1.GPUPool) error) (*GPUReservationReconciler, *billing.Memory, *v1alpha1.GPUReservation, billing.Record) {
		t.Helper()
		store := &billing.Memory{}
		rec, err := store.Put(ctx, billing.Record{UID: types.UID("live-" + randomSuffix(t)), Namespace: "ns-gone", Name: "gone", Pool: testDeviceClass, Memory: 20 << 30,
			Intervals: []billing.Interval{{Start: start, Attrs: billing.Attrs{Team: "red", Level: testLevel, Kind: v1alpha1.KindTimed,
				Weights: billing.Weights{PerGBHour: &one, From: a.EffectiveFrom.UTC()}}}}})
		if err != nil {
			t.Fatal(err)
		}
		ledger := &billing.Ledger{}
		if err := ledger.Rebuild(ctx, store, base); err != nil {
			t.Fatal(err)
		}
		r := *testReconciler
		buf := &eventBuffer{}
		r.recorder, r.events = buf, buf
		r.client, r.apiReader = &poolView{Client: testReconciler.client, get: cached}, &poolView{Client: adminClient, get: live}
		r.billing = &atomic.Pointer[billingBackend]{}
		r.billing.Store(&billingBackend{store: store, ledger: ledger})
		ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{UID: rec.UID, Namespace: rec.Namespace, Name: rec.Name},
			Spec: v1alpha1.GPUReservationSpec{Pool: testDeviceClass, Memory: sliceOf("20Gi")}}
		ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue, LastTransitionTime: metav1.NewTime(start)}}
		return &r, store, ga, rec
	}
	release := func(ga *v1alpha1.GPUReservation) {
		ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse,
			Reason: v1alpha1.ReasonWaitingForClaimDeletion, LastTransitionTime: metav1.NewTime(end)}}
		ga.Status.PendingCloses = []v1alpha1.PendingClose{{Start: metav1.NewTime(start), End: metav1.NewTime(end), Reason: string(v1alpha1.UsageCloseReleased)}}
	}
	closes := map[string]func(*GPUReservationReconciler, *v1alpha1.GPUReservation) error{
		"release": func(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation) error {
			_, err := r.bill(ctx, ga, ns)
			return err
		},
		"finalizer": func(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation) error { return r.endBilling(ctx, ga) },
		"keeper": func(r *GPUReservationReconciler, _ *v1alpha1.GPUReservation) error {
			(&billingKeeper{r: r, now: func() time.Time { return end }}).run(ctx)
			return nil
		},
	}
	caches := map[string]func(*v1alpha1.GPUPool) error{"an older list": pricedPool(a), "no price yet": pricedPool(), "no pool": missingPool}
	for cache, cached := range caches {
		for path, finish := range closes {
			t.Run(cache+", closed by the "+path, func(t *testing.T) {
				r, store, ga, before := setup(t, cached, pricedPool(a, b))
				release(ga)
				if err := finish(r, ga); err != nil {
					t.Fatal(err)
				}
				rec, _, err := store.Get(ctx, before.UID)
				if err != nil || len(rec.Intervals) != 2 {
					t.Fatalf("record %+v (err %v), want split at %s", rec.Intervals, err, b.EffectiveFrom.UTC())
				}
				first, second := rec.Intervals[0], rec.Intervals[1]
				if !first.End.Equal(b.EffectiveFrom.Time) || first.Weights.PerGBHour.String() != "1" ||
					!second.End.Equal(end) || second.Weights.PerGBHour == nil || second.Weights.PerGBHour.String() != "3" {
					t.Errorf("intervals %+v, want 1 until %s, then 3 until %s", rec.Intervals, b.EffectiveFrom.UTC(), end)
				}

				r, store, ga, before = setup(t, cached, unreadPool)
				release(ga)
				if err := finish(r, ga); err == nil && path != "keeper" { // the keeper logs it
					t.Error("no error when the live prices cannot be read")
				}
				if rec, _, err := store.Get(ctx, before.UID); err != nil || !reflect.DeepEqual(rec, before) {
					t.Errorf("written without the live prices: %+v (err %v)", rec, err)
				}
			})
		}
		t.Run(cache+", still held", func(t *testing.T) {
			r, store, ga, before := setup(t, cached, pricedPool(a))
			if _, err := r.bill(ctx, ga, ns); err != nil {
				t.Fatal(err)
			}
			if rec, _, err := store.Get(ctx, before.UID); err != nil || !reflect.DeepEqual(rec, before) {
				t.Errorf("the price was taken back: %+v (err %v)", rec, err)
			}
		})
	}
	t.Run("the pool is really gone: unpriced from now", func(t *testing.T) {
		r, store, ga, before := setup(t, missingPool, missingPool)
		if _, err := r.bill(ctx, ga, ns); err != nil {
			t.Fatal(err)
		}
		if rec, _, err := store.Get(ctx, before.UID); err != nil || len(rec.Intervals) != 2 || rec.Intervals[0].Weights.PerGBHour == nil ||
			rec.Intervals[0].End.Before(base) || rec.Intervals[1].Weights.PerGBHour != nil {
			t.Errorf("record %+v (err %v)", rec.Intervals, err)
		}
	})
}

// TestBillingWaitsForPrices: while the pool cannot be read the record is
// left as it is and looked at again after billingRetry, the finalizer waits
// at the end of a hold and an orphan stays open: a record closed at a wrong
// price would stay wrong. Once the pool is read each closes at the prices of
// its hours. A reservation that never held a GPU waits for nothing.
func TestBillingWaitsForPrices(t *testing.T) {
	ctx := testCtx(t)
	store := &billing.Memory{}
	useBillingStore(t, store)
	name := newNamespace(t, true)
	ga := reserve(t, createAssignment(t, name, "unread", time.Hour))
	before := waitForRecord(t, store, ga, "one open interval", intervals(1, true))
	pools, live := &poolView{Client: testReconciler.client, get: unreadPool}, &poolView{Client: adminClient, get: unreadPool}
	r := *testReconciler
	r.client, r.apiReader = pools, live

	moved := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{testTeamLabel: "other", testLevelLabel: testLevel}}}
	if wait, err := r.bill(ctx, ga, moved); err != nil || wait != billingRetry {
		t.Errorf("bill = %s, %v, want a new look after %s", wait, err, billingRetry)
	}
	ended := ga.DeepCopy()
	setCondition(ended, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion, "released")
	if err := r.endBilling(ctx, ended); err == nil {
		t.Error("the record ended without the prices")
	}
	never := ended.DeepCopy()
	never.UID, never.Status = types.UID("never-"+randomSuffix(t)), v1alpha1.GPUReservationStatus{}
	if err := r.endBilling(ctx, never); err != nil {
		t.Errorf("a reservation that never held a GPU waits for the prices: %v", err)
	}
	if rec, _, err := store.Get(ctx, ga.UID); err != nil || !reflect.DeepEqual(rec, before) {
		t.Errorf("the record changed without the prices: %+v (err %v), want %+v", rec, err, before)
	}

	nextSecond()
	setPricing(t, testDeviceClass, v1alpha1.PriceWeight{From: metav1.NewTime(time.Now().Add(-time.Hour)), CostPerGBHour: "3"})
	pool := waitForPool(t, testDeviceClass, "the price applied", func(p *v1alpha1.GPUPool) bool { return len(p.Status.AppliedPricing) == 1 })
	since := pool.Status.AppliedPricing[0].EffectiveFrom.UTC()
	found := since.Add(time.Minute)
	orphan := billing.Record{UID: types.UID("orphan-" + randomSuffix(t)), Namespace: "ns-gone", Name: "gone", Pool: testDeviceClass, Memory: 20 << 30,
		Intervals: []billing.Interval{{Attrs: billing.Attrs{Team: "red", Kind: v1alpha1.KindTimed}, Start: since.Add(-time.Hour)}}}
	if _, err := store.Put(ctx, orphan); err != nil {
		t.Fatal(err)
	}
	keeper := &billingKeeper{r: &r, first: time.Minute, every: time.Hour, now: func() time.Time { return found }}
	if failed := keeper.run(ctx); failed != 1 || keeper.wait(failed) != keeper.first {
		t.Errorf("%d failures, next run in %s, want 1 and %s: the orphan is billed meanwhile", failed, keeper.wait(failed), keeper.first)
	}
	if reason, passing := r.unrecordedReason(ctx, ga, moved, nil, before, true, fmt.Errorf("write: %w", errPricesUnread)); reason != holdAttrsUnknown || !passing {
		t.Errorf("prices not read are reported as %s (passing %v), want %s", reason, passing, holdAttrsUnknown)
	}
	if rec, _, err := store.Get(ctx, orphan.UID); err != nil || rec.Ended() || !rec.Intervals[0].Open() {
		t.Errorf("the orphan closed without the prices: %+v (err %v)", rec, err)
	}

	pools.get, live.get = nil, nil
	eventually(t, waitTimeout, "the price in the controller's cache", func(ctx context.Context) (bool, string) {
		pool, err := readPricedPool(ctx, r.client, testDeviceClass)
		return err == nil && len(pool.Status.AppliedPricing) == 1, fmt.Sprint(err)
	})
	if failed := keeper.run(ctx); failed != 0 || keeper.wait(failed) != keeper.every {
		t.Errorf("%d failures, next run in %s, want none and %s", failed, keeper.wait(failed), keeper.every)
	}
	rec, _, err := store.Get(ctx, orphan.UID)
	if err != nil || rec.EndReason != v1alpha1.UsageEndOrphaned || len(rec.Intervals) != 2 || !rec.Intervals[0].End.Equal(since) ||
		rec.Intervals[0].Weights.PerGBHour != nil || rec.Intervals[1].Weights.PerGBHour == nil || !rec.Intervals[1].End.Equal(found) {
		t.Errorf("orphan %+v (err %v), want unpriced until %s, then priced until %s", rec, err, since, found)
	}
	if tariff, err := r.livePrices(ctx, "no-such-pool", found); err != nil || tariff == nil {
		t.Errorf("a pool that does not exist: %v, %v, want no price and no error", tariff, err)
	}
	if err := r.endBilling(ctx, ended); err != nil {
		t.Errorf("end once the prices are read: %v", err)
	}
	if rec, _, err := store.Get(ctx, ga.UID); err != nil || !rec.Ended() {
		t.Errorf("record %+v (err %v), want it ended", rec, err)
	}
}

// TestBillingLifetimeActivation: an approved Lifetime request activated
// while reserved splits at the stored Lifetime=True time.
func TestBillingLifetimeActivation(t *testing.T) { forEachStore(t, billingLifetimeActivation) }

func billingLifetimeActivation(t *testing.T, store billing.Store) {
	ns := newNamespace(t, true)
	limit := resource.MustParse("40Gi")
	team := &v1alpha1.GPUTeam{
		ObjectMeta: metav1.ObjectMeta{Name: ns},
		Spec: v1alpha1.GPUTeamSpec{Team: ns, Enabled: true,
			Pools: []v1alpha1.TeamPool{{Pool: testDeviceClass, LifetimeLimit: &limit}}},
	}
	if err := adminClient.Create(testCtx(t), team); err != nil {
		t.Fatalf("create GPUTeam: %v", err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.Background(), team) })
	lifetime := func(g *v1alpha1.GPUReservation) { g.Spec.Kind = v1alpha1.KindLifetime }
	ga := reserve(t, createAssignment(t, ns, "life", time.Hour, lifetime))
	waitForRecord(t, store, ga, "one open Timed interval", func(r billing.Record) bool {
		return intervals(1, true)(r) && r.Intervals[0].Kind == v1alpha1.KindTimed
	})

	nextSecond()
	patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"approval":{"decision":"Approved","by":"admin"}}}`))
	if err := k8sClient.Patch(testCtx(t), ga.DeepCopy(), patch); err != nil {
		t.Fatalf("approve: %v", err)
	}
	active := waitForAssignment(t, ga, "Lifetime active", func(g *v1alpha1.GPUReservation) bool {
		return meta.IsStatusConditionTrue(g.Status.Conditions, v1alpha1.ConditionLifetime)
	})
	at := transition(t, active, v1alpha1.ConditionLifetime)
	rec := waitForRecord(t, store, ga, "split at the activation", intervals(2, true))
	iv := rec.Intervals[1]
	if !iv.Start.Equal(at) || iv.Kind != v1alpha1.KindLifetime || rec.Intervals[0].CloseReason != v1alpha1.UsageCloseKindChanged {
		t.Errorf("intervals %+v, want a Lifetime interval from %s", rec.Intervals, at)
	}
}

// TestBillingAllocationLost: a lost allocation closes the interval at the
// stored transition; re-reserved, a new interval opens.
func TestBillingAllocationLost(t *testing.T) { forEachStore(t, billingAllocationLost) }

func billingAllocationLost(t *testing.T, store billing.Store) {
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "lost", time.Hour))
	start := transition(t, ga, v1alpha1.ConditionReserved)
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))

	nextSecond()
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) { c.Status.Allocation, c.Status.ReservedFor = nil, nil })
	pending := waitForAssignment(t, ga, "pending again", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending
	})
	lost := transition(t, pending, v1alpha1.ConditionReserved)
	rec := waitForRecord(t, store, ga, "closed as AllocationLost", intervals(1, false))
	if iv := rec.Intervals[0]; !iv.Start.Equal(start) || !iv.End.Equal(lost) || iv.CloseReason != v1alpha1.UsageCloseAllocationLost {
		t.Errorf("interval %+v, want [%s, %s) AllocationLost", iv, start, lost)
	}

	nextSecond()
	again := reserve(t, ga)
	restart := transition(t, again, v1alpha1.ConditionReserved)
	rec = waitForRecord(t, store, ga, "a new open interval", intervals(2, true))
	if !rec.Intervals[1].Start.Equal(restart) {
		t.Errorf("new interval %+v, want from %s", rec.Intervals[1], restart)
	}
}

// TestBillingMissedClose (decision 78): the allocation is lost while the
// store refuses writes and the reservation is placed again before the
// retry, with or without a restart in between. The earlier interval closes
// at the stored end of its hold (status.holdEndedAt), AllocationLost; the
// time between the two holds is not billed; the new hold opens at its start.
func TestBillingMissedClose(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart %v", restart), func(t *testing.T) {
			faulty := &faultyStore{Store: &billing.Memory{}}
			useBillingStore(t, faulty)
			ga := reserve(t, createAssignment(t, newNamespace(t, true), "missed", time.Hour))
			start := transition(t, ga, v1alpha1.ConditionReserved)
			waitForRecord(t, faulty, ga, "one open interval", intervals(1, true))

			faulty.failPuts.Store(true)
			nextSecond()
			updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) { c.Status.Allocation, c.Status.ReservedFor = nil, nil })
			pending := waitForAssignment(t, ga, "pending again", func(g *v1alpha1.GPUReservation) bool {
				return g.Status.Phase == v1alpha1.PhasePending
			})
			lost := transition(t, pending, v1alpha1.ConditionReserved)
			if restart {
				restartManager(t)
				useBillingStore(t, faulty)
			}
			nextSecond()
			again := reserve(t, ga)
			placed := transition(t, again, v1alpha1.ConditionReserved)
			if e := again.Status.HoldEndedAt; e == nil || !e.Time.UTC().Equal(lost) {
				t.Errorf("status.holdEndedAt %v, want %s kept after the new placement", e, lost)
			}
			faulty.failPuts.Store(false)

			var rec billing.Record
			eventually(t, waitTimeout+billingRetry, "two intervals, the second open", func(ctx context.Context) (bool, string) {
				r, _, err := faulty.Get(ctx, ga.UID)
				rec = r
				return err == nil && intervals(2, true)(r), fmt.Sprintf("%+v (err %v)", r, err)
			})
			first, second := rec.Intervals[0], rec.Intervals[1]
			if !first.Start.Equal(start) || !first.End.Equal(lost) || first.CloseReason != v1alpha1.UsageCloseAllocationLost {
				t.Errorf("first interval %+v, want [%s, %s) AllocationLost", first, start, lost)
			}
			if !second.Start.Equal(placed) || !placed.After(lost) {
				t.Errorf("second interval %+v, want from %s, after the loss at %s", second, placed, lost)
			}
		})
	}
}

// loseAndPlaceAgain loses the allocation of ga, then places it again, a
// second apart each, and returns the stored end and the new start.
func loseAndPlaceAgain(t *testing.T, ga *v1alpha1.GPUReservation) (lost, placed time.Time) {
	t.Helper()
	nextSecond()
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) { c.Status.Allocation, c.Status.ReservedFor = nil, nil })
	pending := waitForAssignment(t, ga, "pending again", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending
	})
	lost = transition(t, pending, v1alpha1.ConditionReserved)
	nextSecond()
	return lost, transition(t, reserve(t, ga), v1alpha1.ConditionReserved)
}

// TestBillingMissedCloseTwoTransitions (decisions 78 and 86): a second
// transition of Reserved in the same store outage. A release is published
// at once and never takes the earlier hold's open interval for its own; on
// a release or a second loss each end is kept in status.pendingCloses and
// the record writes every hold once the store answers: no Warning, and the
// time between the holds is never billed.
// Changed by decision 86: decision 78 kept only the earlier end, so the later
// hold was not billed and a BillingHoldNotRecorded Warning said so.
func TestBillingMissedCloseTwoTransitions(t *testing.T) {
	setup := func(t *testing.T, grace time.Duration) (*faultyStore, *v1alpha1.GPUReservation, time.Time) {
		faulty := &faultyStore{Store: &billing.Memory{}}
		useGraceStore(t, faulty, grace)
		ga := reserve(t, createAssignment(t, newNamespace(t, true), "twice", time.Hour))
		start := transition(t, ga, v1alpha1.ConditionReserved)
		waitForRecord(t, faulty, ga, "one open interval", intervals(1, true))
		faulty.failPuts.Store(true)
		return faulty, ga, start
	}
	endedRecord := func(t *testing.T, store billing.Store, ga *v1alpha1.GPUReservation) billing.Record {
		t.Helper()
		var rec billing.Record
		eventually(t, waitTimeout+billingRetry, "the record ended", func(ctx context.Context) (bool, string) {
			r, _, err := store.Get(ctx, ga.UID)
			rec = r
			return err == nil && r.Ended(), fmt.Sprintf("%+v (err %v)", r, err)
		})
		return rec
	}

	// Changed by the owner's note of 13 Dec 2026 (decision 86): this release
	// used to wait for the store within its grace (and was published once it
	// answered); the pending close now keeps the hold, so the end is
	// published at once, the store still refusing writes.
	t.Run("released in the outage, published at once", func(t *testing.T) {
		faulty, ga, start := setup(t, time.Hour)
		lost, placed := loseAndPlaceAgain(t, ga)
		let := holdAssignment(t, ga)
		if err := k8sClient.Delete(testCtx(t), ga); err != nil {
			t.Fatalf("delete: %v", err)
		}
		published := waitForAssignment(t, ga, "the end published while the store refuses writes", func(g *v1alpha1.GPUReservation) bool {
			return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion)
		})
		end := transition(t, published, v1alpha1.ConditionReserved)
		faulty.failPuts.Store(false)
		let()
		rec := endedRecord(t, faulty, ga)
		if len(rec.Intervals) != 2 || !rec.Intervals[0].Start.Equal(start) || !rec.Intervals[0].End.Equal(lost) ||
			rec.Intervals[0].CloseReason != v1alpha1.UsageCloseAllocationLost ||
			!rec.Intervals[1].Start.Equal(placed) || !rec.Intervals[1].End.Equal(end) ||
			rec.Intervals[1].CloseReason != v1alpha1.UsageCloseReleased {
			t.Errorf("record %+v, want [%s, %s) AllocationLost and [%s, %s) Released", rec.Intervals, start, lost, placed, end)
		}
		if n := countEvents(t, ga, corev1.EventTypeWarning, eventBillingHoldNotRecorded); n != 0 {
			t.Errorf("%d %s events, want none: both holds are recorded", n, eventBillingHoldNotRecorded)
		}
	})

	t.Run("released with a short grace", func(t *testing.T) {
		faulty, ga, start := setup(t, 3*time.Second)
		lost, placed := loseAndPlaceAgain(t, ga)
		let := holdAssignment(t, ga)
		if err := k8sClient.Delete(testCtx(t), ga); err != nil {
			t.Fatalf("delete: %v", err)
		}
		// The close needs the store, so the finalizer stays while it refuses
		// writes; the end is published, kept in the pending closes.
		published := waitForAssignment(t, ga, "the end published", func(g *v1alpha1.GPUReservation) bool {
			return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion)
		})
		end := transition(t, published, v1alpha1.ConditionReserved)
		if n := len(published.Status.PendingCloses); n != 2 {
			t.Errorf("status.pendingCloses %+v, want the two ends", published.Status.PendingCloses)
		}
		faulty.failPuts.Store(false)
		let()
		rec := endedRecord(t, faulty, ga)
		if len(rec.Intervals) != 2 || !rec.Intervals[0].Start.Equal(start) || !rec.Intervals[0].End.Equal(lost) ||
			rec.Intervals[0].CloseReason != v1alpha1.UsageCloseAllocationLost ||
			!rec.Intervals[1].Start.Equal(placed) || !rec.Intervals[1].End.Equal(end) ||
			rec.Intervals[1].CloseReason != v1alpha1.UsageCloseReleased {
			t.Errorf("record %+v, want [%s, %s) AllocationLost and [%s, %s) Released", rec.Intervals, start, lost, placed, end)
		}
		if n := countEvents(t, ga, corev1.EventTypeWarning, eventBillingHoldNotRecorded); n != 0 {
			t.Errorf("%d %s events, want none: both holds are recorded", n, eventBillingHoldNotRecorded)
		}
	})

	t.Run("lost twice", func(t *testing.T) {
		faulty, ga, start := setup(t, time.Hour)
		lostA, placedB := loseAndPlaceAgain(t, ga)
		lostB, placedC := loseAndPlaceAgain(t, ga)
		g, err := getAssignment(testCtx(t), ga)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(g.Status.PendingCloses); n != 2 {
			t.Errorf("status.pendingCloses %+v, want the two ends", g.Status.PendingCloses)
		}
		faulty.failPuts.Store(false)
		rec := threeIntervals(t, faulty, ga)
		wantHolds(t, rec, start, lostA, placedB, lostB, placedC)
		if n := countEvents(t, ga, corev1.EventTypeWarning, eventBillingHoldNotRecorded); n != 0 {
			t.Errorf("%d %s events, want none: every hold is recorded", n, eventBillingHoldNotRecorded)
		}
	})
}

// threeIntervals waits for the record of ga to have three intervals, the
// last open.
func threeIntervals(t *testing.T, store billing.Store, ga *v1alpha1.GPUReservation) billing.Record {
	t.Helper()
	var rec billing.Record
	eventually(t, waitTimeout+billingRetry, "three intervals, the last open", func(ctx context.Context) (bool, string) {
		r, _, err := store.Get(ctx, ga.UID)
		rec = r
		return err == nil && intervals(3, true)(r), fmt.Sprintf("%+v (err %v)", r, err)
	})
	return rec
}

// wantHolds checks the record of a reservation lost twice: [start, lostA)
// and [placedB, lostB) closed AllocationLost, open from placedC.
func wantHolds(t *testing.T, rec billing.Record, start, lostA, placedB, lostB, placedC time.Time) {
	t.Helper()
	a, b, c := rec.Intervals[0], rec.Intervals[1], rec.Intervals[2]
	if !a.Start.Equal(start) || !a.End.Equal(lostA) || a.CloseReason != v1alpha1.UsageCloseAllocationLost ||
		!b.Start.Equal(placedB) || !b.End.Equal(lostB) || b.CloseReason != v1alpha1.UsageCloseAllocationLost ||
		!c.Start.Equal(placedC) || !c.Open() {
		t.Errorf("record %+v, want [%s, %s) and [%s, %s) AllocationLost, open from %s",
			rec.Intervals, start, lostA, placedB, lostB, placedC)
	}
}

// TestSetConditionAppendsPendingClose (decision 86): Reserved turning from
// True adds the hold to status.pendingCloses in the same write, Released for
// the release, AllocationLost otherwise; at MaxPendingCloses nothing is
// added. status.holdEndedAt is the last end.
func TestSetConditionAppendsPendingClose(t *testing.T) {
	ga := &v1alpha1.GPUReservation{}
	hold := func(start time.Time) metav1.Time {
		at := metav1.NewTime(start.UTC().Truncate(time.Second))
		meta.RemoveStatusCondition(&ga.Status.Conditions, v1alpha1.ConditionReserved)
		ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionReserved,
			Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonReserved, LastTransitionTime: at})
		return at
	}
	ended := func() metav1.Time {
		return meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved).LastTransitionTime
	}
	first := hold(time.Now().Add(-time.Hour))
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion, "released")
	want := []v1alpha1.PendingClose{{Start: first, End: ended(), Reason: string(v1alpha1.UsageCloseReleased)}}
	if !equality.Semantic.DeepEqual(ga.Status.PendingCloses, want) {
		t.Fatalf("pendingCloses %+v, want %+v", ga.Status.PendingCloses, want)
	}
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNameConflict, "not a hold")
	if len(ga.Status.PendingCloses) != 1 {
		t.Fatalf("a turn from False added %+v", ga.Status.PendingCloses)
	}
	second := hold(time.Now().Add(-time.Minute))
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation, "lost")
	want = append(want, v1alpha1.PendingClose{Start: second, End: ended(), Reason: string(v1alpha1.UsageCloseAllocationLost)})
	if !equality.Semantic.DeepEqual(ga.Status.PendingCloses, want) {
		t.Fatalf("pendingCloses %+v, want %+v", ga.Status.PendingCloses, want)
	}
	for len(ga.Status.PendingCloses) < v1alpha1.MaxPendingCloses {
		ga.Status.PendingCloses = append(ga.Status.PendingCloses, want[1])
	}
	hold(time.Now())
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation, "lost")
	if n := len(ga.Status.PendingCloses); n != v1alpha1.MaxPendingCloses {
		t.Errorf("%d pending closes, want the bound %d", n, v1alpha1.MaxPendingCloses)
	}
	if e := ga.Status.HoldEndedAt; e == nil || !e.Time.Equal(ended().Time) {
		t.Errorf("status.holdEndedAt %v, want the last end %v", e, ended())
	}
}

// TestBilledHold (decision 85): the hold the billing record follows. Without
// status.billingPausedAt of the current hold it is condition Reserved, as
// before the setting, whatever CardHealthy says; a pause of the current hold
// ends it at that instant until CardHealthy turns True again.
func TestBilledHold(t *testing.T) {
	start := time.Date(2026, time.December, 13, 9, 0, 0, 0, time.UTC)
	paused, recovered, end := start.Add(time.Hour), start.Add(90*time.Minute), start.Add(3*time.Hour)
	at := func(t time.Time) *metav1.Time { m := metav1.NewTime(t); return &m }
	cond := func(typ string, s metav1.ConditionStatus, reason string, t time.Time) metav1.Condition {
		return metav1.Condition{Type: typ, Status: s, Reason: reason, LastTransitionTime: metav1.NewTime(t)}
	}
	reserved := cond(v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, start)
	released := cond(v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion, end)
	sick := cond(v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, v1alpha1.ReasonCardMemoryErrors, paused)
	healthy := cond(v1alpha1.ConditionCardHealthy, metav1.ConditionTrue, v1alpha1.ReasonCardRecovered, recovered)
	for _, tc := range []struct {
		name      string
		conds     []metav1.Condition
		pausedAt  *metav1.Time
		held      bool
		since     time.Time
		afterSick bool
	}{
		{"never reserved", nil, nil, false, time.Time{}, false},
		{"reserved", []metav1.Condition{reserved}, nil, true, start, false},
		{"setting off: an unhealthy card is billed", []metav1.Condition{reserved, sick}, nil, true, start, false},
		{"setting off: a recovery changes nothing", []metav1.Condition{reserved, healthy}, nil, true, start, false},
		{"paused", []metav1.Condition{reserved, sick}, at(paused), false, paused, true},
		{"held again from the recovery", []metav1.Condition{reserved, healthy}, at(paused), true, recovered, true},
		{"a pause dated before the start: the clock went back", []metav1.Condition{cond(v1alpha1.ConditionReserved, metav1.ConditionTrue,
			v1alpha1.ReasonReserved, end), sick}, at(paused), false, paused, true},
		{"a recovery dated before the pause", []metav1.Condition{reserved, healthy}, at(end), true, recovered, true},
		{"a pause in the second of the start", []metav1.Condition{reserved, sick}, at(start), false, start, true},
		{"a recovery in the second of the start: a second later, a stretch of its own", []metav1.Condition{reserved,
			cond(v1alpha1.ConditionCardHealthy, metav1.ConditionTrue, v1alpha1.ReasonCardRecovered, start)}, at(start), true, start.Add(time.Second), true},
		{"released", []metav1.Condition{released, sick}, at(paused), false, end, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ga := &v1alpha1.GPUReservation{Status: v1alpha1.GPUReservationStatus{Conditions: tc.conds, BillingPausedAt: tc.pausedAt}}
			held, since, afterSick := billedHold(ga)
			if held != tc.held || !since.Time.Equal(tc.since) || afterSick != tc.afterSick {
				t.Errorf("billedHold = %v, %v, %v; want %v, %v, %v", held, since.Time, afterSick, tc.held, tc.since, tc.afterSick)
			}
		})
	}
}

// TestSetConditionAfterPause (decision 85): the end of a paused hold adds no
// pending close (its pause did) and keeps the pause as holdEndedAt; the end
// of a hold held again from a recovery adds the stretch from the recovery.
func TestSetConditionAfterPause(t *testing.T) {
	start := time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Second)
	paused, recovered := metav1.NewTime(start.Add(time.Hour)), metav1.NewTime(start.Add(2*time.Hour))
	hold := func(health metav1.Condition) *v1alpha1.GPUReservation {
		return &v1alpha1.GPUReservation{Status: v1alpha1.GPUReservationStatus{BillingPausedAt: &paused, Conditions: []metav1.Condition{
			{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonReserved, LastTransitionTime: metav1.NewTime(start)},
			health}}}
	}
	ga := hold(metav1.Condition{Type: v1alpha1.ConditionCardHealthy, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonCardMemoryErrors,
		LastTransitionTime: paused})
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion, "released")
	if len(ga.Status.PendingCloses) != 0 || ga.Status.HoldEndedAt == nil || !ga.Status.HoldEndedAt.Equal(&paused) {
		t.Errorf("paused: pendingCloses %+v, holdEndedAt %v; want none and %v", ga.Status.PendingCloses, ga.Status.HoldEndedAt, paused)
	}
	ga = hold(metav1.Condition{Type: v1alpha1.ConditionCardHealthy, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonCardRecovered,
		LastTransitionTime: recovered})
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion, "released")
	ended := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved).LastTransitionTime
	want := []v1alpha1.PendingClose{{Start: recovered, End: ended, Reason: string(v1alpha1.UsageCloseReleased)}}
	if !equality.Semantic.DeepEqual(ga.Status.PendingCloses, want) || !ga.Status.HoldEndedAt.Equal(&ended) {
		t.Errorf("held again: pendingCloses %+v, holdEndedAt %v; want %+v and %v", ga.Status.PendingCloses, ga.Status.HoldEndedAt, want, ended)
	}
	// The pause is the last hold's: the next one starts without it.
	if ga.Status.BillingPausedAt == nil {
		t.Error("the pause went with the end of its hold")
	}
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, "given again")
	if held, _, afterPause := billedHold(ga); !held || afterPause || ga.Status.BillingPausedAt != nil {
		t.Errorf("the next hold: held %v, after a pause %v, pausedAt %v", held, afterPause, ga.Status.BillingPausedAt)
	}
}

// TestBillingTwoLossesRecordUnreadable (decision 86): the allocation is lost
// twice while the store refuses reads and writes and the ledger is not
// rebuilt. Decision 78 could not keep the earlier end without reading the
// record, so the time between the holds was billed; the ends are now kept in
// status.pendingCloses without a read, and the record shows the three holds
// exactly once the store answers.
func TestBillingTwoLossesRecordUnreadable(t *testing.T) {
	faulty := &faultyStore{Store: &billing.Memory{}}
	useUnreadyStore(t, faulty) // the record is read by name, from the store
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "unreadable", time.Hour))
	start := transition(t, ga, v1alpha1.ConditionReserved)
	waitForRecord(t, faulty, ga, "one open interval", intervals(1, true))
	faulty.failPuts.Store(true)
	faulty.failGets.Store(true)
	lostA, placedB := loseAndPlaceAgain(t, ga)
	lostB, placedC := loseAndPlaceAgain(t, ga)
	faulty.failPuts.Store(false)
	faulty.failGets.Store(false)
	wantHolds(t, threeIntervals(t, faulty, ga), start, lostA, placedB, lostB, placedC)
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventBillingHoldNotRecorded); n != 0 {
		t.Errorf("%d %s events, want none", n, eventBillingHoldNotRecorded)
	}
}

// TestBillingPendingClosesTrimmed (decision 86): a pending close is dropped
// from the status once the record shows it, with the store up and after an
// outage, so the list does not grow.
func TestBillingPendingClosesTrimmed(t *testing.T) {
	faulty := &faultyStore{Store: &billing.Memory{}}
	useBillingStore(t, faulty)
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "trimmed", time.Hour))
	waitForRecord(t, faulty, ga, "one open interval", intervals(1, true))
	empty := func(what string) {
		t.Helper()
		waitForAssignment(t, ga, what, func(g *v1alpha1.GPUReservation) bool { return len(g.Status.PendingCloses) == 0 })
	}
	loseAndPlaceAgain(t, ga)
	waitForRecord(t, faulty, ga, "two intervals, the second open", intervals(2, true))
	empty("no pending close with the store up")

	faulty.failPuts.Store(true)
	loseAndPlaceAgain(t, ga)
	if g, err := getAssignment(testCtx(t), ga); err != nil || len(g.Status.PendingCloses) != 1 {
		t.Fatalf("pending closes in the outage: %v %+v", err, g.Status.PendingCloses)
	}
	faulty.failPuts.Store(false)
	threeIntervals(t, faulty, ga)
	empty("no pending close once the record shows it")
}

// TestBillingPendingClosesBound (decision 86): 17 losses in one outage keep
// the first 16 ends; the 17th is not kept, one BillingHoldNotRecorded
// Warning (pending_full) and the counter say so, and that hold only is not
// billed: no gap is.
func TestBillingPendingClosesBound(t *testing.T) {
	faulty := &faultyStore{Store: &billing.Memory{}}
	useBillingStore(t, faulty)
	before := counterValue(t, billingHoldNotRecorded, holdPendingFull)
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "bound", 2*time.Hour))
	starts := []time.Time{transition(t, ga, v1alpha1.ConditionReserved)}
	var ends []time.Time
	waitForRecord(t, faulty, ga, "one open interval", intervals(1, true))
	faulty.failPuts.Store(true)
	for range v1alpha1.MaxPendingCloses + 1 {
		lost, placed := loseAndPlaceAgain(t, ga)
		ends, starts = append(ends, lost), append(starts, placed)
	}
	g, err := getAssignment(testCtx(t), ga)
	if err != nil || len(g.Status.PendingCloses) != v1alpha1.MaxPendingCloses {
		t.Fatalf("pending closes %v %d, want %d", err, len(g.Status.PendingCloses), v1alpha1.MaxPendingCloses)
	}
	if slices.ContainsFunc(g.Status.PendingCloses, func(p v1alpha1.PendingClose) bool { return p.ClaimCreated == nil || p.Undated }) {
		t.Errorf("pending closes %+v, want each with its claim and none undated", g.Status.PendingCloses)
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, eventBillingHoldNotRecorded)
	faulty.failPuts.Store(false)
	var rec billing.Record
	eventually(t, waitTimeout+billingRetry, "17 intervals, the last open", func(ctx context.Context) (bool, string) {
		r, _, err := faulty.Get(ctx, ga.UID)
		rec = r
		return err == nil && intervals(v1alpha1.MaxPendingCloses+1, true)(r), fmt.Sprintf("%d intervals (err %v)", len(r.Intervals), err)
	})
	for i := range v1alpha1.MaxPendingCloses {
		if iv := rec.Intervals[i]; !iv.Start.Equal(starts[i]) || !iv.End.Equal(ends[i]) || iv.CloseReason != v1alpha1.UsageCloseAllocationLost {
			t.Errorf("interval %d %+v, want [%s, %s) AllocationLost", i, iv, starts[i], ends[i])
		}
	}
	if last := rec.Intervals[v1alpha1.MaxPendingCloses]; !last.Start.Equal(starts[len(starts)-1]) {
		t.Errorf("last interval %+v, want open from %s (the 17th hold is not billed)", last, starts[len(starts)-1])
	}
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventBillingHoldNotRecorded); n != 1 {
		t.Errorf("%d %s events, want one", n, eventBillingHoldNotRecorded)
	}
	if d := counterValue(t, billingHoldNotRecorded, holdPendingFull) - before; d != 1 {
		t.Errorf("%s{reason=%s} grew by %v, want 1", metricBillingHoldNotRecorded, holdPendingFull, d)
	}
}

// TestBillingUpgradeHoldEndedAt (decision 86): a reservation left by a
// controller before decision 86 (its end in status.holdEndedAt only, no
// pending close) closes the missed hold there, as decision 78 did.
func TestBillingUpgradeHoldEndedAt(t *testing.T) {
	faulty := &faultyStore{Store: &billing.Memory{}}
	useBillingStore(t, faulty)
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "upgrade", time.Hour))
	start := transition(t, ga, v1alpha1.ConditionReserved)
	waitForRecord(t, faulty, ga, "one open interval", intervals(1, true))
	faulty.failPuts.Store(true)
	lost, placed := loseAndPlaceAgain(t, ga)
	g, err := getAssignment(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}
	if e := g.Status.HoldEndedAt; e == nil || !e.Time.UTC().Equal(lost) {
		t.Fatalf("status.holdEndedAt %v, want %s", e, lost)
	}
	if err := k8sClient.Status().Patch(testCtx(t), g, client.RawPatch(types.MergePatchType,
		[]byte(`{"status":{"pendingCloses":null}}`))); err != nil {
		t.Fatalf("drop the pending closes: %v", err)
	}
	faulty.failPuts.Store(false)
	var rec billing.Record
	eventually(t, waitTimeout+billingRetry, "two intervals, the second open", func(ctx context.Context) (bool, string) {
		r, _, err := faulty.Get(ctx, ga.UID)
		rec = r
		return err == nil && intervals(2, true)(r), fmt.Sprintf("%+v (err %v)", r, err)
	})
	if a := rec.Intervals[0]; !a.Start.Equal(start) || !a.End.Equal(lost) || a.CloseReason != v1alpha1.UsageCloseAllocationLost ||
		!rec.Intervals[1].Start.Equal(placed) {
		t.Errorf("record %+v, want [%s, %s) AllocationLost and open from %s", rec.Intervals, start, lost, placed)
	}
}

// TestBillingExpiredEndReason: a reservation deleted once expired ends its
// record as Expired.
func TestBillingExpiredEndReason(t *testing.T) { forEachStore(t, billingExpiredEndReason) }

func billingExpiredEndReason(t *testing.T, store billing.Store) {
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "expiring", time.Hour))
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))
	patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"duration":"1s"}}`))
	if err := k8sClient.Patch(testCtx(t), ga.DeepCopy(), patch); err != nil {
		t.Fatalf("shorten: %v", err)
	}
	waitForAssignment(t, ga, "expired", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonDurationElapsed)
	})
	if err := k8sClient.Delete(testCtx(t), ga); err != nil {
		t.Fatalf("delete: %v", err)
	}
	waitForAssignmentGone(t, ga)
	rec := waitForRecord(t, store, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
	if rec.EndReason != v1alpha1.UsageEndExpired {
		t.Errorf("end reason %q, want Expired", rec.EndReason)
	}
}

// TestEndReason maps the Expired condition to the end reason, the
// idle-released one of 8b-1 included.
func TestEndReason(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status metav1.ConditionStatus
		reason string
		want   v1alpha1.UsageEndReason
	}{
		{"no expiry", "", "", v1alpha1.UsageEndDeleted},
		{"renewed", metav1.ConditionFalse, v1alpha1.ReasonRenewed, v1alpha1.UsageEndDeleted},
		{"expired", metav1.ConditionTrue, v1alpha1.ReasonDurationElapsed, v1alpha1.UsageEndExpired},
		{"released for inactivity", metav1.ConditionTrue, v1alpha1.ReasonIdleReleased, v1alpha1.UsageEndIdleReleased},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ga := &v1alpha1.GPUReservation{}
			if tc.status != "" {
				setCondition(ga, v1alpha1.ConditionExpired, tc.status, tc.reason, "")
			}
			if got := endReason(ga); got != tc.want {
				t.Errorf("endReason = %q, want %q", got, tc.want)
			}
		})
	}
}

// billingGetter serves the pool and the claim of unrecordedReason: the pool
// (with or without card memory) or poolErr, never a claim.
type billingGetter struct {
	client.Client
	poolErr    error
	cardMemory *resource.Quantity
}

func (g billingGetter) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	switch o := obj.(type) {
	case *v1alpha1.GPUPool:
		if g.poolErr != nil {
			return g.poolErr
		}
		o.Status.CardMemory = g.cardMemory
		return nil
	default:
		return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
	}
}

// TestUnrecordedReason: why a hold did not open in its record, and whether
// the release waits for it (a fault that may pass) or publishes at once.
func TestUnrecordedReason(t *testing.T) {
	keys := &Settings{Keys: teams.Keys{Team: testTeamKey}}
	teamed := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{testTeamKey: "red"}}}
	unteamed := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns"}}
	gi := resource.MustParse("20Gi")
	slice := func(ga *v1alpha1.GPUReservation) { ga.Spec.Memory = &gi }
	full := billing.Record{Intervals: make([]billing.Interval, billing.MaxIntervals)}
	for i := range full.Intervals {
		full.Intervals[i].End = time.Now()
	}
	for _, tc := range []struct {
		name     string
		keys     *Settings
		ns       *corev1.Namespace
		nsErr    error
		poolErr  error
		memory   *resource.Quantity
		spec     func(*v1alpha1.GPUReservation)
		rec      billing.Record
		found    bool
		writeErr error
		reason   string
		passing  bool
	}{
		{name: "a store error", keys: keys, ns: teamed, spec: slice, writeErr: errors.New("refused"), reason: holdStoreUnwritable, passing: true},
		{name: "keys not read", ns: teamed, spec: slice, reason: holdAttrsUnknown, passing: true},
		{name: "namespace unreadable", keys: keys, nsErr: errors.New("timeout"), spec: slice, reason: holdAttrsUnknown, passing: true},
		{name: "pool unreadable", keys: keys, ns: teamed, poolErr: errors.New("timeout"), spec: slice, reason: holdAttrsUnknown, passing: true},
		{name: "a full record", keys: keys, ns: teamed, spec: slice, rec: full, found: true, reason: holdRecordFull},
		{name: "namespace gone", keys: keys, spec: slice, reason: holdNamespaceGone},
		{name: "no team", keys: keys, ns: unteamed, spec: slice, reason: holdNoTeam},
		{name: "whole cards, card memory unknown", keys: keys, ns: teamed, reason: holdCardMemoryUnknown},
		{name: "pool gone: unpriced, not unknown", keys: keys, ns: teamed, spec: slice,
			poolErr: apierrors.NewNotFound(schema.GroupResource{}, "pool"), reason: holdUnknown},
		{name: "whole cards, card memory known", keys: keys, ns: teamed, memory: &gi, reason: holdUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tp := NewTeamPublisher(nil, nil, types.NamespacedName{Name: "params"})
			if tc.keys != nil {
				tp.settings.Store(tc.keys)
			}
			r := &GPUReservationReconciler{client: billingGetter{poolErr: tc.poolErr, cardMemory: tc.memory}, teamPublisher: tp}
			ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
				Spec: v1alpha1.GPUReservationSpec{Pool: testDeviceClass}}
			if tc.spec != nil {
				tc.spec(ga)
			}
			reason, passing := r.unrecordedReason(context.Background(), ga, tc.ns, tc.nsErr, tc.rec, tc.found, tc.writeErr)
			if reason != tc.reason || passing != tc.passing {
				t.Errorf("unrecordedReason = %s, %v; want %s, %v", reason, passing, tc.reason, tc.passing)
			}
		})
	}
}

// TestNewRecordCarriesNode: a new record keeps the device's node with its
// model (decision 38); the record's node never changes afterwards (CRD).
func TestNewRecordCarriesNode(t *testing.T) {
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:   v1alpha1.GPUReservationSpec{Pool: testDeviceClass, Memory: sliceOf("20Gi")},
		Status: v1alpha1.GPUReservationStatus{Model: "M", Node: "worker-gpu-1"}}
	if rec := (&GPUReservationReconciler{}).newRecord(t.Context(), ga); rec.Node != "worker-gpu-1" || rec.Model != "M" {
		t.Errorf("newRecord = %+v, want node worker-gpu-1 and model M", rec)
	}
}

// TestBillingKeeper: past retention an ended record is deleted, within it
// kept; an open record is never deleted; an orphan (its reservation gone)
// is closed as Orphaned at the time it is found.
func TestBillingKeeper(t *testing.T) { forEachStore(t, billingKeeperRun) }

func billingKeeperRun(t *testing.T, m billing.Store) {
	ctx := testCtx(t)
	suffix := randomSuffix(t)
	id := func(s string) types.UID { return types.UID(s + "-" + suffix) }
	now := time.Now().UTC().Truncate(time.Second)
	alive := createAssignment(t, newNamespace(t, false), "alive", time.Hour)
	attrs := billing.Attrs{Team: "red", Level: testLevel, Kind: v1alpha1.KindTimed}
	record := func(uid types.UID, ns, name string, start, end time.Time, endReason v1alpha1.UsageEndReason) billing.Record {
		r := billing.Record{UID: uid, Namespace: ns, Name: name, Pool: testDeviceClass, Memory: 20 << 30, EndReason: endReason,
			Intervals: []billing.Interval{{Attrs: attrs, Start: start, End: end}}}
		if !end.IsZero() {
			r.Intervals[0].CloseReason = v1alpha1.UsageCloseReleased
		}
		return r
	}
	old := now.AddDate(0, -15, 0)
	lastMonth, quarter := now.AddDate(0, -1, 0), now.AddDate(0, -3, 0)
	ledger := testReconciler.backend().ledger
	for _, r := range []billing.Record{
		record(id("past"), "ns-x", "past", old, old.Add(time.Hour), v1alpha1.UsageEndDeleted),
		record(id("within"), "ns-x", "within", lastMonth, lastMonth.Add(time.Hour), v1alpha1.UsageEndDeleted),
		record(id("quarter"), "ns-x", "quarter", quarter, quarter.Add(time.Hour), v1alpha1.UsageEndDeleted),
		record(alive.UID, alive.Namespace, alive.Name, old, time.Time{}, ""),
		record(id("orphan"), "ns-gone", "gone", old, time.Time{}, ""),
	} {
		stored, err := m.Put(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		// The API server dates these writes today, and the retention counts
		// from the write when it is later: the records are of other months.
		obj := &v1alpha1.GPUUsageRecord{}
		err = testReconciler.apiReader.Get(ctx, client.ObjectKey{Namespace: "opengpuaas", Name: string(r.UID)}, obj)
		if err == nil { // the CR store
			obj.ManagedFields = []metav1.ManagedFieldsEntry{{}}
			if err := testReconciler.client.Update(ctx, obj); err != nil {
				t.Fatal(err)
			}
			if stored, _, err = m.Get(ctx, r.UID); err != nil || !stored.Written.IsZero() {
				t.Fatalf("written %s, want not known (err %v)", stored.Written, err)
			}
		}
		ledger.Set(stored)
	}
	k := &billingKeeper{r: testReconciler, now: func() time.Time { return now }}
	k.run(ctx)

	if _, found, _ := m.Get(ctx, id("past")); found {
		t.Error("a record past retention was kept")
	}
	if _, found, _ := m.Get(ctx, id("within")); !found {
		t.Error("a record within retention was deleted")
	}
	// The ledger keeps the current and previous month only.
	for uid, want := range map[types.UID]bool{id("past"): false, id("quarter"): false, id("within"): true} {
		if _, found := ledger.Get(uid); found != want {
			t.Errorf("ledger has %s: %v, want %v", uid, found, want)
		}
	}
	if r, found, _ := m.Get(ctx, alive.UID); !found || r.Ended() || !r.Intervals[0].Open() {
		t.Errorf("the open record of a live reservation: %+v (found %v), want it open", r, found)
	}
	orphan, found, _ := m.Get(ctx, id("orphan"))
	if !found || orphan.EndReason != v1alpha1.UsageEndOrphaned || !orphan.Intervals[0].End.Equal(now) ||
		orphan.Intervals[0].CloseReason != v1alpha1.UsageCloseOrphaned {
		t.Errorf("orphan %+v (found %v), want closed at %s as Orphaned", orphan, found, now)
	}
}
