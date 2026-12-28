package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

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
		{"an empty value means absent: true", str(""), true},
		{"false again", str("false"), false},
		{"absent returns to true", nil, true},
	} {
		set(c.value)
		if got, ok := p.NewPoolsDefault(ctx); !ok || got != c.want {
			t.Errorf("%s: NewPoolsDefault = %v, %v; want %v, true", c.name, got, ok, c.want)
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
		return waitGPUPool(t, testPoolB, "GPUPool recreated", func(gp *v1alpha1.GPUPool) bool { //nolint:contextcheck // waitGPUPool polls with the suite's own bounded contexts
			return gp.UID != old.UID && len(gp.Status.Sizes) > 0
		})
	}

	setParam("false")
	if gp := recreate(); gp.Spec.OpenToEveryTeam(false) || !gp.Spec.SwitchedOn(false) || gp.Spec.TeamQuota != nil {
		t.Errorf("created with the setting false: spec %+v, want default false, enabled, no team quota", gp.Spec)
	}
	setParam("true")
	if gp := recreate(); !gp.Spec.OpenToEveryTeam(false) {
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
		gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(true), Default: new(true)}}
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
	if err := pool(func(gp *v1alpha1.GPUPool) { gp.Spec.TeamQuota = q("-1") }); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "should match") {
		t.Errorf("negative teamQuota: %v", err)
	}
	// A negative number (not a string) is refused by the rule on numbers; the pattern only sees strings.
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
	gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(true), Default: new(false)}}
	if err := adminClient.Create(ctx, gp); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), gp) })
	var got v1alpha1.GPUPool
	if err := adminClient.Get(ctx, client.ObjectKey{Name: name}, &got); err != nil || got.Spec.OpenToEveryTeam(false) {
		t.Errorf("default false became %v (%v)", got.Spec.Default, err)
	}
	// An object created without the fields keeps them out: what that means
	// depends on whether the pool is managed (SwitchedOn, OpenToEveryTeam).
	raw := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "opengpuaas.io/v1alpha1", "kind": "GPUPool",
		"metadata": map[string]any{"name": "gpu-raw-" + suffix + ".example.com"},
		"spec":     map[string]any{"deviceClassName": "gpu-raw-" + suffix + ".example.com"},
	}}
	if err := adminClient.Create(ctx, raw); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), raw) })
	if err := adminClient.Get(ctx, client.ObjectKey{Name: raw.GetName()}, &got); err != nil || got.Spec.Default != nil || got.Spec.Enabled != nil {
		t.Errorf("a pool created without enabled and default: %+v (%v)", got.Spec, err)
	}
}

// poolCreates is a writer that records the GPUPools the publisher creates and
// fails each, so that nothing after the create runs.
type poolCreates struct {
	client.Client
	created []v1alpha1.GPUPoolSpec
}

func (w *poolCreates) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	w.created = append(w.created, obj.(*v1alpha1.GPUPool).Spec)
	return fmt.Errorf("recorded")
}

// emptyPools lists no GPUPool.
type emptyPools struct{ client.Reader }

func (emptyPools) List(context.Context, client.ObjectList, ...client.ListOption) error { return nil }

// TestSyncGPUPoolsWaitsForSettings: with no settings stored yet a missing
// GPUPool is not created (it would be created with a guessed default that is
// never rewritten) and the next run retries; with settings it is created
// with the setting, which is read once for the whole pass.
func TestSyncGPUPoolsWaitsForSettings(t *testing.T) {
	ctx := testCtx(t)
	reads := 0
	known, value := false, false
	w := &poolCreates{}
	p := &SizesPublisher{reader: emptyPools{}, writer: w, pools: []string{"a", "b"}}
	p.newPoolsDefault = func(context.Context) (bool, bool) { reads++; return value, known }

	if err := p.syncGPUPools(ctx, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(w.created) != 0 {
		t.Fatalf("created %+v with no settings, want no create", w.created)
	}
	known = true // the settings are stored: false
	_ = p.syncGPUPools(ctx, nil, nil, nil)
	if len(w.created) != 2 || w.created[0].OpenToEveryTeam(false) || w.created[1].OpenToEveryTeam(false) {
		t.Errorf("created %+v with the setting false, want two pools with default false", w.created)
	}
	if reads != 2 {
		t.Errorf("the setting was read %d times in two passes over two missing pools, want once per pass", reads)
	}
}

// TestReadSettingsStoresBeforeNotifying: the reconcile that the keys-changed
// event triggers reads the new keys, never the stale ones. readSettings sends
// without waiting, so a receiver not yet parked (a slow runner) misses the
// event: that pass proves nothing and is run again, never waited on.
func TestReadSettingsStoresBeforeNotifying(t *testing.T) {
	const passes, maxMissed = 200, 200
	missed := 0
	for done := 0; done < passes; {
		p := NewTeamPublisher(nil, nil, policyParamsKey)
		p.reader = &concurrentReader{}
		p.keysChanged = make(chan event.GenericEvent) // unbuffered: the receiver wakes at the send
		stale := make(chan bool, 1)
		go func() {
			<-p.keysChanged
			_, ok := p.Keys()
			stale <- !ok
		}()
		time.Sleep(time.Millisecond) // most often the receiver is waiting by now
		p.readSettings(testCtx(t))
		select {
		case s := <-stale:
			if s {
				t.Fatal("the keys-changed event arrived before the new keys were stored")
			}
			done++
		case p.keysChanged <- event.GenericEvent{}:
			// The receiver still waited, so readSettings' send was dropped:
			// release the receiver and run the pass again.
			<-stale
			if missed++; missed > maxMissed {
				t.Fatalf("readSettings sent no keys-changed event in %d passes (%d proved)", missed, done)
			}
		}
	}
}
