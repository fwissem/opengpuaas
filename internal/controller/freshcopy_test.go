package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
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
		if o.GetUID() == "" { // the API server gives each object its own
			o.SetUID(types.UID(memKey(o)))
		}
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

// catchUpBut is catchUp, but that the copy still has obj as it had it.
func (m *memCluster) catchUpBut(from *memCluster, obj client.Object) {
	m.mu.Lock()
	kept, had := m.objs[memKey(obj)]
	m.mu.Unlock()
	m.catchUp(from)
	if had {
		m.mu.Lock()
		m.objs[memKey(obj)] = kept
		m.mu.Unlock()
	}
}

func (m *memCluster) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	kind := fmt.Sprintf("%T", obj)
	partial, isPartial := obj.(*metav1.PartialObjectMetadata)
	if isPartial {
		kind = "*v1." + partial.Kind
	}
	o, ok := m.objs[fmt.Sprintf("%s/%s/%s", kind, key.Namespace, key.Name)]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
	}
	if isPartial {
		partial.SetUID(o.GetUID())
		partial.SetGeneration(o.GetGeneration())
		partial.SetAnnotations(o.GetAnnotations())
		return nil
	}
	switch into := obj.(type) {
	case *resourcev1.ResourceClaim:
		o.(*resourcev1.ResourceClaim).DeepCopyInto(into)
	case *corev1.Pod:
		o.(*corev1.Pod).DeepCopyInto(into)
	case *corev1.Namespace:
		o.(*corev1.Namespace).DeepCopyInto(into)
	case *v1alpha1.GPUPoolClass:
		o.(*v1alpha1.GPUPoolClass).DeepCopyInto(into)
	case *v1alpha1.GPUPool:
		o.(*v1alpha1.GPUPool).DeepCopyInto(into)
	case *resourcev1.DeviceClass:
		o.(*resourcev1.DeviceClass).DeepCopyInto(into)
	case *v1alpha1.GPUReservation:
		o.(*v1alpha1.GPUReservation).DeepCopyInto(into)
	default:
		return fmt.Errorf("get %T is not supported", obj)
	}
	return nil
}

func (m *memCluster) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	asked := (&client.ListOptions{}).ApplyOptions(opts)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lists++
	if m.fail != nil {
		return m.fail
	}
	var items []runtime.Object
	partial, isPartial := list.(*metav1.PartialObjectMetadataList)
	for _, o := range m.objs {
		if asked.LabelSelector != nil && !asked.LabelSelector.Matches(labels.Set(o.GetLabels())) {
			continue
		}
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
	list.SetResourceVersion(strconv.Itoa(m.version))
	return meta.SetList(list, items)
}

