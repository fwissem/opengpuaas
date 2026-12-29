package operatorenvtest

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/operator"
)

// foreignActions are specs that somebody else gives a binding. Warn beside Deny
// is not among them: the API server stores no such binding.
var foreignActions = []struct{ name, patch string }{
	{"Warn", `{"spec":{"validationActions":["Warn"]}}`},
	{"Audit", `{"spec":{"validationActions":["Audit"]}}`},
	{"Audit beside Deny", `{"spec":{"validationActions":["Audit","Deny"]}}`},
	{"an exclusion", `{"spec":{"matchResources":{"excludeResourceRules":[{"apiGroups":["*"],"apiVersions":["*"],"operations":["*"],"resources":["*"]}]}}}`},
}

func writeBinding(t *testing.T, name, patch string) {
	t.Helper()
	b := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := admin.Patch(ctx, b, client.RawPatch(types.MergePatchType, []byte(patch)), client.FieldOwner("somebody")); err != nil {
		t.Fatalf("write %s into %s: %v", patch, name, err)
	}
}

// onlyDenies: the binding denies and does nothing else, and excludes nothing.
func onlyDenies(name string) error {
	var b admissionregistrationv1.ValidatingAdmissionPolicyBinding
	if err := admin.Get(ctx, client.ObjectKey{Name: name}, &b); err != nil {
		return err
	}
	if !slices.Equal(b.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) {
		return fmt.Errorf("%s has the actions %q, want only Deny", name, b.Spec.ValidationActions)
	}
	if m := b.Spec.MatchResources; m != nil && len(m.ExcludeResourceRules) > 0 {
		return fmt.Errorf("%s has the exclusions %+v", name, m.ExcludeResourceRules)
	}
	return nil
}

// testForeignBindingActions: an install pass makes every binding of the
// operator right again, whatever somebody else wrote into it, and writes none
// that is right. Apply alone cannot do it.
func testForeignBindingActions(t *testing.T) {
	reconcile(t)
	var list admissionregistrationv1.ValidatingAdmissionPolicyBindingList
	if err := admin.List(ctx, &list, client.HasLabels{operator.ManagedByLabel}); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, b := range list.Items {
		// The protection of the DeviceClasses is kept by the look at the pools,
		// and only while there is one (testForeignActionsInALook).
		if b.Name != operator.DeviceClassProtectionPolicy {
			names = append(names, b.Name)
		}
	}
	for _, name := range []string{operator.WriteProtectionPolicy, operator.PoolClassProtectionPolicy, operator.SecretRestrictionPolicy, operator.WebhookRestrictionPolicy,
		"gpupool-write-protection", "gpureservation-policy", "gpureservation-policy-updates", "openshift-ai-workbenches"} {
		if !slices.Contains(names, name) {
			t.Fatalf("no binding %s among %q", name, names)
		}
	}

	// Why it takes more than an apply.
	const one = "gpupool-write-protection"
	apply := func() ([]any, error) {
		u := unstr("admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicyBinding")
		u.SetName(one)
		u.Object["spec"] = map[string]any{"policyName": one, "validationActions": []any{"Deny"}}
		err := opClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(operator.FieldManager), client.ForceOwnership, client.DryRunAll)
		spec, _ := u.Object["spec"].(map[string]any)
		actions, _ := spec["validationActions"].([]any)
		return actions, err
	}
	writeBinding(t, one, foreignActions[0].patch)
	if _, err := apply(); !apierrors.IsInvalid(err) {
		t.Errorf("an apply of Deny over the Warn of somebody else: %v, want invalid", err)
	}
	writeBinding(t, one, foreignActions[1].patch)
	if actions, err := apply(); err != nil || len(actions) != 2 {
		t.Errorf("an apply of Deny over the Audit of somebody else: %v, %v, want both actions", actions, err)
	}

	for _, foreign := range foreignActions {
		t.Run(foreign.name, func(t *testing.T) {
			for _, name := range names {
				writeBinding(t, name, foreign.patch)
			}
			// The write protection first: until an administrator has reviewed
			// the OpenGPUaaS, the operator applies nothing else.
			reconcile(t)
			if err := onlyDenies(operator.WriteProtectionPolicy); err != nil {
				t.Fatal(err)
			}
			review(t, nil)
			reconcile(t)
			for _, name := range names {
				if err := onlyDenies(name); err != nil {
					t.Error(err)
				}
			}
		})
	}
	versions := func() map[string]string {
		var now admissionregistrationv1.ValidatingAdmissionPolicyBindingList
		if err := admin.List(ctx, &now, client.HasLabels{operator.ManagedByLabel}); err != nil {
			t.Fatal(err)
		}
		at := map[string]string{}
		for _, b := range now.Items {
			at[b.Name] = b.ResourceVersion
		}
		return at
	}
	before := versions()
	reconcile(t)
	for name, at := range versions() {
		if at != before[name] {
			t.Errorf("%s was right and was written", name)
		}
	}
	if c := condition(t, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready %+v", c)
	}
}

