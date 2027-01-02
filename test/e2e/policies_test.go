//go:build e2e

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// These scenarios need the admission policies and roles of deploy/base
// installed, and a user alice that the kubeconfig user may impersonate.

const (
	testUser        = "alice"
	policyParams    = "opengpuaas-policy-params"
	policyNamespace = "opengpuaas"
	claimDenial     = "GPU claims and their reservations are managed by the GPU portal controller"
	// claimLabelDenial is the message of claim-label-protection (decision 69).
	claimLabelDenial = "only the GPU portal controller labels a ResourceClaim app.kubernetes.io/part-of=opengpuaas"
)

var policyNames = []string{
	"policy-params-protection",
	"gpu-claim-write-protection",
	"gpu-claim-template-write-protection",
	"claim-label-protection",
	"gpu-extended-resource-protection",
	"allocation-pod-write-protection",
	"pod-access-protection",
	"gpureservation-policy",
	"gpureservation-static-policy",
	"gpureservation-pool-policy",
	"gpureservation-team-policy",
	"gpureservation-orphan-delete",
	"gpureservation-ended-claim",
	"gpupool-write-protection",
	"gpunodelayout-write-protection",
	"gputeam-write-protection",
	"gpuusagerecord-write-protection",
	// Matches two kinds: the type checker checks its expressions for both
	// (the fields of one are read through dyn()).
	"gpuusagehistory-write-protection",
	"controller-restrictions-pods",
	"controller-restrictions-claims",
	"controller-restrictions-assignments",
	"controller-restrictions-quotas",
	"namespace-label-fence",
	// Takes the Nodes labelled opengpuaas.io/managed=false as parameters.
	"unmanaged-node-claims",
	"chosen-node-claims",
	// Decision 90: the controller's node writes, and who may write
	// opengpuaas.io/managed.
	"gpu-stack-node-writes",
	"managed-label-protection",
	"managed-node-delete-protection",
}

// userClient acts as alice through impersonation.
func userClient(t *testing.T) client.Client {
	t.Helper()
	return clientAs(t, testUser)
}

// clientAs acts as user, in groups, through impersonation by the kubeconfig
// user, as oc --as --as-group does.
func clientAs(t *testing.T, user string, groups ...string) client.Client {
	t.Helper()
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}
	cfg.Timeout = 30 * time.Second
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: groups}
	c, err := client.New(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatalf("build client for %s: %v", user, err)
	}
	return c
}

// policyParameters reads the policies' settings as installed.
func policyParameters(t *testing.T) map[string]string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var cm corev1.ConfigMap
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: policyNamespace, Name: policyParams}, &cm); err != nil {
		t.Fatalf("read policy parameters %s/%s (install deploy/base first): %v", policyNamespace, policyParams, err)
	}
	return cm.Data
}

// grantEdit binds the default edit role to alice in ns and waits until the
// aggregated GPUReservation rights are in effect.
func grantEdit(t *testing.T, ns string) {
	t.Helper()
	grantRole(t, ns, testUser, "edit")
}

// grantAdmin binds the default admin role to alice in ns and waits until the
// aggregated GPUReservation rights are in effect.
func grantAdmin(t *testing.T, ns string) {
	t.Helper()
	grantRole(t, ns, testUser, "admin")
}

// grantRole binds the ClusterRole role to user in ns with a RoleBinding
// (removed with the namespace) and waits until the aggregated GPUReservation
// rights are in effect.
func grantRole(t *testing.T, ns, user, role string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rb := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: user + "-" + role, Namespace: ns},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
	}
	if err := k8sClient.Create(ctx, rb); err != nil {
		t.Fatalf("bind %s to %s in %s: %v", role, user, ns, err)
	}
	poll(t, time.Minute, user+" may create gpureservations", func(ctx context.Context) (bool, string) {
		sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   user,
			Groups: []string{"system:authenticated"},
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: ns, Verb: "create", Group: v1alpha1.GroupVersion.Group, Resource: "gpureservations",
			},
		}}
		if err := k8sClient.Create(ctx, sar); err != nil {
			return false, err.Error()
		}
		return sar.Status.Allowed, fmt.Sprintf("allowed=%v reason=%q", sar.Status.Allowed, sar.Status.Reason)
	})
}

