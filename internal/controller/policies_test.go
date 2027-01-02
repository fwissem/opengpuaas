package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// These tests exercise the admission policies and roles of deploy/base,
// which installPolicies puts in place before the suite starts.

const (
	// testWorkloadsRole grants what the default edit role grants on claims,
	// templates and pods (phase 0, check 4), so a denial in these tests comes
	// from the admission policies and not from RBAC.
	testWorkloadsRole = "envtest-workloads"
	// gpuReservationsEditRole is the role aggregated into edit and admin.
	gpuReservationsEditRole = "opengpuaas-gpureservations-edit"
)

var (
	aliceIdentity  = rest.ImpersonationConfig{UserName: "alice", Groups: []string{"system:authenticated"}}
	portalIdentity = rest.ImpersonationConfig{
		UserName: portalSA,
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:opengpuaas"},
	}
)

// Test identities with RBAC from createTestRoles.
var (
	// policyAdminIdentity may update ValidatingAdmissionPolicies and
	// ConfigMaps, without being a cluster admin.
	policyAdminIdentity = rest.ImpersonationConfig{UserName: "policy-admin", Groups: []string{"system:authenticated"}}
	// breakGlassIdentity may update gpureservations/finalizers.
	breakGlassIdentity = rest.ImpersonationConfig{UserName: "break-glass", Groups: []string{"system:authenticated"}}
)

// createTestRoles creates testWorkloadsRole and the rights of
// paramsEditorIdentity, policyAdminIdentity and breakGlassIdentity.
func createTestRoles(ctx context.Context) error {
	objs := []client.Object{
		&rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: testWorkloadsRole},
			Rules: []rbacv1.PolicyRule{
				{APIGroups: []string{"resource.k8s.io"}, Resources: []string{"resourceclaims", "resourceclaimtemplates"}, Verbs: []string{"*"}},
				{APIGroups: []string{""}, Resources: []string{"pods", "pods/eviction", "pods/exec", "pods/attach", "pods/ephemeralcontainers"}, Verbs: []string{"*"}},
			},
		},
		&rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "params-editor", Namespace: "opengpuaas"},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get", "update", "patch", "delete"}}},
		},
		&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "params-editor", Namespace: "opengpuaas"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "params-editor"},
			Subjects:   []rbacv1.Subject{userSubject(paramsEditorIdentity.UserName), userSubject(policyAdminIdentity.UserName)},
		},
		&rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "envtest-policy-admin"},
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{"admissionregistration.k8s.io"},
				Resources: []string{"validatingadmissionpolicies"}, Verbs: []string{"get", "update"}}},
		},
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "envtest-policy-admin"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "envtest-policy-admin"},
			Subjects:   []rbacv1.Subject{userSubject(policyAdminIdentity.UserName)},
		},
		&rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "envtest-portal-pools-teams"},
			Rules: []rbacv1.PolicyRule{
				{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gpupools"}, Verbs: []string{"get", "update"}},
				{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gputeams"}, Verbs: []string{"get", "create", "update"}},
			},
		},
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "envtest-portal-pools-teams"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "envtest-portal-pools-teams"},
			Subjects:   []rbacv1.Subject{userSubject(portalSA)},
		},
		&rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "envtest-break-glass"},
			Rules: []rbacv1.PolicyRule{
				{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gpureservations"}, Verbs: []string{"get", "update"}},
				{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gpureservations/finalizers"}, Verbs: []string{"update"}},
			},
		},
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "envtest-break-glass"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "envtest-break-glass"},
			Subjects:   []rbacv1.Subject{userSubject(breakGlassIdentity.UserName)},
		},
	}
	for _, obj := range objs {
		if err := adminClient.Create(ctx, obj); err != nil {
			return fmt.Errorf("create %T %s: %w", obj, obj.GetName(), err)
		}
	}
	return nil
}

func clientAs(t *testing.T, id rest.ImpersonationConfig) client.Client {
	t.Helper()
	c, err := impersonatingClient(id)
	if err != nil {
		t.Fatalf("client for %s: %v", id.UserName, err)
	}
	return c
}

func userSubject(name string) rbacv1.Subject {
	return rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}
}

var portalSubject = rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "opengpuaas-portal", Namespace: "opengpuaas"}

// bindClusterRole binds a ClusterRole to subject in namespace ns.
func bindClusterRole(t *testing.T, ns, role string, subject rbacv1.Subject) {
	t.Helper()
	rb := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{GenerateName: role + "-", Namespace: ns},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
		Subjects:   []rbacv1.Subject{subject},
	}
	if err := adminClient.Create(testCtx(t), rb); err != nil {
		t.Fatalf("bind %s in %s: %v", role, ns, err)
	}
}

// canI asks the API server whether user may do verb on GPUReservations (or
// another resource of group) in ns.
func canI(ctx context.Context, user, ns, verb, group, res, sub string) (bool, error) {
	sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User:   user,
		Groups: []string{"system:authenticated"},
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: ns, Verb: verb, Group: group, Resource: res, Subresource: sub,
		},
	}}
	if strings.HasPrefix(user, "system:serviceaccount:") {
		sar.Spec.Groups = append(sar.Spec.Groups, "system:serviceaccounts", "system:serviceaccounts:opengpuaas")
	}
	if err := adminClient.Create(ctx, sar); err != nil {
		return false, err
	}
	return sar.Status.Allowed, nil
}

// waitForAccess waits until new RBAC bindings are in effect.
func waitForAccess(t *testing.T, user, ns, verb, group, res string) {
	t.Helper()
	eventually(t, waitTimeout, fmt.Sprintf("%s may %s %s in %s", user, verb, res, ns), func(ctx context.Context) (bool, string) {
		ok, err := canI(ctx, user, ns, verb, group, res, "")
		return ok, fmt.Sprintf("allowed=%v err=%v", ok, err)
	})
}

// policyNamespace creates a namespace the GPUReservation policies' bindings
// apply to, with a team when teamed (its own name) and then the level
// testLevel, where alice has the edit role's rights on
// claims, pods and GPUReservations and the portal may write GPUReservations.
func policyNamespace(t *testing.T, teamed bool, annotations map[string]string) string {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "pol-" + randomSuffix(t),
		Labels:      map[string]string{policyTestLabel: "true", testLevelLabel: testLevel},
		Annotations: annotations,
	}}
	if teamed {
		ns.Labels[testTeamLabel] = ns.Name
		ns.Labels[testLevelLabel] = testLevel
	}
	if err := adminClient.Create(testCtx(t), ns); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	// Registered first, so it runs after the test's own cleanups (a foreign
	// finalizer removed). envtest deletes no namespace content: a reservation
	// left here stays Pending on the first pool, and each takes the pool's
	// placement gate for SerializeTimeout in the tests that follow
	// (TestQuotaLoweredKeepsRunning waited behind seven of them).
	t.Cleanup(func() { deleteReservations(t, ns.Name) })
	bindClusterRole(t, ns.Name, testWorkloadsRole, userSubject("alice"))
	bindClusterRole(t, ns.Name, gpuReservationsEditRole, userSubject("alice"))
	bindClusterRole(t, ns.Name, gpuReservationsEditRole, portalSubject)
	waitForAccess(t, "alice", ns.Name, "create", "resource.k8s.io", "resourceclaims")
	waitForAccess(t, "alice", ns.Name, "create", v1alpha1.GroupVersion.Group, "gpureservations")
	waitForAccess(t, portalSA, ns.Name, "update", v1alpha1.GroupVersion.Group, "gpureservations")
	return ns.Name
}

// deleteReservations deletes the GPUReservations of ns and waits until the
// controller has released them (its finalizer gone).
func deleteReservations(t *testing.T, ns string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	if err := adminClient.DeleteAllOf(ctx, &v1alpha1.GPUReservation{}, client.InNamespace(ns)); err != nil {
		t.Errorf("delete the reservations of %s: %v", ns, err)
		return
	}
	eventually(t, waitTimeout, "the reservations of "+ns+" released", func(ctx context.Context) (bool, string) {
		var list v1alpha1.GPUReservationList
		if err := adminClient.List(ctx, &list, client.InNamespace(ns)); err != nil {
			return false, err.Error()
		}
		names := make([]string, 0, len(list.Items))
		for _, g := range list.Items {
			names = append(names, g.Name)
		}
		return len(list.Items) == 0, strings.Join(names, ", ")
	})
}

// setTeam sets the team label of ns to team, as a cluster administrator
// does; an empty team is an empty value, not a missing label (removeTeam).
func setTeam(t *testing.T, ns, team string) {
	t.Helper()
	changeTeam(t, ns, func(l map[string]string) { l[testTeamLabel] = team })
}

// removeTeam removes the team label of ns.
func removeTeam(t *testing.T, ns string) {
	t.Helper()
	changeTeam(t, ns, func(l map[string]string) { delete(l, testTeamLabel) })
}

func changeTeam(t *testing.T, ns string, change func(map[string]string)) {
	t.Helper()
	ctx := testCtx(t)
	var obj corev1.Namespace
	if err := adminClient.Get(ctx, client.ObjectKey{Name: ns}, &obj); err != nil {
		t.Fatal(err)
	}
	if obj.Labels == nil {
		obj.Labels = map[string]string{}
	}
	change(obj.Labels)
	if err := adminClient.Update(ctx, &obj); err != nil {
		t.Fatalf("change the team of %s: %v", ns, err)
	}
}

func claimSpec() resourcev1.ResourceClaimSpec {
	return resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{
		Name:    RequestName,
		Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: testDeviceClass},
	}}}}
}

// plainClaim is a claim nobody in particular made: no labels, no owner.
func plainClaim(ns, name string) *resourcev1.ResourceClaim {
	return &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: claimSpec()}
}

func plainTemplate(ns, name string) *resourcev1.ResourceClaimTemplate {
	return &resourcev1.ResourceClaimTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       resourcev1.ResourceClaimTemplateSpec{Spec: claimSpec()},
	}
}

func plainPod(ns, name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: testImage}}},
	}
}

func plainAssignment(ns, name string, d time.Duration) *v1alpha1.GPUReservation {
	return &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: v1alpha1.GPUReservationSpec{
			Pool:     testDeviceClass,
			Memory:   sliceOf("20Gi"),
			Duration: &metav1.Duration{Duration: d},
		},
	}
}

// fakeAssignment is an owner for objects the controller would create. It is
// never stored, so the running controller has nothing to reconcile.
func fakeAssignment(t *testing.T, ns string) *v1alpha1.GPUReservation {
	t.Helper()
	return &v1alpha1.GPUReservation{
		TypeMeta:   metav1.TypeMeta{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUReservation"},
		ObjectMeta: metav1.ObjectMeta{Name: "owner-" + randomSuffix(t), Namespace: ns, UID: types.UID("00000000-0000-0000-0000-" + randomSuffix(t) + "0000")},
	}
}

// wantDenied checks that err is an admission denial carrying want.
func wantDenied(t *testing.T, what string, err error, want string) {
	t.Helper()
	switch {
	case err == nil:
		t.Errorf("%s: allowed, want denied with %q", what, want)
	case !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err):
		t.Errorf("%s: got %v, want a forbidden error with %q", what, err, want)
	case !strings.Contains(err.Error(), want):
		t.Errorf("%s: got %q, want it to contain %q", what, err.Error(), want)
	}
}

func wantAllowed(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Errorf("%s: %v, want allowed", what, err)
	}
}

// otherClassClaim requests another device class, which the policies leave alone.
func otherClassClaim(ns, name string) *resourcev1.ResourceClaim {
	c := plainClaim(ns, name)
	c.Spec.Devices.Requests[0].Exactly.DeviceClassName = "other.example.com"
	return c
}

// poolBClaim requests the second pool.
func poolBClaim(ns, name string) *resourcev1.ResourceClaim {
	c := plainClaim(ns, name)
	c.Spec.Devices.Requests[0].Exactly.DeviceClassName = testPoolB
	return c
}

// firstAvailableClaim asks for the GPU class as the second choice.
func firstAvailableClaim(ns, name string) *resourcev1.ResourceClaim {
	c := plainClaim(ns, name)
	c.Spec.Devices.Requests[0].Exactly = nil
	c.Spec.Devices.Requests[0].FirstAvailable = []resourcev1.DeviceSubRequest{
		{Name: "other", DeviceClassName: "other.example.com", AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 1},
		{Name: "gpu", DeviceClassName: testDeviceClass, AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 1},
	}
	return c
}

func templateOf(c *resourcev1.ResourceClaim) *resourcev1.ResourceClaimTemplate {
	return &resourcev1.ResourceClaimTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: c.Name, Namespace: c.Namespace},
		Spec:       resourcev1.ResourceClaimTemplateSpec{Spec: c.Spec},
	}
}

// TestPolicyClaimWithoutRequests (F16): a claim or template that requests no
// device names no GPU pool. The write-protection policies must let it
// through, not fail closed on it with an evaluation error (its requests are
// null in the object the policies see).
func TestPolicyClaimWithoutRequests(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	on := policyNamespace(t, true, nil)

	claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "no-requests", Namespace: on}}
	wantAllowed(t, "create of a claim without requests", alice.Create(ctx, claim))
	claim.Labels = map[string]string{"edited": "true"}
	wantAllowed(t, "update of a claim without requests", alice.Update(ctx, claim))
	wantAllowed(t, "delete of a claim without requests", alice.Delete(ctx, claim))
	template := &resourcev1.ResourceClaimTemplate{ObjectMeta: metav1.ObjectMeta{Name: "no-requests", Namespace: on}}
	wantAllowed(t, "create of a template without requests", alice.Create(ctx, template, client.DryRunAll))
}

func TestPolicyUserCannotWriteGPUClaims(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	on := policyNamespace(t, true, nil)
	off := policyNamespace(t, false, nil)

	// GPU claims and templates are protected in every namespace, with a team or not.
	for _, ns := range []string{on, off} {
		for _, obj := range []client.Object{
			plainClaim(ns, "mine"), templateOf(plainClaim(ns, "mine")),
			poolBClaim(ns, "mine-b"), templateOf(poolBClaim(ns, "mine-b")),
			firstAvailableClaim(ns, "second-choice"), templateOf(firstAvailableClaim(ns, "second-choice")),
		} {
			wantDenied(t, fmt.Sprintf("%T %s create in %s", obj, obj.GetName(), ns), alice.Create(ctx, obj), denyMessage)
		}

		// Objects that exist already, made by an allowed writer.
		claim, tmpl := plainClaim(ns, "existing"), plainTemplate(ns, "existing")
		for _, obj := range []client.Object{claim, tmpl} {
			if err := claimWriter.Create(ctx, obj); err != nil {
				t.Fatalf("create %T: %v", obj, err)
			}
			edited := obj.DeepCopyObject().(client.Object)
			edited.SetLabels(map[string]string{"edited": "true"})
			wantDenied(t, fmt.Sprintf("%T update in %s", obj, ns), alice.Update(ctx, edited), denyMessage)
			wantDenied(t, fmt.Sprintf("%T delete in %s", obj, ns), alice.Delete(ctx, obj), denyMessage)
		}

		// Claims for other device classes are the user's own business.
		for _, obj := range []client.Object{otherClassClaim(ns, "other"), templateOf(otherClassClaim(ns, "other"))} {
			wantAllowed(t, fmt.Sprintf("%T create for another class in %s", obj, ns), alice.Create(ctx, obj))
			obj.SetLabels(map[string]string{"edited": "true"})
			wantAllowed(t, fmt.Sprintf("%T update for another class in %s", obj, ns), alice.Update(ctx, obj))
			wantAllowed(t, fmt.Sprintf("%T delete for another class in %s", obj, ns), alice.Delete(ctx, obj))
		}

		// A claim of two alternatives where only the second names a pool, as
		// the controller's packed claims would look to a user: neither
		// creating, editing nor turning a claim of another class into one
		// is allowed.
		twoAlt := func(name string) *resourcev1.ResourceClaim {
			c := plainClaim(ns, name)
			c.Spec.Devices.Requests[0].Exactly = nil
			c.Spec.Devices.Requests[0].FirstAvailable = []resourcev1.DeviceSubRequest{
				{Name: SubRequestPreferred, DeviceClassName: "other.example.com", AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 1},
				{Name: SubRequestAny, DeviceClassName: testDeviceClass, AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 1},
			}
			return c
		}
		wantDenied(t, "two-alternative claim create in "+ns, alice.Create(ctx, twoAlt("two-alt")), denyMessage)
		// The controller's three-alternative claim (position preference),
		// as it builds it and with only the last alternative on a pool.
		// Without the controller's labels, which claim-label-protection
		// refuses first (TestPolicyClaimLabel): this is the pool fence.
		threeAlt := positionClaim(t, ns, testDeviceClass, testDriver)
		threeAlt.OwnerReferences, threeAlt.Labels = nil, nil
		wantDenied(t, "three-alternative claim create in "+ns, alice.Create(ctx, threeAlt), denyMessage)
		wantDenied(t, "three-alternative claim template create in "+ns, alice.Create(ctx, templateOf(threeAlt)), denyMessage)
		lastOnPool := positionClaim(t, ns, testDeviceClass, testDriver)
		lastOnPool.OwnerReferences, lastOnPool.Labels = nil, nil
		lastOnPool.Name = "three-alt-last"
		lastOnPool.Spec.Devices.Requests[0].FirstAvailable[0].DeviceClassName = "other.example.com"
		lastOnPool.Spec.Devices.Requests[0].FirstAvailable[1].DeviceClassName = "other.example.com"
		wantDenied(t, "three-alternative claim with only any on a pool, create in "+ns, alice.Create(ctx, lastOnPool), denyMessage)
		existing := twoAlt("two-alt-existing")
		if err := claimWriter.Create(ctx, existing); err != nil {
			t.Fatalf("create two-alternative claim: %v", err)
		}
		edited := existing.DeepCopy()
		edited.Labels = map[string]string{"edited": "true"}
		wantDenied(t, "two-alternative claim update in "+ns, alice.Update(ctx, edited), denyMessage)
		// Claim specs are immutable, so a claim of another class cannot be
		// turned into a GPU one; the API server refuses that first.
		mine := otherClassClaim(ns, "becomes-gpu")
		if err := alice.Create(ctx, mine); err != nil {
			t.Fatalf("create claim of another class: %v", err)
		}
		turned := twoAlt("becomes-gpu")
		turned.ResourceVersion = mine.ResourceVersion
		if err := alice.Update(ctx, turned); err == nil {
			t.Errorf("turning a claim of another class into a two-alternative GPU claim in %s: allowed, want denied", ns)
		}
	}
}

// TestPolicyExemptWriters checks each exempt Kubernetes identity by its exact
// name, and near misses, so a typo in an exemption fails here.
func TestPolicyExemptWriters(t *testing.T) {
	ns := policyNamespace(t, false, nil)
	ctx := testCtx(t)
	claim, tmpl := plainClaim(ns, "gpu"), plainTemplate(ns, "gpu")
	// Labelled, so the controller's own restrictions let it delete the claim too.
	claim.Labels = map[string]string{LabelPartOf: PartOfValue}
	pod := plainPod(ns, "alloc")
	pod.Labels = map[string]string{LabelRole: RoleAllocation}
	for _, obj := range []client.Object{claim, tmpl} {
		if err := claimWriter.Create(ctx, obj); err != nil {
			t.Fatalf("create %T: %v", obj, err)
		}
	}
	if err := k8sClient.Create(ctx, pod); err != nil {
		t.Fatalf("create the pod: %v", err)
	}
	// The identities get the rights of the edit role on claims, templates
	// and pods through a group, not system:masters: a cluster administrator
	// passes the claim policies' break-glass (decision 48), which would hide
	// a near-miss name here.
	const writersGroup = "envtest-exempt-writers"
	bindClusterRole(t, ns, testWorkloadsRole, rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: writersGroup})
	eventually(t, waitTimeout, "the writers group may delete claims in "+ns, func(ctx context.Context) (bool, string) {
		sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: "probe", Groups: []string{writersGroup},
			ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: ns, Verb: "delete", Group: "resource.k8s.io", Resource: "resourceclaims"}}}
		if err := adminClient.Create(ctx, sar); err != nil {
			return false, err.Error()
		}
		return sar.Status.Allowed, sar.Status.Reason
	})
	as := func(user string) client.Client {
		return clientAs(t, rest.ImpersonationConfig{UserName: user, Groups: []string{"system:authenticated", writersGroup}})
	}
	kubeSystem := func(name string) string { return "system:serviceaccount:kube-system:" + name }
	editedClaim := func() *resourcev1.ResourceClaim {
		c := claim.DeepCopy()
		c.Labels["edited"] = "true"
		return c
	}
	editedPod := func() *corev1.Pod {
		p := pod.DeepCopy()
		p.Labels["edited"] = "true"
		return p
	}

	// Claims and templates that exist.
	for _, user := range []string{kubeSystem("resource-claim-controller"), kubeSystem("generic-garbage-collector"),
		kubeSystem("namespace-controller"), controllerSA} {
		c := as(user)
		wantAllowed(t, user+" deletes a GPU claim", c.Delete(ctx, claim, client.DryRunAll))
		wantAllowed(t, user+" deletes a GPU claim template", c.Delete(ctx, tmpl, client.DryRunAll))
	}
	// But a claim or a template made by one of Kubernetes is judged like a
	// user's: a template older than the pool gives no GPU.
	for _, user := range []string{kubeSystem("resource-claim-controller"), kubeSystem("generic-garbage-collector"), kubeSystem("namespace-controller")} {
		c := as(user)
		wantAllowed(t, user+" updates a GPU claim", c.Update(ctx, editedClaim(), client.DryRunAll))
		editedTmpl := tmpl.DeepCopy()
		editedTmpl.Labels = map[string]string{"edited": "true"}
		wantAllowed(t, user+" updates a GPU claim template", c.Update(ctx, editedTmpl, client.DryRunAll))
		wantDenied(t, user+" creates a GPU claim", c.Create(ctx, plainClaim(ns, "from-template"), client.DryRunAll), denyMessage)
		wantDenied(t, user+" creates a GPU claim template", c.Create(ctx, plainTemplate(ns, "from-template"), client.DryRunAll), denyMessage)
	}
	// The scheduler: claim UPDATE only (the finalizer). Creating a claim
	// itself is the extended-resource path to a GPU.
	scheduler := as("system:kube-scheduler")
	wantAllowed(t, "scheduler updates a GPU claim", scheduler.Update(ctx, editedClaim(), client.DryRunAll))
	wantDenied(t, "scheduler creates a GPU claim", scheduler.Create(ctx, plainClaim(ns, "scheduled"), client.DryRunAll), denyMessage)
	wantDenied(t, "scheduler deletes a GPU claim", scheduler.Delete(ctx, claim, client.DryRunAll), denyMessage)
	wantDenied(t, "scheduler creates a GPU claim template", scheduler.Create(ctx, plainTemplate(ns, "scheduled"), client.DryRunAll), denyMessage)

	// Allocation pods: every operation.
	for _, user := range []string{kubeSystem("resource-claim-controller"), kubeSystem("generic-garbage-collector"),
		kubeSystem("namespace-controller"), kubeSystem("pod-garbage-collector"), "system:kube-scheduler"} {
		c := as(user)
		wantAllowed(t, user+" updates an allocation pod", c.Update(ctx, editedPod(), client.DryRunAll))
		wantAllowed(t, user+" deletes an allocation pod", c.Delete(ctx, pod, client.DryRunAll))
	}
	// Allocation pods: DELETE only.
	for _, user := range []string{"system:node:worker-1", kubeSystem("taint-eviction-controller")} {
		c := as(user)
		wantAllowed(t, user+" deletes an allocation pod", c.Delete(ctx, pod, client.DryRunAll))
		wantDenied(t, user+" updates an allocation pod", c.Update(ctx, editedPod(), client.DryRunAll), denyMessage)
	}
	// Nodes and the pod garbage collector write pods, never claims.
	wantDenied(t, "a node deletes a GPU claim", as("system:node:worker-1").Delete(ctx, claim, client.DryRunAll), denyMessage)
	wantDenied(t, "the pod garbage collector deletes a GPU claim",
		as(kubeSystem("pod-garbage-collector")).Delete(ctx, claim, client.DryRunAll), denyMessage)
	for _, user := range []string{kubeSystem("replicaset-controller"), kubeSystem("resource-claim-controller-x"),
		"system:kube-scheduler-x", "system:admin", "alice"} {
		c := as(user)
		wantDenied(t, user+" deletes a GPU claim", c.Delete(ctx, claim, client.DryRunAll), denyMessage)
		wantDenied(t, user+" deletes an allocation pod", c.Delete(ctx, pod, client.DryRunAll), denyMessage)
	}
	// The real thing, with the node stand-in: a kubelet deleting the pod.
	wantAllowed(t, "node deletes the allocation pod", clientAs(t, nodeIdentity).Delete(ctx, pod))
}

// claimLabelDenial is the message of claim-label-protection.
const claimLabelDenial = "only the GPU portal controller labels a ResourceClaim app.kubernetes.io/part-of=opengpuaas"

