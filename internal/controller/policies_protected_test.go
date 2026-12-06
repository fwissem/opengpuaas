package controller

import (
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// adminAccessNamespace is a policy test namespace labelled for admin access,
// as Kubernetes requires for a claim with adminAccess: true.
func adminAccessNamespace(t *testing.T) string {
	t.Helper()
	ns := policyNamespace(t, true, nil)
	var obj corev1.Namespace
	if err := adminClient.Get(testCtx(t), client.ObjectKey{Name: ns}, &obj); err != nil {
		t.Fatal(err)
	}
	obj.Labels["resource.kubernetes.io/admin-access"] = "true"
	if err := adminClient.Update(testCtx(t), &obj); err != nil {
		t.Fatalf("label namespace %s for admin access: %v", ns, err)
	}
	return ns
}

// classClaim is a claim of one exact request per class, each asking admin
// access as admin says.
func classClaim(ns, name string, requests ...classRequest) *resourcev1.ResourceClaim {
	c := plainClaim(ns, name)
	c.Spec.Devices.Requests = nil
	for i, r := range requests {
		req := resourcev1.DeviceRequest{Name: fmt.Sprintf("r%d", i), Exactly: &resourcev1.ExactDeviceRequest{
			DeviceClassName: r.class, AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 1,
		}}
		if r.admin {
			req.Exactly.AdminAccess = ptr.To(true)
		}
		c.Spec.Devices.Requests = append(c.Spec.Devices.Requests, req)
	}
	return c
}

type classRequest struct {
	class string
	admin bool
}

// TestPolicyProtectedClasses (decision 48): no user claims through a
// protected class, by claim, template or extended resource; a claim or
// template whose every request asks admin access passes for a protected
// class, never for a pool; a mixed one stays refused; and the controller,
// which the user-side policies let through, may still claim from the pools
// only.
func TestPolicyProtectedClasses(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	ns := adminAccessNamespace(t)
	protected := classRequest{class: testProtectedClass}
	protectedAdmin := classRequest{class: testProtectedClass, admin: true}

	refused := map[string]*resourcev1.ResourceClaim{
		"a claim on the protected class":                       classClaim(ns, "prot", protected),
		"a claim alternative on the protected class":           firstAvailableOn(ns, "prot-alt", testProtectedClass),
		"an admin-access claim on a pool":                      classClaim(ns, "pool-admin", classRequest{class: testDeviceClass, admin: true}),
		"admin access and a plain request, protected":          classClaim(ns, "mixed-prot", protectedAdmin, protected),
		"admin access protected and a plain request on a pool": classClaim(ns, "mixed-pool", protectedAdmin, classRequest{class: testDeviceClass}),
		"admin access protected and a plain other class":       classClaim(ns, "mixed-other", protectedAdmin, classRequest{class: "other.example.com"}),
	}
	// Admin access only, but with a device configuration or a constraint:
	// refused (security review of #159, M2), since a driver may apply a
	// configuration to the whole device another team holds.
	withConfig := classClaim(ns, "admin-config", protectedAdmin)
	withConfig.Spec.Devices.Config = []resourcev1.DeviceClaimConfiguration{{
		DeviceConfiguration: resourcev1.DeviceConfiguration{Opaque: &resourcev1.OpaqueDeviceConfiguration{
			Driver: testDriver, Parameters: runtime.RawExtension{Raw: []byte(`{"sharing":"timeSlicing"}`)},
		}},
	}}
	refused["an admin-access claim with a configuration"] = withConfig
	withConstraint := classClaim(ns, "admin-constraint", protectedAdmin, protectedAdmin)
	withConstraint.Spec.Devices.Constraints = []resourcev1.DeviceConstraint{{MatchAttribute: ptr.To(resourcev1.FullyQualifiedName(testDriver + "/model"))}}
	refused["an admin-access claim with a constraint"] = withConstraint
	for what, c := range refused {
		wantDenied(t, what, alice.Create(ctx, c, client.DryRunAll), denyMessage)
		wantDenied(t, what+" (template)", alice.Create(ctx, templateOf(c), client.DryRunAll), denyMessage)
	}
	if err := alice.Create(ctx, classClaim(ns, "named", protected), client.DryRunAll); err == nil || !strings.Contains(err.Error(), "(protected DeviceClasses: "+testProtectedClass+")") {
		t.Errorf("the refusal does not name the protected classes: %v", err)
	}

	// Admin access only, on the protected class: the GPU Operator's
	// monitoring claims and templates.
	adminOnly := classClaim(ns, "admin", protectedAdmin, protectedAdmin)
	wantAllowed(t, "an admin-access claim on the protected class", alice.Create(ctx, adminOnly, client.DryRunAll))
	wantAllowed(t, "an admin-access template on the protected class", alice.Create(ctx, templateOf(adminOnly), client.DryRunAll))
	// Admin access to every device of the class (allocationMode All) passes
	// too: admin access allocates nothing, and this is the shape of a
	// monitoring agent's claim (pinned on purpose; decision 48).
	all := classClaim(ns, "admin-all", protectedAdmin)
	all.Spec.Devices.Requests[0].Exactly.AllocationMode = resourcev1.DeviceAllocationModeAll
	all.Spec.Devices.Requests[0].Exactly.Count = 0
	wantAllowed(t, "an admin-access claim on every device of the protected class", alice.Create(ctx, all, client.DryRunAll))
	// A claim that requests nothing names no class: allowed.
	wantAllowed(t, "a claim without requests", alice.Create(ctx, classClaim(ns, "nothing"), client.DryRunAll))

	// Another class stays the user's business.
	wantAllowed(t, "a claim on another class", alice.Create(ctx, otherClassClaim(ns, "other"), client.DryRunAll))

	// Extended resources have no admin access: refused.
	pod := plainPod(ns, "ext")
	pod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
		corev1.ResourceName("deviceclass.resource.kubernetes.io/" + testProtectedClass): resource.MustParse("1"),
	}
	wantDenied(t, "a pod asking the protected class as an extended resource", alice.Create(ctx, pod, client.DryRunAll),
		"GPUs are requested through a GPUReservation, not through pod resources")
	wantDenied(t, "the extended-resource refusal names the protected classes", alice.Create(ctx, pod, client.DryRunAll),
		"(protected DeviceClasses: "+testProtectedClass+")")

	// The controller passes the user-side policies, but
	// controller-restrictions-claims keeps it to the pools.
	controller := clientAs(t, controllerIdentity)
	c := conformingClaim(t, ns)
	c.Spec.Devices.Requests[0].Exactly.DeviceClassName = testProtectedClass
	wantDenied(t, "the controller claims through the protected class", controller.Create(ctx, c, client.DryRunAll),
		"must request one of the pools "+testPoolList)
}

