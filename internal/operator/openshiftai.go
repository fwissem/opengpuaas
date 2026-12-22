package operator

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/version"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
)

// The OpenShift AI option (spec.openshiftAI, decision 101). Its objects are
// those of deploy/components/openshift-ai, all of them in PartOpenShiftAI.
const (
	// OpenShiftAIName names the helper's objects and its webhook
	// configuration.
	OpenShiftAIName = "opengpuaas-openshift-ai"
	// WebhookRestrictionPolicy narrows the operator's right to write webhook
	// configurations, which RBAC can narrow by name for a change but not for
	// a create.
	WebhookRestrictionPolicy = "operator-restrictions-webhook"
	// profileRole names the ClusterRole, and its binding, that lets the
	// controller write the reservations' hardware profiles, and profileFence
	// the policy, and its binding, that narrows it (decision 102).
	profileRole  = "opengpuaas-controller-openshift-ai"
	profileFence = "controller-restrictions-profiles"
)

// Reasons of the OpenShiftAIReady condition, besides those of the policies'
// type check.
const (
	ReasonOpenShiftAINotFound = "OpenShiftAINotFound"
	ReasonOpenShiftAITooOld   = "OpenShiftAITooOld"
	// ReasonDisablingProfiles: the option goes once OpenShift AI offers no
	// reservation's profile any more.
	ReasonDisablingProfiles = "DisablingProfiles"
	// ReasonWebhookLeft, of the Deleting condition too: somebody else's
	// webhook configuration calls the helper, which stays until it is gone.
	ReasonWebhookLeft = "WebhookLeft"
)

// openShiftAIMinimum is the first OpenShift AI whose workbenches and model
// servers keep the claim the helper attaches.
var openShiftAIMinimum = version.MajorMinor(3, 5)

