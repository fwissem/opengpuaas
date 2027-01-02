package operatorenvtest

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	authorizationv1client "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/operator"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/portal"
)

// The pages of the managed pools, served by the portal itself against a real
// API server: its policy, its access reviews and its validation of the kind.

const pagesURL = "https://portal.example.com"

// gatewayTokens reviews the tokens of tokenGateway: envtest has no OAuth server.
type gatewayTokens struct{}

func (gatewayTokens) Create(_ context.Context, tr *authenticationv1.TokenReview, _ metav1.CreateOptions) (*authenticationv1.TokenReview, error) {
	out := tr.DeepCopy()
	user := map[string]string{tokenAdmin: poolAdminUser, tokenAdmin2: poolAdminUser, tokenBound: boundUser}[tr.Spec.Token]
	out.Status.Authenticated = user != ""
	out.Status.User = authenticationv1.UserInfo{Username: user, Groups: []string{"system:authenticated"}, Extra: map[string]authenticationv1.ExtraValue{
		scopesExtra: {"user:info", "user:check-access", labelerScope, poolEditorScope}}}
	return out, nil
}

// installedObject is the OpenGPUaaS that installedKube shows the operator, as
// the portal reads it.
type installedObject struct{ operator.Kube }

func (i installedObject) Get(ctx context.Context, _ string) (*unstructured.Unstructured, error) {
	var cr v1alpha1.OpenGPUaaS
	if err := i.Kube.Get(ctx, client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, &cr); err != nil {
		return nil, err
	}
	cr.APIVersion, cr.Kind = v1alpha1.GroupVersion.String(), "OpenGPUaaS"
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&cr)
	return &unstructured.Unstructured{Object: obj}, err
}

func (installedObject) Patch(context.Context, string, []byte) error {
	panic("no write of the OpenGPUaaS here")
}

// poolPages is the portal's handler, with the writes of the pools through g.
func poolPages(t *testing.T, g *tokenGateway) http.Handler {
	t.Helper()
	cfg := portal.DefaultConfig()
	cfg.Pools, cfg.ManagedPools, cfg.ManagedPoolsSet, cfg.PublicURL = nil, nil, true, pagesURL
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
	list := portal.UserPoolClassLister(&rest.Config{Host: g.url})
	srv.SetPoolClasses(list, portal.NewPoolProposer(list, installedObject{rec.Kube}, admin, portal.InventoryOptions(cfg)), portal.NewPoolClassWriter(g.client(), admin, time.Now))
	return srv.Handler()
}

var pageField = regexp.MustCompile(`<input type="hidden" name="([^"]*)" value="([^"]*)">`)

