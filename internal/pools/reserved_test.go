package pools

import (
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func TestReservedCards(t *testing.T) {
	gp := func(name string, cards ...string) v1alpha1.GPUPool {
		return v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{WholeCardOnlyCards: cards}}
	}
	gps := []v1alpha1.GPUPool{gp("pool-a", "GPU-A-1", "GPU-A-0"), gp("pool-b"), gp("not-a-pool", "GPU-X")}
	got := ReservedCards(gps, []string{"pool-a", "pool-b"})
	if len(got) != 1 || !slices.Equal(got["pool-a"], []string{"GPU-A-0", "GPU-A-1"}) {
		t.Errorf("ReservedCards = %v, want pool-a: GPU-A-0, GPU-A-1 only, sorted (pool-b has none, an unlisted pool is ignored)", got)
	}
	if !slices.Equal(gps[0].Spec.WholeCardOnlyCards, []string{"GPU-A-1", "GPU-A-0"}) {
		t.Errorf("the object's list was reordered: %v", gps[0].Spec.WholeCardOnlyCards)
	}
	if CardSet(nil) != nil {
		t.Error("CardSet(nil) is not nil")
	}
	if set := CardSet(got["pool-a"]); len(set) != 2 || !set["GPU-A-0"] || !set["GPU-A-1"] {
		t.Errorf("CardSet = %v", set)
	}
}
