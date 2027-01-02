package operator

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func policyWithStatus(name string, generation int64, status map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetGroupVersionKind(vapGVK)
	u.SetName(name)
	u.SetGeneration(generation)
	if status != nil {
		u.Object["status"] = status
	}
	return u
}

func TestTypeCheckResult(t *testing.T) {
	warning := map[string]any{"fieldRef": "spec.validations[0].expression", "warning": "undefined field 'nope'"}
	for _, tc := range []struct {
		name     string
		u        *unstructured.Unstructured
		done     bool
		warnings int
	}{
		{"no status yet", policyWithStatus("p", 1, nil), false, 0},
		{"observed but not type-checked", policyWithStatus("p", 1, map[string]any{"observedGeneration": int64(1)}), false, 0},
		// An upgrade or a change of the settings: the result of the older
		// generation does not count, even when it was clean.
		{"older generation", policyWithStatus("p", 2, map[string]any{"observedGeneration": int64(1), "typeChecking": map[string]any{}}), false, 0},
		{"older generation with warnings", policyWithStatus("p", 2, map[string]any{"observedGeneration": int64(1), "typeChecking": map[string]any{"expressionWarnings": []any{warning}}}), false, 0},
		{"clean", policyWithStatus("p", 2, map[string]any{"observedGeneration": int64(2), "typeChecking": map[string]any{}}), true, 0},
		{"warnings", policyWithStatus("p", 2, map[string]any{"observedGeneration": int64(2), "typeChecking": map[string]any{"expressionWarnings": []any{warning, warning}}}), true, 2},
	} {
		done, w := TypeCheckResult(tc.u)
		if done != tc.done || len(w) != tc.warnings {
			t.Errorf("%s: done %v, %d warnings; want %v, %d", tc.name, done, len(w), tc.done, tc.warnings)
		}
		for _, x := range w {
			if x.Policy != "p" || x.FieldRef != "spec.validations[0].expression" || x.Warning != "undefined field 'nope'" {
				t.Errorf("%s: warning %+v", tc.name, x)
			}
		}
	}
}

// policyKube serves the policies it applied with the status the test
// chooses, as the API server's type checker would write it, and the
// bindings named in bound, as they exist after an install. The policies
// named in fresh do not exist until applied (a fresh install): like the API
// server, it refuses a binding with parameters to a policy that does not
// exist yet, which the operator, without get on every resource, cannot
// create.
type policyKube struct {
	Kube
	applied []string
	status  map[string]map[string]any
	bound   map[string]bool
	fresh   map[string]bool
}

func (k *policyKube) Apply(_ context.Context, u *unstructured.Unstructured) error {
	if u.GetKind() == "ValidatingAdmissionPolicyBinding" {
		policy, _, _ := unstructured.NestedString(u.Object, "spec", "policyName")
		_, hasParams, _ := unstructured.NestedMap(u.Object, "spec", "paramRef")
		if hasParams && k.missing(policy) {
			return fmt.Errorf("spec.paramRef: Forbidden: unable to get policy %s", policy)
		}
	}
	k.applied = append(k.applied, u.GetKind()+"/"+u.GetName())
	return nil
}

// Create makes a policy with a list of pool names, which is applied next.
func (k *policyKube) Create(_ context.Context, obj client.Object) error {
	delete(k.fresh, obj.GetName())
	return nil
}

// List: no GPUPoolClass.
func (k *policyKube) List(context.Context, client.ObjectList, ...client.ListOption) error { return nil }

// missing tells whether the policy does not exist (yet).
func (k *policyKube) missing(policy string) bool {
	return k.fresh[policy] && !slices.Contains(k.applied, "ValidatingAdmissionPolicy/"+policy)
}

func (k *policyKube) Get(_ context.Context, key client.ObjectKey, obj client.Object) error {
	u, ok := obj.(*unstructured.Unstructured)
	if ok && u.GetKind() == "ValidatingAdmissionPolicyBinding" && k.bound[key.Name] {
		u.SetName(key.Name)
		return nil
	}
	if !ok || u.GetKind() != "ValidatingAdmissionPolicy" || k.missing(key.Name) {
		return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
	}
	u.SetName(key.Name)
	u.SetGeneration(3)
	if st, ok := k.status[key.Name]; ok {
		u.Object["status"] = st
	} else {
		u.Object["status"] = map[string]any{"observedGeneration": int64(3), "typeChecking": map[string]any{}}
	}
	return nil
}

