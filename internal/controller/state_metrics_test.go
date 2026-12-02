package controller

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// listReader is a cache that holds fixed lists of namespaces, assignments
// and quotas.
type listReader struct {
	namespaces  []corev1.Namespace
	assignments []v1alpha1.GPUReservation
	quotas      []corev1.ResourceQuota
}

func (r *listReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return fmt.Errorf("Get is not supported")
}

func (r *listReader) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	o := &client.ListOptions{}
	o.ApplyOptions(opts)
	sel := o.LabelSelector
	if sel == nil {
		sel = labels.Everything()
	}
	switch l := list.(type) {
	case *corev1.NamespaceList:
		for _, ns := range r.namespaces {
			if sel.Matches(labels.Set(ns.Labels)) {
				l.Items = append(l.Items, ns)
			}
		}
	case *v1alpha1.GPUReservationList:
		l.Items = append(l.Items, r.assignments...)
	case *corev1.ResourceQuotaList:
		l.Items = append(l.Items, r.quotas...)
	default:
		return fmt.Errorf("list %T is not supported", list)
	}
	return nil
}

// series returns the series of a registry's family as "labels=value", the
// labels as "k=v,k=v" in name order.
func series(t *testing.T, reg *prometheus.Registry, name string) []string {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	var out []string
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			out = append(out, fmt.Sprintf("%s=%g", labelString(m), m.GetGauge().GetValue()))
		}
	}
	slices.Sort(out)
	return out
}

func labelString(m *dto.Metric) string {
	var s string
	for i, l := range m.GetLabel() {
		if i > 0 {
			s += ","
		}
		s += l.GetName() + "=" + l.GetValue()
	}
	return s
}

const (
	stateTestPool  = "state-a.example.com"
	stateTestPoolB = "state-b.example.com"
	stateTestLabel = "gpu.example.com/team"
)

// stateNamespace is a namespace with a team (its own name) when teamed.
func stateNamespace(name string, teamed bool) corev1.Namespace {
	ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if teamed {
		ns.Labels = map[string]string{stateTestLabel: name}
	}
	return ns
}

// stateKeys are the team keys of the state tests.
func stateKeys() (teams.Keys, bool) { return teams.Keys{Team: stateTestLabel}, true }

// stateAssignment is an admitted assignment of the pool and memory, in the
// phase, ending at expires (none when zero).
func stateAssignment(ns, name, pool, memory string, phase v1alpha1.GPUReservationPhase, expires time.Time) v1alpha1.GPUReservation {
	ga := v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Finalizers: []string{Finalizer}},
		Spec:       v1alpha1.GPUReservationSpec{Pool: pool, Memory: resource.MustParse(memory)},
		Status:     v1alpha1.GPUReservationStatus{Phase: phase},
	}
	if !expires.IsZero() {
		ga.Status.ExpiresAt = &metav1.Time{Time: expires}
	}
	return ga
}

func deviceQuota(ns, name string, hard, used map[string]int64, scoped bool) corev1.ResourceQuota {
	q := corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	q.Status.Hard, q.Status.Used = corev1.ResourceList{}, corev1.ResourceList{}
	for pool, n := range hard {
		q.Status.Hard[quotaResource(pool)] = *resource.NewQuantity(n, resource.DecimalSI)
	}
	for pool, n := range used {
		q.Status.Used[quotaResource(pool)] = *resource.NewQuantity(n, resource.DecimalSI)
	}
	if scoped {
		q.Spec.Scopes = []corev1.ResourceQuotaScope{corev1.ResourceQuotaScopeBestEffort}
	}
	return q
}

