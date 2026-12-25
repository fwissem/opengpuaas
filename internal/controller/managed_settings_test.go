package controller

import (
	"context"
	"errors"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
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
	gp := v1alpha1.GPUPool{Spec: v1alpha1.GPUPoolSpec{DeviceClassName: managedTestPool, Enabled: true}}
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