// openShiftAIObjects returns the option's objects with the settings.
func openShiftAIObjects(s Settings) ([]*unstructured.Unstructured, error) {
	objs, err := embeddedObjects("OpenShift AI option", openShiftAIYAML)
	if err != nil {
		return nil, err
	}
	for _, u := range objs {
		err := transform(u, s)
		if err == nil {
			switch u.GetKind() {
			case "ValidatingAdmissionPolicyBinding":
				if u.GetName() == profileFence { // it judges the controller everywhere
					break
				}
				err = setTeamSelector(u.Object, s.TeamLabel, "spec", "matchResources", "namespaceSelector", "matchExpressions")
			case "MutatingWebhookConfiguration":
				err = setWebhook(u, s)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", u.GetKind(), u.GetName(), err)
		}
	}
	return objs, nil
}

// setTeamSelector puts the team label of the settings into the match
// expressions at path.
func setTeamSelector(obj map[string]any, teamLabel string, path ...string) error {
	exprs, _, err := unstructured.NestedSlice(obj, path...)
	if err != nil {
		return err
	}
	if len(exprs) == 0 {
		return fmt.Errorf("no namespace selector on the team label")
	}
	for _, e := range exprs {
		m := e.(map[string]any)
		if m["key"] != DefaultTeamLabel {
			return fmt.Errorf("a namespace selector on %v, want %s only", m["key"], DefaultTeamLabel)
		}
		m["key"] = teamLabel
	}
	return unstructured.SetNestedSlice(obj, exprs, path...)
}

func setWebhook(u *unstructured.Unstructured, s Settings) error {
	hooks, _, err := unstructured.NestedSlice(u.Object, "webhooks")
	if err != nil {
		return err
	}
	if len(hooks) != 1 {
		return fmt.Errorf("has %d webhooks, want 1", len(hooks))
	}
	h := hooks[0].(map[string]any)
	if err := unstructured.SetNestedField(h, s.Namespace, "clientConfig", "service", "namespace"); err != nil {
		return err
	}
	if err := setTeamSelector(h, s.TeamLabel, "namespaceSelector", "matchExpressions"); err != nil {
		return err
	}
	return unstructured.SetNestedSlice(u.Object, hooks, "webhooks")
}

// WebhookRestriction returns the policy and binding that admit, from the
// operator's user alone, one webhook configuration with exactly the content
// of config, the rendered one: a rule on the name alone would let the same
// configuration take in Secrets. Everyone else's writes are left alone, the
// service CA's of the caBundle among them, which is not compared. Like
// SecretRestriction it guards against operator defects, not against a stolen
// operator token, which can patch the policy away, and it is kept once it
// was applied.
func WebhookRestriction(id Identity, config *unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	hooks, _, err := unstructured.NestedSlice(config.Object, "webhooks")
	if err != nil {
		return nil, err
	}
	if len(hooks) != 1 {
		return nil, fmt.Errorf("the webhook configuration has %d webhooks, want 1", len(hooks))
	}
	h := hooks[0].(map[string]any)
	str := func(m map[string]any, path ...string) string {
		s, _, _ := unstructured.NestedString(m, path...)
		return celString(s)
	}
	num := func(m map[string]any, path ...string) string {
		v, _, _ := unstructured.NestedFieldNoCopy(m, path...)
		return fmt.Sprint(v)
	}
	list := func(m map[string]any, path ...string) string {
		l, _, _ := unstructured.NestedStringSlice(m, path...)
		return celList(l)
	}
	and := []string{
		"object.metadata.name == " + celString(config.GetName()),
		"has(object.webhooks) && size(object.webhooks) == 1",
		"object.webhooks[0].name == " + str(h, "name"),
		"object.webhooks[0].admissionReviewVersions == " + list(h, "admissionReviewVersions"),
		"!has(object.webhooks[0].clientConfig.url) && has(object.webhooks[0].clientConfig.service)",
	}
	const svc = "object.webhooks[0].clientConfig.service."
	and = append(and,
		svc+"name == "+str(h, "clientConfig", "service", "name"),
		svc+"namespace == "+str(h, "clientConfig", "service", "namespace"),
		"has("+svc+"path) && "+svc+"path == "+str(h, "clientConfig", "service", "path"),
		"has("+svc+"port) && "+svc+"port == "+num(h, "clientConfig", "service", "port"),
	)
	rules, _, _ := unstructured.NestedSlice(h, "rules")
	and = append(and, fmt.Sprintf("has(object.webhooks[0].rules) && size(object.webhooks[0].rules) == %d", len(rules)))
	for i, r := range rules {
		m, at := r.(map[string]any), fmt.Sprintf("object.webhooks[0].rules[%d].", i)
		for _, f := range []string{"apiGroups", "apiVersions", "operations", "resources"} {
			and = append(and, at+f+" == "+list(m, f))
		}
		and = append(and, "has("+at+"scope) && "+at+"scope == "+str(m, "scope"))
	}
	for _, f := range []string{"matchPolicy", "failurePolicy", "reinvocationPolicy", "sideEffects"} {
		and = append(and, "has(object.webhooks[0]."+f+") && object.webhooks[0]."+f+" == "+str(h, f))
	}
	and = append(and, "has(object.webhooks[0].timeoutSeconds) && object.webhooks[0].timeoutSeconds == "+num(h, "timeoutSeconds"))
	// The API server writes an empty objectSelector when there is none.
	and = append(and, "(!has(object.webhooks[0].objectSelector) || (!has(object.webhooks[0].objectSelector.matchLabels) && !has(object.webhooks[0].objectSelector.matchExpressions)))")
	const sel = "object.webhooks[0].namespaceSelector"
	exprs, _, _ := unstructured.NestedSlice(h, "namespaceSelector", "matchExpressions")
	and = append(and, fmt.Sprintf("has(%[1]s) && !has(%[1]s.matchLabels) && has(%[1]s.matchExpressions) && size(%[1]s.matchExpressions) == %[2]d", sel, len(exprs)))
	for i, e := range exprs {
		m, at := e.(map[string]any), fmt.Sprintf("%s.matchExpressions[%d].", sel, i)
		and = append(and, at+"key == "+str(m, "key"), at+"operator == "+str(m, "operator"))
		if _, ok := m["values"]; ok {
			and = append(and, "has("+at+"values) && "+at+"values == "+list(m, "values"))
		} else {
			and = append(and, "!has("+at+"values)")
		}
	}
	conds, _, _ := unstructured.NestedSlice(h, "matchConditions")
	and = append(and, fmt.Sprintf("has(object.webhooks[0].matchConditions) && size(object.webhooks[0].matchConditions) == %d", len(conds)))
	for i, c := range conds {
		m, at := c.(map[string]any), fmt.Sprintf("object.webhooks[0].matchConditions[%d].", i)
		and = append(and, at+"name == "+str(m, "name"), at+"expression == "+str(m, "expression"))
	}
	// One validation per line of the list: an error names what differs.
	validations := make([]any, len(and))
	for i, e := range and {
		validations[i] = map[string]any{
			"expression": e,
			"message": "the GPU portal operator may write only the webhook configuration " + config.GetName() +
				", with the content this version of the operator ships",
			"reason": "Forbidden",
		}
	}
	policy := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingAdmissionPolicy",
		"metadata":   map[string]any{"name": WebhookRestrictionPolicy, "labels": managedLabels("operator")},
		"spec": map[string]any{
			"failurePolicy": "Fail",
			"matchConstraints": map[string]any{
				"resourceRules": []any{map[string]any{
					"apiGroups":   []any{"admissionregistration.k8s.io"},
					"apiVersions": []any{"v1"},
					"operations":  []any{"CREATE", "UPDATE"},
					"resources":   []any{"mutatingwebhookconfigurations"},
				}},
			},
			"matchConditions": []any{map[string]any{
				"name":       "is-the-operator",
				"expression": "request.userInfo.username == " + celString(id.User),
			}},
			"validations": validations,
		},
	}}
	binding := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingAdmissionPolicyBinding",
		"metadata":   map[string]any{"name": WebhookRestrictionPolicy, "labels": managedLabels("operator")},
		"spec":       map[string]any{"policyName": WebhookRestrictionPolicy, "validationActions": []any{"Deny"}},
	}}
	return []*unstructured.Unstructured{policy, binding}, nil
}

