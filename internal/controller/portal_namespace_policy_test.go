package controller

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// These tests exercise portal-namespace-protection (deploy/base/policies):
// what the portal's ServiceAccount may change on a namespace for the Admin
// view's Enable namespace, Disable namespace and maximum duration. The
// envtest role grants the portal every verb on namespaces (createTestRoles),
// so a denial comes from the policy, as in portal_policies_test.go for the
// quota fence.

const (
	namespaceDenialOperation  = "the GPU portal may only patch a namespace"
	namespaceDenialSystem     = "the GPU portal may not write the system namespaces"
	namespaceDenialLabel      = "the GPU portal may change no label of a namespace other than the opt-in label " + testOptInLabel
	namespaceDenialOptInValue = "the GPU portal may set the opt-in label of a namespace only to true"
	namespaceDenialAnnotation = "the GPU portal may change no annotation of a namespace other than " + MaxDurationAnnotation
	namespaceDenialMaxValue   = "the GPU portal may set " + MaxDurationAnnotation + " only to a positive duration"
	namespaceDenialSpec       = "the GPU portal may not change the spec, finalizers or owner references of a namespace"
	// namespacePolicy is in the message of a denial by evaluation error.
	namespacePolicy = "portal-namespace-protection"
)

// otherSAIdentity is a ServiceAccount with the portal's envtest rights on
// namespaces, which the policy does not constrain.
var (
	otherSAIdentity = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:envtest-other:writer",
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:envtest-other"},
	}
	otherSASubject = rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "writer", Namespace: "envtest-other"}
)

// nsPatch is a merge patch of a namespace, written out as the portal
// writes it.
func nsPatch(s string) client.Patch { return client.RawPatch(types.MergePatchType, []byte(s)) }

// labelOf and annotationOf are merge patches of one label or annotation;
// value "null" removes it, any other value is quoted.
func labelOf(key, value string) client.Patch      { return metaPatch("labels", key, value) }
func annotationOf(key, value string) client.Patch { return metaPatch("annotations", key, value) }

func metaPatch(field, key, value string) client.Patch {
	if value != "null" {
		value = `"` + value + `"`
	}
	return nsPatch(`{"metadata":{"` + field + `":{"` + key + `":` + value + `}}}`)
}

