package operator

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/pools"
)

// Labels the operator sets.
const (
	// ManagedByLabel marks every object the operator renders. Uninstall
	// deletes only objects that carry it with ManagedByValue.
	ManagedByLabel = pools.ManagedByLabel
	ManagedByValue = pools.ManagedByOperator
	// ApplicationNamespaceLabel, set to "true" by a cluster administrator,
	// lets the operator install into a namespace that exists already. The
	// operator sets it on the namespace it creates.
	ApplicationNamespaceLabel = "opengpuaas.io/application-namespace"
)

// InstallMarkerAnnotation, on the application namespace, holds the UID of
// the OpenGPUaaS that installed into it. The operator writes it once the
// namespace is accepted and before it applies anything else, and counts the
// namespace as installed only when it holds the UID of the OpenGPUaaS it
// reconciles: until then any Pod or workload controller in the namespace,
// and any ServiceAccount with a name of the application, stops the install. Namespace administrators cannot write the Namespace
// object on OpenShift; only cluster administrators and the operator can.
const InstallMarkerAnnotation = "opengpuaas.io/installed-by"

// OperatorServiceAccountName is the operator's ServiceAccount in its own
// namespace, as the ClusterServiceVersion names it.
const OperatorServiceAccountName = "opengpuaas-operator"

// OperatorUser is the user name of the operator's ServiceAccount.
func OperatorUser(operatorNamespace string) string {
	return serviceAccount(operatorNamespace, OperatorServiceAccountName)
}

// Identity is who the write protection admits as the operator: the user
// name of its ServiceAccount and that ServiceAccount's UID, which the API
// server puts in request.userInfo.uid of every request made with one of its
// tokens. The UID tells the operator's ServiceAccount from one created later
// with the same name, after the operator namespace was deleted and created
// again.
type Identity struct {
	User string
	UID  string
}

// OperatorIdentity is the identity of the operator's ServiceAccount, whose
// UID the operator reads at start.
func OperatorIdentity(operatorNamespace, uid string) Identity {
	return Identity{User: OperatorUser(operatorNamespace), UID: uid}
}

// WriteProtectionPolicy names the ValidatingAdmissionPolicy and binding
// that guard the OpenGPUaaS. Writing the OpenGPUaaS is equivalent to
// cluster administration: it chooses the images run with the controller's
// cluster-wide rights, the allocation pod image the policies admit, the
// tolerations, the Route host that becomes the OAuth redirect URI, and its
// deletion removes the admission policies. Classic OLM aggregates roles for
// every owned CRD into the cluster's admin and edit roles
// (opengpuaas.opengpuaas.io-v1alpha1-admin and -edit), so RBAC
// alone would let every holder of a cluster-wide admin or edit binding write
// it; this policy admits only cluster administrators and the operator.
//
// A holder of a cluster-wide edit or admin binding may also impersonate any
// ServiceAccount (both roles grant impersonate on serviceaccounts) and run
// pods as any of them, the operator's included, and is already equivalent to
// a cluster administrator: the policy is defence in depth against everyone
// else, not a boundary against them.
const WriteProtectionPolicy = "opengpuaas-write-protection"

// writeProtectionValidation admits a write of a OpenGPUaaS (any operation,
// main resource or subresource) from a cluster administrator, recognised as
// whoever may escalate ClusterRoles (holding that right already grants every
// other), and from the operator's ServiceAccount for what the operator
// itself writes: the status, and updates of the main resource that leave the
// spec unchanged (its finalizer).
//
// A portal token may patch a trusted spec through one of two disjoint
// paths. Decision 35 allows the MIG switch. Q7 also allows a cluster
// administrator to toggle reservation events. Both allow the audit trail.
// A spec change raises the generation, so neither may re-trust a spec.
const writeProtectionValidation = `variables.isPortalToken ? (variables.subResource == "" && request.operation == "UPDATE" && variables.trusted && (variables.migOnly || (variables.isClusterAdmin && variables.eventsOnly)) && ` +
	`authorizer.group("opengpuaas.io").resource("opengpuaas").name("cluster").check("patch").allowed()) : (` +
	`variables.isClusterAdmin || (variables.isOperator && (variables.subResource == "status" || (variables.subResource == "" && request.operation == "UPDATE" && object.spec == oldObject.spec))))`

