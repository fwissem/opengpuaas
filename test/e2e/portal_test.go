//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// These scenarios need deploy/base installed with the portal running, and
// two users of an identity provider with a login form (htpasswd, LDAP),
// alice and gpu-admin, who share the password in E2E_USER_PASSWORD. The
// password is read from the environment only and never logged. They go
// through the Route as a browser does: the oauth-proxy sidecar accepts only
// its own login session (it has no --openshift-delegate-urls, so it ignores
// bearer tokens), so each test logs in through the OpenShift OAuth server's
// login form and approves the portal's scopes.
//
// Optional: E2E_IDENTITY_PROVIDER names the identity provider to pick when
// the OAuth server offers several (default: the first offered); E2E_OC is
// the oc binary (default: oc on PATH).

const (
	portalNamespace   = "dra-gpu-portal"
	portalRouteName   = "dra-gpu-portal"
	portalOAuthClient = "system:serviceaccount:dra-gpu-portal:dra-gpu-portal-portal"
	portalCookie      = "_oauth_proxy"
	adminTestUser     = "gpu-admin"
	adminRole         = "gaas-admin"
	passwordEnv       = "E2E_USER_PASSWORD"
	identityEnv       = "E2E_IDENTITY_PROVIDER"
	ocEnv             = "E2E_OC"
	maxBody           = 1 << 20
)

// userPassword returns the test users' password, or skips the test.
func userPassword(t *testing.T) string {
	t.Helper()
	pw := os.Getenv(passwordEnv)
	if pw == "" {
		t.Skipf("%s is not set: the portal scenarios log in as %s and %s through the OAuth server and need their password", passwordEnv, testUser, adminTestUser)
	}
	return pw
}

// portalHost reads the host of the portal's Route.
func portalHost(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(schema.GroupVersionKind{Group: "route.openshift.io", Version: "v1", Kind: "Route"})
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: portalNamespace, Name: portalRouteName}, route); err != nil {
		t.Fatalf("read Route %s/%s (install deploy/base first): %v", portalNamespace, portalRouteName, err)
	}
	host, _, _ := unstructured.NestedString(route.Object, "spec", "host")
	if host == "" {
		t.Fatalf("Route %s/%s has no host yet", portalNamespace, portalRouteName)
	}
	return host
}

// ingressTLS trusts the system roots and the CA of the cluster's default
// ingress certificate, which the router serves for the portal's Route and
// the OAuth server. The ingress operator publishes that CA in the
// ConfigMap openshift-config-managed/default-ingress-cert. Verification is
// never skipped.
func ingressTLS(t *testing.T) *tls.Config {
	t.Helper()
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var cm corev1.ConfigMap
	err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "openshift-config-managed", Name: "default-ingress-cert"}, &cm)
	switch {
	case err == nil:
		if !pool.AppendCertsFromPEM([]byte(cm.Data["ca-bundle.crt"])) {
			t.Fatal("openshift-config-managed/default-ingress-cert holds no PEM certificate under ca-bundle.crt")
		}
	case apierrors.IsNotFound(err):
		t.Log("no openshift-config-managed/default-ingress-cert: trusting the system roots only")
	default:
		t.Fatalf("read the ingress CA: %v", err)
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
}

