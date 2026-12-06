package controller

import (
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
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

	// Another class stays the user's business.
	wantAllowed(t, "a claim on another class", alice.Create(ctx, otherClassClaim(ns, "other"), client.DryRunAll))

	// Extended resources have no admin access: refused.
	pod := plainPod(ns, "ext")
	pod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
		corev1.ResourceName("deviceclass.resource.kubernetes.io/" + testProtectedClass): resource.MustParse("1"),
	}
	wantDenied(t, "a pod asking the protected class as an extended resource", alice.Create(ctx, pod, client.DryRunAll),
		"GPUs are requested through a GPUReservation, not through pod resources")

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