const writeProtectionMessage = "the OpenGPUaaS may be written only by cluster administrators (who may escalate ClusterRoles) and by the OpenGPUaaS operator; " +
	"a portal token may change the trail and either spec.mig or, for cluster administrators, spec.notifications.events on a trusted spec"

// isPortalTokenExpression is the scope test of namespace-label-fence's match
// condition: has() first, as an identity without extra makes reading it an
// error.
const isPortalTokenExpression = `has(request.userInfo.extra) && "scopes.authorization.openshift.io" in request.userInfo.extra && ` +
	`request.userInfo.extra["scopes.authorization.openshift.io"].exists(s, s.startsWith("role:opengpuaas-namespace-labeler:"))`

// trustedExpression: the operator reports no untrusted generation at or past
// the current one (status.untrustedGeneration, which only the operator
// writes).
const trustedExpression = `!has(oldObject.status) || !has(oldObject.status.untrustedGeneration) || oldObject.status.untrustedGeneration < oldObject.metadata.generation`

// scopedChangeExpression compares all other spec fields and protects
// metadata except for the trail. CEL escapes the reserved word namespace.
func scopedChangeExpression(except string) string {
	var parts []string
	for _, f := range []string{"__namespace__", "images", "route", "pools", "acknowledgedDeviceClasses", "protectedDeviceClasses", "extendedResourceNames",
		"devicePluginResourceNames", "attributes", "teamLabel", "organisationLabel", "newPoolsDefault", "levelLabel", "levels", "expiryGrace", "releaseStopDelay", "expiryStopDelay", "idle", "activity", "monitoring",
		"billing", "reservations", "placement", "secrets", "maintenanceWebhook", "notifications", "mig", "unmanagedNodes", "openshiftAI", "resources", "nodePlacement", "allocationPod", "reviewed"} {
		if f == except {
			continue
		}
		parts = append(parts, fmt.Sprintf("has(object.spec.%[1]s) == has(oldObject.spec.%[1]s) && (!has(object.spec.%[1]s) || object.spec.%[1]s == oldObject.spec.%[1]s)", f))
	}
	for _, m := range []struct{ field, empty string }{{"labels", "{}"}, {"finalizers", "[]"}, {"ownerReferences", "[]"}} {
		parts = append(parts, fmt.Sprintf("(has(object.metadata.%[1]s) ? object.metadata.%[1]s : %[2]s) == (has(oldObject.metadata.%[1]s) ? oldObject.metadata.%[1]s : %[2]s)", m.field, m.empty))
	}
	return strings.Join(append(parts, trailOnlyExpression), " && ")
}

// The first opt-in can create notifications. The lead time must retain
// both its presence and value. Clearing the selection writes an empty list.
func eventsOnlyExpression() string {
	return scopedChangeExpression("notifications") +
		` && object.metadata.name == "cluster" && has(object.spec.notifications) && has(object.spec.notifications.events)` +
		` && object.spec.notifications.events.all(e, e in ["expiry_soon", "stop_time", "request_served", "idle_warning"])` +
		` && has(object.spec.notifications.expiryNoticeHours) == (has(oldObject.spec.notifications) && has(oldObject.spec.notifications.expiryNoticeHours))` +
		` && (!has(object.spec.notifications.expiryNoticeHours) || object.spec.notifications.expiryNoticeHours == oldObject.spec.notifications.expiryNoticeHours)`
}

// trailOnlyExpression: no annotation but the trail is added, changed or
// removed.
const trailOnlyExpression = `variables.newAnnotations.all(k, k == "opengpuaas.io/trail" || (k in variables.oldAnnotations && variables.oldAnnotations[k] == variables.newAnnotations[k])) && ` +
	`variables.oldAnnotations.all(k, k == "opengpuaas.io/trail" || k in variables.newAnnotations)`

