package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// memCluster is a small API server in memory: objects by kind and name, each
// with the version of its last write.
type memCluster struct {
	client.Client
	mu      sync.Mutex
	version int
	objs    map[string]client.Object
	lists   int
	fail    error
}

func memKey(obj client.Object) string {
	return fmt.Sprintf("%T/%s/%s", obj, obj.GetNamespace(), obj.GetName())
}

func (m *memCluster) put(objs ...client.Object) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.objs == nil {
		m.objs = map[string]client.Object{}
	}
	for _, o := range objs {
		m.version++
		o = o.DeepCopyObject().(client.Object)
		o.SetResourceVersion(strconv.Itoa(m.version))
		m.objs[memKey(o)] = o
	}
}

func (m *memCluster) drop(obj client.Object) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, memKey(obj))
}

// copyNow is a controller's copy of the cluster as it is now; it follows
// nothing until catchUp.
func (m *memCluster) copyNow() *memCluster {
	c := &memCluster{}
	c.catchUp(m)
	return c
}

func (m *memCluster) catchUp(from *memCluster) {
	from.mu.Lock()
	defer from.mu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objs = map[string]client.Object{}
	for k, o := range from.objs {
		m.objs[k] = o.DeepCopyObject().(client.Object)
	}
}

func (m *memCluster) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objs[fmt.Sprintf("%T/%s/%s", obj, key.Namespace, key.Name)]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
	}
	switch into := obj.(type) {
	case *resourcev1.ResourceClaim:
		o.(*resourcev1.ResourceClaim).DeepCopyInto(into)
	case *corev1.Namespace:
		o.(*corev1.Namespace).DeepCopyInto(into)
	default:
		return fmt.Errorf("get %T is not supported", obj)
	}
	return nil
}

func (m *memCluster) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lists++
	if m.fail != nil {
		return m.fail
	}
	var items []runtime.Object
	partial, isPartial := list.(*metav1.PartialObjectMetadataList)
	for _, o := range m.objs {
		kind := ""
		switch o.(type) {
		case *v1alpha1.GPUReservation:
			kind = "GPUReservationList"
		case *resourcev1.ResourceClaim:
			kind = "ResourceClaimList"
		case *v1alpha1.GPUPool:
			kind = "GPUPoolList"
		case *v1alpha1.GPUTeam:
			kind = "GPUTeamList"
		case *corev1.Namespace:
			kind = "NamespaceList"
		}
		switch {
		case isPartial && partial.Kind == kind:
			items = append(items, &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
				Namespace: o.GetNamespace(), Name: o.GetName(), UID: o.GetUID(), ResourceVersion: o.GetResourceVersion()}})
		case !isPartial && fmt.Sprintf("%T", list) == fmt.Sprintf("%TList", o):
			items = append(items, o.DeepCopyObject())
		}
	}
	return meta.SetList(list, items)
}

// freshReconciler is a reconciler, as far as a quota goes, over a copy of the
// cluster and the cluster itself.
func freshReconciler(copied, live client.Client) *GPUReservationReconciler {
	return &GPUReservationReconciler{
		client: copied, queues: newPoolQueues(true, 0), teamPublisher: NewTeamPublisher(nil, nil, types.NamespacedName{}), warned: &sync.Map{},
		fresh: newFreshCopy(copied, live),
	}
}

// TestQuotaNewControllerOldCopy: a controller fills a team's quota of two and
// goes; the next one starts with a copy from before. It decides nothing until
// its copy is as new as the cluster it found, and then refuses: two claims,
// not four.
func TestQuotaNewControllerOldCopy(t *testing.T) {
	const pool, team = "gate.example.com", "gate-team"
	limit := resource.MustParse("40Gi")
	cluster := &memCluster{}
	cluster.put(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "gate-a", Labels: map[string]string{teams.DefaultTeamKey: team}}})
	var requests []*v1alpha1.GPUReservation
	for i := range 8 {
		ga := queueAssignment(fmt.Sprintf("req-%d", i), pool, i, v1alpha1.PhasePending, v1alpha1.ReasonNoCapacity)
		ga.Namespace, ga.Spec.Memory = "gate-a", sliceOf("20Gi")
		requests = append(requests, &ga)
		cluster.put(&ga)
	}
	claims := 0
	// decide places ga when its team's quota allows it, as ensureClaim does.
	decide := func(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation) error {
		turn, v, err := r.enterPool(t.Context(), ga, pool, nil)
		if err != nil {
			return err
		}
		defer turn.done()
		req := quota.Request{Team: team, Pool: pool, Namespace: ga.Namespace, Memory: *ga.Spec.Memory}
		if quota.Check(req, quota.Limits{Team: &limit}, v.Held[team]).Allowed {
			claim := buildClaim(ga, pool, pool, nil)
			claim.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(ga, v1alpha1.GroupVersion.WithKind("GPUReservation"))}
			cluster.put(claim)
			turn.claimCreated(ga)
			claims++
		}
		return nil
	}

	old := cluster.copyNow()
	first, second := freshReconciler(cluster.copyNow(), cluster), freshReconciler(old, cluster)
	for _, ga := range requests[:4] {
		if err := decide(first, ga); err != nil {
			t.Fatal(err)
		}
	}
	if err := decide(second, requests[4]); !errors.Is(err, errCopyBehind) {
		t.Errorf("the new controller, over its old copy: %v, want %v", err, errCopyBehind)
	}
	old.catchUp(cluster)
	for _, ga := range requests[4:] {
		if err := decide(second, ga); err != nil {
			t.Errorf("once its copy is as new as the cluster: %v", err)
		}
	}
	if claims != 2 {
		t.Errorf("%d claims for a quota of 2", claims)
	}
}

