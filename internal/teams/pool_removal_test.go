package teams

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func TestPoolOverrideRemovals(t *testing.T) {
	t.Parallel()
	quota := resource.MustParse("80Gi")
	limit := resource.MustParse("40Gi")
	teams := []v1alpha1.GPUTeam{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "first", ResourceVersion: "12", Annotations: map[string]string{"trail": "history"}},
			Status:     v1alpha1.GPUTeamStatus{NamespaceCount: 2},
			Spec: v1alpha1.GPUTeamSpec{Team: "team-a", Enabled: true, Pools: []v1alpha1.TeamPool{
				{Pool: "pool-a", Access: v1alpha1.PoolAccessOn, Quota: &quota, LifetimeLimit: &limit},
				{Pool: "pool-ab", Access: v1alpha1.PoolAccessOff, Quota: &quota, LifetimeLimit: &limit, NamespaceCaps: []v1alpha1.NamespaceCap{{Namespace: "ns-a", Memory: quota}}},
			}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "duplicate", ResourceVersion: "25"},
			Spec:       v1alpha1.GPUTeamSpec{Team: "team-a", Enabled: false, Pools: []v1alpha1.TeamPool{{Pool: "pool-a", Access: v1alpha1.PoolAccessOff}}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "other", ResourceVersion: "31"},
			Spec:       v1alpha1.GPUTeamSpec{Team: "team-b", Enabled: true, Pools: []v1alpha1.TeamPool{{Pool: "pool-ab"}}},
		},
	}
	original := make([]v1alpha1.GPUTeam, len(teams))
	for i := range teams {
		original[i] = *teams[i].DeepCopy()
	}
	got := PoolOverrideRemovals(teams, "pool-a")
	if len(got) != 2 {
		t.Fatalf("changed %d objects, want 2", len(got))
	}
	want := []v1alpha1.GPUTeam{*original[0].DeepCopy(), *original[1].DeepCopy()}
	want[0].Spec.Pools = want[0].Spec.Pools[1:]
	want[1].Spec.Pools = nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the plan changed more than the removed pool: got %#v, want %#v", got, want)
	}
	if !reflect.DeepEqual(teams, original) {
		t.Fatal("the plan mutated its input")
	}
	if again := PoolOverrideRemovals(got, "pool-a"); len(again) != 0 {
		t.Errorf("an already removed override was planned again: %#v", again)
	}
	if absent := PoolOverrideRemovals(teams, "missing"); len(absent) != 0 {
		t.Errorf("changed objects for an absent pool: %#v", absent)
	}

	// A partial save followed by another administrator's edit must replan
	// from the new snapshot, keeping the fresh resource version and entries.
	fresh := []v1alpha1.GPUTeam{*got[0].DeepCopy(), *teams[1].DeepCopy(), *teams[2].DeepCopy()}
	fresh[1].ResourceVersion = "26"
	fresh[1].Spec.Pools = append(fresh[1].Spec.Pools, v1alpha1.TeamPool{Pool: "pool-c", Access: v1alpha1.PoolAccessOn})
	retry := PoolOverrideRemovals(fresh, "pool-a")
	if len(retry) != 1 || retry[0].ResourceVersion != "26" || retry[0].Name != fresh[1].Name || !reflect.DeepEqual(retry[0].Spec.Pools, fresh[1].Spec.Pools[1:]) {
		t.Errorf("retry does not preserve the new snapshot: %#v", retry)
	}

	// A caller can add its trail or edit the retained entry without mutating
	// the read snapshot used for other calculations or subsequent retries.
	got[0].Annotations["trail"] = "new"
	got[0].Spec.Pools[0].Quota.Set(1)
	got[0].Spec.Pools[0].LifetimeLimit.Set(1)
	got[0].Spec.Pools[0].NamespaceCaps[0].Memory.Set(1)
	if !reflect.DeepEqual(teams, original) {
		t.Fatal("a planned object aliases the input")
	}
}

func TestPoolOverrideRemovalsEmpty(t *testing.T) {
	t.Parallel()
	if got := PoolOverrideRemovals(nil, "pool-a"); len(got) != 0 {
		t.Errorf("empty snapshot plans %d changes", len(got))
	}
	if got := PoolOverrideRemovals([]v1alpha1.GPUTeam{{Spec: v1alpha1.GPUTeamSpec{Pools: []v1alpha1.TeamPool{{Pool: ""}}}}}, ""); len(got) != 0 {
		t.Errorf("empty pool name plans %d changes", len(got))
	}
}