// isClusterAdminExpression: whoever may escalate ClusterRoles.
const isClusterAdminExpression = `authorizer.group("rbac.authorization.k8s.io").resource("clusterroles").check("escalate").allowed()`

// subResourceExpression: the request of the main resource carries none.
const subResourceExpression = `has(request.subResource) ? request.subResource : ""`

// isOperatorExpression admits the operator's ServiceAccount by user name
// and UID.
const isOperatorExpression = `request.userInfo.username == variables.operatorServiceAccount && request.userInfo.uid == variables.operatorServiceAccountUID`

// Annotations of the write protection policy that record what the operator
// may not trust (FenceRecord). Only cluster administrators and the operator
// may write a ValidatingAdmissionPolicy; the OpenGPUaaS's status, by
// contrast, could have been rewritten by whoever wrote the spec while the
// policy was missing.
const (
	AnnotationUntrustedGeneration = "opengpuaas.io/untrusted-generation"
	AnnotationRepairedAt          = "opengpuaas.io/repaired-at"
	AnnotationSettled             = "opengpuaas.io/settled"
	// AnnotationUntrustedUID is the UID of the OpenGPUaaS the untrusted
	// generation belongs to ("" when there was none).
	AnnotationUntrustedUID = "opengpuaas.io/untrusted-uid"
	// AnnotationUntrustedDeleted tells whether that OpenGPUaaS already
	// carried a deletionTimestamp when the record was settled.
	AnnotationUntrustedDeleted = "opengpuaas.io/untrusted-deleted"
	// AnnotationAppliedPolicy and AnnotationAppliedBinding are the UID and
	// metadata.generation (<uid>/<generation>) of the policy and of the
	// binding as the operator last applied them.
	AnnotationAppliedPolicy  = "opengpuaas.io/applied-policy"
	AnnotationAppliedBinding = "opengpuaas.io/applied-binding"
)

// FenceRecord is what the operator records on the write protection policy
// when it creates or repairs it. A OpenGPUaaS written while the policy
// was missing or loosened may have been written by anyone the aggregated
// roles let write it: every metadata.generation up to UntrustedGeneration
// is untrusted, and the operator installs, changes and removes nothing until
// a cluster administrator, having reviewed the spec, writes a newer one.
//
// The API server enforces a new policy a moment after it is written, so a
// write may still slip in just after the repair: until Settled, every
// generation the operator sees is added to the untrusted ones. The record is
// settled by the first read of the OpenGPUaaS from the API server at
// least the settle period after RepairedAt.
//
// UntrustedUID is the UID of the OpenGPUaaS that the last of those reads
// found ("" when there was none): a OpenGPUaaS with another UID, read once
// the record is settled, was created while the policy was enforced, which
// only a cluster administrator could do, and is trusted if it was created
// after the settle margin (Reconciler.checkTrust). UntrustedDeleted tells
// whether that read found it already deleted: its deletion is then counted
// in UntrustedGeneration, and a deletion found later is not.
//
// Policy and Binding are the UID and metadata.generation of the two objects
// as the operator last applied them. A policy or binding deleted and created
// again, or whose spec was changed (even back to what the operator renders)
// since, may have let anyone write the OpenGPUaaS meanwhile: the operator
// repairs it as if it had found it missing.
type FenceRecord struct {
	UntrustedGeneration int64
	UntrustedUID        string
	UntrustedDeleted    bool
	RepairedAt          time.Time
	Settled             bool
	Policy, Binding     AppliedObject
}

// AppliedObject identifies one state of an object: its UID and its
// metadata.generation, which the API server increases on every change of
// the spec.
type AppliedObject struct {
	UID        string
	Generation int64
}

func (a AppliedObject) String() string { return a.UID + "/" + strconv.FormatInt(a.Generation, 10) }

func parseApplied(s string) (AppliedObject, error) {
	uid, gen, ok := strings.Cut(s, "/")
	if !ok {
		return AppliedObject{}, errors.New("want <uid>/<generation>")
	}
	g, err := strconv.ParseInt(gen, 10, 64)
	if err != nil {
		return AppliedObject{}, err
	}
	return AppliedObject{UID: uid, Generation: g}, nil
}

