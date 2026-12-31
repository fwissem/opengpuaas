package operator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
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
// policies. The look at the classes adds no such name at all (noNewNames).

const (
	extendedResourcePolicy = "gpu-extended-resource-protection"
	devicePluginNamesList  = "devicePluginResourceNames"
	reasonStackSwitchOn    = "StackSwitchOn"
)

// errStackSwitchOn: the live switch is not off for certain. A policy that was
// written has the device-plugin names of before then.
var errStackSwitchOn = errors.New("the GPU stack switch may still be on")

// errNamesHeld is with errStackSwitchOn when a policy was not given the names of
// the spec for it.
var errNamesHeld = errors.New("the policy " + extendedResourcePolicy + " keeps its earlier device-plugin names until the GPU stack switch is off; pods of teams can still ask for a name that is not among them")

// errNamesLeft: names wait for the install pass (noNewNames).
var errNamesLeft = errors.New("the install pass adds the device-plugin names")

// stackSwitchMayBeOn: the controller keeps its last value for one it cannot
// read, and when the ConfigMap is gone, so only false and empty are off.
func (r *Reconciler) stackSwitchMayBeOn(ctx context.Context, namespace string) (bool, error) {
	var cm corev1.ConfigMap
	err := r.Kube.Get(ctx, client.ObjectKey{Namespace: namespace, Name: PolicyParamsConfigMap}, &cm)
	if err != nil {
		return true, client.IgnoreNotFound(err)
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
// on, it keeps the names of the live policy and has the default ones, so that
// the list is never empty (that turns the rule off), and the error is
// errStackSwitchOn with errNamesHeld.
func (r *Reconciler) countedNames(ctx context.Context, rendered, live *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if len(uncountedNames(rendered)) == 0 {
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
	held := fmt.Errorf("%w; %w", errStackSwitchOn, errNamesHeld)
	if err != nil {
		held = fmt.Errorf("%w: %w; %w", errStackSwitchOn, err, errNamesHeld)
	}
	names := liveNames(live)
	rendered = rendered.DeepCopy()
	if err := setNames(rendered, devicePluginNamesList, slices.Concat(names, inventory.DevicePluginGPUNames)); err != nil {
		return nil, err
	}
	return rendered, held
}

// noNewNames is the rendered policy without the device-plugin names that the
// switch does not count and the live policy does not have; the error is
// errNamesLeft when there are such. The look at the classes writes it, from a
// spec that an install pass may be about to replace: so it cannot bring back a
// name after which that pass turns the switch on. It needs no look at the
// switch, as it is written on the version of live. The list is never empty.
func noNewNames(_ context.Context, rendered, live *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	uncounted, old := uncountedNames(rendered), liveNames(live)
	left := slices.DeleteFunc(slices.Clone(uncounted), func(name string) bool { return slices.Contains(old, name) })
	if len(left) == 0 {
		return rendered, nil
	}
	names, _ := policyNames(rendered, devicePluginNamesList)
	names = slices.DeleteFunc(slices.Concat(names, old), func(name string) bool { return slices.Contains(left, name) })
	if len(names) == 0 {
		names = inventory.DevicePluginGPUNames
	}
	rendered = rendered.DeepCopy()
	if err := setNames(rendered, devicePluginNamesList, names); err != nil {
		return nil, err
	}
	return rendered, fmt.Errorf("%w: %s", errNamesLeft, strings.Join(left, ", "))
}

// uncountedNames are the device-plugin names of a policy that the switch does
// not count.
func uncountedNames(policy *unstructured.Unstructured) []string {
	names, _ := policyNames(policy, devicePluginNamesList)
	return slices.DeleteFunc(names, func(name string) bool { return inventory.IsDevicePluginGPU(corev1.ResourceName(name)) })
}

// liveNames are the device-plugin names of the live policy, nil: there is none.
func liveNames(live *unstructured.Unstructured) []string {
	if live == nil {
		return nil
	}
	names, _ := policyNames(live, devicePluginNamesList)
	return names
}

// askInstallPass asks for an install pass now, as an event of the OpenGPUaaS
// does; it waits for its turn behind this request.
func (r *Reconciler) askInstallPass(ctx context.Context) {
	if r.queue != nil {
		r.queue.Add(installRequest(ctx, nil)[0])
	}
}

// reportStackSwitch says on the conditions that the switch may still be on, and
// when names are held, that the policy does not have them.
func reportStackSwitch(cr *v1alpha1.OpenGPUaaS, on error) {
	setCondition(cr, ConditionFor(PartConfiguration), false, reasonStackSwitchOn, on.Error())
	notReady(cr, reasonStackSwitchOn, string(PartConfiguration)+": "+on.Error())
	reportHeldNames(cr, on)
}

// reportHeldNames makes the condition of the policies False while names are
// held. Another reason for False stays, with this one behind it.
func reportHeldNames(cr *v1alpha1.OpenGPUaaS, on error) {
	if !errors.Is(on, errNamesHeld) {
		return
	}
	reason, msg := reasonStackSwitchOn, errNamesHeld.Error()
	if c := meta.FindStatusCondition(cr.Status.Conditions, ConditionFor(PartPolicies)); c != nil && c.Status == metav1.ConditionFalse && c.Reason != reasonStackSwitchOn {
		reason, msg = c.Reason, withoutHeldNames(c.Message)+"; "+msg
	}
	setCondition(cr, ConditionFor(PartPolicies), false, reason, msg)
}

func withoutHeldNames(msg string) string { return strings.TrimSuffix(msg, "; "+errNamesHeld.Error()) }

// readyAgain puts back what Ready said before the switch was looked at (nil:
// nothing), when the switch went off after all and nothing else was said since.
func readyAgain(cr *v1alpha1.OpenGPUaaS, before *metav1.Condition) {
	ready := meta.FindStatusCondition(cr.Status.Conditions, ConditionReady)
	configuration := meta.FindStatusCondition(cr.Status.Conditions, ConditionFor(PartConfiguration))
	if before != nil && ready != nil && ready.Reason == reasonStackSwitchOn && configuration != nil && configuration.Reason != reasonStackSwitchOn {
		meta.SetStatusCondition(&cr.Status.Conditions, *before)
	}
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
	before := meta.FindStatusCondition(cr.Status.Conditions, ConditionFor(PartPolicies)).DeepCopy()
	if err := r.applyPart(ctx, cr, PartPolicies, extendedPolicyOf(policies)); err != nil {
		if errors.Is(err, errStackSwitchOn) { // turned on again meanwhile
			reportStackSwitch(cr, err)
		}
		return err
	}
	if before != nil && before.Reason != reasonStackSwitchOn { // the settings in the policies are still on their way
		before.Message = withoutHeldNames(before.Message)
		meta.SetStatusCondition(&cr.Status.Conditions, *before)
	}
	return nil
}

func extendedPolicyOf(objs []*unstructured.Unstructured) []*unstructured.Unstructured {
	for _, u := range objs {
		if u.GetKind() == vapGVK.Kind && u.GetName() == extendedResourcePolicy {
			return []*unstructured.Unstructured{u}
		}
	}
	return nil
}