func TestApplyPoliciesBindsOnlyTypeCheckedPolicies(t *testing.T) {
	r, err := Render(FromSpec(baseSpec(), Images{}))
	if err != nil {
		t.Fatal(err)
	}
	objs := r[PartPolicies]
	policies, bindings := splitPolicies(objs)
	if len(policies) == 0 || len(bindings) == 0 {
		t.Fatalf("%d policies, %d bindings", len(policies), len(bindings))
	}
	broken := "gpu-extended-resource-protection"
	for _, tc := range []struct {
		name   string
		status map[string]map[string]any
		ok     bool
		reason string
	}{
		{"clean", nil, true, ReasonTypeChecked},
		{"expression warning", map[string]map[string]any{broken: {"observedGeneration": int64(3), "typeChecking": map[string]any{"expressionWarnings": []any{
			map[string]any{"fieldRef": "spec.validations[0].expression", "warning": "found no matching overload for '_==_' applied to '(string, int)'"},
		}}}}, false, ReasonExpressionError},
		{"not type-checked yet", map[string]map[string]any{broken: {"observedGeneration": int64(2), "typeChecking": map[string]any{}}}, false, ReasonTypeCheckPending},
	} {
		k := &policyKube{status: tc.status}
		rec := &Reconciler{Kube: k, TypeCheckWait: 50 * time.Millisecond}
		cr := &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName, Generation: 1}}
		ok, _, res, err := rec.applyPolicies(context.Background(), cr, objs, false)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if ok != tc.ok {
			t.Errorf("%s: ok %v", tc.name, ok)
		}
		if !ok && res.RequeueAfter == 0 {
			t.Errorf("%s: no requeue", tc.name)
		}
		c := meta.FindStatusCondition(cr.Status.Conditions, ConditionPoliciesTypeChecked)
		if c == nil || c.Reason != tc.reason {
			t.Fatalf("%s: condition %+v", tc.name, c)
		}
		// Every binding comes after every policy but gpureservation-policy,
		// which is applied after the others' bindings (decision 79), and its
		// own creates binding after it.
		boundCount, lastPolicy := 0, -1
		for i, a := range k.applied {
			if strings.HasPrefix(a, "ValidatingAdmissionPolicy/") && a != "ValidatingAdmissionPolicy/"+ParamsPolicy {
				lastPolicy = i
			}
		}
		for i, a := range k.applied {
			if strings.HasPrefix(a, "ValidatingAdmissionPolicyBinding/") {
				boundCount++
				if i < lastPolicy {
					t.Errorf("%s: binding %s applied before every policy", tc.name, a)
				}
			}
		}
		if tc.ok {
			if boundCount != len(bindings) || len(k.applied) != len(objs) {
				t.Errorf("%s: applied %v", tc.name, k.applied)
			}
			continue
		}
		// gpureservation-policy waits for the other policies.
		if boundCount != 0 || len(k.applied) != len(policies)-1 {
			t.Errorf("%s: applied %v, want the policies but %s only", tc.name, k.applied, ParamsPolicy)
		}
		if ready := meta.FindStatusCondition(cr.Status.Conditions, ConditionReady); ready == nil || ready.Status != metav1.ConditionFalse {
			t.Errorf("%s: Ready %+v", tc.name, ready)
		}
		if pr := meta.FindStatusCondition(cr.Status.Conditions, ConditionFor(PartPolicies)); pr == nil || pr.Status != metav1.ConditionFalse || pr.Reason != tc.reason {
			t.Errorf("%s: %s %+v, want False %s: nothing is bound", tc.name, ConditionFor(PartPolicies), pr, tc.reason)
		}
		if tc.reason == ReasonExpressionError && (!strings.Contains(c.Message, broken) || !strings.Contains(c.Message, "spec.validations[0].expression") || !strings.Contains(c.Message, "no matching overload")) {
			t.Errorf("%s: message %q names neither the policy nor the warning", tc.name, c.Message)
		}
		if tc.reason == ReasonExpressionError && (!strings.Contains(c.Message, "not applied") || !strings.Contains(c.Message, "failed the API server's type check") || strings.Contains(c.Message, "already bound")) {
			t.Errorf("%s: message %q, want that the bindings are not applied", tc.name, c.Message)
		}
		if tc.reason == ReasonTypeCheckPending && (!strings.Contains(c.Message, "kube-controller-manager") || !strings.Contains(c.Message, "oc get validatingadmissionpolicy "+broken+" -o yaml")) {
			t.Errorf("%s: message %q gives no hint where the result comes from", tc.name, c.Message)
		}
	}
}