// openShiftAI installs, repairs or removes the OpenShift AI option after the
// application, and returns res with the requeue the option needs. It
// reports on its own condition only: OpenShift AI is another product, whose
// absence, version or schemas must never hold the application (M7 of the
// design's review).
//
// On or off: the fence of the operator's own right. On, once the application
// is ready: the policies and their type check; the helper; the webhook, once the helper
// runs; the policies' bindings, so that a helper that never starts refuses
// nobody's workload; and last what offers the reservations' hardware profiles
// to users, the controller's right and the switch. The other way round, the
// profiles go first: one still offered with no helper starts workloads
// without a GPU, in silence. OpenShift AI missing or too old, or a policy
// that does not type-check, removes the option: bound, such a policy could
// refuse every write of a workbench. An answer that cannot be read changes
// nothing.
func (r *Reconciler) openShiftAI(ctx context.Context, cr *v1alpha1.OpenGPUaaS, s Settings, res ctrl.Result) ctrl.Result {
	typ := ConditionFor(PartOpenShiftAI)
	log := ctrl.LoggerFrom(ctx)
	// report sets the condition and asks for a reconcile no later than wait.
	report := func(status metav1.ConditionStatus, reason, msg string, err error) ctrl.Result {
		if err != nil {
			log.Error(err, "the OpenShift AI option", "reason", reason)
			msg += ": " + err.Error()
		}
		meta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
			Type: typ, Status: status, Reason: reason, Message: msg, ObservedGeneration: cr.Generation,
		})
		wait := waitAssignment
		switch reason {
		case ReasonTypeCheckPending, "WaitingForCertificate", ReasonDisablingProfiles:
			wait = waitShort
		case "RollingOut":
			wait = waitRollout
		case "Installed", ReasonOpenShiftAINotFound, ReasonOpenShiftAITooOld, ReasonExpressionError:
			wait = resyncPeriod
		}
		if res.RequeueAfter == 0 || res.RequeueAfter > wait {
			res.RequeueAfter = wait
		}
		return res
	}
	failed := func(what string, err error) ctrl.Result {
		return report(metav1.ConditionFalse, "ApplyFailed", what, err)
	}
	removed := func(reason, msg string) ctrl.Result {
		if left, err := r.foreignWebhook(ctx, s.Namespace); err != nil {
			return report(metav1.ConditionFalse, "RemoveFailed", msg+"; nothing was removed", err)
		} else if left != "" {
			return report(metav1.ConditionFalse, ReasonWebhookLeft, msg+"; "+left+webhookWaits, nil)
		}
		offered, err := r.withdrawProfiles(ctx, s)
		if err != nil {
			return report(metav1.ConditionFalse, "RemoveFailed", msg+"; the hardware profiles could not be switched off", err)
		}
		if offered != "" && reason != ReasonExpressionError {
			return report(metav1.ConditionFalse, ReasonDisablingProfiles, msg+"; "+offered, nil)
		}
		if err := r.removeOpenShiftAI(ctx, s, offered != ""); err != nil {
			return report(metav1.ConditionFalse, "RemoveFailed", msg+"; the option's objects could not all be removed", err)
		}
		if offered != "" {
			res = report(metav1.ConditionFalse, reason, msg+"; the option is removed but for the controller's right: "+offered, nil)
			res.RequeueAfter = min(res.RequeueAfter, waitShort)
			return res
		}
		return report(metav1.ConditionFalse, reason, msg+"; nothing of the option is installed", nil)
	}
	unexpected := func(foreign []string) ctrl.Result {
		return report(metav1.ConditionFalse, "UnexpectedObjects", "these objects have the option's names and were not made by the operator (label "+ManagedByLabel+"): "+
			strings.Join(foreign, ", ")+": delete them, or turn the option off", nil)
	}
	apply := func(objs ...*unstructured.Unstructured) error {
		for _, u := range objs {
			if err := r.Kube.Apply(ctx, u); err != nil {
				return fmt.Errorf("%s %s: %w", u.GetKind(), u.GetName(), err)
			}
		}
		return nil
	}

	objs, err := openShiftAIObjects(s)
	if err != nil {
		return failed("cannot render the option", err)
	}
	var policies, bindings, helper, rights []*unstructured.Unstructured
	var webhook *unstructured.Unstructured
	for _, u := range objs {
		switch u.GetKind() {
		case "ValidatingAdmissionPolicy":
			policies = append(policies, u)
		case "ValidatingAdmissionPolicyBinding":
			bindings = append(bindings, u)
		case "MutatingWebhookConfiguration":
			webhook = u
		default:
			if u.GetName() == profileRole {
				rights = append(rights, u)
			} else {
				helper = append(helper, u)
			}
		}
	}
	if webhook == nil {
		return failed("cannot render the option", fmt.Errorf("no webhook configuration"))
	}
	fence, err := WebhookRestriction(r.identity(), webhook)
	if err != nil {
		return failed("cannot render the fence of the operator's webhook right", err)
	}
	// The fence on every pass, the option on or off: the operator holds the
	// right it narrows at all times.
	foreign, err := r.foreignObjects(ctx, fence)
	if err == nil && len(foreign) == 0 {
		err = apply(fence...)
	}

	if !s.OpenShiftAI {
		if err == nil && len(foreign) == 0 && r.openShiftAIRemoved && meta.FindStatusCondition(cr.Status.Conditions, typ) == nil {
			return res
		}
		fenceErr := err // the removal does not wait for the fence
		if left, err := r.foreignWebhook(ctx, s.Namespace); err != nil {
			return report(metav1.ConditionFalse, "RemoveFailed", "the option is off, but nothing was removed", err)
		} else if left != "" {
			return report(metav1.ConditionFalse, ReasonWebhookLeft, "the option is off, but "+left+webhookWaits, nil)
		}
		offered, err := r.withdrawProfiles(ctx, s)
		if err != nil {
			return report(metav1.ConditionFalse, "RemoveFailed", "the option is off, but the hardware profiles could not be switched off", err)
		}
		if offered != "" {
			return report(metav1.ConditionFalse, ReasonDisablingProfiles, "the option is off; "+offered, nil)
		}
		if err := r.removeOpenShiftAI(ctx, s, false); err != nil {
			return report(metav1.ConditionFalse, "RemoveFailed", "the option is off, but its objects could not all be removed", err)
		}
		if fenceErr != nil {
			return failed("the fence of the operator's webhook right is not applied", fenceErr)
		}
		if len(foreign) > 0 {
			return unexpected(foreign)
		}
		meta.RemoveStatusCondition(&cr.Status.Conditions, typ)
		r.openShiftAIRemoved = true
		return res
	}
	r.openShiftAIRemoved = false
	if err != nil {
		return failed("the fence of the operator's webhook right is not applied", err)
	}
	if len(foreign) > 0 {
		return unexpected(foreign)
	}
	if !meta.IsStatusConditionTrue(cr.Status.Conditions, ConditionReady) {
		// What an earlier pass installed stays as it is, its condition too.
		if meta.FindStatusCondition(cr.Status.Conditions, typ) == nil {
			return report(metav1.ConditionFalse, "WaitingForApplication", "the option is installed once the application is ready", nil)
		}
		return res
	}

	found, reason, msg, err := r.findOpenShiftAI(ctx)
	if err != nil {
		return report(metav1.ConditionUnknown, "DetectionFailed", "cannot tell whether OpenShift AI is installed, so the option is left as it is", err)
	}
	if reason != "" {
		return removed(reason, msg)
	}

	foreign, err = r.foreignObjects(ctx, slices.Concat(objs, typeCheckCopies(policies)))
	if err != nil {
		return failed("cannot read what is installed", err)
	}
	if len(foreign) > 0 {
		return unexpected(foreign)
	}
	changed, err := r.changedPolicies(ctx, policies)
	if err != nil {
		return failed("cannot read the policies", err)
	}
	namesOf := func(objs []*unstructured.Unstructured) []string {
		var names []string
		for _, u := range objs {
			names = append(names, u.GetName())
		}
		return names
	}
	// A bound policy is in force as soon as it is written: a new text is
	// type-checked as a copy bound by nothing, the old text in force
	// meanwhile, and written only once it fits (as scripts/install.sh does).
	if len(changed) > 0 {
		copies := typeCheckCopies(changed)
		if err := apply(copies...); err != nil {
			return failed("the policies are not all sent to their type check", err)
		}
		pending, warnings, err := r.typeCheck(ctx, namesOf(copies))
		if err != nil {
			return failed("cannot read the policies' type check", err)
		}
		if len(pending) > 0 && len(warnings) == 0 {
			return report(metav1.ConditionFalse, ReasonTypeCheckPending, "the API server has not type-checked "+strings.Join(pending, ", ")+" yet; the policies in force, if any, stay as they are", nil)
		}
		live, err := r.liveManaged(ctx, copies)
		if err == nil {
			err = r.deleteLive(ctx, live)
		}
		if err != nil {
			return failed("cannot delete the copies of the policies", err)
		}
		if len(warnings) > 0 {
			msg := fmt.Sprintf("OpenShift AI %s: %s: this version of the operator does not fit it", found, warnings[0])
			bound, err := r.liveManaged(ctx, bindings)
			if err != nil {
				return failed("cannot read the policies' bindings", err)
			}
			// The fence of the controller may be there alone, with its right,
			// for the profiles that a removal still disables.
			bound = slices.DeleteFunc(bound, func(u *unstructured.Unstructured) bool { return u.GetName() == profileFence })
			if len(bound) == 0 {
				return removed(ReasonExpressionError, msg)
			}
			return report(metav1.ConditionFalse, ReasonExpressionError, msg+"; the option stays as the earlier version installed it", nil)
		}
	}
	if err := apply(policies...); err != nil {
		return failed("the policies are not all applied", err)
	}
	pending, warnings, err := r.typeCheck(ctx, append(namesOf(policies), WebhookRestrictionPolicy))
	switch {
	case err != nil:
		return failed("cannot read the policies' type check", err)
	case len(warnings) > 0:
		return removed(ReasonExpressionError, fmt.Sprintf("OpenShift AI %s: %s: this version of the operator does not fit it", found, warnings[0]))
	case len(pending) > 0:
		return report(metav1.ConditionFalse, ReasonTypeCheckPending, "the API server has not type-checked "+strings.Join(pending, ", ")+" yet", nil)
	}
	if err := apply(helper...); err != nil {
		return failed("the helper is not all applied", err)
	}
	var d appsv1.Deployment
	if err := r.Kube.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: OpenShiftAIName}, &d); err != nil {
		return failed("cannot read the helper's Deployment", err)
	}
	if slices.ContainsFunc(d.Status.Conditions, func(c appsv1.DeploymentCondition) bool {
		return c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse
	}) {
		return report(metav1.ConditionFalse, "HelperNotRunning", "the rollout of "+OpenShiftAIName+" does not go on: see its pods (oc -n "+s.Namespace+" describe deployment "+OpenShiftAIName+")", nil)
	}
	if !DeploymentRolledOut(&d) {
		return report(metav1.ConditionFalse, "RollingOut", "waiting for the rollout of "+OpenShiftAIName+"; on a first install, a reservation's hardware profile gives no GPU until then", nil)
	}
	if err := apply(webhook); err != nil {
		return failed("the webhook is not applied", err)
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(webhook.GroupVersionKind())
	if err := r.Kube.Get(ctx, client.ObjectKeyFromObject(webhook), live); err != nil {
		return failed("cannot read the webhook configuration", err)
	}
	hooks, _, _ := unstructured.NestedSlice(live.Object, "webhooks")
	for _, h := range hooks {
		if ca, _, _ := unstructured.NestedString(h.(map[string]any), "clientConfig", "caBundle"); ca == "" {
			return report(metav1.ConditionFalse, "WaitingForCertificate", "the service CA has not written the caBundle of the webhook configuration yet, so the API server cannot call the helper", nil)
		}
	}
	if err := apply(bindings...); err != nil {
		return failed("the policies are not all bound", err)
	}
	if err := apply(rights...); err != nil {
		return failed("the controller has no right on the hardware profiles", err)
	}
	if _, err := r.switchProfiles(ctx, s, true); err != nil {
		return failed("the hardware profiles are not switched on", err)
	}
	return report(metav1.ConditionTrue, "Installed", "OpenShift AI "+found+": the helper, its webhook and the policies are installed", nil)
}