// firstAvailableOn is a claim whose second alternative names class.
func firstAvailableOn(ns, name, class string) *resourcev1.ResourceClaim {
	c := plainClaim(ns, name)
	c.Spec.Devices.Requests[0].Exactly = nil
	c.Spec.Devices.Requests[0].FirstAvailable = []resourcev1.DeviceSubRequest{
		{Name: SubRequestPreferred, DeviceClassName: "other.example.com", AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 1},
		{Name: SubRequestAny, DeviceClassName: class, AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 1},
	}
	return c
}

// TestPolicyBreakGlass (decision 48, round 3 of #159): whoever may update
// the claim policies (and so could disable them) may update and delete a
// claim or template of a pool or a protected class, so that a cluster
// administrator is never locked out of a stuck object; nobody else may; and
// creating one stays refused for both, but for the admin-access shape.
// Claim and template specs are immutable, so an update cannot widen what
// an object requests.
func TestPolicyBreakGlass(t *testing.T) {
	ctx := testCtx(t)
	ns := policyNamespace(t, false, nil)
	bindClusterRole(t, ns, testWorkloadsRole, userSubject(policyAdminIdentity.UserName))
	waitForAccess(t, policyAdminIdentity.UserName, ns, "delete", "resource.k8s.io", "resourceclaimtemplates")
	alice := clientAs(t, aliceIdentity)
	breakGlass := clientAs(t, policyAdminIdentity)

	protected := classRequest{class: testProtectedClass}
	objects := []client.Object{
		plainClaim(ns, "bg-pool"), plainTemplate(ns, "bg-pool"),
		classClaim(ns, "bg-prot", protected), templateOf(classClaim(ns, "bg-prot", protected)),
	}
	for _, obj := range objects {
		if err := k8sClient.Create(ctx, obj); err != nil {
			t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
		}
		what := fmt.Sprintf("%T %s", obj, obj.GetName())
		edited := obj.DeepCopyObject().(client.Object)
		edited.SetLabels(map[string]string{"edited": "true"})
		wantDenied(t, "a user updates "+what, alice.Update(ctx, edited.DeepCopyObject().(client.Object), client.DryRunAll), denyMessage)
		wantDenied(t, "a user deletes "+what, alice.Delete(ctx, obj, client.DryRunAll), denyMessage)
		wantAllowed(t, "the break-glass identity updates "+what, breakGlass.Update(ctx, edited, client.DryRunAll))
		wantAllowed(t, "the break-glass identity deletes "+what, breakGlass.Delete(ctx, obj))
	}
	wantDenied(t, "the break-glass identity creates a pool claim", breakGlass.Create(ctx, plainClaim(ns, "bg-new"), client.DryRunAll), denyMessage)
	wantDenied(t, "the break-glass identity creates a protected template",
		breakGlass.Create(ctx, templateOf(classClaim(ns, "bg-new", protected)), client.DryRunAll), denyMessage)

	// The spec of a template cannot change (nor a claim's, see
	// TestPolicyUserCannotWriteGPUClaims): the API server refuses it before
	// any policy, so the break-glass update cannot widen a request.
	tmpl := templateOf(otherClassClaim(ns, "immutable"))
	if err := adminClient.Create(ctx, tmpl); err != nil {
		t.Fatal(err)
	}
	tmpl.Spec.Spec.Devices.Requests[0].Exactly.DeviceClassName = testProtectedClass
	if err := adminClient.Update(ctx, tmpl); !apierrors.IsInvalid(err) {
		t.Errorf("changing a template's spec: %v, want Invalid (immutable)", err)
	}
}

