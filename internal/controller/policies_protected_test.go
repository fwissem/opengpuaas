package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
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
// the claim policies (and so could disable them) may remove the finalizers
// of, and delete, a claim or template of a pool or a protected class, so
// that a cluster administrator is never locked out of a stuck object, but
// make no other change to it (audit R-4); nobody else may; and
// creating one stays refused for both, but for the admin-access shape.
// Claim and template specs are immutable, so an update cannot widen what
// an object requests. The break-glass identity may update exactly the two
// claim policies (resourceNames), and an identity that may update another
// policy only (gpureservation-policy, the operator's shape) is refused, so
// a wrong policy name in the authorizer check fails here (security review
// of #159 round 3, L1).
func TestPolicyBreakGlass(t *testing.T) {
	ctx := testCtx(t)
	ns := policyNamespace(t, false, nil)
	breakGlass := scopedPolicyUpdater(t, ns, "bg-claims", "gpu-claim-write-protection", "gpu-claim-template-write-protection")
	other := scopedPolicyUpdater(t, ns, "bg-other", "gpureservation-policy")
	alice := clientAs(t, aliceIdentity)

	protected := classRequest{class: testProtectedClass}
	objects := []client.Object{
		plainClaim(ns, "bg-pool"), plainTemplate(ns, "bg-pool"),
		classClaim(ns, "bg-prot", protected), templateOf(classClaim(ns, "bg-prot", protected)),
	}
	const stuck = "example.com/stuck"
	for _, obj := range objects {
		// A stuck object: the controller's label and owner, and a finalizer
		// nobody removes.
		obj.SetLabels(map[string]string{LabelPartOf: PartOfValue})
		obj.SetAnnotations(map[string]string{"example.com/note": "kept"})
		obj.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "opengpuaas.io/v1alpha1", Kind: "GPUReservation",
			Name: "bg", UID: "bg-uid", Controller: ptr.To(true)}})
		obj.SetFinalizers([]string{stuck})
		if err := claimWriter.Create(ctx, obj); err != nil {
			t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
		}
		what := fmt.Sprintf("%T %s", obj, obj.GetName())
		edit := func(f func(client.Object)) client.Object {
			o := obj.DeepCopyObject().(client.Object)
			f(o)
			return o
		}
		unstuck := edit(func(o client.Object) { o.SetFinalizers(nil) })
		wantDenied(t, "a user updates "+what, alice.Update(ctx, unstuck.DeepCopyObject().(client.Object), client.DryRunAll), denyMessage)
		wantDenied(t, "a user deletes "+what, alice.Delete(ctx, obj, client.DryRunAll), denyMessage)
		wantDenied(t, "an updater of another policy updates "+what, other.Update(ctx, unstuck.DeepCopyObject().(client.Object), client.DryRunAll), denyMessage)
		wantDenied(t, "an updater of another policy deletes "+what, other.Delete(ctx, obj, client.DryRunAll), denyMessage)
		// Audit R-4: the break-glass update removes finalizers and changes
		// nothing else, so it cannot lock the controller out of a claim (its
		// status writes need the owner reference, its deletion the label).
		for change, f := range map[string]func(client.Object){
			"changes the labels of":          func(o client.Object) { o.SetLabels(map[string]string{"edited": "true"}) },
			"removes the label of":           func(o client.Object) { o.SetLabels(nil) },
			"changes the annotations of":     func(o client.Object) { o.SetAnnotations(map[string]string{"example.com/note": "changed"}) },
			"removes the owner reference of": func(o client.Object) { o.SetOwnerReferences(nil) },
			"adds a finalizer to":            func(o client.Object) { o.SetFinalizers([]string{stuck, "example.com/more"}) },
		} {
			wantDenied(t, "the break-glass identity "+change+" "+what, breakGlass.Update(ctx, edit(f), client.DryRunAll), denyMessage)
		}
		wantAllowed(t, "the break-glass identity removes the finalizer of "+what, breakGlass.Update(ctx, unstuck))
		wantAllowed(t, "the break-glass identity deletes "+what, breakGlass.Delete(ctx, unstuck))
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