// TestStateCollector checks the gauges computed from the cache: the
// assignments by phase, pool, size and namespace, the expiring and expired
// counts, and the device quotas.
func TestStateCollector(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	setPublishedSizes(stateTestPool, []resource.Quantity{resource.MustParse("10Gi"), resource.MustParse("20Gi")})
	setPublishedSizes(stateTestPoolB, []resource.Quantity{resource.MustParse("40Gi")})
	t.Cleanup(func() {
		setPublishedSizes(stateTestPool, nil)
		setPublishedSizes(stateTestPoolB, nil)
	})

	deleted := stateAssignment("team-x", "deleted", stateTestPool, "20Gi", v1alpha1.PhaseReleasing, now.Add(-time.Hour))
	deleted.DeletionTimestamp = &metav1.Time{Time: now}
	failed := stateAssignment("team-x", "failed", stateTestPool, "20Gi", v1alpha1.PhaseFailed, now.Add(-time.Hour))
	refused := stateAssignment("outside", "refused", stateTestPool, "20Gi", v1alpha1.PhaseFailed, time.Time{})
	refused.Finalizers = nil
	unreconciled := stateAssignment("team-x", "new", stateTestPool, "20Gi", "", time.Time{})
	unreconciled.Finalizers = nil
	reader := &listReader{
		namespaces: []corev1.Namespace{
			stateNamespace("team-x", true), stateNamespace("team-y", true),
			// No team any more, with an admitted assignment still reserved.
			stateNamespace("left-team", false),
			// An empty team label is no team.
			{ObjectMeta: metav1.ObjectMeta{Name: "outside", Labels: map[string]string{stateTestLabel: ""}}},
		},
		assignments: []v1alpha1.GPUReservation{
			// Ends in exactly three days: expiring.
			stateAssignment("team-x", "a", stateTestPool, "20Gi", v1alpha1.PhaseReserved, now.Add(ExpiringWindow)),
			// A second later than that: not expiring yet.
			stateAssignment("team-x", "b", stateTestPool, "20480Mi", v1alpha1.PhaseReserved, now.Add(ExpiringWindow+time.Second)),
			// Ends now: expired, not expiring.
			stateAssignment("team-x", "c", stateTestPool, "10Gi", v1alpha1.PhaseExpired, now),
			// A second left: expiring.
			stateAssignment("team-x", "d", stateTestPool, "10Gi", v1alpha1.PhasePending, now.Add(time.Second)),
			// A size the pool does not publish.
			stateAssignment("team-y", "e", stateTestPool, "15Gi", v1alpha1.PhasePending, now.Add(time.Hour)),
			// A pool the controller does not offer.
			stateAssignment("team-y", "f", "other.example.com", "20Gi", v1alpha1.PhaseFailed, time.Time{}),
			stateAssignment("left-team", "g", stateTestPoolB, "40Gi", v1alpha1.PhaseReserved, now.Add(-time.Minute)),
			deleted, failed, refused, unreconciled,
		},
		quotas: []corev1.ResourceQuota{
			deviceQuota("team-x", "gpu", map[string]int64{stateTestPool: 4, stateTestPoolB: 1}, map[string]int64{stateTestPool: 3, stateTestPoolB: 0}, false),
			// A smaller limit binds.
			deviceQuota("team-x", "gpu-tight", map[string]int64{stateTestPool: 2}, map[string]int64{stateTestPool: 2}, false),
			// Scoped quotas never charge claims.
			deviceQuota("team-y", "scoped", map[string]int64{stateTestPool: 1}, nil, true),
			// Usage not computed yet: only the limit.
			deviceQuota("team-y", "gpu", map[string]int64{stateTestPoolB: 2}, nil, false),
			deviceQuota("outside", "gpu", map[string]int64{stateTestPool: 9}, map[string]int64{stateTestPool: 0}, false),
		},
	}
	c := &stateCollector{now: func() time.Time { return now }}
	c.setSource(&stateSource{reader: reader, pools: []string{stateTestPool, stateTestPoolB}, keys: stateKeys})
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(c)

	a, b := stateTestPool, stateTestPoolB
	check := func(name string, want []string) {
		t.Helper()
		slices.Sort(want)
		if got := series(t, reg, name); !slices.Equal(got, want) {
			t.Errorf("%s:\n got  %v\n want %v", name, got, want)
		}
	}
	check(metricAssignments, []string{
		"namespace=left-team,phase=Reserved,pool=" + b + ",size=40Gi=1",
		"namespace=team-x,phase=Expired,pool=" + a + ",size=10Gi=1",
		"namespace=team-x,phase=Failed,pool=" + a + ",size=20Gi=1",
		"namespace=team-x,phase=None,pool=" + a + ",size=20Gi=1",
		"namespace=team-x,phase=Pending,pool=" + a + ",size=10Gi=1",
		"namespace=team-x,phase=Releasing,pool=" + a + ",size=20Gi=1",
		"namespace=team-x,phase=Reserved,pool=" + a + ",size=20Gi=2",
		"namespace=team-y,phase=Failed,pool=unknown,size=unknown=1",
		"namespace=team-y,phase=Pending,pool=" + a + ",size=unknown=1",
	})
	check(metricAssignmentsExpiring, []string{
		"namespace=left-team,pool=" + b + "=0",
		"namespace=team-x,pool=" + a + "=2",
		"namespace=team-y,pool=" + a + "=1",
	})
	check(metricAssignmentsExpired, []string{
		"namespace=left-team,pool=" + b + "=1",
		"namespace=team-x,pool=" + a + "=1",
		"namespace=team-y,pool=" + a + "=0",
	})
	check(metricQuotaHard, []string{
		"namespace=team-x,pool=" + a + "=2",
		"namespace=team-x,pool=" + b + "=1",
		"namespace=team-y,pool=" + b + "=2",
	})
	check(metricQuotaUsed, []string{
		"namespace=team-x,pool=" + a + "=2",
		"namespace=team-x,pool=" + b + "=0",
	})

	// A day later the expiring assignments have ended and b is expiring.
	now = now.Add(24 * time.Hour)
	check(metricAssignmentsExpiring, []string{
		"namespace=left-team,pool=" + b + "=0",
		"namespace=team-x,pool=" + a + "=2",
		"namespace=team-y,pool=" + a + "=0",
	})
	check(metricAssignmentsExpired, []string{
		"namespace=left-team,pool=" + b + "=1",
		"namespace=team-x,pool=" + a + "=2",
		"namespace=team-y,pool=" + a + "=1",
	})
}

