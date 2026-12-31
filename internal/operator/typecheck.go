package operator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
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
// type-check the policies it has just applied before it requeues (after
// waitShort): short, so that the reconcile worker is not held.
const DefaultTypeCheckWait = 2 * time.Second

// typeCheckPoll is how often typeCheck reads the policies while it waits.
const typeCheckPoll = 250 * time.Millisecond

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
// the policies still pending and the warnings found. It stops at the first
// read that finds a warning. The deadline is taken from the Reconciler's
// clock, and the number of reads is bounded as well, so that a test clock
// that stands still cannot keep it waiting.
func (r *Reconciler) typeCheck(ctx context.Context, names []string) (pending []string, warnings []ExpressionWarning, err error) {
	wait := r.typeCheckWait()
	deadline := r.now().Add(wait)
	for reads := int64(wait/typeCheckPoll) + 1; ; reads-- {
		pending, warnings = nil, nil
		for _, name := range names {
			u, err := r.getPolicy(ctx, name)
			if err != nil {
				return nil, nil, err
			}
			done, w := TypeCheckResult(u)
			if !done {
				pending = append(pending, name)
			}
			warnings = append(warnings, w...)
		}
		if len(warnings) > 0 || len(pending) == 0 || reads <= 1 || !r.now().Before(deadline) {
			return pending, warnings, nil
		}
		timer := time.NewTimer(typeCheckPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return pending, warnings, ctx.Err()
		case <-timer.C:
		}
	}
}

// policyBound reports whether a binding of the named policy exists: on an
// upgrade, a change of the settings and at the tightening step the
// bindings are live, and a policy that does not type-check denies every
// request it matches as soon as it is applied.
func (r *Reconciler) policyBound(ctx context.Context, policy string, bindings []*unstructured.Unstructured) (bool, error) {
	for _, b := range bindings {
		if name, _, _ := unstructured.NestedString(b.Object, "spec", "policyName"); name != policy {
			continue
		}
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(b.GroupVersionKind())
		err := r.Kube.Get(ctx, client.ObjectKey{Name: b.GetName()}, u)
		if err == nil {
			return true, nil
		}
		if !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("get ValidatingAdmissionPolicyBinding %s: %w", b.GetName(), err)
		}
	}
	return false, nil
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
// fails the API server's type check denies everything it matches (every pod write in the
// cluster for several of them) once it is bound. ok is false when nothing
// after the policies may be applied; the caller then returns res.
//
// It does so in two stages (decision 79): first every other policy and
// binding, gpureservation-static-policy among them, then
// gpureservation-policy and its bindings. On an upgrade the binding
// gpureservation-policy-updates is applied between the two stages, before
// the policy is trimmed: the rules gpureservation-static-policy took over
// are thus in force before they leave gpureservation-policy, until then the
// old full policy is, through its old binding. The API server refuses a
// binding with parameters to a policy that does not exist yet (the
// operator may not get every resource), so on a fresh install, where there
// is no old policy to keep in force, it follows the policy.
//
// refused: the GPU stack switch has to go off and that was refused. It is
// written again as soon as the policies are, before their type check: the one
// that guards the parameters may have been repaired. on is not nil when the
// switch may be on all the same (errStackSwitchOn), and the conditions say so:
// the policies are applied, but the device-plugin names stay those of before
// (applyParameters).
func (r *Reconciler) applyPolicies(ctx context.Context, cr *v1alpha1.OpenGPUaaS, objs []*unstructured.Unstructured, refused bool) (ok bool, on error, res ctrl.Result, err error) {
	defer func() {
		if on != nil {
			reportStackSwitch(cr, on)
		}
	}()
	var first, last []*unstructured.Unstructured
	var updates *unstructured.Unstructured
	for _, u := range objs {
		isBinding := u.GetKind() == "ValidatingAdmissionPolicyBinding"
		switch {
		case (u.GetKind() == "ValidatingAdmissionPolicy" && u.GetName() == ParamsPolicy) || (isBinding && u.GetName() == paramsPolicyBinding):
			last = append(last, u)
		case isBinding && u.GetName() == paramsUpdatesBinding:
			updates = u
		default:
			first = append(first, u)
		}
	}
	_, allBindings := splitPolicies(objs)
	n, ok, on, res, err := r.applyPolicyStage(ctx, cr, first, allBindings, refused)
	if !ok || err != nil {
		return ok, on, res, err
	}
	policies := n
	if updates != nil {
		_, err := r.getPolicy(ctx, ParamsPolicy)
		switch {
		case apierrors.IsNotFound(err):
			last = append(last, updates)
		case err != nil:
			return false, on, ctrl.Result{}, err
		default:
			if err := r.applyPart(ctx, cr, PartPolicies, []*unstructured.Unstructured{updates}); err != nil {
				return false, on, ctrl.Result{}, err
			}
		}
	}
	n, ok, _, res, err = r.applyPolicyStage(ctx, cr, last, allBindings, false)
	if !ok || err != nil {
		return ok, on, res, err
	}
	policies += n
	setCondition(cr, ConditionPoliciesTypeChecked, true, ReasonTypeChecked, fmt.Sprintf("the API server type-checked the %d policies without warnings", policies))
	setCondition(cr, ConditionFor(PartPolicies), true, "Applied", fmt.Sprintf("%d objects applied", len(objs)))
	return true, on, ctrl.Result{}, nil
}

