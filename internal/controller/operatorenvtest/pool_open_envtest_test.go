package operatorenvtest

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/operator"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// TestOpeningAgainstTheController: what the page says before a pool is opened
// is what the controller then writes on it (condition Open): everything that is
// missing, a price that starts later, and open. The API server takes the switch
// as the page saves it.
func TestOpeningAgainstTheController(t *testing.T) {
	if !exists(t, &corev1.ConfigMap{}, paramsKey) {
		reconcile(t) // the service levels
	}
	_, w := portalPools(t)
	const name, team = "opening.example.com", "opening-team"
	settings := closedSettings(t, name)
	if err := admin.Create(ctx, settings); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dropSettings(name) })
	freshPool(t, w, name, theNodes("judge-node"))
	runPublisher(t, name)

	h, jar := pricePages(t, name), map[string]*http.Cookie{}
	now := func() *v1alpha1.GPUPool {
		t.Helper()
		var gp v1alpha1.GPUPool
		if err := admin.Get(ctx, client.ObjectKey{Name: name}, &gp); err != nil {
			t.Fatal(err)
		}
		return &gp
	}
	change := func(edit func(*v1alpha1.GPUPool)) {
		t.Helper()
		eventually(t, "the settings are changed", func() error {
			gp := now()
			edit(gp)
			return admin.Update(ctx, gp)
		})
	}
	// condition waits for what the controller says of the settings as they are.
	condition := func(what string, is func(*metav1.Condition) bool) string {
		t.Helper()
		var c *metav1.Condition
		eventuallyWithin(t, 30*time.Second, what, func() error {
			gp := now()
			if c = meta.FindStatusCondition(gp.Status.Conditions, v1alpha1.PoolConditionOpen); c == nil || c.ObservedGeneration != gp.Generation || !is(c) {
				return fmt.Errorf("the controller says %+v", c)
			}
			return nil
		})
		return c.Message
	}
	// open asks for the switch, compares the preview with want, confirms, and
	// returns once the settings are saved.
	open := func(want string) {
		t.Helper()
		rec, fields := browse(h, tokenAdmin, jar, "/admin/pools", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("Pools and cards: %d", rec.Code)
		}
		gp := now()
		form := url.Values{auth.CSRFFieldName: {fields.Get(auth.CSRFFieldName)}, "resourceVersion": {gp.ResourceVersion}, "enabled": {"on"}, "displayName": {gp.Spec.DisplayName}}
		rec, fields = browse(h, tokenAdmin, jar, "/admin/pools/"+name, form)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) || now().Spec.SwitchedOn(true) {
			t.Fatalf("the preview: %d, want %q\n%s", rec.Code, want, rec.Body.String())
		}
		if rec, _ = browse(h, tokenAdmin, jar, "/admin/pools/"+name, fields); rec.Code != http.StatusSeeOther || !now().Spec.SwitchedOn(true) {
			t.Fatalf("the button: %d\n%s", rec.Code, rec.Body.String())
		}
	}
	closed := func(c *metav1.Condition) bool {
		return c.Status == metav1.ConditionFalse && !strings.Contains(c.Message, "not switched on")
	}
	off := func(gp *v1alpha1.GPUPool) { gp.Spec.Enabled = new(false) }

	condition("a new pool is closed", func(c *metav1.Condition) bool { return c.Status == metav1.ConditionFalse })
	const all = "No price is in force; for free use, the price is 0. No team has access. Its cards are not accepted yet."
	open("The pool stays closed for now: " + all)
	if got := condition("closed, with every reason", closed); got != all {
		t.Errorf("the controller says %q, the page said %q", got, all)
	}

	// A team, and the operator's verdict. The price starts in two days.
	for _, obj := range []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: team, Labels: map[string]string{teams.DefaultTeamKey: team, teams.DefaultLevelKey: firstLevel(t)}}},
		&v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: team}, Spec: v1alpha1.GPUTeamSpec{Team: team, Enabled: true, Pools: []v1alpha1.TeamPool{{Pool: name, Access: v1alpha1.PoolAccessOn}}}},
	} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Delete(context.Background(), obj) })
	}
	class := classNow(t, name)
	judged := class.DeepCopy()
	judged.Status.ObservedGeneration = class.Generation
	judged.Status.Accepted = &v1alpha1.PoolClassNodes{Nodes: []string{"judge-node"}}
	judged.Status.Conditions = []metav1.Condition{{Type: operator.ConditionPoolAccepted, Status: metav1.ConditionTrue, Reason: pools.ReasonPoolAccepted,
		Message: "Accepted.", ObservedGeneration: class.Generation, LastTransitionTime: metav1.Now()}}
	if err := opClient.Status().Patch(ctx, judged, client.MergeFrom(class)); err != nil {
		t.Fatalf("the operator's verdict: %v", err)
	}
	later := metav1.NewTime(time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 2))
	change(func(gp *v1alpha1.GPUPool) {
		off(gp)
		gp.Spec.Pricing = []v1alpha1.PriceWeight{{From: later, CostPerGBHour: "2"}}
	})
	onlyThePrice := func(c *metav1.Condition) bool {
		return c.Status == metav1.ConditionFalse && strings.Contains(c.Message, "The first price starts on ") && !strings.Contains(c.Message, "No team") && !strings.Contains(c.Message, "accepted")
	}
	condition("switched off, with a later price", onlyThePrice)
	open("The pool stays closed for now: No price is in force; for free use, the price is 0. The first price starts on ")
	condition("closed until the price starts", func(c *metav1.Condition) bool { return closed(c) && onlyThePrice(c) })

	// A price from now.
	change(func(gp *v1alpha1.GPUPool) {
		off(gp)
		gp.Spec.Pricing = []v1alpha1.PriceWeight{{From: metav1.NewTime(time.Now().Truncate(time.Second)), CostPerGBHour: "0"}, {From: later, CostPerGBHour: "2"}}
	})
	eventuallyWithin(t, 30*time.Second, "the price is in force", func() error {
		if p := now().Status.AppliedPricing; len(p) == 0 || p[0].CostPerGBHour != "0" {
			return fmt.Errorf("applied %+v", p)
		}
		return nil
	})
	condition("switched off", func(c *metav1.Condition) bool { return c.Message == "The pool is not switched on." })
	open("It opens at once.")
	condition("open", func(c *metav1.Condition) bool { return c.Status == metav1.ConditionTrue })
}

// firstLevel is the lowest service level of the site.
func firstLevel(t *testing.T) string {
	t.Helper()
	var cm corev1.ConfigMap
	if err := admin.Get(ctx, paramsKey, &cm); err != nil {
		t.Fatal(err)
	}
	levels, err := teams.ParseLevels(cm.Data[teams.ParamLevels])
	if err != nil {
		t.Fatal(err)
	}
	return levels[0]
}

// runPublisher runs the controller's publisher of the managed pool until the
// end of the test.
func runPublisher(t *testing.T, pool string) {
	t.Helper()
	c, err := cache.New(restCfg, cache.Options{Scheme: admin.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	cctx, stop := context.WithCancel(ctx)
	done := make(chan error, 2)
	go func() { done <- c.Start(cctx) }()
	go func() {
		c.WaitForCacheSync(cctx)
		cfg := controller.Config{Pools: []string{pool}, ManagedPools: []string{pool}}
		done <- controller.NewSizesPublisher(c, admin, cfg).Start(cctx)
	}()
	t.Cleanup(func() {
		stop()
		for range 2 {
			if err := <-done; err != nil {
				t.Errorf("the publisher: %v", err)
			}
		}
	})
}