func appliedOf(u *unstructured.Unstructured) AppliedObject {
	return AppliedObject{UID: string(u.GetUID()), Generation: u.GetGeneration()}
}

// Due tells whether the record may be settled at now.
func (f FenceRecord) Due(now time.Time, settle time.Duration) bool {
	return !now.Before(f.RepairedAt.Add(settle))
}

func (f FenceRecord) annotations() map[string]any {
	return map[string]any{
		AnnotationUntrustedGeneration: strconv.FormatInt(f.UntrustedGeneration, 10),
		AnnotationRepairedAt:          f.RepairedAt.UTC().Format(time.RFC3339Nano),
		AnnotationSettled:             strconv.FormatBool(f.Settled),
		AnnotationUntrustedUID:        f.UntrustedUID,
		AnnotationUntrustedDeleted:    strconv.FormatBool(f.UntrustedDeleted),
		AnnotationAppliedPolicy:       f.Policy.String(),
		AnnotationAppliedBinding:      f.Binding.String(),
	}
}

// recordFrom reads the record of a live policy: nil when it carries none (a
// policy a cluster administrator cleared of its record, or written by an
// operator release that kept none), in which case nothing is untrusted.
func recordFrom(annotations map[string]string) (*FenceRecord, error) {
	g, ok := annotations[AnnotationUntrustedGeneration]
	if !ok {
		return nil, nil
	}
	gen, err := strconv.ParseInt(g, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("annotation %s: %w", AnnotationUntrustedGeneration, err)
	}
	at, err := time.Parse(time.RFC3339Nano, annotations[AnnotationRepairedAt])
	if err != nil {
		return nil, fmt.Errorf("annotation %s: %w", AnnotationRepairedAt, err)
	}
	settled, err := strconv.ParseBool(annotations[AnnotationSettled])
	if err != nil {
		return nil, fmt.Errorf("annotation %s: %w", AnnotationSettled, err)
	}
	uid, ok := annotations[AnnotationUntrustedUID]
	if !ok {
		return nil, fmt.Errorf("annotation %s is missing", AnnotationUntrustedUID)
	}
	deleted, err := strconv.ParseBool(annotations[AnnotationUntrustedDeleted])
	if err != nil {
		return nil, fmt.Errorf("annotation %s: %w", AnnotationUntrustedDeleted, err)
	}
	record := &FenceRecord{UntrustedGeneration: gen, UntrustedUID: uid, UntrustedDeleted: deleted, RepairedAt: at, Settled: settled}
	if record.Policy, err = parseApplied(annotations[AnnotationAppliedPolicy]); err != nil {
		return nil, fmt.Errorf("annotation %s: %w", AnnotationAppliedPolicy, err)
	}
	if record.Binding, err = parseApplied(annotations[AnnotationAppliedBinding]); err != nil {
		return nil, fmt.Errorf("annotation %s: %w", AnnotationAppliedBinding, err)
	}
	return record, nil
}

func managedLabels(component string) map[string]any {
	return map[string]any{
		ManagedByLabel:                ManagedByValue,
		"app.kubernetes.io/name":      "opengpuaas",
		"app.kubernetes.io/part-of":   "opengpuaas",
		"app.kubernetes.io/component": component,
	}
}

