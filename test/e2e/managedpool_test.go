//go:build e2e && managedpool

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// The scenario of the managed pools needs an application installed by the
// operator (an OpenGPUaaS), which the other scenarios do not have. So it has
// its own build tag, and is never skipped:
//
//	E2E_MANAGED_MODELS=<a,b>    product names of two card models that no pool
//	                            made by hand has (required); on the simulated
//	                            driver SIM-D1-80GB,SIM-D2-80GB
//	E2E_MANAGED_MEMORY=<size>   a slice size of the first; not set: a whole card
//	make e2e-managedpool        green only when every test that
//	                            hack/e2e-managedpool.sh lists has passed
//
// The OpenGPUaaS needs spec.minimumDuration 1s, because the operator puts back
// what the suite would write, at least one pool made by hand, and in
// protectedDeviceClasses every other class that gives these cards. Each run
// adds two names to the list of used names for good.

// managedPool makes a pool of every card of the model, and takes it away at
// the end of the test.
func managedPool(t *testing.T, name, model string) *v1alpha1.GPUPoolClass {
	t.Helper()
	c := &v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.GPUPoolClassSpec{Model: model, AllNodes: true}}
	if err := k8sClient.Create(opContext(t), c); err != nil {
		t.Fatalf("create GPUPoolClass %s: %v", c.Name, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, c); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete GPUPoolClass %s: %v", c.Name, err)
		}
	})
	return c
}

// accepted is the verdict of the operator on the pool, and what it says.
func accepted(ctx context.Context, name string) (bool, *metav1.Condition, error) {
	var c v1alpha1.GPUPoolClass
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &c); err != nil {
		return false, nil, err
	}
	v := meta.FindStatusCondition(c.Status.Conditions, "Accepted")
	return v != nil && v.Status == metav1.ConditionTrue, v, nil
}

// wantedClass is the whole DeviceClass the pool must get, from the cards the
// drivers publish and not from what the operator noted about them.
func wantedClass(t *testing.T, c *v1alpha1.GPUPoolClass) *resourcev1.DeviceClass {
	t.Helper()
	var cr v1alpha1.OpenGPUaaS
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, &cr); err != nil {
		t.Fatalf("the managed pools need an application installed by the operator: %v", err)
	}
	var published resourcev1.ResourceSliceList
	if err := k8sClient.List(opContext(t), &published); err != nil {
		t.Fatal(err)
	}
	p := pools.ManagedPool{Name: c.Name, UID: c.UID, Attribute: cr.Spec.Attributes.Product, Model: c.Spec.Model}
	for _, s := range published.Items {
		for _, d := range s.Spec.Devices {
			product := strings.TrimPrefix(p.Attribute, s.Spec.Driver+"/")
			a, ok := d.Attributes[resourcev1.QualifiedName(product)]
			if !ok {
				a = d.Attributes[resourcev1.QualifiedName(s.Spec.Driver+"/"+product)]
			}
			if a.StringValue == nil || *a.StringValue != p.Model {
				continue
			}
			if p.Driver != "" && p.Driver != s.Spec.Driver {
				t.Fatalf("%s and %s both publish %s", p.Driver, s.Spec.Driver, p.Model)
			}
			p.Driver = s.Spec.Driver
		}
	}
	want, err := p.DeviceClass()
	if err != nil {
		t.Fatalf("no driver publishes %s in the attribute %q: %v", p.Model, p.Attribute, err)
	}
	return want
}

// unprotected says which of the policies that must know the name of a pool
// before it has a DeviceClass does not refuse for it now; empty: all do.
func unprotected(ctx context.Context, name string) string {
	for _, policy := range []string{"managed-deviceclass-protection", "gpupool-write-protection", "gpu-claim-write-protection",
		"gpu-claim-template-write-protection", "gpu-extended-resource-protection"} {
		var p admissionregistrationv1.ValidatingAdmissionPolicy
		var b admissionregistrationv1.ValidatingAdmissionPolicyBinding
		if err := errors.Join(k8sClient.Get(ctx, client.ObjectKey{Name: policy}, &p), k8sClient.Get(ctx, client.ObjectKey{Name: policy}, &b)); err != nil {
			return err.Error()
		}
		named := slices.ContainsFunc(p.Spec.Variables, func(v admissionregistrationv1.Variable) bool {
			return (v.Name == "managedNames" || v.Name == "managedPools") && (strings.Contains(v.Expression, "'"+name+"'") || strings.Contains(v.Expression, `"`+name+`"`))
		})
		if !named || !slices.Contains(b.Spec.ValidationActions, admissionregistrationv1.Deny) {
			return policy
		}
	}
	return ""
}

