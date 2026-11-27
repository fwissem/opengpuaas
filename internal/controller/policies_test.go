package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// These tests exercise the admission policies and roles of deploy/base,
// which installPolicies puts in place before the suite starts.

const (
	// testWorkloadsRole grants what the default edit role grants on claims,
	// templates and pods (phase 0, check 4), so a denial in these tests comes
	// from the admission policies and not from RBAC.
	testWorkloadsRole = "envtest-workloads"
	// gpuAssignmentsEditRole is the role aggregated into edit and admin.
	gpuAssignmentsEditRole = "dra-gpu-portal-gpuassignments-edit"
)

var (
	aliceIdentity  = rest.ImpersonationConfig{UserName: "alice", Groups: []string{"system:authenticated"}}
	portalIdentity = rest.ImpersonationConfig{
		UserName: portalSA,
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:dra-gpu-portal"},
	}
)

// createTestRoles creates testWorkloadsRole.
func createTestRoles(ctx context.Context) error {
	role := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: testWorkloadsRole},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"resource.k8s.io"}, Resources: []string{"resourceclaims", "resourceclaimtemplates"}, Verbs: []string{"*"}},
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"*"}},
		},
	}
	if err := adminClient.Create(ctx, role); err != nil {
		return fmt.Errorf("create role %s: %w", role.Name, err)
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

var portalSubject = rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "dra-gpu-portal-portal", Namespace: "dra-gpu-portal"}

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

// canI asks the API server whether user may do verb on GPUAssignments (or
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
		sar.Spec.Groups = append(sar.Spec.Groups, "system:serviceaccounts", "system:serviceaccounts:dra-gpu-portal")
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

// policyNamespace creates a namespace the gpuassignment-policy binding
// applies to, opted in when optIn, where alice has the edit role's rights on
// claims, pods and GPUAssignments and the portal may write GPUAssignments.
func policyNamespace(t *testing.T, optIn bool, annotations map[string]string) string {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "pol-" + randomSuffix(t),
		Labels:      map[string]string{policyTestLabel: "true"},
		Annotations: annotations,
	}}
	if optIn {
		ns.Labels[testOptInLabel] = "true"
	}
	if err := adminClient.Create(testCtx(t), ns); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	bindClusterRole(t, ns.Name, testWorkloadsRole, userSubject("alice"))
	bindClusterRole(t, ns.Name, gpuAssignmentsEditRole, userSubject("alice"))
	bindClusterRole(t, ns.Name, gpuAssignmentsEditRole, portalSubject)
	waitForAccess(t, "alice", ns.Name, "create", "resource.k8s.io", "resourceclaims")
	waitForAccess(t, "alice", ns.Name, "create", v1alpha1.GroupVersion.Group, "gpuassignments")
	waitForAccess(t, portalSA, ns.Name, "update", v1alpha1.GroupVersion.Group, "gpuassignments")
	return ns.Name
}