// TestFreshCopy: when a new controller waits, and when it does not.
func TestFreshCopy(t *testing.T) {
	reservation := func(name string) *v1alpha1.GPUReservation {
		return &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: name, UID: types.UID(name)}}
	}
	claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "gpu", UID: "claim", Labels: map[string]string{LabelPartOf: PartOfValue}}}
	pool := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: "p", UID: "pool"}}
	team := &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: "t", UID: "team"}}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "ns"}}
	everything := []client.Object{reservation("one"), claim, pool, team, ns}
	start := func() (*memCluster, *memCluster, *freshCopy) {
		live := &memCluster{}
		live.put(everything...)
		copied := live.copyNow()
		return live, copied, newFreshCopy(copied, live)
	}

	t.Run("a copy as new as the cluster, asked once", func(t *testing.T) {
		live, _, f := start()
		for range 3 {
			if err := f.check(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		if live.lists != len(countedKinds) {
			t.Errorf("%d lists, want one for each of the %d kinds, once", live.lists, len(countedKinds))
		}
	})
	// The quota counts claims by reservation and team, the Lifetime limit the
	// state of the reservations; the limits are on the pool and the team.
	for _, obj := range everything {
		t.Run(fmt.Sprintf("an older version of %T", obj), func(t *testing.T) {
			live, copied, f := start()
			live.put(obj)
			if err := f.check(t.Context()); !errors.Is(err, errCopyBehind) {
				t.Fatalf("%v, want %v", err, errCopyBehind)
			}
			copied.catchUp(live)
			if err := f.check(t.Context()); err != nil {
				t.Errorf("once caught up: %v", err)
			}
		})
	}
	t.Run("a copy newer than what was read", func(t *testing.T) {
		_, copied, f := start()
		newer := pool.DeepCopy()
		newer.ResourceVersion = "999"
		copied.objs[memKey(newer)] = newer
		if err := f.check(t.Context()); err != nil {
			t.Error(err)
		}
	})
	t.Run("deleted while it waits", func(t *testing.T) {
		live, _, f := start()
		late := reservation("late")
		live.put(late)
		if err := f.check(t.Context()); !errors.Is(err, errCopyBehind) {
			t.Fatalf("%v, want %v", err, errCopyBehind)
		}
		live.drop(late)
		if err := f.check(t.Context()); err != nil {
			t.Errorf("what is gone holds the controller back: %v", err)
		}
	})
	t.Run("a cluster that never stops changing", func(t *testing.T) {
		live, copied, f := start()
		live.put(team)
		if err := f.check(t.Context()); !errors.Is(err, errCopyBehind) {
			t.Fatalf("%v, want %v", err, errCopyBehind)
		}
		copied.catchUp(live)
		live.put(pool, team, reservation("newer"))
		if err := f.check(t.Context()); err != nil {
			t.Errorf("the copy has all that the first look showed: %v", err)
		}
	})
	t.Run("a read that fails", func(t *testing.T) {
		live, _, f := start()
		live.fail = errors.New("no answer")
		f.now = func() time.Time { return time.Now().Add(time.Hour) }
		for range 3 {
			if err := f.check(t.Context()); err == nil || errors.Is(err, errCopyBehind) {
				t.Fatalf("%v, want the read error, however long it lasts", err)
			}
		}
		live.fail = nil
		if err := f.check(t.Context()); err != nil {
			t.Errorf("once the read works: %v", err)
		}
	})
	t.Run("never for ever", func(t *testing.T) {
		live, _, f := start()
		live.put(pool)
		now := time.Now()
		f.now = func() time.Time { return now }
		_ = f.check(t.Context())
		now = now.Add(freshCopyWait - time.Second)
		if err := f.check(t.Context()); !errors.Is(err, errCopyBehind) {
			t.Fatalf("%v, want %v", err, errCopyBehind)
		}
		now = now.Add(time.Second)
		if err := f.check(t.Context()); err != nil {
			t.Errorf("after %s: %v, want to go on", freshCopyWait, err)
		}
	})
}

// lateStart is a client whose copy shows no claim until open.
type lateStart struct {
	client.Client
	open *atomic.Bool
}

func (l lateStart) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*resourcev1.ResourceClaim); ok && !l.open.Load() {
		return apierrors.NewNotFound(resourcev1.Resource("resourceclaims"), key.Name)
	}
	return l.Client.Get(ctx, key, obj, opts...)
}

