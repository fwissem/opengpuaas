package operator

import (
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// The names that go into the policies: managed for every entry with the UID
// of a class; closed when no class of any of the entries' UIDs is alive and
// the name is no hand-made pool.
func TestPoolNameLists(t *testing.T) {
	t.Parallel()
	class := func(name, uid string, deleted bool) v1alpha1.GPUPoolClass {
		c := v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)}}
		if deleted {
			now := metav1.NewTime(time.Unix(1, 0))
			c.DeletionTimestamp = &now
		}
		return c
	}
	classes := func(list ...v1alpha1.GPUPoolClass) []v1alpha1.GPUPoolClass { return list }
	for _, tc := range []struct {
		name            string
		used            []UsedPoolName
		classes         []v1alpha1.GPUPoolClass
		handMade        []string
		managed, closed []string
	}{
		{name: "no used name"},
		{
			name: "alive", used: []UsedPoolName{{Name: "a", UID: "1"}}, classes: classes(class("a", "1", false)),
			managed: []string{"a"},
		},
		{
			name: "being deleted", used: []UsedPoolName{{Name: "a", UID: "1"}}, classes: classes(class("a", "1", true)),
			managed: []string{"a"}, closed: []string{"a"},
		},
		{
			name: "gone, in the order of the names and once", used: []UsedPoolName{{Name: "b", UID: "2"}, {Name: "a", UID: "1"}, {Name: "a", UID: "1", Model: "m"}},
			managed: []string{"a", "b"}, closed: []string{"a", "b"},
		},
		{
			name: "a hand-made pool that was only noted", used: []UsedPoolName{{Name: "a"}}, handMade: []string{"a"},
		},
		{
			name: "a hand-made name noted and no longer in use", used: []UsedPoolName{{Name: "a"}},
		},
		{
			name: "a refused class with a hand-made name, being deleted", used: []UsedPoolName{{Name: "a"}},
			classes: classes(class("a", "1", true)), handMade: []string{"a"},
		},
		{
			name: "a hand-made pool whose name has an entry with a UID", used: []UsedPoolName{{Name: "a"}, {Name: "a", UID: "1"}}, handMade: []string{"a"},
			managed: []string{"a"},
		},
		{
			name: "a new class of a name used before does not open it", used: []UsedPoolName{{Name: "a", UID: "1"}}, classes: classes(class("a", "9", false)),
			managed: []string{"a"}, closed: []string{"a"},
		},
		{
			name: "two UIDs, the first alive", used: []UsedPoolName{{Name: "a", UID: "1"}, {Name: "a", UID: "2"}}, classes: classes(class("a", "1", false)),
			managed: []string{"a"},
		},
		{
			name: "two UIDs, the second alive", used: []UsedPoolName{{Name: "a", UID: "1"}, {Name: "a", UID: "2"}}, classes: classes(class("a", "2", false)),
			managed: []string{"a"},
		},
		{
			name: "two UIDs, both gone", used: []UsedPoolName{{Name: "a", UID: "1"}, {Name: "a", UID: "2"}}, classes: classes(class("a", "2", true)),
			managed: []string{"a"}, closed: []string{"a"},
		},
		{
			name: "the class of another name with the same UID", used: []UsedPoolName{{Name: "a", UID: "1"}}, classes: classes(class("b", "1", false)),
			managed: []string{"a"}, closed: []string{"a"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := pools.ManagedNames(tc.used); !slices.Equal(got, tc.managed) {
				t.Errorf("managed = %q, want %q", got, tc.managed)
			}
			if got := closedNames(tc.used, tc.classes, tc.handMade); !slices.Equal(got, tc.closed) {
				t.Errorf("closed = %q, want %q", got, tc.closed)
			}
		})
	}
}