// WriteProtection returns the policy and the binding that guard the
// OpenGPUaaS, for the operator's identity; the policy carries record when
// it is not nil. Every default the API server would fill in is written out,
// so that the live objects can be compared with these field by field.
func WriteProtection(id Identity, record *FenceRecord) []*unstructured.Unstructured {
	meta := map[string]any{
		"name":   WriteProtectionPolicy,
		"labels": managedLabels("operator"),
	}
	if record != nil {
		meta["annotations"] = record.annotations()
	}
	policy := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingAdmissionPolicy",
		"metadata":   meta,
		"spec": map[string]any{
			"failurePolicy": "Fail",
			"matchConstraints": map[string]any{
				"matchPolicy":       "Equivalent",
				"namespaceSelector": map[string]any{},
				"objectSelector":    map[string]any{},
				"resourceRules": []any{map[string]any{
					"apiGroups":   []any{"opengpuaas.io"},
					"apiVersions": []any{"*"},
					"operations":  []any{"CREATE", "UPDATE", "DELETE"},
					"resources":   []any{"opengpuaas", "opengpuaas/*"},
					"scope":       "*",
				}},
			},
			"variables": []any{
				map[string]any{"name": "operatorServiceAccount", "expression": celString(id.User)},
				map[string]any{"name": "operatorServiceAccountUID", "expression": celString(id.UID)},
				map[string]any{"name": "isOperator", "expression": isOperatorExpression},
				map[string]any{"name": "isClusterAdmin", "expression": isClusterAdminExpression},
				map[string]any{"name": "subResource", "expression": subResourceExpression},
				// Decision 35: the scoped branch of a portal token.
				map[string]any{"name": "isPortalToken", "expression": isPortalTokenExpression},
				map[string]any{"name": "trusted", "expression": trustedExpression},
				map[string]any{"name": "newAnnotations", "expression": "has(object.metadata.annotations) ? object.metadata.annotations : {}"},
				map[string]any{"name": "oldAnnotations", "expression": "has(oldObject.metadata.annotations) ? oldObject.metadata.annotations : {}"},
				map[string]any{"name": "migOnly", "expression": scopedChangeExpression("mig")},
				map[string]any{"name": "eventsOnly", "expression": eventsOnlyExpression()},
			},
			"validations": []any{map[string]any{
				"expression": writeProtectionValidation,
				"message":    writeProtectionMessage,
				"reason":     "Forbidden",
			}},
		},
	}}
	binding := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingAdmissionPolicyBinding",
		"metadata": map[string]any{
			"name":   WriteProtectionPolicy,
			"labels": managedLabels("operator"),
		},
		"spec": map[string]any{
			"policyName":        WriteProtectionPolicy,
			"validationActions": []any{"Deny"},
		},
	}}
	return []*unstructured.Unstructured{policy, binding}
}

// ApplyWriteProtection applies the policy, carrying record, and the binding.
func ApplyWriteProtection(ctx context.Context, kube Kube, id Identity, record *FenceRecord) error {
	var errs []error
	for _, u := range WriteProtection(id, record) {
		if err := kube.Apply(ctx, u); err != nil {
			errs = append(errs, fmt.Errorf("apply %s %s: %w", u.GetKind(), u.GetName(), err))
		}
	}
	return errors.Join(errs...)
}

// CRIdentity reads the OpenGPUaaS from the API server: its generation and
// UID (0 and "" when there is none).
type CRIdentity func(context.Context) (int64, string, error)

