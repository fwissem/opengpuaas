package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// listReader is a cache that holds fixed lists of namespaces, assignments,
// claims, GPUPools and GPUTeams.
type listReader struct {
	namespaces  []corev1.Namespace
	assignments []v1alpha1.GPUReservation
	claims      []resourcev1.ResourceClaim
	gpuPools    []v1alpha1.GPUPool
	gpuTeams    []v1alpha1.GPUTeam
	classes     []v1alpha1.GPUPoolClass
	// classErr fails the read of a GPUPoolClass.
	classErr error
	// gpuPoolsErr fails the list of the GPUPools.
	gpuPoolsErr error
	// nsLists and nsGets count the namespace reads.
	nsLists, nsGets int
}

func (r *listReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	switch o := obj.(type) {
	case *corev1.Namespace:
		r.nsGets++
		for i := range r.namespaces {
			if r.namespaces[i].Name == key.Name {
				r.namespaces[i].DeepCopyInto(o)
				return nil
			}
		}
	case *resourcev1.ResourceClaim:
		for i := range r.claims {
			if r.claims[i].Namespace == key.Namespace && r.claims[i].Name == key.Name {
				r.claims[i].DeepCopyInto(o)
				return nil
			}
		}
	case *v1alpha1.GPUPoolClass:
		if r.classErr != nil {
			return r.classErr
		}
		for i := range r.classes {
			if r.classes[i].Name == key.Name {
				r.classes[i].DeepCopyInto(o)
				return nil
			}
		}
	default:
		return fmt.Errorf("get %T is not supported", obj)
	}
	return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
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
		r.nsLists++
		for _, ns := range r.namespaces {
			if sel.Matches(labels.Set(ns.Labels)) {
				l.Items = append(l.Items, ns)
			}
		}
	case *v1alpha1.GPUReservationList:
		l.Items = append(l.Items, r.assignments...)
	case *v1alpha1.GPUPoolList:
		if r.gpuPoolsErr != nil {
			return r.gpuPoolsErr
		}
		l.Items = append(l.Items, r.gpuPools...)
	case *v1alpha1.GPUTeamList:
		l.Items = append(l.Items, r.gpuTeams...)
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
		Spec:       v1alpha1.GPUReservationSpec{Pool: pool, Memory: sliceOf(memory)},
		Status:     v1alpha1.GPUReservationStatus{Phase: phase},
	}
	if !expires.IsZero() {
		ga.Status.ExpiresAt = &metav1.Time{Time: expires}
	}
	return ga
}

// TestStateCollector checks the gauges computed from the cache: the
// assignments by phase, pool, size and namespace, the expiring and expired
// counts.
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

// TestStateCollectorWholeCards: a whole-card reservation's size label is the
// card memory its GPUPool publishes; without GPUPools (the kind not served,
// or the list failing) the assignment gauges are still served, the
// whole-card size unknown.
func TestStateCollectorWholeCards(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	setPublishedSizes(stateTestPoolB, []resource.Quantity{resource.MustParse("40Gi"), resource.MustParse("80Gi")})
	t.Cleanup(func() { setPublishedSizes(stateTestPoolB, nil) })
	whole := stateAssignment("team-x", "whole", stateTestPoolB, "80Gi", v1alpha1.PhaseReserved, now.Add(time.Hour))
	two := int32(2)
	whole.Spec.Memory, whole.Spec.Cards = nil, &two
	gp := v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: stateTestPoolB}}
	gp.Status.CardMemory = sliceOf("80Gi")
	for _, tt := range []struct {
		name string
		err  error
		size string
	}{
		{"card memory published", nil, "80Gi"},
		{"kind not served", &meta.NoKindMatchError{GroupKind: v1alpha1.GroupVersion.WithKind("GPUPool").GroupKind()}, labelUnknown},
		{"list failing", errors.New("cache not synced"), labelUnknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reader := &listReader{
				namespaces:  []corev1.Namespace{stateNamespace("team-x", true)},
				assignments: []v1alpha1.GPUReservation{whole},
				gpuPools:    []v1alpha1.GPUPool{gp},
				gpuPoolsErr: tt.err,
			}
			c := &stateCollector{now: func() time.Time { return now }}
			c.setSource(&stateSource{reader: reader, pools: []string{stateTestPool, stateTestPoolB}, keys: stateKeys})
			reg := prometheus.NewPedanticRegistry()
			reg.MustRegister(c)
			want := []string{"namespace=team-x,phase=Reserved,pool=" + stateTestPoolB + ",size=" + tt.size + "=1"}
			if got := series(t, reg, metricAssignments); !slices.Equal(got, want) {
				t.Errorf("%s: %v, want %v", metricAssignments, got, want)
			}
		})
	}
}