// TestApplyPoliciesTightenBound is the tightening step (and step 2 on an
// upgrade): the bindings exist already, so a policy that does not
// type-check is denying requests as soon as it is applied. The message
// says so, names the policy, the field and the warning, and points at the
// operator version, not the spec; nothing after the policies is applied.
// When several policies have warnings, a bound one is reported even when
// it is not the first.
func TestApplyPoliciesTightenBound(t *testing.T) {
	r, err := Render(FromSpec(baseSpec(), Images{}))
	if err != nil {
		t.Fatal(err)
	}
	objs := r[PartPolicies]
	policies, bindings := splitPolicies(objs)
	first, last := policies[0].GetName(), policies[len(policies)-1].GetName()
	warn := func(field string) map[string]any {
		return map[string]any{"observedGeneration": int64(3), "typeChecking": map[string]any{"expressionWarnings": []any{
			map[string]any{"fieldRef": field, "warning": "undefined field 'nope'"},
		}}}
	}
	bindingsOf := func(policy string) map[string]bool {
		out := map[string]bool{}
		for _, b := range bindings {
			if name, _, _ := unstructured.NestedString(b.Object, "spec", "policyName"); name == policy {
				out[b.GetName()] = true
			}
		}
		if len(out) == 0 {
			t.Fatalf("no binding of %s", policy)
		}
		return out
	}
	for _, tc := range []struct {
		name   string
		status map[string]map[string]any
		bound  map[string]bool
		want   string // the policy the message reports
		field  string
	}{
		{"one policy, bound", map[string]map[string]any{first: warn("spec.variables[0].expression")}, bindingsOf(first), first, "spec.variables[0].expression"},
		{"two policies, only the second bound", map[string]map[string]any{first: warn("spec.variables[0].expression"), last: warn("spec.validations[1].expression")}, bindingsOf(last), last, "spec.validations[1].expression"},
	} {
		k := &policyKube{bound: tc.bound, status: tc.status}
		rec := &Reconciler{Kube: k, TypeCheckWait: 50 * time.Millisecond}
		cr := &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName, Generation: 2}}
		ok, _, res, err := rec.applyPolicies(context.Background(), cr, objs, false)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if ok || res.RequeueAfter == 0 {
			t.Fatalf("%s: ok %v, requeue %v: want stop and requeue", tc.name, ok, res.RequeueAfter)
		}
		// gpureservation-policy waits for the other policies (decision 79).
		if len(k.applied) != len(policies)-1 {
			t.Errorf("%s: applied %v, want the policies but %s only", tc.name, k.applied, ParamsPolicy)
		}
		for _, typ := range []string{ConditionPoliciesTypeChecked, ConditionFor(PartPolicies), ConditionReady} {
			c := meta.FindStatusCondition(cr.Status.Conditions, typ)
			if c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonExpressionError {
				t.Fatalf("%s: %s %+v", tc.name, typ, c)
			}
			for _, part := range []string{
				"the policy " + tc.want + " failed the API server's type check at " + tc.field + ": undefined field 'nope'",
				"already bound and denies every request it matches",
				"roll the operator back",
			} {
				if !strings.Contains(c.Message, part) {
					t.Errorf("%s: %s message %q lacks %q", tc.name, typ, c.Message, part)
				}
			}
			if strings.Contains(c.Message, "not applied") || strings.Contains(c.Message, "does not compile") {
				t.Errorf("%s: %s message %q", tc.name, typ, c.Message)
			}
		}
	}
}