// applicationSettings is s without the option, for the application, which is
// applied first on every pass: nothing of the option, a name taken by someone
// else for one, can hold it. It keeps the switch of the hardware profiles as
// it is, which only the option's own stage moves; with the option off it is
// off.
func (r *Reconciler) applicationSettings(ctx context.Context, s Settings) (Settings, error) {
	on := s.OpenShiftAI
	s.OpenShiftAI = false
	if on {
		var err error
		if s.OpenShiftAIProfiles, err = r.profilesSwitched(ctx, s.Namespace); err != nil {
			return s, err
		}
	}
	return s, nil
}

// profilesSwitched reads the switch of the hardware profiles.
func (r *Reconciler) profilesSwitched(ctx context.Context, namespace string) (bool, error) {
	var cm corev1.ConfigMap
	err := r.Kube.Get(ctx, client.ObjectKey{Namespace: namespace, Name: PolicyParamsConfigMap}, &cm)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("read %s: %w", PolicyParamsConfigMap, err)
	}
	return cm.Data[hwprofile.ParamProfiles] == "true", nil
}

// switchProfiles sets the switch of the hardware profiles, which the
// controller follows, and tells whether it changed.
func (r *Reconciler) switchProfiles(ctx context.Context, s Settings, on bool) (bool, error) {
	was, err := r.profilesSwitched(ctx, s.Namespace)
	if err != nil || was == on {
		return false, err
	}
	s.OpenShiftAI, s.OpenShiftAIProfiles = false, on
	application, err := Render(s)
	if err != nil {
		return false, err
	}
	return true, r.Kube.Apply(ctx, application.Find("ConfigMap", PolicyParamsConfigMap))
}

