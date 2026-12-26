package controller

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// managedTestPool is a pool with a GPUPoolClass, next to stateTestPool, which
// has none.
const managedTestPool = "managed.example.com"

// grantedBoth is a team that both pools are granted to.
func grantedBoth() v1alpha1.GPUTeam {
	return v1alpha1.GPUTeam{Spec: v1alpha1.GPUTeamSpec{Team: "team-x", Enabled: true, Pools: []v1alpha1.TeamPool{
		{Pool: managedTestPool, Access: v1alpha1.PoolAccessOn}, {Pool: stateTestPool, Access: v1alpha1.PoolAccessOn},
	}}}
}

func managedTestSettings() v1alpha1.GPUPool {
	gp := v1alpha1.GPUPool{Spec: v1alpha1.GPUPoolSpec{DeviceClassName: managedTestPool, Enabled: new(true), Default: new(false)}}
	gp.Name = managedTestPool
	return gp
}

// readsFrom is a client whose reads come from a listReader; it writes nothing.
type readsFrom struct {
	client.Client
	*listReader
}

func (r readsFrom) Get(ctx context.Context, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	return r.listReader.Get(ctx, k, o, opts...)
}

func (r readsFrom) List(ctx context.Context, l client.ObjectList, opts ...client.ListOption) error {
	return r.listReader.List(ctx, l, opts...)
}

// TestPoolAccessManaged: the decision of a placement. A managed pool without
// settings is closed to a team that was granted it, opens with its settings,
// and gives no answer while they cannot be read; a pool without a class is
// open as before.
func TestPoolAccessManaged(t *testing.T) {
	refused := errors.New("no answer")
	for _, tt := range []struct {
		name          string
		pools         []v1alpha1.GPUPool
		readErr       error
		managed, open bool // what each pool gives
	}{
		{"no settings", nil, nil, false, true},
		{"settings", []v1alpha1.GPUPool{managedTestSettings()}, nil, true, true},
		{"unreadable", nil, refused, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reader := &listReader{gpuPools: tt.pools, gpuPoolsErr: tt.readErr, gpuTeams: []v1alpha1.GPUTeam{grantedBoth()}}
			r := &GPUReservationReconciler{client: readsFrom{listReader: reader},
				cfg: Config{Pools: []string{managedTestPool, stateTestPool}, ManagedPools: []string{managedTestPool}}}
			for pool, open := range map[string]bool{managedTestPool: tt.managed, stateTestPool: tt.open} {
				a, _, err := r.poolAccess(t.Context(), Settings{NewPoolsDefault: true}, pool, "team-x", 0)
				if a.Open != open || !errors.Is(err, tt.readErr) {
					t.Errorf("%s: %+v, error %v; want open %v, error %v", pool, a, err, open, tt.readErr)
				}
			}
		})
	}
}

// TestPoolEnabledManaged: a managed pool without its GPUPool, or on an API
// server that does not serve the kind, counts as switched off; with it, and
// for a pool without a class, nothing changes.
func TestPoolEnabledManaged(t *testing.T) {
	for _, err := range []error{
		apierrors.NewNotFound(schema.GroupResource{Resource: "gpupools"}, managedTestPool),
		&meta.NoKindMatchError{GroupKind: v1alpha1.GroupVersion.WithKind("GPUPool").GroupKind()},
	} {
		r := &GPUReservationReconciler{client: poolGetClient{err: err}, cfg: Config{ManagedPools: []string{managedTestPool}}}
		for pool, want := range map[string]bool{managedTestPool: false, stateTestPool: true} {
			if on, _, _, readErr := r.poolEnabled(t.Context(), pool); on != want || readErr != nil {
				t.Errorf("%s, %v: on %v, error %v; want on %v", pool, err, on, readErr, want)
			}
		}
	}
	r := &GPUReservationReconciler{client: poolSpecClient{spec: managedTestSettings().Spec}, cfg: Config{ManagedPools: []string{managedTestPool}}}
	if on, _, _, err := r.poolEnabled(t.Context(), managedTestPool); !on || err != nil {
		t.Errorf("with its settings: on %v, error %v; want on", on, err)
	}
	for _, mode := range []v1alpha1.PoolMode{"", v1alpha1.PoolModeWholeCard} {
		r.client = poolSpecClient{spec: v1alpha1.GPUPoolSpec{Mode: mode}}
		for pool, want := range map[string]bool{managedTestPool: false, stateTestPool: true} {
			if on, _, _, err := r.poolEnabled(t.Context(), pool); on != want || err != nil {
				t.Errorf("%s, mode %q, enabled left out: on %v, error %v; want on %v", pool, mode, on, err, want)
			}
		}
	}
}