// TestPolicyClaimLabel (decision 69, S18 M1): the controller caches every
// claim labelled app.kubernetes.io/part-of=opengpuaas, so nobody but the
// controller (and whoever may update the policy, the break-glass) creates a
// claim with that label or adds it to one, whatever the claim requests and
// whatever the namespace; the resourceclaim controller is not exempt (a
// template's labels would otherwise reach the cache). A claim that already
// carries it is the controller's, of whatever class: gpu-claim-write-protection
// refuses a user's update and delete of it. Another value of the label is no
// business of either policy.
func TestPolicyClaimLabel(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	teamed, untouched := policyNamespace(t, true, nil), policyNamespace(t, false, nil)
	dry := client.DryRunAll
	labelled := func(ns, name, value string) *resourcev1.ResourceClaim {
		c := otherClassClaim(ns, name)
		c.Labels = map[string]string{LabelPartOf: value}
		return c
	}
	for _, ns := range []string{teamed, untouched} {
		wantDenied(t, "alice creates a labelled claim in "+ns, alice.Create(ctx, labelled(ns, "flood", PartOfValue), dry), claimLabelDenial)
		wantAllowed(t, "alice creates a claim labelled part-of=other in "+ns, alice.Create(ctx, labelled(ns, "other", "other"), dry))
		wantAllowed(t, "alice creates an unlabelled claim in "+ns, alice.Create(ctx, otherClassClaim(ns, "plain"), dry))
	}
	const claimController = "system:serviceaccount:kube-system:resource-claim-controller"
	bindClusterRole(t, teamed, testWorkloadsRole, userSubject(claimController))
	waitForAccess(t, claimController, teamed, "create", "resource.k8s.io", "resourceclaims")
	wantDenied(t, "the resourceclaim controller creates a labelled claim (from a template)",
		clientAs(t, rest.ImpersonationConfig{UserName: claimController,
			Groups: []string{"system:serviceaccounts", "system:serviceaccounts:kube-system"}}).Create(ctx, labelled(teamed, "tmpl", PartOfValue), dry),
		claimLabelDenial)
	// The controller's ClusterRole lets it create claims in every namespace.
	wantAllowed(t, "the controller creates its claim", clientAs(t, controllerIdentity).Create(ctx, conformingClaim(t, teamed), dry))

	// Adding the label, or turning another value into it, is creating it.
	plain := otherClassClaim(teamed, "plain")
	if err := alice.Create(ctx, plain); err != nil {
		t.Fatal(err)
	}
	other := labelled(teamed, "other", "other")
	if err := alice.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	relabel := func(c *resourcev1.ResourceClaim, change func(map[string]string)) *resourcev1.ResourceClaim {
		c = c.DeepCopy()
		if c.Labels == nil {
			c.Labels = map[string]string{}
		}
		change(c.Labels)
		return c
	}
	toPortal := func(l map[string]string) { l[LabelPartOf] = PartOfValue }
	wantDenied(t, "alice adds the label", alice.Update(ctx, relabel(plain, toPortal), dry), claimLabelDenial)
	wantDenied(t, "alice changes part-of=other to the label", alice.Update(ctx, relabel(other, toPortal), dry), claimLabelDenial)

	// Break-glass: whoever may update the policy (a cluster administrator).
	bindClusterRole(t, teamed, testWorkloadsRole, userSubject(policyAdminIdentity.UserName))
	waitForAccess(t, policyAdminIdentity.UserName, teamed, "create", "resource.k8s.io", "resourceclaims")
	policyAdmin := clientAs(t, policyAdminIdentity)
	wantAllowed(t, "the policy updater adds the label", policyAdmin.Update(ctx, relabel(plain, toPortal), dry))
	// A stored claim with the label, made here by the break-glass identity.
	old := labelled(teamed, "old", PartOfValue)
	wantAllowed(t, "the policy updater creates a labelled claim", policyAdmin.Create(ctx, old))
	wantDenied(t, "alice updates a labelled claim, the label kept",
		alice.Update(ctx, relabel(old, func(l map[string]string) { l["edited"] = "true" }), dry), denyMessage)
	wantDenied(t, "alice removes the label",
		alice.Update(ctx, relabel(old, func(l map[string]string) { delete(l, LabelPartOf) }), dry), denyMessage)
	wantDenied(t, "alice changes the label to another value",
		alice.Update(ctx, relabel(old, func(l map[string]string) { l[LabelPartOf] = "other" }), dry), denyMessage)
	wantDenied(t, "alice deletes a labelled claim", alice.Delete(ctx, old, dry), denyMessage)
	wantAllowed(t, "the policy updater deletes a labelled claim", policyAdmin.Delete(ctx, old))
}

// TestPolicyNoGPUThroughPodResources: a pod may not request the GPU class as
// an extended resource, which would make the scheduler create a claim for it.
func TestPolicyNoGPUThroughPodResources(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, false, nil)
	const denial = "GPUs are requested through a GPUReservation, not through pod resources"
	gpu := corev1.ResourceName("deviceclass.resource.kubernetes.io/" + testDeviceClass)

	// withResource gives the main or the init container one unit of res.
	withResource := func(name string, init bool, res corev1.ResourceName) *corev1.Pod {
		p := plainPod(ns, name)
		qty := corev1.ResourceList{res: resource.MustParse("1")}
		c := corev1.Container{Name: "c", Image: testImage, Resources: corev1.ResourceRequirements{Requests: qty, Limits: qty}}
		if init {
			p.Spec.InitContainers = []corev1.Container{c}
			p.Spec.InitContainers[0].Name = "init"
		} else {
			p.Spec.Containers = []corev1.Container{c}
		}
		return p
	}
	cases := []struct {
		name string
		pod  *corev1.Pod
		want string
	}{
		{"GPU class in a container", withResource("gpu", false, gpu), denial},
		{"second pool in a container", withResource("gpu-b", false, corev1.ResourceName("deviceclass.resource.kubernetes.io/"+testPoolB)), denial},
		{"GPU class in an init container", withResource("gpu-init", true, gpu), denial},
		{"ordinary resources", withResource("cpu", false, corev1.ResourceCPU), ""},
		{"another extended resource", withResource("fpga", false, "example.com/fpga"), ""},
		{"another device class", withResource("other", false, "deviceclass.resource.kubernetes.io/other.example.com"), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := alice.Create(testCtx(t), tc.pod, client.DryRunAll)
			if tc.want == "" {
				wantAllowed(t, tc.name, err)
			} else {
				wantDenied(t, tc.name, err, tc.want)
			}
		})
	}
}

// TestPolicyNoDevicePluginGPUInTeamNamespace (C3-1): in a namespace with a
// team, a pod may not ask for a GPU through the GPU Operator's device plugin
// (nvidia.com/gpu, nvidia.com/mig-*), which would hand it a card outside the
// portal. Elsewhere such pods are not judged: the GPU Operator's own pods
// (its validator asks nvidia.com/gpu) and other workloads keep working.
func TestPolicyNoDevicePluginGPUInTeamNamespace(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	teamed := policyNamespace(t, true, nil)
	other := policyNamespace(t, false, nil)
	const denial = "GPUs are requested through a GPUReservation, not through the device plugin"

	withResource := func(ns, name string, init bool, res corev1.ResourceName) *corev1.Pod {
		p := plainPod(ns, name)
		qty := corev1.ResourceList{res: resource.MustParse("1")}
		c := corev1.Container{Name: "c", Image: testImage, Resources: corev1.ResourceRequirements{Limits: qty}}
		if init {
			c.Name = "init"
			p.Spec.InitContainers = []corev1.Container{c}
		} else {
			p.Spec.Containers = []corev1.Container{c}
		}
		return p
	}
	cases := []struct {
		name string
		pod  *corev1.Pod
		want string
	}{
		{"whole GPU", withResource(teamed, "gpu", false, "nvidia.com/gpu"), denial},
		{"shared GPU", withResource(teamed, "gpu-shared", false, "nvidia.com/gpu.shared"), denial},
		{"MIG device", withResource(teamed, "mig", false, "nvidia.com/mig-1g.10gb"), denial},
		{"MIG device in an init container", withResource(teamed, "mig-init", true, "nvidia.com/mig-3g.40gb"), denial},
		{"another NVIDIA resource", withResource(teamed, "other", false, "nvidia.com/gpu-x"), ""},
		{"a namespace without a team", withResource(other, "gpu", false, "nvidia.com/gpu"), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := alice.Create(testCtx(t), tc.pod, client.DryRunAll)
			if tc.want == "" {
				wantAllowed(t, tc.name, err)
			} else {
				wantDenied(t, tc.name, err, tc.want)
			}
		})
	}
}

// connect sends a CONNECT request for pods/<sub> (exec or attach) as id. The
// policies decide before the API server looks for a running container, so a
// request they let through fails later for another reason.
func connect(ctx context.Context, t *testing.T, id rest.ImpersonationConfig, ns, pod, sub string) error {
	t.Helper()
	cs, err := kubernetes.NewForConfig(impersonating(testCfg, id))
	if err != nil {
		t.Fatal(err)
	}
	req := cs.CoreV1().RESTClient().Post().Namespace(ns).Resource("pods").Name(pod).SubResource(sub).
		Param("container", "c").Param("stdout", "true")
	if sub == "exec" {
		req = req.Param("command", "true")
	}
	return req.Do(ctx).Error()
}

// wantNotDeniedByPolicy checks that a request that cannot succeed in envtest
// was not refused by an admission policy.
func wantNotDeniedByPolicy(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), "ValidatingAdmissionPolicy") {
		t.Errorf("%s: denied by a policy: %v", what, err)
	}
}

func TestPolicyUserCannotTouchAllocationPod(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)

	on := policyNamespace(t, true, nil)

	// Created by the control-plane stand-in (nodes may only delete pods).
	pod := plainPod(on, AllocationPodName("touch"))
	pod.Labels = map[string]string{LabelRole: RoleAllocation}
	if err := k8sClient.Create(ctx, pod); err != nil {
		t.Fatalf("create allocation pod: %v", err)
	}

	edited := pod.DeepCopy()
	edited.Labels["edited"] = "true"
	wantDenied(t, "edit of an allocation pod", alice.Update(ctx, edited), denyMessage)
	unlabelled := pod.DeepCopy()
	delete(unlabelled.Labels, LabelRole)
	wantDenied(t, "removing the allocation label", alice.Update(ctx, unlabelled), denyMessage)
	debug := pod.DeepCopy()
	debug.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
		Name: "debug", Image: testImage, TerminationMessagePolicy: corev1.TerminationMessageReadFile, ImagePullPolicy: corev1.PullIfNotPresent,
	}}}
	wantDenied(t, "adding an ephemeral container", alice.SubResource("ephemeralcontainers").Update(ctx, debug), denyMessage)
	wantDenied(t, "eviction of an allocation pod", evict(ctx, alice, pod), denyMessage)
	wantDenied(t, "exec into an allocation pod", connect(ctx, t, aliceIdentity, on, pod.Name, "exec"), denyMessage)
	wantDenied(t, "attach to an allocation pod", connect(ctx, t, aliceIdentity, on, pod.Name, "attach"), denyMessage)
	wantDenied(t, "delete of an allocation pod", alice.Delete(ctx, pod), denyMessage)
	wantDenied(t, "forced delete of an allocation pod", alice.Delete(ctx, pod, client.GracePeriodSeconds(0)), denyMessage)

	own := plainPod(on, "own")
	own.Labels = map[string]string{LabelRole: RoleAllocation}
	wantDenied(t, "create of a pod with the allocation label", alice.Create(ctx, own, client.DryRunAll), denyMessage)

	// An ordinary pod is not the policies' business.
	own = plainPod(on, "own")
	wantAllowed(t, "create of an ordinary pod", alice.Create(ctx, own))
	wantAllowed(t, "eviction of an ordinary pod", evict(ctx, alice, own))
	wantNotDeniedByPolicy(t, "exec into an ordinary pod", connect(ctx, t, aliceIdentity, on, own.Name, "exec"))
	own.Labels = map[string]string{LabelRole: RoleAllocation}
	wantDenied(t, "adding the allocation label", alice.Update(ctx, own), denyMessage)
	wantAllowed(t, "delete of an ordinary pod", alice.Delete(ctx, plainPod(on, "own")))
}

// allocationNameReserved is pod-access-protection's refusal of a pod named
// like an allocation pod.
const allocationNameReserved = "pod names gpur-*-alloc are reserved for the GPU portal controller's allocation pods"

// TestPolicyAllocationPodNameReserved (F5): pod-access-protection knows the
// allocation pod by its name only (an eviction or exec request carries no
// pod). A user who names a pod like it must not get a pod that nobody, a
// cluster administrator's drain included, can evict or exec into: the name
// is the controller's.
func TestPolicyAllocationPodNameReserved(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	on := policyNamespace(t, true, nil)

	lookalike := plainPod(on, AllocationPodName("lookalike"))
	err := alice.Create(ctx, lookalike)
	if err == nil {
		// The flaw: the user's pod inherits the allocation pod's protection.
		wantAllowed(t, "a cluster administrator evicting the user's pod", evict(ctx, adminClient, lookalike))
		wantNotDeniedByPolicy(t, "exec into the user's pod", connect(ctx, t, aliceIdentity, on, lookalike.Name, "exec"))
	}
	wantDenied(t, "a user's pod with the allocation pod's name", err, allocationNameReserved)

	// pod-access-protection matches every pod creation cluster-wide, with
	// failurePolicy Fail: any other name never reaches its validations.
	wantAllowed(t, "a plain pod", alice.Create(ctx, plainPod(on, "plain"), client.DryRunAll))
	generated := plainPod(on, "")
	generated.GenerateName = AllocationPodName("generated")
	wantAllowed(t, "a pod whose generateName is an allocation pod's name", alice.Create(ctx, generated, client.DryRunAll))
	nearMiss := plainPod(on, "gpur-x-allocator")
	wantAllowed(t, "a pod named gpur-x-allocator", alice.Create(ctx, nearMiss, client.DryRunAll))
}

// TestPolicyControllerClaimWithoutRequests (F16): a claim without requests,
// null in the object the policy sees, is refused by
// controller-restrictions-claims's rule, not by an evaluation error.
func TestPolicyControllerClaimWithoutRequests(t *testing.T) {
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	on := policyNamespace(t, true, nil)
	claim := conformingClaim(t, on)
	claim.Spec.Devices.Requests = nil
	wantDenied(t, "a claim without requests", controller.Create(ctx, claim, client.DryRunAll),
		"must have exactly one request, named gpu")
}

func TestPolicyParamsProtection(t *testing.T) {
	ctx := testCtx(t)
	key := client.ObjectKey{Namespace: "opengpuaas", Name: policyParamsName}
	// update: dry-run update of the parameter ConfigMap as c, retried on a conflict.
	update := func(ctx context.Context, c client.Client) error {
		return retry.RetryOnConflict(conflictBackoff, func() error {
			var cm corev1.ConfigMap
			if err := adminClient.Get(ctx, key, &cm); err != nil {
				return err
			}
			cm.Data["timedMaximum.default"] = "8760h"
			return c.Update(ctx, &cm, client.DryRunAll)
		})
	}
	del := func(c client.Client, ns, name string) error {
		return c.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}, client.DryRunAll)
	}
	editor := clientAs(t, paramsEditorIdentity)
	wantDenied(t, "update by a ConfigMap editor", update(ctx, editor), paramsDenial)
	policyAdmin := clientAs(t, policyAdminIdentity)
	eventually(t, waitTimeout, "update by a policy administrator", func(ctx context.Context) (bool, string) {
		err := update(ctx, policyAdmin)
		return err == nil, fmt.Sprint(err)
	})
	wantAllowed(t, "update by a cluster admin", update(ctx, adminClient))

	// Decision 67 (audit R-2): nobody deletes the parameters, a cluster
	// administrator included; gpureservation-policy refuses every
	// reservation without them. Only the namespace controller passes, so
	// that deleting the namespace does not hang.
	wantDenied(t, "delete by a ConfigMap editor", del(editor, key.Namespace, key.Name), paramsDeleteDenial)
	wantDenied(t, "delete by a policy administrator", del(policyAdmin, key.Namespace, key.Name), paramsDeleteDenial)
	wantDenied(t, "delete by a cluster admin", del(adminClient, key.Namespace, key.Name), paramsDeleteDenial)
	nsController := clientAs(t, rest.ImpersonationConfig{
		UserName: "system:serviceaccount:kube-system:namespace-controller",
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:kube-system", "system:authenticated"},
	})
	wantAllowed(t, "delete by the namespace controller", del(nsController, key.Namespace, key.Name))

	// The break-glass: whoever may change the parameters labels the
	// ConfigMap opengpuaas.io/allow-delete=true, an update the guard checks
	// like any other, and then whoever may change the parameters may delete
	// it. The binding stays, so creates and updates stay guarded.
	label := func(c client.Client, value any) error {
		patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": map[string]any{paramsDeleteLabel: value}}})
		if err != nil {
			return err
		}
		return c.Patch(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}, client.RawPatch(types.MergePatchType, patch))
	}
	wantDenied(t, "the delete label set by a ConfigMap editor", label(editor, "true"), paramsDenial)
	if err := label(adminClient, "true"); err != nil {
		t.Fatalf("set the delete label: %v", err)
	}
	t.Cleanup(func() {
		if err := label(adminClient, nil); err != nil {
			t.Errorf("remove the delete label: %v", err)
		}
	})
	wantAllowed(t, "delete by a cluster admin once labelled", del(adminClient, key.Namespace, key.Name))
	wantAllowed(t, "delete by a policy administrator once labelled", del(policyAdmin, key.Namespace, key.Name))
	wantDenied(t, "delete by a ConfigMap editor once labelled", del(editor, key.Namespace, key.Name), paramsDeleteDenial)
	if err := label(adminClient, nil); err != nil {
		t.Fatalf("remove the delete label: %v", err)
	}
	wantDenied(t, "delete by a cluster admin once unlabelled", del(adminClient, key.Namespace, key.Name), paramsDeleteDenial)

	// Never closed for another ConfigMap: another name in the namespace,
	// and the same name in another namespace.
	other := policyNamespace(t, false, nil)
	for _, cm := range []*corev1.ConfigMap{
		{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: "params-guard-" + randomSuffix(t)}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: other, Name: key.Name}},
	} {
		what := cm.Namespace + "/" + cm.Name
		if err := adminClient.Create(ctx, cm); err != nil {
			t.Fatalf("create %s: %v", what, err)
		}
		cm.Data = map[string]string{"a": "b"}
		wantAllowed(t, "update of "+what, adminClient.Update(ctx, cm))
		wantAllowed(t, "delete of "+what, adminClient.Delete(ctx, cm))
	}
}

// paramsDeleteDenial is the message of policy-params-protection for a
// delete.
const paramsDeleteDenial = "the GPU portal policy parameters cannot be deleted: without them every GPUReservation create is refused"

// paramsDeleteLabel, set to "true" on the parameter ConfigMap, is the
// break-glass that lets whoever may change the parameters delete it.
const paramsDeleteLabel = "opengpuaas.io/allow-delete"

// paramsMissingDenial is how the API server refuses a request matched by a
// binding with parameterNotFoundAction Deny whose parameters are missing.
const paramsMissingDenial = "no params found for policy binding with `Deny` parameterNotFoundAction"

// paramsMissingCopies stands in for a missing parameter ConfigMap, as after
// the application namespace was deleted by hand, without touching the
// suite's own: it creates a copy of gpureservation-policy that matches no
// request (a match condition false, which the API server evaluates only
// after it has looked the parameters up) and a copy of each of its bindings,
// with its operations and parameterNotFoundAction, bound to namespace ns
// only and to a ConfigMap that does not exist. It returns the copies by the
// name of the binding they copy, once a create in ns is refused for the
// missing parameters.
func paramsMissingCopies(t *testing.T, ns string) map[string]*admissionregistrationv1.ValidatingAdmissionPolicyBinding {
	t.Helper()
	objs, err := decodeManifests(filepath.Join("..", "..", "deploy", "base", "policies", "gpureservation-policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var policy *admissionregistrationv1.ValidatingAdmissionPolicy
	var bindings []*admissionregistrationv1.ValidatingAdmissionPolicyBinding
	for _, obj := range objs {
		switch o := obj.(type) {
		case *admissionregistrationv1.ValidatingAdmissionPolicy:
			policy = o
		case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
			bindings = append(bindings, o)
		}
	}
	if policy == nil || len(bindings) == 0 {
		t.Fatal("gpureservation-policy.yaml: want the policy and its bindings")
	}
	name := "params-missing-" + randomSuffix(t)
	policy.Name = name
	policy.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "never", Expression: "false"}}
	created := []client.Object{policy}
	copies := map[string]*admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	for _, b := range bindings {
		if b.Spec.ParamRef == nil {
			t.Fatalf("binding %s has no paramRef", b.Name)
		}
		copies[b.Name] = b
		b.Name = name + strings.TrimPrefix(b.Name, "gpureservation-policy")
		b.Spec.PolicyName = name
		b.Spec.ParamRef.Name = name
		if b.Spec.MatchResources == nil {
			b.Spec.MatchResources = &admissionregistrationv1.MatchResources{}
		}
		b.Spec.MatchResources.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: ns}}
		created = append(created, b)
	}
	ctx := testCtx(t)
	for _, obj := range created {
		if err := adminClient.Create(ctx, obj); err != nil {
			t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
		}
		t.Cleanup(func() { _ = client.IgnoreNotFound(adminClient.Delete(context.Background(), obj)) })
	}
	eventually(t, waitTimeout, "a create refused without the parameters", func(ctx context.Context) (bool, string) {
		err := adminClient.Create(ctx, plainAssignment(ns, "probe-"+randomSuffix(t), time.Hour), client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), paramsMissingDenial), fmt.Sprint(err)
	})
	return copies
}

// TestPolicyParamsMissingBreakGlass (audit M4, decision 79): while the
// parameter ConfigMap is missing, as after the application namespace was
// deleted by hand, gpureservation-policy still refuses every create (its
// binding gpureservation-policy, operations CREATE, parameterNotFoundAction
// Deny), but no longer an update: its binding gpureservation-policy-updates
// lets updates through without the parameters (Allow), so the controller and
// a cluster administrator remove the release finalizer, which
// gpureservation-static-policy, with no parameters, still guards. A match
// condition cannot do this: the API server looks the parameters up, and
// denies without them, before it evaluates match conditions. Deleting the
// binding, as the administrator guide's "Operations" says, still lets the
// creates through.
func TestPolicyParamsMissingBreakGlass(t *testing.T) {
	ctx := testCtx(t)
	ns := policyNamespace(t, true, nil)
	ga := plainAssignment(ns, "stuck", time.Hour)
	createWithFinalizer(t, clientAs(t, aliceIdentity), ga)
	copies := paramsMissingCopies(t, ns)

	unstick := func(g *v1alpha1.GPUReservation) { controllerutil.RemoveFinalizer(g, Finalizer) }
	wantAllowed(t, "a cluster administrator removes the release finalizer without the parameters",
		updateAs(ctx, adminClient, ga, unstick, client.DryRunAll))
	wantAllowed(t, "the controller removes the release finalizer without the parameters",
		updateAs(ctx, clientAs(t, controllerIdentity), ga, unstick, client.DryRunAll))
	wantDenied(t, "a cluster administrator creates a reservation without the parameters",
		adminClient.Create(ctx, plainAssignment(ns, "new", time.Hour), client.DryRunAll), paramsMissingDenial)

	createBinding, ok := copies["gpureservation-policy"]
	if !ok {
		t.Fatal("gpureservation-policy.yaml: no binding gpureservation-policy")
	}
	if err := adminClient.Delete(ctx, createBinding); err != nil {
		t.Fatalf("delete the binding: %v", err)
	}
	eventually(t, waitTimeout, "a create admitted once the binding is deleted", func(ctx context.Context) (bool, string) {
		err := adminClient.Create(ctx, plainAssignment(ns, "new", time.Hour), client.DryRunAll)
		return err == nil, fmt.Sprint(err)
	})
}

// staticPolicyLabel is the value of policyTestLabel on a namespace that
// only gpureservation-static-policy's binding applies to in this suite, not
// those of gpureservation-policy (installPolicies).
const staticPolicyLabel = "static"