// waitAccepted waits until the pool is accepted, and at each look checks what
// must hold until then: no DeviceClass before its protection was seen for 190
// seconds, none but the one it must have, no True without it, and also. It is
// called as soon as the pool is made: the protection may be there at once.
func waitAccepted(t *testing.T, c *v1alpha1.GPUPoolClass, also func(ctx context.Context) error) {
	t.Helper()
	want := wantedClass(t, c)
	began := time.Now()
	var protected time.Time // since when, without a gap; zero: it is not
	class := false
	last := ""
	poll(t, 15*time.Minute, "pool "+c.Name+" accepted", func(ctx context.Context) (bool, string) {
		if also != nil {
			if err := also(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if missing := unprotected(ctx, c.Name); missing != "" {
			protected = time.Time{}
		} else if protected.IsZero() {
			protected = time.Now()
			t.Logf("%s: protected after %s", c.Name, time.Since(began).Round(time.Second))
		}
		ok, v, err := accepted(ctx, c.Name)
		if err != nil || v == nil {
			return false, fmt.Sprint(err)
		}
		if said := v.Reason + ": " + v.Message; said != last {
			last = said
			t.Logf("%s after %s: %s", c.Name, time.Since(began).Round(time.Second), said)
		}
		// Read after the verdict: a True without its DeviceClass is seen.
		var dc resourcev1.DeviceClass
		err = k8sClient.Get(ctx, client.ObjectKey{Name: c.Name}, &dc)
		switch {
		case err == nil && !class:
			class = true
			t.Logf("%s: DeviceClass there after %s", c.Name, time.Since(began).Round(time.Second))
			// The test may see the protection some looks late, never early.
			if seen := time.Since(protected); protected.IsZero() || seen < 190*time.Second-5*pollInterval {
				t.Errorf("the DeviceClass came when its protection was seen since %v, want for 190 seconds", protected)
			}
		case ok && err != nil:
			t.Errorf("accepted, and its DeviceClass: %v", err)
		}
		if err == nil {
			if diff := pools.DeviceClassDifference(&dc, want); diff != "" {
				t.Errorf("the %s of the DeviceClass is not as it must be: %+v, want %+v", diff, dc, want)
			}
		}
		return ok, last
	})
	t.Logf("%s: accepted after %s", c.Name, time.Since(began).Round(time.Second))
}

// runningPod starts a pod on the claim and waits until it runs.
func runningPod(t *testing.T, ns, name, claim string) *corev1.Pod {
	t.Helper()
	pod := consumerPod(ns, name, claim)
	if err := k8sClient.Create(opContext(t), pod); err != nil {
		t.Fatalf("create pod %s: %v", name, err)
	}
	poll(t, 3*time.Minute, "pod "+name+" running", func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
			return false, err.Error()
		}
		return pod.Status.Phase == corev1.PodRunning, podSeen(pod)
	})
	return pod
}

