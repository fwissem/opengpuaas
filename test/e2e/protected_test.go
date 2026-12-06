//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// Driver D of the simulated driver (hack/sim-driver/deploy/components/models-d,
// patch 0006): two card models under one driver, one class per model, and a
// broad vendor-like class over the whole driver, which the development install
// lists as protected (decision 48). The per-model classes are not pools of the
// development install, so no scenario that counts the pools changes.
const (
	protectedSimClass = "vendor.gpu-d.example.com"
	simDriverD        = "gpu-d.example.com"
)

// simDModelClasses are the per-model classes of driver D and their models.
var simDModelClasses = map[string]string{
	"sim-d1-80gb.gpu-d.example.com": "SIM-D1-80GB",
	"sim-d2-80gb.gpu-d.example.com": "SIM-D2-80GB",
}

// requireProtectedSimClass fails unless the installed policies protect the
// simulated broad class: the development overlay must list it in
// protectedDeviceClasses (the parameter ConfigMap and the three literals).
func requireProtectedSimClass(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if got := controller.ParsePools(policyParameters(t)[controller.ParamProtectedDeviceClasses]); !slices.Contains(got, protectedSimClass) {
		t.Fatalf("the parameter ConfigMap's protectedDeviceClasses is %v: list %s in the development overlay (decision 48)", got, protectedSimClass)
	}
	for _, name := range []string{"gpu-claim-write-protection", "gpu-claim-template-write-protection", "gpu-extended-resource-protection"} {
		var p admissionregistrationv1.ValidatingAdmissionPolicy
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &p); err != nil {
			t.Fatalf("read policy %s: %v", name, err)
		}
		i := slices.IndexFunc(p.Spec.Variables, func(v admissionregistrationv1.Variable) bool { return v.Name == "protectedDeviceClasses" })
		if i < 0 || !strings.Contains(p.Spec.Variables[i].Expression, `"`+protectedSimClass+`"`) {
			t.Fatalf("policy %s does not list %s in protectedDeviceClasses", name, protectedSimClass)
		}
	}
}

// protectedClaim is a claim of one exact request per entry on class, each
// asking admin access as admin says.
func protectedClaim(ns, name, class string, admin ...bool) *resourcev1.ResourceClaim {
	c := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	for i, a := range admin {
		r := resourcev1.DeviceRequest{Name: "r" + string(rune('a'+i)), Exactly: &resourcev1.ExactDeviceRequest{
			DeviceClassName: class, AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 1,
		}}
		if a {
			r.Exactly.AdminAccess = ptr.To(true)
		}
		c.Spec.Devices.Requests = append(c.Spec.Devices.Requests, r)
	}
	return c
}

// TestProtectedClassRefused (decision 48): a namespace editor can claim
// nothing through the protected broad class, by claim, template or extended
// resource; a claim whose every request asks admin access passes in a
// namespace labelled for admin access; a mixed one does not. Dry runs:
// nothing is stored.
func TestProtectedClassRefused(t *testing.T) {
	requireAssignmentAPI(t)
	requireProtectedSimClass(t)
	ns := newTestNamespace(t, "e2e-protected")
	joinTeam(t, ns)
	grantEdit(t, ns)
	alice := userClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	plain := protectedClaim(ns, "plain", protectedSimClass, false)
	wantPolicyDenial(t, "claim through the protected class", alice.Create(ctx, plain, client.DryRunAll), claimDenial)
	tmpl := &resourcev1.ResourceClaimTemplate{ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: ns},
		Spec: resourcev1.ResourceClaimTemplateSpec{Spec: plain.Spec}}
	wantPolicyDenial(t, "template through the protected class", alice.Create(ctx, tmpl, client.DryRunAll), claimDenial)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ext", Namespace: ns}, Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name: "c", Image: "registry.example.invalid/none:1",
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			corev1.ResourceName("deviceclass.resource.kubernetes.io/" + protectedSimClass): resource.MustParse("1"),
		}},
	}}}}
	wantPolicyDenial(t, "pod asking the protected class as an extended resource", alice.Create(ctx, pod, client.DryRunAll),
		"GPUs are requested through a GPUReservation, not through pod resources")

	// Admin access needs the namespace label, which a cluster administrator sets.
	var obj corev1.Namespace
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: ns}, &obj); err != nil {
		t.Fatal(err)
	}
	obj.Labels["resource.kubernetes.io/admin-access"] = "true"
	if err := k8sClient.Update(ctx, &obj); err != nil {
		t.Fatalf("label %s for admin access: %v", ns, err)
	}
	if err := alice.Create(ctx, protectedClaim(ns, "admin", protectedSimClass, true), client.DryRunAll); err != nil {
		t.Errorf("admin-access claim on the protected class: %v, want allowed", err)
	}
	wantPolicyDenial(t, "mixed claim on the protected class", alice.Create(ctx, protectedClaim(ns, "mixed", protectedSimClass, true, false), client.DryRunAll), claimDenial)
	pool := firstPool()
	wantPolicyDenial(t, "admin-access claim on a pool", alice.Create(ctx, protectedClaim(ns, "pool-admin", pool, true), client.DryRunAll), claimDenial)
}

