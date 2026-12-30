package operatorenvtest

import (
	"context"
	"errors"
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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	authorizationv1client "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/operator"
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
