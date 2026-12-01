package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// TestNewPoolsDefaultSetting: the publisher reads newPoolsDefault live with
// the team label keys. Absent means true; an invalid value keeps the last
// valid value, and leaves the keys alone.
func TestNewPoolsDefaultSetting(t *testing.T) {
	ctx := testCtx(t)
	key := types.NamespacedName{Namespace: policyParamsKey.Namespace, Name: "newpools-" + randomSuffix(t)}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Data:       map[string]string{teams.ParamTeamLabel: testTeamKey},
	}
	if err := adminClient.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), cm) })
	p := NewTeamPublisher(nil, adminClient, key)
	p.reader = adminClient

	set := func(v *string) {
		t.Helper()
		if v == nil {
			delete(cm.Data, teams.ParamNewPoolsDefault)
		} else {
			cm.Data[teams.ParamNewPoolsDefault] = *v
		}
		if err := adminClient.Update(ctx, cm); err != nil {
			t.Fatal(err)
		}
	}
	str := func(s string) *string { return &s }
	for _, c := range []struct {
		name  string
		value *string
		want  bool
	}{
		{"absent is true", nil, true},
		{"false", str("false"), false},
		{"an invalid value keeps the last valid one (false)", str("maybe"), false},
		{"true", str("true"), true},
		{"an invalid value keeps the last valid one (true)", str(""), true},
		{"false again", str("false"), false},
		{"absent returns to true", nil, true},
	} {
		set(c.value)
		if got := p.NewPoolsDefault(ctx); got != c.want {
			t.Errorf("%s: NewPoolsDefault = %v, want %v", c.name, got, c.want)
		}
		if k, ok := p.Keys(); !ok || k.Team != testTeamKey {
			t.Errorf("%s: keys %+v %v, want the valid ones kept", c.name, k, ok)
		}
	}
}

// TestNewPoolsDefaultFalseCreatesPoolsNotDefault: the controller creates a
// missing GPUPool with default from the setting, and the write protection
// admits it.
func TestNewPoolsDefaultFalseCreatesPoolsNotDefault(t *testing.T) {
	ctx := testCtx(t)
	waitGPUPool(t, testPoolB, "GPUPool created", func(gp *v1alpha1.GPUPool) bool { return len(gp.Status.Sizes) > 0 })
	setParam := func(v string) {
		t.Helper()
		body := mustJSON(map[string]any{"data": map[string]any{teams.ParamNewPoolsDefault: v}})
		if err := adminClient.Patch(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: policyParamsKey.Namespace, Name: policyParamsKey.Name}},
			client.RawPatch(types.MergePatchType, body)); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(ctx)
		body := mustJSON(map[string]any{"data": map[string]any{teams.ParamNewPoolsDefault: "true"}})
		_ = adminClient.Patch(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: policyParamsKey.Namespace, Name: policyParamsKey.Name}},
			client.RawPatch(types.MergePatchType, body))
		_ = adminClient.Delete(ctx, &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: testPoolB}})
	})

	recreate := func() *v1alpha1.GPUPool {
		t.Helper()
		old, err := getGPUPool(ctx, testPoolB)
		if err != nil {
			t.Fatal(err)
		}
		if err := adminClient.Delete(ctx, &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: testPoolB}}); err != nil {
			t.Fatal(err)
		}
		return waitGPUPool(t, testPoolB, "GPUPool recreated", func(gp *v1alpha1.GPUPool) bool {
			return gp.UID != old.UID && len(gp.Status.Sizes) > 0
		})
	}

	setParam("false")
	if gp := recreate(); gp.Spec.Default || !gp.Spec.Enabled || gp.Spec.TeamQuota != nil {
		t.Errorf("created with the setting false: spec %+v, want default false, enabled, no team quota", gp.Spec)
	}
	setParam("true")
	if gp := recreate(); !gp.Spec.Default {
		t.Errorf("created with the setting true: spec %+v, want default true", gp.Spec)
	}
}