// TestStateCollectorTeamQuota checks the quota gauges: the limit, usage and
// access of every team (from a namespace or a GPUTeam) in every listed pool,
// usage counted by claim existence, and the usage and caps of namespaces.
func TestStateCollectorTeamQuota(t *testing.T) {
	a, b := stateTestPool, stateTestPoolB
	teamNS := func(name, team string) corev1.Namespace {
		return corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name,
			Labels: map[string]string{stateTestLabel: team}}}
	}
	held := func(ns, name, pool, memory string) (v1alpha1.GPUReservation, resourcev1.ResourceClaim) {
		ga := stateAssignment(ns, name, pool, memory, v1alpha1.PhaseReserved, time.Time{})
		ga.UID = types.UID("uid-" + ns + "-" + name)
		return ga, *queueClaim(&ga, true)
	}
	a1, c1 := held("qa-1", "a1", a, "20Gi")
	a2, c2 := held("qa-2", "a2", a, "20Gi")
	b1, cb1 := held("qb-1", "b1", b, "40Gi")
	// No claim: holds nothing.
	pending := stateAssignment("qa-2", "a3", a, "20Gi", v1alpha1.PhasePending, time.Time{})
	pool := func(name string, def bool, quota string) v1alpha1.GPUPool {
		gp := v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(true), Default: new(def)}}
		if quota != "" {
			q := resource.MustParse(quota)
			gp.Spec.TeamQuota = &q
		}
		return gp
	}
	gpuTeam := func(team string, pools ...v1alpha1.TeamPool) v1alpha1.GPUTeam {
		return v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: team},
			Spec: v1alpha1.GPUTeamSpec{Team: team, Enabled: true, Pools: pools}}
	}
	reader := &listReader{
		namespaces: []corev1.Namespace{teamNS("qa-1", "alpha"), teamNS("qa-2", "alpha"), teamNS("qb-1",
			"beta"), stateNamespace("outside", false)},
		assignments: []v1alpha1.GPUReservation{a1, a2, b1, pending},
		claims:      []resourcev1.ResourceClaim{c1, c2, cb1},
		gpuPools:    []v1alpha1.GPUPool{pool(a, true, "40Gi"), pool(b, false, "")},
		gpuTeams: []v1alpha1.GPUTeam{
			gpuTeam("alpha", teamPool(a, "", "qa-1", "20Gi"), v1alpha1.TeamPool{Pool: b,
				Access: v1alpha1.PoolAccessOn}),
			// A team without a namespace has its series too.
			// gamma also caps qa-1, a namespace of alpha: not gamma's to report,
			// and a second series of the same labels would fail the scrape.
			gpuTeam("gamma", teamPool(a, "10Gi", "qa-1", "5Gi")),
		},
	}
	c := &stateCollector{now: time.Now}
	c.setSource(&stateSource{reader: reader, pools: []string{a, b}, keys: stateKeys})
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(c)

	gi := func(n int64) string { return fmt.Sprintf("%g", float64(n<<30)) }
	check := func(name string, want []string) {
		t.Helper()
		slices.Sort(want)
		if got := series(t, reg, name); !slices.Equal(got, want) {
			t.Errorf("%s:\n got  %v\n want %v", name, got, want)
		}
	}
	check(metricTeamQuotaLimit, []string{
		"pool=" + a + ",team=alpha=" + gi(40), "pool=" + a + ",team=beta=" + gi(40), "pool=" + a + ",team=gamma=" + gi(10),
	})
	check(metricTeamQuotaUsed, []string{
		"pool=" + a + ",team=alpha=" + gi(40), "pool=" + b + ",team=alpha=0",
		"pool=" + a + ",team=beta=0", "pool=" + b + ",team=beta=" + gi(40),
		"pool=" + a + ",team=gamma=0", "pool=" + b + ",team=gamma=0",
	})
	check(metricTeamPoolOpen, []string{
		"pool=" + a + ",team=alpha=1", "pool=" + b + ",team=alpha=1",
		"pool=" + a + ",team=beta=1", "pool=" + b + ",team=beta=0",
		"pool=" + a + ",team=gamma=1", "pool=" + b + ",team=gamma=0",
	})
	check(metricNamespaceQuotaUsed, []string{
		"namespace=qa-1,pool=" + a + "=" + gi(20), "namespace=qa-2,pool=" + a + "=" + gi(20), "namespace=qb-1,pool=" + b + "=" + gi(40),
	})
	check(metricNamespaceCap, []string{"namespace=qa-1,pool=" + a + "=" + gi(20)})

	// One scrape reads the namespaces once, for every gauge.
	reader.nsLists, reader.nsGets = 0, 0
	if _, err := reg.Gather(); err != nil {
		t.Fatal(err)
	}
	if reader.nsLists != 1 || reader.nsGets != 0 {
		t.Errorf("one scrape listed the namespaces %d times and got %d, want 1 list and no get", reader.nsLists,
			reader.nsGets)
	}

	// A pool of level gold is open to a team with a gold namespace and to
	// no other, as the GPUTeam status says (the team's highest level).
	const levelKey = "gpu.example.com/level"
	leveled := func(name, team, level string) corev1.Namespace {
		return corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name,
			Labels: map[string]string{stateTestLabel: team, levelKey: level}}}
	}
	goldPool := pool(b, false, "")
	goldPool.Spec.Level = "gold"
	lc := &stateCollector{now: time.Now}
	lc.setSource(&stateSource{
		reader: &listReader{
			namespaces: []corev1.Namespace{leveled("g-1", "golden", "default"), leveled("g-2", "golden", "gold"),
				leveled("p-1", "plain", "default")},
			gpuPools: []v1alpha1.GPUPool{pool(a, true, ""), goldPool},
		},
		pools:  []string{a, b},
		keys:   func() (teams.Keys, bool) { return teams.Keys{Team: stateTestLabel, Level: levelKey}, true },
		levels: func() teams.Levels { return teams.Levels{"default", "gold", "premium"} },
	})
	lreg := prometheus.NewPedanticRegistry()
	lreg.MustRegister(lc)
	want := []string{
		"pool=" + a + ",team=golden=1", "pool=" + b + ",team=golden=1",
		"pool=" + a + ",team=plain=1", "pool=" + b + ",team=plain=0",
	}
	slices.Sort(want)
	if got := series(t, lreg, metricTeamPoolOpen); !slices.Equal(got, want) {
		t.Errorf("%s with a level pool:\n got  %v\n want %v", metricTeamPoolOpen, got, want)
	}
}

