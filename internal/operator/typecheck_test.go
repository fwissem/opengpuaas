package operator

import (
	"context"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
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
// chooses, as the API server's type checker would write it.
type policyKube struct {
	Kube
	applied []string
	status  map[string]map[string]any
}

func (k *policyKube) Apply(_ context.Context, u *unstructured.Unstructured) error {
	k.applied = append(k.applied, u.GetKind()+"/"+u.GetName())
	return nil
}

func (k *policyKube) Get(_ context.Context, key client.ObjectKey, obj client.Object) error {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || u.GetKind() != "ValidatingAdmissionPolicy" {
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
		cr := &v1alpha1.DRAGPUPortal{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.DRAGPUPortalName, Generation: 1}}
		ok, res, err := rec.applyPolicies(context.Background(), cr, objs)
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
		boundCount := 0
		for i, a := range k.applied {
			if strings.HasPrefix(a, "ValidatingAdmissionPolicyBinding/") {
				boundCount++
				if i < len(policies) {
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
		if boundCount != 0 || len(k.applied) != len(policies) {
			t.Errorf("%s: applied %v, want the policies only", tc.name, k.applied)
		}
		if ready := meta.FindStatusCondition(cr.Status.Conditions, ConditionReady); ready == nil || ready.Status != metav1.ConditionFalse {
			t.Errorf("%s: Ready %+v", tc.name, ready)
		}
		if tc.reason == ReasonExpressionError && (!strings.Contains(c.Message, broken) || !strings.Contains(c.Message, "spec.validations[0].expression") || !strings.Contains(c.Message, "no matching overload")) {
			t.Errorf("%s: message %q names neither the policy nor the warning", tc.name, c.Message)
		}
	}
}