// browse sends form (nil: a GET) with token and the cookies of a browser, and
// returns the answer and the hidden fields of its page.
func browse(h http.Handler, token string, jar map[string]*http.Cookie, path string, form url.Values) (*httptest.ResponseRecorder, url.Values) {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if form != nil {
		r = httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", pagesURL)
	}
	r.Header.Set(auth.DefaultTokenHeader, token)
	for _, c := range jar {
		r.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	for _, c := range rec.Result().Cookies() { // one of each name, as a browser keeps them
		jar[c.Name] = c
	}
	fields := url.Values{}
	_, main, _ := strings.Cut(rec.Body.String(), "<main")
	for _, m := range pageField.FindAllStringSubmatch(main, -1) {
		fields.Add(m[1], html.UnescapeString(m[2]))
	}
	return rec, fields
}

// TestNewPoolPageAgainstTheAPIServer: the form, the confirmation and the button
// make one pool that the operator accepts, the file on the confirmation is one
// the API server takes, and a person who only holds the pool role is refused by
// the page before a write is sent.
func TestNewPoolPageAgainstTheAPIServer(t *testing.T) {
	g, _ := portalPools(t)
	judgeRig(t)
	h := poolPages(t, g)
	const name = "from-the-page.example.com"
	dropPoolAtEnd(t, name)
	form := url.Values{"model": {realModel}, "nodes": {"chosen"}, "node": {"judge-node"}, "name": {name}}

	jar := map[string]*http.Cookie{}
	rec, fields := browse(h, tokenAdmin, jar, "/admin/new-pool", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "judge-node") {
		t.Fatalf("the form: %d\n%s", rec.Code, rec.Body.String())
	}
	form.Set(auth.CSRFFieldName, fields.Get(auth.CSRFFieldName))
	rec, fields = browse(h, tokenAdmin, jar, "/admin/new-pool", form)
	if rec.Code != http.StatusOK || fields.Get("confirm") != "yes" {
		t.Fatalf("the confirmation: %d\n%s", rec.Code, rec.Body.String())
	}

	// The file, as Git would apply it. A dry run, so that the name stays free.
	_, file, _ := strings.Cut(rec.Body.String(), `id="yaml" tabindex="0">`)
	file, _, _ = strings.Cut(file, "</pre>")
	fromGit := &unstructured.Unstructured{}
	if err := yaml.UnmarshalStrict([]byte(html.UnescapeString(file)), &fromGit.Object); err != nil {
		t.Fatalf("the file: %v\n%s", err, file)
	}
	if err := admin.Create(ctx, fromGit, client.DryRunAll, client.FieldOwner("git")); err != nil || fromGit.GetName() != name {
		t.Errorf("the file is refused: %v", err)
	}

	// Somebody the pool role was bound to by mistake, made an administrator of
	// the portal: no cluster administrator.
	const portalAdmins = "envtest-portal-admins"
	for _, obj := range []client.Object{
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: portalAdmins}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{auth.APIGroup}, Resources: []string{auth.AdminResource}, Verbs: []string{auth.AdminVerb}}}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: portalAdmins}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: portalAdmins},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: boundUser}}},
	} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Delete(context.Background(), obj) })
	}
	eventually(t, "the bound person may open the Admin view", func() error {
		other := map[string]*http.Cookie{}
		if rec, _ := browse(h, tokenBound, other, "/admin/pools", nil); rec.Code != http.StatusOK {
			return errors.New("not yet")
		}
		return nil
	})
	sent, _ := g.during(nil, func() error {
		other := map[string]*http.Cookie{}
		_, own := browse(h, tokenBound, other, "/admin/pools", nil)
		stolen := url.Values{}
		for k, v := range fields {
			stolen[k] = v
		}
		stolen.Set(auth.CSRFFieldName, own.Get(auth.CSRFFieldName))
		rec, _ := browse(h, tokenBound, other, "/admin/new-pool", stolen)
		if rec.Code != http.StatusForbidden {
			t.Errorf("a person with only the pool role: %d\n%s", rec.Code, rec.Body.String())
		}
		return nil
	})
	if sent != 0 || poolNodesNow(t, name) != "gone" {
		t.Errorf("%d writes sent for him, the pool: %s", sent, poolNodesNow(t, name))
	}

	// The button, twice.
	sent, _ = g.during(nil, func() error {
		for range 2 {
			if rec, _ := browse(h, tokenAdmin, jar, "/admin/new-pool", fields); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/pools/"+name {
				t.Errorf("the button: %d to %q\n%s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
			}
		}
		return nil
	})
	if sent != 1 {
		t.Errorf("%d writes were sent, want one", sent)
	}
	made := classNow(t, name)
	if made.Spec.Model != realModel || made.Spec.AllNodes || len(made.Spec.Nodes) != 1 || !strings.Contains(made.Annotations[portalTrail], poolAdminUser) {
		t.Errorf("made %+v", made)
	}
	judge(t)
	if c := meta.FindStatusCondition(classNow(t, name).Status.Conditions, operator.ConditionPoolAccepted); c == nil || c.Reason != operator.ReasonPoolPreparing && c.Reason != operator.ReasonPoolAccepted {
		t.Errorf("the operator says %+v of a pool that the page found good", c)
	}
	if rec, _ := browse(h, tokenAdmin, jar, "/admin/pools/"+name, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), realModel) {
		t.Errorf("the page of the pool: %d", rec.Code)
	}
}

// cardsOn is a slice in which node publishes cards of model as the static mode
// of the driver does: each of devices is a card and a size, a slice of that card,
// or without a card, a whole one.
func cardsOn(node, model string, devices ...[2]string) *resourcev1.ResourceSlice {
	slice := &resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: node + "-slice"}}
	slice.Spec = resourcev1.ResourceSliceSpec{Driver: "cards.example.com", NodeName: &node,
		Pool: resourcev1.ResourcePool{Name: node, Generation: 1, ResourceSliceCount: 1}}
	for i, d := range devices {
		id, kind, card := fmt.Sprintf("%s-%d", node, i), "gpu", node+"-"+d[0]
		attributes := map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			operator.DefaultProductAttribute: {StringValue: &model}, "uuid": {StringValue: &id}, inventory.DefaultTypeAttribute: {StringValue: &kind}}
		if d[0] != "" {
			kind = "mig"
			attributes[inventory.DefaultParentAttribute] = resourcev1.DeviceAttribute{StringValue: &card}
		}
		slice.Spec.Devices = append(slice.Spec.Devices, resourcev1.Device{Name: fmt.Sprintf("gpu-%d", i), Attributes: attributes,
			Capacity: map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: resource.MustParse(d[1])}}})
	}
	return slice
}

