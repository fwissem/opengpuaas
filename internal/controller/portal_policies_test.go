package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// These tests exercise portal-quota-protection and
// portal-deviceclass-protection (deploy/base/policies): what the portal's
// ServiceAccount may do with ResourceQuotas and DeviceClasses for the Admin
// view. createTestRoles grants the portal the RBAC, so a denial comes from
// the policies.

const (
	quotaDenialLabel = "the GPU portal may write only the quotas it manages"
	quotaDenialName  = "the GPU portal may write only quotas named gpu-<pool>"
	quotaDenialScope = "must have no scopes or scope selector"
	quotaDenialKeys  = "may limit only GPU device counts"
	classDenialLabel = "a DeviceClass created by the GPU portal must be labelled"
	classDenialSel   = "must have exactly one CEL selector comparing device.driver and one attribute"
)

// portalQuota is a quota as the portal's quotas page writes it.
func portalQuota(ns, name string) *corev1.ResourceQuota {
	return &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{"app.kubernetes.io/managed-by": "dra-gpu-portal"}},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
			corev1.ResourceName(testDeviceClass + ".deviceclass.resource.k8s.io/devices"): resource.MustParse("2"),
		}},
	}
}

func TestPolicyPortalQuotas(t *testing.T) {
	ctx := testCtx(t)
	portal := clientAs(t, portalIdentity)
	ns := policyNamespace(t, true, nil)

	for _, tt := range []struct {
		name   string
		mutate func(*corev1.ResourceQuota)
		want   string // empty: allowed
	}{
		{"a managed GPU quota", nil, ""},
		{"unlabelled", func(q *corev1.ResourceQuota) { q.Labels = nil }, quotaDenialLabel},
		{"labelled by another manager", func(q *corev1.ResourceQuota) { q.Labels["app.kubernetes.io/managed-by"] = "someone" }, quotaDenialLabel},
		{"a foreign name", func(q *corev1.ResourceQuota) { q.Name = "compute" }, quotaDenialName},
		{"a CPU key beside the GPU key", func(q *corev1.ResourceQuota) { q.Spec.Hard[corev1.ResourceRequestsCPU] = resource.MustParse("4") }, quotaDenialKeys},
		{"only a CPU key", func(q *corev1.ResourceQuota) {
			q.Spec.Hard = corev1.ResourceList{corev1.ResourceLimitsMemory: resource.MustParse("1Gi")}
		}, quotaDenialKeys},
		{"no hard limit", func(q *corev1.ResourceQuota) { q.Spec.Hard = nil }, quotaDenialKeys},
		{"scoped", func(q *corev1.ResourceQuota) {
			q.Spec.ScopeSelector = &corev1.ScopeSelector{MatchExpressions: []corev1.ScopedResourceSelectorRequirement{
				{ScopeName: corev1.ResourceQuotaScopePriorityClass, Operator: corev1.ScopeSelectorOpExists},
			}}
		}, quotaDenialScope},
	} {
		q := portalQuota(ns, "gpu-pool-a")
		if tt.mutate != nil {
			tt.mutate(q)
		}
		err := portal.Create(ctx, q, client.DryRunAll)
		if tt.want == "" {
			wantAllowed(t, "create "+tt.name, err)
		} else {
			wantDenied(t, "create "+tt.name, err, tt.want)
		}
	}

	// A foreign quota (a namespace's compute quota): the portal may neither
	// take it over by relabelling it nor delete it.
	foreign := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-compute", Namespace: ns},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceRequestsCPU: resource.MustParse("8")}},
	}
	if err := adminClient.Create(ctx, foreign); err != nil {
		t.Fatalf("create the foreign quota (as an administrator, unaffected): %v", err)
	}
	takeover := foreign.DeepCopy()
	takeover.Labels = map[string]string{"app.kubernetes.io/managed-by": "dra-gpu-portal"}
	takeover.Spec.Hard = portalQuota(ns, "x").Spec.Hard
	wantDenied(t, "take over a foreign quota", portal.Update(ctx, takeover), quotaDenialLabel)
	wantDenied(t, "patch a foreign quota", portal.Patch(ctx, takeover, client.MergeFrom(foreign)), quotaDenialLabel)
	wantDenied(t, "delete a foreign quota", portal.Delete(ctx, foreign), quotaDenialLabel)
	var still corev1.ResourceQuota
	if err := adminClient.Get(ctx, client.ObjectKeyFromObject(foreign), &still); err != nil || still.Labels != nil {
		t.Errorf("the foreign quota changed: %v %v", err, still.Labels)
	}
	// Any other identity is unaffected.
	wantAllowed(t, "an administrator deletes the foreign quota", adminClient.Delete(ctx, foreign))

	// The portal's own quota: created, changed, then deleted.
	own := portalQuota(ns, "gpu-pool-a")
	if err := portal.Create(ctx, own); err != nil {
		t.Fatalf("create the managed quota: %v", err)
	}
	before := own.DeepCopy()
	own.Spec.Hard[corev1.ResourceName(testDeviceClass+".deviceclass.resource.k8s.io/devices")] = resource.MustParse("5")
	wantAllowed(t, "patch the managed quota", portal.Patch(ctx, own, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})))
	// Nor may it widen its own quota to CPU, or drop its label.
	widened := own.DeepCopy()
	widened.Spec.Hard[corev1.ResourceLimitsCPU] = resource.MustParse("1")
	wantDenied(t, "add a CPU key to the managed quota", portal.Patch(ctx, widened, client.MergeFrom(own)), quotaDenialKeys)
	unlabelled := own.DeepCopy()
	unlabelled.Labels = nil
	wantDenied(t, "drop the label of the managed quota", portal.Update(ctx, unlabelled), quotaDenialLabel)
	wantAllowed(t, "delete the managed quota", portal.Delete(ctx, own))
}