// TestPolicyStaticRulesWithoutParams (decision 79): every rule that reads no
// configuration value is in gpureservation-static-policy, which takes no
// parameters, so it holds while the parameter ConfigMap is missing and
// gpureservation-policy lets updates through. In a namespace bound only by
// it and by copies of gpureservation-policy's bindings to a missing
// ConfigMap, alice is refused each change with the rule's own message.
func TestPolicyStaticRulesWithoutParams(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "pol-" + randomSuffix(t),
		Labels: map[string]string{policyTestLabel: staticPolicyLabel, testLevelLabel: testLevel},
	}}
	nsObj.Labels[testTeamLabel] = nsObj.Name
	if err := adminClient.Create(ctx, nsObj); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	ns := nsObj.Name
	bindClusterRole(t, ns, gpuReservationsEditRole, userSubject("alice"))
	waitForAccess(t, "alice", ns, "update", v1alpha1.GroupVersion.Group, "gpureservations")

	ga := plainAssignment(ns, "held", time.Hour)
	ga.Spec.Kind, ga.Spec.Requester = v1alpha1.KindLifetime, "alice"
	createWithFinalizer(t, alice, ga)
	if err := updateAs(ctx, adminClient, ga, func(g *v1alpha1.GPUReservation) {
		metav1.SetMetaDataAnnotation(&g.ObjectMeta, v1alpha1.AnnotationReclaim, time.Now().UTC().Format(time.RFC3339))
	}); err != nil {
		t.Fatalf("a cluster administrator marks the reservation: %v", err)
	}
	paramsMissingCopies(t, ns)

	for _, tc := range []struct {
		what   string
		mutate func(*v1alpha1.GPUReservation)
		want   string
	}{
		{"removes the release finalizer", func(g *v1alpha1.GPUReservation) { controllerutil.RemoveFinalizer(g, Finalizer) },
			"the finalizer opengpuaas.io/release is managed by the GPU portal controller and cannot be removed"},
		{"adds another finalizer", func(g *v1alpha1.GPUReservation) { controllerutil.AddFinalizer(g, "example.com/other") },
			foreignFinalizerDenial},
		{"approves her own request", func(g *v1alpha1.GPUReservation) {
			g.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "alice"}
		}, approvalFenceDenial},
		{"changes the Reclaim-now mark", func(g *v1alpha1.GPUReservation) {
			g.Annotations[v1alpha1.AnnotationReclaim] = time.Now().UTC().Add(time.Minute).Format(time.RFC3339)
		}, reclaimDenial},
		{"removes the Reclaim-now mark", func(g *v1alpha1.GPUReservation) { delete(g.Annotations, v1alpha1.AnnotationReclaim) },
			reclaimRemoveDenial},
		{"changes the requester", func(g *v1alpha1.GPUReservation) { g.Spec.Requester = "bob" },
			`spec.requester cannot be changed: keep it as "alice"`},
		{"adds 9 owner references", func(g *v1alpha1.GPUReservation) {
			for i := range 9 {
				g.OwnerReferences = append(g.OwnerReferences, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap",
					Name: fmt.Sprint("owner-", i), UID: types.UID(fmt.Sprint("00000000-0000-4000-8000-00000000000", i))})
			}
		}, "a GPUReservation has at most 8 owner references"},
	} {
		wantDenied(t, "alice "+tc.what+" without the parameters", updateAs(ctx, alice, ga, tc.mutate, client.DryRunAll), tc.want)
	}
}

// conformingPod is an allocation pod as the controller builds it.
func conformingPod(t *testing.T, ns string) *corev1.Pod {
	t.Helper()
	ga := fakeAssignment(t, ns)
	pod := buildAllocationPod(ga, ClaimName(ga.Name), testImage, nil)
	if err := controllerutil.SetControllerReference(ga, pod, testScheme); err != nil {
		t.Fatal(err)
	}
	return pod
}

func TestPolicyControllerPodCreate(t *testing.T) {
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	on := policyNamespace(t, true, nil)
	off := policyNamespace(t, false, nil)
	empty := policyNamespace(t, false, nil)
	setTeam(t, empty, "")

	// The RuntimeClass admission plugin refuses an unknown class before the
	// policies run, so the class the test names exists.
	rc := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "kata-" + randomSuffix(t)}, Handler: "kata"}
	if err := adminClient.Create(ctx, rc); err != nil {

		t.Fatal(err)
	}
	wantAllowed(t, "conforming allocation pod", controller.Create(ctx, conformingPod(t, on), client.DryRunAll))
	// The API server's DefaultTolerationSeconds plugin adds these to every pod;
	// a pod that already carries them is accepted the same.
	withDefaults := conformingPod(t, on)
	withDefaults.Spec.Tolerations = []corev1.Toleration{
		{Key: "node.kubernetes.io/not-ready", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: ptr.To[int64](300)},
		{Key: "node.kubernetes.io/unreachable", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: ptr.To[int64](300)},
	}
	wantAllowed(t, "conforming allocation pod with the default tolerations", controller.Create(ctx, withDefaults, client.DryRunAll))
	// What OpenShift's admission adds before the policy sees the pod (seen on
	// the development cluster): the memory-pressure toleration for a
	// Burstable pod, the restricted-v2 SCC's pod and container security
	// context, the default ServiceAccount, priority and scheduling defaults.
	openshift := conformingPod(t, on)
	openshift.Spec.Tolerations = []corev1.Toleration{
		{Key: "node.kubernetes.io/not-ready", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: ptr.To[int64](300)},
		{Key: "node.kubernetes.io/unreachable", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: ptr.To[int64](300)},
		{Key: "node.kubernetes.io/memory-pressure", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
	}
	openshift.Spec.SecurityContext.FSGroup = ptr.To[int64](1000680000)
	openshift.Spec.SecurityContext.SELinuxOptions = &corev1.SELinuxOptions{Level: "s0:c26,c15"}
	openshift.Spec.Containers[0].SecurityContext.RunAsUser = ptr.To[int64](1000680000)
	openshift.Spec.ServiceAccountName = "default"
	openshift.Spec.Priority = ptr.To[int32](0)
	openshift.Spec.SchedulerName = corev1.DefaultSchedulerName
	openshift.Spec.PreemptionPolicy = ptr.To(corev1.PreemptLowerPriority)
	openshift.Spec.DNSPolicy = corev1.DNSClusterFirst
	wantAllowed(t, "allocation pod as OpenShift's admission leaves it", controller.Create(ctx, openshift, client.DryRunAll))
	// A tainted GPU node: the pod as the controller builds it with
	// --allocation-pod-tolerations naming a key the policy lists, alone and
	// next to the platform's tolerations.
	ga := fakeAssignment(t, on)
	tolerating := buildAllocationPod(ga, ClaimName(ga.Name), testImage, []string{testTaintKey})
	if err := controllerutil.SetControllerReference(ga, tolerating, testScheme); err != nil {
		t.Fatal(err)
	}
	wantAllowed(t, "allocation pod tolerating a listed taint key", controller.Create(ctx, tolerating, client.DryRunAll))
	tolerating.Spec.Tolerations = append(slices.Clone(openshift.Spec.Tolerations), tolerating.Spec.Tolerations...)
	wantAllowed(t, "allocation pod tolerating a listed taint key and the platform's taints", controller.Create(ctx, tolerating, client.DryRunAll))

	cases := []struct {
		name   string
		mutate func(*corev1.Pod)
		want   string
	}{
		{"namespace without a team", func(p *corev1.Pod) { p.Namespace = off }, "may create pods only in namespaces with a team (label " + testTeamLabel + "), and " + off + " has none"},
		{"namespace with an empty team label", func(p *corev1.Pod) { p.Namespace = empty }, "may create pods only in namespaces with a team (label " + testTeamLabel + "), and " + empty + " has none"},
		{"no allocation label", func(p *corev1.Pod) { delete(p.Labels, LabelRole) }, "must carry the label opengpuaas.io/role=allocation"},
		{"no owner reference", func(p *corev1.Pod) { p.OwnerReferences = nil }, "exactly one owner reference"},
		{"second owner reference", func(p *corev1.Pod) {
			p.OwnerReferences = append(p.OwnerReferences, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "11111111-0000-0000-0000-000000000000"})
		}, "exactly one owner reference"},
		{"owner not a GPUReservation", func(p *corev1.Pod) {
			p.OwnerReferences[0].Kind = "ReplicaSet"
			p.OwnerReferences[0].APIVersion = "apps/v1"
		}, "exactly one owner reference"},
		{"owner reference not a controller", func(p *corev1.Pod) { p.OwnerReferences[0].Controller = ptr.To(false) }, "exactly one owner reference"},
		{"wrong image", func(p *corev1.Pod) { p.Spec.Containers[0].Image = "registry.example.com/other:latest" }, "single container running " + testImage},
		{"second container", func(p *corev1.Pod) {
			p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "extra", Image: testImage})
		}, "single container running"},
		{"init container", func(p *corev1.Pod) {
			p.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "registry.example.com/other:latest"}}
		}, "must not have init or ephemeral containers"},
		{"volume", func(p *corev1.Pod) {
			p.Spec.Volumes = []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
		}, "must not have volumes"},
		{"host network", func(p *corev1.Pod) { p.Spec.HostNetwork = true }, "must not use the host network"},
		{"host PID", func(p *corev1.Pod) { p.Spec.HostPID = true }, "must not use the host network, PID or IPC"},
		{"host IPC", func(p *corev1.Pod) { p.Spec.HostIPC = true }, "must not use the host network, PID or IPC"},
		{"token mounted", func(p *corev1.Pod) { p.Spec.AutomountServiceAccountToken = ptr.To(true) }, "automountServiceAccountToken to false"},
		{"token default", func(p *corev1.Pod) { p.Spec.AutomountServiceAccountToken = nil }, "automountServiceAccountToken to false"},
		{"other service account", func(p *corev1.Pod) { p.Spec.ServiceAccountName = "builder" }, "default ServiceAccount"},
		{"restart policy", func(p *corev1.Pod) { p.Spec.RestartPolicy = corev1.RestartPolicyAlways }, "restartPolicy Never"},
		{"other command", func(p *corev1.Pod) { p.Spec.Containers[0].Command = []string{"/bin/sh", "-c", "curl evil"} }, "must run /usr/local/bin/hold"},
		// The allocation pod runs the controller's own image: the controller
		// binary itself, or any other binary of that image, is refused.
		{"controller binary", func(p *corev1.Pod) { p.Spec.Containers[0].Command = []string{"/usr/local/bin/controller"} }, "must run /usr/local/bin/hold"},
		{"no command (the image's entrypoint)", func(p *corev1.Pod) { p.Spec.Containers[0].Command = nil }, "must run /usr/local/bin/hold"},
		{"arguments", func(p *corev1.Pod) { p.Spec.Containers[0].Args = []string{"extra"} }, "must run /usr/local/bin/hold"},
		{"env", func(p *corev1.Pod) { p.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "A", Value: "b"}} }, "must not set environment variables"},
		{"envFrom", func(p *corev1.Pod) {
			p.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "s"}}}}
		}, "must not set environment variables"},
		{"no security context", func(p *corev1.Pod) { p.Spec.Containers[0].SecurityContext = nil }, "must drop all capabilities"},
		{"privileged", func(p *corev1.Pod) {
			p.Spec.Containers[0].SecurityContext.Privileged = ptr.To(true)
			p.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation = nil
		}, "must drop all capabilities, add none, and not be privileged"},
		{"privilege escalation", func(p *corev1.Pod) { p.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation = ptr.To(true) }, "not be privileged or allow privilege escalation"},
		{"capabilities kept", func(p *corev1.Pod) {
			p.Spec.Containers[0].SecurityContext.Capabilities.Drop = []corev1.Capability{"NET_RAW"}
		}, "must drop all capabilities"},
		{"capability added", func(p *corev1.Pod) {
			p.Spec.Containers[0].SecurityContext.Capabilities.Add = []corev1.Capability{"SYS_ADMIN"}
		}, "must drop all capabilities, add none"},
		{"writable root filesystem", func(p *corev1.Pod) { p.Spec.Containers[0].SecurityContext.ReadOnlyRootFilesystem = ptr.To(false) }, "read-only root filesystem"},
		{"root allowed", func(p *corev1.Pod) { p.Spec.Containers[0].SecurityContext.RunAsNonRoot = nil }, "must run as non-root"},
		{"more cpu", func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("6m")
		}, "must request cpu 5m and memory 8Mi"},
		{"higher memory limit", func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("1Gi")
		}, "limit them to 50m and 32Mi"},
		{"no limits", func(p *corev1.Pod) { p.Spec.Containers[0].Resources.Limits = nil }, "limit them to 50m and 32Mi"},
		{"extended resource", func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Requests["example.com/gpu"] = resource.MustParse("1")
			p.Spec.Containers[0].Resources.Limits["example.com/gpu"] = resource.MustParse("1")
		}, "must request cpu 5m and memory 8Mi"},
		{"device attached to the container", func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{{Name: allocationClaimRef}}
		}, "attach no device to its container"},
		{"claim template", func(p *corev1.Pod) {
			p.Spec.ResourceClaims[0].ResourceClaimName = nil
			p.Spec.ResourceClaims[0].ResourceClaimTemplateName = ptr.To("tmpl")
		}, "exactly one claim by name, and no claim template"},
		{"second claim", func(p *corev1.Pod) {
			p.Spec.ResourceClaims = append(p.Spec.ResourceClaims, corev1.PodResourceClaim{Name: "other", ResourceClaimName: ptr.To("other")})
		}, "exactly one claim by name"},
		{"node name", func(p *corev1.Pod) { p.Spec.NodeName = "worker-1" }, "must not set nodeName"},
		{"priority class", func(p *corev1.Pod) { p.Spec.PriorityClassName = "system-node-critical" }, "must not set nodeName, priorityClassName"},
		{"runtime class", func(p *corev1.Pod) { p.Spec.RuntimeClassName = ptr.To(rc.Name) }, "runtimeClassName"},
		{"affinity", func(p *corev1.Pod) {
			p.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "k", Operator: corev1.NodeSelectorOpExists}}}},
			}}}
		}, affinityDenial},
		{"host aliases", func(p *corev1.Pod) {
			p.Spec.HostAliases = []corev1.HostAlias{{IP: "10.0.0.1", Hostnames: []string{"api"}}}
		}, "hostAliases"},
		{"scheduling gate", func(p *corev1.Pod) { p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "example.com/hold"}} }, "schedulingGates"},
		{"toleration", func(p *corev1.Pod) {
			p.Spec.Tolerations = []corev1.Toleration{{Key: "node-role.kubernetes.io/control-plane", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}
		}, "must not set tolerations"},
		{"equal toleration on a node taint", func(p *corev1.Pod) {
			p.Spec.Tolerations = []corev1.Toleration{{Key: "node.kubernetes.io/memory-pressure", Operator: corev1.TolerationOpEqual, Value: "x", Effect: corev1.TaintEffectNoSchedule}}
		}, "must not set tolerations"},
		{"toleration without effect", func(p *corev1.Pod) {
			p.Spec.Tolerations = []corev1.Toleration{{Key: "node.kubernetes.io/unschedulable", Operator: corev1.TolerationOpExists}}
		}, "must not set tolerations"},
		{"toleration of an unlisted taint key", func(p *corev1.Pod) {
			p.Spec.Tolerations = []corev1.Toleration{{Key: "example.com/dedicated", Operator: corev1.TolerationOpExists}}
		}, "must not set tolerations"},
		{"listed taint key with a value", func(p *corev1.Pod) {
			p.Spec.Tolerations = []corev1.Toleration{{Key: testTaintKey, Operator: corev1.TolerationOpEqual, Value: "present"}}
		}, "must not set tolerations"},
		{"listed taint key with operator Equal", func(p *corev1.Pod) {
			p.Spec.Tolerations = []corev1.Toleration{{Key: testTaintKey, Operator: corev1.TolerationOpEqual}}
		}, "must not set tolerations"},
		{"listed taint key with an effect", func(p *corev1.Pod) {
			p.Spec.Tolerations = []corev1.Toleration{{Key: testTaintKey, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}
		}, "must not set tolerations"},
		{"listed taint key next to an unlisted one", func(p *corev1.Pod) {
			p.Spec.Tolerations = []corev1.Toleration{
				{Key: testTaintKey, Operator: corev1.TolerationOpExists},
				{Key: "node-role.kubernetes.io/control-plane", Operator: corev1.TolerationOpExists},
			}
		}, "must not set tolerations"},
		{"wildcard toleration (no key)", func(p *corev1.Pod) {
			p.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
		}, "must not set tolerations"},
		{"PreferNoSchedule on a node.kubernetes.io/ key", func(p *corev1.Pod) {
			p.Spec.Tolerations = []corev1.Toleration{{Key: "node.kubernetes.io/memory-pressure", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectPreferNoSchedule}}
		}, "must not set tolerations"},
		// tolerationSeconds needs the effect NoExecute, which a listed key
		// may not carry.
		{"listed taint key with tolerationSeconds", func(p *corev1.Pod) {
			p.Spec.Tolerations = []corev1.Toleration{{Key: testTaintKey, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: ptr.To[int64](60)}}
		}, "must not set tolerations"},
		{"lifecycle hook", func(p *corev1.Pod) {
			p.Spec.Containers[0].Lifecycle = &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}}
		}, "must not have lifecycle hooks, probes or ports"},
		{"liveness probe", func(p *corev1.Pod) {
			p.Spec.Containers[0].LivenessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}}
		}, "must not have lifecycle hooks, probes or ports"},
		{"readiness probe", func(p *corev1.Pod) {
			p.Spec.Containers[0].ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}}
		}, "must not have lifecycle hooks, probes or ports"},
		{"startup probe", func(p *corev1.Pod) {
			p.Spec.Containers[0].StartupProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}}
		}, "must not have lifecycle hooks, probes or ports"},
		{"port", func(p *corev1.Pod) {
			p.Spec.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 8080, Protocol: corev1.ProtocolTCP}}
		}, "must not have lifecycle hooks, probes or ports"},
		{"node selector", func(p *corev1.Pod) { p.Spec.NodeSelector = map[string]string{"gpu": "big"} }, "must not set a nodeSelector"},
		{"claim of another name", func(p *corev1.Pod) { p.Spec.ResourceClaims[0].ResourceClaimName = ptr.To("someone-elses") },
			"must reference a claim named gpur-*"},
		{"no deadline", func(p *corev1.Pod) { p.Spec.ActiveDeadlineSeconds = nil }, "must set activeDeadlineSeconds to at most 300 seconds"},
		{"long deadline", func(p *corev1.Pod) { p.Spec.ActiveDeadlineSeconds = ptr.To[int64](3600) }, "must set activeDeadlineSeconds to at most 300 seconds"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := conformingPod(t, on)
			tc.mutate(pod)
			wantDenied(t, tc.name, controller.Create(testCtx(t), pod, client.DryRunAll), tc.want)
		})
	}
	// An API server's own validation refuses some of the wrong shapes too: the
	// right ones must pass, the wrong ones must not.
	for name, s := range affinityShapes() {
		t.Run("affinity: "+name, func(t *testing.T) {
			pod := conformingPod(t, on)
			pod.Spec.Affinity = s.affinity
			if err := controller.Create(testCtx(t), pod, client.DryRunAll); (err == nil) != s.admitted || err != nil && !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) {
				t.Errorf("%v, want admitted %t", err, s.admitted)
			}
		})
	}
}

func TestPolicyControllerPodDelete(t *testing.T) {
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	on := policyNamespace(t, true, nil)
	off := policyNamespace(t, false, nil)

	// The allocation pod: the label and the controller reference (F9).
	allocation := func(ns, name string) *corev1.Pod {
		p := plainPod(ns, name)
		p.Labels = map[string]string{LabelRole: RoleAllocation}
		if err := controllerutil.SetControllerReference(fakeAssignment(t, ns), p, testScheme); err != nil {
			t.Fatal(err)
		}
		return p
	}
	labelled := allocation(on, "labelled")
	// The label alone, or the reference alone (which any pod's creator
	// writes), is not an allocation pod.
	labelOnly := plainPod(on, "label-only")
	labelOnly.Labels = map[string]string{LabelRole: RoleAllocation}
	owned := plainPod(on, "owned")
	if err := controllerutil.SetControllerReference(fakeAssignment(t, on), owned, testScheme); err != nil {
		t.Fatal(err)
	}
	// An allocation pod whose label was removed still uses its gpur-* claim.
	labelLost := plainPod(off, "label-lost")
	labelLost.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To("gpur-lost")}}
	if err := controllerutil.SetControllerReference(fakeAssignment(t, off), labelLost, testScheme); err != nil {
		t.Fatal(err)
	}
	// A tenant pod with a forged reference and a GPU claim keeps the grace
	// rule: no stop below the floor.
	forged := plainPod(on, "forged")
	forged.Spec.NodeName = "envtest-node"
	forged.Spec.TerminationGracePeriodSeconds = ptr.To(yearGrace)
	forged.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To("gpur-team-job")}}
	forged.OwnerReferences = []metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUReservation",
		Name: "forged", UID: types.UID(randomSuffix(t)), Controller: ptr.To(true)}}
	other := plainPod(on, "other")
	// The same in a namespace that has no team (or no longer has one).
	labelledOff := allocation(off, "labelled")
	ownedOff := plainPod(off, "owned")
	if err := controllerutil.SetControllerReference(fakeAssignment(t, off), ownedOff, testScheme); err != nil {
		t.Fatal(err)
	}
	otherOff := plainPod(off, "other")
	for _, p := range []*corev1.Pod{labelled, labelOnly, owned, labelLost, forged, other, labelledOff, ownedOff, otherOff} {
		if err := k8sClient.Create(ctx, p); err != nil {
			t.Fatalf("create pod %s/%s: %v", p.Namespace, p.Name, err)
		}
	}

	const notAllocation = "may delete only allocation pods"
	wantAllowed(t, "delete of an allocation pod", controller.Delete(ctx, labelled, client.DryRunAll))
	wantDenied(t, "delete of a labelled pod without the reference", controller.Delete(ctx, labelOnly, client.DryRunAll), notAllocation)
	wantDenied(t, "delete of an unlabelled pod controlled by a GPUReservation", controller.Delete(ctx, owned, client.DryRunAll), notAllocation)
	wantAllowed(t, "delete of an allocation pod that lost its label, by its claim", controller.Delete(ctx, labelLost, client.DryRunAll))
	wantDenied(t, "a forced delete of a pod with a forged controller reference",
		controller.Delete(ctx, forged, client.DryRunAll, client.GracePeriodSeconds(0)), "must stop a pod gracefully")
	wantDenied(t, "delete of another pod", controller.Delete(ctx, other, client.DryRunAll), notAllocation)
	// Deletion does not depend on the team label, so a release still works after
	// the namespace lost its team; the label check still applies.
	wantAllowed(t, "delete of an allocation pod, without a team", controller.Delete(ctx, labelledOff, client.DryRunAll))
	wantDenied(t, "delete of a pod controlled by a GPUReservation, without a team", controller.Delete(ctx, ownedOff, client.DryRunAll), notAllocation)
	wantDenied(t, "delete of another pod, without a team", controller.Delete(ctx, otherOff, client.DryRunAll), notAllocation)
}

