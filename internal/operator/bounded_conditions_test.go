package operator

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// maxConditionMessage is the limit of the CRD: with one longer message the API
// server refuses the whole status.
const maxConditionMessage = 32768

func wantBounded(t *testing.T, cr *v1alpha1.OpenGPUaaS, reason string) {
	t.Helper()
	found := 0
	for _, c := range cr.Status.Conditions {
		if len(c.Message) > maxConditionMessage {
			t.Errorf("%s takes %d characters, more than %d", c.Type, len(c.Message), maxConditionMessage)
		}
		if c.Reason == reason {
			found++
			if !strings.Contains(c.Message, " more") {
				t.Errorf("%s does not say how many names are left out", c.Type)
			}
		}
	}
	if found != 2 { // the part and Ready
		t.Errorf("%d conditions with the reason %s, want 2", found, reason)
	}
}

type bindingsKube struct {
	nsKube
	bindings []rbacv1.RoleBinding
}

func (k *bindingsKube) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if l, ok := list.(*rbacv1.RoleBindingList); ok {
		l.Items = k.bindings
		return nil
	}
	return k.nsKube.List(ctx, list, opts...)
}

// TestNamespaceConditionsAreBounded: what somebody left in the application
// namespace never makes a status the API server refuses.
func TestNamespaceConditionsAreBounded(t *testing.T) {
	t.Parallel()
	want, err := Render(FromSpec(baseSpec(), Images{}))
	if err != nil {
		t.Fatal(err)
	}
	ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: DefaultNamespace, UID: "ns", ResourceVersion: "1", Labels: map[string]string{ApplicationNamespaceLabel: "true"}}}
	pods := &bindingsKube{nsKube: nsKube{ns: ns, workloads: map[string]map[string]string{}}}
	roles := &bindingsKube{nsKube: nsKube{ns: ns}}
	for i := range 200 {
		name := fmt.Sprintf("%0253d", i)
		pods.workloads["Pod/"+name] = nil
		roles.bindings = append(roles.bindings, rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DefaultNamespace}})
	}
	for reason, kube := range map[string]*bindingsKube{"UnexpectedServiceAccounts": pods, "UnexpectedRoleBindings": roles} {
		cr := &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{UID: "cr"}}
		if ok, _, err := (&Reconciler{Kube: kube}).acceptNamespace(t.Context(), cr, DefaultNamespace, want); ok || err != nil {
			t.Fatalf("%s: accepted %v, %v", reason, ok, err)
		}
		wantBounded(t, cr, reason)
	}
}

// TestPoolConditionsAreBounded: the worst case names removed pools and removed
// protected classes twice, beside the lists of the spec at their greatest.
func TestPoolConditionsAreBounded(t *testing.T) {
	t.Parallel()
	names := func(kind string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("%s%0252d", kind, i)
		}
		return out
	}
	pools, protected, acknowledged := names("p", 32), names("q", 32), names("a", 32)
	carried := &v1alpha1.OpenGPUaaSSettings{Pools: names("r", 32), ProtectedDeviceClasses: names("u", 32)}
	settings := Settings{Pools: pools, ProtectedDeviceClasses: protected, AcknowledgedDeviceClasses: acknowledged}
	// Without a driver a class may bypass the pools; pinned to one, it cannot be
	// judged while the pools have no DeviceClass.
	var others, pinned []resourcev1.DeviceClass
	for _, list := range [][]string{names("x", 200), carried.Pools, carried.ProtectedDeviceClasses, acknowledged} {
		for _, name := range list {
			others = append(others, deviceClass(name, ""))
			pinned = append(pinned, deviceClass(name, `device.driver == "gpu.example.com"`))
		}
	}
	var own []resourcev1.DeviceClass
	for _, name := range pools {
		own = append(own, deviceClass(name, `device.driver == "gpu.example.com"`))
	}
	for reason, classes := range map[string][]resourcev1.DeviceClass{
		ReasonUnprotectedDeviceClasses:      append(own, others...),
		ReasonDeviceClassMissingUnprotected: pinned,
	} {
		cr := &v1alpha1.OpenGPUaaS{}
		if ok, err := (&Reconciler{Kube: &classKube{classes: classes}}).checkPools(t.Context(), cr, settings, carried, nil); ok || err != nil {
			t.Fatalf("%s: %v, %v", reason, ok, err)
		}
		wantBounded(t, cr, reason)
	}
}

// TestSettingsDescriptionIsBounded: a pool list changed twice before the
// roll-out carries three lists.
func TestSettingsDescriptionIsBounded(t *testing.T) {
	t.Parallel()
	var names []string
	for i := range 200 {
		names = append(names, fmt.Sprintf("%0253d", i))
	}
	carried := v1alpha1.OpenGPUaaSSettings{Pools: names, ProtectedDeviceClasses: names, AllocationPodTolerationKeys: names}
	got := transitionalMessage(carried, v1alpha1.OpenGPUaaSSettings{})
	if len(got) > maxConditionMessage || strings.Count(got, " more") != 3 {
		t.Errorf("%d characters, %d lists cut", len(got), strings.Count(got, " more"))
	}
}

// TestFinalizersAreBounded: anybody who writes a DeviceClass can add them.
func TestFinalizersAreBounded(t *testing.T) {
	t.Parallel()
	now := metav1.Now()
	live := deviceClass("a100", "")
	live.DeletionTimestamp = &now
	for i := range 200 {
		live.Finalizers = append(live.Finalizers, fmt.Sprintf("example.com/%0200d", i))
	}
	if d, _ := NextClassStep(ClassState{Live: &live, Ours: true}, ClassMemory{}); len(d.Text) > maxConditionMessage || !strings.Contains(d.Text, " more. It is made again") {
		t.Errorf("%d characters: %.80s", len(d.Text), d.Text)
	}
}

// profilesKube offers a hardware profile for each of its reservations, which
// name none.
type profilesKube struct {
	classKube
	reservations []v1alpha1.GPUReservation
}

func (k *profilesKube) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	from, to, next, err := onePage(len(k.reservations), opts)
	if err == nil {
		list.(*v1alpha1.GPUReservationList).Items = k.reservations[from:to]
		list.SetContinue(next)
	}
	return err
}

func (k *profilesKube) Get(_ context.Context, key client.ObjectKey, obj client.Object) error {
	obj.SetLabels(map[string]string{"app.kubernetes.io/part-of": "opengpuaas"})
	obj.SetOwnerReferences([]metav1.OwnerReference{{UID: types.UID(key.Name), Controller: new(true)}})
	return nil
}

func TestOfferedProfilesAreBounded(t *testing.T) {
	t.Parallel()
	k := &profilesKube{}
	for i := range 200 {
		name := fmt.Sprintf("%0253d", i)
		ga := v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", UID: types.UID(name)}}
		ga.Status.ClaimName = name
		k.reservations = append(k.reservations, ga)
	}
	got, err := (&Reconciler{Kube: k}).offeredProfiles(t.Context(), optionRemoval{})
	if err != nil || len(got) > maxConditionMessage || !strings.Contains(got, " more") {
		t.Errorf("%d characters, %v: %.80s", len(got), err, got)
	}
}
