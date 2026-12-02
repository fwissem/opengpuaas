package controller

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Lifetime reservations (step 7k3): the activation of an approved request is
// decided under its pool's turn against the team's lifetime limit.

// lifetimeReader is a gateReader whose assignments all hold their claim, with
// the pools given; it never shows a Lifetime condition the reconciler wrote.
type lifetimeReader struct {
	gateReader
	pools []v1alpha1.GPUPool
}

func (l lifetimeReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c, ok := obj.(*resourcev1.ResourceClaim); ok {
		for i := range l.assignments {
			if a := &l.assignments[i]; a.Namespace == key.Namespace && ClaimName(a.Name) == key.Name {
				queueClaim(a, true).DeepCopyInto(c)
				return nil
			}
		}
	}
	return l.gateReader.Get(ctx, key, obj, opts...)
}

func (l lifetimeReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	switch l2 := list.(type) {
	case *v1alpha1.GPUPoolList:
		l2.Items = append(l2.Items, l.pools...)
		return nil
	case *v1alpha1.GPUTeamList:
		return nil
	}
	return l.gateReader.List(ctx, list, opts...)
}

// approvedLifetime is an approved Lifetime request of the team's namespace
// ns that holds its claim and is not active yet.
func approvedLifetime(name, pool, ns, team string, sec int) v1alpha1.GPUReservation {
	ga := queueAssignment(name, pool, sec, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
	ga.Namespace = ns
	ga.Spec.Memory = resource.MustParse("20Gi")
	ga.Spec.Kind = v1alpha1.KindLifetime
	ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}
	ga.Status.Team = team
	return ga
}

// TestLifetimeActivationConcurrent: eight approved Lifetime requests of one
// team, from two namespaces, race for a lifetime limit of 2 × 20Gi over a
// cache that never shows the activations. The pool's turn and the
// activations it records let exactly two through, with serialization on and
// off.
func TestLifetimeActivationConcurrent(t *testing.T) {
	const pool, team = "gate.example.com", "gate-team"
	limit := resource.MustParse("40Gi")
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("serialize %v", on), func(t *testing.T) {
			r := &GPUReservationReconciler{
				cfg:           Config{Pools: []string{pool}},
				queues:        newPoolQueues(on, 0),
				teamPublisher: NewTeamPublisher(nil, nil, types.NamespacedName{}),
				warned:        &sync.Map{},
			}
			reader := lifetimeReader{pools: []v1alpha1.GPUPool{{
				ObjectMeta: metav1.ObjectMeta{Name: pool},
				Spec:       v1alpha1.GPUPoolSpec{DeviceClassName: pool, Enabled: true, Default: true, LifetimeLimit: &limit},
			}}}
			for _, name := range []string{"gate-a", "gate-b"} {
				reader.namespaces = append(reader.namespaces, corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
					Name: name, Labels: map[string]string{teams.DefaultTeamKey: team},
				}})
			}
			for i := range 8 {
				reader.assignments = append(reader.assignments,
					approvedLifetime(fmt.Sprintf("life-%d", i), pool, reader.namespaces[i%2].Name, team, i))
			}
			r.client = reader
			var activated atomic.Int32
			var wg sync.WaitGroup
			for i := range reader.assignments {
				wg.Go(func() {
					ga := reader.assignments[i].DeepCopy()
					access, _, d, err := r.lifetimeTurn(context.Background(), ga)
					if err != nil {
						t.Errorf("take the pool's turn: %v", err)
						return
					}
					if !access.Open {
						t.Errorf("pool closed to the team: %s", access.Why)
						return
					}
					if d.Allowed {
						activated.Add(1)
					} else if d.Reason != v1alpha1.ReasonOverLifetimeLimit {
						t.Errorf("refusal reason %q, want %s", d.Reason, v1alpha1.ReasonOverLifetimeLimit)
					}
				})
			}
			wg.Wait()
			if n := activated.Load(); n != 2 {
				t.Errorf("activations = %d, want 2", n)
			}
		})
	}
}