// withdrawProfiles switches the hardware profiles off and says what is left
// to wait for, "" when OpenShift AI offers none of them any more: a
// reservation names its profile in its status until the controller has
// disabled it (hwprofile.Keep). The pass that moves the switch always waits:
// the controller has not read it yet.
func (r *Reconciler) withdrawProfiles(ctx context.Context, s Settings) (string, error) {
	switched, err := r.switchProfiles(ctx, s, false)
	if err != nil {
		return "", err
	}
	if switched {
		return "the controller takes the hardware profiles out of OpenShift AI first", nil
	}
	var list v1alpha1.GPUReservationList
	if err := r.Kube.List(ctx, &list); err != nil {
		return "", fmt.Errorf("list the reservations: %w", err)
	}
	n := 0
	for i := range list.Items {
		if list.Items[i].Status.OpenShiftAIProfile != "" {
			n++
		}
	}
	if n == 0 {
		return "", nil
	}
	return fmt.Sprintf("%d hardware profiles are still to be taken out of OpenShift AI: when the number stays, "+
		"see the condition %s of the reservations and the controller's log", n, v1alpha1.ConditionOpenShiftAIReady), nil
}

// policyContentAnnotation, on the option's policies, is a digest of the spec
// the operator wrote: the live one, which the API server completes with
// defaults, does not compare with the rendered one.
const policyContentAnnotation = "opengpuaas.io/content"

