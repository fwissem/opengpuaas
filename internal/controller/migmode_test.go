package controller

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// TestMigGate is the table of design section 3: a new placement waits when
// the setting and the detected mode disagree, or the driver is Mixed; None
// (whole GPUs only) and Unknown (nothing readable) never wait.
func TestMigGate(t *testing.T) {
	const (
		toStatic  = "the cluster is set to Static MIG but the driver publishes dynamic MIG devices"
		toDynamic = "the cluster is set to Dynamic MIG but the driver publishes static MIG devices"
		mixedS    = "the cluster is set to Static MIG but the driver publishes static and dynamic MIG devices at once"
		mixedD    = "the cluster is set to Dynamic MIG but the driver publishes static and dynamic MIG devices at once"
	)
	for _, tt := range []struct {
		name              string
		setting, detected inventory.Mode
		want, reason      string
	}{
		{"static setting, whole gpus", inventory.ModeStatic, inventory.ModeNone, "", "Aligned"},
		{"static setting, unknown", inventory.ModeStatic, inventory.ModeUnknown, "", "Aligned"},
		{"static setting, static driver", inventory.ModeStatic, inventory.ModeStatic, "", "Aligned"},
		{"static setting, dynamic driver", inventory.ModeStatic, inventory.ModeDynamic, toStatic, "SettingStatic"},
		{"static setting, mixed driver", inventory.ModeStatic, inventory.ModeMixed, mixedS, "Mixed"},
		{"dynamic setting, whole gpus", inventory.ModeDynamic, inventory.ModeNone, "", "Aligned"},
		{"dynamic setting, unknown", inventory.ModeDynamic, inventory.ModeUnknown, "", "Aligned"},
		{"dynamic setting, static driver", inventory.ModeDynamic, inventory.ModeStatic, toDynamic, "SettingDynamic"},
		{"dynamic setting, dynamic driver", inventory.ModeDynamic, inventory.ModeDynamic, "", "Aligned"},
		{"dynamic setting, mixed driver", inventory.ModeDynamic, inventory.ModeMixed, mixedD, "Mixed"},
		{"no setting read is static", inventory.ModeUnknown, inventory.ModeDynamic, toStatic, "SettingStatic"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := migGate(tt.setting, tt.detected); got != tt.want {
				t.Errorf("migGate(%q, %q) = %q, want %q", tt.setting, tt.detected, got, tt.want)
			}
			if got := migMismatchReason(tt.setting, tt.detected); got != tt.reason {
				t.Errorf("migMismatchReason(%q, %q) = %q, want %q", tt.setting, tt.detected, got, tt.reason)
			}
		})
	}
	t.Run("message verbatim from design section 3", func(t *testing.T) {
		want := "pool gpu-a.example.com: the cluster is set to Static MIG but the driver publishes dynamic MIG devices; " +
			"no new reservation on this pool until an administrator aligns the setting or the driver. " +
			"Reservations already running are not affected."
		if got := migMismatchMessage("gpu-a.example.com", toStatic); got != want {
			t.Errorf("message = %q, want %q", got, want)
		}
	})
}

// TestDevicePublishedRule: a reserved device is published while the newest
// generation of its resource pool lists it with the memory reserved; gone,
// or there with another memory, it is not; with no slice of the resource
// pool, or its newest generation incomplete (a driver restarting), nothing
// is known.
func TestDevicePublishedRule(t *testing.T) {
	dev := func(name, memory string) resourcev1.Device {
		return resourcev1.Device{Name: name, Capacity: map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{
			"memory": {Value: resource.MustParse(memory)},
		}}
	}
	slice := func(pool string, gen, count int64, devs ...resourcev1.Device) resourcev1.ResourceSlice {
		return resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{
			Driver: "a", Pool: resourcev1.ResourcePool{Name: pool, Generation: gen, ResourceSliceCount: count}, Devices: devs,
		}}
	}
	all := []resourcev1.ResourceSlice{
		slice("n1", 1, 1, dev("d0", "40Gi"), dev("d1", "40Gi")),
		slice("n1", 2, 1, dev("d0", "20Gi"), dev("d2", "40Gi")),
		slice("n2", 3, 2, dev("d0", "40Gi")), // one slice of two: being published
		slice("n3", 1, 1, dev("d0", "40Gi")),
	}
	q := resource.MustParse("40Gi")
	for _, tt := range []struct {
		name             string
		pool, device     string
		memory           resource.Quantity
		published, known bool
	}{
		{"in the newest generation", "n1", "d2", q, true, true},
		{"only in an older generation", "n1", "d1", q, false, true},
		{"another memory now", "n1", "d0", q, false, true},
		{"no memory to compare", "n1", "d0", resource.Quantity{}, true, true},
		{"resource pool incomplete", "n2", "d0", q, false, false},
		{"no slice of the resource pool", "n9", "d0", q, false, false},
		{"the same size written otherwise", "n3", "d0", resource.MustParse("40960Mi"), true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := resourcev1.DeviceRequestAllocationResult{Driver: "a", Pool: tt.pool, Device: tt.device}
			published, known := devicePublished(all, res, tt.memory)
			if published != tt.published || known != tt.known {
				t.Errorf("devicePublished(%s/%s, %s) = %v, %v; want %v, %v",
					tt.pool, tt.device, tt.memory.String(), published, known, tt.published, tt.known)
			}
		})
	}
}