// portalClass is a DeviceClass as the pools page creates it.
func portalClass(name string) *resourcev1.DeviceClass {
	return &resourcev1.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
			"app.kubernetes.io/part-of": "dra-gpu-portal", "app.kubernetes.io/managed-by": "dra-gpu-portal",
		}},
		Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{
			Expression: `device.driver == "gpu-z.example.com" && device.attributes["gpu-z.example.com"].productName == "SIM-Z 40GB (PCIe)"`,
		}}}},
	}
}

func TestPolicyPortalDeviceClasses(t *testing.T) {
	ctx := testCtx(t)
	portal := clientAs(t, portalIdentity)
	sel := func(exprs ...string) func(*resourcev1.DeviceClass) {
		return func(c *resourcev1.DeviceClass) {
			c.Spec.Selectors = nil
			for _, e := range exprs {
				c.Spec.Selectors = append(c.Spec.Selectors, resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: e}})
			}
		}
	}
	good := portalClass("x").Spec.Selectors[0].CEL.Expression
	for _, tt := range []struct {
		name   string
		mutate func(*resourcev1.DeviceClass)
		want   string // empty: allowed
	}{
		{"the pools page's class", nil, ""},
		{"a qualified attribute", sel(`device.driver == "gpu.nvidia.com" && device.attributes["example.com"].productName == "A100"`), ""},
		{"without labels", func(c *resourcev1.DeviceClass) { c.Labels = nil }, classDenialLabel},
		{"without the managed-by label", func(c *resourcev1.DeviceClass) { delete(c.Labels, "app.kubernetes.io/managed-by") }, classDenialLabel},
		{"a selector with || true", sel(good + ` || true`), classDenialSel},
		{"a selector that is true", sel(`true`), classDenialSel},
		{"the driver only", sel(`device.driver == "gpu-z.example.com"`), classDenialSel},
		{"a regex", sel(`device.driver == "gpu-z.example.com" && device.attributes["gpu-z.example.com"].productName.matches(".*")`), classDenialSel},
		{"a quote in the literal", sel(`device.driver == "gpu-z.example.com" && device.attributes["gpu-z.example.com"].productName == "a" || "b" == "b"`), classDenialSel},
		{"two selectors", sel(good, good), classDenialSel},
		{"no selector", sel(), classDenialSel},
		{"a configuration", func(c *resourcev1.DeviceClass) {
			c.Spec.Config = []resourcev1.DeviceClassConfiguration{{DeviceConfiguration: resourcev1.DeviceConfiguration{
				Opaque: &resourcev1.OpaqueDeviceConfiguration{Driver: "gpu-z.example.com", Parameters: runtime.RawExtension{Raw: []byte(`{}`)}},
			}}}
		}, "must have no configuration"},
	} {
		c := portalClass("probe-" + randomSuffix(t) + ".example.com")
		if tt.mutate != nil {
			tt.mutate(c)
		}
		err := portal.Create(ctx, c, client.DryRunAll)
		if tt.want == "" {
			wantAllowed(t, "create "+tt.name, err)
		} else {
			wantDenied(t, "create "+tt.name, err, tt.want)
		}
	}
	// Any other identity is unaffected.
	other := portalClass("probe-admin.example.com")
	other.Labels = nil
	sel(`true`)(other)
	wantAllowed(t, "an administrator creates any class", adminClient.Create(ctx, other, client.DryRunAll))
}