// TestStateCollectorWaitsForLeadership checks that a replica that does not
// lead serves no assignment series, and one without a cache neither.
func TestStateCollectorWaitsForLeadership(t *testing.T) {
	reader := &listReader{
		namespaces:  []corev1.Namespace{stateNamespace("team-x", true)},
		assignments: []v1alpha1.GPUReservation{stateAssignment("team-x", "a", stateTestPool, "20Gi", v1alpha1.PhasePending, time.Time{})},
	}
	elected := make(chan struct{})
	c := &stateCollector{now: time.Now}
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(c)
	if got := series(t, reg, metricAssignments); len(got) != 0 {
		t.Errorf("without a source: %v, want none", got)
	}
	c.setSource(&stateSource{reader: reader, pools: []string{stateTestPool}, keys: stateKeys, elected: elected})
	if got := series(t, reg, metricAssignments); len(got) != 0 {
		t.Errorf("before the election: %v, want none", got)
	}
	close(elected)
	if got, want := series(t, reg, metricAssignments), []string{"namespace=team-x,phase=Pending,pool=" + stateTestPool + ",size=unknown=1"}; !slices.Equal(got, want) {
		t.Errorf("once elected: %v, want %v", got, want)
	}
}

// TestRecordPoolPublishesSizes checks that the size label follows the sizes
// a pool refresh records, and that a forgotten pool has none.
func TestRecordPoolPublishesSizes(t *testing.T) {
	const pool = "state-sizes.example.com"
	recordPool(&inventory.Pool{Name: pool, Sizes: []inventory.Size{{Memory: resource.MustParse("20Gi"), Total: 1}}})
	if got := sizeLabel(pool, resource.MustParse("20480Mi")); got != "20Gi" {
		t.Errorf("size of 20480Mi = %q, want 20Gi", got)
	}
	if got := sizeLabel(pool, resource.MustParse("10Gi")); got != labelUnknown {
		t.Errorf("size of 10Gi = %q, want %s", got, labelUnknown)
	}
	forgetPool(pool)
	if got := sizeLabel(pool, resource.MustParse("20Gi")); got != labelUnknown {
		t.Errorf("size after forgetPool = %q, want %s", got, labelUnknown)
	}
}