// TestSliceAffects: a slice event of a driver requeues the reserved
// assignments of its resource pool only (and those whose model or resource
// pool is not known yet), and the held-back ones whatever their resource
// pool; nothing else.
func TestSliceAffects(t *testing.T) {
	slice := &resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{Driver: "a", Pool: resourcev1.ResourcePool{Name: "node-1"}}}
	reserved := func(pool, model string) *v1alpha1.GPUReservation {
		return &v1alpha1.GPUReservation{Status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved, ResourcePool: pool, Model: model}}
	}
	pending := func(reason string) *v1alpha1.GPUReservation {
		return &v1alpha1.GPUReservation{Status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhasePending,
			Conditions: []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: reason}}}}
	}
	for _, tt := range []struct {
		name string
		ga   *v1alpha1.GPUReservation
		want bool
	}{
		{"reserved on the slice's resource pool", reserved("node-1", "M"), true},
		{"reserved on another resource pool", reserved("node-2", "M"), false},
		{"reserved, resource pool not recorded", reserved("", "M"), true},
		{"reserved, model not known yet", reserved("node-2", ""), true},
		{"held: MIG mode mismatch", pending(v1alpha1.ReasonMIGModeMismatch), true},
		{"held: no capacity", pending(v1alpha1.ReasonNoCapacity), true},
		{"held: no device published", pending(v1alpha1.ReasonNoDevicePublished), true},
		// A claim not yet allocated is looked at again: a card that turned
		// unhealthy makes it again with the card ruled out (card health).
		{"waiting for allocation", pending(v1alpha1.ReasonWaitingForAllocation), true},
		{"unschedulable", pending(v1alpha1.ReasonUnschedulable), true},
		{"queued", pending(v1alpha1.ReasonQueued), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := sliceAffects(tt.ga, slice); got != tt.want {
				t.Errorf("sliceAffects = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestCollectMIG: the MIG gauges of each listed pool from its GPUPool's
// status: its mode 1 and the four others 0 (Unknown without a GPUPool or a
// detected mode), and the mismatch 1 while MIGModeMismatch is True.
func TestCollectMIG(t *testing.T) {
	mismatch := metav1.Condition{Type: v1alpha1.ConditionMIGModeMismatch, Status: metav1.ConditionTrue, Reason: v1alpha1.MIGReasonSettingStatic}
	gps := []v1alpha1.GPUPool{
		{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Status: v1alpha1.GPUPoolStatus{MIGMode: "Dynamic", Conditions: []metav1.Condition{mismatch}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Status: v1alpha1.GPUPoolStatus{MIGMode: "Static"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "x"}, Status: v1alpha1.GPUPoolStatus{MIGMode: "Static"}}, // not listed
	}
	ch := make(chan prometheus.Metric, 64)
	collectMIG([]string{"a", "b", "c"}, gps, ch)
	close(ch)
	modes, mismatches := map[string]float64{}, map[string]float64{}
	for m := range ch {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			t.Fatal(err)
		}
		switch m.Desc() {
		case poolMIGModeDesc:
			modes[labelValue(&d, "pool")+"/"+labelValue(&d, "mode")] = d.GetGauge().GetValue()
		case poolMIGMismatchDesc:
			mismatches[labelValue(&d, "pool")] = d.GetGauge().GetValue()
		}
	}
	for _, tt := range []struct {
		name string
		key  string
		want float64
	}{
		{"a is dynamic", "a/Dynamic", 1}, {"a is not static", "a/Static", 0}, {"a is not unknown", "a/Unknown", 0},
		{"b is static", "b/Static", 1}, {"b is not none", "b/None", 0},
		{"c without a GPUPool is unknown", "c/Unknown", 1}, {"c is not static", "c/Static", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got, ok := modes[tt.key]; !ok || got != tt.want {
				t.Errorf("%s{%s} = %v (present %v), want %v", metricPoolMIGMode, tt.key, got, ok, tt.want)
			}
		})
	}
	if len(modes) != 3*len(migModes) {
		t.Errorf("%d mode series, want %d (five per listed pool, none for x)", len(modes), 3*len(migModes))
	}
	if mismatches["a"] != 1 || mismatches["b"] != 0 || mismatches["c"] != 0 || len(mismatches) != 3 {
		t.Errorf("%s = %v, want a=1, b=0, c=0", metricPoolMIGModeMismatch, mismatches)
	}
}