// TestStateCollectorNamespacesByLevel: the namespaces with a team, counted by
// service level: one series per configured level, zero included, and <none>
// for no level, an empty one or one that is not configured, so the label
// never takes a value an administrator did not configure. <none> is not a
// label value, so a level named none keeps its own series; with no levels
// readable every namespace is under <none>.
func TestStateCollectorNamespacesByLevel(t *testing.T) {
	const levelKey = "gpu.example.com/level"
	at := func(name string, labels map[string]string) corev1.Namespace {
		return corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	}
	reader := &listReader{namespaces: []corev1.Namespace{
		at("n-default", map[string]string{stateTestLabel: "a", levelKey: "default"}),
		at("n-gold", map[string]string{stateTestLabel: "a", levelKey: "gold"}),
		at("n-silver", map[string]string{stateTestLabel: "b", levelKey: "silver"}),
		at("n-empty", map[string]string{stateTestLabel: "b", levelKey: ""}),
		at("n-none", map[string]string{stateTestLabel: "b"}),
		at("n-named-none", map[string]string{stateTestLabel: "b", levelKey: "none"}),
		at("no-team", map[string]string{levelKey: "gold"}),
	}}
	for _, tc := range []struct {
		name   string
		levels teams.Levels
		want   []string
	}{
		{"configured levels", teams.Levels{"default", "gold", "none"},
			[]string{"level=<none>=3", "level=default=1", "level=gold=1", "level=none=1"}},
		{"no levels readable", nil, []string{"level=<none>=6"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &stateCollector{now: time.Now}
			c.setSource(&stateSource{reader: reader, pools: []string{stateTestPool},
				keys:   func() (teams.Keys, bool) { return teams.Keys{Team: stateTestLabel, Level: levelKey}, true },
				levels: func() teams.Levels { return tc.levels },
			})
			reg := prometheus.NewPedanticRegistry()
			reg.MustRegister(c)
			if got := series(t, reg, metricNamespacesByLevel); !slices.Equal(got, tc.want) {
				t.Errorf("%s:\n got  %v\n want %v", metricNamespacesByLevel, got, tc.want)
			}
		})
	}
}