func (l lateStart) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*resourcev1.ResourceClaimList); ok && !l.open.Load() {
		return nil
	}
	return l.Client.List(ctx, list, opts...)
}

// TestNewControllerLateCopy: the running controller is replaced by one whose
// copy does not show the team's claim yet. A second request neither gets a
// GPU nor is refused, and a release goes through all the same; once the copy
// is there the request is refused over the quota.
func TestNewControllerLateCopy(t *testing.T) {
	serializeOff(t)
	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testDeviceClass, "20Gi"))
	ns, elsewhere := namespaceOfTeam(t, team), newNamespace(t, true)
	held := createAssignment(t, ns, "held", time.Hour)
	waitHeld(t, held)
	released := createAssignment(t, elsewhere, "released", time.Hour)
	waitHeld(t, released)

	open := &atomic.Bool{}
	testClient = func(c client.Client) client.Client { return lateStart{Client: c, open: open} }
	restartManager(t)
	testReconciler.setSerializePerPool(false)
	t.Cleanup(func() {
		open.Store(true)
		testClient = nil
		restartManager(t)
	})
	second := createAssignment(t, ns, "second", time.Hour)
	if err := k8sClient.Delete(testCtx(t), released); err != nil {
		t.Fatal(err)
	}
	eventually(t, waitTimeout, "released", func(ctx context.Context) (bool, string) {
		_, err := getAssignment(ctx, released)
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	time.Sleep(2 * freshCopyRetry) // long enough for several tries
	got, err := getAssignment(testCtx(t), second)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase == v1alpha1.PhaseFailed {
		t.Errorf("refused over a copy that is behind: %s", describe(got))
	}
	assertNoClaim(t, second)
	open.Store(true)
	waitForAssignment(t, second, "refused over the quota", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonOverQuota)
	})
	assertNoClaim(t, second)
}

// TestLeaseGivenUpAfterTheLastDecision: a controller that is stopped finishes
// what it decides before the next one gets the lease, with the options of
// cmd/controller. The next one's first look at the cluster thus shows all of
// it.
func TestLeaseGivenUpAfterTheLastDecision(t *testing.T) {
	var mu sync.Mutex
	var order []string
	note := func(what string) { mu.Lock(); order = append(order, what); mu.Unlock() }
	run := func(ctx context.Context, work manager.RunnableFunc) chan error {
		mgr, err := ctrl.NewManager(testCfg, ctrl.Options{
			Scheme: testScheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
			LeaderElection: true, LeaderElectionID: "lease-order", LeaderElectionNamespace: "default", LeaderElectionReleaseOnCancel: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := mgr.Add(work); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- mgr.Start(ctx) }()
		return done
	}
	firstCtx, stopFirst := context.WithCancel(context.Background())
	defer stopFirst()
	leads := make(chan struct{})
	first := run(firstCtx, func(ctx context.Context) error {
		close(leads)
		<-ctx.Done()
		time.Sleep(4 * time.Second) // longer than the others wait between two looks at the lease (2 s)
		note("the first ends its work")
		return nil
	})
	select {
	case <-leads:
	case <-time.After(30 * time.Second):
		t.Fatal("the first never leads")
	}
	secondCtx, stopSecond := context.WithCancel(context.Background())
	defer stopSecond()
	next := make(chan struct{})
	second := run(secondCtx, func(ctx context.Context) error {
		note("the second starts")
		close(next)
		<-ctx.Done()
		return nil
	})
	time.Sleep(time.Second)
	stopFirst()
	select {
	case <-next:
	case <-time.After(30 * time.Second):
		t.Fatal("the second never leads")
	}
	stopSecond()
	if err := errors.Join(<-first, <-second); err != nil {
		t.Error(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"the first ends its work", "the second starts"}; !slices.Equal(order, want) {
		t.Errorf("order %q, want %q", order, want)
	}
}

// TestLifetimeWaitsForTheCopy: the Lifetime limit is counted from the same
// copy, so a new controller activates nothing on one that is behind.
func TestLifetimeWaitsForTheCopy(t *testing.T) {
	cluster := &memCluster{}
	old := cluster.copyNow()
	cluster.put(&v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "active", UID: "active"}})
	r := freshReconciler(old, cluster)
	ga := queueAssignment("asks", "gate.example.com", 0, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
	_, _, d, err := r.decideLifetime(t.Context(), &ga, poolRulesState{team: "gate-team", access: pools.Access{Open: true}})
	if !errors.Is(err, errCopyBehind) || d.Allowed {
		t.Errorf("allowed %v, %v; want %v", d.Allowed, err, errCopyBehind)
	}
}