// TestQuotaCRDRules: the CRD refuses a negative quota or cap, an access other
// than On or Off, duplicate keys in the listMaps and lists past their
// MaxItems, and accepts the valid forms.
func TestQuotaCRDRules(t *testing.T) {
	ctx := testCtx(t)
	suffix := randomSuffix(t)
	q := func(s string) *resource.Quantity { v := resource.MustParse(s); return &v }
	team := func(pools ...v1alpha1.TeamPool) error {
		name := "quota-crd-" + suffix
		gt := &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUTeamSpec{Team: name, Enabled: true, Pools: pools}}
		err := adminClient.Create(ctx, gt)
		if err == nil {
			_ = adminClient.Delete(ctx, gt)
		}
		return err
	}
	capOf := func(ns, mem string) v1alpha1.NamespaceCap {
		return v1alpha1.NamespaceCap{Namespace: ns, Memory: resource.MustParse(mem)}
	}

	if err := team(v1alpha1.TeamPool{Pool: testPoolB, Access: v1alpha1.PoolAccessOn, Quota: q("40Gi"), NamespaceCaps: []v1alpha1.NamespaceCap{capOf("a", "20Gi"), capOf("b", "0")}},
		v1alpha1.TeamPool{Pool: testDeviceClass, Access: v1alpha1.PoolAccessOff}, v1alpha1.TeamPool{Pool: "gpu-c.example.com", Quota: q("0")}); err != nil {
		t.Errorf("a valid GPUTeam: %v", err)
	}
	for name, c := range map[string]struct {
		pools []v1alpha1.TeamPool
		want  string
	}{
		"negative quota":      {[]v1alpha1.TeamPool{{Pool: "p", Quota: q("-1Gi")}}, "should match"},
		"negative cap":        {[]v1alpha1.TeamPool{{Pool: "p", NamespaceCaps: []v1alpha1.NamespaceCap{capOf("a", "-1Gi")}}}, "should match"},
		"access other":        {[]v1alpha1.TeamPool{{Pool: "p", Access: "Maybe"}}, "access"},
		"duplicate pool":      {[]v1alpha1.TeamPool{{Pool: "p"}, {Pool: "p"}}, "Duplicate value"},
		"duplicate namespace": {[]v1alpha1.TeamPool{{Pool: "p", NamespaceCaps: []v1alpha1.NamespaceCap{capOf("a", "1Gi"), capOf("a", "2Gi")}}}, "Duplicate value"},
		"bad pool name":       {[]v1alpha1.TeamPool{{Pool: "Not_A_Name"}}, "pool"},
		"bad cap namespace":   {[]v1alpha1.TeamPool{{Pool: "p", NamespaceCaps: []v1alpha1.NamespaceCap{capOf("Not_A_Namespace", "1Gi")}}}, "namespace"},
	} {
		if err := team(c.pools...); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want invalid with %q", name, err, c.want)
		}
	}
	tooMany := make([]v1alpha1.TeamPool, 65)
	for i := range tooMany {
		tooMany[i] = v1alpha1.TeamPool{Pool: fmt.Sprintf("p%d", i)}
	}
	if err := team(tooMany...); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "must have at most 64 items") {
		t.Errorf("65 pools: %v", err)
	}
	caps := make([]v1alpha1.NamespaceCap, 257)
	for i := range caps {
		caps[i] = capOf(fmt.Sprintf("n%d", i), "1Gi")
	}
	if err := team(v1alpha1.TeamPool{Pool: "p", NamespaceCaps: caps}); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "must have at most 256 items") {
		t.Errorf("257 caps: %v", err)
	}

	pool := func(mutate func(*v1alpha1.GPUPool)) error {
		name := "gpu-quota-crd-" + suffix + ".example.com"
		gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: true, Default: true}}
		mutate(gp)
		err := adminClient.Create(ctx, gp)
		if err == nil {
			_ = adminClient.Delete(ctx, gp)
		}
		return err
	}
	if err := pool(func(gp *v1alpha1.GPUPool) { gp.Spec.TeamQuota = q("0") }); err != nil {
		t.Errorf("teamQuota 0: %v", err)
	}
	if err := pool(func(gp *v1alpha1.GPUPool) { gp.Spec.TeamQuota = q("-1") }); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "non-negative") {
		t.Errorf("negative teamQuota: %v", err)
	}
	// A negative number (not a string) is refused by the same rule.
	{
		raw := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "opengpuaas.io/v1alpha1", "kind": "GPUPool",
			"metadata": map[string]any{"name": "gpu-neg-" + suffix + ".example.com"},
			"spec":     map[string]any{"deviceClassName": "gpu-neg-" + suffix + ".example.com", "teamQuota": int64(-1)},
		}}
		if err := adminClient.Create(ctx, raw); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "teamQuota must be a non-negative quantity") {
			t.Errorf("teamQuota -1 as a number: %v", err)
		}
	}
	rawTeam := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "opengpuaas.io/v1alpha1", "kind": "GPUTeam",
		"metadata": map[string]any{"name": "neg-" + suffix},
		"spec": map[string]any{"team": "neg-" + suffix, "enabled": true, "pools": []any{
			map[string]any{"pool": "p", "quota": int64(-1)},
			map[string]any{"pool": "q", "namespaceCaps": []any{map[string]any{"namespace": "a", "memory": int64(-5)}}},
		}},
	}}
	err := adminClient.Create(ctx, rawTeam)
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "quota must be a non-negative quantity") || !strings.Contains(err.Error(), "memory must be a non-negative quantity") {
		t.Errorf("negative numbers in a GPUTeam: %v", err)
	}
	// default survives as false.
	name := "gpu-quota-crd-" + suffix + ".example.com"
	gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: true, Default: false}}
	if err := adminClient.Create(ctx, gp); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), gp) })
	var got v1alpha1.GPUPool
	if err := adminClient.Get(ctx, client.ObjectKey{Name: name}, &got); err != nil || got.Spec.Default {
		t.Errorf("default false became %v (%v)", got.Spec.Default, err)
	}
	// An object created without the field is default.
	raw := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "opengpuaas.io/v1alpha1", "kind": "GPUPool",
		"metadata": map[string]any{"name": "gpu-raw-" + suffix + ".example.com"},
		"spec":     map[string]any{"deviceClassName": "gpu-raw-" + suffix + ".example.com"},
	}}
	if err := adminClient.Create(ctx, raw); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), raw) })
	if err := adminClient.Get(ctx, client.ObjectKey{Name: raw.GetName()}, &got); err != nil || !got.Spec.Default || !got.Spec.Enabled {
		t.Errorf("a pool created without default: %+v (%v)", got.Spec, err)
	}
}
