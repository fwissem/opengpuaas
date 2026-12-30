package operatorenvtest

import (
	"log/slog"
	"net/http"
	"net/url"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	authorizationv1client "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/portal"
)

// TestFirstPriceAgainstTheAPIServer: the API server takes the first price of a
// managed pool as the page saves it, dated with the second of the save. Of two
// saves of one page one is written. Once the price was applied, also when it is
// gone from the settings, only a later day is taken.
func TestFirstPriceAgainstTheAPIServer(t *testing.T) {
	portalPools(t)
	const name = "first-price.example.com"
	settings := closedSettings(t, name)
	if err := admin.Create(ctx, settings); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dropSettings(name) })
	h := pricePages(t, name)
	jar := map[string]*http.Cookie{}
	page := func() url.Values {
		t.Helper()
		rec, fields := browse(h, tokenAdmin, jar, "/admin/pools", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("Pools and cards: %d", rec.Code)
		}
		return fields
	}
	now := func() *v1alpha1.GPUPool {
		t.Helper()
		var gp v1alpha1.GPUPool
		if err := admin.Get(ctx, client.ObjectKey{Name: name}, &gp); err != nil {
			t.Fatal(err)
		}
		return &gp
	}
	form := func(gp *v1alpha1.GPUPool, kv ...string) url.Values {
		f := url.Values{auth.CSRFFieldName: {page().Get(auth.CSRFFieldName)}, "resourceVersion": {gp.ResourceVersion},
			"action": {"add-price"}, "priceStart": {"now"}, "costPerGBHour": {"0.5"}}
		for i := 0; i+1 < len(kv); i += 2 {
			f.Set(kv[i], kv[i+1])
		}
		return f
	}
	post := func(f url.Values, code int) {
		t.Helper()
		if rec, _ := browse(h, tokenAdmin, jar, "/admin/pools/"+name, f); rec.Code != code {
			t.Errorf("%d, want %d\n%s", rec.Code, code, rec.Body.String())
		}
	}

	opened := now()
	one, two := form(opened), form(opened, "costPerGBHour", "9")
	before := time.Now().Truncate(time.Second)
	post(one, http.StatusSeeOther)
	post(two, http.StatusConflict)
	saved := now()
	if p := saved.Spec.Pricing; len(p) != 1 || p[0].CostPerGBHour != "0.5" || p[0].From.Time.Before(before) || p[0].From.After(time.Now()) {
		t.Fatalf("saved %+v, want one price from the second of the save, not before %s", p, before)
	}

	// The controller applied it, and Git took it out of the settings.
	applied := saved.DeepCopy()
	applied.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{{PriceWeight: saved.Spec.Pricing[0], EffectiveFrom: metav1.Now()}}
	if err := admin.Status().Patch(ctx, applied, client.MergeFrom(saved)); err != nil {
		t.Fatal(err)
	}
	gone := now()
	gone.Spec.Pricing = nil
	if err := admin.Update(ctx, gone); err != nil {
		t.Fatal(err)
	}
	post(form(now()), http.StatusUnprocessableEntity)
	post(form(now(), "priceStart", "day", "priceFrom", time.Now().UTC().AddDate(0, 0, 2).Format(time.DateOnly)), http.StatusSeeOther)
	if p := now().Spec.Pricing; len(p) != 1 || !p[0].From.After(time.Now()) {
		t.Errorf("saved %+v, want one price of a later day", p)
	}
}

// pricePages is the portal's handler for the managed pool, without the writes
// of the pools themselves.
func pricePages(t *testing.T, pool string) http.Handler {
	t.Helper()
	cfg := portal.DefaultConfig()
	cfg.Pools, cfg.ManagedPools, cfg.ManagedPoolsSet, cfg.PublicURL = []string{pool}, []string{pool}, true, pagesURL
	authz, err := authorizationv1client.NewForConfig(restCfg)
	if err != nil {
		t.Fatal(err)
	}
	authn := auth.NewAuthenticator(gatewayTokens{}, auth.AuthenticatorOptions{TokenHeader: cfg.TokenHeader, UserHeader: cfg.UserHeader,
		RequiredScopes: cfg.RequiredScopes, AlsoAcceptedScopes: auth.ParseScopes(auth.PoolScopes), CacheTTL: cfg.IdentityCacheTTL, Timeout: cfg.RequestTimeout})
	checker := auth.NewChecker(authz.SubjectAccessReviews(), cfg.SARCacheTTL, cfg.RequestTimeout, nil)
	csrf, err := auth.NewCSRF()
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	srv, err := portal.NewServer(cfg, authn, checker, portal.NewNamespaces(admin, checker, nil, cfg.NamespaceConcurrency, cfg.SARCacheTTL, cfg.RequestTimeout, nil), csrf,
		portal.NewInventory(admin, cfg, log, nil), admin, log)
	if err != nil {
		t.Fatal(err)
	}
	return srv.Handler()
}