func wantPolicyDenial(t *testing.T, what string, err error, want string) {
	t.Helper()
	switch {
	case err == nil:
		t.Errorf("%s: allowed, want denied with %q", what, want)
	case !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), want):
		t.Errorf("%s: got %v, want a denial with %q", what, err, want)
	default:
		t.Logf("%s: denied: %v", what, err)
	}
}

// TestPoliciesTypeChecked checks what envtest cannot: the API server's type
// checking of every installed policy (done by kube-controller-manager)
// reports no warning.
func TestPoliciesTypeChecked(t *testing.T) {
	t.Parallel()
	for _, name := range policyNames {
		poll(t, 2*time.Minute, "policy "+name+" type-checked", func(ctx context.Context) (bool, string) {
			var p admissionregistrationv1.ValidatingAdmissionPolicy
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &p); err != nil {
				return false, err.Error()
			}
			return p.Status.ObservedGeneration == p.Generation && p.Status.TypeChecking != nil,
				fmt.Sprintf("observedGeneration=%d generation=%d typeChecking=%v", p.Status.ObservedGeneration, p.Generation, p.Status.TypeChecking != nil)
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		var p admissionregistrationv1.ValidatingAdmissionPolicy
		err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &p)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if p.Status.TypeChecking != nil {
			for _, w := range p.Status.TypeChecking.ExpressionWarnings {
				t.Errorf("policy %s: type-checking warning at %s: %s", name, w.FieldRef, w.Warning)
			}
		}
		var b admissionregistrationv1.ValidatingAdmissionPolicyBinding
		ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
		err = k8sClient.Get(ctx, client.ObjectKey{Name: name}, &b)
		cancel()
		if err != nil {
			t.Errorf("binding %s: %v", name, err)
		}
	}
}

// TestTypeCheckDetectsSchemaErrors proves what scripts/install.sh and the
// operator rely on before they bind the policies: the API server stores a
// policy whose expression parses but names a field the matched kind does not
// have, and reports it only afterwards in status.typeChecking. The policy is
// never bound (and matches only ConfigMaps in namespaces carrying a label
// nobody sets), so it denies nothing.
func TestTypeCheckDetectsSchemaErrors(t *testing.T) {
	t.Parallel()
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatalf("random suffix: %v", err)
	}
	name := "e2e-typecheck-" + hex.EncodeToString(suffix)
	fail := admissionregistrationv1.Fail
	p := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"opengpuaas/test": "true"}},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admissionregistrationv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"opengpuaas/" + name: "never"}},
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}},
				}}},
			},
			Validations: []admissionregistrationv1.Validation{{Expression: `object.metadata.nonexistentField == "x"`}},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err := k8sClient.Create(ctx, p)
	cancel()
	if err != nil {
		t.Fatalf("the API server refused a policy that parses (it should store it and report the error in status.typeChecking): %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, p); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete policy %s: %v", name, err)
		}
	})
	// Decoded afresh on every read (a decode into a reused object keeps
	// fields the response omits); the last complete result is copied out.
	var got admissionregistrationv1.ValidatingAdmissionPolicy
	poll(t, 2*time.Minute, "policy "+name+" type-checked", func(ctx context.Context) (bool, string) {
		var cur admissionregistrationv1.ValidatingAdmissionPolicy
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &cur); err != nil {
			return false, err.Error()
		}
		done := cur.Status.ObservedGeneration == cur.Generation && cur.Status.TypeChecking != nil
		if done {
			got = cur
		}
		return done, fmt.Sprintf("observedGeneration=%d generation=%d typeChecking=%v", cur.Status.ObservedGeneration, cur.Generation, cur.Status.TypeChecking != nil)
	})
	warnings := got.Status.TypeChecking.ExpressionWarnings
	if len(warnings) == 0 {
		t.Fatalf("policy %s: no expression warning for an undefined field: scripts/install.sh and the operator would bind a broken policy", name)
	}
	if warnings[0].FieldRef != "spec.validations[0].expression" || !strings.Contains(warnings[0].Warning, "nonexistentField") {
		t.Errorf("policy %s: warnings %+v, want one at spec.validations[0].expression naming nonexistentField", name, warnings)
	}
}