func setOptIn(t *testing.T, ns string, optIn bool) {
	t.Helper()
	ctx := testCtx(t)
	var obj corev1.Namespace
	if err := adminClient.Get(ctx, client.ObjectKey{Name: ns}, &obj); err != nil {
		t.Fatal(err)
	}
	if optIn {
		obj.Labels[testOptInLabel] = "true"
	} else {
		delete(obj.Labels, testOptInLabel)
	}
	if err := adminClient.Update(ctx, &obj); err != nil {
		t.Fatalf("change opt-in of %s: %v", ns, err)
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

func plainAssignment(ns, name string, d time.Duration) *v1alpha1.GPUAssignment {
	return &v1alpha1.GPUAssignment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: v1alpha1.GPUAssignmentSpec{
			Memory:   resource.MustParse("20Gi"),
			Duration: metav1.Duration{Duration: d},
		},
	}
}

// fakeAssignment is an owner for objects the controller would create. It is
// never stored, so the running controller has nothing to reconcile.
func fakeAssignment(t *testing.T, ns string) *v1alpha1.GPUAssignment {
	t.Helper()
	return &v1alpha1.GPUAssignment{
		TypeMeta:   metav1.TypeMeta{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUAssignment"},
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

func TestPolicyUserCannotWriteGPUClaims(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	on := policyNamespace(t, true, nil)
	off := policyNamespace(t, false, nil)

	wantDenied(t, "claim create in an opted-in namespace", alice.Create(ctx, plainClaim(on, "mine")), denyMessage)
	wantDenied(t, "template create in an opted-in namespace", alice.Create(ctx, plainTemplate(on, "mine")), denyMessage)

	// Objects that exist already, made by an allowed writer.
	claim, tmpl := plainClaim(on, "existing"), plainTemplate(on, "existing")
	for _, obj := range []client.Object{claim, tmpl} {
		if err := k8sClient.Create(ctx, obj); err != nil {
			t.Fatalf("create %T: %v", obj, err)
		}
	}
	for _, obj := range []client.Object{claim, tmpl} {
		edited := obj.DeepCopyObject().(client.Object)
		edited.SetLabels(map[string]string{"edited": "true"})
		wantDenied(t, fmt.Sprintf("%T update in an opted-in namespace", obj), alice.Update(ctx, edited), denyMessage)
		wantDenied(t, fmt.Sprintf("%T delete in an opted-in namespace", obj), alice.Delete(ctx, obj), denyMessage)
	}

	// Outside opted-in namespaces the policy stays out of the way.
	claim, tmpl = plainClaim(off, "mine"), plainTemplate(off, "mine")
	for _, obj := range []client.Object{claim, tmpl} {
		wantAllowed(t, fmt.Sprintf("%T create in a namespace not opted in", obj), alice.Create(ctx, obj))
		obj.SetLabels(map[string]string{"edited": "true"})
		wantAllowed(t, fmt.Sprintf("%T update in a namespace not opted in", obj), alice.Update(ctx, obj))
		wantAllowed(t, fmt.Sprintf("%T delete in a namespace not opted in", obj), alice.Delete(ctx, obj))
	}
}

func TestPolicyUserCannotTouchAllocationPod(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	on := policyNamespace(t, true, nil)

	pod := plainPod(on, "alloc")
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
	wantDenied(t, "delete of an allocation pod", alice.Delete(ctx, pod), denyMessage)

	own := plainPod(on, "own")
	own.Labels = map[string]string{LabelRole: RoleAllocation}
	wantDenied(t, "create of a pod with the allocation label", alice.Create(ctx, own, client.DryRunAll), denyMessage)

	// An ordinary pod is not the policy's business.
	own = plainPod(on, "own")
	wantAllowed(t, "create of an ordinary pod", alice.Create(ctx, own))
	own.Labels = map[string]string{LabelRole: RoleAllocation}
	wantDenied(t, "adding the allocation label", alice.Update(ctx, own), denyMessage)
	wantAllowed(t, "delete of an ordinary pod", alice.Delete(ctx, plainPod(on, "own")))
}

// conformingPod is an allocation pod as the controller builds it.
func conformingPod(t *testing.T, ns string) *corev1.Pod {
	t.Helper()
	ga := fakeAssignment(t, ns)
	pod := buildAllocationPod(ga, ClaimName(ga.Name), testImage)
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

	wantAllowed(t, "conforming allocation pod", controller.Create(ctx, conformingPod(t, on), client.DryRunAll))

	cases := []struct {
		name   string
		mutate func(*corev1.Pod)
		want   string
	}{
		{"namespace not opted in", func(p *corev1.Pod) { p.Namespace = off }, "may create pods only in namespaces labelled gaas/enabled=true, and " + off + " is not"},
		{"no allocation label", func(p *corev1.Pod) { delete(p.Labels, LabelRole) }, "must carry the label gaas.dra-gpu-portal.io/role=allocation"},
		{"no owner reference", func(p *corev1.Pod) { p.OwnerReferences = nil }, "exactly one owner reference"},
		{"second owner reference", func(p *corev1.Pod) {
			p.OwnerReferences = append(p.OwnerReferences, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "11111111-0000-0000-0000-000000000000"})
		}, "exactly one owner reference"},
		{"owner not a GPUAssignment", func(p *corev1.Pod) {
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
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := conformingPod(t, on)
			tc.mutate(pod)
			wantDenied(t, tc.name, controller.Create(testCtx(t), pod, client.DryRunAll), tc.want)
		})
	}
}

func TestPolicyControllerPodDelete(t *testing.T) {
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	on := policyNamespace(t, true, nil)
	off := policyNamespace(t, false, nil)

	labelled := plainPod(on, "labelled")
	labelled.Labels = map[string]string{LabelRole: RoleAllocation}
	owned := plainPod(on, "owned")
	ga := fakeAssignment(t, on)
	if err := controllerutil.SetControllerReference(ga, owned, testScheme); err != nil {
		t.Fatal(err)
	}
	other := plainPod(on, "other")
	// The same three in a namespace that is not (or no longer) opted in.
	labelledOff := labelled.DeepCopy()
	labelledOff.Namespace = off
	ownedOff := plainPod(off, "owned")
	if err := controllerutil.SetControllerReference(fakeAssignment(t, off), ownedOff, testScheme); err != nil {
		t.Fatal(err)
	}
	otherOff := plainPod(off, "other")
	for _, p := range []*corev1.Pod{labelled, owned, other, labelledOff, ownedOff, otherOff} {
		if err := k8sClient.Create(ctx, p); err != nil {
			t.Fatalf("create pod %s/%s: %v", p.Namespace, p.Name, err)
		}
	}

	wantAllowed(t, "delete of a labelled allocation pod", controller.Delete(ctx, labelled, client.DryRunAll))
	wantAllowed(t, "delete of an unlabelled pod controlled by a GPUAssignment", controller.Delete(ctx, owned, client.DryRunAll))
	wantDenied(t, "delete of another pod", controller.Delete(ctx, other, client.DryRunAll), "may delete only allocation pods")
	// Deletion does not depend on the opt-in, so a release still works after
	// the namespace was opted out; the label check still applies.
	wantAllowed(t, "delete of a labelled allocation pod, not opted in", controller.Delete(ctx, labelledOff, client.DryRunAll))
	wantAllowed(t, "delete of a pod controlled by a GPUAssignment, not opted in", controller.Delete(ctx, ownedOff, client.DryRunAll))
	wantDenied(t, "delete of another pod, not opted in", controller.Delete(ctx, otherOff, client.DryRunAll), "may delete only allocation pods")
}

func TestPolicyControllerClaimCreateDelete(t *testing.T) {
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	on := policyNamespace(t, true, nil)
	off := policyNamespace(t, false, nil)

	labelled := plainClaim(on, "labelled")
	labelled.Labels = map[string]string{LabelPartOf: PartOfValue}
	wantAllowed(t, "create of a labelled claim", controller.Create(ctx, labelled.DeepCopy(), client.DryRunAll))
	wantDenied(t, "create of an unlabelled claim", controller.Create(ctx, plainClaim(on, "plain"), client.DryRunAll),
		"may create and delete only claims labelled app.kubernetes.io/part-of=dra-gpu-portal")
	labelledOff := labelled.DeepCopy()
	labelledOff.Namespace = off
	wantDenied(t, "create in a namespace not opted in", controller.Create(ctx, labelledOff.DeepCopy(), client.DryRunAll),
		"may create claims only in namespaces labelled gaas/enabled=true, and "+off+" is not")

	plain := plainClaim(on, "plain")
	plainOff := plainClaim(off, "plain")
	for _, c := range []*resourcev1.ResourceClaim{labelled, plain, labelledOff, plainOff} {
		if err := k8sClient.Create(ctx, c); err != nil {
			t.Fatalf("create claim %s/%s: %v", c.Namespace, c.Name, err)
		}
	}
	wantAllowed(t, "delete of a labelled claim", controller.Delete(ctx, labelled, client.DryRunAll))
	wantDenied(t, "delete of an unlabelled claim", controller.Delete(ctx, plain, client.DryRunAll), "only claims labelled")
	wantAllowed(t, "delete of a labelled claim, not opted in", controller.Delete(ctx, labelledOff, client.DryRunAll))
	wantDenied(t, "delete of an unlabelled claim, not opted in", controller.Delete(ctx, plainOff, client.DryRunAll), "only claims labelled")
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
	claim := buildClaim(ga, testDeviceClass, testDriver)
	claim.Labels = nil
	if err := controllerutil.SetControllerReference(ga, claim, testScheme); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Create(testCtx(t), claim); err != nil {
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
			"may add only GPUAssignment entries to status.reservedFor"},
		{"add another assignment's entry", []jsonPatchOp{{Op: "add", Path: "/status/reservedFor/-", Value: reservationEntry(other)}},
			"only the GPUAssignment that controls the claim"},
		{"remove the pod entry", []jsonPatchOp{{Op: "remove", Path: "/status/reservedFor/0"}},
			"may remove only GPUAssignment entries from status.reservedFor"},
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
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "dra-gpu-portal-controller", Namespace: "dra-gpu-portal"}},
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
		unallocated := buildClaim(other, testDeviceClass, testDriver)
		unallocated.Labels = nil
		if err := k8sClient.Create(testCtx(t), unallocated); err != nil {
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
		if c.Status.Allocation != nil || len(c.Status.ReservedFor) != 0 {
			t.Errorf("after release: allocation=%v reservedFor=%v", c.Status.Allocation != nil, c.Status.ReservedFor)
		}
	})
}