// typeCheckSuffix ends the name of a policy's copy. The names are fixed, not
// versioned: the operator's rights list each name it may delete.
const typeCheckSuffix = "-typecheck"

// changedPolicies marks each policy with the digest of its content and
// returns those whose live policy is missing or holds another content.
func (r *Reconciler) changedPolicies(ctx context.Context, policies []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	var changed []*unstructured.Unstructured
	for _, u := range policies {
		spec, err := json.Marshal(u.Object["spec"])
		if err != nil {
			return nil, err
		}
		content := fmt.Sprintf("%x", sha256.Sum256(spec))
		u.SetAnnotations(map[string]string{policyContentAnnotation: content})
		live, err := r.getPolicy(ctx, u.GetName())
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
		if err != nil || live.GetAnnotations()[policyContentAnnotation] != content {
			changed = append(changed, u)
		}
	}
	return changed, nil
}

// typeCheckCopies returns the copies of the ValidatingAdmissionPolicies among
// objs, which no binding names.
func typeCheckCopies(objs []*unstructured.Unstructured) []*unstructured.Unstructured {
	var copies []*unstructured.Unstructured
	for _, u := range objs {
		if u.GetKind() == "ValidatingAdmissionPolicy" {
			c := u.DeepCopy()
			c.SetName(u.GetName() + typeCheckSuffix)
			c.SetAnnotations(nil)
			copies = append(copies, c)
		}
	}
	return copies
}