// TestManagedPool follows one pool from its GPUPoolClass to its removal: it
// opens only after its DeviceClass was protected, made and read back; nobody
// else writes that DeviceClass, and those of other products are nobody's
// business; it gives a GPU only once it is switched on, has a price and is
// open to the team; a binding that is taken away and a second pool never close
// it; and work goes on while it is being removed.
func TestManagedPool(t *testing.T) {
	requireAssignmentAPI(t)
	first, second, two := strings.Cut(os.Getenv("E2E_MANAGED_MODELS"), ",")
	if !two {
		t.Fatal("E2E_MANAGED_MODELS must be the product names of two card models without a pool")
	}
	size, on := os.Getenv("E2E_MANAGED_MEMORY"), map[string]any{"enabled": true}
	if size == "" {
		on["mode"] = v1alpha1.PoolModeWholeCard
	}
	ns := newTestNamespace(t, "managed")
	joinTeam(t, ns)
	c := managedPool(t, ns, strings.TrimSpace(first))

	// 1. The settings are made closed, and stay so.
	waitAccepted(t, c, func(ctx context.Context) error {
		var gp v1alpha1.GPUPool
		err := k8sClient.Get(ctx, client.ObjectKey{Name: c.Name}, &gp)
		if err == nil && gp.Spec.SwitchedOn(true) {
			return errors.New("the pool was made switched on")
		}
		return client.IgnoreNotFound(err)
	})
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: c.Name}, &v1alpha1.GPUPool{}); err != nil {
		t.Fatalf("accepted, and its settings: %v", err)
	}

	t.Run("its DeviceClass is nobody else's", func(t *testing.T) {
		admin := func(name, generate string) *resourcev1.DeviceClass {
			return &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: name, GenerateName: generate},
				Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: `device.driver == "other.example.com"`}}}}}
		}
		const refused = "belongs to a pool that OpenGPUaaS manages"
		label := client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"labels":{"opengpuaas/test":"true"}}}`))
		waitDenied(t, "an administrator changes it", func(ctx context.Context) error {
			return k8sClient.Patch(ctx, admin(c.Name, ""), label, client.DryRunAll)
		}, refused)
		waitDenied(t, "an administrator deletes it", func(ctx context.Context) error {
			return k8sClient.Delete(ctx, admin(c.Name, ""), client.DryRunAll)
		}, refused)
		for _, other := range []*resourcev1.DeviceClass{admin(c.Name+"-other", ""), admin("", c.Name+"-")} {
			if err := k8sClient.Create(opContext(t), other); err != nil {
				t.Fatalf("another product creates its class: %v", err)
			}
			if err := k8sClient.Patch(opContext(t), other, label); err != nil {
				t.Errorf("another product changes its class: %v", err)
			}
			if err := k8sClient.Delete(opContext(t), other); err != nil {
				t.Errorf("another product deletes its class: %v", err)
			}
		}
		grantEdit(t, ns)
		waitDenied(t, "a user claims through it", func(ctx context.Context) error {
			return userClient(t).Create(ctx, &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "by-hand"},
				Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{
					Name: "gpu", Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: c.Name},
				}}}}}, client.DryRunAll)
		}, "request a GPU with a GPUReservation")
	})

	// 2. Each of the settings is needed. While the pool is switched off a new
	// request is refused, and one that waits already goes on waiting. A team
	// without access is told of that before the price.
	ga := newAssignment(ns, "work")
	ga.Spec.Pool, ga.Spec.Memory = c.Name, nil
	if size != "" {
		ga.Spec.Memory = sliceOf(size)
	}
	set := func(spec map[string]any) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"spec": spec})
		if err != nil {
			t.Fatal(err)
		}
		if err := k8sClient.Patch(opContext(t), &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: c.Name}}, client.RawPatch("application/merge-patch+json", body)); err != nil {
			t.Fatalf("set %v: %v", spec, err)
		}
	}
	try := func(ctx context.Context) error { return k8sClient.Create(ctx, ga.DeepCopy(), client.DryRunAll) }
	waitDenied(t, "a request while the pool is switched off", try, "pool "+c.Name+" is switched off by an administrator")
	set(on)
	// The policy reads the settings through an informer.
	poll(t, time.Minute, "a request taken once the pool is switched on", func(ctx context.Context) (bool, string) {
		err := try(ctx)
		return err == nil, fmt.Sprint(err)
	})
	createAssignment(t, ga)
	for _, step := range []struct {
		waits string
		then  map[string]any
	}{
		{v1alpha1.ReasonPoolNotOpen, map[string]any{"enabled": false}},
		{v1alpha1.ReasonPoolDisabled, on},
		{v1alpha1.ReasonPoolNotOpen, map[string]any{"default": true}},
		{v1alpha1.ReasonNoPriceInForce, map[string]any{"pricing": []any{map[string]any{
			"from": clusterNow(t).Add(-time.Hour).Format(time.RFC3339), "costPerGBHour": "1", "costPerCardHour": "1"}}}},
	} {
		waitForAssignment(t, ga, 2*time.Minute, "waiting with "+step.waits, func(g *v1alpha1.GPUReservation) bool {
			// The status names the claim before it exists: the claim itself is looked up.
			if err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: ns, Name: "gpur-" + ga.Name}, &resourcev1.ResourceClaim{}); !apierrors.IsNotFound(err) {
				t.Fatalf("the claim while the pool is closed: %v, want not found", err)
			}
			r := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved)
			return r != nil && r.Status == metav1.ConditionFalse && r.Reason == step.waits
		})
		set(step.then)
	}
	got := waitReserved(t, ga)
	if got.Status.ClaimName != "gpur-"+ga.Name {
		t.Fatalf("the claim is %s, not the one looked up while the pool was closed", got.Status.ClaimName)
	}
	pod := runningPod(t, ns, "one", got.Status.ClaimName)
	got = waitForAssignment(t, ga, 2*time.Minute, "Reserved with an end", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ExpiresAt != nil
	})
	claim := getClaim(t, ns, got.Status.ClaimName)

	// undisturbed: the pool never stopped being accepted, and its work is the
	// same, with the same end.
	_, before, err := accepted(opContext(t), c.Name)
	if err != nil {
		t.Fatal(err)
	}
	undisturbed := func(ctx context.Context) error {
		ok, now, err := accepted(ctx, c.Name)
		if err != nil {
			return err
		}
		if !ok || !now.LastTransitionTime.Equal(&before.LastTransitionTime) {
			return fmt.Errorf("the pool in use was closed: %+v", now)
		}
		var p corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &p); err != nil {
			return err
		}
		if p.UID != pod.UID || p.Status.Phase != corev1.PodRunning || p.Status.ContainerStatuses[0].RestartCount != 0 {
			return fmt.Errorf("the pod was disturbed: %s", podSeen(&p))
		}
		var g v1alpha1.GPUReservation
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &g); err != nil {
			return err
		}
		if g.Status.Device != got.Status.Device || g.Status.ExpiresAt == nil || !g.Status.ExpiresAt.Equal(got.Status.ExpiresAt) {
			return fmt.Errorf("the reservation changed: device %q, end %v", g.Status.Device, g.Status.ExpiresAt)
		}
		var held resourcev1.ResourceClaim
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), &held); err != nil {
			return err
		}
		if held.UID != claim.UID {
			return fmt.Errorf("the claim was replaced: %s", held.Name)
		}
		return nil
	}

	t.Run("a binding that is taken away comes back", func(t *testing.T) {
		const name = "gpu-claim-write-protection"
		var binding admissionregistrationv1.ValidatingAdmissionPolicyBinding
		if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: name}, &binding); err != nil {
			t.Fatal(err)
		}
		gone := binding.UID
		if err := k8sClient.Delete(opContext(t), &binding); err != nil {
			t.Fatal(err)
		}
		poll(t, 12*time.Minute, "the binding back", func(ctx context.Context) (bool, string) {
			if err := undisturbed(ctx); err != nil {
				t.Fatal(err)
			}
			err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &binding)
			return err == nil && binding.UID != gone, fmt.Sprint(err)
		})
	})

	t.Run("a second pool closes nothing", func(t *testing.T) {
		waitAccepted(t, managedPool(t, ns+"-b", strings.TrimSpace(second)), undisturbed)
	})

	// 3. Removed while it is used: the work goes on, a second pod too.
	if err := k8sClient.Delete(opContext(t), c); err != nil {
		t.Fatal(err)
	}
	runningPod(t, ns, "two", got.Status.ClaimName)
	var p corev1.Pod
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(pod), &p); err != nil || p.UID != pod.UID || p.Status.Phase != corev1.PodRunning {
		t.Fatalf("the first pod while the pool is being removed: %s, %v", podSeen(&p), err)
	}
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(c), &v1alpha1.GPUPoolClass{}); err != nil {
		t.Fatalf("the pool went while it was in use: %v", err)
	}
	deleteAssignment(t, ga)
	poll(t, 15*time.Minute, "the pool and its DeviceClass gone", func(ctx context.Context) (bool, string) {
		pool := k8sClient.Get(ctx, client.ObjectKeyFromObject(c), &v1alpha1.GPUPoolClass{})
		class := k8sClient.Get(ctx, client.ObjectKey{Name: c.Name}, &resourcev1.DeviceClass{})
		if apierrors.IsNotFound(pool) && !apierrors.IsNotFound(class) {
			t.Fatalf("the pool went before its DeviceClass: %v", class)
		}
		return apierrors.IsNotFound(pool), fmt.Sprint(pool)
	})
}
