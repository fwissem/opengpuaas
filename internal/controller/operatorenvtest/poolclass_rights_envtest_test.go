package operatorenvtest

import (
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/operator"
)

// testPoolClassRights: with nothing but the roles the install made, the
// controller reads the GPUPoolClasses and writes the allocation, and the
// portal reads one by name. Neither gets further.
func testPoolClassRights(t *testing.T) {
	const name = "rights.example.com"
	createdPoolClass(t, name)
	as := func(account string) client.Client {
		cfg := rest.CopyConfig(restCfg)
		cfg.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + appNS + ":" + account,
			Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + appNS, "system:authenticated"}}
		c, err := client.NewWithWatch(cfg, client.Options{Scheme: admin.Scheme()})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	status := func(c client.Client, body string) error {
		return c.Status().Patch(ctx, newPoolClass(name), client.RawPatch(types.MergePatchType, []byte(`{"status":`+body+`}`)))
	}
	requests := map[string]func(client.Client) error{
		"get":  func(c client.Client) error { return c.Get(ctx, client.ObjectKey{Name: name}, &v1alpha1.GPUPoolClass{}) },
		"list": func(c client.Client) error { return c.List(ctx, &v1alpha1.GPUPoolClassList{}) },
		"watch": func(c client.Client) error {
			w, err := c.(client.WithWatch).Watch(ctx, &v1alpha1.GPUPoolClassList{})
			if err == nil {
				w.Stop()
			}
			return err
		},
		"take the slot": func(c client.Client) error { return status(c, `{"allocation":{"controller":"envtest"}}`) },
		"a condition":   func(c client.Client) error { return status(c, `{"observedGeneration":7}`) },
		"slot and generation": func(c client.Client) error {
			return status(c, `{"observedGeneration":7,"allocation":{"controller":"x"}}`)
		},
		"accepted nodes": func(c client.Client) error { return status(c, `{"accepted":{"allNodes":true}}`) },
		"edit":           func(c client.Client) error { return mergePatch(c, name, someNodes, client.DryRunAll) },
		"create": func(c client.Client) error {
			return c.Create(ctx, newPoolClass("more-rights.example.com"), client.DryRunAll)
		},
		"delete": func(c client.Client) error { return c.Delete(ctx, newPoolClass(name), client.DryRunAll) },
	}
	for account, may := range map[string]map[string]bool{
		operator.ControllerSA: {"get": true, "list": true, "watch": true, "take the slot": true},
		operator.PortalSA:     {"get": true},
	} {
		c := as(account)
		for what, request := range requests {
			switch err := request(c); {
			case may[what] && err != nil:
				t.Errorf("%s, %s: %v", account, what, err)
			case !may[what] && !apierrors.IsForbidden(err):
				t.Errorf("%s, %s: %v, want forbidden", account, what, err)
			}
		}
	}
	if a := judged(t, name).Status.Allocation; a == nil || a.Controller != "envtest" {
		t.Errorf("the slot is %+v", a)
	}
}