// foreignObjects returns kind/name of the live objects among objs that do
// not carry the operator's label: an install of the option with Kustomize,
// or somebody's own, whose other fields server-side apply would keep.
func (r *Reconciler) foreignObjects(ctx context.Context, objs []*unstructured.Unstructured) ([]string, error) {
	var out []string
	for _, u := range objs {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(u.GroupVersionKind())
		err := r.Kube.Get(ctx, client.ObjectKeyFromObject(u), live)
		switch {
		case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		case err != nil:
			return nil, fmt.Errorf("get %s %s: %w", u.GetKind(), u.GetName(), err)
		case !IsManaged(live.GetLabels()):
			out = append(out, u.GetKind()+"/"+u.GetName())
		}
	}
	return out, nil
}

// removeOpenShiftAI deletes the option's objects that carry the operator's
// label, in the order of UninstallSteps: the webhook, the bindings, then the
// rest, so that at no moment a policy asks for what no helper does. The
// fence stays (WebhookRestriction); the helper's certificate Secret goes
// with its Service, its owner. keepRight leaves the controller's right on the
// hardware profiles, and its fence, for those still to be disabled.
func (r *Reconciler) removeOpenShiftAI(ctx context.Context, s Settings, keepRight bool) error {
	objs, err := openShiftAIObjects(s)
	if err != nil {
		return err
	}
	if keepRight {
		objs = slices.DeleteFunc(objs, func(u *unstructured.Unstructured) bool {
			return u.GetName() == profileRole || u.GetName() == profileFence
		})
	}
	objs = append(objs, typeCheckCopies(objs)...)
	kinds := slices.Concat(UninstallSteps...)
	place := func(u *unstructured.Unstructured) int {
		if i := slices.Index(kinds, u.GetKind()); i >= 0 {
			return i
		}
		return slices.Index(kinds, "Namespace") // the uninstall removes it with the namespace
	}
	slices.SortStableFunc(objs, func(a, b *unstructured.Unstructured) int { return cmp.Compare(place(a), place(b)) })
	live, err := r.liveManaged(ctx, objs)
	if err != nil {
		return err
	}
	return r.deleteLive(ctx, live)
}

// webhookWaits ends what foreignWebhook says, where it holds a removal.
const webhookWaits = "; until then nothing that it may call is removed"