// TestPolicyControllerReleaseOutsideOptIn: the claim status rules do not
// depend on the opt-in, so the controller can release a claim after its
// namespace was opted out.
func TestPolicyControllerReleaseOutsideOptIn(t *testing.T) {
	controller := clientAs(t, controllerIdentity)
	off := policyNamespace(t, false, nil)
	ga := fakeAssignment(t, off)
	claim := buildClaim(ga, testDeviceClass, testDriver)
	claim.Labels = nil
	if err := controllerutil.SetControllerReference(ga, claim, testScheme); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Create(testCtx(t), claim); err != nil {
		t.Fatalf("create claim: %v", err)
	}
	// Allocated and reserved for the assignment, as before the opt-out.
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
			Results: []resourcev1.DeviceRequestAllocationResult{{Request: RequestName, Driver: testDriver, Pool: "node-a", Device: "gpu-0-partition-0"}},
		}}
		c.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{reservationEntry(ga)}
	})
	c, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}
	data, err := releasePatch(c, 0)
	if err != nil {
		t.Fatal(err)
	}
	wantAllowed(t, "release in a namespace not opted in", controller.Status().Patch(testCtx(t), c, client.RawPatch(types.JSONPatchType, data)))
	if c.Status.Allocation != nil || len(c.Status.ReservedFor) != 0 {
		t.Errorf("after release: allocation=%v reservedFor=%v", c.Status.Allocation != nil, c.Status.ReservedFor)
	}
}

