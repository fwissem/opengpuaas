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
// broad vendor-like class over the whole driver. And a broad class over pool
// C's driver (components/protected-c), the real NVIDIA shape: a class that
// selects a pool driver's devices. The development install lists both broad
// classes as protected (decision 48). The per-model classes of D are not
// pools of the development install, so no scenario that counts the pools
// changes.
const (
	protectedSimClass  = "vendor.gpu-d.example.com"
	protectedPoolClass = "vendor.gpu-c.example.com"
	simDriverD         = "gpu-d.example.com"
)

// protectedSimClasses are the broad classes the development install protects,
// or those of the NVIDIA driver on a real card (deploy/overlays/nvidia-example).
var protectedSimClasses = func() []string {
	if card.real {
		return []string{"gpu.nvidia.com", "mig.nvidia.com", "vfio.gpu.nvidia.com"}
	}
	return []string{protectedSimClass, protectedPoolClass}
}()

// simDModelClasses are the per-model classes of driver D and their models.
var simDModelClasses = map[string]string{
	"sim-d1-80gb.gpu-d.example.com": "SIM-D1-80GB",
	"sim-d2-80gb.gpu-d.example.com": "SIM-D2-80GB",
}

// requireProtectedSimClass fails unless the installed policies protect both
// simulated broad classes: the development overlay must list them in
// protectedDeviceClasses (the parameter ConfigMap and the three literals).
func requireProtectedSimClass(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got := controller.ParsePools(policyParameters(t)[controller.ParamProtectedDeviceClasses])
	for _, class := range protectedSimClasses {
		if !slices.Contains(got, class) {
			t.Fatalf("the parameter ConfigMap's protectedDeviceClasses is %v: list %v in the development overlay (decision 48)", got, protectedSimClasses)
		}
	}
	for _, name := range []string{"gpu-claim-write-protection", "gpu-claim-template-write-protection", "gpu-extended-resource-protection"} {
		var p admissionregistrationv1.ValidatingAdmissionPolicy
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &p); err != nil {
			t.Fatalf("read policy %s: %v", name, err)
		}
		i := slices.IndexFunc(p.Spec.Variables, func(v admissionregistrationv1.Variable) bool { return v.Name == "protectedDeviceClasses" })
		for _, class := range protectedSimClasses {
			if i < 0 || !strings.Contains(p.Spec.Variables[i].Expression, `"`+class+`"`) {
				t.Fatalf("policy %s does not list %s in protectedDeviceClasses", name, class)
			}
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
// nothing through either protected broad class, by claim, template or
// extended resource, the one over pool C's driver included; a claim whose
// every request asks admin access passes in a namespace labelled for admin
// access; a mixed one does not. Dry runs: nothing is stored. Pool C, whose
// driver the broad class also selects, still places a whole card.
func TestProtectedClassRefused(t *testing.T) {
	requireAssignmentAPI(t)
	requireProtectedSimClass(t)
	ns := newTestNamespace(t, "e2e-protected")
	joinTeam(t, ns)
	grantEdit(t, ns)
	alice := userClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	for _, class := range protectedSimClasses {
		plain := protectedClaim(ns, "plain", class, false)
		wantPolicyDenial(t, "claim through "+class, alice.Create(ctx, plain, client.DryRunAll), claimDenial)
		tmpl := &resourcev1.ResourceClaimTemplate{ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: ns},
			Spec: resourcev1.ResourceClaimTemplateSpec{Spec: plain.Spec}}
		wantPolicyDenial(t, "template through "+class, alice.Create(ctx, tmpl, client.DryRunAll), claimDenial)
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ext", Namespace: ns}, Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "c", Image: consumerImage,
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceName("deviceclass.resource.kubernetes.io/" + class): resource.MustParse("1"),
			}},
		}}}}
		wantPolicyDenial(t, "pod asking "+class+" as an extended resource", alice.Create(ctx, pod, client.DryRunAll),
			"GPUs are requested through a GPUReservation, not through pod resources")
	}

	// Admin access needs the namespace label, which a cluster administrator
	// sets (a merge patch: a fresh namespace's controllers race an update).
	labelNS(t, ns, map[string]string{"resource.kubernetes.io/admin-access": "true"})
	for _, class := range protectedSimClasses {
		if err := alice.Create(ctx, protectedClaim(ns, "admin", class, true), client.DryRunAll); err != nil {
			t.Errorf("admin-access claim on %s: %v, want allowed", class, err)
		}
		wantPolicyDenial(t, "mixed claim on "+class, alice.Create(ctx, protectedClaim(ns, "mixed", class, true, false), client.DryRunAll), claimDenial)
	}
	pool := firstPool()
	wantPolicyDenial(t, "admin-access claim on a pool", alice.Create(ctx, protectedClaim(ns, "pool-admin", pool, true), client.DryRunAll), claimDenial)

	// Pool C works as before next to the broad class over its driver.
	requireWholeCardPool(t)
	if got := reserved(t, cardsAssignment(ns, "pool-c", 1)); len(got.Status.Devices) != 1 {
		t.Errorf("%s next to %v: devices %v, want one whole card", wholeCardPool, protectedSimClasses, got.Status.Devices)
	}
}

// TestOneDriverTwoModelClasses (decision 48, patch 0006): each per-model
// class of driver D selects the cards of its model only; the pool rule
// (pools.Bypassing, which the preflight's check 14 and the operator apply)
// refuses the broad class while it is not protected and accepts it once it
// is, and a protected class adds no pool driver.
func TestOneDriverTwoModelClasses(t *testing.T) {
	t.Parallel()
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
	// The NVIDIA shape, with the deployed pools: the broad class over pool
	// C's driver bypasses the pools unless it is protected, as the
	// installed list has it.
	deployed := deployedPools(t)
	drivers, unknown = pools.PoolDrivers(classes.Items, deployed)
	if len(unknown) > 0 {
		t.Fatalf("the deployed pools' drivers are unknown: %v", unknown)
	}
	if !slices.Contains(pools.Classes(pools.Bypassing(classes.Items, deployed, nil, drivers)), protectedPoolClass) {
		t.Errorf("unprotected, %s does not bypass the deployed pools %v", protectedPoolClass, deployed)
	}
	installed := controller.ParsePools(policyParameters(t)[controller.ParamProtectedDeviceClasses])
	if left := pools.Bypassing(classes.Items, deployed, installed, drivers); len(left) > 0 {
		t.Errorf("with the installed protected classes %v, classes still bypass the deployed pools: %v", installed, left)
	}
}

// TestProtectedClassOnNoPortalPage (decision 48): neither protected broad
// class is named on any page, the one over pool C's driver included, which
// selects devices of a pool's driver: Admin > Pools does not propose it as
// a pool (in dynamic MIG pool C's partitions belong to no pool, so the page
// would name it among the classes that select them).
func TestProtectedClassOnNoPortalPage(t *testing.T) {
	requireAssignmentAPI(t)
	requireProtectedSimClass(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)
	for _, path := range []string{"/admin", "/admin/home", "/admin/usage", "/admin/pools", "/admin/teams-namespaces", "/admin/settings", "/assign", "/namespaces"} {
		code, _, body, err := portalDo(admin, http.MethodGet, host, path, nil)
		if err != nil || code != http.StatusOK {
			t.Errorf("GET %s: %d %v", path, code, err)
			continue
		}
		for _, class := range protectedSimClasses {
			if strings.Contains(string(body), class) {
				t.Errorf("%s names the protected class %s", path, class)
			}
		}
	}
}