// noRedirect returns a client that reports redirects instead of following
// them, so that a redirect to the login page never reads as a success.
func noRedirect(tlsCfg *tls.Config, jar http.CookieJar) *http.Client {
	return &http.Client{
		Jar:       jar,
		Timeout:   30 * time.Second,
		Transport: &http.Transport{TLSClientConfig: tlsCfg, Proxy: http.ProxyFromEnvironment},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// ocBinary is the oc command the scenarios run.
func ocBinary() string {
	if oc := os.Getenv(ocEnv); oc != "" {
		return oc
	}
	return "oc"
}

// runOC runs oc with args; secret is removed from what is reported.
func runOC(args []string, secret string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, ocBinary(), args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	text := strings.TrimSpace(out.String())
	if secret != "" {
		text = strings.ReplaceAll(text, secret, "[redacted]")
	}
	return text, err
}

// ocLogin logs user in with oc against the suite's API server, into a
// kubeconfig of its own, and returns the user's token. The token is revoked
// with oc logout when the test ends. Neither the password nor the token is
// logged.
func ocLogin(t *testing.T, user, password string) string {
	t.Helper()
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}
	dir := t.TempDir()
	kubeconfig := filepath.Join(dir, "kubeconfig")
	args := []string{"login", cfg.Host, "-u", user, "-p", password, "--kubeconfig", kubeconfig}
	// The same trust as the suite's own kubeconfig.
	switch {
	case len(cfg.CAData) > 0:
		ca := filepath.Join(dir, "ca.crt")
		if err := os.WriteFile(ca, cfg.CAData, 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "--certificate-authority", ca)
	case cfg.CAFile != "":
		args = append(args, "--certificate-authority", cfg.CAFile)
	case cfg.Insecure:
		args = append(args, "--insecure-skip-tls-verify=true")
	}
	if out, err := runOC(args, password); err != nil {
		t.Fatalf("oc login as %s: %v: %s", user, err, out)
	}
	t.Cleanup(func() {
		if out, err := runOC([]string{"logout", "--kubeconfig", kubeconfig}, ""); err != nil {
			t.Errorf("oc logout %s: %v: %s", user, err, out)
		}
	})
	token, err := runOC([]string{"whoami", "-t", "--kubeconfig", kubeconfig}, "")
	if err != nil || token == "" {
		t.Fatalf("oc whoami -t as %s failed: %v", user, err)
	}
	return token
}

// htmlForm is a form of an OAuth server page.
type htmlForm struct {
	action  string
	fields  url.Values
	inputs  []string          // names of the text, password and hidden inputs
	submits map[string]string // submit buttons, by name
}

var (
	formRE  = regexp.MustCompile(`(?is)<form\b([^>]*)>(.*?)</form>`)
	fieldRE = regexp.MustCompile(`(?is)<(input|button)\b([^>]*)>`)
	attrRE  = regexp.MustCompile(`(?is)([a-z_:-]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+)))?`)
	idpRE   = regexp.MustCompile(`(?is)href\s*=\s*"([^"]*[?&](?:amp;)?idp=[^"]*)"`)
)

func attrs(s string) map[string]string {
	m := map[string]string{}
	for _, a := range attrRE.FindAllStringSubmatch(s, -1) {
		m[strings.ToLower(a[1])] = html.UnescapeString(a[2] + a[3] + a[4])
	}
	return m
}

// parseForms reads the forms of an HTML page: enough for the OAuth server's
// login and approval pages, which are plain server-rendered forms.
func parseForms(body string) []htmlForm {
	var forms []htmlForm
	for _, f := range formRE.FindAllStringSubmatch(body, -1) {
		form := htmlForm{action: attrs(f[1])["action"], fields: url.Values{}, submits: map[string]string{}}
		for _, in := range fieldRE.FindAllStringSubmatch(f[2], -1) {
			a := attrs(in[2])
			name := a["name"]
			if name == "" {
				continue
			}
			typ := strings.ToLower(a["type"])
			if strings.EqualFold(in[1], "button") && typ == "" {
				typ = "submit"
			}
			switch typ {
			case "submit", "button":
				form.submits[name] = a["value"]
			case "checkbox", "radio":
				// The approval page lists the requested scopes as checkboxes;
				// approve them all.
				if _, checked := a["checked"]; checked || name == "scope" {
					form.fields.Add(name, a["value"])
				}
			default:
				form.inputs = append(form.inputs, name)
				form.fields.Add(name, a["value"])
			}
		}
		forms = append(forms, form)
	}
	return forms
}

func readBody(resp *http.Response) string {
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	return string(b)
}

// portalLogin logs user in to the portal as a browser does: the proxy sends
// it to the OAuth server, the user fills the login form and approves the
// portal's scopes, and the proxy sets its session cookie. It returns a
// client that carries the session and does not follow redirects. The
// session's access token is deleted when the test ends.
func portalLogin(t *testing.T, host string, tlsCfg *tls.Config, user, password string) *http.Client {
	t.Helper()
	t.Cleanup(func() { deletePortalTokens(t, user) })
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := noRedirect(tlsCfg, jar)
	browser.CheckRedirect = nil // follow, with the cookie jar, as a browser does
	portal := &url.URL{Scheme: "https", Host: host, Path: "/"}
	hasSession := func() bool {
		return slices.ContainsFunc(jar.Cookies(portal), func(c *http.Cookie) bool { return strings.HasPrefix(c.Name, portalCookie) })
	}

	resp, err := browser.Get(portal.JoinPath("oauth", "start").String())
	if err != nil {
		t.Fatalf("open the portal login: %v", err)
	}
	loginSent := false
	for step := 0; step < 8; step++ {
		page := resp.Request.URL
		body := readBody(resp)
		if hasSession() {
			return noRedirect(tlsCfg, jar)
		}
		forms := parseForms(body)
		var next *http.Request
		for _, f := range forms {
			action, err := page.Parse(f.action)
			if err != nil {
				t.Fatalf("form action on %s: %v", page.Path, err)
			}
			switch {
			case slices.Contains(f.inputs, "password"):
				if loginSent {
					t.Fatalf("the OAuth server refused the login of %s (login form shown again at %s)", user, page.Path)
				}
				loginSent = true
				f.fields.Set("username", user)
				f.fields.Set("password", password)
			case f.submits["approve"] != "":
				f.fields.Set("approve", f.submits["approve"])
			default:
				continue
			}
			next, err = http.NewRequest(http.MethodPost, action.String(), strings.NewReader(f.fields.Encode()))
			if err != nil {
				t.Fatal(err)
			}
			next.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			break
		}
		if next == nil {
			// The identity provider chooser: pick the configured one, or
			// the first.
			want := os.Getenv(identityEnv)
			for _, m := range idpRE.FindAllStringSubmatch(body, -1) {
				link, err := page.Parse(html.UnescapeString(m[1]))
				if err != nil {
					continue
				}
				if want == "" || link.Query().Get("idp") == want {
					next, _ = http.NewRequest(http.MethodGet, link.String(), nil)
					break
				}
			}
		}
		if next == nil {
			t.Fatalf("login of %s: unexpected page %s (status %d), neither a login form, an approval form nor an identity provider choice", user, page.Host+page.Path, resp.StatusCode)
		}
		if resp, err = browser.Do(next); err != nil {
			t.Fatalf("login of %s at %s: %v", user, next.URL.Host+next.URL.Path, err)
		}
	}
	_ = readBody(resp)
	if !hasSession() {
		t.Fatalf("login of %s: no portal session after the OAuth flow (last page %s, status %d)", user, resp.Request.URL.Host+resp.Request.URL.Path, resp.StatusCode)
	}
	return noRedirect(tlsCfg, jar)
}

// deletePortalTokens deletes the OAuth access tokens and the scope grant
// that user's portal logins created, so no session outlives the test.
func deletePortalTokens(t *testing.T, user string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthAccessTokenList"})
	if err := k8sClient.List(ctx, list); err != nil {
		t.Errorf("list OAuth access tokens: %v", err)
		return
	}
	for i := range list.Items {
		tok := &list.Items[i]
		u, _, _ := unstructured.NestedString(tok.Object, "userName")
		c, _, _ := unstructured.NestedString(tok.Object, "clientName")
		if u != user || c != portalOAuthClient {
			continue
		}
		if err := k8sClient.Delete(ctx, tok); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete a portal access token of %s: %v", user, err)
		}
	}
	grant := &unstructured.Unstructured{}
	grant.SetGroupVersionKind(schema.GroupVersionKind{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthClientAuthorization"})
	grant.SetName(user + ":" + portalOAuthClient)
	if err := k8sClient.Delete(ctx, grant); err != nil && !apierrors.IsNotFound(err) {
		t.Errorf("delete the portal scope grant of %s: %v", user, err)
	}
}

type portalMe struct {
	User   string   `json:"user"`
	Groups []string `json:"groups"`
	Admin  bool     `json:"admin"`
}

type portalNamespaces struct {
	Namespaces []struct {
		Name     string `json:"name"`
		Writable bool   `json:"writable"`
	} `json:"namespaces"`
}

// portalGet sends GET path to the portal with the extra headers and returns
// the status and body.
func portalGet(c *http.Client, host, path string, header http.Header) (int, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, "https://"+host+path, nil)
	if err != nil {
		return 0, nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, []byte(readBody(resp)), nil
}

// portalJSON sends GET path, wants 200 and decodes the body into out.
func portalJSON(c *http.Client, host, path string, header http.Header, out any) error {
	code, body, err := portalGet(c, host, path, header)
	if err != nil {
		return err
	}
	if code != http.StatusOK {
		return fmt.Errorf("GET %s: status %d", path, code)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	return nil
}

// wantRefused checks that the proxy does not let the request through: the
// answer is a redirect to the login, 401 or 403, never 200.
func wantRefused(t *testing.T, c *http.Client, host, path string, header http.Header, what string) {
	t.Helper()
	code, _, err := portalGet(c, host, path, header)
	if err != nil {
		t.Fatalf("%s: GET %s: %v", what, path, err)
	}
	if code == http.StatusOK || (code >= 200 && code < 300) {
		t.Errorf("%s: GET %s answered %d, want a refusal (redirect to the login, 401 or 403)", what, path, code)
	}
}

func checkMe(t *testing.T, me portalMe, user string, admin bool) {
	t.Helper()
	if me.User != user || me.Admin != admin {
		t.Errorf("/api/v1/me = user %q admin %v, want user %q admin %v", me.User, me.Admin, user, admin)
	}
	if !slices.Contains(me.Groups, "system:authenticated:oauth") {
		t.Errorf("/api/v1/me groups %v lack system:authenticated:oauth", me.Groups)
	}
	if slices.Contains(me.Groups, "system:masters") {
		t.Errorf("/api/v1/me groups %v contain system:masters", me.Groups)
	}
}

// TestPortalUserThroughRoute logs alice in through the Route and checks her
// identity, her namespaces, that headers she forges change nothing, and that
// nothing gets past the proxy without a login session.
func TestPortalUserThroughRoute(t *testing.T) {
	password := userPassword(t)
	host := portalHost(t)
	tlsCfg := ingressTLS(t)

	mine := newTestNamespace(t, "e2e-portal")
	optInOnly(t, mine)
	grantEdit(t, mine)
	notMine := newTestNamespace(t, "e2e-portal-none")
	optInOnly(t, notMine)

	token := ocLogin(t, testUser, password)
	session := portalLogin(t, host, tlsCfg, testUser, password)
	anonymous := noRedirect(tlsCfg, nil)

	t.Run("me", func(t *testing.T) {
		var me portalMe
		if err := portalJSON(session, host, "/api/v1/me", nil, &me); err != nil {
			t.Fatal(err)
		}
		checkMe(t, me, testUser, false)
	})

	t.Run("namespaces", func(t *testing.T) {
		// Access reviews and namespace lists are cached for a short while.
		poll(t, 2*time.Minute, "the portal lists "+mine+" as writable and not "+notMine, func(context.Context) (bool, string) {
			var list portalNamespaces
			if err := portalJSON(session, host, "/api/v1/namespaces", nil, &list); err != nil {
				return false, err.Error()
			}
			var found, leaked bool
			for _, n := range list.Namespaces {
				found = found || (n.Name == mine && n.Writable)
				leaked = leaked || n.Name == notMine
			}
			if leaked {
				t.Fatalf("the portal lists %s, where %s has no role", notMine, testUser)
			}
			return found, fmt.Sprintf("%+v", list.Namespaces)
		})
	})

	t.Run("forged headers change nothing", func(t *testing.T) {
		forged := http.Header{
			"X-Forwarded-User":         {"system:admin"},
			"X-Forwarded-Groups":       {"system:masters"},
			"X-Forwarded-Access-Token": {"forged"},
			"X-Forwarded-Email":        {"system:admin@cluster.local"},
		}
		var me portalMe
		if err := portalJSON(session, host, "/api/v1/me", forged, &me); err != nil {
			t.Fatal(err)
		}
		checkMe(t, me, testUser, false)
	})

	t.Run("no session is refused", func(t *testing.T) {
		wantRefused(t, anonymous, host, "/api/v1/me", nil, "no token")
		// The proxy has no delegate URLs: a bearer token is not a session.
		wantRefused(t, anonymous, host, "/api/v1/me", http.Header{"Authorization": {"Bearer " + token}}, "bearer token")
		// Without a session the proxy forwards nothing, whatever the
		// client puts in the headers the portal reads.
		wantRefused(t, anonymous, host, "/api/v1/me", http.Header{
			"X-Forwarded-Access-Token": {token},
			"X-Forwarded-User":         {testUser},
		}, "forwarded headers from the client")
	})

	t.Run("metrics and probes are not exposed", func(t *testing.T) {
		for _, path := range []string{"/metrics", "/healthz", "/readyz"} {
			wantRefused(t, anonymous, host, path, nil, "without a session")
			// With a session the request reaches the user listener, which
			// does not serve these paths.
			wantRefused(t, session, host, path, nil, "with a session")
		}
	})
}

// TestPortalAdminThroughRoute binds gaas-admin to gpu-admin for the time of
// the test and checks that the portal reports gpu-admin as administrator.
func TestPortalAdminThroughRoute(t *testing.T) {
	password := userPassword(t)
	host := portalHost(t)
	tlsCfg := ingressTLS(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "e2e-portal-admin-",
			Labels:       map[string]string{"dra-gpu-portal/test": "true"},
		},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: adminRole},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: adminTestUser}},
	}
	if err := k8sClient.Create(ctx, binding); err != nil {
		t.Fatalf("bind %s to %s: %v", adminRole, adminTestUser, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, binding); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete ClusterRoleBinding %s: %v", binding.Name, err)
		}
	})
	poll(t, time.Minute, adminTestUser+" holds the admin marker", func(ctx context.Context) (bool, string) {
		sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   adminTestUser,
			Groups: []string{"system:authenticated"},
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Verb: "administer", Group: "gaas.dra-gpu-portal.io", Resource: "gpuassignments", Subresource: "admin",
			},
		}}
		if err := k8sClient.Create(ctx, sar); err != nil {
			return false, err.Error()
		}
		return sar.Status.Allowed, fmt.Sprintf("allowed=%v reason=%q", sar.Status.Allowed, sar.Status.Reason)
	})

	session := portalLogin(t, host, tlsCfg, adminTestUser, password)
	poll(t, 2*time.Minute, "the portal reports "+adminTestUser+" as administrator", func(context.Context) (bool, string) {
		var me portalMe
		if err := portalJSON(session, host, "/api/v1/me", nil, &me); err != nil {
			return false, err.Error()
		}
		if me.User != adminTestUser {
			t.Fatalf("/api/v1/me user %q, want %q", me.User, adminTestUser)
		}
		return me.Admin, fmt.Sprintf("admin=%v", me.Admin)
	})

	// A forged user header naming alice changes neither the user nor the
	// admin marker: both come from the session's token.
	var me portalMe
	if err := portalJSON(session, host, "/api/v1/me", http.Header{"X-Forwarded-User": {testUser}}, &me); err != nil {
		t.Fatal(err)
	}
	checkMe(t, me, adminTestUser, true)
}