// foreignWebhook says that a webhook configuration with the option's name
// calls a service of the namespace, by any of its webhooks, and is not the
// operator's to delete: it lacks its label, or has a webhook that calls
// something else, too; or that it cannot be told; "" when there is none. It
// is asked before anything
// is removed: with its service gone, it could fail every write it asks for.
// Configurations of other names are not looked for, which would take a right
// to list them all.
func (r *Reconciler) foreignWebhook(ctx context.Context, namespace string) (string, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Version: "v1", Kind: "MutatingWebhookConfiguration"})
	err := r.Kube.Get(ctx, client.ObjectKey{Name: OpenShiftAIName}, u)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the webhook configuration %s: %w", OpenShiftAIName, err)
	}
	hooks, _, _ := unstructured.NestedSlice(u.Object, "webhooks")
	here, elsewhere, unclear := false, false, false
	for _, h := range hooks {
		m, _ := h.(map[string]any)
		switch ns, _, _ := unstructured.NestedString(m, "clientConfig", "service", "namespace"); ns {
		case namespace:
			here = true
		case "": // a URL, which can hold the helper's address
			unclear = true
		default:
			elsewhere = true
		}
	}
	switch managed := IsManaged(u.GetLabels()); {
	case here && !managed:
		return "the webhook configuration " + OpenShiftAIName + " calls the namespace " + namespace + " and does not carry the operator's label (" + ManagedByLabel +
			"): check who made it, then delete it", nil
	case unclear:
		return "the webhook configuration " + OpenShiftAIName + " has a webhook with a URL, or a service without a namespace, so it cannot be told whether it calls the namespace " + namespace +
			": check who made it, then delete or correct it", nil
	case here && elsewhere:
		return "the webhook configuration " + OpenShiftAIName + " calls the namespace " + namespace + " and also something else: check who added the other webhook, then take it out", nil
	}
	return "", nil
}

const dataScienceClusterGroup = "datasciencecluster.opendatahub.io"

// Discovery asks the API server which kinds it serves now. The client's own
// mapping keeps a kind it has seen once, also after OpenShift AI is gone.
type Discovery interface {
	ServerGroups() (*metav1.APIGroupList, error)
	ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error)
}

// findOpenShiftAI returns the version of the OpenShift AI of the cluster, or
// why the option cannot serve it (reason and msg). An error means that it
// could not be told. It asks the API server which kinds it serves, which
// needs no right, and lists the DataScienceClusters, which carry the
// version.
func (r *Reconciler) findOpenShiftAI(ctx context.Context) (found, reason, msg string, err error) {
	served := func(gv, kind string) (bool, error) {
		list, err := r.Discovery.ServerResourcesForGroupVersion(gv)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("ask for the kinds of %s: %w", gv, err)
		}
		return slices.ContainsFunc(list.APIResources, func(a metav1.APIResource) bool { return a.Kind == kind }), nil
	}
	notebooks, err := served("kubeflow.org/v1", "Notebook")
	if err != nil {
		return "", "", "", err
	}
	servers, err := served("serving.kserve.io/v1beta1", "InferenceService")
	if err != nil {
		return "", "", "", err
	}
	profiles, err := served(hwprofile.GroupVersionKind.GroupVersion().String(), hwprofile.GroupVersionKind.Kind)
	if err != nil {
		return "", "", "", err
	}
	groups, err := r.Discovery.ServerGroups()
	if err != nil {
		return "", "", "", fmt.Errorf("ask for the API groups: %w", err)
	}
	var gv schema.GroupVersion
	for _, g := range groups.Groups {
		if g.Name == dataScienceClusterGroup {
			gv = schema.GroupVersion{Group: g.Name, Version: g.PreferredVersion.Version}
		}
	}
	dsc := false
	if gv.Version != "" {
		if dsc, err = served(gv.String(), "DataScienceCluster"); err != nil {
			return "", "", "", err
		}
	}
	if !dsc || !profiles || (!notebooks && !servers) {
		return "", ReasonOpenShiftAINotFound, "the cluster has no OpenShift AI with hardware profiles, and workbenches or model servers", nil
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gv.WithKind("DataScienceClusterList"))
	if err := r.Kube.List(ctx, list); err != nil {
		return "", "", "", fmt.Errorf("list the DataScienceClusters: %w", err)
	}
	if len(list.Items) == 0 {
		return "", ReasonOpenShiftAINotFound, "OpenShift AI is installed without a DataScienceCluster", nil
	}
	found, _, _ = unstructured.NestedString(list.Items[0].Object, "status", "release", "version")
	v, err := version.ParseGeneric(found)
	if err != nil {
		return "", "", "", fmt.Errorf("the DataScienceCluster %s reports the version %q", list.Items[0].GetName(), found)
	}
	if v.LessThan(openShiftAIMinimum) {
		return "", ReasonOpenShiftAITooOld, fmt.Sprintf("OpenShift AI %s is older than %s", found, openShiftAIMinimum), nil
	}
	return found, "", "", nil
}
