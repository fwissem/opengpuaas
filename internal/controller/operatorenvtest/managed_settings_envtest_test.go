package operatorenvtest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/operator"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The settings of a managed pool under gpupool-write-protection. The policy
// is the one of deploy/base, under a name of its own so that it meets no
// other test, with this list of pools.
const (
	settingsManaged   = "managed.example.com"
	settingsUnmanaged = "unmanaged.example.com"
	settingsPolicy    = "envtest-managed-settings"
	keptDenial        = "the settings of a managed pool cannot be deleted while its GPUPoolClass exists"
	closedDenial      = "the GPU portal controller creates the settings of a managed pool closed"
)

// protectSettings puts the policy in place with these managed pools, the pools
// the controller offers besides settingsUnmanaged, and waits until it is
// enforced; at the end it waits until it no longer is.
func protectSettings(t *testing.T, managed ...string) {
	t.Helper()
	file, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "base", "policies", "gpupool-write-protection.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	docs := bytes.SplitN(file, []byte("\n---\n"), 2)
	var policy admissionregistrationv1.ValidatingAdmissionPolicy
	var binding admissionregistrationv1.ValidatingAdmissionPolicyBinding
	if err := yaml.UnmarshalStrict(docs[0], &policy); err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict(docs[1], &binding); err != nil {
		t.Fatal(err)
	}
	list := func(names ...string) string {
		quoted := make([]string, len(names))
		for i, n := range names {
			quoted[i] = fmt.Sprintf("%q", n)
		}
		return "[" + strings.Join(quoted, ", ") + "]"
	}
	set := map[string]string{
		"controllerServiceAccount": fmt.Sprintf("%q", "system:serviceaccount:"+appNS+":"+operator.ControllerSA),
		"pools":                    list(append(managed, settingsUnmanaged)...),
		"managedPools":             list(managed...),
	}
	for i, v := range policy.Spec.Variables {
		if e, ok := set[v.Name]; ok {
			policy.Spec.Variables[i].Expression = e
			delete(set, v.Name)
		}
	}
	if len(set) != 0 {
		t.Fatalf("the policy has no variable for %v", set)
	}
	policy.Name, binding.Name, binding.Spec.PolicyName = settingsPolicy, settingsPolicy, settingsPolicy
	enforced := func() bool {
		err := asMaster(t, controllerUser()).Create(context.Background(), settingsOf("not-a-listed-pool.example.com"), client.DryRunAll)
		return apierrors.IsForbidden(err) && strings.Contains(err.Error(), settingsPolicy)
	}
	t.Cleanup(func() {
		_ = admin.Delete(context.Background(), &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: settingsPolicy}})
		_ = admin.Delete(context.Background(), &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: settingsPolicy}})
		eventually(t, "the policy is gone", func() error {
			if enforced() {
				return errors.New("still enforced")
			}
			return nil
		})
	})
	for _, o := range []client.Object{&policy, &binding} {
		if err := admin.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "the policy is enforced", func() error {
		if !enforced() {
			return errors.New("not enforced yet")
		}
		return nil
	})
}

func controllerUser() string { return "system:serviceaccount:" + appNS + ":" + operator.ControllerSA }

// asMaster is a client of this identity that RBAC stops from nothing, so that
// only the policy stands between it and the write.
func asMaster(t *testing.T, user string) client.Client {
	t.Helper()
	c := rest.CopyConfig(restCfg)
	c.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:masters", "system:authenticated"}}
	cl, err := client.New(c, client.Options{Scheme: admin.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	return cl
}

func refusedWith(err error, text string) error {
	if apierrors.IsForbidden(err) && strings.Contains(err.Error(), text) {
		return nil
	}
	return fmt.Errorf("not refused with %q: %v", text, err)
}

func settingsOf(name string) *v1alpha1.GPUPool {
	return &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(true), Default: new(true)}}
}

// closedSettings are what the controller creates for a managed pool.
func closedSettings(t *testing.T, name string) *v1alpha1.GPUPool {
	t.Helper()
	spec, err := pools.EffectivePoolSpec(name, nil, pools.PoolSettingsManagedNew, true)
	if err != nil {
		t.Fatal(err)
	}
	return &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
}