// EnsureWriteProtection checks the policy and binding that guard the
// OpenGPUaaS and, when they are missing, differ, or were changed since
// the operator applied them, applies them again with a new FenceRecord. The
// objects are applied first with an unsettled record at generation 0, so
// that a OpenGPUaaS that cannot be read does not keep the protection away;
// the generation and UID identify returns are then recorded when it can be
// read, and the settle loop (Reconciler.Protect) adds every generation it
// reads until the record settles. It returns the record in force (nil:
// none) and whether it applied the objects. The operator calls it at
// start-up, before its first reconcile, and on every reconcile.
func EnsureWriteProtection(ctx context.Context, kube Kube, id Identity, identify CRIdentity, now time.Time) (*FenceRecord, bool, error) {
	record, err := CheckWriteProtection(ctx, kube, id)
	if err == nil && record != nil {
		return record, false, nil
	}
	if err == nil {
		// A policy without a record (a cluster administrator cleared it):
		// nothing is untrusted, but what the objects are now is recorded,
		// so that a later change is seen. The record has no repair time
		// (the zero time), so that a OpenGPUaaS created at any time is
		// trusted.
		_, live, err := inspectWriteProtection(ctx, kube, id)
		if err != nil {
			return nil, false, err
		}
		record = &FenceRecord{Settled: true, Policy: live.policy, Binding: live.binding}
		if err := ApplyWriteProtection(ctx, kube, id, record); err != nil {
			return nil, false, err
		}
		return record, false, nil
	}
	var notGuarding *NotGuardingError
	if !errors.As(err, &notGuarding) {
		return nil, false, err
	}
	record = &FenceRecord{RepairedAt: now}
	if err := ApplyWriteProtection(ctx, kube, id, record); err != nil {
		return nil, true, err
	}
	// What the API server made of them: their UIDs and generations.
	_, live, err := inspectWriteProtection(ctx, kube, id)
	if err != nil {
		return nil, true, err
	}
	record.Policy, record.Binding = live.policy, live.binding
	// A failed read leaves the record at generation 0; the settle loop reads
	// again before the record settles.
	if gen, uid, err := identify(ctx); err == nil {
		record.UntrustedGeneration, record.UntrustedUID = gen, uid
	}
	// Only the annotations change: the generations stay as recorded.
	if err := ApplyWriteProtection(ctx, kube, id, record); err != nil {
		return nil, true, err
	}
	if _, err := CheckWriteProtection(ctx, kube, id); err != nil {
		return nil, true, err
	}
	return record, true, nil
}

// NotGuardingError tells why the live write protection does not guard the
// OpenGPUaaS.
type NotGuardingError struct{ Problems []string }

func (e *NotGuardingError) Error() string { return strings.Join(e.Problems, "; ") }

// CheckWriteProtection returns why the live policy or binding does not guard
// the OpenGPUaaS as WriteProtection renders it (a *NotGuardingError), or
// the record the policy carries. Every field the operator sets must hold its
// value; fields that could narrow what the policy applies to (match
// conditions, exclusions, selectors, resource names, parameters, the
// binding's match resources) must be absent, so that another field manager
// cannot loosen it; and both must have the UID and generation the record
// holds, so that a change undone before the operator looked again is seen
// too.
func CheckWriteProtection(ctx context.Context, kube Kube, id Identity) (*FenceRecord, error) {
	record, live, err := inspectWriteProtection(ctx, kube, id)
	if err != nil || record == nil {
		return record, err
	}
	var problems []string
	for _, c := range []struct {
		kind           string
		recorded, live AppliedObject
	}{{"ValidatingAdmissionPolicy", record.Policy, live.policy}, {"ValidatingAdmissionPolicyBinding", record.Binding, live.binding}} {
		if c.recorded != c.live {
			problems = append(problems, fmt.Sprintf("%s %s was created again or changed since the operator applied it (UID/generation %s, recorded %s)", c.kind, WriteProtectionPolicy, c.live, c.recorded))
		}
	}
	if len(problems) > 0 {
		return nil, &NotGuardingError{Problems: problems}
	}
	return record, nil
}

type liveWriteProtection struct{ policy, binding AppliedObject }

// inspectWriteProtection is CheckWriteProtection without the comparison
// with the UIDs and generations the record holds, which it returns besides.
func inspectWriteProtection(ctx context.Context, kube Kube, id Identity) (*FenceRecord, liveWriteProtection, error) {
	var problems []string
	var record *FenceRecord
	var applied liveWriteProtection
	for _, want := range WriteProtection(id, nil) {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(want.GroupVersionKind())
		if err := kube.Get(ctx, client.ObjectKey{Name: want.GetName()}, live); err != nil {
			if apierrors.IsNotFound(err) {
				problems = append(problems, fmt.Sprintf("%s %s is missing", want.GetKind(), want.GetName()))
				continue
			}
			return nil, applied, fmt.Errorf("get %s %s: %w", want.GetKind(), want.GetName(), err)
		}
		if !live.GetDeletionTimestamp().IsZero() {
			problems = append(problems, fmt.Sprintf("%s %s is being deleted", want.GetKind(), want.GetName()))
			continue
		}
		wantSpec, _, _ := unstructured.NestedMap(want.Object, "spec")
		liveSpec, _, _ := unstructured.NestedMap(live.Object, "spec")
		if !fieldsMatch(wantSpec, liveSpec) {
			problems = append(problems, fmt.Sprintf("%s %s differs from what the operator applies", want.GetKind(), want.GetName()))
		}
		for _, p := range looseFields(want.GetKind(), liveSpec) {
			problems = append(problems, fmt.Sprintf("%s %s sets spec.%s", want.GetKind(), want.GetName(), p))
		}
		if want.GetKind() == "ValidatingAdmissionPolicy" {
			applied.policy = appliedOf(live)
			r, err := recordFrom(live.GetAnnotations())
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s %s: %v", want.GetKind(), want.GetName(), err))
			}
			record = r
		} else {
			applied.binding = appliedOf(live)
		}
	}
	if len(problems) > 0 {
		return nil, applied, &NotGuardingError{Problems: problems}
	}
	return record, applied, nil
}