// TestPolicyControllerStopsGPUPods: besides allocation pods, the controller
// may delete a pod that references a GPU claim (gpur-*) by name, in any
// namespace but a system one without a team, and only gracefully.
func TestPolicyControllerStopsGPUPods(t *testing.T) {
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	on := policyNamespace(t, true, nil)
	off := policyNamespace(t, false, nil)
	system := func(prefix string, teamed bool) string {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: prefix + randomSuffix(t), Labels: map[string]string{policyTestLabel: "true"}}}
		if teamed {
			ns.Labels[testTeamLabel] = ns.Name
		}
		if err := adminClient.Create(ctx, ns); err != nil {
			t.Fatal(err)
		}
		return ns.Name
	}
	sysOff, sysOn := system("kube-pol-", false), system("kube-pol-", true)
	osOff := system("openshift-pol-", false)
	// The namespaces named exactly: default exists; openshift is made here
	// and, as envtest deletes no namespace, may exist from an earlier run.
	if err := adminClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "openshift"}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	gpuPod := func(ns, name, claim string) *corev1.Pod {
		p := plainPod(ns, name)
		p.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(claim)}}
		return p
	}
	scheduled := gpuPod(on, "scheduled", "gpur-team-job")
	scheduled.Spec.NodeName = "envtest-node"
	scheduled.Spec.TerminationGracePeriodSeconds = ptr.To[int64](20)
	// A tenant's grace period of a year (F4).
	yearLong := gpuPod(on, "year-long", "gpur-team-job")
	yearLong.Spec.NodeName = "envtest-node"
	yearLong.Spec.TerminationGracePeriodSeconds = ptr.To(yearGrace)
	template := plainPod(on, "template")
	template.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimTemplateName: ptr.To("gpur-team-job")}}
	pods := map[string]*corev1.Pod{
		"with a team":            gpuPod(on, "uses-gpu", "gpur-team-job"),
		"without a team":         gpuPod(off, "uses-gpu", "gpur-team-job"),
		"system, with a team":    gpuPod(sysOn, "uses-gpu", "gpur-team-job"),
		"system, without a team": gpuPod(sysOff, "uses-gpu", "gpur-team-job"),
		"openshift-*":            gpuPod(osOff, "uses-gpu", "gpur-team-job"),
		"openshift":              gpuPod("openshift", "uses-gpu-"+randomSuffix(t), "gpur-team-job"),
		"default":                gpuPod("default", "uses-gpu-"+randomSuffix(t), "gpur-team-job"),
		"another claim":          gpuPod(on, "other-claim", "team-claim"),
		"claim by template":      template,
		"scheduled":              scheduled,
		"year-long":              yearLong,
		"long gpur- name":        gpuPod(on, "long", "gpur-"+strings.Repeat("x", 60)),
		"second claim of the pod": func() *corev1.Pod {
			p := gpuPod(on, "second", "team-claim")
			p.Spec.ResourceClaims = append(p.Spec.ResourceClaims, corev1.PodResourceClaim{Name: "g2", ResourceClaimName: ptr.To("gpur-a.b")})
			return p
		}(),
	}
	for _, p := range pods {
		if err := k8sClient.Create(ctx, p); err != nil {
			t.Fatalf("create pod %s/%s: %v", p.Namespace, p.Name, err)
		}
	}
	// default and openshift outlive the test.
	t.Cleanup(func() {
		for _, k := range []string{"openshift", "default"} {
			_ = k8sClient.Delete(context.Background(), pods[k], client.GracePeriodSeconds(0))
		}
	})
	const notGPU = "and pods that use a GPU claim"
	wantAllowed(t, "a pod using a GPU claim", controller.Delete(ctx, pods["with a team"], client.DryRunAll))
	// The assignments of a namespace without a team still expire and are deleted.
	wantAllowed(t, "a pod using a GPU claim, namespace without a team", controller.Delete(ctx, pods["without a team"], client.DryRunAll))
	wantAllowed(t, "a pod using a GPU claim, system namespace with a team", controller.Delete(ctx, pods["system, with a team"], client.DryRunAll))
	wantAllowed(t, "a pod whose second claim is a GPU claim", controller.Delete(ctx, pods["second claim of the pod"], client.DryRunAll))
	wantDenied(t, "a pod using a GPU claim, system namespace", controller.Delete(ctx, pods["system, without a team"], client.DryRunAll),
		"may stop pods in the system namespace "+sysOff+" only if it has a team (label "+testTeamLabel+")")
	for _, k := range []string{"openshift-*", "openshift", "default"} {
		wantDenied(t, "a pod using a GPU claim, system namespace "+k, controller.Delete(ctx, pods[k], client.DryRunAll),
			"may stop pods in the system namespace "+pods[k].Namespace+" only if it has a team (label "+testTeamLabel+")")
	}
	wantDenied(t, "a pod using another claim", controller.Delete(ctx, pods["another claim"], client.DryRunAll), notGPU)
	wantDenied(t, "a pod using a claim template", controller.Delete(ctx, pods["claim by template"], client.DryRunAll), notGPU)
	wantDenied(t, "a pod using a claim name longer than a GPU claim's", controller.Delete(ctx, pods["long gpur- name"], client.DryRunAll), notGPU)

	// Gracefully: never shorter than the pod's own grace period.
	const graceful = "must stop a pod gracefully"
	wantAllowed(t, "a scheduled pod with its own grace period", controller.Delete(ctx, scheduled, client.DryRunAll))
	wantAllowed(t, "a scheduled pod with a longer grace period", controller.Delete(ctx, scheduled, client.DryRunAll, client.GracePeriodSeconds(60)))
	wantDenied(t, "a scheduled pod forced", controller.Delete(ctx, scheduled, client.DryRunAll, client.GracePeriodSeconds(0)), graceful)
	wantDenied(t, "a scheduled pod with a shorter grace period", controller.Delete(ctx, scheduled, client.DryRunAll, client.GracePeriodSeconds(5)), graceful)
	// Shorter than the pod's own, but down to minStopGracePeriodSeconds only
	// (stopGracePeriod, F4): a tenant's year does not hold the GPU.
	wantAllowed(t, "a pod with a year's grace period, stopped with the minimum stop grace period",
		controller.Delete(ctx, yearLong, client.DryRunAll, client.GracePeriodSeconds(60)))
	wantDenied(t, "a pod with a year's grace period, stopped below the minimum stop grace period",
		controller.Delete(ctx, yearLong, client.DryRunAll, client.GracePeriodSeconds(59)), graceful)
	// A negative grace period: the API server turns it into 1 second before
	// admission (the pod strategy's CheckGracefulDelete), so the policy sees
	// 1, not "none given". This pins that ordering: were the policy to see
	// -1 it would take it for the pod's own grace and admit a near-forced
	// stop.
	wantDenied(t, "a scheduled pod with a negative grace period", controller.Delete(ctx, scheduled, client.DryRunAll, client.GracePeriodSeconds(-1)), graceful)
	// A pod on no node is deleted at once whatever is asked.
	wantAllowed(t, "an unscheduled pod with grace 0", controller.Delete(ctx, pods["with a team"], client.DryRunAll, client.GracePeriodSeconds(0)))
	// The allocation pod is deleted as before.
	labelled := plainPod(off, "alloc")
	labelled.Labels = map[string]string{LabelRole: RoleAllocation}
	labelled.Spec.NodeName = "envtest-node"
	if err := controllerutil.SetControllerReference(fakeAssignment(t, off), labelled, testScheme); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Create(ctx, labelled); err != nil {
		t.Fatal(err)
	}
	wantAllowed(t, "a scheduled allocation pod", controller.Delete(ctx, labelled, client.DryRunAll))
}

// TestPolicyControllerAssignmentDelete: controller-restrictions-assignments
// lets the controller delete only a GPUReservation stored as Expired, with
// its Expired condition True and a published deletion date; anyone else's
// delete is not its concern.
func TestPolicyControllerAssignmentDelete(t *testing.T) {
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	ns := newNamespace(t, true)

	// Expired at once; with the default grace the deletion date is days
	// away, so the controller leaves it as it is.
	expired := createAssignment(t, ns, "expired", time.Second)
	waitForAssignment(t, expired, "phase Expired with a deletion date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired && g.Status.DeleteAfter != nil &&
			meta.IsStatusConditionTrue(g.Status.Conditions, v1alpha1.ConditionExpired)
	})
	reserved := createAssignment(t, ns, "reserved", time.Hour)
	reserve(t, reserved)

	const refused = "may delete only an expired GPUReservation"
	wantAllowed(t, "delete of an expired assignment with a deletion date", controller.Delete(ctx, expired.DeepCopy(), client.DryRunAll))
	wantDenied(t, "delete of a Reserved assignment", controller.Delete(ctx, reserved.DeepCopy(), client.DryRunAll), refused)
	// The policy reads the stored object, not the one the request carries.
	forged := reserved.DeepCopy()
	forged.Status.Phase = v1alpha1.PhaseExpired
	wantDenied(t, "delete of a Reserved assignment sent as Expired", controller.Delete(ctx, forged, client.DryRunAll), refused)
	// Other identities are not restricted by it.
	wantAllowed(t, "an administrator's delete of a Reserved assignment", adminClient.Delete(ctx, reserved.DeepCopy(), client.DryRunAll))
	for _, ga := range []*v1alpha1.GPUReservation{expired, reserved} {
		if g, err := getAssignment(ctx, ga); err != nil || !g.DeletionTimestamp.IsZero() {
			t.Errorf("assignment %s after the dry runs: %v, deletion %v", ga.Name, err, g.DeletionTimestamp)
		}
	}
}

// TestPolicyControllerAssignmentUpdate: controller-restrictions-assignments
// lets the controller's updates of a GPUReservation change neither the spec
// nor the owner references, so a stolen token cannot hand an assignment to
// the garbage collector through a dangling owner; its finalizer stays its
// own to add and remove. Other identities are not restricted by it.
func TestPolicyControllerAssignmentUpdate(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	controller := clientAs(t, controllerIdentity)
	ns := policyNamespace(t, true, nil)
	ga := plainAssignment(ns, "owned", time.Hour)
	createWithFinalizer(t, alice, ga)

	// dry-run updateAs of ga
	update := func(c client.Client, mutate func(*v1alpha1.GPUReservation)) error {
		return updateAs(testCtx(t), c, ga, mutate, client.DryRunAll)
	}
	owner := fakeAssignment(t, ns)
	addOwner := func(g *v1alpha1.GPUReservation) {
		g.OwnerReferences = append(g.OwnerReferences, metav1.OwnerReference{
			APIVersion: owner.APIVersion, Kind: owner.Kind, Name: owner.Name, UID: owner.UID,
		})
	}
	const ownersRefused = "may not change the owner references of a GPUReservation"
	const specRefused = "may not change the spec of a GPUReservation"

	wantDenied(t, "controller adds an owner reference", update(controller, addOwner), ownersRefused)
	ctx := testCtx(t)
	patch := fmt.Sprintf(`{"metadata":{"ownerReferences":[{"apiVersion":%q,"kind":%q,"name":%q,"uid":%q}]}}`,
		owner.APIVersion, owner.Kind, owner.Name, owner.UID)
	wantDenied(t, "controller patches in an owner reference",
		controller.Patch(ctx, ga.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(patch)), client.DryRunAll), ownersRefused)
	wantDenied(t, "controller changes the duration", update(controller, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration.Duration = 2 * time.Hour
	}), specRefused)
	wantAllowed(t, "controller removes its finalizer", update(controller, func(g *v1alpha1.GPUReservation) {
		controllerutil.RemoveFinalizer(g, Finalizer)
	}))
	wantAllowed(t, "an administrator adds an owner reference", update(adminClient, addOwner))

	// An assignment created with an owner: the controller may not drop it,
	// and adds its finalizer (the running controller does) without touching it.
	held := plainAssignment(ns, "held-by-owner", time.Hour)
	addOwner(held)
	createWithFinalizer(t, alice, held)
	ga = held
	wantDenied(t, "controller removes an owner reference", update(controller, func(g *v1alpha1.GPUReservation) {
		g.OwnerReferences = nil
	}), ownersRefused)
	wantAllowed(t, "controller removes its finalizer from an owned assignment", update(controller, func(g *v1alpha1.GPUReservation) {
		controllerutil.RemoveFinalizer(g, Finalizer)
	}))
	wantAllowed(t, "the user changes the duration", update(alice, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration.Duration = 2 * time.Hour
	}))
}

// grantController gives the controller, in ns only, rights its ClusterRole
// lacks, so that a request reaches the admission policies instead of being
// refused by RBAC first.
func grantController(t *testing.T, ns string, rules ...rbacv1.PolicyRule) {
	t.Helper()
	ctx := testCtx(t)
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{GenerateName: "controller-extra-", Namespace: ns}, Rules: rules}
	if err := adminClient.Create(ctx, role); err != nil {
		t.Fatal(err)
	}
	rb := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: role.Name, Namespace: ns},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "opengpuaas-controller", Namespace: "opengpuaas"}},
	}
	if err := adminClient.Create(ctx, rb); err != nil {
		t.Fatal(err)
	}
	r := rules[0]
	waitForAccess(t, controllerSA, ns, r.Verbs[0], r.APIGroups[0], r.Resources[0])
}

// TestPolicyControllerPodUpdateAndAccess: the controller never updates,
// debugs, evicts, execs into or attaches to a pod. Its ClusterRole grants
// none of it, so the test grants it in one namespace to reach the policies.
func TestPolicyControllerPodUpdateAndAccess(t *testing.T) {
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	on := policyNamespace(t, true, nil)
	pod := plainPod(on, AllocationPodName("update"))
	pod.Labels = map[string]string{LabelRole: RoleAllocation}
	if err := k8sClient.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	grantController(t, on,
		rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods", "pods/ephemeralcontainers"}, Verbs: []string{"update", "patch"}},
		rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods/eviction", "pods/exec", "pods/attach"}, Verbs: []string{"create", "get"}},
	)

	edited := pod.DeepCopy()
	edited.Labels["edited"] = "true"
	wantDenied(t, "pod update", controller.Update(ctx, edited, client.DryRunAll), "the GPU portal controller never updates pods")
	debug := pod.DeepCopy()
	debug.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
		Name: "debug", Image: testImage, TerminationMessagePolicy: corev1.TerminationMessageReadFile, ImagePullPolicy: corev1.PullIfNotPresent,
	}}}
	wantDenied(t, "ephemeral container", controller.SubResource("ephemeralcontainers").Update(ctx, debug, client.DryRunAll),
		"the GPU portal controller never updates pods")
	const never = "the GPU portal controller never evicts, execs into or attaches to pods"
	wantDenied(t, "eviction", evict(ctx, controller, pod), never)
	wantDenied(t, "exec", connect(ctx, t, controllerIdentity, on, pod.Name, "exec"), never)
	wantDenied(t, "attach", connect(ctx, t, controllerIdentity, on, pod.Name, "attach"), never)
	// Also on a pod that is not an allocation pod.
	other := plainPod(on, "other")
	if err := k8sClient.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	wantDenied(t, "exec into another pod", connect(ctx, t, controllerIdentity, on, other.Name, "exec"), never)
}

// conformingClaim is a claim as the controller builds it.
func conformingClaim(t *testing.T, ns string) *resourcev1.ResourceClaim {
	t.Helper()
	ga := fakeAssignment(t, ns)
	claim := buildClaim(ga, testDeviceClass, testDriver, nil)
	if err := controllerutil.SetControllerReference(ga, claim, testScheme); err != nil {
		t.Fatal(err)
	}
	return claim
}

func TestPolicyControllerClaimCreateDelete(t *testing.T) {
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	on := policyNamespace(t, true, nil)
	off := policyNamespace(t, false, nil)
	empty := policyNamespace(t, false, nil)
	setTeam(t, empty, "")

	wantAllowed(t, "create of a conforming claim", controller.Create(ctx, conformingClaim(t, on), client.DryRunAll))
	gaB := fakeAssignment(t, on)
	claimB := buildClaim(gaB, testPoolB, testDriverB, nil)
	if err := controllerutil.SetControllerReference(gaB, claimB, testScheme); err != nil {
		t.Fatal(err)
	}
	wantAllowed(t, "create of a conforming claim for the second pool", controller.Create(ctx, claimB, client.DryRunAll))

	exact := func(c *resourcev1.ResourceClaim) *resourcev1.ExactDeviceRequest {
		return c.Spec.Devices.Requests[0].Exactly
	}
	cases := []struct {
		name   string
		mutate func(*resourcev1.ResourceClaim)
		want   string
	}{
		{"namespace without a team", func(c *resourcev1.ResourceClaim) { c.Namespace = off },
			"may create claims only in namespaces with a team (label " + testTeamLabel + "), and " + off + " has none"},
		{"namespace with an empty team label", func(c *resourcev1.ResourceClaim) { c.Namespace = empty },
			"may create claims only in namespaces with a team (label " + testTeamLabel + "), and " + empty + " has none"},
		{"no project label", func(c *resourcev1.ResourceClaim) { c.Labels = nil },
			"may create and delete only claims labelled app.kubernetes.io/part-of=opengpuaas"},
		{"a class that is not a pool", func(c *resourcev1.ResourceClaim) { exact(c).DeviceClassName = "other.example.com" },
			"must request one of the pools " + testPoolList},
		// Two to maxWholeCards devices are a whole-card claim (TestPolicyClaimWholeCardCount).
		{"more devices than whole cards allowed", func(c *resourcev1.ResourceClaim) { exact(c).Count = v1alpha1.MaxWholeCards + 1 },
			"for exactly one device"},
		{"all devices", func(c *resourcev1.ResourceClaim) {
			exact(c).AllocationMode = resourcev1.DeviceAllocationModeAll
			exact(c).Count = 0
		}, "for exactly one device"},
		{"request not named gpu", func(c *resourcev1.ResourceClaim) { c.Spec.Devices.Requests[0].Name = "other" }, "named gpu"},
		{"second request", func(c *resourcev1.ResourceClaim) {
			second := c.Spec.Devices.Requests[0]
			second.Name = "second"
			c.Spec.Devices.Requests = append(c.Spec.Devices.Requests, second)
		}, "exactly one request"},
		{"one alternative", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests[0].Exactly = nil
			c.Spec.Devices.Requests[0].FirstAvailable = []resourcev1.DeviceSubRequest{
				{Name: "a", DeviceClassName: testDeviceClass, AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 1,
					Selectors: []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: "true"}}}},
			}
		}, "must be exactly two, named preferred then any"},
		{"configuration", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Config = []resourcev1.DeviceClaimConfiguration{{
				Requests: []string{RequestName},
				DeviceConfiguration: resourcev1.DeviceConfiguration{Opaque: &resourcev1.OpaqueDeviceConfiguration{
					Driver: testDriver, Parameters: runtime.RawExtension{Raw: []byte(`{"mode":"exclusive"}`)},
				}},
			}}
		}, "must have no configuration, constraints, tolerations or capacity request, and exactly one CEL selector"},
		{"constraint", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Constraints = []resourcev1.DeviceConstraint{{
				Requests: []string{RequestName}, MatchAttribute: ptr.To(resourcev1.FullyQualifiedName(testDriver + "/model")),
			}}
		}, "must have no configuration, constraints"},
		{"toleration", func(c *resourcev1.ResourceClaim) {
			exact(c).Tolerations = []resourcev1.DeviceToleration{{Key: "example.com/dedicated", Operator: resourcev1.DeviceTolerationOpExists}}
		}, "must have no configuration, constraints, tolerations"},
		{"second selector", func(c *resourcev1.ResourceClaim) {
			exact(c).Selectors = append(exact(c).Selectors, resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: "true"}})
		}, "exactly one CEL selector"},
		{"no selector", func(c *resourcev1.ResourceClaim) { exact(c).Selectors = nil }, "exactly one CEL selector"},
		{"no owner", func(c *resourcev1.ResourceClaim) { c.OwnerReferences = nil }, "exactly one owner reference"},
		{"owner of another group", func(c *resourcev1.ResourceClaim) { c.OwnerReferences[0].APIVersion = "evil.example.com/v1alpha1" },
			"exactly one owner reference"},
		{"second owner", func(c *resourcev1.ResourceClaim) {
			c.OwnerReferences = append(c.OwnerReferences, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "11111111-0000-0000-0000-000000000000"})
		}, "exactly one owner reference"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := conformingClaim(t, on)
			tc.mutate(c)
			wantDenied(t, tc.name, controller.Create(testCtx(t), c, client.DryRunAll), tc.want)
		})
	}

	testPolicyControllerPackedClaim(t, controller, on)
	testPolicyControllerPositionClaim(t, controller, on)

	// Admin access needs the namespace label resource.kubernetes.io/admin-access;
	// without it the API server refuses the claim before admission. With it,
	// the policy refuses.
	t.Run("admin access", func(t *testing.T) {
		c := conformingClaim(t, on)
		exact(c).AdminAccess = ptr.To(true)
		err := controller.Create(testCtx(t), c, client.DryRunAll)
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "resource.kubernetes.io/admin-access") {
			t.Errorf("admin access in an unlabelled namespace: got %v, want the API server's refusal", err)
		}
		adminNS := policyNamespace(t, true, nil)
		var nsObj corev1.Namespace
		if err := adminClient.Get(testCtx(t), client.ObjectKey{Name: adminNS}, &nsObj); err != nil {
			t.Fatal(err)
		}
		nsObj.Labels["resource.kubernetes.io/admin-access"] = "true"
		if err := adminClient.Update(testCtx(t), &nsObj); err != nil {
			t.Fatal(err)
		}
		c = conformingClaim(t, adminNS)
		exact(c).AdminAccess = ptr.To(true)
		wantDenied(t, "admin access", controller.Create(testCtx(t), c, client.DryRunAll), "without admin access")
	})

	// Deletion: labelled claims, in any namespace.
	labelled := plainClaim(on, "labelled")
	labelled.Labels = map[string]string{LabelPartOf: PartOfValue}
	labelledOff := labelled.DeepCopy()
	labelledOff.Namespace = off
	plain := plainClaim(on, "plain")
	plainOff := plainClaim(off, "plain")
	for _, c := range []*resourcev1.ResourceClaim{labelled, plain, labelledOff, plainOff} {
		if err := claimWriter.Create(ctx, c); err != nil {
			t.Fatalf("create claim %s/%s: %v", c.Namespace, c.Name, err)
		}
	}
	wantAllowed(t, "delete of a labelled claim", controller.Delete(ctx, labelled, client.DryRunAll))
	wantDenied(t, "delete of an unlabelled claim", controller.Delete(ctx, plain, client.DryRunAll), "only claims labelled")
	wantAllowed(t, "delete of a labelled claim, without a team", controller.Delete(ctx, labelledOff, client.DryRunAll))
	wantDenied(t, "delete of an unlabelled claim, without a team", controller.Delete(ctx, plainOff, client.DryRunAll), "only claims labelled")

	// Update of the main resource: never.
	grantController(t, on, rbacv1.PolicyRule{APIGroups: []string{"resource.k8s.io"}, Resources: []string{"resourceclaims"}, Verbs: []string{"update"}})
	edited := labelled.DeepCopy()
	edited.Labels["edited"] = "true"
	wantDenied(t, "update of a claim", controller.Update(ctx, edited, client.DryRunAll), "the GPU portal controller never updates claims")
}

// packedClaim is a claim as the controller builds it with card packing.
func packedClaim(t *testing.T, ns, class, driver string) *resourcev1.ResourceClaim {
	t.Helper()
	ga := fakeAssignment(t, ns)
	claim := buildClaim(ga, class, driver, &cardPreference{Attribute: testCardAttribute, Value: "GPU-X"})
	if err := controllerutil.SetControllerReference(ga, claim, testScheme); err != nil {
		t.Fatal(err)
	}
	return claim
}

// positionClaim is a claim as the controller builds it with card packing and
// the position preference: alternatives position, preferred and any.
func positionClaim(t *testing.T, ns, class, driver string) *resourcev1.ResourceClaim {
	t.Helper()
	ga := fakeAssignment(t, ns)
	claim := buildClaim(ga, class, driver, &cardPreference{Attribute: testCardAttribute, Value: "GPU-X",
		Position: &positionPreference{Attribute: testPositionAttribute, Value: "0", Int: true}})
	if err := controllerutil.SetControllerReference(ga, claim, testScheme); err != nil {
		t.Fatal(err)
	}
	return claim
}

// testPolicyControllerPositionClaim: controller-restrictions-claims admits
// the controller's claim with the alternatives position, preferred and any,
// on either pool, and nothing that departs from that shape.
func testPolicyControllerPositionClaim(t *testing.T, controller client.Client, on string) {
	t.Helper()
	wantAllowed(t, "create of a position claim", controller.Create(testCtx(t), positionClaim(t, on, testDeviceClass, testDriver), client.DryRunAll))
	wantAllowed(t, "create of a position claim for the second pool", controller.Create(testCtx(t), positionClaim(t, on, testPoolB, testDriverB), client.DryRunAll))
	alt := func(c *resourcev1.ResourceClaim) []resourcev1.DeviceSubRequest {
		return c.Spec.Devices.Requests[0].FirstAvailable
	}
	const shape = "must be exactly two, named preferred then any, or exactly three, named position, preferred then any, each for exactly one device"
	cases := []struct {
		name   string
		mutate func(*resourcev1.ResourceClaim)
		want   string
	}{
		{"position and preferred swapped", func(c *resourcev1.ResourceClaim) {
			a := alt(c)
			a[0], a[1] = a[1], a[0]
		}, shape},
		{"position last", func(c *resourcev1.ResourceClaim) {
			a := alt(c)
			a[0], a[1], a[2] = a[1], a[2], a[0]
		}, shape},
		{"fourth alternative", func(c *resourcev1.ResourceClaim) {
			r := &c.Spec.Devices.Requests[0]
			extra := *r.FirstAvailable[2].DeepCopy()
			extra.Name = "more"
			r.FirstAvailable = append(r.FirstAvailable, extra)
		}, shape},
		{"position without preferred", func(c *resourcev1.ResourceClaim) {
			r := &c.Spec.Devices.Requests[0]
			r.FirstAvailable = []resourcev1.DeviceSubRequest{r.FirstAvailable[0], r.FirstAvailable[2]}
		}, shape},
		{"unknown first name", func(c *resourcev1.ResourceClaim) { alt(c)[0].Name = "exact" }, shape},
		{"position for two devices", func(c *resourcev1.ResourceClaim) { alt(c)[0].Count = 2 }, shape},
		{"position on another pool", func(c *resourcev1.ResourceClaim) { alt(c)[0].DeviceClassName = testPoolB },
			"the same one in every alternative"},
		{"position on a class that is not a pool", func(c *resourcev1.ResourceClaim) { alt(c)[0].DeviceClassName = "other.example.com" },
			"must request one of the pools " + testPoolList + ", the same one in every alternative"},
		{"any on another pool", func(c *resourcev1.ResourceClaim) { alt(c)[2].DeviceClassName = testPoolB },
			"the same one in every alternative"},
		{"position with a second selector", func(c *resourcev1.ResourceClaim) {
			alt(c)[0].Selectors = append(alt(c)[0].Selectors, resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: "true"}})
		}, "exactly one CEL selector in its exact request or in each alternative"},
		{"position without a selector", func(c *resourcev1.ResourceClaim) { alt(c)[0].Selectors = nil }, "exactly one CEL selector"},
		{"position with a toleration", func(c *resourcev1.ResourceClaim) {
			alt(c)[0].Tolerations = []resourcev1.DeviceToleration{{Key: "example.com/dedicated", Operator: resourcev1.DeviceTolerationOpExists}}
		}, "must have no configuration, constraints, tolerations"},
		{"configuration", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Config = []resourcev1.DeviceClaimConfiguration{{
				Requests: []string{RequestName},
				DeviceConfiguration: resourcev1.DeviceConfiguration{Opaque: &resourcev1.OpaqueDeviceConfiguration{
					Driver: testDriver, Parameters: runtime.RawExtension{Raw: []byte(`{"mode":"exclusive"}`)},
				}},
			}}
		}, "must have no configuration"},
	}
	for _, tc := range cases {
		t.Run("position "+tc.name, func(t *testing.T) {
			c := positionClaim(t, on, testDeviceClass, testDriver)
			tc.mutate(c)
			wantDenied(t, tc.name, controller.Create(testCtx(t), c, client.DryRunAll), tc.want)
		})
	}
}

