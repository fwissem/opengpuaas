//go:build e2e

package e2e

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net"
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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// These scenarios need deploy/base installed with the portal running (its
// two Secrets and the OAuthClient's secret and redirect URI set by the
// install step), and two users of an identity provider with a login form
// (htpasswd, LDAP), alice and gpu-admin, who share the password in
// E2E_USER_PASSWORD. The password is read from the environment only, never
// logged and never put on a command line; it is sent only over HTTPS to the
// OAuth server named by the API server's OAuth metadata.
//
// The oauth-proxy accepts only its own login session (it has no
// --openshift-delegate-urls, so it ignores bearer tokens), so each test logs
// in through the OAuth server's login form as a browser does.
//
// Optional: E2E_IDENTITY_PROVIDER names the identity provider to pick when
// the OAuth server offers several (default: the only one besides
// kube:admin);
// E2E_INGRESS_ADDR is the router address (host:port, or a host or IP that
// keeps the request port) used for every host under the ingress domain, for
// test machines that do not resolve the wildcard domain (default: the
// address of the OAuth server host, else the first node's InternalIP);
// E2E_OC and E2E_BASH name the oc and bash that run scripts/grant-admin.sh
// for the admin scenarios (default: oc and bash from PATH; the scenarios
// skip when either is missing).

const (
	portalNamespace   = "opengpuaas"
	portalRouteName   = "opengpuaas"
	portalOAuthClient = "opengpuaas"
	challengingClient = "openshift-challenging-client"
	adminTestUser     = "gpu-admin"
	adminRole         = "opengpuaas-admin"
	passwordEnv       = "E2E_USER_PASSWORD"
	identityEnv       = "E2E_IDENTITY_PROVIDER"
	ingressAddrEnv    = "E2E_INGRESS_ADDR"
	maxBody           = 1 << 20
)