func TestUserCannotWriteGPUClaims(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	params := policyParameters(t)
	ns := newTestNamespace(t, "policy-claims")
	joinTeam(t, ns)
	grantEdit(t, ns)
	alice := userClient(t)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pools := paramPools(t, params)
	for _, pool := range pools {
		claim := &resourcev1.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "mine", Namespace: ns},
			Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{
				Name:    "gpu",
				Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: pool},
			}}}},
		}
		wantPolicyDenial(t, "claim create for pool "+pool, alice.Create(ctx, claim), claimDenial)
		tmpl := &resourcev1.ResourceClaimTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "mine", Namespace: ns},
			Spec:       resourcev1.ResourceClaimTemplateSpec{Spec: claim.Spec},
		}
		wantPolicyDenial(t, "claim template create for pool "+pool, alice.Create(ctx, tmpl), claimDenial)
	}
	// Decision 69 (S18 M1): nor a claim of any class carrying the label the
	// controller caches its claims by.
	labelled := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "labelled", Namespace: ns, Labels: map[string]string{"app.kubernetes.io/part-of": "opengpuaas"}},
		Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{
			Name:    "gpu",
			Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: "other.example.com"},
		}}}},
	}
	wantPolicyDenial(t, "labelled claim create", alice.Create(ctx, labelled, client.DryRunAll), claimLabelDenial)
	// A stored one is the controller's, whatever its class: made here by the
	// administrator, who may also delete it.
	if err := k8sClient.Create(ctx, labelled); err != nil {
		t.Fatalf("create a labelled claim as the administrator: %v", err)
	}
	t.Cleanup(func() {
		if err := k8sClient.Delete(context.Background(), labelled); client.IgnoreNotFound(err) != nil {
			t.Errorf("delete the labelled claim: %v", err)
		}
	})
	unlabelled := labelled.DeepCopy()
	unlabelled.Labels = nil
	wantPolicyDenial(t, "labelled claim update", alice.Update(ctx, unlabelled, client.DryRunAll), claimDenial)
	wantPolicyDenial(t, "labelled claim delete", alice.Delete(ctx, labelled, client.DryRunAll), claimDenial)

	// The edit role lets alice request a GPU the declarative way.
	ga := newAssignment(ns, "alice-edit")
	if err := alice.Create(ctx, ga); err != nil {
		t.Fatalf("create GPUReservation as %s with the edit role: %v", testUser, err)
	}
	t.Cleanup(func() { deleteAssignment(t, ga) })

	// But not write its status, which holds the expiry.
	patch := client.RawPatch(types.MergePatchType, []byte(`{"status":{"phase":"Expired"}}`))
	err := alice.Status().Patch(ctx, ga, patch)
	switch {
	case err == nil:
		t.Error("status patch with the edit role succeeded, want forbidden by RBAC")
	case !apierrors.IsForbidden(err) || strings.Contains(err.Error(), "ValidatingAdmissionPolicy"):
		t.Errorf("status patch: got %v, want an RBAC forbidden error", err)
	default:
		t.Logf("status patch forbidden: %v", err)
	}
}