// TestPolicyClaimsFromTemplates: the claim that Kubernetes makes for a pod from
// a template is judged like a user's, so a template older than the pool, or
// than the policy, gives no GPU; every other template works as before, for
// every driver.
func TestPolicyClaimsFromTemplates(t *testing.T) {
	ctx := testCtx(t)
	ns := adminAccessNamespace(t)
	protected := classRequest{class: testProtectedClass}
	monitoring := classRequest{class: testProtectedClass, admin: true}
	other := classRequest{class: "other.example.com"}
	alternatives := func(name string, classes ...string) *resourcev1.ResourceClaim {
		c := plainClaim(ns, name)
		r := &c.Spec.Devices.Requests[0]
		r.Exactly = nil
		for i, class := range classes {
			r.FirstAvailable = append(r.FirstAvailable, resourcev1.DeviceSubRequest{Name: fmt.Sprintf("s%d", i), DeviceClassName: class,
				AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 1})
		}
		return c
	}
	configured := classClaim(ns, "configured", other)
	configured.Spec.Devices.Config = []resourcev1.DeviceClaimConfiguration{{
		DeviceConfiguration: resourcev1.DeviceConfiguration{Opaque: &resourcev1.OpaqueDeviceConfiguration{
			Driver: "other.example.com", Parameters: runtime.RawExtension{Raw: []byte(`{"sharing":"timeSlicing"}`)},
		}},
	}}
	const o = "other.example.com"
	for _, name := range []string{"resource-claim-controller", "generic-garbage-collector", "namespace-controller"} {
		// The rights of a user, not system:masters, which has the break-glass.
		who := "system:serviceaccount:kube-system:" + name
		bindClusterRole(t, ns, testWorkloadsRole, userSubject(who))
		waitForAccess(t, who, ns, "create", "resource.k8s.io", "resourceclaims")
		kube := clientAs(t, rest.ImpersonationConfig{UserName: who, Groups: []string{"system:authenticated"}})
		for what, c := range map[string]*resourcev1.ResourceClaim{
			"a pool":                            plainClaim(ns, "pool"),
			"a pool with admin access":          classClaim(ns, "pool-admin", classRequest{class: testDeviceClass, admin: true}),
			"a protected class":                 classClaim(ns, "prot", protected),
			"another class and a pool":          classClaim(ns, "mixed-pool", other, classRequest{class: testDeviceClass}),
			"monitoring and a protected class":  classClaim(ns, "mixed-prot", monitoring, protected),
			"a pool as the first alternative":   alternatives("first", testDeviceClass, o, o),
			"a pool as the second alternative":  alternatives("second", o, testDeviceClass, o),
			"a pool as the last alternative":    alternatives("last", o, o, testDeviceClass),
			"a protected class as the last one": alternatives("last-prot", o, testProtectedClass),
		} {
			wantDenied(t, name+" makes a claim for "+what, kube.Create(ctx, c, client.DryRunAll), denyMessage)
			wantDenied(t, name+" makes a template for "+what, kube.Create(ctx, templateOf(c), client.DryRunAll), denyMessage)
		}
		for what, c := range map[string]*resourcev1.ResourceClaim{
			"another class":                   classClaim(ns, "other", other),
			"alternatives of other classes":   alternatives("others", o, "another.example.com"),
			"another class, with a setting":   configured,
			"no device":                       {ObjectMeta: metav1.ObjectMeta{Name: "nothing", Namespace: ns}},
			"monitoring of a protected class": classClaim(ns, "monitoring", monitoring),
		} {
			wantAllowed(t, name+" makes a claim for "+what, kube.Create(ctx, c, client.DryRunAll))
			wantAllowed(t, name+" makes a template for "+what, kube.Create(ctx, templateOf(c), client.DryRunAll))
		}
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

// scopedPolicyUpdater returns a client for a new user who may update only the
// named ValidatingAdmissionPolicies (resourceNames) and has the edit role's
// rights on claims, templates and pods in ns.
func scopedPolicyUpdater(t *testing.T, ns, user string, policies ...string) client.Client {
	t.Helper()
	ctx := testCtx(t)
	name := "envtest-" + user + "-" + randomSuffix(t)
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: []rbacv1.PolicyRule{{
		APIGroups: []string{"admissionregistration.k8s.io"}, Resources: []string{"validatingadmissionpolicies"},
		ResourceNames: policies, Verbs: []string{"get", "update"},
	}}}
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
		Subjects: []rbacv1.Subject{userSubject(name)}}
	for _, obj := range []client.Object{role, binding} {
		if err := adminClient.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = adminClient.Delete(context.Background(), obj) })
	}
	bindClusterRole(t, ns, testWorkloadsRole, userSubject(name))
	waitForAccess(t, name, ns, "delete", "resource.k8s.io", "resourceclaimtemplates")
	waitForAccess(t, name, ns, "delete", "", "pods")
	return clientAs(t, rest.ImpersonationConfig{UserName: name, Groups: []string{"system:authenticated"}})
}

// TestPolicyAllocationPodBreakGlass (security review of #159 round 3, L4):
// whoever may update allocation-pod-write-protection may delete an
// allocation pod (one stuck on a dead node, say), never create or change
// one; alice and an updater of another policy may not delete it.
func TestPolicyAllocationPodBreakGlass(t *testing.T) {
	ctx := testCtx(t)
	ns := policyNamespace(t, false, nil)
	breakGlass := scopedPolicyUpdater(t, ns, "bg-pods", "allocation-pod-write-protection")
	other := scopedPolicyUpdater(t, ns, "bg-pods-other", "gpu-claim-write-protection")
	alice := clientAs(t, aliceIdentity)
	pod := plainPod(ns, "alloc")
	pod.Labels = map[string]string{LabelRole: RoleAllocation}
	if err := k8sClient.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	wantDenied(t, "a user deletes an allocation pod", alice.Delete(ctx, pod, client.DryRunAll), denyMessage)
	wantDenied(t, "an updater of another policy deletes an allocation pod", other.Delete(ctx, pod, client.DryRunAll), denyMessage)
	edited := pod.DeepCopy()
	edited.Labels["edited"] = "true"
	wantDenied(t, "the break-glass identity updates an allocation pod", breakGlass.Update(ctx, edited, client.DryRunAll), denyMessage)
	fresh := plainPod(ns, "alloc-new")
	fresh.Labels = map[string]string{LabelRole: RoleAllocation}
	wantDenied(t, "the break-glass identity creates an allocation pod", breakGlass.Create(ctx, fresh, client.DryRunAll), denyMessage)
	wantAllowed(t, "the break-glass identity deletes an allocation pod", breakGlass.Delete(ctx, pod))
}