// TestReservedAfter checks when the time to reserved is observed: on the
// reconcile that makes the assignment reserved only, not on the next one,
// and not on a restarted controller's first look at a reserved assignment;
// and only once the status is written.
func TestReservedAfter(t *testing.T) {
	created := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.Time{Time: created}}}
	meta.SetStatusCondition(&ga.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonWaitingForAllocation,
		LastTransitionTime: metav1.Time{Time: created.Add(time.Second)},
	})
	wasReserved := meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if _, ok := reservedAfter(ga, wasReserved); ok {
		t.Errorf("observed while pending")
	}

	// The reconcile that reserves: once.
	meta.SetStatusCondition(&ga.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonReserved,
		LastTransitionTime: metav1.Time{Time: created.Add(90 * time.Second)},
	})
	if d, ok := reservedAfter(ga, wasReserved); !ok || d != 90*time.Second {
		t.Errorf("on the transition: %s, %v, want 1m30s, true", d, ok)
	}

	// The next reconcile, and a restarted controller, start from the
	// Reserved condition: nothing.
	wasReserved = meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if _, ok := reservedAfter(ga, wasReserved); ok {
		t.Errorf("observed again on a reconcile of a reserved assignment")
	}

	// Applied with the status write: not when it fails, once when it works.
	const pool = "state-histogram.example.com"
	count := func() uint64 {
		t.Helper()
		m := &dto.Metric{}
		if err := timeToReserved.WithLabelValues(pool).(prometheus.Histogram).Write(m); err != nil {
			t.Fatal(err)
		}
		return m.GetHistogram().GetSampleCount()
	}
	for _, write := range []struct {
		dropped bool
		want    uint64
	}{{true, 0}, {false, 1}} {
		buf := &eventBuffer{target: nil}
		r := &GPUReservationReconciler{events: buf}
		r.count(func() { observeTimeToReserved(pool, 90*time.Second) })
		buf.committed, buf.dropped = !write.dropped, write.dropped
		buf.flush(nil)
		if got := count(); got != write.want {
			t.Errorf("status write dropped=%v: count %d, want %d", write.dropped, got, write.want)
		}
	}
}

// reservedCount is the number of observations of the time to reserved of the
// pool in the registry the manager serves.
func reservedCount(t *testing.T, pool string) uint64 {
	t.Helper()
	f := gather(t)[metricTimeToReserved]
	for _, m := range f.GetMetric() {
		if labelString(m) == "pool="+pool {
			return m.GetHistogram().GetSampleCount()
		}
	}
	return 0
}

// TestTimeToReservedObservedOnce checks against the API server that the time
// to reserved is observed once per assignment: on its reservation, not on a
// later reconcile, and not by a restarted controller that finds it reserved.
// The assignment gauge of the manager's registry shows it as reserved.
func TestTimeToReservedObservedOnce(t *testing.T) {
	ns := newNamespace(t, true)
	before := reservedCount(t, testDeviceClass)
	ga := createAssignment(t, ns, "time-to-reserved", time.Hour)
	reserved := reserve(t, ga)
	eventually(t, 10*time.Second, "one observation", func(context.Context) (bool, string) {
		n := reservedCount(t, testDeviceClass)
		return n == before+1, fmt.Sprintf("count %d, want %d", n, before+1)
	})
	want := "namespace=" + ns + ",phase=Reserved,pool=" + testDeviceClass + ",size=20Gi"
	eventually(t, 10*time.Second, "the assignment gauge", func(context.Context) (bool, string) {
		got := labelSets(gather(t)[metricAssignments])
		return slices.Contains(got, want), fmt.Sprintf("series %v, want %s", got, want)
	})

	// A later reconcile: the renewal is written, the count stays.
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = metav1.Duration{Duration: 2 * time.Hour}
	}); err != nil {
		t.Fatalf("renew: %v", err)
	}
	waitForAssignment(t, ga, "renewed", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ObservedGeneration == g.Generation && g.Status.ExpiresAt != nil &&
			g.Status.ExpiresAt.Time.Equal(reserved.CreationTimestamp.Add(2*time.Hour))
	})

	// A restarted controller: a reconciler with nothing in memory.
	cfg := testReconciler.cfg
	fresh := &GPUReservationReconciler{
		client:    testReconciler.client,
		apiReader: testReconciler.apiReader,
		recorder:  record.NewFakeRecorder(16),
		cfg:       cfg,
		warned:    &sync.Map{},
		queues:    newPoolQueues(cfg.SerializePerPool, cfg.SerializeTimeout),
		position:  &atomic.Bool{},
		// The team keys are the publisher's, which a restart reads again.
		teamPublisher: testReconciler.teamPublisher,
	}
	if _, err := fresh.Reconcile(testCtx(t), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ga)}); err != nil {
		t.Fatalf("reconcile after a restart: %v", err)
	}
	// Nothing counts a second observation, from the restart or from the
	// manager's own reconciles of the renewal still to come. That nothing
	// happens has no observable but the time: a bounded window of polls.
	consistentlyEvery(t, time.Second, 100*time.Millisecond, "count after a renewal and a restart", func(context.Context) string {
		if n := reservedCount(t, testDeviceClass); n != before+1 {
			return fmt.Sprintf("count = %d, want %d", n, before+1)
		}
		return ""
	})
}