// userPassword returns the test users' password; TestMain has checked it is set.
func userPassword(t *testing.T) string {
	t.Helper()
	pw := os.Getenv(passwordEnv)
	if pw == "" {
		t.Fatalf("%s is not set: export it as the password of %s and %s", passwordEnv, testUser, adminTestUser)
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

// oauthServer is the cluster's OAuth server, from the API server's OAuth
// metadata.
type oauthServer struct {
	host      string   // the issuer's host; the only host that sees a password
	authorize *url.URL // the authorization endpoint
}

func discoverOAuth(t *testing.T) oauthServer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	raw, err := discover.RESTClient().Get().AbsPath("/.well-known/oauth-authorization-server").DoRaw(ctx)
	if err != nil {
		t.Fatalf("read the OAuth metadata: %v", err)
	}
	var meta struct {
		Issuer                string `json:"issuer"`
		AuthorizationEndpoint string `json:"authorization_endpoint"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("parse the OAuth metadata: %v", err)
	}
	issuer, err := url.Parse(meta.Issuer)
	if err != nil || issuer.Scheme != "https" || issuer.Host == "" {
		t.Fatalf("OAuth issuer %q is not an https URL", meta.Issuer)
	}
	authorize, err := url.Parse(meta.AuthorizationEndpoint)
	if err != nil || authorize.Scheme != "https" || authorize.Host != issuer.Host {
		t.Fatalf("OAuth authorization endpoint %q is not https on the issuer host %s", meta.AuthorizationEndpoint, issuer.Host)
	}
	return oauthServer{host: issuer.Host, authorize: authorize}
}

// onIssuer reports whether u is an https URL on the OAuth server.
func (o oauthServer) onIssuer(u *url.URL) bool {
	return u.Scheme == "https" && u.Host == o.host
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

// ingressDomain is the domain the router serves routes under: the route
// host without its first label.
func ingressDomain(t *testing.T, routeHost string) string {
	t.Helper()
	_, domain, ok := strings.Cut(routeHost, ".")
	if !ok || !strings.Contains(domain, ".") {
		t.Fatalf("Route host %q is not under an ingress domain", routeHost)
	}
	return domain
}

// ingressAddress picks the address to reach the router at, and says where
// it came from: E2E_INGRESS_ADDR (host:port or a bare host or IP), else the
// address the OAuth server's host resolves to (its route is served by the
// same router), else the first node's InternalIP (single-node clusters run
// the router on the node). The returned host has no port when the request's
// port is to be kept.
func ingressAddress(t *testing.T, oauth oauthServer) (addr, source string) {
	t.Helper()
	if a := strings.TrimSpace(os.Getenv(ingressAddrEnv)); a != "" {
		return a, ingressAddrEnv
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	issuerHost := oauth.host
	if h, _, err := net.SplitHostPort(issuerHost); err == nil {
		issuerHost = h
	}
	if addrs, err := net.DefaultResolver.LookupHost(ctx, issuerHost); err == nil && len(addrs) > 0 {
		return addrs[0], "the address of the OAuth server host " + issuerHost
	}
	var nodes corev1.NodeList
	if err := k8sClient.List(ctx, &nodes, client.Limit(1)); err != nil {
		t.Fatalf("no ingress address: %s unset, %s does not resolve, and listing nodes failed: %v", ingressAddrEnv, issuerHost, err)
	}
	for _, n := range nodes.Items {
		for _, a := range n.Status.Addresses {
			if a.Type == corev1.NodeInternalIP && a.Address != "" {
				return a.Address, "the InternalIP of node " + n.Name
			}
		}
	}
	t.Fatalf("no ingress address: %s unset, %s does not resolve, and the first node has no InternalIP", ingressAddrEnv, issuerHost)
	return "", ""
}

// ingressTransport is the transport of every request the scenarios send to
// the router (portal, OAuth server). The test machine may not resolve the
// cluster's wildcard ingress domain, so connections to a host under that
// domain go to the ingress address instead; TLS (SNI and verification) and
// the Host header still use the route host, so the router picks the right
// route and the certificate is checked against it.
func ingressTransport(t *testing.T, routeHost string, oauth oauthServer) *http.Transport {
	t.Helper()
	domain := ingressDomain(t, routeHost)
	addr, source := ingressAddress(t, oauth)
	t.Logf("connecting to hosts under %s through %s (from %s)", domain, addr, source)
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		TLSClientConfig:     ingressTLS(t),
		TLSHandshakeTimeout: 30 * time.Second,
		// No proxy: the dial below decides where connections go.
		Proxy: nil,
		DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(target)
			if err != nil {
				return nil, err
			}
			if strings.EqualFold(host, domain) || strings.HasSuffix(strings.ToLower(host), "."+strings.ToLower(domain)) {
				if _, _, err := net.SplitHostPort(addr); err == nil {
					target = addr
				} else {
					target = net.JoinHostPort(addr, port)
				}
			}
			return dialer.DialContext(ctx, network, target)
		},
	}
}

// noRedirect returns a client that reports redirects instead of following
// them, so that a redirect to the login page never reads as a success.
func noRedirect(tr *http.Transport, jar http.CookieJar) *http.Client {
	return &http.Client{
		Jar:       jar,
		Timeout:   30 * time.Second,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// tokenObjectName is the name of the OAuthAccessToken object of a token:
// for sha256~ tokens, the prefix and the unpadded base64url SHA-256 of the
// rest.
func tokenObjectName(token string) string {
	rest, ok := strings.CutPrefix(token, "sha256~")
	if !ok {
		return token
	}
	sum := sha256.Sum256([]byte(rest))
	return "sha256~" + base64.RawURLEncoding.EncodeToString(sum[:])
}

// deleteExistingAccessToken deletes a token object that must exist.
func deleteExistingAccessToken(t *testing.T, name, what string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tok := &unstructured.Unstructured{}
	tok.SetGroupVersionKind(schema.GroupVersionKind{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthAccessToken"})
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, tok); err != nil {
		t.Errorf("find %s: %v", what, err)
		return
	}
	if err := k8sClient.Delete(ctx, tok); err != nil {
		t.Errorf("delete %s: %v", what, err)
	}
}

// challengeToken obtains a token for user, scoped like the portal's
// (user:info user:check-access) but issued to the challenging client, with
// the OAuth server's challenge flow, as oc login does but without a command
// line: Basic auth to the authorization endpoint, the token in the fragment
// of the redirect. The token is deleted when the test ends, which fails if
// its object cannot be found (the name computation would then be wrong).
// Neither the password nor the token is logged.
func challengeToken(t *testing.T, tr *http.Transport, oauth oauthServer, user, password string) string {
	t.Helper()
	return clientChallengeToken(t, tr, oauth, challengingClient, "user:info user:check-access", user, password)
}

// clientChallengeToken is challengeToken for any OAuth client that answers
// with challenges, and any scope that client may grant.
func clientChallengeToken(t *testing.T, tr *http.Transport, oauth oauthServer, clientID, scope, user, password string) string {
	t.Helper()
	u := *oauth.authorize
	u.RawQuery = url.Values{"client_id": {clientID}, "response_type": {"token"}, "scope": {scope}}.Encode()
	if !oauth.onIssuer(&u) {
		t.Fatalf("authorization endpoint %s is not on the issuer", u.Host)
	}
	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(user, password)
	req.Header.Set("X-CSRF-Token", "1")
	resp, err := noRedirect(tr, nil).Do(req)
	if err != nil {
		t.Fatalf("token for %s: %v", user, err)
	}
	_ = readBody(resp)
	loc, err := resp.Location()
	if resp.StatusCode != http.StatusFound || err != nil {
		t.Fatalf("token for %s: status %d, want 302 with the token (wrong password, or no challenge-capable identity provider?)", user, resp.StatusCode)
	}
	fragment, err := url.ParseQuery(loc.Fragment)
	token := fragment.Get("access_token")
	if err != nil || token == "" {
		t.Fatalf("token for %s: the redirect carries no access_token", user)
	}
	t.Cleanup(func() { deleteExistingAccessToken(t, tokenObjectName(token), "the test token of "+user) })
	return token
}

// htmlForm is a form of an OAuth server page.
type htmlForm struct {
	action string
	method string // lower case; "" when not given (GET)
	fields url.Values
	inputs []string // names of the inputs
}

var (
	formRE  = regexp.MustCompile(`(?is)<form\b([^>]*)>(.*?)</form>`)
	inputRE = regexp.MustCompile(`(?is)<input\b([^>]*)>`)
	// An attribute: any name the HTML syntax allows (so the scan never
	// falls out of step and reads inside a quoted value), then an optional
	// double-quoted, single-quoted or unquoted value.
	attrRE = regexp.MustCompile(`(?s)([^\s"'<>/=]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+)))?`)
	idpRE  = regexp.MustCompile(`(?is)href\s*=\s*"([^"]*[?&](?:amp;)?idp=[^"]*)"`)
)

func attrs(s string) map[string]string {
	m := map[string]string{}
	for _, a := range attrRE.FindAllStringSubmatch(s, -1) {
		m[strings.ToLower(a[1])] = html.UnescapeString(a[2] + a[3] + a[4])
	}
	return m
}

// parseForms reads the forms of an HTML page: enough for the OAuth server's
// login page, a plain server-rendered form.
func parseForms(body string) []htmlForm {
	var forms []htmlForm
	for _, f := range formRE.FindAllStringSubmatch(body, -1) {
		fa := attrs(f[1])
		form := htmlForm{action: fa["action"], method: strings.ToLower(fa["method"]), fields: url.Values{}}
		for _, in := range inputRE.FindAllStringSubmatch(f[2], -1) {
			a := attrs(in[1])
			name := a["name"]
			if name == "" {
				continue
			}
			switch strings.ToLower(a["type"]) {
			case "submit", "button", "checkbox", "radio":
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
// it to the OAuth server, the user fills the login form (the password goes
// only to an https URL on the issuer), the OAuth client's grant is automatic,
// and the proxy sets its session cookie. The session counts as established
// only when GET /api/v1/me answers 200. It returns a client that carries the
// session and does not follow redirects. The session's access token and
// grant are deleted when the test ends.
func portalLogin(t *testing.T, host string, tr *http.Transport, oauth oauthServer, user, password string) *http.Client {
	t.Helper()
	t.Cleanup(func() { deletePortalTokens(t, user) })
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := noRedirect(tr, jar)
	// Follow redirects, with the cookie jar, between the portal and the
	// OAuth server only.
	browser.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || (req.URL.Host != host && req.URL.Host != oauth.host) {
			return fmt.Errorf("redirect to unexpected host %s", req.URL.Host)
		}
		if len(via) >= 10 {
			return fmt.Errorf("too many redirects")
		}
		return nil
	}
	api := noRedirect(tr, jar)

	// Start where a user would, at a portal page: the proxy sends the login
	// back there afterwards. (Starting at /oauth/start would make the proxy
	// return to /oauth/start, which begins a new login.) The lab gate starts
	// the suite only once the OAuth server has rolled out and answers a login.
	resp, err := browser.Get("https://" + host + "/api/v1/me")
	if err != nil {
		t.Fatalf("open the portal login: %v", err)
	}
	loginSent := "" // what the login POST answered, once sent
	for step := 0; step < 6; step++ {
		page := resp.Request.URL
		body := readBody(resp)
		if page.Host == host {
			code, _, _, err := portalDo(api, http.MethodGet, host, "/api/v1/me", nil)
			if err != nil || code != http.StatusOK {
				t.Fatalf("login of %s: back at the portal (%s, status %d) but /api/v1/me answers %d (%v)", user, page.Path, resp.StatusCode, code, err)
			}
			return api
		}
		if !oauth.onIssuer(page) {
			t.Fatalf("login of %s: at unexpected %s", user, page.Host)
		}
		var next *http.Request
		for _, f := range parseForms(body) {
			if !slices.Contains(f.inputs, "password") {
				continue
			}
			action, err := page.Parse(f.action)
			if err != nil || !oauth.onIssuer(action) {
				t.Fatalf("login of %s: the login form posts to %s, not to https on the issuer %s", user, action.Host, oauth.host)
			}
			if loginSent != "" {
				t.Fatalf("the OAuth server refused the login of %s: the login form is shown again at %s; %s", user, page.Path, loginSent)
			}
			// Every input of the form (hidden ones included, values already
			// entity-decoded), with the credentials filled in.
			f.fields.Set("username", user)
			f.fields.Set("password", password)
			names := slices.Sorted(maps.Keys(f.fields))
			post, err := http.NewRequest(http.MethodPost, action.String(), strings.NewReader(f.fields.Encode()))
			if err != nil {
				t.Fatal(err)
			}
			post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			// Send the login without following, to report its answer.
			presp, err := api.Do(post)
			if err != nil {
				t.Fatalf("login of %s at %s: %v", user, action.Host+action.Path, err)
			}
			_ = readBody(presp)
			loc, _ := presp.Location()
			locPath := ""
			if loc != nil {
				locPath = loc.Host + loc.Path
			}
			var cookies []string
			for _, c := range jar.Cookies(action) {
				cookies = append(cookies, c.Name)
			}
			loginSent = fmt.Sprintf("the login POST to %s with the fields %v answered %d (Location %q), cookies held for the issuer: %v",
				action.Path, names, presp.StatusCode, locPath, cookies)
			if presp.StatusCode != http.StatusFound || loc == nil {
				t.Fatalf("the OAuth server refused the login of %s: %s", user, loginSent)
			}
			next, err = http.NewRequest(http.MethodGet, loc.String(), nil)
			if err != nil {
				t.Fatal(err)
			}
			break
		}
		if next == nil {
			// The identity provider chooser.
			if link := chooseProvider(t, page, body, oauth); link != nil {
				next, _ = http.NewRequest(http.MethodGet, link.String(), nil)
			}
		}
		if next == nil {
			t.Fatalf("login of %s: unexpected page %s (status %d), neither a login form nor an identity provider choice (a grant prompt means the OAuthClient is not grantMethod auto)", user, page.Host+page.Path, resp.StatusCode)
		}
		if resp, err = browser.Do(next); err != nil {
			t.Fatalf("login of %s at %s: %v", user, next.URL.Host+next.URL.Path, err)
		}
	}
	t.Fatalf("login of %s: no portal session after the OAuth flow (last page %s, status %d)", user, resp.Request.URL.Host+resp.Request.URL.Path, resp.StatusCode)
	return nil
}

// deletePortalTokens deletes the OAuth access tokens and the grant that
// user's portal logins created, so no session outlives the test. On a real card
// those from before the run stay: they are not the suite's.
func deletePortalTokens(t *testing.T, user string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ours := func(live metav1.Object) bool { return !live.GetCreationTimestamp().Time.Before(runBegan) }
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthAccessTokenList"})
	if err := k8sClient.List(ctx, list); err != nil {
		t.Errorf("list OAuth access tokens: %v", err)
		return
	}
	remove := func(obj *unstructured.Unstructured, what string) {
		if err := deleteIf(k8sClient, obj, ours); errors.Is(err, errNotOurs) { //nolint:contextcheck // it bounds its requests itself
			t.Logf("%s is from before the run: it stays", what)
		} else if err != nil {
			t.Errorf("delete %s: %v", what, err)
		}
	}
	for i := range list.Items {
		tok := &list.Items[i]
		u, _, _ := unstructured.NestedString(tok.Object, "userName")
		c, _, _ := unstructured.NestedString(tok.Object, "clientName")
		if u == user && c == portalOAuthClient {
			remove(tok, "a portal access token of "+user)
		}
	}
	grant := &unstructured.Unstructured{}
	grant.SetGroupVersionKind(schema.GroupVersionKind{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthClientAuthorization"})
	grant.SetName(user + ":" + portalOAuthClient)
	remove(grant, "the portal grant of "+user)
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

// portalDo sends method path to the portal with the extra headers and
// returns the status, the response headers and the body.
func portalDo(c *http.Client, method, host, path string, header http.Header) (int, http.Header, []byte, error) {
	req, err := http.NewRequest(method, "https://"+host+path, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	body := readBody(resp)
	return resp.StatusCode, resp.Header, []byte(body), nil
}

// portalJSON sends GET path, wants 200 and decodes the body into out.
func portalJSON(c *http.Client, host, path string, header http.Header, out any) error {
	code, _, body, err := portalDo(c, http.MethodGet, host, path, header)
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

// wantLoginRedirect checks that the proxy answers a request without a
// session with exactly a 302 to the OAuth server's authorization endpoint
// for the portal's OAuth client.
func wantLoginRedirect(t *testing.T, c *http.Client, oauth oauthServer, host, path string, header http.Header, what string) {
	t.Helper()
	code, h, _, err := portalDo(c, http.MethodGet, host, path, header)
	if err != nil {
		t.Fatalf("%s: GET %s: %v", what, path, err)
	}
	if code != http.StatusFound {
		t.Errorf("%s: GET %s answered %d, want 302 to the login", what, path, code)
		return
	}
	loc, err := url.Parse(h.Get("Location"))
	switch {
	case err != nil:
		t.Errorf("%s: GET %s: Location: %v", what, path, err)
	case !oauth.onIssuer(loc) || loc.Path != "/oauth/authorize" || loc.Path != oauth.authorize.Path:
		t.Errorf("%s: GET %s redirects to %s%s, want https://%s/oauth/authorize", what, path, loc.Host, loc.Path, oauth.host)
	case loc.Query().Get("client_id") != portalOAuthClient:
		t.Errorf("%s: GET %s redirects for client %q, want %s", what, path, loc.Query().Get("client_id"), portalOAuthClient)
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
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)

	mine := newTestNamespace(t, "e2e-portal")
	labelTeam(t, mine)
	grantEdit(t, mine)
	notMine := newTestNamespace(t, "e2e-portal-none")
	labelTeam(t, notMine)

	token := challengeToken(t, tr, oauth, testUser, password)
	session := portalLogin(t, host, tr, oauth, testUser, password)
	anonymous := noRedirect(tr, nil)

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

	t.Run("help", func(t *testing.T) {
		code, _, body, err := portalDo(session, http.MethodGet, host, "/help", browserPage)
		if err != nil || code != http.StatusOK {
			t.Fatalf("GET /help: status %d (%v)", code, err)
		}
		if !strings.Contains(string(body), "How to get GPU access") {
			t.Error("/help lacks its text")
		}
	})

	t.Run("inventory", func(t *testing.T) {
		code, h, body, err := portalDo(session, http.MethodGet, host, "/inventory", nil)
		if err != nil {
			t.Fatal(err)
		}
		if code != http.StatusOK || !strings.HasPrefix(h.Get("Content-Type"), "text/html") {
			t.Fatalf("GET /inventory: status %d, content type %q", code, h.Get("Content-Type"))
		}
		var inv struct {
			MarkingKnown bool `json:"markingKnown"`
			Pools        []struct {
				Name    string            `json:"name"`
				Problem string            `json:"problem"`
				Sizes   []json.RawMessage `json:"sizes"`
			} `json:"pools"`
		}
		if err := portalJSON(session, host, "/api/v1/inventory", nil, &inv); err != nil {
			t.Fatal(err)
		}
		if !inv.MarkingKnown {
			t.Error("markingKnown is false: the portal cannot read the policy parameters")
		}
		// The page shows every pool the API lists, by its title: one line of
		// sizes per pool that has its class, and never a DeviceClass (F15 c).
		shown, want := strings.Count(string(body), `<p class="pool-sizes">`), 0
		for _, p := range inv.Pools {
			if p.Problem == "" {
				want++
			}
		}
		if shown != want {
			t.Errorf("the inventory page shows %d pools, the API %d with their class", shown, want)
		}
		for _, want := range card.pools() {
			pool := want.name
			if strings.Contains(textOfHTML(string(body)), pool) {
				t.Errorf("the inventory page shows the DeviceClass %s", pool)
			}
			found := false
			for _, p := range inv.Pools {
				if p.Name == pool {
					found = true
					if len(p.Sizes) == 0 {
						t.Errorf("pool %s offers no size", pool)
					}
				}
			}
			if !found {
				t.Errorf("the inventory API lists no pool %s", pool)
			}
		}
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

	t.Run("no session is sent to the login", func(t *testing.T) {
		wantLoginRedirect(t, anonymous, oauth, host, "/api/v1/me", nil, "no token")
		// The proxy has no delegate URLs: a bearer token is not a session.
		wantLoginRedirect(t, anonymous, oauth, host, "/api/v1/me", http.Header{"Authorization": {"Bearer " + token}}, "bearer token")
		// Without a session the proxy forwards nothing, whatever the
		// client puts in the headers the portal reads.
		wantLoginRedirect(t, anonymous, oauth, host, "/api/v1/me", http.Header{
			"X-Forwarded-Access-Token": {token},
			"X-Forwarded-User":         {testUser},
		}, "forwarded headers from the client")
		for _, path := range []string{"/metrics", "/healthz", "/readyz"} {
			wantLoginRedirect(t, anonymous, oauth, host, path, nil, "no token")
		}
	})

	t.Run("root without a session reaches the login", func(t *testing.T) {
		// Where a user starts: the root URL, as a browser asks for it,
		// without any cookie.
		wantLoginRedirect(t, anonymous, oauth, host, "/", browserPage, "root, no cookie")
	})

	t.Run("metrics and probes are not exposed", func(t *testing.T) {
		// With a session the request reaches the user listener, which does
		// not serve these paths.
		for _, path := range []string{"/metrics", "/healthz", "/readyz"} {
			code, _, _, err := portalDo(session, http.MethodGet, host, path, nil)
			if err != nil || code != http.StatusNotFound {
				t.Errorf("GET %s with a session: %d (%v), want 404", path, code, err)
			}
		}
	})

	t.Run("POST on a read route", func(t *testing.T) {
		// A POST to a read route is refused as a method, never served (the
		// Origin header is sent as a browser would).
		code, _, _, err := portalDo(session, http.MethodPost, host, "/api/v1/me", http.Header{"Origin": {"https://evil.example.com"}})
		if err != nil || code != http.StatusMethodNotAllowed {
			t.Errorf("POST /api/v1/me: %d (%v), want 405", code, err)
		}
	})
}

// browserPage is the Accept header of a browser navigating to a page.
var browserPage = http.Header{"Accept": {"text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"}}

const (
	// proxySignOut is where the portal sends a page request whose
	// forwarded token it refuses; the proxy's sign-out drops the session.
	proxySignOut = "/oauth/sign_out"
	// reloginCookie is the portal's guard against a sign-out loop.
	reloginCookie = "__Host-opengpuaas-relogin"
	// proxyCookie is the oauth-proxy's session cookie (--cookie-name).
	proxyCookie = "opengpuaas"
)

// TestPortalRefusedSessionSignsOut logs alice in, then deletes the session's
// OAuth access token, as an expired, revoked or earlier installation's token
// would be: the proxy keeps its session and forwards the token, which the
// portal now refuses. A page request must be sent to the proxy's sign-out,
// not answered with a bare 401, and the sign-out must lead to a fresh login.
func TestPortalRefusedSessionSignsOut(t *testing.T) {
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)

	session := portalLogin(t, host, tr, oauth, testUser, password)
	code, h, _, err := portalDo(session, http.MethodGet, host, "/", browserPage)
	if err != nil || code != http.StatusSeeOther || h.Get("Location") != "/inventory" {
		t.Fatalf("GET / with a valid session: %d to %q (%v), want 303 to /inventory", code, h.Get("Location"), err)
	}

	// The proxy's session outlives its token from here on.
	deletePortalTokens(t, testUser)

	// The portal reuses an identity for at most 5 minutes
	// (--identity-cache-ttl): until then the deleted token still passes.
	var setCookies []*http.Cookie
	poll(t, 6*time.Minute, "GET / with the refused session answers 302 to "+proxySignOut, func(context.Context) (bool, string) {
		code, h, _, err := portalDo(session, http.MethodGet, host, "/", browserPage)
		switch {
		case err != nil:
			return false, err.Error()
		case code == http.StatusSeeOther && h.Get("Location") == "/inventory":
			return false, "the portal still accepts the cached identity"
		case code == http.StatusFound && len(h.Values("Location")) == 1 && h.Get("Location") == proxySignOut:
			setCookies = (&http.Response{Header: h}).Cookies()
			return true, ""
		}
		t.Fatalf("GET / with the refused session: %d to %q, want 302 to %s", code, h.Values("Location"), proxySignOut)
		return false, ""
	})
	guard := false
	for _, c := range setCookies {
		if c.Name == reloginCookie {
			guard = c.Secure && c.HttpOnly && c.Path == "/" && c.MaxAge > 0
		}
	}
	if !guard {
		t.Errorf("the redirect to %s does not set the %s cookie (Secure, HttpOnly, Path=/, Max-Age)", proxySignOut, reloginCookie)
	}

	// Follow the sign-out: the proxy drops its session and sends the
	// browser to the root, which now begins a fresh login.
	code, h, _, err = portalDo(session, http.MethodGet, host, proxySignOut, browserPage)
	if err != nil {
		t.Fatalf("GET %s: %v", proxySignOut, err)
	}
	loc, lerr := url.Parse(h.Get("Location"))
	if code != http.StatusFound || lerr != nil || (loc.Host != "" && loc.Host != host) || loc.Path != "/" {
		t.Fatalf("GET %s: %d to %q, want 302 to /", proxySignOut, code, h.Get("Location"))
	}
	for _, c := range session.Jar.Cookies(&url.URL{Scheme: "https", Host: host, Path: "/"}) {
		if c.Name == proxyCookie {
			t.Errorf("the proxy's session cookie is still held after %s", proxySignOut)
		}
	}
	wantLoginRedirect(t, session, oauth, host, loc.Path, browserPage, "after the sign-out")
}

// TestPortalAdminThroughRoute grants opengpuaas-admin to gpu-admin for the time of
// the test with scripts/grant-admin.sh, as the install does with
// --admin-user, and checks that the portal reports gpu-admin as
// administrator.
func TestPortalAdminThroughRoute(t *testing.T) {
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)

	bindPortalAdmin(t)

	session := portalLogin(t, host, tr, oauth, adminTestUser, password)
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

// kubeAdminProvider is the bootstrap identity provider of the kubeadmin
// user, never the test users'.
const kubeAdminProvider = "kube:admin"

// chooseProvider picks a link of the OAuth server's identity provider
// chooser: the provider E2E_IDENTITY_PROVIDER names, or else the only one
// that is not kube:admin. It fails when the choice is ambiguous or the named
// provider is not offered, and returns nil when the page offers no provider
// (it is not the chooser). Only https links on the issuer are considered.
func chooseProvider(t *testing.T, page *url.URL, body string, oauth oauthServer) *url.URL {
	t.Helper()
	links := map[string]*url.URL{}
	var names []string
	for _, m := range idpRE.FindAllStringSubmatch(body, -1) {
		link, err := page.Parse(html.UnescapeString(m[1]))
		if err != nil || !oauth.onIssuer(link) {
			continue
		}
		name := link.Query().Get("idp")
		if _, seen := links[name]; name != "" && !seen {
			links[name] = link
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	if want := os.Getenv(identityEnv); want != "" {
		link, ok := links[want]
		if !ok {
			t.Fatalf("%s=%q, but the OAuth server offers %q", identityEnv, want, names)
		}
		t.Logf("identity provider %q (from %s)", want, identityEnv)
		return link
	}
	var candidates []string
	for _, n := range names {
		if n != kubeAdminProvider {
			candidates = append(candidates, n)
		}
	}
	if len(candidates) != 1 {
		t.Fatalf("the OAuth server offers the identity providers %q: set %s to the one the test users belong to", names, identityEnv)
	}
	t.Logf("identity provider %q (the only one besides %s)", candidates[0], kubeAdminProvider)
	return links[candidates[0]]
}

// The binding scripts/grant-admin.sh manages, and the environment variables
// that tell the test where bash and oc are (default: from PATH). On Windows
// set E2E_BASH to Git Bash, because PATH may find the WSL launcher first.
const (
	adminBinding = "opengpuaas-admins"
	ocEnv        = "E2E_OC"
	bashEnv      = "E2E_BASH"
)

// lookTool finds the executable named by the environment variable env, else
// def, on PATH; the error says which variable to set.
func lookTool(env, def string) (string, error) {
	name := os.Getenv(env)
	if name == "" {
		name = def
	}
	p, err := exec.LookPath(name)
	if err != nil {
		shown := def
		if name != def {
			shown = def + " (" + name + ")"
		}
		return "", fmt.Errorf("%s not found: put it on the PATH or set %s to its path: %w", shown, env, err)
	}
	return p, nil
}

// toolPath returns the tool as a slash path, failing the test, saying why the
// tool is needed, when it is missing.
func toolPath(t *testing.T, env, def, why string) string {
	t.Helper()
	p, err := lookTool(env, def)
	if err != nil {
		t.Fatalf("%s: %v", why, err)
	}
	return filepath.ToSlash(p)
}

// grantAdminScript runs scripts/grant-admin.sh with args, through bash with
// OC set from E2E_OC (default oc), and returns its output. It fails the test
// when bash or oc is missing.
func grantAdminScript(t *testing.T, args ...string) (string, error) {
	t.Helper()
	const why = "the admin scenarios grant opengpuaas-admin with scripts/grant-admin.sh"
	bash := toolPath(t, bashEnv, "bash", why)
	oc := toolPath(t, ocEnv, "oc", why)
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "grant-admin.sh"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, append([]string{filepath.ToSlash(script)}, args...)...)
	// oc reads KUBECONFIG from the environment, as the test's client does.
	cmd.Env = append(os.Environ(), "OC="+oc)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// readAdminBinding returns the binding scripts/grant-admin.sh manages, or
// nil when it does not exist.
func readAdminBinding(t *testing.T) *rbacv1.ClusterRoleBinding {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	crb := &rbacv1.ClusterRoleBinding{}
	err := k8sClient.Get(ctx, client.ObjectKey{Name: adminBinding}, crb)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read ClusterRoleBinding %s: %v", adminBinding, err)
	}
	return crb
}

// bindPortalAdmin makes gpu-admin a portal administrator for the time of the
// test (grantPortalAdmin) and checks the binding the script wrote.
func bindPortalAdmin(t *testing.T) {
	t.Helper()
	crb := grantPortalAdmin(t, adminTestUser)
	switch {
	case crb.RoleRef.Kind != "ClusterRole" || crb.RoleRef.Name != adminRole:
		t.Fatalf("ClusterRoleBinding %s refers to %s %s, want ClusterRole %s", adminBinding, crb.RoleRef.Kind, crb.RoleRef.Name, adminRole)
	case crb.Labels["app.kubernetes.io/part-of"] != "opengpuaas":
		t.Errorf("ClusterRoleBinding %s labels %v, want app.kubernetes.io/part-of=opengpuaas", adminBinding, crb.Labels)
	}
}

// grantPortalAdmin makes user a portal administrator for the time of the test the way an
// installer does, with scripts/grant-admin.sh --user, waits until the API server
// grants the admin marker, and returns the binding. The cleanup runs --remove only
// when the test added user: a subject that was in the binding before the test
// stays. On a real card such a subject is refused, as is another binding than that of
// the start of the run, if there was one, and --remove runs only on the
// binding that the test added it to.
func grantPortalAdmin(t *testing.T, user string) *rbacv1.ClusterRoleBinding {
	t.Helper()
	holds := func(crb *rbacv1.ClusterRoleBinding) bool {
		return crb != nil && slices.ContainsFunc(crb.Subjects, func(s rbacv1.Subject) bool { return s.Kind == rbacv1.UserKind && s.Name == user })
	}
	crb := readAdminBinding(t)
	if was := (&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: adminBinding}}); card.real && startOfRun().identify(was) == nil {
		crb = &rbacv1.ClusterRoleBinding{}
		if err := stillThere(k8sClient, was, crb); err != nil {
			t.Fatal(err)
		}
	}
	var uid types.UID
	if crb != nil {
		uid = crb.UID
	}
	switch {
	case card.real && crb != nil && (holds(crb) || len(crb.Subjects) == 0):
		t.Fatalf("ClusterRoleBinding %s names %s already, or nobody: nothing was changed", adminBinding, user)
	case holds(crb):
		t.Logf("%s was already a subject of %s: the cleanup keeps it", user, adminBinding)
	default:
		// Registered before the grant: the script can add the subject and
		// still fail (label step, timeout), and the grant must not outlive
		// the test. Removing an absent subject is a no-op.
		t.Cleanup(func() {
			if now := readAdminBinding(t); card.real {
				if !holds(now) {
					return
				}
				if !grantOurs(now, uid, user) {
					t.Errorf("ClusterRoleBinding %s is another one than the test added %s to: %v", adminBinding, user, errNotOurs)
					return
				}
			}
			if out, err := grantAdminScript(t, "--remove", "--user", user); err != nil {
				t.Errorf("grant-admin.sh --remove --user %s: %v\n%s", user, err, out)
			}
		})
	}
	out, err := grantAdminScript(t, "--user", user)
	t.Logf("grant-admin.sh --user %s:\n%s", user, out)
	if err != nil {
		t.Fatalf("grant-admin.sh --user %s: %v", user, err)
	}
	if crb = readAdminBinding(t); !holds(crb) {
		t.Fatalf("grant-admin.sh --user %s left %s without the user: %+v", user, adminBinding, crb)
	}
	if uid = cmp.Or(uid, crb.UID); uid != crb.UID {
		t.Fatalf("ClusterRoleBinding %s was replaced while %s was added", adminBinding, user)
	}
	poll(t, time.Minute, user+" holds the admin marker", func(ctx context.Context) (bool, string) {
		sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   user,
			Groups: []string{"system:authenticated"},
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Verb: "administer", Group: "opengpuaas.io", Resource: "gpureservations", Subresource: "admin",
			},
		}}
		if err := k8sClient.Create(ctx, sar); err != nil {
			return false, err.Error()
		}
		return sar.Status.Allowed, fmt.Sprintf("allowed=%v reason=%q", sar.Status.Allowed, sar.Status.Reason)
	})
	return crb
}