func TestPolicyPortalNamespaces(t *testing.T) {
	ctx := testCtx(t)
	portal := clientAs(t, portalIdentity)
	// A namespace as the platform leaves it: labels and annotations the
	// portal must keep, OpenShift's own among them.
	ns := policyNamespace(t, false, map[string]string{
		"openshift.io/requester":         "someone",
		"openshift.io/sa.scc.uid-range":  "1000/10000",
		"example.com/kept":               "yes",
		MaxDurationAnnotation + "-other": "1h",
	})
	ref := func() *corev1.Namespace { return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}} }
	get := func() *corev1.Namespace {
		t.Helper()
		var n corev1.Namespace
		if err := adminClient.Get(ctx, client.ObjectKey{Name: ns}, &n); err != nil {
			t.Fatalf("get namespace %s: %v", ns, err)
		}
		return &n
	}
	initial := get()

	// What the portal writes: its two keys, set and removed.
	for _, tt := range []struct {
		name  string
		patch client.Patch
	}{
		{"enable", labelOf(testOptInLabel, "true")},
		{"set the maximum duration", annotationOf(MaxDurationAnnotation, "48h")},
		{"set a maximum duration in hours and minutes", annotationOf(MaxDurationAnnotation, "1h30m")},
		{"remove the maximum duration", annotationOf(MaxDurationAnnotation, "null")},
		{"disable", labelOf(testOptInLabel, "null")},
		{"both keys at once", nsPatch(`{"metadata":{"labels":{"` + testOptInLabel + `":"true"},"annotations":{"` + MaxDurationAnnotation + `":"24h"}}}`)},
	} {
		wantAllowed(t, tt.name, portal.Patch(ctx, ref(), tt.patch))
	}
	after := get()
	if after.Labels[testOptInLabel] != "true" || after.Annotations[MaxDurationAnnotation] != "24h" {
		t.Errorf("after the allowed writes: labels %v annotations %v", after.Labels, after.Annotations)
	}
	for k, v := range initial.Labels {
		if after.Labels[k] != v {
			t.Errorf("label %s changed from %q to %q", k, v, after.Labels[k])
		}
	}
	for k, v := range initial.Annotations {
		if after.Annotations[k] != v {
			t.Errorf("annotation %s changed from %q to %q", k, v, after.Annotations[k])
		}
	}

	// Everything else, added, removed or changed, and wrong values.
	for _, tt := range []struct {
		name  string
		patch client.Patch
		want  string
	}{
		{"add a label", labelOf("example.com/new", "x"), namespaceDenialLabel},
		{"remove a label", labelOf(policyTestLabel, "null"), namespaceDenialLabel},
		{"change a label", labelOf(policyTestLabel, "false"), namespaceDenialLabel},
		{"change the pod security label", labelOf("pod-security.kubernetes.io/enforce", "privileged"), namespaceDenialLabel},
		{"remove every label", nsPatch(`{"metadata":{"labels":null}}`), namespaceDenialLabel},
		{"the opt-in label and another label", nsPatch(`{"metadata":{"labels":{"` + testOptInLabel + `":null,"example.com/new":"x"}}}`), namespaceDenialLabel},
		{"the opt-in label with another value", labelOf(testOptInLabel, "yes"), namespaceDenialOptInValue},
		{"the opt-in label empty", labelOf(testOptInLabel, ""), namespaceDenialOptInValue},
		{"add an annotation", annotationOf("example.com/new", "x"), namespaceDenialAnnotation},
		{"remove an OpenShift annotation", annotationOf("openshift.io/requester", "null"), namespaceDenialAnnotation},
		{"change an OpenShift annotation", annotationOf("openshift.io/sa.scc.uid-range", "0/10000"), namespaceDenialAnnotation},
		{"change a lookalike annotation", annotationOf(MaxDurationAnnotation+"-other", "9h"), namespaceDenialAnnotation},
		{"remove every annotation", nsPatch(`{"metadata":{"annotations":null}}`), namespaceDenialAnnotation},
		{"a maximum that is not a duration", annotationOf(MaxDurationAnnotation, "forever"), namespaceDenialMaxValue},
		{"a maximum of zero", annotationOf(MaxDurationAnnotation, "0s"), namespaceDenialMaxValue},
		{"a negative maximum", annotationOf(MaxDurationAnnotation, "-1h"), namespaceDenialMaxValue},
		{"an empty maximum", annotationOf(MaxDurationAnnotation, ""), namespaceDenialMaxValue},
		{"a maximum longer than 32 characters", annotationOf(MaxDurationAnnotation, strings.Repeat("1", 32)+"s"), namespaceDenialMaxValue},
		{"a maximum too large for a duration", annotationOf(MaxDurationAnnotation, "99999999999999999999h"), namespacePolicy},
		{"a finalizer", nsPatch(`{"metadata":{"finalizers":["example.com/hold"]}}`), namespaceDenialSpec},
		{"an owner", nsPatch(`{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"ConfigMap","name":"x","uid":"00000000-0000-4000-8000-000000000001"}]}}`), namespaceDenialSpec},
	} {
		wantDenied(t, tt.name, portal.Patch(ctx, ref(), tt.patch), tt.want)
	}
	// spec.finalizers: the API server keeps the old ones on an update of the
	// namespace, so the policy sees no change; either way none changes.
	if err := portal.Patch(ctx, ref(), nsPatch(`{"spec":{"finalizers":[]}}`)); err != nil {
		wantDenied(t, "drop the spec finalizers", err, namespaceDenialSpec)
	}
	if !slices.Equal(get().Spec.Finalizers, initial.Spec.Finalizers) {
		t.Errorf("spec.finalizers changed: %v", get().Spec.Finalizers)
	}
	// An update of the whole object is judged the same.
	whole := get()
	whole.Labels["example.com/new"] = "x"
	wantDenied(t, "update with another label", portal.Update(ctx, whole), namespaceDenialLabel)

	// A stale resourceVersion: the portal's write fails, it never overwrites
	// a change made meanwhile (here an annotation of the platform's).
	stale := get().ResourceVersion
	if err := adminClient.Patch(ctx, ref(), annotationOf("openshift.io/sa.scc.mcs", "s0:c1,c2")); err != nil {
		t.Fatalf("the platform's change: %v", err)
	}
	err := portal.Patch(ctx, ref(), nsPatch(`{"metadata":{"labels":{"`+testOptInLabel+`":null},"resourceVersion":"`+stale+`"}}`))
	if !apierrors.IsConflict(err) {
		t.Errorf("a patch with a stale resourceVersion: %v, want a conflict", err)
	}
	if get().Labels[testOptInLabel] != "true" {
		t.Error("the stale patch was applied")
	}

	// The system namespaces, whatever the change.
	for _, name := range []string{"default", "kube-system", "kube-public", "openshift", "openshift-config"} {
		if err := adminClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("create namespace %s: %v", name, err)
		}
		sys := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
		wantDenied(t, "enable "+name, portal.Patch(ctx, sys, labelOf(testOptInLabel, "true"), client.DryRunAll), namespaceDenialSystem)
		wantDenied(t, "set the maximum of "+name, portal.Patch(ctx, sys, annotationOf(MaxDurationAnnotation, "1h"), client.DryRunAll), namespaceDenialSystem)
	}

	// No CREATE, DELETE or subresource.
	wantDenied(t, "create a namespace", portal.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "pol-portal-" + randomSuffix(t)}}, client.DryRunAll),
		namespaceDenialOperation)
	wantDenied(t, "create a kube- namespace", portal.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-portal"}}, client.DryRunAll),
		namespaceDenialOperation)
	wantDenied(t, "delete the namespace", portal.Delete(ctx, ref(), client.DryRunAll), namespaceDenialOperation)
	wantDenied(t, "update the status", portal.Status().Update(ctx, get()), namespaceDenialOperation)
	wantDenied(t, "finalize", portal.SubResource("finalize").Update(ctx, get()), namespaceDenialOperation)
	if get().DeletionTimestamp != nil {
		t.Fatal("the namespace is being deleted")
	}

	// Other identities are unaffected: another ServiceAccount with the same
	// rights, and an administrator.
	other := clientAs(t, otherSAIdentity)
	wantAllowed(t, "another ServiceAccount adds a label", other.Patch(ctx, ref(), labelOf("example.com/other", "x")))
	wantAllowed(t, "another ServiceAccount enables default (dry run)",
		other.Patch(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}, labelOf(testOptInLabel, "true"), client.DryRunAll))
	wantAllowed(t, "an administrator removes an annotation", adminClient.Patch(ctx, ref(), annotationOf("example.com/kept", "null")))
}