// TestPoolSizesBeforeAndAfter: the cards and sizes that the confirmation shows
// are those that the pool has with the nodes the operator accepted.
func TestPoolSizesBeforeAndAfter(t *testing.T) {
	g, _ := portalPools(t)
	judgeRig(t)
	h := poolPages(t, g)
	const sliced, whole = "Sliced card", "Whole card"
	installObjects(t,
		cardsOn("sizes-a", sliced, [2]string{"0", "40Gi"}, [2]string{"0", "20Gi"}, [2]string{"0", "20Gi"}, [2]string{"1", "20Gi"}),
		cardsOn("sizes-b", sliced, [2]string{"0", "20Gi"}),
		cardsOn("sizes-c", sliced, [2]string{"0", "10Gi"}), // not chosen
		cardsOn("sizes-d", whole, [2]string{"", "80Gi"}, [2]string{"", "80Gi"}),
		cardsOn("sizes-e", whole, [2]string{"", "80Gi"}))
	for _, tt := range []struct {
		name, model string
		nodes       url.Values
		want        string
	}{
		{"mig-sizes.example.com", sliced, url.Values{"nodes": {"chosen"}, "node": {"sizes-a", "sizes-b"}}, "Cards now: 3 on 2 nodes. Sizes now: 4 x 20 GB, 1 x 40 GB."},
		{"whole-sizes.example.com", whole, url.Values{"nodes": {"all"}}, "Cards now: 3 on 2 nodes. Sizes now: 3 x 80 GB."},
	} {
		t.Run(tt.model, func(t *testing.T) {
			dropPoolAtEnd(t, tt.name)
			jar := map[string]*http.Cookie{}
			_, fields := browse(h, tokenAdmin, jar, "/admin/new-pool", nil)
			form := url.Values{auth.CSRFFieldName: {fields.Get(auth.CSRFFieldName)}, "model": {tt.model}, "name": {tt.name}, "nodes": tt.nodes["nodes"], "node": tt.nodes["node"]}
			rec, fields := browse(h, tokenAdmin, jar, "/admin/new-pool", form)
			if rec.Code != http.StatusOK || !strings.Contains(html.UnescapeString(rec.Body.String()), tt.want) {
				t.Fatalf("the confirmation: %d, want %q\n%s", rec.Code, tt.want, rec.Body.String())
			}
			if rec, _ = browse(h, tokenAdmin, jar, "/admin/new-pool", fields); rec.Code != http.StatusSeeOther {
				t.Fatalf("the button: %d\n%s", rec.Code, rec.Body.String())
			}
			judge(t)
			wantVerdict(t, "after the button", tt.name, metav1.ConditionTrue, operator.ReasonPoolAccepted)
			if got := sizesInForce(t, classNow(t, tt.name)); got != tt.want {
				t.Errorf("the pool has %q, the page said %q", got, tt.want)
			}
		})
	}
}

