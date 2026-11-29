package operator

import (
	"context"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// ConditionPoliciesTypeChecked reports the API server's type check of the
// application's admission policies.
const ConditionPoliciesTypeChecked = "PoliciesTypeChecked"

// Reasons of the PoliciesTypeChecked condition.
const (
	ReasonTypeChecked      = "TypeChecked"
	ReasonExpressionError  = "ExpressionError"
	ReasonTypeCheckPending = "TypeCheckPending"
)

// DefaultTypeCheckWait is how long a reconcile waits for the API server to
// type-check the policies it has just applied before it requeues.
const DefaultTypeCheckWait = 10 * time.Second

// ExpressionWarning is one entry of status.typeChecking.expressionWarnings
// of a ValidatingAdmissionPolicy.
type ExpressionWarning struct {
	Policy   string
	FieldRef string
	Warning  string
}

func (w ExpressionWarning) String() string {
	return fmt.Sprintf("ValidatingAdmissionPolicy %s: %s: %s", w.Policy, w.FieldRef, w.Warning)
}

// TypeCheckResult reads the type check of a live ValidatingAdmissionPolicy.
// The API server accepts an expression that parses but does not type-check
// and only records a warning in status.typeChecking; with failurePolicy Fail
// every request the policy matches is then denied. done is false until the
// type checker has seen the current generation: status.observedGeneration
// equals metadata.generation and status.typeChecking is present (an older
// generation's result, after an upgrade or a change of the settings, does
// not count).
func TypeCheckResult(u *unstructured.Unstructured) (done bool, warnings []ExpressionWarning) {
	observed, _, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
	if observed != u.GetGeneration() {
		return false, nil
	}
	tc, found, _ := unstructured.NestedMap(u.Object, "status", "typeChecking")
	if !found || tc == nil {
		return false, nil
	}
	list, _, _ := unstructured.NestedSlice(tc, "expressionWarnings")
	for _, item := range list {
		m, _ := item.(map[string]any)
		ref, _ := m["fieldRef"].(string)
		msg, _ := m["warning"].(string)
		warnings = append(warnings, ExpressionWarning{Policy: u.GetName(), FieldRef: ref, Warning: msg})
	}
	return true, warnings
}

func (r *Reconciler) typeCheckWait() time.Duration {
	if r.TypeCheckWait > 0 {
		return r.TypeCheckWait
	}
	return DefaultTypeCheckWait
}

// typeCheck waits, up to typeCheckWait, until the API server has
// type-checked the current generation of every named policy, and returns
// the policies still pending and the warnings found.
func (r *Reconciler) typeCheck(ctx context.Context, names []string) (pending []string, warnings []ExpressionWarning, err error) {
	deadline := time.Now().Add(r.typeCheckWait())
	for {
		pending, warnings = nil, nil
		for _, name := range names {
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(vapGVK)
			if err := r.Kube.Get(ctx, client.ObjectKey{Name: name}, u); err != nil {
				return nil, nil, fmt.Errorf("get ValidatingAdmissionPolicy %s: %w", name, err)
			}
			done, w := TypeCheckResult(u)
			if !done {
				pending = append(pending, name)
			}
			warnings = append(warnings, w...)
		}
		if len(warnings) > 0 || len(pending) == 0 || time.Now().After(deadline) {
			return pending, warnings, nil
		}
		select {
		case <-ctx.Done():
			return pending, warnings, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// splitPolicies separates the policies of a part from their bindings.
func splitPolicies(objs []*unstructured.Unstructured) (policies, bindings []*unstructured.Unstructured) {
	for _, u := range objs {
		if u.GetKind() == "ValidatingAdmissionPolicyBinding" {
			bindings = append(bindings, u)
		} else {
			policies = append(policies, u)
		}
	}
	return policies, bindings
}

// applyPolicies applies the policies of the part, waits for the API
// server's type check of each, and applies the bindings only when every
// expression type-checks: a policy with failurePolicy Fail whose expression
// does not compile denies everything it matches (every pod write in the
// cluster for several of them) once it is bound. ok is false when nothing
// after the policies may be applied; the caller then returns res.
func (r *Reconciler) applyPolicies(ctx context.Context, cr *v1alpha1.DRAGPUPortal, objs []*unstructured.Unstructured) (ok bool, res ctrl.Result, err error) {
	policies, bindings := splitPolicies(objs)
	if err := r.applyPart(ctx, cr, PartPolicies, policies); err != nil {
		return false, ctrl.Result{}, err
	}
	names := make([]string, 0, len(policies))
	for _, u := range policies {
		names = append(names, u.GetName())
	}
	pending, warnings, err := r.typeCheck(ctx, names)
	if err != nil {
		return false, ctrl.Result{}, err
	}
	if len(warnings) > 0 {
		msg := fmt.Sprintf("%s does not compile (%d expression warnings in all); the policy bindings, the roles and everything after them are not applied, since a bound policy that fails closed would deny every request it matches. "+
			"Fix the expression (oc get validatingadmissionpolicy %s -o jsonpath='{.status.typeChecking}')", warnings[0], len(warnings), warnings[0].Policy)
		setCondition(cr, ConditionPoliciesTypeChecked, false, ReasonExpressionError, msg)
		notReady(cr, ReasonExpressionError, msg)
		return false, ctrl.Result{RequeueAfter: waitAssignment}, nil
	}
	if len(pending) > 0 {
		msg := "the API server has not type-checked the current generation of " + strings.Join(pending, ", ") + " yet; the policy bindings and everything after them wait for it"
		setCondition(cr, ConditionPoliciesTypeChecked, false, ReasonTypeCheckPending, msg)
		notReady(cr, ReasonTypeCheckPending, msg)
		return false, ctrl.Result{RequeueAfter: waitShort}, nil
	}
	setCondition(cr, ConditionPoliciesTypeChecked, true, ReasonTypeChecked, fmt.Sprintf("the API server type-checked the %d policies without warnings", len(policies)))
	if err := r.applyPart(ctx, cr, PartPolicies, bindings); err != nil {
		return false, ctrl.Result{}, err
	}
	setCondition(cr, ConditionFor(PartPolicies), true, "Applied", fmt.Sprintf("%d objects applied", len(objs)))
	return true, ctrl.Result{}, nil
}