// TestUserCannotCreateAllocationPod proves two things. (a) A namespace editor
// cannot create a pod carrying the label opengpuaas.io/role=allocation,
// whatever its image or command: allocation-pod-write-protection matches the
// label only, and the pod below is a lookalike. (b) The deployed controller
// passes its own image in --allocation-pod-image. The image and command
// pinning of controller-restrictions-pods is not tested here; the envtest
// policy tests cover it (TestPolicyControllerPodCreate in
// internal/controller/policies_test.go).
func TestUserCannotCreateAllocationPod(t *testing.T) {
	t.Parallel()
	ns := newTestNamespace(t, "policy-allocpod")
	joinTeam(t, ns)
	grantEdit(t, ns)
	alice := userClient(t)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var dep appsv1.Deployment
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: policyNamespace, Name: controllerDeployment}, &dep); err != nil {
		t.Fatalf("read the controller Deployment %s/%s: %v", policyNamespace, controllerDeployment, err)
	}
	image := ""
	for _, c := range dep.Spec.Template.Spec.Containers {
		if c.Name != "controller" {
			continue
		}
		image = c.Image
		seen := false
		for _, a := range c.Args {
			if v, ok := strings.CutPrefix(a, "--allocation-pod-image="); ok {
				seen = true
				if v != image {
					t.Errorf("--allocation-pod-image=%s, want the controller's own image %s", v, image)
				}
			}
		}
		if !seen {
			t.Errorf("the controller container has no --allocation-pod-image= argument, want the controller's own image %s", image)
		}
	}
	if image == "" {
		t.Fatalf("no container named controller in %s/%s", policyNamespace, controllerDeployment)
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "alloc-lookalike", Namespace: ns, Labels: map[string]string{"opengpuaas.io/role": "allocation"}},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: ptr.To(false),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   ptr.To(true),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:    "alloc",
				Image:   image,
				Command: []string{"/usr/local/bin/hold"},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
					ReadOnlyRootFilesystem:   ptr.To(true),
				},
			}},
		},
	}
	wantPolicyDenial(t, "allocation pod lookalike created by "+testUser, alice.Create(ctx, pod, client.DryRunAll), claimDenial)
}

// deleteAssignment deletes the reservation that ga was read as, and no other of its name.
func deleteAssignment(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	if err := deleteIf(k8sClient, ga, func(live metav1.Object) bool { return live.GetUID() == ga.UID }); err != nil {
		t.Errorf("delete assignment %s: %v", ga.Name, err)
	}
}

func TestGPUReservationPolicy(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	params := policyParameters(t)
	// joinTeam puts the namespace at level default.
	maxDuration, err := time.ParseDuration(params["timedMaximum.default"])
	if err != nil {
		t.Fatalf("policy parameter timedMaximum.default %q: %v", params["timedMaximum.default"], err)
	}
	ns := newTestNamespace(t, "policy-ga")
	joinTeam(t, ns)
	grantEdit(t, ns)
	alice := userClient(t)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tooLong := newAssignment(ns, "too-long")
	tooLong.Spec.Duration = &metav1.Duration{Duration: maxDuration + time.Hour}
	wantPolicyDenial(t, "duration above the maximum", alice.Create(ctx, tooLong, client.DryRunAll),
		"exceeds the maximum of level default ("+params["timedMaximum.default"])

	unknownPool := newAssignment(ns, "unknown-pool")
	unknownPool.Spec.Pool = "not-offered.example.com"
	wantPolicyDenial(t, "a pool not offered", alice.Create(ctx, unknownPool, client.DryRunAll),
		"spec.pool not-offered.example.com is not offered; pools: "+strings.Join(paramPools(t, params), ", "))

	otherRequester := newAssignment(ns, "other-requester")
	otherRequester.Spec.Requester = "someone-else"
	wantPolicyDenial(t, "another requester", alice.Create(ctx, otherRequester, client.DryRunAll),
		"spec.requester must be your own user name ("+testUser+")")

	ga := newAssignment(ns, "conforming")
	ga.Spec.Requester = testUser
	if err := alice.Create(ctx, ga); err != nil {
		t.Fatalf("create a conforming GPUReservation as %s: %v", testUser, err)
	}
	t.Cleanup(func() { deleteAssignment(t, ga) })
	got := waitForAssignment(t, ga, 3*time.Minute, "phase Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ClaimName != ""
	})
	t.Logf("assignment of %s reserved claim %s, device %s", testUser, got.Status.ClaimName, got.Status.Device)
}