// TestStateCollectorLifetime checks the gauges of the reservation kinds: the
// reservations by kind (Timed, Lifetime-requested, Lifetime), the requests
// awaiting a decision per pool, the team's lifetime limit and what its active
// Lifetimes hold; an active Lifetime is never expiring nor expired.
func TestStateCollectorLifetime(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	a, b := stateTestPool, stateTestPoolB
	lifetime := func(name string, approval *v1alpha1.Approval, active bool, expires time.Time) (v1alpha1.GPUReservation, resourcev1.ResourceClaim) {
		ga := stateAssignment("team-l", name, a, "20Gi", v1alpha1.PhaseReserved, expires)
		ga.UID = types.UID("uid-" + name)
		ga.Spec.Kind, ga.Spec.Approval = v1alpha1.KindLifetime, approval
		if active {
			ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionLifetime, Status: metav1.ConditionTrue,
				Reason: v1alpha1.ReasonLifetimeActive}}
		}
		return ga, *queueClaim(&ga, true)
	}
	approved := &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}
	refused := &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "admin", Reason: "no"}
	active, c1 := lifetime("active", approved, true, time.Time{})
	waiting, c2 := lifetime("waiting", nil, false, now.Add(time.Hour))
	said, c3 := lifetime("refused", refused, false, now.Add(-time.Hour))
	timed := stateAssignment("team-l", "timed", a, "20Gi", v1alpha1.PhasePending, now.Add(time.Hour))
	limit := resource.MustParse("40Gi")
	reader := &listReader{
		namespaces:  []corev1.Namespace{stateNamespace("team-l", true)},
		assignments: []v1alpha1.GPUReservation{active, waiting, said, timed},
		claims:      []resourcev1.ResourceClaim{c1, c2, c3},
		gpuPools: []v1alpha1.GPUPool{{ObjectMeta: metav1.ObjectMeta{Name: a},
			Spec: v1alpha1.GPUPoolSpec{DeviceClassName: a, Enabled: new(true), Default: new(true), LifetimeLimit: &limit}}},
	}
	c := &stateCollector{now: func() time.Time { return now }}
	c.setSource(&stateSource{reader: reader, pools: []string{a, b}, keys: stateKeys})
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(c)
	gi := func(n int64) string { return fmt.Sprintf("%g", float64(n<<30)) }
	check := func(name string, want []string) {
		t.Helper()
		slices.Sort(want)
		if got := series(t, reg, name); !slices.Equal(got, want) {
			t.Errorf("%s:\n got  %v\n want %v", name, got, want)
		}
	}
	check(metricAssignmentsByKind, []string{
		"kind=Lifetime,phase=Reserved,pool=" + a + "=1",
		"kind=Lifetime-requested,phase=Reserved,pool=" + a + "=2",
		"kind=Timed,phase=Pending,pool=" + a + "=1",
	})
	check(metricLifetimeAwaitingApproval, []string{"pool=" + a + "=1", "pool=" + b + "=0"})
	check(metricTeamLifetimeLimit, []string{"pool=" + a + ",team=team-l=" + gi(40), "pool=" + b + ",team=team-l=0"})
	check(metricTeamLifetimeUsed, []string{"pool=" + a + ",team=team-l=" + gi(20), "pool=" + b + ",team=team-l=0"})
	// The active Lifetime has no expiry: neither expiring nor expired.
	check(metricAssignmentsExpiring, []string{"namespace=team-l,pool=" + a + "=2"})
	check(metricAssignmentsExpired, []string{"namespace=team-l,pool=" + a + "=1"})
	// A wait for room in the lifetime limit is counted from zero.
	if !slices.Contains(rejectionReasons, v1alpha1.ReasonOverLifetimeLimit) {
		t.Errorf("%s does not count %s", metricRequestsRejected, v1alpha1.ReasonOverLifetimeLimit)
	}
}