// settingsFile is the GPUPool as Git holds it: open, with a price.
const settingsFile = `
apiVersion: opengpuaas.io/v1alpha1
kind: GPUPool
metadata:
  name: %s
spec:
  deviceClassName: %[1]s
  enabled: true
  default: true
  pricing:
  - from: "2026-01-01T00:00:00Z"
    costPerGBHour: "0.5"
`

// applySettings applies Git's file and takes over the fields someone else set.
func applySettings(t *testing.T, name string) error {
	t.Helper()
	return serverSideApply(t, name, client.ForceOwnership)
}

func serverSideApply(t *testing.T, name string, opts ...client.PatchOption) error {
	t.Helper()
	u := unstr("opengpuaas.io/v1alpha1", "GPUPool")
	if err := yaml.Unmarshal(fmt.Appendf(nil, settingsFile, name), &u.Object); err != nil {
		t.Fatal(err)
	}
	return admin.Patch(ctx, u, client.Apply, append(opts, client.FieldOwner("git"))...) //nolint:staticcheck // the typed Apply needs generated types
}

func dropSettings(name string) { _ = admin.Delete(context.Background(), settingsOf(name)) }

// TestManagedPoolSettingsCannotBeDeleted: the settings of a managed pool are
// pruned by nobody and in no way, and keep their price; those of a pool that
// has no class, or no longer has one, are deleted as before.
func TestManagedPoolSettingsCannotBeDeleted(t *testing.T) {
	for _, name := range []string{settingsManaged, settingsUnmanaged} {
		if err := applySettings(t, name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { dropSettings(name) }) // runs after the policy is gone
	}
	t.Run("managed", func(t *testing.T) {
		protectSettings(t, settingsManaged)
		for _, user := range []string{"envtest-pool-admin", "system:serviceaccount:gitops:sync-cluster", controllerUser(),
			"system:serviceaccount:" + appNS + ":" + operator.PortalSA, operatorUser, "system:serviceaccount:kube-system:generic-garbage-collector"} {
			c := asMaster(t, user)
			for how, opts := range map[string][]client.DeleteOption{
				"background": nil, "foreground": {client.PropagationPolicy(metav1.DeletePropagationForeground)}, "at once": {client.GracePeriodSeconds(0)},
			} {
				if err := refusedWith(c.Delete(ctx, settingsOf(settingsManaged), opts...), keptDenial); err != nil {
					t.Errorf("%s, %s: %v", user, how, err)
				}
			}
			if err := c.Delete(ctx, settingsOf(settingsUnmanaged), client.DryRunAll); err != nil {
				t.Errorf("%s deletes the settings of a pool without a class: %v", user, err)
			}
		}
		if err := refusedWith(admin.DeleteAllOf(ctx, &v1alpha1.GPUPool{}, client.DryRunAll), keptDenial); err != nil {
			t.Errorf("delete of the whole collection: %v", err)
		}
		var kept v1alpha1.GPUPool
		if err := admin.Get(ctx, client.ObjectKey{Name: settingsManaged}, &kept); err != nil {
			t.Fatal(err)
		}
		if kept.DeletionTimestamp != nil || len(kept.Spec.Pricing) != 1 || kept.Spec.Pricing[0].CostPerGBHour != "0.5" {
			t.Errorf("after the refused deletes: %+v, want the price as it was", kept)
		}
	})
	t.Run("the class is gone", func(t *testing.T) {
		protectSettings(t)
		if err := admin.Delete(ctx, settingsOf(settingsManaged)); err != nil {
			t.Error(err)
		}
	})
}