func TestPolicyGPUAssignmentCreate(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	portal := clientAs(t, portalIdentity)
	plain := policyNamespace(t, true, nil)
	limited := policyNamespace(t, true, map[string]string{"gaas.dra-gpu-portal.io/max-duration": "24h"})
	broken := policyNamespace(t, true, map[string]string{"gaas.dra-gpu-portal.io/max-duration": "a week"})
	off := policyNamespace(t, false, nil)

	cases := []struct {
		name   string
		c      client.Client
		ns     string
		mutate func(*v1alpha1.GPUAssignment)
		want   string // empty: allowed
	}{
		{"namespace not opted in", alice, off, nil,
			"namespace " + off + " is not enabled for GPU assignments: ask an administrator to label it gaas/enabled=true"},
		{"above the namespace maximum", alice, limited, func(g *v1alpha1.GPUAssignment) { g.Spec.Duration.Duration = 25 * time.Hour },
			"spec.duration 25h0m0s exceeds the maximum of 24h allowed in namespace " + limited + ": request a shorter duration"},
		{"at the namespace maximum", alice, limited, func(g *v1alpha1.GPUAssignment) { g.Spec.Duration.Duration = 24 * time.Hour }, ""},
		{"above the default maximum", alice, plain, func(g *v1alpha1.GPUAssignment) { g.Spec.Duration.Duration = testMaxDuration + time.Hour },
			"spec.duration 169h0m0s exceeds the maximum of 168h"},
		{"at the default maximum", alice, plain, func(g *v1alpha1.GPUAssignment) { g.Spec.Duration.Duration = testMaxDuration }, ""},
		{"malformed namespace maximum", alice, broken, nil, "(a week) is not a valid duration such as 72h"},
		{"another device class", alice, plain, func(g *v1alpha1.GPUAssignment) { g.Spec.DeviceClassName = "other.example.com" },
			"spec.deviceClassName other.example.com is not offered by the GPU portal: leave it empty or set it to " + testDeviceClass},
		{"the offered device class", alice, plain, func(g *v1alpha1.GPUAssignment) { g.Spec.DeviceClassName = testDeviceClass }, ""},
		{"another requester", alice, plain, func(g *v1alpha1.GPUAssignment) { g.Spec.Requester = "bob" },
			"spec.requester must be your own user name (alice) or be left empty, not bob"},
		{"own requester", alice, plain, func(g *v1alpha1.GPUAssignment) { g.Spec.Requester = "alice" }, ""},
		{"no requester", alice, plain, nil, ""},
		{"requester set by the portal", portal, plain, func(g *v1alpha1.GPUAssignment) { g.Spec.Requester = "bob" }, ""},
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

// updateAs applies mutate to the latest version of ga and updates it as c.
func updateAs(ctx context.Context, c client.Client, ga *v1alpha1.GPUAssignment, mutate func(*v1alpha1.GPUAssignment)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur := &v1alpha1.GPUAssignment{}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), cur); err != nil {
			return err
		}
		mutate(cur)
		return c.Update(ctx, cur)
	})
}