// TestPoolBeingRemovedGauge: the gauge is 1 while the class of a managed pool
// is being deleted; there is no series before, after the class is gone, or for
// a class that cannot be read, and none is left over: a scrape after the end is
// the first scrape of a new controller. No other metric goes with it.
func TestPoolBeingRemovedGauge(t *testing.T) {
	const metric = "opengpuaas_pool_being_removed"
	a, b := stateTestPool, stateTestPoolB
	class := func(name string, deleted bool) v1alpha1.GPUPoolClass {
		c := v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if deleted {
			c.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		}
		return c
	}
	reader := &listReader{namespaces: []corev1.Namespace{stateNamespace("team-x", true)}}
	c := &stateCollector{now: time.Now}
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(c)
	source := func(elected chan struct{}, managed ...string) {
		c.setSource(&stateSource{reader: reader, pools: []string{a, b}, managed: managed, keys: stateKeys, elected: elected})
	}
	source(nil, a, b)
	for _, tt := range []struct {
		name    string
		classes []v1alpha1.GPUPoolClass
		err     error
		want    []string
	}{
		{name: "alive", classes: []v1alpha1.GPUPoolClass{class(a, false), class(b, false)}},
		{name: "one being deleted", classes: []v1alpha1.GPUPoolClass{class(a, true), class(b, false)}, want: []string{"pool=" + a + "=1"}},
		{name: "not readable", classes: []v1alpha1.GPUPoolClass{class(a, true)}, err: errors.New("no answer")},
		{name: "both", classes: []v1alpha1.GPUPoolClass{class(a, true), class(b, true)}, want: []string{"pool=" + a + "=1", "pool=" + b + "=1"}},
		{name: "gone", classes: nil},
	} {
		reader.classes, reader.classErr = tt.classes, tt.err
		if got := series(t, reg, metric); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
		if got := series(t, reg, metricLifetimeAwaitingApproval); len(got) != 2 {
			t.Errorf("%s: the other metrics are %v", tt.name, got)
		}
	}
	reader.classes, reader.classErr = []v1alpha1.GPUPoolClass{class(a, true)}, nil
	source(nil) // a class that no managed pool of this controller has is not read
	if got := series(t, reg, metric); len(got) != 0 {
		t.Errorf("not managed: %v", got)
	}
	source(make(chan struct{}), a)
	if got := series(t, reg, metric); len(got) != 0 {
		t.Errorf("not the leader: %v", got)
	}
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
// The assignment gauge of the manager's registry shows it as reserved. The
// count is the pool's, so the test reserves on pool c, which no other test
// reserves on.
func TestTimeToReservedObservedOnce(t *testing.T) {
	ns := newNamespace(t, true)
	before := reservedCount(t, testPoolC)
	ga := createAssignment(t, ns, "time-to-reserved", time.Hour, onPool(testPoolC, "80Gi"))
	reserved := reserveDevice(t, ga, testDriverC, "gpu-0-full")
	eventually(t, 10*time.Second, "one observation", func(context.Context) (bool, string) {
		n := reservedCount(t, testPoolC)
		return n == before+1, fmt.Sprintf("count %d, want %d", n, before+1)
	})
	want := "namespace=" + ns + ",phase=Reserved,pool=" + testPoolC + ",size=80Gi"
	eventually(t, 10*time.Second, "the assignment gauge", func(context.Context) (bool, string) {
		got := labelSets(gather(t)[metricAssignments])
		return slices.Contains(got, want), fmt.Sprintf("series %v, want %s", got, want)
	})

	// A later reconcile: the renewal is written, the count stays.
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
	}); err != nil {
		t.Fatalf("renew: %v", err)
	}
	waitForAssignment(t, ga, "renewed", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ObservedGeneration == g.Generation && g.Status.ExpiresAt != nil &&
			g.Status.ExpiresAt.Time.Equal(heldDurationAnchor(t, reserved).Add(2*time.Hour))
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
		if n := reservedCount(t, testPoolC); n != before+1 {
			return fmt.Sprintf("count = %d, want %d", n, before+1)
		}
		return ""
	})
}