// testClaimBindingsWithoutPool: with exactly its own rights a look at the pools
// puts back what keeps users' own claims off the pools made by hand, though
// there is no managed pool and no install pass.
func testClaimBindingsWithoutPool(t *testing.T) {
	for _, name := range []string{"gpu-claim-write-protection", "gpu-claim-template-write-protection", "gpu-extended-resource-protection"} {
		if err := admin.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
			t.Fatal(err)
		}
		judge(t)
		if err := onlyDenies(name); err != nil {
			t.Errorf("deleted: %v", err)
		}
		writeBinding(t, name, foreignActions[0].patch)
		judge(t)
		if err := onlyDenies(name); err != nil {
			t.Errorf("set to Warn: %v", err)
		}
	}
}

// switchOff adds a condition that is never true to a policy.
func switchOff(t *testing.T, name string) {
	t.Helper()
	p := &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(p), p); err != nil {
		t.Fatal(err)
	}
	p.Spec.MatchConditions = append(p.Spec.MatchConditions, admissionregistrationv1.MatchCondition{Name: "never", Expression: "false"})
	if err := admin.Update(ctx, p, client.FieldOwner("somebody")); err != nil {
		t.Fatalf("switch %s off: %v", name, err)
	}
}

// switchedOn: the policy does not have the condition of switchOff.
func switchedOn(name string) error {
	var p admissionregistrationv1.ValidatingAdmissionPolicy
	if err := admin.Get(ctx, client.ObjectKey{Name: name}, &p); err != nil {
		return err
	}
	if slices.ContainsFunc(p.Spec.MatchConditions, func(c admissionregistrationv1.MatchCondition) bool { return c.Name == "never" }) {
		return fmt.Errorf("%s still has the condition that is never true", name)
	}
	return nil
}

// testForeignConditions: the same for the conditions of the policies. The policy
// that guards the OpenGPUaaS is not among them: testWriteProtectionDiffers.
func testForeignConditions(t *testing.T) {
	reconcile(t)
	generations := func() map[string]int64 {
		var list admissionregistrationv1.ValidatingAdmissionPolicyList
		if err := admin.List(ctx, &list, client.HasLabels{operator.ManagedByLabel}); err != nil {
			t.Fatal(err)
		}
		at := map[string]int64{}
		for _, p := range list.Items {
			if p.Name != operator.WriteProtectionPolicy && p.Name != operator.DeviceClassProtectionPolicy {
				at[p.Name] = p.Generation
			}
		}
		return at
	}
	names := generations()
	for _, name := range []string{operator.PoolClassProtectionPolicy, operator.SecretRestrictionPolicy, operator.WebhookRestrictionPolicy,
		"gpupool-write-protection", "gpu-claim-write-protection", "controller-restrictions-claims", "gpureservation-policy", "openshift-ai-workbenches"} {
		if _, ok := names[name]; !ok {
			t.Fatalf("no policy %s among %v", name, names)
		}
	}
	pools := policyLiteral(t, "gpu-claim-write-protection", "pools")
	for name := range names {
		switchOff(t, name)
	}
	eventuallyWithin(t, time.Minute, "every policy is as the operator renders it", func() error {
		reconcile(t) // the first ones may wait for the type check
		var errs []error
		for name := range names {
			errs = append(errs, switchedOn(name))
		}
		if c := condition(t, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
			errs = append(errs, fmt.Errorf("Ready %+v", c))
		}
		return errors.Join(errs...)
	})
	if got := policyLiteral(t, "gpu-claim-write-protection", "pools"); got != pools {
		t.Errorf("gpu-claim-write-protection has the pools %s, had %s", got, pools)
	}
	before := generations()
	reconcile(t)
	for name, at := range generations() {
		if at != before[name] {
			t.Errorf("%s was right and was changed", name)
		}
	}
}

// testForeignActionsInALook: a look at the pools does the same, without an
// install pass, with the bindings it keeps, and the pool stays open.
func testForeignActionsInALook(t *testing.T, pool string) {
	t.Helper()
	for _, foreign := range foreignActions {
		for _, name := range []string{"gpu-claim-write-protection", "gpu-claim-template-write-protection", "gpu-extended-resource-protection", operator.DeviceClassProtectionPolicy} {
			writeBinding(t, name, foreign.patch)
			judge(t)
			if err := onlyDenies(name); err != nil {
				t.Errorf("%s: %v", foreign.name, err)
			}
			if err := conditionIs(judged(t, pool), metav1.ConditionTrue, operator.ReasonPoolAccepted); err != nil {
				t.Errorf("%s in %s: %v", foreign.name, name, err)
			}
		}
	}
	for _, name := range []string{"gpu-claim-write-protection", "gpu-claim-template-write-protection", "gpu-extended-resource-protection", operator.DeviceClassProtectionPolicy} {
		listed := policyLiteral(t, name, "managedNames")
		switchOff(t, name)
		judge(t)
		if err := switchedOn(name); err != nil {
			t.Error(err)
		}
		if got := policyLiteral(t, name, "managedNames"); got != listed {
			t.Errorf("%s has the managed names %s, had %s", name, got, listed)
		}
		if err := conditionIs(judged(t, pool), metav1.ConditionTrue, operator.ReasonPoolAccepted); err != nil {
			t.Errorf("a condition in %s: %v", name, err)
		}
	}
}