// createWithFinalizer creates ga as c and waits for the controller's
// finalizer, which the controller adds with a metadata-only update.
func createWithFinalizer(t *testing.T, c client.Client, ga *v1alpha1.GPUAssignment) {
	t.Helper()
	if err := c.Create(testCtx(t), ga); err != nil {
		t.Fatalf("create assignment: %v", err)
	}
	waitForAssignment(t, ga, "controller's finalizer added", func(g *v1alpha1.GPUAssignment) bool {
		return controllerutil.ContainsFinalizer(g, Finalizer)
	})
}

func TestPolicyGPUAssignmentUpdate(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	portal := clientAs(t, portalIdentity)
	ns := policyNamespace(t, true, nil)
	ga := plainAssignment(ns, "renew", time.Hour)
	ga.Spec.Requester = "alice"
	createWithFinalizer(t, alice, ga)

	ctx := testCtx(t)
	wantDenied(t, "requester change by the user", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUAssignment) { g.Spec.Requester = "bob" }),
		`spec.requester cannot be changed: keep it as "alice"`)
	wantDenied(t, "renewal above the maximum", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUAssignment) {
		g.Spec.Duration.Duration = testMaxDuration + time.Hour
	}), "exceeds the maximum of 168h")
	wantAllowed(t, "renewal within the maximum", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUAssignment) { g.Spec.Duration.Duration = 2 * time.Hour }))
	wantAllowed(t, "requester change by the portal", updateAs(ctx, portal, ga, func(g *v1alpha1.GPUAssignment) { g.Spec.Requester = "bob" }))
}

// TestPolicyGPUAssignmentAfterOptOut: once the namespace is opted out, the
// spec of an admitted assignment can no longer change, but metadata can, so
// the controller can still add and remove its finalizer.
func TestPolicyGPUAssignmentAfterOptOut(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	ga := plainAssignment(ns, "opted-out", time.Hour)
	createWithFinalizer(t, alice, ga)
	setOptIn(t, ns, false)

	ctx := testCtx(t)
	eventually(t, waitTimeout, "renewal denied after opt-out", func(ctx context.Context) (bool, string) {
		err := updateAs(ctx, alice, ga, func(g *v1alpha1.GPUAssignment) { g.Spec.Duration.Duration = 2 * time.Hour })
		return err != nil && strings.Contains(err.Error(), "is not enabled for GPU assignments"), fmt.Sprint(err)
	})
	wantAllowed(t, "metadata change after opt-out", updateAs(ctx, alice, ga, func(g *v1alpha1.GPUAssignment) {
		g.Labels = map[string]string{"team": "a"}
	}))
}