// TestPolicyGPUOperatorTemplates (decision 48, the lab finding of 6 Dec): the
// GPU Operator re-applies two templates on gpu.nvidia.com at every reconcile;
// with the class protected, both specs, as the operator writes them, are
// admitted on create and update.
func TestPolicyGPUOperatorTemplates(t *testing.T) {
	ctx := testCtx(t)
	alice := clientAs(t, aliceIdentity)
	ns := adminAccessNamespace(t)
	dcgm := &resourcev1.ResourceClaimTemplate{ObjectMeta: metav1.ObjectMeta{Name: "nvidia-dcgm-exporter-admin", Namespace: ns},
		Spec: resourcev1.ResourceClaimTemplateSpec{Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{
			Name: "admin-gpus", Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: testProtectedClass, AdminAccess: ptr.To(true),
				AllocationMode: resourcev1.DeviceAllocationModeAll},
		}}}}}}
	validator := &resourcev1.ResourceClaimTemplate{ObjectMeta: metav1.ObjectMeta{Name: "nvidia-dra-validator-gpu", Namespace: ns},
		Spec: resourcev1.ResourceClaimTemplateSpec{Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{
			Name: "validation-gpu", Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: testProtectedClass, AdminAccess: ptr.To(true),
				AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 1},
		}}}}}}
	for _, tmpl := range []*resourcev1.ResourceClaimTemplate{dcgm, validator} {
		wantAllowed(t, "create of "+tmpl.Name, alice.Create(ctx, tmpl))
		tmpl.Labels = map[string]string{"app.kubernetes.io/managed-by": "gpu-operator"}
		wantAllowed(t, "update of "+tmpl.Name, alice.Update(ctx, tmpl))
		wantAllowed(t, "delete of "+tmpl.Name, alice.Delete(ctx, tmpl))
	}
}