// freshReconciler is a reconciler, as far as a quota goes, over a copy of the
// cluster and the cluster itself.
func freshReconciler(copied, live client.Client) *GPUReservationReconciler {
	return &GPUReservationReconciler{
		client: copied, queues: newPoolQueues(true, 0), teamPublisher: NewTeamPublisher(nil, nil, types.NamespacedName{}), warned: &sync.Map{},
		fresh: newFreshCopy(copied, live), apiReader: live,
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
	now := time.Now()
	second.fresh.now = func() time.Time { return now }
	for _, ga := range requests[:4] {
		if err := decide(first, ga); err != nil {
			t.Fatal(err)
		}
	}
	if err := decide(second, requests[4]); !errors.Is(err, errCopyBehind) {
		t.Errorf("the new controller, over its old copy: %v, want %v", err, errCopyBehind)
	}
	// However long it lasts: a decision on a copy known to be old gives a
	// team more than its quota.
	for range 3 {
		now = now.Add(time.Hour)
		if err := decide(second, requests[4]); !errors.Is(err, errCopyBehind) {
			t.Errorf("hours later, over its old copy: %v, want %v", err, errCopyBehind)
		}
	}
	old.catchUp(cluster)
	now = now.Add(time.Minute)
	for _, ga := range requests[4:] {
		if err := decide(second, ga); err != nil {
			t.Errorf("once its copy is as new as the cluster: %v", err)
		}
	}
	if claims != 2 {
		t.Errorf("%d claims for a quota of 2", claims)
	}
}

// TestQuotaAfterLiveReads: a request that was read from the API server while
// the copy was behind is decided, once it is not, on the copy again. What the
// controller remembers of its own claims goes with the copy: forgotten because
// the API server shows them, they would be counted by nobody.
func TestQuotaAfterLiveReads(t *testing.T) {
	const pool, team = "gate.example.com", "gate-team"
	limit := resource.MustParse("40Gi")
	cluster := &memCluster{}
	cluster.put(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "gate-a", Labels: map[string]string{teams.DefaultTeamKey: team}}})
	var requests []*v1alpha1.GPUReservation
	for i := range 4 {
		ga := queueAssignment(fmt.Sprintf("req-%d", i), pool, i, v1alpha1.PhasePending, v1alpha1.ReasonNoCapacity)
		ga.Namespace, ga.Spec.Memory = "gate-a", sliceOf("20Gi")
		requests = append(requests, &ga)
		cluster.put(&ga)
	}
	r, claims := freshReconciler(cluster.copyNow(), cluster), 0 // the copy sees no claim made here
	for i, ga := range requests {
		rr := *r
		if i == 1 {
			rr.client = liveReads{Client: r.client, live: cluster}
		}
		turn, v, err := rr.enterPool(t.Context(), ga, pool, nil)
		if err != nil {
			t.Fatal(err)
		}
		req := quota.Request{Team: team, Pool: pool, Namespace: ga.Namespace, Memory: *ga.Spec.Memory}
		if quota.Check(req, quota.Limits{Team: &limit}, v.Held[team]).Allowed {
			claim := buildClaim(ga, pool, pool, nil)
			claim.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(ga, v1alpha1.GroupVersion.WithKind("GPUReservation"))}
			cluster.put(claim)
			turn.claimCreated(ga)
			claims++
		}
		turn.done()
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
	// start is a cluster, a complete copy of it and a check with a clock of
	// its own: each call of look comes a retry after the one before.
	start := func(t *testing.T) (live, copied *memCluster, look func(time.Duration) error) {
		t.Helper()
		live = &memCluster{}
		live.put(everything...)
		copied = live.copyNow()
		f, now := newFreshCopy(copied, live), time.Now()
		f.now = func() time.Time { return now }
		return live, copied, func(after time.Duration) error {
			now = now.Add(after)
			return f.check(t.Context())
		}
	}
	behind := func(t *testing.T, what string, err error) {
		t.Helper()
		if !errors.Is(err, errCopyBehind) {
			t.Fatalf("%s: %v, want %v", what, err, errCopyBehind)
		}
	}
	decides := func(t *testing.T, what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v, want to decide", what, err)
		}
	}

	t.Run("a complete copy, asked once", func(t *testing.T) {
		live, _, look := start(t)
		for range 3 {
			decides(t, "complete", look(freshCopyRetry))
		}
		if live.lists != len(countedKinds) {
			t.Errorf("%d lists, want one for each of the %d kinds, once", live.lists, len(countedKinds))
		}
	})
	// The quota counts claims by reservation and team, the Lifetime limit the
	// state of the reservations; the limits are on the pool and the team.
	for _, obj := range everything {
		t.Run(fmt.Sprintf("an older version of %T", obj), func(t *testing.T) {
			live, copied, look := start(t)
			live.put(obj)
			behind(t, "older", look(0))
			copied.catchUp(live)
			decides(t, "caught up", look(freshCopyRetry))
		})
		t.Run(fmt.Sprintf("%T is gone and the copy still has it", obj), func(t *testing.T) {
			live, copied, look := start(t)
			live.drop(obj)
			live.put(reservation("another")) // the version of the look is past the deletion
			copied.put(reservation("unrelated"))
			copied.catchUpBut(live, obj)
			behind(t, "one too many", look(0))
			copied.catchUp(live)
			decides(t, "caught up", look(freshCopyRetry))
		})
	}
	t.Run("a copy newer than the look", func(t *testing.T) {
		_, copied, look := start(t)
		changed, made := pool.DeepCopy(), reservation("made after the look")
		changed.ResourceVersion, made.ResourceVersion = "998", "999"
		copied.objs[memKey(changed)], copied.objs[memKey(made)] = changed, made
		decides(t, "newer", look(0))
	})
	t.Run("a claim that is not ours", func(t *testing.T) {
		live, copied, look := start(t)
		other := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "other", UID: "other"}}
		live.put(other)
		copied.catchUp(live)
		decides(t, "a copy that holds it too", look(0))
	})
	t.Run("deleted while it waits", func(t *testing.T) {
		live, _, look := start(t)
		late := reservation("late")
		live.put(late)
		behind(t, "one missing", look(0))
		live.drop(late)
		decides(t, "what is gone", look(freshCopyRetry))
	})
	t.Run("a cluster that never stops changing", func(t *testing.T) {
		live, copied, look := start(t)
		live.put(team)
		behind(t, "older", look(0))
		copied.catchUp(live)
		live.put(pool, team, reservation("newer"))
		live.drop(claim)
		decides(t, "the copy has all that the first look showed", look(freshCopyRetry))
	})
	t.Run("a read that fails", func(t *testing.T) {
		live, _, look := start(t)
		live.fail = errors.New("no answer")
		for range 3 {
			if err := look(freshCopyWait); err == nil || errors.Is(err, errCopyBehind) {
				t.Fatalf("%v, want the read error, however long it lasts", err)
			}
		}
		live.fail = nil
		decides(t, "once the read works", look(freshCopyLateRetry))
	})
	t.Run("a watch that is dead for hours and comes back", func(t *testing.T) {
		live, copied, look := start(t)
		for i := range 5 * 60 {
			live.put(pool, reservation(fmt.Sprintf("r-%d", i)))
			behind(t, fmt.Sprintf("minute %d", i), look(time.Minute))
		}
		copied.catchUp(live)
		decides(t, "back", look(time.Minute))
	})
	t.Run("made and deleted between two looks", func(t *testing.T) {
		live, copied, look := start(t)
		live.put(pool)
		behind(t, "older", look(0))
		short := reservation("short")
		live.put(short)
		copied.catchUp(live)
		live.drop(short)
		decides(t, "it came after the first look", look(freshCopyRetry))
	})
	t.Run("made and deleted before a later first look", func(t *testing.T) {
		live, copied, look := start(t)
		live.put(pool)
		behind(t, "older", look(0))
		behind(t, "still", look(time.Minute)) // the next look starts again
		short := reservation("short")
		live.put(short)
		copied.catchUp(live)
		live.drop(short)
		live.put(reservation("another")) // the version of the look is past the deletion
		behind(t, "it is gone and the copy has it", look(time.Minute))
		copied.catchUp(live)
		decides(t, "the copy dropped it", look(time.Minute))
	})
	// A copy that works but is always late, on a cluster that never stops
	// changing: a look that starts again too often would never be reached.
	t.Run("a copy that is always 100 seconds late", func(t *testing.T) {
		live, copied, look := start(t)
		var past []*memCluster
		for i := range 3600 {
			live.put(team, reservation(fmt.Sprintf("r-%d", i)))
			if i > 5 {
				live.drop(reservation(fmt.Sprintf("r-%d", i-5)))
			}
			if past = append(past, live.copyNow()); len(past) > 100 {
				copied.catchUp(past[0])
				past = past[1:]
			}
			err := look(time.Second)
			if err == nil {
				if i < 100 {
					t.Errorf("decided after %d s, before the copy had the first look", i)
				}
				return
			}
			behind(t, "late", err)
		}
		t.Error("no decision in an hour")
	})
	t.Run("500 requests over a dead watch", func(t *testing.T) {
		live, copied, look := start(t)
		live.put(pool)
		for range 3600 {
			behind(t, "the first of the second", look(time.Second))
			for range 5 {
				behind(t, "another", look(0))
			}
		}
		if most := (60 + 360 + 10) * len(countedKinds); live.lists > most {
			t.Errorf("%d lists in an hour, want at most %d", live.lists, most)
		}
		copied.catchUp(live)
		_ = look(time.Minute)
		for range 500 {
			decides(t, "one of 500", look(0))
		}
	})
	t.Run("one look a second, however many wait", func(t *testing.T) {
		live, _, look := start(t)
		live.put(pool)
		for range 500 {
			behind(t, "one of 500", look(0))
		}
		if live.lists > len(countedKinds) {
			t.Errorf("%d lists for 500 requests in the same second, want at most %d", live.lists, len(countedKinds))
		}
	})
}