// sizesInForce counts the cards and sizes of an accepted pool from the stored
// slices, with the DeviceClass the operator makes for it (it waits minutes
// before it does), in the words of the page.
func sizesInForce(t *testing.T, pc *v1alpha1.GPUPoolClass) string {
	t.Helper()
	class, err := pools.ManagedPool{Name: pc.Name, UID: pc.UID, Driver: "cards.example.com", Attribute: operator.DefaultProductAttribute, Model: pc.Spec.Model}.DeviceClass()
	if err != nil {
		t.Fatal(err)
	}
	var slices resourcev1.ResourceSliceList
	if err := admin.List(ctx, &slices); err != nil {
		t.Fatal(err)
	}
	if pc.Status.Accepted == nil {
		t.Fatal("no node is in force")
	}
	opts := portal.InventoryOptions(portal.DefaultConfig())
	if !pc.Status.Accepted.AllNodes {
		opts.Nodes = map[string]bool{}
		for _, n := range pc.Status.Accepted.Nodes {
			opts.Nodes[n] = true
		}
	}
	pool, err := inventory.Build(ctx, class, "cards.example.com", slices.Items, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	on := map[string]bool{}
	for i := range pool.Cards {
		on[pool.Cards[i].Node] = true
	}
	var sizes []string
	for i := range pool.Sizes {
		sizes = append(sizes, fmt.Sprintf("%d x %s", pool.Sizes[i].Total, pools.MemoryLabel(pool.Sizes[i].Memory)))
	}
	return fmt.Sprintf("Cards now: %d on %d nodes. Sizes now: %s.", len(pool.Cards), len(on), strings.Join(sizes, ", "))
}

// TestPoolChangePagesAgainstTheAPIServer: a change of nodes is asked again when
// the operator accepted the pool meanwhile, as a confirmed line says otherwise,
// and goes on when it only reported. A deletion that was confirmed for other nodes
// is asked again, and the confirmed one is taken.
func TestPoolChangePagesAgainstTheAPIServer(t *testing.T) {
	g, w := portalPools(t)
	judgeRig(t)
	h := poolPages(t, g)
	const name = "changed.example.com"
	const page = "/admin/pools/" + name
	dropPoolAtEnd(t, name)
	if err := w.Create(ctx, tokenAdmin, pools.NewPoolClass(name, realModel, v1alpha1.PoolClassNodes{AllNodes: true}), portal.PoolNote{By: poolAdminUser, What: "Pool created"}); err != nil {
		t.Fatal(err)
	}
	jar := map[string]*http.Cookie{}
	// ask posts form and returns what its confirmation would post.
	ask := func(path string, form url.Values) url.Values {
		t.Helper()
		_, fields := browse(h, tokenAdmin, jar, page, nil)
		form.Set(auth.CSRFFieldName, fields.Get(auth.CSRFFieldName))
		rec, fields := browse(h, tokenAdmin, jar, path, form)
		if rec.Code != http.StatusOK || fields.Get("confirm") != "yes" {
			t.Fatalf("%s is not asked: %d\n%s", path, rec.Code, rec.Body.String())
		}
		return fields
	}
	// press posts what was confirmed, and counts the writes.
	press := func(path string, fields url.Values, code, writes int) {
		t.Helper()
		sent, _ := g.during(nil, func() error {
			if rec, _ := browse(h, tokenAdmin, jar, path, fields); rec.Code != code {
				t.Errorf("%s: %d, want %d\n%s", path, rec.Code, code, rec.Body.String())
			}
			return nil
		})
		if sent != writes {
			t.Errorf("%s: %d writes were sent, want %d", path, sent, writes)
		}
	}

	chosen := url.Values{"nodes": {"chosen"}, "node": {"judge-node"}}
	fields := ask(page+"/nodes", chosen)
	judge(t)
	if classNow(t, name).Status.Accepted == nil {
		t.Fatal("the operator did not accept the pool")
	}
	press(page+"/nodes", fields, http.StatusOK, 0) // asked again

	fields = ask(page+"/nodes", chosen)
	before := classNow(t, name)
	moveStatus(t, name, 7)
	if now := classNow(t, name); now.ResourceVersion == before.ResourceVersion || now.Generation != before.Generation {
		t.Fatal("the operator did not report between the page and the button")
	}
	press(page+"/nodes", fields, http.StatusSeeOther, 1)
	if c := classNow(t, name); c.Spec.AllNodes || len(c.Spec.Nodes) != 1 || c.Spec.Nodes[0] != "judge-node" {
		t.Errorf("the nodes: %+v", c.Spec)
	}

	old := ask(page+"/delete", url.Values{})
	press(page+"/nodes", ask(page+"/nodes", url.Values{"nodes": {"all"}}), http.StatusSeeOther, 1)
	press(page+"/delete", old, http.StatusOK, 0) // asked again
	if c := classNow(t, name); !c.DeletionTimestamp.IsZero() || !c.Spec.AllNodes {
		t.Errorf("deleted, or not on every node: %+v", c.Spec)
	}
	press(page+"/delete", ask(page+"/delete", url.Values{}), http.StatusSeeOther, 1)
	var c v1alpha1.GPUPoolClass
	if err := admin.Get(ctx, client.ObjectKey{Name: name}, &c); client.IgnoreNotFound(err) != nil || err == nil && c.DeletionTimestamp.IsZero() {
		t.Errorf("the pool stands: %v", err)
	}
}
