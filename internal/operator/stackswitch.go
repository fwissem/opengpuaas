package operator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// The GPU stack switch and the device-plugin names it does not count never go
// together in the cluster (decision 126). The switch is a parameter and the
// names are in a policy, so two objects: every write of that policy looks at
// the live switch first (applyNamed), and the switch goes on only after the
// policies.

const (
	extendedResourcePolicy = "gpu-extended-resource-protection"
	devicePluginNamesList  = "devicePluginResourceNames"
	reasonStackSwitchOn    = "StackSwitchOn"
)

// errStackSwitchOn: the live switch is not off for certain. A policy that was
// written has the device-plugin names of before then.
var errStackSwitchOn = errors.New("the GPU stack switch may still be on")

// stackSwitchMayBeOn: the controller keeps its last value for one it cannot
// read, so only false and empty are off.
func (r *Reconciler) stackSwitchMayBeOn(ctx context.Context, namespace string) (bool, error) {
	var cm corev1.ConfigMap
	err := r.Kube.Get(ctx, client.ObjectKey{Namespace: namespace, Name: PolicyParamsConfigMap}, &cm)
	if err != nil {
		return !apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	v := cm.Data[pools.ParamSwitchGPUStack]
	return v != "" && v != "false", nil
}

// stackSwitchOff turns a live switch off; the error is errStackSwitchOn. Only
// that key changes: the other parameters follow the policies.
func (r *Reconciler) stackSwitchOff(ctx context.Context, namespace string) error {
	on, err := r.stackSwitchMayBeOn(ctx, namespace)
	if on && err == nil {
		err = client.IgnoreNotFound(r.patchParameter(ctx, namespace, pools.ParamSwitchGPUStack, "false"))
	}
	if err != nil {
		return fmt.Errorf("%w: cannot set %s to false in the ConfigMap %s: %w", errStackSwitchOn, pools.ParamSwitchGPUStack, PolicyParamsConfigMap, err)
	}
	return nil
}

// patchParameter changes one key of the parameters and no other.
func (r *Reconciler) patchParameter(ctx context.Context, namespace, key, value string) error {
	body, err := json.Marshal(map[string]any{"data": map[string]string{key: value}})
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: PolicyParamsConfigMap}}
	return r.Kube.Patch(ctx, cm, client.RawPatch(types.MergePatchType, body))
}

// countedNames is the rendered policy as it may be written now. With a
// device-plugin name the switch does not count, while the live switch may be
// on, it keeps the names of the live policy, or has the default ones when there
// are none to read, and the error is errStackSwitchOn.
func (r *Reconciler) countedNames(ctx context.Context, rendered, live *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	names, _ := policyNames(rendered, devicePluginNamesList)
	if len((Settings{DevicePluginResourceNames: names}).uncountedGPUNames()) == 0 {
		return rendered, nil
	}
	on := true
	cr, err := r.installObject(ctx)
	if err == nil && cr != nil {
		on, err = r.stackSwitchMayBeOn(ctx, cmp.Or(cr.Status.Namespace, FromSpec(cr.Spec, r.Images).Namespace))
	}
	if err == nil && !on {
		return rendered, nil
	}
	kept := inventory.DevicePluginGPUNames
	if live != nil {
		if names, understood := policyNames(live, devicePluginNamesList); understood {
			kept = names
		}
	}
	rendered = rendered.DeepCopy()
	if err := setNames(rendered, devicePluginNamesList, kept); err != nil {
		return nil, err
	}
	if err != nil {
		return rendered, fmt.Errorf("%w: %w", errStackSwitchOn, err)
	}
	return rendered, errStackSwitchOn
}

// reportStackSwitch says on the conditions that the switch may still be on.
func reportStackSwitch(cr *v1alpha1.OpenGPUaaS, on error) {
	setCondition(cr, ConditionFor(PartConfiguration), false, reasonStackSwitchOn, on.Error())
	notReady(cr, reasonStackSwitchOn, string(PartConfiguration)+": "+on.Error())
}

// applyParameters applies the parameters, after the policies. on is what
// applyPolicies said of the switch: once the parameters are written it is off,
// and the policy gets the names it was kept from.
func (r *Reconciler) applyParameters(ctx context.Context, cr *v1alpha1.OpenGPUaaS, parameters, policies []*unstructured.Unstructured, on error) error {
	err := r.applyPart(ctx, cr, PartConfiguration, parameters)
	if on == nil {
		return err
	}
	if err != nil {
		reportStackSwitch(cr, on)
		return errors.Join(err, on)
	}
	return r.applyPart(ctx, cr, PartPolicies, extendedPolicyOf(policies))
}

func extendedPolicyOf(objs []*unstructured.Unstructured) []*unstructured.Unstructured {
	for _, u := range objs {
		if u.GetKind() == vapGVK.Kind && u.GetName() == extendedResourcePolicy {
			return []*unstructured.Unstructured{u}
		}
	}
	return nil
}