// panicOnce panics at its first list.
type panicOnce struct {
	client.Reader
	did *atomic.Bool
}

func (p panicOnce) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if !p.did.Swap(true) {
		panic("the first look")
	}
	return p.Reader.List(ctx, list, opts...)
}

// TestFreshCopyAfterAPanic: a look that panics stops neither the controller
// nor every later request.
func TestFreshCopyAfterAPanic(t *testing.T) {
	f, now := newFreshCopy(&memCluster{}, panicOnce{Reader: &memCluster{}, did: &atomic.Bool{}}), time.Now()
	f.now = func() time.Time { return now }
	if err := f.check(t.Context()); err == nil || errors.Is(err, errCopyBehind) || !strings.Contains(err.Error(), "the first look") {
		t.Errorf("the look that panics: %v, want its panic as an error", err)
	}
	now = now.Add(freshCopyRetry)
	if err := f.check(t.Context()); err != nil {
		t.Errorf("the look after the panic: %v, want to decide", err)
	}
}

// TestFreshCopyLate: after a minute the requests are told why they wait, in
// their own status, and come back less often. The waiting list keeps its place.
func TestFreshCopyLate(t *testing.T) {
	live := &memCluster{}
	copied := live.copyNow()
	live.put(&v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: "p"}})
	r, now := freshReconciler(copied, live), time.Now()
	r.fresh.now = func() time.Time { return now }
	fresh := v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "new"}}
	waits := queueAssignment("waits", "p", 1, v1alpha1.PhasePending, v1alpha1.ReasonNoCapacity)
	ask := func(ga *v1alpha1.GPUReservation) time.Duration {
		t.Helper()
		err := r.fresh.check(t.Context())
		if !errors.Is(err, errCopyBehind) {
			t.Fatalf("%v, want %v", err, errCopyBehind)
		}
		return r.copyBehind(t.Context(), ga, err)
	}
	if after := ask(&fresh); after != freshCopyRetry || fresh.Status.Phase != "" {
		t.Errorf("at first: again after %s, phase %q; want %s and nothing said", after, fresh.Status.Phase, freshCopyRetry)
	}
	now = now.Add(freshCopyWait)
	for _, ga := range []*v1alpha1.GPUReservation{&fresh, &waits} {
		if after := ask(ga); after != freshCopyLateRetry {
			t.Errorf("after a minute: %q again after %s, want %s", ga.Name, after, freshCopyLateRetry)
		}
	}
	c := meta.FindStatusCondition(fresh.Status.Conditions, v1alpha1.ConditionReserved)
	if fresh.Status.Phase != v1alpha1.PhasePending || c == nil || c.Reason != v1alpha1.ReasonQueued || c.Message != copyLateText {
		t.Errorf("phase %q, condition %+v; want Pending and %q", fresh.Status.Phase, c, copyLateText)
	}
	if !OnWaitingList(&waits) {
		t.Errorf("the member of the waiting list lost its place: %+v", waits.Status)
	}
	// One that holds a GPU, one refused for good, and one whose claim only
	// the API server has are told nothing.
	runs := queueAssignment("runs", "p", 2, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
	setCondition(&runs, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, "reserved")
	inGrace := *runs.DeepCopy()
	inGrace.Status.Phase = v1alpha1.PhaseExpired
	refused := queueAssignment("refused", "p", 3, v1alpha1.PhaseFailed, v1alpha1.ReasonOverQuota)
	claimed := queueAssignment("claimed", "p", 4, v1alpha1.PhasePending, v1alpha1.ReasonWaitingForAllocation)
	live.put(&resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: claimed.Namespace, Name: ClaimName(claimed.Name)}})
	for _, ga := range []*v1alpha1.GPUReservation{&runs, &inGrace, &refused, &claimed} {
		before := ga.DeepCopy()
		ask(ga)
		if !equality.Semantic.DeepEqual(before.Status, ga.Status) {
			t.Errorf("%s in phase %q was changed: %+v", ga.Name, before.Status.Phase, ga.Status)
		}
	}
}