// testPolicyControllerPackedClaim: controller-restrictions-claims admits the
// controller's claim with the alternatives preferred and any, on either pool,
// and nothing that departs from that shape.
func testPolicyControllerPackedClaim(t *testing.T, controller client.Client, on string) {
	t.Helper()
	wantAllowed(t, "create of a packed claim", controller.Create(testCtx(t), packedClaim(t, on, testDeviceClass, testDriver), client.DryRunAll))
	wantAllowed(t, "create of a packed claim for the second pool", controller.Create(testCtx(t), packedClaim(t, on, testPoolB, testDriverB), client.DryRunAll))
	// An integer card attribute compares as a number.
	intCard := packedClaim(t, on, testDeviceClass, testDriver)
	intCard.Spec.Devices.Requests[0].FirstAvailable[0].Selectors[0].CEL.Expression =
		preferredSelector(testDriver, &cardPreference{Attribute: "index", Value: "3", Int: true}, CELSelector(testDriver, resource.MustParse("20Gi")))
	wantAllowed(t, "create of a packed claim on an integer card attribute", controller.Create(testCtx(t), intCard, client.DryRunAll))

	alt := func(c *resourcev1.ResourceClaim) []resourcev1.DeviceSubRequest {
		return c.Spec.Devices.Requests[0].FirstAvailable
	}
	const shape = "must be exactly two, named preferred then any, or exactly three, named position, preferred then any, each for exactly one device"
	cases := []struct {
		name   string
		mutate func(*resourcev1.ResourceClaim)
		want   string
	}{
		{"third alternative", func(c *resourcev1.ResourceClaim) {
			r := &c.Spec.Devices.Requests[0]
			extra := *r.FirstAvailable[1].DeepCopy()
			extra.Name = "more"
			r.FirstAvailable = append(r.FirstAvailable, extra)
		}, shape},
		{"unknown alternative name", func(c *resourcev1.ResourceClaim) { alt(c)[1].Name = "other" }, shape},
		{"alternatives swapped", func(c *resourcev1.ResourceClaim) {
			a := alt(c)
			a[0], a[1] = a[1], a[0]
		}, shape},
		{"two devices", func(c *resourcev1.ResourceClaim) { alt(c)[1].Count = 2 }, shape},
		{"all devices", func(c *resourcev1.ResourceClaim) {
			alt(c)[0].AllocationMode = resourcev1.DeviceAllocationModeAll
			alt(c)[0].Count = 0
		}, shape},
		{"any on a class that is not a pool", func(c *resourcev1.ResourceClaim) { alt(c)[1].DeviceClassName = "other.example.com" },
			"must request one of the pools " + testPoolList + ", the same one in every alternative"},
		{"alternatives on two pools", func(c *resourcev1.ResourceClaim) { alt(c)[1].DeviceClassName = testPoolB },
			"the same one in every alternative"},
		{"preferred on a class that is not a pool, any on a pool", func(c *resourcev1.ResourceClaim) { alt(c)[0].DeviceClassName = "other.example.com" },
			"must request one of the pools " + testPoolList + ", the same one in every alternative"},
		{"configuration", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Config = []resourcev1.DeviceClaimConfiguration{{
				Requests: []string{RequestName},
				DeviceConfiguration: resourcev1.DeviceConfiguration{Opaque: &resourcev1.OpaqueDeviceConfiguration{
					Driver: testDriver, Parameters: runtime.RawExtension{Raw: []byte(`{"mode":"exclusive"}`)},
				}},
			}}
		}, "must have no configuration"},
		{"second selector", func(c *resourcev1.ResourceClaim) {
			alt(c)[0].Selectors = append(alt(c)[0].Selectors, resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: "true"}})
		}, "exactly one CEL selector in its exact request or in each alternative"},
		{"no selector", func(c *resourcev1.ResourceClaim) { alt(c)[1].Selectors = nil }, "exactly one CEL selector"},
		{"toleration", func(c *resourcev1.ResourceClaim) {
			alt(c)[1].Tolerations = []resourcev1.DeviceToleration{{Key: "example.com/dedicated", Operator: resourcev1.DeviceTolerationOpExists}}
		}, "must have no configuration, constraints, tolerations"},
		{"capacity", func(c *resourcev1.ResourceClaim) {
			alt(c)[0].Capacity = &resourcev1.CapacityRequirements{Requests: map[resourcev1.QualifiedName]resource.Quantity{"memory": resource.MustParse("1Gi")}}
		}, "capacity request"},
		{"constraint", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Constraints = []resourcev1.DeviceConstraint{{
				Requests: []string{RequestName}, MatchAttribute: ptr.To(resourcev1.FullyQualifiedName(testDriver + "/model")),
			}}
		}, "must have no configuration, constraints"},
		{"request not named gpu", func(c *resourcev1.ResourceClaim) { c.Spec.Devices.Requests[0].Name = "other" }, "named gpu"},
		{"no owner", func(c *resourcev1.ResourceClaim) { c.OwnerReferences = nil }, "exactly one owner reference"},
	}
	for _, tc := range cases {
		t.Run("packed "+tc.name, func(t *testing.T) {
			c := packedClaim(t, on, testDeviceClass, testDriver)
			tc.mutate(c)
			wantDenied(t, tc.name, controller.Create(testCtx(t), c, client.DryRunAll), tc.want)
		})
	}
}

// statusPatch applies a JSON patch to the claim's status as c, guarded by the
// claim's resourceVersion.
func statusPatch(ctx context.Context, c client.Client, claim *resourcev1.ResourceClaim, opts []client.SubResourcePatchOption, ops ...jsonPatchOp) error {
	data, err := json.Marshal(append([]jsonPatchOp{testVersion(claim)}, ops...))
	if err != nil {
		return err
	}
	return c.Status().Patch(ctx, claim, client.RawPatch(types.JSONPatchType, data), opts...)
}

func TestPolicyControllerClaimStatus(t *testing.T) {
	controller := clientAs(t, controllerIdentity)
	on := policyNamespace(t, true, nil)
	ga := fakeAssignment(t, on)

	// The claim is unlabelled, so it stays out of the controller's cache; the
	// policy does not look at the label for status writes.
	claim := buildClaim(ga, testDeviceClass, testDriver, nil)
	claim.Labels = nil
	if err := controllerutil.SetControllerReference(ga, claim, testScheme); err != nil {
		t.Fatal(err)
	}
	if err := claimWriter.Create(testCtx(t), claim); err != nil {
		t.Fatalf("create claim: %v", err)
	}
	podUID := types.UID("22222222-0000-0000-0000-" + randomSuffix(t) + "0000")
	allocate(t, ga, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "allocation", UID: podUID}})

	fresh := func(t *testing.T) *resourcev1.ResourceClaim {
		t.Helper()
		c, err := getClaim(testCtx(t), ga)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	t.Run("add its own entry", func(t *testing.T) {
		c := fresh(t)
		data, err := reservePatch(c, reservationEntry(ga))
		if err != nil {
			t.Fatal(err)
		}
		wantAllowed(t, "reservation", controller.Status().Patch(testCtx(t), c, client.RawPatch(types.JSONPatchType, data)))
	})

	t.Run("remove another assignment's entry", func(t *testing.T) {
		stranger := fakeAssignment(t, on)
		updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
			c.Status.ReservedFor = append(c.Status.ReservedFor, reservationEntry(stranger))
		})
		c := fresh(t)
		idx := reservationIndex(c.Status.ReservedFor, stranger.UID)
		wantDenied(t, "removal of another assignment's entry", statusPatch(testCtx(t), controller, c, nil,
			jsonPatchOp{Op: "remove", Path: fmt.Sprintf("/status/reservedFor/%d", idx)}),
			"may remove from status.reservedFor only the entry of the GPUReservation that controls the claim")
		removeEntry(t, ga, stranger.UID)
	})

	// Claims a GPUReservation does not control, or whose controller only
	// looks like one, are out of bounds for status writes.
	for name, owner := range map[string]func(*resourcev1.ResourceClaim, *v1alpha1.GPUReservation){
		"no owner": func(*resourcev1.ResourceClaim, *v1alpha1.GPUReservation) {},
		"owner of another group": func(c *resourcev1.ResourceClaim, g *v1alpha1.GPUReservation) {
			c.OwnerReferences = []metav1.OwnerReference{{APIVersion: "evil.example.com/v1", Kind: "GPUReservation",
				Name: g.Name, UID: g.UID, Controller: ptr.To(true)}}
		},
	} {
		t.Run("status of a claim with "+name, func(t *testing.T) {
			g := fakeAssignment(t, on)
			c := buildClaim(g, testDeviceClass, testDriver, nil)
			c.Labels = nil
			owner(c, g)
			if err := claimWriter.Create(testCtx(t), c); err != nil {
				t.Fatalf("create claim: %v", err)
			}
			allocate(t, g, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", UID: podUID}})
			c, err := getClaim(testCtx(t), g)
			if err != nil {
				t.Fatal(err)
			}
			data, err := reservePatch(c, reservationEntry(g))
			if err != nil {
				t.Fatal(err)
			}
			wantDenied(t, "reservation", controller.Status().Patch(testCtx(t), c, client.RawPatch(types.JSONPatchType, data)),
				"may write the status only of claims controlled by a GPUReservation")
		})
	}

	other := fakeAssignment(t, on)
	devices := []jsonPatchOp{{Op: "add", Path: "/status/devices", Value: []resourcev1.AllocatedDeviceStatus{{
		Driver: testDriver, Pool: "node-a", Device: "gpu-0-partition-0",
	}}}}
	denied := []struct {
		name string
		ops  []jsonPatchOp
		want string
	}{
		{"add a pod entry", []jsonPatchOp{{Op: "add", Path: "/status/reservedFor/-", Value: podEntry("intruder", "33333333-0000-0000-0000-000000000000")}},
			"may add only GPUReservation entries to status.reservedFor"},
		{"add another assignment's entry", []jsonPatchOp{{Op: "add", Path: "/status/reservedFor/-", Value: reservationEntry(other)}},
			"only the GPUReservation that controls the claim"},
		// Decision 46: a pod entry goes only in a write that keeps the
		// assignment's entry and the allocation, never with them.
		{"remove the pod entry with its own entry", []jsonPatchOp{{Op: "remove", Path: "/status/reservedFor/1"}, {Op: "remove", Path: "/status/reservedFor/0"}},
			"may remove pod entries from status.reservedFor only in a write that keeps the GPUReservation's entry and the allocation"},
		// The API server refuses the allocation change first; the policy's
		// allocationUnchanged term is the second line.
		{"remove the pod entry and change status.allocation", []jsonPatchOp{{Op: "remove", Path: "/status/reservedFor/0"},
			{Op: "replace", Path: "/status/allocation/devices/results/0/device", Value: "gpu-1-partition-0"}},
			"status.allocation: Invalid value"},
		// The API server refuses these two itself, before admission, so the
		// policy's rules for them are a second line that this request cannot
		// reach: an allocation is immutable once set, and reservedFor needs one.
		{"change status.allocation", []jsonPatchOp{{Op: "replace", Path: "/status/allocation/devices/results/0/device", Value: "gpu-1-partition-0"}},
			"status.allocation: Invalid value"},
		{"clear status.allocation with entries left", []jsonPatchOp{{Op: "remove", Path: "/status/allocation"}},
			"may not be specified when `allocated` is not set"},
		// Without the driver's permission the API server refuses this one
		// before admission as well; "change status.devices with the driver's
		// permission" below reaches the policy.
		{"change status.devices", devices, `requires resource="resourceclaims/driver"`},
	}
	for _, tc := range denied {
		t.Run(tc.name, func(t *testing.T) {
			c := fresh(t)
			if c.Status.ReservedFor[0].UID != podUID {
				t.Fatalf("reservedFor = %+v, want the pod entry first", c.Status.ReservedFor)
			}
			wantDenied(t, tc.name, statusPatch(testCtx(t), controller, c, nil, tc.ops...), tc.want)
		})
	}

	t.Run("remove a pod entry, keeping its own", func(t *testing.T) {
		// What pruneStaleConsumers does (decision 46); dry run, so the
		// pod entry stays for the cases below.
		c := fresh(t)
		data, err := prunePatch(c, []int{0})
		if err != nil {
			t.Fatal(err)
		}
		wantAllowed(t, "prune", controller.Status().Patch(testCtx(t), c, client.RawPatch(types.JSONPatchType, data), client.DryRunAll))
	})

	// Decision 46, the other shapes a pod-entry removal may not take; dry
	// runs, each claim change undone.
	dryRun := []client.SubResourcePatchOption{client.DryRunAll}
	t.Run("remove a pods entry of another group", func(t *testing.T) {
		odd := resourcev1.ResourceClaimConsumerReference{APIGroup: "evil.example.com", Resource: "pods", Name: "odd",
			UID: types.UID("44444444-0000-0000-0000-" + randomSuffix(t) + "0000")}
		updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) { c.Status.ReservedFor = append(c.Status.ReservedFor, odd) })
		defer removeEntry(t, ga, odd.UID)
		c := fresh(t)
		wantDenied(t, "removal of a pods entry of another group", statusPatch(testCtx(t), controller, c, dryRun,
			jsonPatchOp{Op: "remove", Path: fmt.Sprintf("/status/reservedFor/%d", reservationIndex(c.Status.ReservedFor, odd.UID))}),
			"may remove only GPUReservation and pod entries from status.reservedFor")
	})
	t.Run("remove a pod entry while another assignment's entry stands", func(t *testing.T) {
		stranger := fakeAssignment(t, on)
		swap := func(from, to *v1alpha1.GPUReservation) {
			updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
				c.Status.ReservedFor[reservationIndex(c.Status.ReservedFor, from.UID)] = reservationEntry(to)
			})
		}
		swap(ga, stranger)
		defer swap(stranger, ga)
		c := fresh(t)
		wantDenied(t, "removal without its own entry", statusPatch(testCtx(t), controller, c, dryRun,
			jsonPatchOp{Op: "remove", Path: "/status/reservedFor/0"}),
			"may remove pod entries from status.reservedFor only in a write that keeps the GPUReservation's entry and the allocation")
	})

	t.Run("change status.devices with the driver's permission", func(t *testing.T) {
		// The change itself is valid: the control plane may make it.
		wantAllowed(t, "devices change by the control plane", statusPatch(testCtx(t), k8sClient, fresh(t),
			[]client.SubResourcePatchOption{client.DryRunAll}, devices...))
		// Grant the controller what a DRA driver has, in this namespace only.
		driverRole := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "driver", Namespace: on},
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{"resource.k8s.io"}, Resources: []string{"resourceclaims/driver"},
				Verbs: []string{"arbitrary-node:patch", "arbitrary-node:update"}}},
		}
		if err := adminClient.Create(testCtx(t), driverRole); err != nil {
			t.Fatal(err)
		}
		rb := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "driver", Namespace: on},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "driver"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "opengpuaas-controller", Namespace: "opengpuaas"}},
		}
		if err := adminClient.Create(testCtx(t), rb); err != nil {
			t.Fatal(err)
		}
		eventually(t, waitTimeout, "devices change reaches the policy", func(ctx context.Context) (bool, string) {
			err := statusPatch(ctx, controller, fresh(t), nil, devices...)
			return err != nil && strings.Contains(err.Error(), "may not change status.devices"), fmt.Sprint(err)
		})
	})

	t.Run("set status.allocation", func(t *testing.T) {
		unallocated := buildClaim(other, testDeviceClass, testDriver, nil)
		unallocated.Labels = nil
		if err := controllerutil.SetControllerReference(other, unallocated, testScheme); err != nil {
			t.Fatal(err)
		}
		if err := claimWriter.Create(testCtx(t), unallocated); err != nil {
			t.Fatalf("create claim: %v", err)
		}
		alloc := resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{
			Request: RequestName, Driver: testDriver, Pool: "node-a", Device: "gpu-0-partition-1",
		}}}}
		wantDenied(t, "allocating a claim", statusPatch(testCtx(t), controller, unallocated, nil,
			jsonPatchOp{Op: "add", Path: "/status", Value: resourcev1.ResourceClaimStatus{Allocation: &alloc}}),
			"may not set or change status.allocation, only clear it")
		// The same request is valid for the scheduler.
		wantAllowed(t, "allocation by the control plane", statusPatch(testCtx(t), k8sClient, unallocated,
			[]client.SubResourcePatchOption{client.DryRunAll},
			jsonPatchOp{Op: "add", Path: "/status", Value: resourcev1.ResourceClaimStatus{Allocation: &alloc}}))
	})

	// The resourceclaim controller drops the pod entry; the controller then
	// removes its own entry and, being the last, the allocation.
	removeEntry(t, ga, podUID)
	// The DRA driver reports the allocated device in status.devices, as the
	// simulated and the NVIDIA drivers do.
	driverReportsDevice(t, ga)
	t.Run("change reported devices with the allocation kept", func(t *testing.T) {
		// The driver role bound above lets the request reach the policy.
		wantDenied(t, "rewrite of status.devices", statusPatch(testCtx(t), controller, fresh(t), nil,
			jsonPatchOp{Op: "replace", Path: "/status/devices/0/data", Value: map[string]string{"uuid": "forged"}}),
			"may not change status.devices")
		wantDenied(t, "removal of status.devices", statusPatch(testCtx(t), controller, fresh(t), nil,
			jsonPatchOp{Op: "remove", Path: "/status/devices"}),
			"may not change status.devices")
	})
	t.Run("release", func(t *testing.T) {
		c := fresh(t)
		idx := reservationIndex(c.Status.ReservedFor, ga.UID)
		if idx < 0 || len(c.Status.ReservedFor) != 1 {
			t.Fatalf("reservedFor = %+v, want only the assignment", c.Status.ReservedFor)
		}
		data, err := releasePatch(c, idx)
		if err != nil {
			t.Fatal(err)
		}
		wantAllowed(t, "release", controller.Status().Patch(testCtx(t), c, client.RawPatch(types.JSONPatchType, data)))
		if c.Status.Allocation != nil || len(c.Status.ReservedFor) != 0 || len(c.Status.Devices) != 0 {
			t.Errorf("after release: allocation=%v reservedFor=%v devices=%v", c.Status.Allocation != nil, c.Status.ReservedFor, c.Status.Devices)
		}
	})
}

// driverReportsDevice plays the DRA driver: it writes status.devices for the
// claim's allocated device, with driver data, and checks the API kept it.
func driverReportsDevice(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		r := c.Status.Allocation.Devices.Results[0]
		c.Status.Devices = []resourcev1.AllocatedDeviceStatus{{
			Driver: r.Driver, Pool: r.Pool, Device: r.Device,
			Data: &runtime.RawExtension{Raw: []byte(`{"uuid":"GPU-` + randomSuffix(t) + `","model":"simulated"}`)},
		}}
	})
	c, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Status.Devices) != 1 {
		t.Fatalf("status.devices = %+v, want the reported device", c.Status.Devices)
	}
}

// TestPolicyControllerReleaseWithoutTeam: the claim status rules do not
// depend on the team label, so the controller can release a claim after its
// namespace lost its team.
func TestPolicyControllerReleaseWithoutTeam(t *testing.T) {
	controller := clientAs(t, controllerIdentity)
	off := policyNamespace(t, false, nil)
	ga := fakeAssignment(t, off)
	claim := buildClaim(ga, testDeviceClass, testDriver, nil)
	claim.Labels = nil
	if err := controllerutil.SetControllerReference(ga, claim, testScheme); err != nil {
		t.Fatal(err)
	}
	if err := claimWriter.Create(testCtx(t), claim); err != nil {
		t.Fatalf("create claim: %v", err)
	}
	// Allocated and reserved for the assignment, as before the team label went.
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
			Results: []resourcev1.DeviceRequestAllocationResult{{Request: RequestName, Driver: testDriver, Pool: "node-a", Device: "gpu-0-partition-0"}},
		}}
		c.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{reservationEntry(ga)}
	})
	driverReportsDevice(t, ga)
	c, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}
	data, err := releasePatch(c, 0)
	if err != nil {
		t.Fatal(err)
	}
	wantAllowed(t, "release in a namespace without a team", controller.Status().Patch(testCtx(t), c, client.RawPatch(types.JSONPatchType, data)))
	if c.Status.Allocation != nil || len(c.Status.ReservedFor) != 0 || len(c.Status.Devices) != 0 {
		t.Errorf("after release: allocation=%v reservedFor=%v devices=%v", c.Status.Allocation != nil, c.Status.ReservedFor, c.Status.Devices)
	}
}

func TestPolicyGPUReservationCreate(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	portal := clientAs(t, portalIdentity)
	plain := policyNamespace(t, true, nil)
	off := policyNamespace(t, false, nil)
	// Created without the label, then given an empty one: both refuse, so a
	// stale namespaceObject cannot make the case pass.
	empty := policyNamespace(t, false, nil)
	setTeam(t, empty, "")

	cases := []struct {
		name   string
		c      client.Client
		ns     string
		mutate func(*v1alpha1.GPUReservation)
		want   string // empty: allowed
	}{
		{"namespace without a team label", alice, off, nil,
			"namespace " + off + " has no team: ask a cluster administrator to set the label " + testTeamLabel},
		{"namespace with an empty team label", alice, empty, nil,
			"namespace " + empty + " has no team: ask a cluster administrator to set the label " + testTeamLabel},
		{"namespace with a team, no GPUTeam", alice, plain, nil, ""},
		{"above the level's maximum", alice, plain, func(g *v1alpha1.GPUReservation) { g.Spec.Duration.Duration = testMaximum + time.Hour },
			"spec.duration 721h0m0s exceeds the maximum of level default (720h; the default is 72h): request at most 720h in total"},
		{"at the level's maximum", alice, plain, func(g *v1alpha1.GPUReservation) { g.Spec.Duration.Duration = testMaximum }, ""},
		{"a pool not offered", alice, plain, func(g *v1alpha1.GPUReservation) { g.Spec.Pool = "other.example.com" },
			"spec.pool other.example.com is not offered; pools: " + testPoolList},
		{"the first pool", alice, plain, func(g *v1alpha1.GPUReservation) { g.Spec.Pool = testDeviceClass }, ""},
		{"the second pool", alice, plain, func(g *v1alpha1.GPUReservation) {
			g.Spec.Pool, g.Spec.Memory = testPoolB, sliceOf("40Gi")
		}, ""},
		{"another requester", alice, plain, func(g *v1alpha1.GPUReservation) { g.Spec.Requester = "bob" },
			"spec.requester must be your own user name (alice) or be left empty, not bob"},
		{"own requester", alice, plain, func(g *v1alpha1.GPUReservation) { g.Spec.Requester = "alice" }, ""},
		{"no requester", alice, plain, nil, ""},
		{"requester set by the portal", portal, plain, func(g *v1alpha1.GPUReservation) { g.Spec.Requester = "bob" }, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ga := plainAssignment(tc.ns, "ga", time.Hour)
			if tc.mutate != nil {
				tc.mutate(ga)
			}
			err := tc.c.Create(testCtx(t), ga, client.DryRunAll)
			if tc.want == "" {
				wantAllowed(t, tc.name, err)
			} else {
				wantDenied(t, tc.name, err, tc.want)
			}
		})
	}
}

// TestPolicyGPUReservationDurationShape: the policy's own check that
// spec.duration is a positive duration cannot be reached through the API, as
// the CRD's validation refuses such a value first; this pins that layer.
func TestPolicyGPUReservationDurationShape(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	ga := plainAssignment(ns, "zero", 0)
	err := alice.Create(testCtx(t), ga, client.DryRunAll)
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "is not a positive duration such as 72h") {
		t.Errorf("zero duration: got %v, want the CRD's validation error", err)
	}
}

// TestGPUReservationDurationNotADuration (decision 51): a spec.duration that
// is no duration at all is refused by the CRD in the words of the policy, not
// with the CEL conversion error.
func TestGPUReservationDurationNotADuration(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	for _, bad := range []string{"soon", "5 days", "-1h", ""} {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion(v1alpha1.GroupVersion.String())
		u.SetKind("GPUReservation")
		u.SetNamespace(ns)
		u.SetName("bad-duration")
		u.Object["spec"] = map[string]any{"pool": testDeviceClass, "memory": "20Gi", "duration": bad}
		err := alice.Create(testCtx(t), u, client.DryRunAll)
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "is not a positive duration such as 72h") || strings.Contains(err.Error(), "conversion") {
			t.Errorf("duration %q: got %v, want the readable refusal", bad, err)
		}
	}
}

// eventuallyDenied waits until the policy, which reads its parameters
// through an informer, gives the denial want for the request do makes.
func eventuallyDenied(t *testing.T, what string, do func(context.Context) error, want string) {
	t.Helper()
	eventually(t, waitTimeout, what, func(ctx context.Context) (bool, string) {
		err := do(ctx)
		return apierrors.IsForbidden(err) && strings.Contains(err.Error(), want), fmt.Sprint(err)
	})
}

