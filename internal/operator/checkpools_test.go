package operator

import (
	"context"
	"errors"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// classKube serves a list of DeviceClasses, or fails the list with err.
type classKube struct {
	classes []resourcev1.DeviceClass
	err     error
}

func (k *classKube) Get(context.Context, client.ObjectKey, client.Object) error { return nil }

func (k *classKube) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	if k.err != nil {
		return k.err
	}
	if l, ok := list.(*resourcev1.DeviceClassList); ok {
		l.Items = append(l.Items, k.classes...)
	}
	return nil
}

func (k *classKube) Apply(context.Context, *unstructured.Unstructured) error             { return nil }
func (k *classKube) Create(context.Context, client.Object) error                         { return nil }
func (k *classKube) TryCreate(context.Context, client.Object) error                      { return nil }
func (k *classKube) Delete(context.Context, client.Object, ...client.DeleteOption) error { return nil }
func (k *classKube) Patch(context.Context, client.Object, client.Patch) error            { return nil }

func deviceClass(name, expr string) resourcev1.DeviceClass {
	dc := resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if expr != "" {
		dc.Spec.Selectors = []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: expr}}}
	}
	return dc
}

// TestCheckPools: the gate on the DeviceClasses, with the pools of one
// driver (a real GPU driver serves every pool).
func TestCheckPools(t *testing.T) {
	const pin = `device.driver == "gpu.example.com" && device.attributes["gpu.example.com"].model == "%s"`
	a100 := deviceClass("a100", strings.Replace(pin, "%s", "A100", 1))
	h100 := deviceClass("h100", strings.Replace(pin, "%s", "H100", 1))
	nic := deviceClass("nic.example.com", `device.driver == "nic.example.com"`)
	broad := deviceClass("broad.example.com", "")
	unpinned := deviceClass("l40", `device.attributes["gpu.example.com"].model == "L40"`)

	run := func(t *testing.T, kube *classKube, s Settings, status v1alpha1.OpenGPUaaSStatus) (*v1alpha1.OpenGPUaaS, bool, error) {
		t.Helper()
		cr := &v1alpha1.OpenGPUaaS{Status: status}
		// The carried pools are those of the live policies; here the
		// status stands for them.
		ok, err := (&Reconciler{Kube: kube}).checkPools(context.Background(), cr, s, status.PolicySettings, nil)
		return cr, ok, err
	}
	reason := func(cr *v1alpha1.OpenGPUaaS, typ string) *metav1.Condition {
		return meta.FindStatusCondition(cr.Status.Conditions, typ)
	}
	installed := v1alpha1.OpenGPUaaSStatus{Namespace: DefaultNamespace, PolicySettings: &v1alpha1.OpenGPUaaSSettings{Pools: []string{"a100", "h100"}}}

	t.Run("pools of one driver", func(t *testing.T) {
		cr, ok, err := run(t, &classKube{classes: []resourcev1.DeviceClass{a100, h100, nic}}, Settings{Pools: []string{"a100", "h100"}}, installed)
		if !ok || err != nil {
			t.Fatalf("checkPools = %v, %v; PoolsAvailable %+v", ok, err, reason(cr, ConditionPoolsAvailable))
		}
		if c := reason(cr, ConditionPoolsAvailable); c == nil || c.Status != metav1.ConditionTrue {
			t.Errorf("PoolsAvailable %+v", c)
		}
	})
	// Removing h100 while its class exists: the change is held before
	// anything is loosened, the class being judged outside the pools.
	t.Run("removing a pool whose class still exists is held", func(t *testing.T) {
		cr, ok, err := run(t, &classKube{classes: []resourcev1.DeviceClass{a100, h100}}, Settings{Pools: []string{"a100"}}, installed)
		if ok || err != nil {
			t.Fatalf("checkPools = %v, %v, want the removal held", ok, err)
		}
		c := reason(cr, ConditionPoolsAvailable)
		if c == nil || c.Reason != ReasonUnprotectedDeviceClasses || !strings.Contains(c.Message, "delete or disable the DeviceClass h100 first (or list it as a pool)") {
			t.Errorf("PoolsAvailable %+v", c)
		}
	})
	t.Run("a pool being removed is not refused for its driver pin", func(t *testing.T) {
		carriedOnly := v1alpha1.OpenGPUaaSStatus{Namespace: DefaultNamespace, PolicySettings: &v1alpha1.OpenGPUaaSSettings{Pools: []string{"a100", "l40"}}}
		cr, ok, err := run(t, &classKube{classes: []resourcev1.DeviceClass{a100, unpinned}}, Settings{Pools: []string{"a100"}}, carriedOnly)
		if ok || err != nil {
			t.Fatalf("checkPools = %v, %v", ok, err)
		}
		if c := reason(cr, ConditionPoolsAvailable); c == nil || c.Reason != ReasonUnprotectedDeviceClasses || !strings.Contains(c.Message, "DeviceClass l40 first") {
			t.Errorf("PoolsAvailable %+v, want l40 judged outside the pools, not PoolDriverUnknown", c)
		}
	})
	t.Run("the removed pool's class bypasses once the change is complete", func(t *testing.T) {
		done := v1alpha1.OpenGPUaaSStatus{Namespace: DefaultNamespace, PolicySettings: &v1alpha1.OpenGPUaaSSettings{Pools: []string{"a100"}}}
		cr, ok, err := run(t, &classKube{classes: []resourcev1.DeviceClass{a100, h100}}, Settings{Pools: []string{"a100"}}, done)
		if ok || err != nil {
			t.Fatalf("checkPools = %v, %v", ok, err)
		}
		c := reason(cr, ConditionPoolsAvailable)
		if c == nil || c.Reason != ReasonUnprotectedDeviceClasses || !strings.Contains(c.Message, "h100") || !strings.Contains(c.Message, "spec.acknowledgedDeviceClasses") {
			t.Errorf("PoolsAvailable %+v", c)
		}
		if c := reason(cr, ConditionReady); c == nil || c.Reason != ReasonUnprotectedDeviceClasses {
			t.Errorf("Ready %+v", c)
		}
	})
	t.Run("an acknowledged class does not count", func(t *testing.T) {
		cr, ok, err := run(t, &classKube{classes: []resourcev1.DeviceClass{a100, broad}}, Settings{Pools: []string{"a100"}, AcknowledgedDeviceClasses: []string{broad.Name, "unused.example.com"}}, v1alpha1.OpenGPUaaSStatus{})
		if !ok || err != nil {
			t.Fatalf("checkPools = %v, %v", ok, err)
		}
		if c := reason(cr, ConditionPoolsAvailable); c == nil || c.Status != metav1.ConditionTrue || !strings.HasSuffix(c.Message, "; acknowledged: "+broad.Name) {
			t.Errorf("PoolsAvailable %+v, want the acknowledged class named", c)
		}
		_, ok, _ = run(t, &classKube{classes: []resourcev1.DeviceClass{a100, broad}}, Settings{Pools: []string{"a100"}}, v1alpha1.OpenGPUaaSStatus{})
		if ok {
			t.Error("a class without a selector passed without an acknowledgement")
		}
	})
	t.Run("a pool class pinned only through ||", func(t *testing.T) {
		loose := deviceClass("loose", `device.driver == "gpu.example.com" || device.driver.startsWith("other")`)
		_, ok, err := run(t, &classKube{classes: []resourcev1.DeviceClass{loose}}, Settings{Pools: []string{"loose"}}, v1alpha1.OpenGPUaaSStatus{})
		if ok || err != nil {
			t.Fatalf("checkPools = %v, %v, want the pool's driver unknown", ok, err)
		}
	})
	t.Run("a pool class without a driver pin", func(t *testing.T) {
		cr, ok, err := run(t, &classKube{classes: []resourcev1.DeviceClass{a100, unpinned}}, Settings{Pools: []string{"a100", "l40"}}, v1alpha1.OpenGPUaaSStatus{})
		if ok || err != nil {
			t.Fatalf("checkPools = %v, %v", ok, err)
		}
		c := reason(cr, ConditionPoolsAvailable)
		if c == nil || c.Reason != ReasonPoolDriverUnknown || !strings.Contains(c.Message, "l40") || !strings.Contains(c.Message, `device.driver == "<driver>"`) {
			t.Errorf("PoolsAvailable %+v", c)
		}
	})
	t.Run("an acknowledged class pinned to a pool driver", func(t *testing.T) {
		raw := deviceClass("raw-gpu", `device.driver == "gpu.example.com"`)
		cr, ok, err := run(t, &classKube{classes: []resourcev1.DeviceClass{a100, raw, broad}}, Settings{Pools: []string{"a100"}, AcknowledgedDeviceClasses: []string{raw.Name, broad.Name}}, v1alpha1.OpenGPUaaSStatus{})
		if ok || err != nil {
			t.Fatalf("checkPools = %v, %v, want the class refused", ok, err)
		}
		c := reason(cr, ConditionPoolsAvailable)
		if c == nil || c.Reason != ReasonUnprotectedDeviceClasses || !strings.Contains(c.Message, "the DeviceClasses raw-gpu are not pools") ||
			!strings.Contains(c.Message, "; acknowledged: "+broad.Name) || !strings.Contains(c.Message, "acknowledgement ignored, pinned to a pool driver: raw-gpu") {
			t.Errorf("PoolsAvailable %+v", c)
		}
	})
	t.Run("a missing pool class with other classes holds the install", func(t *testing.T) {
		cr, ok, err := run(t, &classKube{classes: []resourcev1.DeviceClass{a100, nic}}, Settings{Pools: []string{"a100", "h100"}}, v1alpha1.OpenGPUaaSStatus{})
		if ok || err != nil {
			t.Fatalf("checkPools = %v, %v, want the install held", ok, err)
		}
		c := reason(cr, ConditionPoolsAvailable)
		if c == nil || c.Reason != ReasonDeviceClassMissingUnprotected || !strings.Contains(c.Message, "incomplete") || !strings.Contains(c.Message, nic.Name) {
			t.Errorf("PoolsAvailable %+v", c)
		}
		if c := reason(cr, ConditionReady); c == nil || c.Reason != ReasonDeviceClassMissingUnprotected {
			t.Errorf("Ready %+v", c)
		}
		// A pinned class may be pinned to the unknown driver: its
		// acknowledgement does not lift the hold.
		_, ok, _ = run(t, &classKube{classes: []resourcev1.DeviceClass{a100, nic}}, Settings{Pools: []string{"a100", "h100"}, AcknowledgedDeviceClasses: []string{nic.Name}}, v1alpha1.OpenGPUaaSStatus{})
		if ok {
			t.Error("an acknowledged pinned class lifted the hold while a pool class is missing")
		}
		// An acknowledged class pinned to no driver does not hold it.
		_, ok, _ = run(t, &classKube{classes: []resourcev1.DeviceClass{a100, broad}}, Settings{Pools: []string{"a100", "h100"}, AcknowledgedDeviceClasses: []string{broad.Name}}, v1alpha1.OpenGPUaaSStatus{})
		if !ok {
			t.Error("an acknowledged pin-less class held the install while a pool class is missing")
		}
	})
	t.Run("a pool without a class", func(t *testing.T) {
		cr, ok, err := run(t, &classKube{classes: []resourcev1.DeviceClass{a100}}, Settings{Pools: []string{"a100", "h100"}}, v1alpha1.OpenGPUaaSStatus{})
		if !ok || err != nil {
			t.Fatalf("checkPools = %v, %v", ok, err)
		}
		if c := reason(cr, ConditionPoolsAvailable); c == nil || c.Reason != ReasonDeviceClassMissing {
			t.Errorf("PoolsAvailable %+v", c)
		}
	})
	t.Run("list failure", func(t *testing.T) {
		boom := errors.New("boom")
		cr, ok, err := run(t, &classKube{err: boom}, Settings{Pools: []string{"a100"}}, v1alpha1.OpenGPUaaSStatus{})
		if ok || !errors.Is(err, boom) || !strings.HasPrefix(err.Error(), "list DeviceClasses: ") {
			t.Fatalf("first install: checkPools = %v, %v", ok, err)
		}
		if c := reason(cr, ConditionPoolsAvailable); c == nil || c.Reason != ReasonListFailed {
			t.Errorf("PoolsAvailable %+v", c)
		}
		if c := reason(cr, ConditionReady); c == nil || c.Reason != ReasonDeviceClassesUnknown {
			t.Errorf("first install: Ready %+v", c)
		}
		cr, ok, err = run(t, &classKube{err: boom}, Settings{Pools: []string{"a100"}}, installed)
		if ok || !errors.Is(err, boom) {
			t.Fatalf("installed: checkPools = %v, %v", ok, err)
		}
		if c := reason(cr, ConditionReady); c != nil {
			t.Errorf("installed: Ready changed to %+v", c)
		}
	})
}