// TestGPUReservationMetadataPolicy: a user neither presets the controller's
// release finalizer nor sets the Reclaim-now annotation; a cluster
// administrator may set it (the portal's ServiceAccount does in
// TestPortalAdminReclaimNow). Nor does a user delete with orphan
// propagation, which a cluster administrator may.
func TestGPUReservationMetadataPolicy(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	ns := newTestNamespace(t, "policy-meta")
	joinTeam(t, ns)
	grantEdit(t, ns)
	alice := userClient(t)
	// Created as the kubeconfig user, which waits out the namespace labels'
	// admission cache, so the denials below are the metadata rules'.
	ga := newAssignment(ns, "marked")
	createAssignment(t, ga)

	preset := newAssignment(ns, "preset")
	preset.Finalizers = []string{"opengpuaas.io/release"}
	wantPolicyDenial(t, "a create with the release finalizer", alice.Create(opContext(t), preset, client.DryRunAll),
		"the finalizer opengpuaas.io/release is added by the GPU portal controller only")

	annotate := client.RawPatch(types.MergePatchType,
		[]byte(`{"metadata":{"annotations":{"`+v1alpha1.AnnotationReclaim+`":"{\"at\":\"2026-12-04T00:00:00Z\",\"reason\":\"e2e\"}"}}}`))
	wantPolicyDenial(t, "an annotate with "+v1alpha1.AnnotationReclaim, alice.Patch(opContext(t), ga.DeepCopy(), annotate, client.DryRunAll),
		"the annotation opengpuaas.io/reclaim is set by an administrator through the portal")
	if err := k8sClient.Patch(opContext(t), ga.DeepCopy(), annotate, client.DryRunAll); err != nil {
		t.Errorf("a cluster administrator's annotate with %s: %v, want allowed", v1alpha1.AnnotationReclaim, err)
	}
	// Decision 69 (S18 L6): nor does a user remove it once set. The mark is
	// stored and removed by the cluster administrator; the reservation is
	// not deleted, so the mark stops nothing.
	if err := k8sClient.Patch(opContext(t), ga.DeepCopy(), annotate); err != nil {
		t.Fatalf("a cluster administrator's annotate with %s: %v", v1alpha1.AnnotationReclaim, err)
	}
	unmark := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"`+v1alpha1.AnnotationReclaim+`":null}}}`))
	wantPolicyDenial(t, "a removal of "+v1alpha1.AnnotationReclaim, alice.Patch(opContext(t), ga.DeepCopy(), unmark, client.DryRunAll),
		"the annotation opengpuaas.io/reclaim is removed by an administrator through the portal")
	if err := k8sClient.Patch(opContext(t), ga.DeepCopy(), unmark); err != nil {
		t.Errorf("a cluster administrator's removal of %s: %v, want allowed", v1alpha1.AnnotationReclaim, err)
	}

	// Decision 54 (rule h): a delete with orphan propagation is a cluster
	// administrator's only.
	orphan := client.PropagationPolicy(metav1.DeletePropagationOrphan)
	wantPolicyDenial(t, "a delete with orphan propagation", alice.Delete(opContext(t), ga.DeepCopy(), orphan, client.DryRunAll),
		"only a cluster administrator deletes a GPUReservation with orphan propagation")
	if err := k8sClient.Delete(opContext(t), ga.DeepCopy(), orphan, client.DryRunAll); err != nil {
		t.Errorf("a cluster administrator's delete with orphan propagation: %v, want allowed", err)
	}
}

// paramPools returns the pools of the policy parameters (key pools,
// comma-separated, as --pools).
func paramPools(t *testing.T, params map[string]string) []string {
	t.Helper()
	var pools []string
	for p := range strings.SplitSeq(params["pools"], ",") {
		if p = strings.TrimSpace(p); p != "" {
			pools = append(pools, p)
		}
	}
	if len(pools) == 0 {
		t.Fatalf("policy parameter pools is empty (install deploy/base first): %q", params["pools"])
	}
	return pools
}