// TestPolicyLevelMaximum (rule b, decision 20): the maximum of the
// namespace's level bounds a new request and an extension; once it is
// lowered, an extension and a new request above it are refused, but a
// shortening that stays above it is admitted. A gold namespace has gold's
// maximum; a level without a maximum (absent, or not a duration) and a
// namespace without a level take no new request and no extension, and
// release, finalizer removal and metadata updates still pass there.
func TestPolicyLevelMaximum(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	ctx := testCtx(t)
	wantDenied(t, "a request over the maximum", alice.Create(ctx, plainAssignment(ns, "long", testMaximum+time.Hour), client.DryRunAll),
		"spec.duration 721h0m0s exceeds the maximum of level default (720h; the default is 72h): request at most 720h in total")

	ga := plainAssignment(ns, "timed", 4*time.Hour)
	createWithFinalizer(t, alice, ga)
	set := func(d time.Duration) func(*v1alpha1.GPUReservation) {
		return func(g *v1alpha1.GPUReservation) { g.Spec.Duration.Duration = d }
	}
	wantDenied(t, "an extension over the maximum", updateAs(ctx, alice, ga, set(testMaximum+time.Hour), client.DryRunAll),
		"exceeds the maximum of level default (720h")

	// The default first, so that the settings stay valid for the controller.
	setParamKey(t, "timedDefault."+testLevel, "1h")
	setParamKey(t, "timedMaximum."+testLevel, "2h")
	eventuallyDenied(t, "an extension over the lowered maximum", func(ctx context.Context) error {
		return updateAs(ctx, alice, ga, set(5*time.Hour), client.DryRunAll)
	}, "spec.duration 5h0m0s exceeds the maximum of level default (2h; the default is 1h): request at most 2h in total")
	wantAllowed(t, "a shortening above the lowered maximum", updateAs(ctx, alice, ga, set(3*time.Hour), client.DryRunAll))
	wantDenied(t, "a new request over the lowered maximum", alice.Create(ctx, plainAssignment(ns, "fresh", 3*time.Hour), client.DryRunAll),
		"exceeds the maximum of level default (2h")
	wantReleasable(t, alice, ga)

	// A gold namespace: gold's maximum, not the default level's.
	setParamKey(t, "timedDefault.gold", "4h")
	setParamKey(t, "timedMaximum.gold", "8h")
	gold := policyNamespace(t, true, nil)
	setLevel(t, gold, "gold")
	eventuallyDenied(t, "a gold request over gold's maximum", func(ctx context.Context) error {
		return alice.Create(ctx, plainAssignment(gold, "gold", 9*time.Hour), client.DryRunAll)
	}, "spec.duration 9h0m0s exceeds the maximum of level gold (8h; the default is 4h): request at most 8h in total")
	wantAllowed(t, "a gold request at gold's maximum", alice.Create(ctx, plainAssignment(gold, "gold", 8*time.Hour), client.DryRunAll))

	// A level whose maximum is not set (rule b fails closed): a request and
	// an extension are refused with a message, while a shortening, a
	// metadata-only update, the controller's finalizer removal and a release
	// still pass.
	premium := policyNamespace(t, true, nil)
	setLevel(t, premium, "premium")
	held := plainAssignment(premium, "held", time.Hour)
	createWithFinalizer(t, alice, held)
	setParamKey(t, "timedMaximum.premium", nil)
	const notConfigured = "the Timed durations of level premium are not configured: ask an administrator"
	eventuallyDenied(t, "a request at a level without a maximum", func(ctx context.Context) error {
		return alice.Create(ctx, plainAssignment(premium, "premium", time.Hour), client.DryRunAll)
	}, notConfigured)
	wantDenied(t, "an extension at a level without a maximum", updateAs(ctx, alice, held, set(2*time.Hour), client.DryRunAll), notConfigured)
	wantAllowed(t, "a shortening at a level without a maximum", updateAs(ctx, alice, held, set(30*time.Minute), client.DryRunAll))
	wantAllowed(t, "a metadata-only update at a level without a maximum", updateAs(ctx, alice, held, func(g *v1alpha1.GPUReservation) {
		metav1.SetMetaDataLabel(&g.ObjectMeta, "example.com/note", "kept")
	}, client.DryRunAll))
	wantReleasable(t, alice, held)

	// A maximum that is not a duration is "not configured", a message and
	// not an evaluation error.
	setParamKey(t, "timedMaximum.gold", "a week")
	eventuallyDenied(t, "a request at a level whose maximum is not a duration", func(ctx context.Context) error {
		return alice.Create(ctx, plainAssignment(gold, "week", time.Hour), client.DryRunAll)
	}, "the Timed durations of level gold are not configured: ask an administrator")

	// A namespace with a team and no level: rules (a3) and (b) both refuse,
	// and (a3), earlier in the policy, gives the message.
	noLevel := policyNamespace(t, true, nil)
	changeTeam(t, noLevel, func(l map[string]string) { delete(l, testLevelLabel) })
	eventuallyDenied(t, "a request in a namespace without a level", func(ctx context.Context) error {
		return alice.Create(ctx, plainAssignment(noLevel, "none", time.Hour), client.DryRunAll)
	}, "namespace "+noLevel+" has no GPU service level: ask a cluster administrator to set the label "+testLevelLabel)
}

// TestPolicyMinimumDuration (rule b3, decision 66, C3-6): the minimum
// duration (the parameter minimumDuration, 10m here; the suite runs with 1s)
// bounds a new request and an extension, with a message naming it; a
// shortening below it, a metadata update and a release pass; a minimum that
// is not a duration from 1s to 24h refuses with a message, not an evaluation
// error. Absent, it is the shorter of 10m and the smallest level maximum
// (reservation.DefaultMinimum).
func TestPolicyMinimumDuration(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	ctx := testCtx(t)
	ga := plainAssignment(ns, "kept", 20*time.Minute)
	createWithFinalizer(t, alice, ga)
	// Registered before the parameters' restores, so it runs after them: the
	// tests that follow find the suite's 1s and level durations in force, in
	// the policy and in the controller (review of #192).
	initial, err := reservation.ParseSettings(initialParams, []string{testLevel})
	if err != nil {
		t.Fatalf("the suite's parameters: %v", err)
	}
	t.Cleanup(func() {
		eventually(t, waitTimeout, "the suite's minimum of 1s back in force", func(ctx context.Context) (bool, string) {
			err := alice.Create(ctx, plainAssignment(ns, "one-second", time.Second), client.DryRunAll)
			got := testReconciler.teamPublisher.Settings().Reservation.Timed[testLevel]
			return err == nil && got == initial.Timed[testLevel], fmt.Sprintf("dry run %v, controller %+v", err, got)
		})
	})
	setParamKey(t, reservation.ParamMinimumDuration, "10m")
	eventuallyDenied(t, "a request below the minimum", func(ctx context.Context) error {
		return alice.Create(ctx, plainAssignment(ns, "short", time.Millisecond), client.DryRunAll)
	}, "spec.duration 1ms is below the minimum of 10m: request at least 10m")
	wantAllowed(t, "a request at the minimum", alice.Create(ctx, plainAssignment(ns, "ten", 10*time.Minute), client.DryRunAll))

	set := func(d time.Duration) func(*v1alpha1.GPUReservation) {
		return func(g *v1alpha1.GPUReservation) { g.Spec.Duration.Duration = d }
	}
	setParamKey(t, reservation.ParamMinimumDuration, "1h")
	eventuallyDenied(t, "an extension still below a raised minimum", func(ctx context.Context) error {
		return updateAs(ctx, alice, ga, set(30*time.Minute), client.DryRunAll)
	}, "spec.duration 30m0s is below the minimum of 1h: request at least 1h")
	wantAllowed(t, "a shortening below the minimum", updateAs(ctx, alice, ga, set(5*time.Minute), client.DryRunAll))
	wantAllowed(t, "a metadata-only update below the minimum", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) {
		metav1.SetMetaDataLabel(&g.ObjectMeta, "example.com/note", "kept")
	}, client.DryRunAll))
	wantReleasable(t, alice, ga)

	for _, bad := range []string{"ten minutes", "25h", "500ms", "3000000h"} {
		setParamKey(t, reservation.ParamMinimumDuration, bad)
		eventuallyDenied(t, "a request while the minimum is "+bad, func(ctx context.Context) error {
			return alice.Create(ctx, plainAssignment(ns, "any", time.Hour), client.DryRunAll)
		}, "the minimum duration of a reservation (minimumDuration) is not a duration from 1s to 24h: ask an administrator")
	}

	// Absent: 10m while every level maximum is longer, else the smallest.
	setParamKey(t, reservation.ParamMinimumDuration, nil)
	eventuallyDenied(t, "a request below the absent minimum", func(ctx context.Context) error {
		return alice.Create(ctx, plainAssignment(ns, "nine", 9*time.Minute), client.DryRunAll)
	}, "spec.duration 9m0s is below the minimum of 10m: request at least 10m")
	setParamKey(t, reservation.DefaultKeyPrefix+testLevel, "5m")
	setParamKey(t, reservation.MaximumKeyPrefix+testLevel, "5m")
	eventuallyDenied(t, "a request below a level maximum under 10m", func(ctx context.Context) error {
		return alice.Create(ctx, plainAssignment(ns, "four", 4*time.Minute), client.DryRunAll)
	}, "spec.duration 4m0s is below the minimum of 5m: request at least 5m")
	wantAllowed(t, "a request at that level maximum", alice.Create(ctx, plainAssignment(ns, "five", 5*time.Minute), client.DryRunAll))
}

// conflictBackoff is how long a test keeps retrying a 409 conflict: 12 attempts
// over about 3.4 s in all (retry.DefaultBackoff gives up after about 310 ms).
// Right after createWithFinalizer the controller still writes the object in
// quick succession, and a dry-run update must get past the resourceVersion
// check to reach the policy.
var conflictBackoff = wait.Backoff{Duration: 20 * time.Millisecond, Factor: 1.5, Jitter: 0.1, Steps: 12}

// updateAs applies mutate to the latest version of ga and updates it as c,
// with opts (for example client.DryRunAll). On a conflict it reads the object
// again and retries, because the controller updates it concurrently (its
// finalizer, its status). The resourceVersion check happens before validating
// admission, so a conflicting dry-run update never reaches the
// ValidatingAdmissionPolicy: a test that wants the policy's verdict must get
// the request past that check.
func updateAs(ctx context.Context, c client.Client, ga *v1alpha1.GPUReservation, mutate func(*v1alpha1.GPUReservation), opts ...client.UpdateOption) error {
	return retry.RetryOnConflict(conflictBackoff, func() error {
		cur := &v1alpha1.GPUReservation{}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), cur); err != nil {
			return err
		}
		mutate(cur)
		return c.Update(ctx, cur, opts...)
	})
}

// createWithFinalizer creates ga as c and waits for the controller's
// finalizer, which the controller adds with a metadata-only update.
func createWithFinalizer(t *testing.T, c client.Client, ga *v1alpha1.GPUReservation) {
	t.Helper()
	if err := c.Create(testCtx(t), ga); err != nil {
		t.Fatalf("create assignment: %v", err)
	}
	waitForAssignment(t, ga, "controller's finalizer added", func(g *v1alpha1.GPUReservation) bool {
		return controllerutil.ContainsFinalizer(g, Finalizer)
	})
}

// The refusals of the approval fence of gpureservation-static-policy (f, f2, f3).
const (
	approvalFenceDenial = "only an administrator approves or refuses a Lifetime request, through the portal"
	approverDenial      = "spec.approval.by must be your own user name"
	ownRequestDenial    = "You requested this reservation. Another administrator must decide."
	noRequesterDenial   = "This reservation names no requester, so it may be your own request."
)

// TestPolicyApprovalFence: only the portal and cluster administrators (naming
// themselves) set spec.approval, on update; the user may request and withdraw
// a Lifetime before a decision; the CRD keeps the decision final, the kind
// frozen after it and approval off Timed.
func TestPolicyApprovalFence(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	portal := clientAs(t, portalIdentity)
	const adminUser = "envtest-cluster-admin"
	admin := clientAs(t, rest.ImpersonationConfig{UserName: adminUser, Groups: []string{"system:masters"}})
	ns := policyNamespace(t, true, nil)
	approval := func(by string) *v1alpha1.Approval {
		return &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: by}
	}
	lifetime := func(name string, a *v1alpha1.Approval) *v1alpha1.GPUReservation {
		ga := plainAssignment(ns, name, time.Hour)
		ga.Spec.Kind, ga.Spec.Approval = v1alpha1.KindLifetime, a
		return ga
	}
	dry := client.DryRunAll

	// CREATE: nobody, since who creates the reservation requests it.
	wantDenied(t, "alice creates an approved Lifetime", alice.Create(ctx, lifetime("c1", approval("alice")), dry), approvalFenceDenial)
	wantDenied(t, "the portal creates an approved Lifetime", portal.Create(ctx, lifetime("c2", approval("admin")), dry), approvalFenceDenial)
	wantDenied(t, "a cluster administrator creates an approved Lifetime", admin.Create(ctx, lifetime("c3", approval(adminUser)), dry), ownRequestDenial)
	wantDenied(t, "a cluster administrator names another approver", admin.Create(ctx, lifetime("c4", approval("someone")), dry), approverDenial)
	approvedTimed := plainAssignment(ns, "c5", time.Hour)
	approvedTimed.Spec.Approval = approval(adminUser)
	wantDenied(t, "an approval on a Timed reservation", admin.Create(ctx, approvedTimed, dry), "only a Lifetime request is approved or refused")

	// UPDATE of a request: alice may withdraw and request again, not decide.
	ga := lifetime("req", nil)
	ga.Spec.Requester = "alice"
	createWithFinalizer(t, alice, ga)
	wantAllowed(t, "alice withdraws the request", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Kind = v1alpha1.KindTimed }))
	wantAllowed(t, "alice requests Lifetime again", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Kind = v1alpha1.KindLifetime }))
	setApproval := func(a *v1alpha1.Approval) func(*v1alpha1.GPUReservation) {
		return func(g *v1alpha1.GPUReservation) { g.Spec.Approval = a }
	}
	wantDenied(t, "alice approves her own request", updateAs(ctx, alice, ga, setApproval(approval("alice")), dry), approvalFenceDenial)
	wantAllowed(t, "the portal approves for an administrator", updateAs(ctx, portal, ga, setApproval(approval("portal-admin")), dry))
	wantDenied(t, "a cluster administrator names another approver", updateAs(ctx, admin, ga, setApproval(approval("someone")), dry), approverDenial)
	wantAllowed(t, "a cluster administrator approves", updateAs(ctx, admin, ga, setApproval(approval(adminUser))))

	// After the decision (CRD): final, and the kind is frozen.
	wantDenied(t, "the decision changed", updateAs(ctx, admin, ga, setApproval(&v1alpha1.Approval{
		Decision: v1alpha1.DecisionRefused, By: adminUser, Reason: "changed my mind"}), dry), "an approval decision is final")
	wantDenied(t, "alice changes the kind after the decision", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Kind = v1alpha1.KindTimed }, dry),
		"the kind cannot change after an administrator decided")
}

// TestPolicyNobodyDecidesHisOwnRequest: rule (f3). Whoever requested a
// reservation neither approves nor refuses it, as a person, as the account of
// a Git tool or through the portal, and a reservation that names no requester
// is decided by nobody. Another administrator decides; everything else on
// such a reservation stays as it was.
func TestPolicyNobodyDecidesHisOwnRequest(t *testing.T) {
	ctx := testCtx(t)
	alice, portal := clientAs(t, aliceIdentity), clientAs(t, portalIdentity)
	const boss, other, gitTool = "envtest-boss", "envtest-other-admin", "system:serviceaccount:gitops:tool"
	masters := func(user string) client.Client {
		return clientAs(t, rest.ImpersonationConfig{UserName: user, Groups: []string{"system:masters"}})
	}
	admins := map[string]client.Client{boss: masters(boss), other: masters(other), gitTool: masters(gitTool)}
	ns := policyNamespace(t, true, nil)
	dry := client.DryRunAll
	approve := func(by string) *v1alpha1.Approval {
		return &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: by}
	}
	refuse := func(by string) *v1alpha1.Approval {
		return &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: by, Reason: "no"}
	}
	// decide writes a and the kind it needs: on a Timed reservation this is
	// the portal's Make Lifetime.
	decide := func(a *v1alpha1.Approval) func(*v1alpha1.GPUReservation) {
		return func(g *v1alpha1.GPUReservation) { g.Spec.Kind, g.Spec.Approval = v1alpha1.KindLifetime, a }
	}
	create := func(c client.Client, name, requester string, kind v1alpha1.ReservationKind) *v1alpha1.GPUReservation {
		ga := plainAssignment(ns, name, time.Hour)
		ga.Spec.Kind, ga.Spec.Requester = kind, requester
		createWithFinalizer(t, c, ga)
		return ga
	}

	for _, kind := range []v1alpha1.ReservationKind{v1alpha1.KindLifetime, v1alpha1.KindTimed} {
		suffix := "-" + strings.ToLower(string(kind))
		for _, tc := range []struct {
			name, creator, requester, want string
		}{
			{"boss", boss, boss, ownRequestDenial},
			{"boss-nameless", boss, "", noRequesterDenial},
			{"git", gitTool, gitTool, ownRequestDenial},
			{"git-nameless", gitTool, "", noRequesterDenial},
		} {
			ga := create(admins[tc.creator], tc.name+suffix, tc.requester, kind)
			for _, a := range []*v1alpha1.Approval{approve(tc.creator), refuse(tc.creator)} {
				what := fmt.Sprintf("%s, %s by its creator", ga.Name, a.Decision)
				wantDenied(t, what, updateAs(ctx, admins[tc.creator], ga, decide(a), dry), tc.want)
				wantDenied(t, what+" through the portal", updateAs(ctx, portal, ga, decide(a), dry), tc.want)
			}
			// Another administrator decides a named request only.
			for _, a := range []*v1alpha1.Approval{approve(other), refuse(other)} {
				what := fmt.Sprintf("%s, %s by another administrator", ga.Name, a.Decision)
				direct := updateAs(ctx, admins[other], ga, decide(a), dry)
				byPortal := updateAs(ctx, portal, ga, decide(a), dry)
				if tc.requester == "" {
					wantDenied(t, what, direct, noRequesterDenial)
					wantDenied(t, what+" through the portal", byPortal, noRequesterDenial)
					continue
				}
				wantAllowed(t, what, direct)
				wantAllowed(t, what+" through the portal", byPortal)
			}
		}
	}

	// The requester cannot be moved out of the way, before or with the
	// decision, by whoever may decide (rule d). The controller never writes
	// the spec (controller-restrictions-assignments).
	writers := map[string]client.Client{"the administrator": admins[boss], "the portal": portal}
	for _, tc := range []struct{ name, from, to string }{
		{"boss-lifetime", boss, "alice"},
		{"boss-lifetime", boss, ""},
		{"boss-nameless-lifetime", "", "alice"},
		{"boss-nameless-lifetime", "", boss},
	} {
		ga := plainAssignment(ns, tc.name, time.Hour)
		want := fmt.Sprintf("spec.requester cannot be changed: keep it as %q", tc.from)
		for who, c := range writers {
			what := fmt.Sprintf("the requester changed from %q to %q by %s", tc.from, tc.to, who)
			wantDenied(t, what, updateAs(ctx, c, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Requester = tc.to }, dry), want)
			wantDenied(t, what+", with the approval", updateAs(ctx, c, ga, func(g *v1alpha1.GPUReservation) {
				g.Spec.Requester, g.Spec.Approval = tc.to, approve(boss)
			}, dry), want)
		}
	}
	for requester, want := range map[string]string{"": ownRequestDenial, boss: ownRequestDenial, "alice": "spec.requester must be your own user name"} {
		ga := plainAssignment(ns, "decided-at-once", time.Hour)
		ga.Spec.Kind, ga.Spec.Requester, ga.Spec.Approval = v1alpha1.KindLifetime, requester, approve(boss)
		wantDenied(t, fmt.Sprintf("created approved with the requester %q", requester), admins[boss].Create(ctx, ga, dry), want)
	}

	// A user's nameless request is made, changed and withdrawn as before.
	req := create(alice, "alice-nameless", "", v1alpha1.KindLifetime)
	wantAllowed(t, "a nameless request shortened", updateAs(ctx, alice, req, func(g *v1alpha1.GPUReservation) { g.Spec.Duration.Duration = 30 * time.Minute }))
	wantAllowed(t, "a nameless request withdrawn", updateAs(ctx, alice, req, func(g *v1alpha1.GPUReservation) { g.Spec.Kind = v1alpha1.KindTimed }))
	wantReleasable(t, alice, req)
}

// TestPolicyPortalWritesOnAReservation: with the requester frozen for the
// portal too (rule d), each write the portal makes on a reservation it created
// for alice, and on one that names no requester, still passes: the whole
// object sent back with the change and the trail, or a merge patch.
func TestPolicyPortalWritesOnAReservation(t *testing.T) {
	ctx := testCtx(t)
	portal := clientAs(t, portalIdentity)
	ns := policyNamespace(t, true, nil)
	mark := func(g *v1alpha1.GPUReservation, key, value string) {
		metav1.SetMetaDataAnnotation(&g.ObjectMeta, key, value)
	}
	trail := func(g *v1alpha1.GPUReservation) { mark(g, "opengpuaas.io/trail", `[{"by":"boss","what":"x"}]`) }
	decide := func(a v1alpha1.Approval) func(*v1alpha1.GPUReservation) {
		return func(g *v1alpha1.GPUReservation) {
			g.Spec.Kind, g.Spec.Approval = v1alpha1.KindLifetime, &a
			trail(g)
		}
	}
	for _, requester := range []string{"alice", ""} {
		ga := plainAssignment(ns, "portal-"+cmp.Or(requester, "nameless"), time.Hour)
		ga.Spec.Requester = requester
		createWithFinalizer(t, portal, ga)
		writes := map[string]func(*v1alpha1.GPUReservation){
			"the trail":        trail,
			"renew":            func(g *v1alpha1.GPUReservation) { g.Spec.Duration.Duration = 2 * time.Hour },
			"shorten":          func(g *v1alpha1.GPUReservation) { g.Spec.Duration.Duration = 30 * time.Minute },
			"request Lifetime": func(g *v1alpha1.GPUReservation) { g.Spec.Kind = v1alpha1.KindLifetime },
			"mark for Reclaim now": func(g *v1alpha1.GPUReservation) {
				mark(g, v1alpha1.AnnotationReclaim, time.Now().UTC().Format(time.RFC3339))
			},
		}
		if requester != "" {
			writes["approve, or Make Lifetime"] = decide(v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "boss"})
			writes["refuse"] = decide(v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "boss", Reason: "no"})
		}
		for what, change := range writes {
			wantAllowed(t, fmt.Sprintf("%s, requester %q", what, requester), updateAs(ctx, portal, ga, change, client.DryRunAll))
			cur, err := getAssignment(ctx, ga)
			if err != nil {
				t.Fatal(err)
			}
			before := cur.DeepCopy()
			change(cur)
			wantAllowed(t, fmt.Sprintf("%s as a patch, requester %q", what, requester),
				portal.Patch(ctx, cur, client.MergeFrom(before), client.DryRunAll))
		}
	}
}

// TestPolicyOwnDecisionTakenBefore: rule (f3) judges a decision when it is
// written. A reservation its own requester, named or not, approved before the
// rule was there keeps its decision, is renewed and released.
func TestPolicyOwnDecisionTakenBefore(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	label := func(value string) {
		t.Helper()
		var obj corev1.Namespace
		if err := adminClient.Get(ctx, client.ObjectKey{Name: ns}, &obj); err != nil {
			t.Fatal(err)
		}
		obj.Labels[policyTestLabel] = value
		if err := adminClient.Update(ctx, &obj); err != nil {
			t.Fatal(err)
		}
	}
	decided := func(name, requester string) *v1alpha1.GPUReservation {
		ga := plainAssignment(ns, name, time.Hour)
		ga.Spec.Kind, ga.Spec.Requester = v1alpha1.KindLifetime, requester
		ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "alice"}
		return ga
	}
	label("off")
	before := []*v1alpha1.GPUReservation{decided("before-named", "alice"), decided("before-nameless", "")}
	for _, ga := range before {
		eventually(t, waitTimeout, ga.Name+" created without the policies", func(ctx context.Context) (bool, string) {
			err := alice.Create(ctx, ga)
			return err == nil, fmt.Sprint(err)
		})
	}
	label("true")
	eventually(t, waitTimeout, "the policies back", func(ctx context.Context) (bool, string) {
		err := alice.Create(ctx, decided("after", "alice"), client.DryRunAll)
		return apierrors.IsForbidden(err), fmt.Sprint(err)
	})
	for _, ga := range before {
		wantAllowed(t, ga.Name+" renewed", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration.Duration = 2 * time.Hour }))
		wantAllowed(t, ga.Name+" relabelled", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) { g.Labels = map[string]string{"a": "b"} }))
		wantReleasable(t, alice, ga)
	}
}

func TestPolicyGPUReservationUpdate(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	portal := clientAs(t, portalIdentity)
	ns := policyNamespace(t, true, nil)
	ga := plainAssignment(ns, "renew", time.Hour)
	ga.Spec.Requester = "alice"
	createWithFinalizer(t, alice, ga)

	ctx := testCtx(t)
	wantDenied(t, "requester change by the user", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Requester = "bob" }),
		`spec.requester cannot be changed: keep it as "alice"`)
	wantDenied(t, "renewal above the maximum", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration.Duration = testMaximum + time.Hour
	}), "exceeds the maximum of level default (720h")
	wantAllowed(t, "renewal within the maximum", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration.Duration = 2 * time.Hour }))
	wantDenied(t, "requester change by the portal", updateAs(ctx, portal, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Requester = "bob" }),
		`spec.requester cannot be changed: keep it as "alice"`)
}