// existingPools is a writer to an API server where every GPUPool was created
// a moment ago by someone else. Any other write ends the test.
type existingPools struct {
	client.Client
	tried []string
}

func (w *existingPools) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	w.tried = append(w.tried, obj.GetName())
	return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "gpupools"}, obj.GetName())
}

// TestSyncGPUPoolsManaged: the settings of a managed pool are created closed
// whatever newPoolsDefault says, also before it is known; those of a pool
// without a class wait for it and open as before. Settings that someone else
// created at the same moment stay as they are.
func TestSyncGPUPoolsManaged(t *testing.T) {
	closed := v1alpha1.GPUPoolSpec{DeviceClassName: managedTestPool, Enabled: new(false), Default: new(false)} // both written
	legacy := v1alpha1.GPUPoolSpec{DeviceClassName: stateTestPool, Enabled: new(true), Default: new(true)}
	publisher := func(w client.Client, known bool) *SizesPublisher {
		return &SizesPublisher{reader: emptyPools{}, writer: w, pools: []string{managedTestPool, stateTestPool}, managed: []string{managedTestPool},
			newPoolsDefault: func(context.Context) (bool, bool) { return true, known }}
	}
	for known, want := range map[bool][]v1alpha1.GPUPoolSpec{false: {closed}, true: {closed, legacy}} {
		w := &poolCreates{}
		_ = publisher(w, known).syncGPUPools(t.Context(), nil, nil, nil) // the writer fails each create
		if !slices.EqualFunc(w.created, want, func(a, b v1alpha1.GPUPoolSpec) bool {
			return reflect.DeepEqual(a, b)
		}) {
			t.Errorf("newPoolsDefault known %v: created %+v, want %+v", known, w.created, want)
		}
	}
	w := &existingPools{}
	if err := publisher(w, true).syncGPUPools(t.Context(), nil, nil, nil); err != nil || len(w.tried) != 2 {
		t.Errorf("settings created by someone else: tried %v, error %v; want both tried, no error", w.tried, err)
	}
}

// TestManagedPoolViews: the team's status and the metric tell what the
// decision says: not open while the settings of a managed pool are missing.
func TestManagedPoolViews(t *testing.T) {
	listed, managed := []string{managedTestPool, stateTestPool}, []string{managedTestPool}
	for _, tt := range []struct {
		pools []v1alpha1.GPUPool
		open  bool
	}{{nil, false}, {[]v1alpha1.GPUPool{managedTestSettings()}, true}} {
		reader := &listReader{gpuPools: tt.pools, gpuTeams: []v1alpha1.GPUTeam{grantedBoth()},
			namespaces: []corev1.Namespace{{ObjectMeta: metav1.ObjectMeta{Name: "team-x", Labels: map[string]string{stateTestLabel: "team-x"}}}}}

		p := NewTeamPublisher(nil, nil, client.ObjectKey{})
		p.reader, p.pools, p.managed = reader, listed, managed
		u, err := p.readUsage(t.Context(), teams.Resolve(teams.Keys{Team: stateTestLabel}, nil))
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range u.catalog.TeamPools(teams.Lookup(reader.gpuTeams, "team-x"), 0) {
			if want := a.Pool == stateTestPool || tt.open; a.Open != want {
				t.Errorf("team status, settings %v: %s open %v, want %v", tt.open, a.Pool, a.Open, want)
			}
		}

		c := &stateCollector{now: time.Now}
		c.setSource(&stateSource{reader: reader, pools: listed, managed: managed, keys: stateKeys})
		reg := prometheus.NewPedanticRegistry()
		reg.MustRegister(c)
		want := map[bool]string{false: "0", true: "1"}[tt.open]
		if got := series(t, reg, metricTeamPoolOpen); !slices.Contains(got, "pool="+managedTestPool+",team=team-x="+want) ||
			!slices.Contains(got, "pool="+stateTestPool+",team=team-x=1") {
			t.Errorf("metric, settings %v: %v", tt.open, got)
		}
	}
}

// managedPoolsWired tells whether every reader of a running controller knows
// these pools as managed.
func managedPoolsWired(t *testing.T, managed []string) {
	t.Helper()
	stateMetrics.mu.RLock()
	defer stateMetrics.mu.RUnlock()
	for who, got := range map[string][]string{
		"the publisher of the pools": testReconciler.sizesPublisher.managed,
		"the publisher of the teams": testReconciler.teamPublisher.managed,
		"the metrics":                stateMetrics.src.managed,
	} {
		if !slices.Equal(got, managed) {
			t.Errorf("%s: managed pools %v, want %v", who, got, managed)
		}
	}
}