// applyPolicyStage applies the policies of objs, waits for their type
// check, and applies the bindings of objs only when every expression
// type-checks. It returns the number of policies; ok is false when nothing
// after them may be applied. allBindings are the bindings of every stage:
// a policy bound by one of them denies requests as soon as it is applied.
// refused and on are those of applyPolicies.
func (r *Reconciler) applyPolicyStage(ctx context.Context, cr *v1alpha1.OpenGPUaaS, objs, allBindings []*unstructured.Unstructured, refused bool) (n int, ok bool, on error, res ctrl.Result, err error) {
	policies, bindings := splitPolicies(objs)
	err = r.applyPart(ctx, cr, PartPolicies, policies)
	kept := errors.Is(err, errStackSwitchOn)
	if kept {
		err = nil
	}
	if kept || refused { // also when another policy failed: the guard may be repaired
		if on = r.stackSwitchOff(ctx, cr.Status.Namespace); on == nil {
			setCondition(cr, ConditionFor(PartConfiguration), false, "Waiting", "the GPU stack switch is off; the other parameters wait for the policies")
			if kept {
				err = r.applyPart(ctx, cr, PartPolicies, extendedPolicyOf(policies))
			}
		}
	}
	if errors.Is(err, errStackSwitchOn) { // turned on again meanwhile, or no ConfigMap
		on, err = err, nil
	} else if kept && on != nil {
		on = fmt.Errorf("%w; %w", on, errNamesHeld)
	}
	if err != nil {
		return 0, false, on, ctrl.Result{}, err
	}
	names := make([]string, 0, len(policies))
	for _, u := range policies {
		names = append(names, u.GetName())
	}
	pending, warnings, err := r.typeCheck(ctx, names)
	if err != nil {
		return 0, false, on, ctrl.Result{}, err
	}
	if len(warnings) > 0 {
		// Bound counts across every policy with a warning: the first bound
		// one is reported, since it is denying requests now.
		w, bound := warnings[0], false
		checked := map[string]bool{}
		for _, x := range warnings {
			if checked[x.Policy] {
				continue
			}
			checked[x.Policy] = true
			b, err := r.policyBound(ctx, x.Policy, allBindings)
			if err != nil {
				return 0, false, on, ctrl.Result{}, err
			}
			if b {
				w, bound = x, true
				break
			}
		}
		var msg string
		if bound {
			// On an upgrade or at the tightening step: the expressions come
			// from the policies embedded in this operator version; the
			// settings in the spec cannot fix them.
			msg = fmt.Sprintf("the policy %s failed the API server's type check at %s: %s (%d expression warnings in all); it is already bound and denies every request it matches; "+
				"its expressions are embedded in this operator version, so roll the operator back (the settings in the spec cannot fix it). Nothing after the policies is applied",
				w.Policy, w.FieldRef, w.Warning, len(warnings))
		} else {
			msg = fmt.Sprintf("the policy %s failed the API server's type check at %s: %s (%d expression warnings in all); the policy bindings, the roles and everything after them are not applied, since a bound policy that fails closed would deny every request it matches. "+
				"Check with: oc get validatingadmissionpolicy %s -o jsonpath='{.status.typeChecking}'. Most likely a literal of the wrong type for the field it is compared with", w.Policy, w.FieldRef, w.Warning, len(warnings), w.Policy)
		}
		setCondition(cr, ConditionPoliciesTypeChecked, false, ReasonExpressionError, msg)
		setCondition(cr, ConditionFor(PartPolicies), false, ReasonExpressionError, msg)
		notReady(cr, ReasonExpressionError, msg)
		return 0, false, on, ctrl.Result{RequeueAfter: waitAssignment}, nil
	}
	if len(pending) > 0 {
		msg := "the API server has not type-checked the current generation of " + strings.Join(pending, ", ") + " yet; the policy bindings and everything after them wait for it. " +
			"status.typeChecking is written by the ValidatingAdmissionPolicy status controller of kube-controller-manager; check oc get validatingadmissionpolicy " + pending[0] + " -o yaml"
		setCondition(cr, ConditionPoliciesTypeChecked, false, ReasonTypeCheckPending, msg)
		setCondition(cr, ConditionFor(PartPolicies), false, ReasonTypeCheckPending, msg)
		notReady(cr, ReasonTypeCheckPending, msg)
		return 0, false, on, ctrl.Result{RequeueAfter: waitShort}, nil
	}
	if err := r.applyPart(ctx, cr, PartPolicies, bindings); err != nil {
		return 0, false, on, ctrl.Result{}, err
	}
	return len(policies), true, on, ctrl.Result{}, nil
}