// looseFields returns the fields of a live write protection spec, beyond
// what the operator renders, that could narrow what it applies to or what it
// does with a denial.
func looseFields(kind string, spec map[string]any) []string {
	var out []string
	var mustBeEmpty [][]string
	if kind == "ValidatingAdmissionPolicy" {
		mustBeEmpty = [][]string{
			{"matchConditions"}, {"paramKind"},
			{"matchConstraints", "excludeResourceRules"},
			{"matchConstraints", "namespaceSelector", "matchLabels"}, {"matchConstraints", "namespaceSelector", "matchExpressions"},
			{"matchConstraints", "objectSelector", "matchLabels"}, {"matchConstraints", "objectSelector", "matchExpressions"},
		}
		rules, _, _ := unstructured.NestedSlice(spec, "matchConstraints", "resourceRules")
		for i, r := range rules {
			if m, ok := r.(map[string]any); ok && !emptyAt(m, "resourceNames") {
				out = append(out, fmt.Sprintf("matchConstraints.resourceRules[%d].resourceNames", i))
			}
		}
	} else {
		mustBeEmpty = [][]string{{"paramRef"}}
		// The binding narrows nothing: its matchResources holds at most the
		// defaults the API server fills in.
		mr, _, _ := unstructured.NestedMap(spec, "matchResources")
		for k, v := range mr {
			switch {
			case (k == "namespaceSelector" || k == "objectSelector") && emptyAt(mr, k):
			case k == "matchPolicy" && (v == nil || v == "Equivalent"):
			default:
				out = append(out, "matchResources."+k)
			}
		}
		if actions, _, _ := unstructured.NestedSlice(spec, "validationActions"); !reflect.DeepEqual(actions, []any{"Deny"}) {
			out = append(out, "validationActions other than exactly [Deny]")
		}
	}
	for _, path := range mustBeEmpty {
		if !emptyAt(spec, path...) {
			out = append(out, strings.Join(path, "."))
		}
	}
	slices.Sort(out)
	return out
}

// fieldsMatch tells whether every field of want is in got with the same
// value; lists must have the same length and match element by element.
func fieldsMatch(want, got any) bool {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return len(w) == 0 && got == nil
		}
		for k, wv := range w {
			gv, ok := g[k]
			if !ok {
				if m, isMap := wv.(map[string]any); isMap && len(m) == 0 {
					continue // an empty selector may be left out
				}
				return false
			}
			if !fieldsMatch(wv, gv) {
				return false
			}
		}
		return true
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for i := range w {
			if !fieldsMatch(w[i], g[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(want, got)
	}
}

// emptyAt tells whether the field at path is absent, null or empty.
func emptyAt(obj map[string]any, path ...string) bool {
	var cur any = obj
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return cur == nil
		}
		cur, ok = m[p]
		if !ok {
			return true
		}
	}
	switch v := cur.(type) {
	case nil:
		return true
	case map[string]any:
		return len(v) == 0
	case []any:
		return len(v) == 0
	case string:
		return v == ""
	default:
		return false
	}
}