// TestApplyPoliciesParamsPolicyLast (decision 79, review R1): the trimmed
// gpureservation-policy is never in force while gpureservation-static-policy,
// which took over its rules that read no parameter, is unbound. On an
// upgrade the old full policy stays in force until the static binding and
// gpureservation-policy-updates are applied; only then is the trimmed policy
// applied, type-checked, and its binding narrowed to creates. A policy of
// the first stage that does not type-check stops before gpureservation-policy
// is touched; the trimmed policy that does not type-check leaves its creates
// binding as it was.
func TestApplyPoliciesParamsPolicyLast(t *testing.T) {
	r, err := Render(FromSpec(baseSpec(), Images{}))
	if err != nil {
		t.Fatal(err)
	}
	objs := r[PartPolicies]
	const (
		staticPolicy  = "ValidatingAdmissionPolicy/gpureservation-static-policy"
		staticBinding = "ValidatingAdmissionPolicyBinding/gpureservation-static-policy"
		updates       = "ValidatingAdmissionPolicyBinding/" + ParamsPolicy + "-updates"
		trimmed       = "ValidatingAdmissionPolicy/" + ParamsPolicy
		creates       = "ValidatingAdmissionPolicyBinding/" + paramsPolicyBinding
	)
	warn := map[string]any{"observedGeneration": int64(3), "typeChecking": map[string]any{"expressionWarnings": []any{
		map[string]any{"fieldRef": "spec.validations[0].expression", "warning": "undefined field 'nope'"},
	}}}
	run := func(k *policyKube) (bool, *v1alpha1.OpenGPUaaS) {
		t.Helper()
		rec := &Reconciler{Kube: k, TypeCheckWait: 50 * time.Millisecond}
		cr := &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName, Generation: 2}}
		ok, _, _, err := rec.applyPolicies(context.Background(), cr, objs, false)
		if err != nil {
			t.Fatal(err)
		}
		return ok, cr
	}
	index := func(applied []string, name string) int {
		for i, a := range applied {
			if a == name {
				return i
			}
		}
		return -1
	}

	k := &policyKube{}
	if ok, _ := run(k); !ok {
		t.Fatalf("clean: not applied: %v", k.applied)
	}
	at := func(name string) int {
		i := index(k.applied, name)
		if i < 0 {
			t.Fatalf("%s not applied: %v", name, k.applied)
		}
		return i
	}
	if !(at(staticPolicy) < at(staticBinding) && at(staticBinding) < at(trimmed) && at(updates) < at(trimmed) && at(trimmed) < at(creates)) {
		t.Errorf("order %v: want the static policy and its binding, then %s, before the trimmed %s and then its creates binding", k.applied, updates, ParamsPolicy)
	}
	if at(creates) != len(k.applied)-1 {
		t.Errorf("%s is not the last object applied: %v", creates, k.applied)
	}
	if n := len(k.applied); n != len(objs) {
		t.Errorf("applied %d objects, want %d (each once): %v", n, len(objs), k.applied)
	}

	// A fresh install: gpureservation-policy does not exist yet, and the API
	// server refuses a binding with parameters to it, so both of its
	// bindings follow it (there is no old policy to keep in force).
	k = &policyKube{fresh: map[string]bool{ParamsPolicy: true}}
	if ok, cr := run(k); !ok {
		t.Fatalf("fresh install: not applied: %v, conditions %+v", k.applied, cr.Status.Conditions)
	}
	if !(at(staticBinding) < at(trimmed) && at(trimmed) < at(updates) && at(trimmed) < at(creates)) || len(k.applied) != len(objs) {
		t.Errorf("fresh install: order %v: want the static binding, then %s, then its two bindings, each once", k.applied, ParamsPolicy)
	}

	// The static policy does not type-check: gpureservation-policy is not
	// touched, so the old full policy stays in force.
	k = &policyKube{status: map[string]map[string]any{"gpureservation-static-policy": warn}}
	if ok, _ := run(k); ok {
		t.Fatal("static policy with a warning: applied")
	}
	for _, name := range []string{staticBinding, updates, trimmed, creates} {
		if index(k.applied, name) >= 0 {
			t.Errorf("static policy with a warning: %s applied: %v", name, k.applied)
		}
	}

	// The trimmed policy does not type-check, its binding being in place
	// (an upgrade): the static and updates bindings are in force, the
	// creates binding is not re-applied, and the message says it is bound.
	k = &policyKube{status: map[string]map[string]any{ParamsPolicy: warn}, bound: map[string]bool{paramsPolicyBinding: true}}
	ok, cr := run(k)
	if ok {
		t.Fatal("trimmed policy with a warning: applied")
	}
	if index(k.applied, staticBinding) < 0 || index(k.applied, updates) < 0 || index(k.applied, creates) >= 0 {
		t.Errorf("trimmed policy with a warning: applied %v", k.applied)
	}
	if c := meta.FindStatusCondition(cr.Status.Conditions, ConditionPoliciesTypeChecked); c == nil || c.Reason != ReasonExpressionError ||
		!strings.Contains(c.Message, "the policy "+ParamsPolicy+" failed") || !strings.Contains(c.Message, "already bound") {
		t.Errorf("trimmed policy with a warning: condition %+v", c)
	}
}

// TestTypeCheckStandingClock: a Reconciler clock that stands still does not
// keep typeCheck waiting past its bounded number of reads.
func TestTypeCheckStandingClock(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	k := &policyKube{status: map[string]map[string]any{"p": {"observedGeneration": int64(2)}}}
	rec := &Reconciler{Kube: k, TypeCheckWait: 50 * time.Millisecond, Now: func() time.Time { return t0 }}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pending, warnings, err := rec.typeCheck(ctx, []string{"p"})
	if err != nil || len(warnings) != 0 || len(pending) != 1 {
		t.Fatalf("pending %v, warnings %v, err %v; want p pending", pending, warnings, err)
	}
}