// TestOneDriverTwoModelClasses (decision 48, patch 0006): each per-model
// class of driver D selects the cards of its model only; the pool rule
// (pools.Bypassing, which the preflight's check 14 and the operator apply)
// refuses the broad class while it is not protected and accepts it once it
// is, and a protected class adds no pool driver.
func TestOneDriverTwoModelClasses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var classes resourcev1.DeviceClassList
	if err := k8sClient.List(ctx, &classes); err != nil {
		t.Fatal(err)
	}
	var slicesD resourcev1.ResourceSliceList
	if err := k8sClient.List(ctx, &slicesD); err != nil {
		t.Fatal(err)
	}
	slicesD.Items = slices.DeleteFunc(slicesD.Items, func(s resourcev1.ResourceSlice) bool { return s.Spec.Driver != simDriverD })
	if len(slicesD.Items) == 0 {
		t.Fatalf("driver %s publishes no ResourceSlice: apply hack/sim-driver/deploy/overlays/<mode> with an image built with patch 0006", simDriverD)
	}
	opts := inventory.Options{ProductAttribute: "model", CardAttribute: "uuid", TypeAttribute: "type", ParentAttribute: "parentUUID"}
	var dClasses []string
	for name, model := range simDModelClasses {
		i := slices.IndexFunc(classes.Items, func(c resourcev1.DeviceClass) bool { return c.Name == name })
		if i < 0 {
			t.Fatalf("no DeviceClass %s", name)
		}
		dClasses = append(dClasses, name)
		p, err := inventory.Build(ctx, &classes.Items[i], simDriverD, slicesD.Items, nil, opts)
		if err != nil {
			t.Fatalf("inventory of %s: %v", name, err)
		}
		// One card per model on each node (GPU_MODELS), and every device of
		// the class of that one model (Model is empty when they differ).
		if len(p.Cards) == 0 || p.Model != model {
			t.Errorf("%s selects %d cards of model %q, want cards of %s only", name, len(p.Cards), p.Model, model)
		}
	}
	drivers, unknown := pools.PoolDrivers(classes.Items, dClasses)
	if len(unknown) > 0 || !slices.Contains(drivers, simDriverD) {
		t.Fatalf("PoolDrivers = %v, unknown %v", drivers, unknown)
	}
	without := pools.Bypassing(classes.Items, dClasses, nil, drivers)
	if !slices.Contains(pools.Classes(without), protectedSimClass) {
		t.Errorf("with driver D's classes as pools, the unprotected %s does not bypass them: %v", protectedSimClass, without)
	}
	if with := pools.Bypassing(classes.Items, dClasses, []string{protectedSimClass}, drivers); slices.Contains(pools.Classes(with), protectedSimClass) {
		t.Errorf("the protected %s still bypasses: %v", protectedSimClass, with)
	}
}

// TestProtectedClassOnNoPortalPage (decision 48): the protected broad class
// is named on no administrator page.
func TestProtectedClassOnNoPortalPage(t *testing.T) {
	requireAssignmentAPI(t)
	requireProtectedSimClass(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)
	for _, path := range []string{"/admin", "/admin/overview", "/admin/pools", "/admin/fragmentation", "/admin/teams", "/admin/settings", "/assign", "/namespaces"} {
		code, _, body, err := portalDo(admin, http.MethodGet, host, path, nil)
		if err != nil || code != http.StatusOK {
			t.Errorf("GET %s: %d %v", path, code, err)
			continue
		}
		if strings.Contains(string(body), protectedSimClass) {
			t.Errorf("%s names the protected class %s", path, protectedSimClass)
		}
	}
}