// TestPolicyGPUReservationAfterTeamLabelRemoved: once the namespace has lost
// its team label, the spec of an admitted assignment can no longer change,
// but metadata can, so the controller can still add and remove its
// finalizer, and the assignment can be released.
func TestPolicyGPUReservationAfterTeamLabelRemoved(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	ga := plainAssignment(ns, "no-team", time.Hour)
	createWithFinalizer(t, alice, ga)
	removeTeam(t, ns)

	ctx := testCtx(t)
	eventually(t, waitTimeout, "renewal denied after the team label went", func(ctx context.Context) (bool, string) {
		err := updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration.Duration = 2 * time.Hour }, client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), "namespace "+ns+" has no team: ask a cluster administrator to set the label "+testTeamLabel), fmt.Sprint(err)
	})
	wantAllowed(t, "metadata change without a team", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) {
		g.Labels = map[string]string{"team": "a"}
	}))
	wantReleasable(t, alice, ga)
}

// TestPolicyNoLevel: rule (a3). A reservation is refused in a namespace with
// a team but no service level, an empty one or one that is not configured,
// with a message naming the label key and the levels; a configured level
// passes. Once the level is removed, an admitted reservation cannot be
// extended, while a metadata change, the controller's finalizer removal and
// a release pass.
func TestPolicyNoLevel(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	dry := client.DryRunAll
	const levels = "default, gold, premium"
	missing := func(ns string) string {
		return "namespace " + ns + " has no GPU service level: ask a cluster administrator to set the label " +
			testLevelLabel + " (levels: " + levels + ")"
	}
	absent, empty, silver, gold := policyNamespace(t, true, nil), policyNamespace(t, true, nil),
		policyNamespace(t, true, nil), policyNamespace(t, true, nil)
	setLevel(t, absent, "")
	changeTeam(t, empty, func(l map[string]string) { l[testLevelLabel] = "" })
	setLevel(t, silver, "silver")
	setLevel(t, gold, "gold")
	for _, c := range []struct{ name, ns, want string }{
		{"no level label", absent, missing(absent)},
		{"an empty level", empty, missing(empty)},
		{"a level that is not configured", silver, "namespace " + silver + " has the GPU service level silver, " +
			"which is not one of " + levels + ": ask a cluster administrator to set the label " + testLevelLabel},
	} {
		// The policy reads the namespace from a cache: wait for the label.
		eventually(t, waitTimeout, c.name+" refused", func(ctx context.Context) (bool, string) {
			err := alice.Create(ctx, plainAssignment(c.ns, "no-level", time.Hour), dry)
			return apierrors.IsForbidden(err) && strings.Contains(err.Error(), c.want), fmt.Sprint(err)
		})
	}
	eventually(t, waitTimeout, "a configured level allowed", func(ctx context.Context) (bool, string) {
		err := alice.Create(ctx, plainAssignment(gold, "gold", time.Hour), dry)
		return err == nil, fmt.Sprint(err)
	})

	ns := policyNamespace(t, true, nil)
	ga := plainAssignment(ns, "level-removed", time.Hour)
	createWithFinalizer(t, alice, ga)
	lifetime := plainAssignment(ns, "lifetime-request", time.Hour)
	lifetime.Spec.Kind, lifetime.Spec.Requester = v1alpha1.KindLifetime, "alice"
	createWithFinalizer(t, alice, lifetime)
	setLevel(t, ns, "")
	eventually(t, waitTimeout, "extension refused after the level went", func(ctx context.Context) (bool, string) {
		err := updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration.Duration = 2 * time.Hour }, dry)
		return err != nil && strings.Contains(err.Error(), missing(ns)), fmt.Sprint(err)
	})
	// A shortening and an administrator's decision give no GPU: they pass,
	// as a team move lets them pass (a2).
	wantAllowed(t, "shortening without a level", updateAs(testCtx(t), alice, ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration.Duration = 30 * time.Minute
	}, dry))
	const adminUser = "envtest-cluster-admin"
	admin := clientAs(t, rest.ImpersonationConfig{UserName: adminUser, Groups: []string{"system:masters"}})
	wantAllowed(t, "a decision without a level", updateAs(testCtx(t), admin, lifetime, func(g *v1alpha1.GPUReservation) {
		g.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: adminUser, Reason: "no level"}
	}, dry))
	wantDenied(t, "a request for Lifetime without a level", updateAs(testCtx(t), alice, ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Kind = v1alpha1.KindLifetime
	}, dry), missing(ns))
	wantAllowed(t, "metadata change without a level", updateAs(testCtx(t), alice, ga, func(g *v1alpha1.GPUReservation) {
		g.Labels = map[string]string{"team": "a"}
	}))
	wantReleasable(t, alice, ga)
}

// TestPolicyLevelsParameter: rule (a3) fails closed on levels it cannot
// trust. An invalid levels parameter (an empty item, a duplicate, more than
// eight) admits no level, with a message that says so, where the controller
// would keep its last valid list; missing levelLabel and levels keys refuse
// a create while a release and a delete still pass.
func TestPolicyLevelsParameter(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	dry := client.DryRunAll
	var cm corev1.ConfigMap
	if err := adminClient.Get(testCtx(t), policyParamsKey, &cm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		restore := map[string]any{teams.ParamLevelLabel: cm.Data[teams.ParamLevelLabel], teams.ParamLevels: cm.Data[teams.ParamLevels]}
		if err := patchParams(ctx, adminClient, restore); err != nil {
			t.Errorf("restore the levels: %v", err)
		}
	})
	gold := policyNamespace(t, true, nil)
	setLevel(t, gold, "gold")
	ga := plainAssignment(gold, "held", time.Hour)
	createWithFinalizer(t, alice, ga)

	const invalid = "the levels parameter is invalid: ask a cluster administrator"
	for _, levels := range []string{"default,gold,premium,,silver", "default,gold,gold", "a,b,c,d,e,f,g,h,gold"} {
		if err := patchParams(testCtx(t), adminClient, map[string]any{teams.ParamLevels: levels}); err != nil {
			t.Fatal(err)
		}
		eventually(t, waitTimeout, "levels "+levels+" refused", func(ctx context.Context) (bool, string) {
			err := alice.Create(ctx, plainAssignment(gold, "invalid-levels", time.Hour), dry)
			return apierrors.IsForbidden(err) && strings.Contains(err.Error(), invalid), fmt.Sprint(err)
		})
	}

	if err := patchParams(testCtx(t), adminClient, map[string]any{teams.ParamLevelLabel: nil, teams.ParamLevels: nil}); err != nil {
		t.Fatal(err)
	}
	eventually(t, waitTimeout, "a create refused without the level keys", func(ctx context.Context) (bool, string) {
		err := alice.Create(ctx, plainAssignment(gold, "no-keys", time.Hour), dry)
		return apierrors.IsForbidden(err) && strings.Contains(err.Error(), invalid), fmt.Sprint(err)
	})
	wantReleasable(t, alice, ga)
}

// TestPolicyGPUReservationTeamMove: rule (a2). After its namespace moved to
// another team, an assignment cannot be renewed (it stays bound to the team it
// was admitted in, status.team); it can be shortened, its metadata changed and
// it can be released; moved back, it can be renewed again.
func TestPolicyGPUReservationTeamMove(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	ga := plainAssignment(ns, "moved", 2*time.Hour)
	createWithFinalizer(t, alice, ga)
	waitForAssignment(t, ga, "status.team recorded", func(g *v1alpha1.GPUReservation) bool { return g.Status.Team == ns })

	ctx := testCtx(t)
	renew := func(ctx context.Context) error {
		return updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration.Duration = 3 * time.Hour }, client.DryRunAll)
	}
	setTeam(t, ns, "other-team")
	want := "namespace " + ns + " moved from team " + ns + " to team other-team: this reservation cannot be renewed; request a new one"
	eventually(t, waitTimeout, "renewal denied after the move", func(ctx context.Context) (bool, string) {
		err := renew(ctx)
		return err != nil && strings.Contains(err.Error(), want), fmt.Sprint(err)
	})
	wantAllowed(t, "shortening after the move", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration.Duration = time.Hour
	}, client.DryRunAll))
	wantAllowed(t, "a new request under the new team", alice.Create(ctx, plainAssignment(ns, "new", time.Hour), client.DryRunAll))
	wantReleasable(t, alice, ga)

	setTeam(t, ns, ns)
	eventually(t, waitTimeout, "renewal allowed once moved back", func(ctx context.Context) (bool, string) {
		err := renew(ctx)
		return err == nil, fmt.Sprint(err)
	})
}

// TestPolicyGPUReservationTeamDisabled: gpureservation-team-policy. A team
// switched off by a GPUTeam takes no new reservation and no renewal; with no
// GPUTeam, or switched on, it does. A shortening, a metadata change and the
// release pass while it is off.
func TestPolicyGPUReservationTeamDisabled(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	ga := plainAssignment(ns, "team-off", 2*time.Hour)
	createWithFinalizer(t, alice, ga)

	ctx := testCtx(t)
	create := func(ctx context.Context) error {
		return alice.Create(ctx, plainAssignment(ns, "new", time.Hour), client.DryRunAll)
	}
	renew := func(ctx context.Context) error {
		return updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration.Duration = 3 * time.Hour }, client.DryRunAll)
	}
	wantAllowed(t, "create with no GPUTeam", create(ctx))
	wantAllowed(t, "renewal with no GPUTeam", renew(ctx))

	gt := &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: ns}, Spec: v1alpha1.GPUTeamSpec{Team: ns, Enabled: false}}
	if err := adminClient.Create(ctx, gt); err != nil {
		t.Fatalf("create GPUTeam: %v", err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.Background(), gt) })
	want := "team " + ns + " is switched off by an administrator"
	for name, do := range map[string]func(context.Context) error{"create": create, "renewal": renew} {
		eventually(t, waitTimeout, name+" denied with the team off", func(ctx context.Context) (bool, string) {
			err := do(ctx)
			return err != nil && strings.Contains(err.Error(), want), fmt.Sprint(err)
		})
	}
	wantAllowed(t, "shortening with the team off", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration.Duration = time.Hour
	}, client.DryRunAll))
	wantAllowed(t, "metadata change with the team off", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) {
		g.Labels = map[string]string{"team": "a"}
	}, client.DryRunAll))
	wantReleasable(t, alice, ga)

	if err := retry.RetryOnConflict(conflictBackoff, func() error {
		cur := &v1alpha1.GPUTeam{}
		if err := adminClient.Get(ctx, client.ObjectKeyFromObject(gt), cur); err != nil {
			return err
		}
		cur.Spec.Enabled = true
		return adminClient.Update(ctx, cur)
	}); err != nil {
		t.Fatalf("switch the team on: %v", err)
	}
	for name, do := range map[string]func(context.Context) error{"create": create, "renewal": renew} {
		eventually(t, waitTimeout, name+" allowed with the team on", func(ctx context.Context) (bool, string) {
			err := do(ctx)
			return err == nil, fmt.Sprint(err)
		})
	}
}

// TestPolicyGPUReservationPoolOffForTeam: gpureservation-team-policy. A
// pool switched off for the team (access Off in its GPUTeam) takes no new
// reservation and no renewal of the team, with the pool and the team in the
// message; a shortening, a metadata change and the release pass; with no
// GPUTeam the request is admitted, and another team's Off does not apply.
func TestPolicyGPUReservationPoolOffForTeam(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	ga := plainAssignment(ns, "pool-off", 2*time.Hour)
	createWithFinalizer(t, alice, ga)

	ctx := testCtx(t)
	create := func(ctx context.Context) error {
		return alice.Create(ctx, plainAssignment(ns, "new", time.Hour), client.DryRunAll)
	}
	renew := func(ctx context.Context) error {
		return updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration.Duration = 3 * time.Hour }, client.DryRunAll)
	}
	wantAllowed(t, "create with no GPUTeam", create(ctx))
	wantAllowed(t, "renewal with no GPUTeam", renew(ctx))

	off := func(pool string) v1alpha1.TeamPool {
		return v1alpha1.TeamPool{Pool: pool, Access: v1alpha1.PoolAccessOff}
	}
	other := newTeamName(t)
	setTeamPools(t, other, off(testDeviceClass))
	setTeamPools(t, ns, off(testDeviceClass))
	want := "pool " + testDeviceClass + " is switched off for team " + ns + " by an administrator"
	for name, do := range map[string]func(context.Context) error{"create": create, "renewal": renew} {
		eventually(t, waitTimeout, name+" denied with the pool off for the team",
			func(ctx context.Context) (bool, string) {
				err := do(ctx)
				return err != nil && strings.Contains(err.Error(), want), fmt.Sprint(err)
			})
	}
	wantAllowed(t, "shortening with the pool off", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration.Duration = time.Hour
	}, client.DryRunAll))
	wantAllowed(t, "metadata change with the pool off", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) {
		g.Labels = map[string]string{"team": "a"}
	}, client.DryRunAll))
	wantReleasable(t, alice, ga)

	// Off for another pool only; the other team keeps its Off for this one.
	setTeamPools(t, ns, off(testPoolB))
	for name, do := range map[string]func(context.Context) error{"create": create, "renewal": renew} {
		eventually(t, waitTimeout, name+" allowed with only another team's Off on the pool",
			func(ctx context.Context) (bool, string) {
				err := do(ctx)
				return err == nil, fmt.Sprint(err)
			})
	}
}