// TestFreshCopyRun: the look goes on without a request, and the metric of the
// alert says whether requests are held.
func TestFreshCopyRun(t *testing.T) {
	live := &memCluster{}
	copied := live.copyNow()
	live.put(&v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: "p"}})
	f, done := newFreshCopy(copied, live), make(chan error, 1)
	go func() { done <- f.run(t.Context()) }()
	held := func(want float64) {
		t.Helper()
		eventually(t, 5*time.Second, "the metric", func(context.Context) (bool, string) {
			var m dto.Metric
			if err := requestsHeld.Write(&m); err != nil {
				t.Fatal(err)
			}
			return m.GetGauge().GetValue() == want, fmt.Sprintf("%v, want %v", m.GetGauge().GetValue(), want)
		})
	}
	held(1)
	copied.catchUp(live)
	held(0)
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// stuckReader answers no list until its context ends.
type stuckReader struct {
	client.Reader
	asked chan struct{}
}

func (s stuckReader) List(ctx context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	s.asked <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}

// TestFreshCopyHoldsOneWorker: while one worker waits for an answer of the
// API server, the other goes on with its work, a release for example.
func TestFreshCopyHoldsOneWorker(t *testing.T) {
	asked := make(chan struct{}, 10)
	f := newFreshCopy(&memCluster{}, stuckReader{asked: asked})
	first, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- f.check(first) }()
	<-asked
	answer := make(chan error, 1)
	go func() { answer <- f.check(t.Context()) }()
	select {
	case err := <-answer:
		if !errors.Is(err, errCopyBehind) {
			t.Errorf("the second worker: %v, want %v", err, errCopyBehind)
		}
	case <-time.After(2 * time.Second):
		t.Error("the second worker waits for the answer the first one asked for")
	}
	stop()
	if err := <-done; err == nil || errors.Is(err, errCopyBehind) {
		t.Errorf("the first worker: %v, want the read error", err)
	}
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
// GPU nor is refused, however long that lasts, and releases and renewals go
// through all the same; once the copy is there the request is refused over the
// quota.
func TestNewControllerLateCopy(t *testing.T) {
	serializeOff(t)
	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testDeviceClass, "20Gi"))
	ns, elsewhere := namespaceOfTeam(t, team), newNamespace(t, true)
	held := createAssignment(t, ns, "held", time.Hour)
	waitHeld(t, held)
	released, kept := createAssignment(t, elsewhere, "released", time.Hour), createAssignment(t, elsewhere, "kept", time.Hour)
	waitHeld(t, released)
	waitHeld(t, kept)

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

	// An hour later it still places nobody, and says so. What runs is not
	// touched: a release and a renewal go through.
	testReconciler.fresh.mu.Lock()
	testReconciler.fresh.since = testReconciler.fresh.since.Add(-time.Hour)
	testReconciler.fresh.mu.Unlock()
	waitForAssignment(t, second, "told why it waits", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved)
		return g.Status.Phase == v1alpha1.PhasePending && c != nil && c.Message == copyLateText
	})
	assertNoClaim(t, second)
	if err := updateAssignment(testCtx(t), kept, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
	}); err != nil {
		t.Fatal(err)
	}
	waitForAssignment(t, kept, "renewed", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt != nil && time.Until(g.Status.ExpiresAt.Time) > 90*time.Minute
	})
	if err := k8sClient.Delete(testCtx(t), kept); err != nil {
		t.Fatal(err)
	}
	eventually(t, waitTimeout, "released an hour later", func(ctx context.Context) (bool, string) {
		_, err := getAssignment(ctx, kept)
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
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
// copy, so a new controller activates nothing on one that is behind. It says
// so once and looks again in a second; it is no error.
func TestLifetimeWaitsForTheCopy(t *testing.T) {
	cluster := &memCluster{}
	old := cluster.copyNow()
	cluster.put(&v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "active", UID: "active"}})
	r := freshReconciler(old, cluster)
	events := record.NewFakeRecorder(10)
	r.recorder = events
	ga := queueAssignment("asks", "gate.example.com", 0, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
	setCondition(&ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, "reserved")
	ga.Spec.Kind = v1alpha1.KindLifetime
	ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "an administrator"}
	ga.Status.ExpiresAt = &metav1.Time{Time: time.Now().Add(time.Hour)}
	rules := poolRulesState{team: "gate-team", access: pools.Access{Open: true}}
	for range 3 {
		got, err := r.applyLifetime(t.Context(), &ga, "", rules, time.Now())
		if err != nil || got.activated || got.requeue != freshCopyRetry {
			t.Fatalf("outcome %+v, %v; want to look again after %s, without an error", got, err, freshCopyRetry)
		}
	}
	if n := len(events.Events); n != 1 {
		t.Errorf("%d events, want the approval once", n)
	}
	// After a minute it comes back less often, as the requests do.
	r.fresh.mu.Lock()
	r.fresh.since = r.fresh.since.Add(-freshCopyWait)
	r.fresh.mu.Unlock()
	if got, err := r.applyLifetime(t.Context(), &ga, "", rules, time.Now()); err != nil || got.requeue != freshCopyLateRetry {
		t.Errorf("after a minute: %+v, %v; want again after %s", got, err, freshCopyLateRetry)
	}
	// What it was told before stays, or the same warning comes again after.
	for _, reason := range []string{v1alpha1.ReasonOverLifetimeLimit, v1alpha1.ReasonNotRenewable} {
		setCondition(&ga, v1alpha1.ConditionLifetime, metav1.ConditionFalse, reason, "told before")
		if _, err := r.applyLifetime(t.Context(), &ga, "", rules, time.Now()); err != nil {
			t.Fatal(err)
		}
		if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionLifetime); c.Reason != reason || c.Message != "told before" {
			t.Errorf("condition %s %q, want %s as it was", c.Reason, c.Message, reason)
		}
	}
}