// TestManagedPoolSettingsCreatedClosed: the controller creates the settings
// of a managed pool switched off and not default, and nothing else; those of
// a pool without a class switched on, as before.
func TestManagedPoolSettingsCreatedClosed(t *testing.T) {
	protectSettings(t, settingsManaged)
	c := asMaster(t, controllerUser())
	for _, tt := range []struct {
		pool             string
		enabled, def, ok bool
	}{
		{settingsManaged, false, false, true},
		{settingsManaged, true, false, false},
		{settingsManaged, false, true, false},
		{settingsManaged, true, true, false},
		{settingsUnmanaged, true, true, true},
		{settingsUnmanaged, true, false, true},
		{settingsUnmanaged, false, false, false},
	} {
		gp := settingsOf(tt.pool)
		gp.Spec.Enabled, gp.Spec.Default = new(tt.enabled), new(tt.def)
		err := c.Create(ctx, gp, client.DryRunAll)
		if tt.ok && err != nil {
			t.Errorf("%+v: %v", tt, err)
		}
		if text := map[bool]string{true: closedDenial, false: "switched on"}[tt.pool == settingsManaged]; !tt.ok && refusedWith(err, text) != nil {
			t.Errorf("%+v: %v, want refused with %q", tt, err, text)
		}
		if err := asMaster(t, "envtest-pool-admin").Create(ctx, gp.DeepCopy(), client.DryRunAll); err != nil {
			t.Errorf("an administrator, %+v: %v", tt, err)
		}
	}
	priced := closedSettings(t, settingsManaged)
	priced.Spec.Pricing = []v1alpha1.PriceWeight{{From: metav1.Now(), CostPerGBHour: "1"}}
	if err := refusedWith(c.Create(ctx, priced, client.DryRunAll), "pricing"); err != nil {
		t.Errorf("closed with a price: %v", err)
	}
}

// TestManagedPoolSettingsByGit: Git's file before, after and at the same time
// as the controller's create gives the file's settings, with nothing of it
// lost; until it is there the pool is closed, also to a team that was granted
// it. A name serves one order: the settings stay while the class exists.
func TestManagedPoolSettingsByGit(t *testing.T) {
	const controllerFirst, gitFirst, together = "a.managed.example.com", "b.managed.example.com", "c.managed.example.com"
	names := []string{controllerFirst, gitFirst, together}
	t.Cleanup(func() { // after the policy is gone
		for _, name := range names {
			dropSettings(name)
		}
	})
	protectSettings(t, names...)
	controller := asMaster(t, controllerUser())
	usable := func(name string) bool {
		var list v1alpha1.GPUPoolList
		if err := admin.List(ctx, &list); err != nil {
			t.Fatal(err)
		}
		p, _ := pools.NewCatalog(names, list.Items, nil, pools.CatalogOptions{NewPoolsDefault: true, Managed: names}).Pool(name)
		granted := teams.Policy{Enabled: true, Pools: map[string]teams.PoolPolicy{name: {Access: v1alpha1.PoolAccessOn}}}
		return !p.SwitchedOff() && pools.ForTeam(p, granted, pools.AnyLevel).Open
	}
	create := func(name string) error { return controller.Create(ctx, closedSettings(t, name)) }
	for name, steps := range map[string]func() error{
		controllerFirst: func() error {
			if err := create(controllerFirst); err != nil {
				return err
			}
			if usable(controllerFirst) {
				t.Error("open with the settings the controller made")
			}
			// The controller set enabled and default: a server-side apply
			// that does not take them over is refused, and opens nothing.
			if err := serverSideApply(t, controllerFirst); !apierrors.IsConflict(err) {
				return fmt.Errorf("server-side apply without force: %w, want a conflict", err)
			}
			if usable(controllerFirst) {
				t.Error("open after a refused apply")
			}
			return applySettings(t, controllerFirst)
		},
		gitFirst: func() error {
			if err := applySettings(t, gitFirst); err != nil {
				return err
			}
			if err := create(gitFirst); !apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("the controller's create: %w, want already exists", err)
			}
			return nil
		},
		together: func() error {
			var wg sync.WaitGroup
			var git, made error
			wg.Go(func() { git = applySettings(t, together) })
			wg.Go(func() { made = create(together) })
			wg.Wait()
			if made != nil && !apierrors.IsAlreadyExists(made) {
				return made
			}
			if apierrors.IsAlreadyExists(git) || apierrors.IsConflict(git) { // Git syncs again
				git = applySettings(t, together)
			}
			return git
		},
	} {
		if usable(name) {
			t.Errorf("%s: open without settings", name)
		}
		if err := steps(); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var gp v1alpha1.GPUPool
		if err := admin.Get(ctx, client.ObjectKey{Name: name}, &gp); err != nil {
			t.Fatal(err)
		}
		if !gp.Spec.SwitchedOn(false) || !gp.Spec.OpenToEveryTeam(false) || len(gp.Spec.Pricing) != 1 || !usable(name) {
			t.Errorf("%s: %+v, want the file's settings", name, gp.Spec)
		}
	}
}