// TestPolicyReleaseFinalizer: only the controller removes the release
// finalizer, so a user cannot delete an assignment past its release.
func TestPolicyReleaseFinalizer(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	controller := clientAs(t, controllerIdentity)
	ns := policyNamespace(t, true, nil)
	ga := plainAssignment(ns, "held", time.Hour)
	createWithFinalizer(t, alice, ga)

	// update applies mutate to the latest version and sends it as c, as a dry run.
	update := func(c client.Client, mutate func(*v1alpha1.GPUAssignment)) error {
		ctx := testCtx(t)
		cur, err := getAssignment(ctx, ga)
		if err != nil {
			t.Fatal(err)
		}
		mutate(cur)
		return c.Update(ctx, cur, client.DryRunAll)
	}
	const denial = "the finalizer gaas.dra-gpu-portal.io/release is managed by the GPU portal controller and cannot be removed"
	wantDenied(t, "user removes the release finalizer", update(alice, func(g *v1alpha1.GPUAssignment) {
		controllerutil.RemoveFinalizer(g, Finalizer)
	}), denial)
	wantDenied(t, "user clears all finalizers", update(alice, func(g *v1alpha1.GPUAssignment) {
		g.Finalizers = nil
	}), denial)
	wantAllowed(t, "user adds another finalizer", update(alice, func(g *v1alpha1.GPUAssignment) {
		controllerutil.AddFinalizer(g, "example.com/other")
	}))
	wantAllowed(t, "controller removes the release finalizer", update(controller, func(g *v1alpha1.GPUAssignment) {
		controllerutil.RemoveFinalizer(g, Finalizer)
	}))

	// The real release: the user deletes, the controller cleans up and lets go.
	if err := alice.Delete(testCtx(t), ga); err != nil {
		t.Fatalf("delete assignment: %v", err)
	}
	eventually(t, waitTimeout, "assignment released and gone", func(ctx context.Context) (bool, string) {
		_, err := getAssignment(ctx, ga)
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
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
		got, err := canI(testCtx(t), user, ns, c.verb, v1alpha1.GroupVersion.Group, "gpuassignments", c.sub)
		if err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("%s may %s gpuassignments %s in %q: got %v, want %v", user, c.verb, c.sub, ns, got, c.want)
		}
	}
}

// TestEditRoleGrantsGPUAssignments binds alice to the default edit role and
// checks that the aggregated rules let her create an assignment but not
// write its status. envtest runs the API server with the RBAC authorizer.
func TestEditRoleGrantsGPUAssignments(t *testing.T) {
	aggregateRole(t, "edit")
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "edit-" + randomSuffix(t),
		Labels: map[string]string{policyTestLabel: "true", testOptInLabel: "true"},
	}}
	if err := adminClient.Create(testCtx(t), ns); err != nil {
		t.Fatal(err)
	}
	bindClusterRole(t, ns.Name, "edit", userSubject("alice"))
	waitForAccess(t, "alice", ns.Name, "create", v1alpha1.GroupVersion.Group, "gpuassignments")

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
		ObjectMeta: metav1.ObjectMeta{GenerateName: "gaas-admin-"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "gaas-admin"},
		Subjects:   []rbacv1.Subject{userSubject("gwen")},
	}
	if err := adminClient.Create(testCtx(t), crb); err != nil {
		t.Fatal(err)
	}
	waitForAccess(t, "victor", ns, "list", v1alpha1.GroupVersion.Group, "gpuassignments")
	waitForAccess(t, "gwen", "", "list", v1alpha1.GroupVersion.Group, "gpuassignments")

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