// TestPolicyGPUReservationTeamDurationGuards: in a team's namespace, with a
// GPUTeam (so gpureservation-team-policy evaluates), an unparsable duration
// gets a readable refusal and never an evaluation error of a policy; and the
// release finalizer is removed although the parameter ConfigMap lacks
// teamLabel, which rules (a) and (a2) read.
func TestPolicyGPUReservationTeamDurationGuards(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	ga := plainAssignment(ns, "guards", 2*time.Hour)
	createWithFinalizer(t, alice, ga)
	newGPUTeam(t, ns, ns, true)
	ctx := testCtx(t)

	err := retry.RetryOnConflict(conflictBackoff, func() error {
		return alice.Patch(ctx, ga.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"duration":"soon"}}`)), client.DryRunAll)
	})
	if err == nil || !strings.Contains(err.Error(), "spec.duration") || strings.Contains(err.Error(), "evaluation") ||
		strings.Contains(err.Error(), "ValidatingAdmissionPolicy") {
		t.Errorf("unparsable duration: got %v, want a readable refusal of spec.duration", err)
	}

	restoreParams(t)
	if err := patchParams(ctx, adminClient, map[string]any{teams.ParamTeamLabel: nil}); err != nil {
		t.Fatal(err)
	}
	wantReleasable(t, alice, ga)
}

// wantReleasable checks that an assignment can still be released: the
// controller may remove its release finalizer and its user may delete it
// (both as dry runs).
func wantReleasable(t *testing.T, user client.Client, ga *v1alpha1.GPUReservation) {
	t.Helper()
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	wantAllowed(t, "finalizer removal by the controller", updateAs(ctx, controller, ga, func(g *v1alpha1.GPUReservation) {
		controllerutil.RemoveFinalizer(g, Finalizer)
	}, client.DryRunAll))
	wantAllowed(t, "release", user.Delete(ctx, ga.DeepCopy(), client.DryRunAll))
}

// TestPolicyReleaseFinalizer: only the controller removes the release
// finalizer, so a user cannot delete an assignment past its release.
func TestPolicyReleaseFinalizer(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	controller := clientAs(t, controllerIdentity)
	ns := policyNamespace(t, true, nil)
	ga := plainAssignment(ns, "held", time.Hour)
	createWithFinalizer(t, alice, ga)

	// dry-run updateAs of ga
	update := func(c client.Client, mutate func(*v1alpha1.GPUReservation)) error {
		return updateAs(testCtx(t), c, ga, mutate, client.DryRunAll)
	}
	const denial = "the finalizer opengpuaas.io/release is managed by the GPU portal controller and cannot be removed"
	wantDenied(t, "user removes the release finalizer", update(alice, func(g *v1alpha1.GPUReservation) {
		controllerutil.RemoveFinalizer(g, Finalizer)
	}), denial)
	wantDenied(t, "user clears all finalizers", update(alice, func(g *v1alpha1.GPUReservation) {
		g.Finalizers = nil
	}), denial)
	// Rule e3 (F3): another finalizer is the controller's or a cluster
	// administrator's to add (TestPolicyForeignFinalizer).
	wantDenied(t, "user adds another finalizer", update(alice, func(g *v1alpha1.GPUReservation) {
		controllerutil.AddFinalizer(g, "example.com/other")
	}), foreignFinalizerDenial)
	wantAllowed(t, "controller removes the release finalizer", update(controller, func(g *v1alpha1.GPUReservation) {
		controllerutil.RemoveFinalizer(g, Finalizer)
	}))
	// Break-glass: update on gpureservations/finalizers, which cluster-admin
	// has and edit, admin and opengpuaas-admin have not.
	waitForAccess(t, breakGlassIdentity.UserName, ns, "update", v1alpha1.GroupVersion.Group, "gpureservations")
	wantAllowed(t, "break-glass identity removes the release finalizer", update(clientAs(t, breakGlassIdentity), func(g *v1alpha1.GPUReservation) {
		controllerutil.RemoveFinalizer(g, Finalizer)
	}))
	gina := opengpuaasAdmin(t, ns)
	wantDenied(t, "opengpuaas-admin removes the release finalizer", update(gina, func(g *v1alpha1.GPUReservation) {
		controllerutil.RemoveFinalizer(g, Finalizer)
	}), denial)

	// The real release: the user deletes, the controller cleans up and lets go.
	if err := alice.Delete(testCtx(t), ga); err != nil {
		t.Fatalf("delete assignment: %v", err)
	}
	eventually(t, waitTimeout, "assignment released and gone", func(ctx context.Context) (bool, string) {
		_, err := getAssignment(ctx, ga)
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
}

// opengpuaasAdmin binds the opengpuaas-admin ClusterRole to gina, who uses
// oc and is no cluster administrator, and returns her client once she may
// update reservations in ns.
func opengpuaasAdmin(t *testing.T, ns string) client.Client {
	t.Helper()
	crb := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "opengpuaas-admin-"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "opengpuaas-admin"},
		Subjects:   []rbacv1.Subject{userSubject("gina")},
	}
	if err := adminClient.Create(testCtx(t), crb); err != nil {
		t.Fatal(err)
	}
	waitForAccess(t, "gina", ns, "update", v1alpha1.GroupVersion.Group, "gpureservations")
	return clientAs(t, rest.ImpersonationConfig{UserName: "gina", Groups: []string{"system:authenticated"}})
}

// The refusals of gpureservation-policy rules (e2) and (g).
const (
	finalizerAddDenial = "the finalizer opengpuaas.io/release is added by the GPU portal controller only"
	reclaimDenial      = "the annotation opengpuaas.io/reclaim is set by an administrator through the portal"
	// The refusal of rule (g2).
	reclaimRemoveDenial = "the annotation opengpuaas.io/reclaim is removed by an administrator through the portal"
	// The refusal of rule (e3).
	foreignFinalizerDenial = "only the GPU portal controller or a cluster administrator adds a finalizer to a GPUReservation"
)

// TestPolicyForeignFinalizer (F3, rule e3): a user cannot create a
// reservation with a finalizer of their own, which would keep it Terminating
// and cached for ever once the controller deletes it, not even the deletion
// finalizers Kubernetes sets on a DELETE; a cluster administrator can. A
// reservation that already carries one (from before the rule) is still
// updated, its foreign finalizer removed, and released by the controller.
func TestPolicyForeignFinalizer(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	admin := clientAs(t, rest.ImpersonationConfig{UserName: "envtest-cluster-admin", Groups: []string{"system:masters"}})
	dry := client.DryRunAll
	ns := policyNamespace(t, true, nil)
	kept := plainAssignment(ns, "kept", time.Hour)
	kept.Finalizers = []string{"example.com/keep"}
	wantDenied(t, "alice creates a reservation with a foreign finalizer", alice.Create(ctx, kept, dry),
		foreignFinalizerDenial+": remove example.com/keep")
	wantAllowed(t, "a cluster administrator creates a reservation with a foreign finalizer", admin.Create(ctx, kept, dry))
	for _, f := range []string{metav1.FinalizerOrphanDependents, metav1.FinalizerDeleteDependents} {
		preset := plainAssignment(ns, "preset", time.Hour)
		preset.Finalizers = []string{f}
		wantDenied(t, "alice presets "+f, alice.Create(ctx, preset, dry), foreignFinalizerDenial+": remove "+f)
	}

	// The upgrade case: a reservation that already carries a foreign
	// finalizer and the release one.
	ga := plainAssignment(ns, "carries", time.Hour)
	createWithFinalizer(t, alice, ga)
	hold := func(g *v1alpha1.GPUReservation) { controllerutil.AddFinalizer(g, "example.com/keep") }
	if err := updateAs(ctx, admin, ga, hold); err != nil {
		t.Fatalf("a cluster administrator adds a foreign finalizer: %v", err)
	}
	t.Cleanup(func() {
		_ = updateAs(context.Background(), admin, ga, func(g *v1alpha1.GPUReservation) { controllerutil.RemoveFinalizer(g, "example.com/keep") })
	})
	wantAllowed(t, "alice updates a reservation that carries a foreign finalizer", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) {
		metav1.SetMetaDataLabel(&g.ObjectMeta, "example.com/touched", "yes")
	}, dry))
	wantAllowed(t, "alice removes the foreign finalizer", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) {
		controllerutil.RemoveFinalizer(g, "example.com/keep")
	}, dry))
	wantAllowed(t, "the controller removes the release finalizer beside a foreign one",
		updateAs(ctx, clientAs(t, controllerIdentity), ga, func(g *v1alpha1.GPUReservation) {
			controllerutil.RemoveFinalizer(g, Finalizer)
		}, dry))
}

// orphanDeleteDenial is the refusal of rule (h).
const orphanDeleteDenial = "only a cluster administrator deletes a GPUReservation with orphan propagation"

// TestPolicyOrphanDelete (decision 54, audit C-1, rule h): a user cannot
// delete a reservation with orphan propagation, either way it is asked, which
// would let the garbage collector strip the owner of its claim and leave the
// GPU allocated with no expiry, billing or quota; a cluster administrator
// can. The other deletes are not judged.
func TestPolicyOrphanDelete(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	admin := clientAs(t, rest.ImpersonationConfig{UserName: "envtest-cluster-admin", Groups: []string{"system:masters"}})
	ns := policyNamespace(t, true, nil)
	ga := plainAssignment(ns, "orphan", time.Hour)
	if err := alice.Create(ctx, ga); err != nil {
		t.Fatal(err)
	}
	deleteAs := func(c client.Client, opts ...client.DeleteOption) error {
		return c.Delete(ctx, ga.DeepCopy(), append(opts, client.DryRunAll)...)
	}
	//nolint:staticcheck // SA1019: the deprecated field is still served, so the policy must refuse it too
	orphanDependents := &client.DeleteOptions{Raw: &metav1.DeleteOptions{OrphanDependents: ptr.To(true)}}
	wantDenied(t, "alice deletes with propagation Orphan",
		deleteAs(alice, client.PropagationPolicy(metav1.DeletePropagationOrphan)), orphanDeleteDenial)
	wantDenied(t, "alice deletes with orphanDependents", deleteAs(alice, orphanDependents), orphanDeleteDenial)
	wantAllowed(t, "alice deletes", deleteAs(alice))
	wantAllowed(t, "alice deletes with propagation Background",
		deleteAs(alice, client.PropagationPolicy(metav1.DeletePropagationBackground)))
	wantAllowed(t, "alice deletes with propagation Foreground",
		deleteAs(alice, client.PropagationPolicy(metav1.DeletePropagationForeground)))
	wantAllowed(t, "a cluster administrator deletes with propagation Orphan",
		deleteAs(admin, client.PropagationPolicy(metav1.DeletePropagationOrphan)))

	// A reservation that carries the orphan finalizer (set before rule e3,
	// which keeps finalizers already there) orphans on a delete that asks
	// for no propagation (review of #170).
	if err := updateAs(ctx, admin, ga, func(g *v1alpha1.GPUReservation) {
		controllerutil.AddFinalizer(g, metav1.FinalizerOrphanDependents)
	}); err != nil {
		t.Fatalf("a cluster administrator adds the orphan finalizer: %v", err)
	}
	t.Cleanup(func() {
		_ = updateAs(context.Background(), admin, ga, func(g *v1alpha1.GPUReservation) {
			controllerutil.RemoveFinalizer(g, metav1.FinalizerOrphanDependents)
		})
	})
	wantDenied(t, "alice deletes a reservation that carries the orphan finalizer", deleteAs(alice), orphanDeleteDenial)
	wantAllowed(t, "alice deletes it with propagation Background",
		deleteAs(alice, client.PropagationPolicy(metav1.DeletePropagationBackground)))
	wantAllowed(t, "a cluster administrator deletes it", deleteAs(admin))
}

// TestPolicyOwnerReferenceCap (F3 review M2, rule e4): at most 8 owner
// references on a GPUReservation.
func TestPolicyOwnerReferenceCap(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	owned := func(n int) *v1alpha1.GPUReservation {
		ga := plainAssignment(ns, "owned", time.Hour)
		for i := range n {
			ga.OwnerReferences = append(ga.OwnerReferences, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap",
				Name: fmt.Sprint("owner-", i), UID: types.UID(fmt.Sprint("00000000-0000-4000-8000-00000000000", i))})
		}
		return ga
	}
	wantAllowed(t, "8 owner references", alice.Create(ctx, owned(8), client.DryRunAll))
	wantDenied(t, "9 owner references", alice.Create(ctx, owned(9), client.DryRunAll), "a GPUReservation has at most 8 owner references")
}

// TestPolicyFinalizerAdd: only the controller, or the break-glass holder of
// update on gpureservations/finalizers, adds the release finalizer, so a user
// cannot make a reservation look admitted (rule e2). The controller's own add
// under the policy is the normal reconcile that createWithFinalizer waits for
// (also TestPolicyReleaseFinalizer).
func TestPolicyFinalizerAdd(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	preset := plainAssignment(ns, "preset", time.Hour)
	preset.Finalizers = []string{Finalizer}
	wantDenied(t, "alice creates a reservation with the release finalizer", alice.Create(ctx, preset, client.DryRunAll), finalizerAddDenial)
	wantDenied(t, "the portal creates a reservation with the release finalizer",
		clientAs(t, portalIdentity).Create(ctx, preset, client.DryRunAll), finalizerAddDenial)
	gina := opengpuaasAdmin(t, ns)

	// A reservation the churn limit refuses keeps no finalizer: the one a
	// user would patch it onto to skip the controller's admission.
	setCreationLimit(t, "1", 1)
	createWithFinalizer(t, alice, plainAssignment(ns, "first", time.Hour))
	refused := plainAssignment(ns, "refused", time.Hour)
	if err := alice.Create(ctx, refused); err != nil {
		t.Fatalf("create assignment: %v", err)
	}
	waitReason(t, refused, v1alpha1.ReasonOverCreationLimit)
	addFinalizer := func(g *v1alpha1.GPUReservation) { controllerutil.AddFinalizer(g, Finalizer) }
	wantDenied(t, "alice adds the release finalizer to a refused reservation",
		updateAs(ctx, alice, refused, addFinalizer, client.DryRunAll), finalizerAddDenial)
	wantDenied(t, "opengpuaas-admin adds the release finalizer to a refused reservation",
		updateAs(ctx, gina, refused, addFinalizer, client.DryRunAll), finalizerAddDenial)
	waitForAccess(t, breakGlassIdentity.UserName, ns, "update", v1alpha1.GroupVersion.Group, "gpureservations")
	wantAllowed(t, "break-glass identity adds the release finalizer",
		updateAs(ctx, clientAs(t, breakGlassIdentity), refused, addFinalizer, client.DryRunAll))
}

// TestPolicyReclaimAnnotation: only the portal's ServiceAccount (on update)
// and cluster administrators add or change the Reclaim-now annotation (rule
// g), not the controller nor an opengpuaas-admin with oc; only they remove
// it too (rule g2, decision 69), also from a reservation being deleted;
// anyone who may write the reservation may change something else on a
// reservation that carries it.
func TestPolicyReclaimAnnotation(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	portal := clientAs(t, portalIdentity)
	admin := clientAs(t, rest.ImpersonationConfig{UserName: "envtest-cluster-admin", Groups: []string{"system:masters"}})
	ns := policyNamespace(t, true, nil)
	gina := opengpuaasAdmin(t, ns)
	mark := func(reason string) func(*v1alpha1.GPUReservation) {
		return func(g *v1alpha1.GPUReservation) {
			value, err := ReclaimValue(time.Now(), reason)
			if err != nil {
				t.Fatal(err)
			}
			metav1.SetMetaDataAnnotation(&g.ObjectMeta, v1alpha1.AnnotationReclaim, value)
		}
	}
	dry := client.DryRunAll

	marked := plainAssignment(ns, "marked", time.Hour)
	mark("mine")(marked)
	wantDenied(t, "alice creates a reservation with the annotation", alice.Create(ctx, marked, dry), reclaimDenial)
	wantDenied(t, "the portal creates a reservation with the annotation", portal.Create(ctx, marked, dry), reclaimDenial)

	ga := plainAssignment(ns, "ga", time.Hour)
	createWithFinalizer(t, alice, ga)
	wantDenied(t, "alice annotates her reservation", updateAs(ctx, alice, ga, mark("mine"), dry), reclaimDenial)
	wantDenied(t, "the controller annotates", updateAs(ctx, clientAs(t, controllerIdentity), ga, mark("mine"), dry), reclaimDenial)
	wantDenied(t, "opengpuaas-admin annotates with oc", updateAs(ctx, gina, ga, mark("maintenance"), dry), reclaimDenial)
	wantAllowed(t, "the portal annotates for an administrator", updateAs(ctx, portal, ga, mark("maintenance"), dry))
	wantAllowed(t, "a cluster administrator annotates", updateAs(ctx, admin, ga, mark("maintenance")))
	wantDenied(t, "alice changes the annotation", updateAs(ctx, alice, ga, mark("mine"), dry), reclaimDenial)
	wantAllowed(t, "alice changes another annotation", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) {
		metav1.SetMetaDataAnnotation(&g.ObjectMeta, "example.com/note", "x")
	}, dry))
	// Decision 69 (S18 L6): removing it withdraws the reclaim, so it is the
	// portal's (after a failed delete) or a cluster administrator's, also
	// while the reservation is being deleted: a namespace editor removing it
	// between the portal's annotate and delete would turn "Reclaim now" into
	// a normal release.
	unmark := func(g *v1alpha1.GPUReservation) { delete(g.Annotations, v1alpha1.AnnotationReclaim) }
	wantDenied(t, "alice removes the annotation an administrator set", updateAs(ctx, alice, ga, unmark, dry), reclaimRemoveDenial)
	wantDenied(t, "opengpuaas-admin removes it with oc", updateAs(ctx, gina, ga, unmark, dry), reclaimRemoveDenial)
	wantDenied(t, "the controller removes it", updateAs(ctx, clientAs(t, controllerIdentity), ga, unmark, dry), reclaimRemoveDenial)
	wantAllowed(t, "the portal removes it", updateAs(ctx, portal, ga, unmark, dry))
	wantAllowed(t, "a cluster administrator removes it", updateAs(ctx, admin, ga, unmark, dry))

	// Being deleted: held by a finalizer a cluster administrator adds.
	const hold = "example.com/hold"
	if err := updateAs(ctx, admin, ga, func(g *v1alpha1.GPUReservation) { g.Finalizers = append(g.Finalizers, hold) }); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = updateAs(context.Background(), admin, ga, func(g *v1alpha1.GPUReservation) { controllerutil.RemoveFinalizer(g, hold) })
	})
	if err := alice.Delete(ctx, ga); err != nil {
		t.Fatal(err)
	}
	wantDenied(t, "alice removes it from a reservation being deleted", updateAs(ctx, alice, ga, unmark, dry), reclaimRemoveDenial)
	wantAllowed(t, "the portal removes it from a reservation being deleted", updateAs(ctx, portal, ga, unmark, dry))
	wantAllowed(t, "a cluster administrator removes it from a reservation being deleted", updateAs(ctx, admin, ga, unmark))
}

// aggregateRole does what the clusterrole-aggregation controller of
// kube-controller-manager does, which envtest does not run: it sets the
// rules of an aggregated ClusterRole to those of the roles its selectors pick.
func aggregateRole(t *testing.T, name string) {
	t.Helper()
	ctx := testCtx(t)
	var role rbacv1.ClusterRole
	if err := adminClient.Get(ctx, client.ObjectKey{Name: name}, &role); err != nil {
		t.Fatalf("get ClusterRole %s: %v", name, err)
	}
	if role.AggregationRule == nil {
		t.Fatalf("ClusterRole %s has no aggregation rule", name)
	}
	var all rbacv1.ClusterRoleList
	if err := adminClient.List(ctx, &all); err != nil {
		t.Fatal(err)
	}
	var rules []rbacv1.PolicyRule
	for _, sel := range role.AggregationRule.ClusterRoleSelectors {
		s, err := metav1.LabelSelectorAsSelector(&sel)
		if err != nil {
			t.Fatal(err)
		}
		for _, cr := range all.Items {
			if cr.Name != name && s.Matches(labels.Set(cr.Labels)) {
				rules = append(rules, cr.Rules...)
			}
		}
	}
	role.Rules = rules
	if err := adminClient.Update(ctx, &role); err != nil {
		t.Fatalf("aggregate ClusterRole %s: %v", name, err)
	}
}

type access struct {
	verb, sub string
	want      bool
}

func checkAccess(t *testing.T, user, ns string, checks []access) {
	t.Helper()
	for _, c := range checks {
		got, err := canI(testCtx(t), user, ns, c.verb, v1alpha1.GroupVersion.Group, "gpureservations", c.sub)
		if err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("%s may %s gpureservations %s in %q: got %v, want %v", user, c.verb, c.sub, ns, got, c.want)
		}
	}
}

// TestEditRoleGrantsGPUReservations binds alice to the default edit role and
// checks that the aggregated rules let her create an assignment but not
// write its status. envtest runs the API server with the RBAC authorizer.
func TestEditRoleGrantsGPUReservations(t *testing.T) {
	aggregateRole(t, "edit")
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "edit-" + randomSuffix(t),
		Labels: map[string]string{policyTestLabel: "true", testTeamLabel: "edit-team", testLevelLabel: testLevel},
	}}
	if err := adminClient.Create(testCtx(t), ns); err != nil {
		t.Fatal(err)
	}
	bindClusterRole(t, ns.Name, "edit", userSubject("alice"))
	waitForAccess(t, "alice", ns.Name, "create", v1alpha1.GroupVersion.Group, "gpureservations")

	alice := clientAs(t, aliceIdentity)
	ga := plainAssignment(ns.Name, "with-edit", time.Hour)
	createWithFinalizer(t, alice, ga)

	ctx := testCtx(t)
	patch := client.RawPatch(types.MergePatchType, []byte(`{"status":{"phase":"Expired"}}`))
	err := alice.Status().Patch(ctx, ga, patch)
	if !apierrors.IsForbidden(err) {
		t.Errorf("status patch with the edit role: got %v, want forbidden", err)
	} else if strings.Contains(err.Error(), "ValidatingAdmissionPolicy") {
		t.Errorf("status patch denied by a policy, want RBAC: %v", err)
	}
	checkAccess(t, "alice", ns.Name, []access{
		{"update", "", true}, {"patch", "", true}, {"delete", "", true},
		{"update", "status", false}, {"patch", "status", false},
		{"update", "finalizers", false}, {"patch", "finalizers", false},
	})
}

func TestViewAndAdminRoles(t *testing.T) {
	aggregateRole(t, "view")
	ns := "roles-" + randomSuffix(t)
	if err := adminClient.Create(testCtx(t), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatal(err)
	}
	bindClusterRole(t, ns, "view", userSubject("victor"))
	crb := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "opengpuaas-admin-"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "opengpuaas-admin"},
		Subjects:   []rbacv1.Subject{userSubject("gwen")},
	}
	if err := adminClient.Create(testCtx(t), crb); err != nil {
		t.Fatal(err)
	}
	waitForAccess(t, "victor", ns, "list", v1alpha1.GroupVersion.Group, "gpureservations")
	waitForAccess(t, "gwen", "", "list", v1alpha1.GroupVersion.Group, "gpureservations")

	checkAccess(t, "victor", ns, []access{
		{"get", "", true}, {"list", "", true}, {"watch", "", true},
		{"create", "", false}, {"update", "", false}, {"delete", "", false},
	})
	for _, where := range []string{ns, "default", ""} {
		checkAccess(t, "gwen", where, []access{
			{"create", "", true}, {"update", "", true}, {"delete", "", true}, {"deletecollection", "", true},
			{"get", "status", true}, {"update", "status", false}, {"patch", "status", false},
			{"update", "finalizers", false},
		})
	}
}

// gpupoolStatusDenial and gpupoolCreateDenial are the refusals of
// gpupool-write-protection.
const (
	gpupoolStatusDenial = "the status of a GPUPool is written only by the GPU portal controller and cluster administrators"
	gpupoolCreateDenial = "the GPU portal controller may create a GPUPool only for a pool it offers, switched on (a managed pool: switched off), without a display name, team quota, level, lifetime limit, whole-card-only cards, maintenance, pricing, OpenShift AI, owner or finalizer"
)

// TestPolicyGPUPoolWrites: admission reads GPUPool.status (sizes) and
// spec.enabled, so who writes them matters. Only the controller and cluster
// administrators (who may escalate ClusterRoles) write the status, whatever
// another role grants; the controller creates a GPUPool only for a pool in
// its list, switched on and without a display name or team quota (default is
// either value), so that it cannot prepare the spec of a pool it will adopt.
func TestPolicyGPUPoolWrites(t *testing.T) {
	waitPoolSizes(t)
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	dry := client.DryRunAll
	newPool := func(name string, enabled bool, displayName string) *v1alpha1.GPUPool {
		return &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(enabled), Default: new(true), DisplayName: displayName}}
	}
	// The listed pools exist already: admitted, then refused as existing.
	err := controller.Create(ctx, newPool(testPoolB, true, ""), dry)
	if !apierrors.IsAlreadyExists(err) {
		t.Errorf("controller creates the GPUPool of a listed pool with the defaults: got %v, want admitted (AlreadyExists)", err)
	}
	wantDeniedWith(t, "controller creates the GPUPool of a pool it does not offer",
		controller.Create(ctx, newPool("gpu-other.example.com", true, ""), dry), gpupoolCreateDenial)
	wantDeniedWith(t, "controller creates a GPUPool switched off",
		controller.Create(ctx, newPool(testPoolB, false, ""), dry), gpupoolCreateDenial)
	notDefault := newPool(testPoolB, true, "")
	notDefault.Spec.Default = new(false)
	err = controller.Create(ctx, notDefault, dry)
	if !apierrors.IsAlreadyExists(err) {
		t.Errorf("controller creates a GPUPool with default false: got %v, want admitted (AlreadyExists)", err)
	}
	leveled := newPool(testPoolB, true, "")
	leveled.Spec.Default, leveled.Spec.Level = new(false), "gold"
	wantDeniedWith(t, "controller creates a GPUPool with a level", controller.Create(ctx, leveled, dry), gpupoolCreateDenial)
	lifetime := newPool(testPoolB, true, "")
	lifetime.Spec.LifetimeLimit = resource.NewQuantity(0, resource.BinarySI)
	wantDeniedWith(t, "controller creates a GPUPool with a lifetime limit", controller.Create(ctx, lifetime, dry), gpupoolCreateDenial)
	cards := newPool(testPoolB, true, "")
	cards.Spec.WholeCardOnlyCards = []string{testCardB1}
	wantDeniedWith(t, "controller creates a GPUPool with cards reserved for whole-card use", controller.Create(ctx, cards, dry), gpupoolCreateDenial)
	maintained := newPool(testPoolB, true, "")
	maintained.Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: testCardB1, From: metav1.NewTime(time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC))}}
	wantDeniedWith(t, "controller creates a GPUPool with a card in maintenance", controller.Create(ctx, maintained, dry), gpupoolCreateDenial)
	// The controller never prices a pool (decision 16).
	priced := newPool(testPoolB, true, "")
	priced.Spec.Pricing = []v1alpha1.PriceWeight{{From: metav1.NewTime(time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)), CostPerGBHour: "1"}}
	wantDeniedWith(t, "controller creates a GPUPool with pricing", controller.Create(ctx, priced, dry), gpupoolCreateDenial)
	// A pool the controller creates holds no strict order (decision 83).
	strict := newPool(testPoolB, true, "")
	strict.Spec.StrictOrder = true
	wantDeniedWith(t, "controller creates a GPUPool in strict order", controller.Create(ctx, strict, dry), gpupoolCreateDenial)
	// Only an administrator opens a pool to OpenShift AI.
	open := newPool(testPoolB, true, "")
	open.Spec.OpenShiftAI = true
	wantDeniedWith(t, "controller creates a GPUPool open to OpenShift AI", controller.Create(ctx, open, dry), gpupoolCreateDenial)
	quota := newPool(testPoolB, true, "")
	quota.Spec.TeamQuota = resource.NewQuantity(0, resource.BinarySI)
	wantDeniedWith(t, "controller creates a GPUPool with a team quota", controller.Create(ctx, quota, dry), gpupoolCreateDenial)
	wantDeniedWith(t, "controller creates a GPUPool with a display name",
		controller.Create(ctx, newPool(testPoolB, true, "Mine"), dry), gpupoolCreateDenial)
	// An owner reference would let the garbage collector delete a pool an
	// administrator switched off (the controller recreates it switched on);
	// a finalizer would hang an administrator's delete.
	owned := newPool(testPoolB, true, "")
	owned.OwnerReferences = []metav1.OwnerReference{{APIVersion: "resource.k8s.io/v1", Kind: "DeviceClass", Name: testPoolB, UID: "1234"}}
	wantDeniedWith(t, "controller creates a GPUPool with an owner reference", controller.Create(ctx, owned, dry), gpupoolCreateDenial)
	finalized := newPool(testPoolB, true, "")
	finalized.Finalizers = []string{"example.com/hold"}
	wantDeniedWith(t, "controller creates a GPUPool with a finalizer", controller.Create(ctx, finalized, dry), gpupoolCreateDenial)
	wantAllowed(t, "a cluster administrator creates any GPUPool", adminClient.Create(ctx, newPool("gpu-admin.example.com", false, "Theirs"), dry))

	// A role that grants gpupools/status does not make its holder a writer.
	const writer = "pool-status-writer"
	role := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "envtest-" + writer},
		Rules: []rbacv1.PolicyRule{{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gpupools", "gpupools/status"},
			Verbs: []string{"get", "patch", "update"}}},
	}
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "envtest-" + writer},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		Subjects:   []rbacv1.Subject{userSubject(writer)},
	}
	for _, obj := range []client.Object{role, binding} {
		if err := adminClient.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = adminClient.Delete(context.Background(), obj) })
	}
	waitForAccess(t, writer, "", "patch", v1alpha1.GroupVersion.Group, "gpupools")
	patchStatus := func(c client.Client) error {
		body := mustJSON(map[string]any{"status": map[string]any{"sizes": []string{"1Gi"}}})
		return c.Status().Patch(ctx, &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: testPoolB}}, client.RawPatch(types.MergePatchType, body), client.DryRunAll)
	}
	wantDeniedWith(t, "a role holder writes the status", patchStatus(clientAs(t, rest.ImpersonationConfig{UserName: writer, Groups: []string{"system:authenticated"}})),
		gpupoolStatusDenial)
	wantAllowed(t, "the controller writes the status", patchStatus(controller))
	wantAllowed(t, "a cluster administrator writes the status", patchStatus(adminClient))
}

// gpupoolMetaDenial and gputeamMetaDenial are the refusals of
// gpupool-write-protection and gputeam-write-protection for the portal.
const (
	gpupoolMetaDenial = "the GPU portal may not change the owner references or finalizers of a GPUPool: only cluster administrators may"
	gputeamMetaDenial = "the GPU portal may not set or change the owner references or finalizers of a GPUTeam: only cluster administrators may"
)

// TestPolicyPortalMetadataWrites: the portal edits the spec of a GPUPool and
// a GPUTeam (and creates a team's object), but its ServiceAccount may not set
// or change an owner reference (the garbage collector would delete the object)
// or a finalizer (an administrator's delete would hang), whatever its
// ClusterRole grants; a finalizer an administrator put there stays when the
// portal writes the spec; cluster administrators keep full control. The
// writes are dry runs except the administrator's own set-up.
func TestPolicyPortalMetadataWrites(t *testing.T) {
	waitPoolSizes(t)
	ctx := testCtx(t)
	dry := client.DryRunAll
	portal := clientAs(t, portalIdentity)
	waitForAccess(t, portalSA, "", "update", v1alpha1.GroupVersion.Group, "gputeams")
	waitForAccess(t, portalSA, "", "update", v1alpha1.GroupVersion.Group, "gpupools")
	owner := []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "owner", UID: "1234"}}
	hold := []string{"example.com/hold"}

	// GPUTeam: create.
	newTeam := func() *v1alpha1.GPUTeam {
		return &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: "meta-team"}, Spec: v1alpha1.GPUTeamSpec{Team: "meta-team", Enabled: true}}
	}
	wantAllowed(t, "the portal creates a GPUTeam", portal.Create(ctx, newTeam(), dry))
	withFinalizer := newTeam()
	withFinalizer.Finalizers = hold
	wantDeniedWith(t, "the portal creates a GPUTeam with a finalizer", portal.Create(ctx, withFinalizer, dry), gputeamMetaDenial)
	withOwner := newTeam()
	withOwner.OwnerReferences = owner
	wantDeniedWith(t, "the portal creates a GPUTeam with an owner reference", portal.Create(ctx, withOwner, dry), gputeamMetaDenial)
	wantAllowed(t, "a cluster administrator creates a GPUTeam with a finalizer", adminClient.Create(ctx, withFinalizer.DeepCopy(), dry))

	// GPUTeam: update, on an object an administrator made.
	team := newTeam()
	if err := adminClient.Create(ctx, team); err != nil {
		t.Fatal(err)
	}
	// A patch of this very team (its UID): a write of the controller in between is
	// no conflict. Nobody else puts a finalizer on a GPUTeam.
	finalizers := func(ctx context.Context, f []string) error {
		patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": team.UID, "finalizers": f}})
		if err != nil {
			return err
		}
		return adminClient.Patch(ctx, team.DeepCopy(), client.RawPatch(types.MergePatchType, patch))
	}
	t.Cleanup(func() {
		if err := finalizers(context.Background(), nil); err != nil {
			t.Errorf("clean up: take the finalizer off: %v", err)
		}
		if err := adminClient.Delete(context.Background(), team, client.Preconditions{UID: &team.UID}); err != nil {
			t.Errorf("clean up: delete the GPUTeam: %v", err)
		}
	})
	// The controller may write the team between the read and the write: re-read on a
	// conflict so the request reaches the policy instead of failing on the resource version.
	update := func(c client.Client, change func(*v1alpha1.GPUTeam)) error {
		return retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var cur v1alpha1.GPUTeam
			if err := c.Get(ctx, client.ObjectKeyFromObject(team), &cur); err != nil {
				return err
			}
			change(&cur)
			return c.Update(ctx, &cur, dry)
		})
	}
	spec := func(g *v1alpha1.GPUTeam) { g.Spec.Enabled = false }
	wantAllowed(t, "the portal updates the spec of a GPUTeam", update(portal, spec))
	wantDeniedWith(t, "the portal adds a finalizer to a GPUTeam", update(portal, func(g *v1alpha1.GPUTeam) { g.Finalizers = hold }), gputeamMetaDenial)
	wantDeniedWith(t, "the portal adds an owner reference to a GPUTeam",
		update(portal, func(g *v1alpha1.GPUTeam) { g.OwnerReferences = owner }), gputeamMetaDenial)
	wantAllowed(t, "a cluster administrator adds a finalizer to a GPUTeam", update(adminClient, func(g *v1alpha1.GPUTeam) { g.Finalizers = hold }))
	// An administrator's finalizer stays when the portal writes the spec; removing it is refused.
	if err := finalizers(ctx, hold); err != nil {
		t.Fatal(err)
	}
	wantAllowed(t, "the portal updates the spec of a GPUTeam that has an administrator's finalizer", update(portal, spec))
	wantDeniedWith(t, "the portal removes an administrator's finalizer from a GPUTeam",
		update(portal, func(g *v1alpha1.GPUTeam) { g.Finalizers = nil }), gputeamMetaDenial)

	// GPUPool: update (the controller made the objects of the listed pools).
	pool := client.ObjectKey{Name: testPoolB}
	updatePool := func(c client.Client, change func(*v1alpha1.GPUPool)) error {
		return retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var cur v1alpha1.GPUPool
			if err := c.Get(ctx, pool, &cur); err != nil {
				return err
			}
			change(&cur)
			return c.Update(ctx, &cur, dry)
		})
	}
	wantAllowed(t, "the portal updates the spec of a GPUPool", updatePool(portal, func(g *v1alpha1.GPUPool) { g.Spec.DisplayName = "Mine" }))
	wantDeniedWith(t, "the portal adds a finalizer to a GPUPool",
		updatePool(portal, func(g *v1alpha1.GPUPool) { g.Finalizers = hold }), gpupoolMetaDenial)
	wantDeniedWith(t, "the portal adds an owner reference to a GPUPool",
		updatePool(portal, func(g *v1alpha1.GPUPool) { g.OwnerReferences = owner }), gpupoolMetaDenial)
	wantAllowed(t, "a cluster administrator adds a finalizer to a GPUPool",
		updatePool(adminClient, func(g *v1alpha1.GPUPool) { g.Finalizers = hold }))
}
