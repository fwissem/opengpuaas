//go:build e2e && labelerprobe

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The probe of decision 35 (its open point O0): may a portal token, scoped to
// a role that also grants get and patch on ONE named cluster-scoped custom
// object (the install object OpenGPUaaS "cluster"), read and patch exactly
// that object, and does admission see the scope, so that the write
// protection's isClusterAdmin (an authorizer check of escalate) is false for
// such a token while an authorizer check of patch on the object is true? It
// runs on a cluster with the e2e suite's prerequisites, with a cluster
// administrator's kubeconfig, and only with the labelerprobe build tag:
//
//	go test -tags e2e,labelerprobe -count=1 -v -run '^TestProbeMIGScope$' ./test/e2e/
//
// It never touches the portal's role, policies or deployment, nor the real
// OpenGPUaaS CRD: it brings a throwaway cluster-scoped CRD (probe.opengpuaas.io
// migprobes) with the objects "cluster" and "other", a throwaway copy of the
// extended labeler role, a throwaway OAuthClient restricted to that copy, a
// writer ClusterRole and binding for gpu-admin (get, list and patch on the
// probe objects, escalate on clusterroles: inert without create or update on
// roles), and a policy that matches only the probe object "cluster" and
// gpu-admin; all of them are deleted again. Each check logs one
// "PROBE <check> PASS|FAIL" line; any FAIL (or a fatal setup error) fails it.
//
// (c) is a finding, not a check: whether a user obtains a token of the real
// OAuth client opengpuaas himself, through the implicit flow and outside the
// portal (design note threat T3). It reads that client and never changes it;
// a token it obtains is deleted at once and never logged. It logs one
// "PROBE implicit-flow RESULT: ..." line.
const (
	migProbeRole     = "opengpuaas-probe-mig-scope" // the throwaway copy of the extended labeler role
	migProbeScope    = "role:" + migProbeRole + ":*"
	migProbeClient   = "opengpuaas-probe-mig-scope"
	migProbeWriter   = "opengpuaas-probe-mig-writer"
	migProbePolicy   = "opengpuaas-probe-mig-scope"
	migProbeGroup    = "probe.opengpuaas.io"
	migProbeResource = "migprobes"
	migProbeObject   = "cluster" // the install object's only name
	migProbeOther    = "other"

	migEscalateAllowed = "probe: escalate on clusterroles allowed in admission"
	migEscalateDenied  = "probe: escalate on clusterroles denied in admission"
	migPatchAllowed    = "probe: patch on the named object allowed in admission"
	migPatchDenied     = "probe: patch on the named object denied in admission"
	migScopeReached    = "probe: the role scope reached admission"
	migScopeMissing    = "probe: the policy is active but the request carries no role scope"
)

var migProbeGVR = schema.GroupVersionResource{Group: migProbeGroup, Version: "v1", Resource: migProbeResource}

func TestProbeMIGScope(t *testing.T) {
	ctx := t.Context()
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)

	// (c) first: it needs none of the probe's objects.
	probeImplicitFlow(t, tr, oauth, password)

	admin := probeDynamic(t, func(*rest.Config) {})
	impersonated := probeDynamic(t, func(cfg *rest.Config) {
		cfg.Impersonate = rest.ImpersonationConfig{UserName: adminTestUser}
	})

	crd := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"group": migProbeGroup,
		"scope": "Cluster",
		"names": map[string]any{"plural": migProbeResource, "singular": "migprobe", "kind": "MIGProbe", "listKind": "MIGProbeList"},
		"versions": []any{map[string]any{
			"name": "v1", "served": true, "storage": true,
			"schema": map[string]any{"openAPIV3Schema": map[string]any{
				"type": "object",
				"properties": map[string]any{"spec": map[string]any{
					"type":       "object",
					"properties": map[string]any{"ask": map[string]any{"type": "string", "default": "none"}},
				}},
			}},
		}},
	}}}
	crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	crd.SetName(migProbeResource + "." + migProbeGroup)
	createProbeObject(t, crd, "CustomResourceDefinition "+crd.GetName())
	poll(t, time.Minute, "the probe CRD is Established", func(ctx context.Context) (bool, string) {
		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(crd.GroupVersionKind())
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: crd.GetName()}, got); err != nil {
			return false, err.Error()
		}
		conds, _, _ := unstructured.NestedSlice(got.Object, "status", "conditions")
		for _, c := range conds {
			if m, ok := c.(map[string]any); ok && m["type"] == "Established" && m["status"] == "True" {
				return true, ""
			}
		}
		return false, fmt.Sprintf("conditions %v", conds)
	})
	// The probe objects go with the CRD.
	for _, name := range []string{migProbeObject, migProbeOther} {
		obj := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"ask": "none"}}}
		obj.SetAPIVersion(migProbeGroup + "/v1")
		obj.SetKind("MIGProbe")
		obj.SetName(name)
		err := settle(func() (bool, error) {
			_, err := admin.Resource(migProbeGVR).Create(ctx, obj, metav1.CreateOptions{})
			return err == nil, err
		})
		if err != nil {
			t.Fatalf("create the probe object %s: %v", name, err)
		}
	}

	// The throwaway copy of the labeler role as decision 35 extends it.
	createProbeObject(t, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: migProbeRole},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get", "patch"}},
			{APIGroups: []string{migProbeGroup}, Resources: []string{migProbeResource}, ResourceNames: []string{migProbeObject}, Verbs: []string{"get", "patch"}},
		},
	}, "ClusterRole "+migProbeRole)

	oc := &unstructured.Unstructured{Object: map[string]any{
		"grantMethod":              "auto",
		"respondWithChallenges":    true,
		"accessTokenMaxAgeSeconds": int64(600),
		"redirectURIs":             []any{"https://" + oauth.host + "/oauth/token/implicit"},
		"scopeRestrictions": []any{
			map[string]any{"literals": []any{"user:info", "user:check-access"}},
			map[string]any{"clusterRole": map[string]any{
				"roleNames": []any{migProbeRole}, "namespaces": []any{"*"}, "allowEscalation": false,
			}},
		},
	}}
	oc.SetGroupVersionKind(schema.GroupVersionKind{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthClient"})
	oc.SetName(migProbeClient)
	createProbeObject(t, oc, "OAuthClient "+migProbeClient)
	t.Cleanup(func() { deleteProbeGrant(t, adminTestUser+":"+migProbeClient) })

	token := clientChallengeToken(t, tr, oauth, migProbeClient, "user:info user:check-access "+migProbeScope, adminTestUser, password)
	scopes := tokenScopes(t, token)
	probeResult(t, "token-scope", slices.Contains(scopes, migProbeScope), fmt.Sprintf("the token's scopes: %v", scopes))
	user := probeDynamic(t, func(cfg *rest.Config) {
		anon := rest.AnonymousClientConfig(cfg)
		anon.BearerToken = token
		*cfg = *anon
	})

	get := func(c dynamic.Interface, name string) error {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		_, err := c.Resource(migProbeGVR).Get(ctx, name, metav1.GetOptions{})
		return err
	}
	patch := func(c dynamic.Interface, name, ask string) error {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		body := fmt.Sprintf(`{"spec":{"ask":%q}}`, ask)
		_, err := c.Resource(migProbeGVR).Patch(ctx, name, types.MergePatchType, []byte(body), metav1.PatchOptions{})
		return err
	}

	// (a0) RBAC(user): gpu-admin holds no right on the probe objects, so the
	// scoped token is refused too.
	err := get(user, migProbeObject)
	probeResult(t, "rbac-unbound", apierrors.IsForbidden(err), fmt.Sprintf("want get Forbidden, got %v", err))

	// gpu-admin's own RBAC: every probe object, and escalate on clusterroles
	// (what the write protection's isClusterAdmin asks).
	createProbeObject(t, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: migProbeWriter},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{migProbeGroup}, Resources: []string{migProbeResource}, Verbs: []string{"get", "list", "patch"}},
			{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterroles"}, Verbs: []string{"escalate"}},
		},
	}, "ClusterRole "+migProbeWriter)
	createProbeObject(t, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: migProbeWriter},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: migProbeWriter},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: adminTestUser}},
	}, "ClusterRoleBinding "+migProbeWriter)
	for _, ra := range []authorizationv1.ResourceAttributes{
		{Verb: "patch", Group: migProbeGroup, Resource: migProbeResource, Name: migProbeOther},
		{Verb: "escalate", Group: rbacv1.GroupName, Resource: "clusterroles"},
	} {
		poll(t, time.Minute, adminTestUser+" may "+ra.Verb+" "+ra.Resource, func(ctx context.Context) (bool, string) {
			sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
				User: adminTestUser, Groups: []string{"system:authenticated"}, ResourceAttributes: &ra,
			}}
			if err := k8sClient.Create(ctx, sar); err != nil {
				return false, err.Error()
			}
			return sar.Status.Allowed, fmt.Sprintf("allowed=%v reason=%q", sar.Status.Allowed, sar.Status.Reason)
		})
	}

	// (a1) RBAC(user) ∩ role: the token reads and patches "cluster" by name.
	err = settle(func() (bool, error) {
		err := patch(user, migProbeObject, "a")
		return !apierrors.IsForbidden(err), err
	})
	probeResult(t, "scope-patch-by-name", err == nil, fmt.Sprintf("want the patch of %s to succeed, got %v", migProbeObject, err))
	err = get(user, migProbeObject)
	probeResult(t, "scope-get-by-name", err == nil, fmt.Sprintf("want the get of %s to succeed, got %v", migProbeObject, err))

	// (a2) ... and nothing else: another name, or a list, which the user's
	// RBAC allows and the role scope does not.
	err = patch(user, migProbeOther, "a")
	probeResult(t, "scope-other-name-patch", apierrors.IsForbidden(err), fmt.Sprintf("want the patch of %s Forbidden, got %v", migProbeOther, err))
	err = get(user, migProbeOther)
	probeResult(t, "scope-other-name-get", apierrors.IsForbidden(err), fmt.Sprintf("want the get of %s Forbidden, got %v", migProbeOther, err))
	listCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	_, err = user.Resource(migProbeGVR).List(listCtx, metav1.ListOptions{Limit: 1})
	cancel()
	probeResult(t, "scope-narrows-list", apierrors.IsForbidden(err), fmt.Sprintf("want list Forbidden, got %v", err))

	// (b) What admission sees for that token. One fact per request: a
	// denial carries the message of the first failing validation only, and a
	// messageExpression cannot call the authorizer. The patch's spec.ask
	// names the fact; the policy always denies, saying which way it went.
	scoped := "has(request.userInfo.extra) && '" + scopesExtraKey + "' in request.userInfo.extra && request.userInfo.extra['" +
		scopesExtraKey + "'].exists(s, s.startsWith('role:" + migProbeRole + ":'))"
	escalate := "authorizer.group('" + rbacv1.GroupName + "').resource('clusterroles').check('escalate').allowed()"
	patchCheck := "authorizer.group('" + migProbeGroup + "').resource('" + migProbeResource + "').name('" + migProbeObject + "').check('patch').allowed()"
	is := func(ask string) string { return "object.spec.ask != '" + ask + "' || " }
	fail := admissionregistrationv1.Fail
	createProbeObject(t, &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: migProbePolicy},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
						Rule: admissionregistrationv1.Rule{
							APIGroups: []string{migProbeGroup}, APIVersions: []string{"v1"}, Resources: []string{migProbeResource},
						},
					},
				}},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{Name: "probe-object", Expression: "object.metadata.name == '" + migProbeObject + "'"},
				{Name: "probe-user", Expression: "request.userInfo.username == '" + adminTestUser + "'"},
			},
			Validations: []admissionregistrationv1.Validation{
				{Expression: is("scope") + "!(" + scoped + ")", Message: migScopeReached},
				{Expression: is("scope") + "(" + scoped + ")", Message: migScopeMissing},
				{Expression: is("escalate") + "!" + escalate, Message: migEscalateAllowed},
				{Expression: is("escalate") + "false", Message: migEscalateDenied},
				{Expression: is("patch") + patchCheck, Message: migPatchDenied},
				{Expression: is("patch") + "false", Message: migPatchAllowed},
			},
		},
	}, "ValidatingAdmissionPolicy "+migProbePolicy)
	createProbeObject(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: migProbePolicy},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        migProbePolicy,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}, "ValidatingAdmissionPolicyBinding "+migProbePolicy)

	// ask sends one fact's patch until the policy answers it.
	ask := func(c dynamic.Interface, fact string) error {
		return settle(func() (bool, error) {
			err := patch(c, migProbeObject, fact)
			return err != nil && strings.Contains(err.Error(), "probe: "), err
		})
	}
	answered := func(check string, err error, want string) {
		probeResult(t, check, err != nil && strings.Contains(err.Error(), want), fmt.Sprintf("want the denial %q, got %v", want, err))
	}
	answered("scope-admission", ask(user, "scope"), migScopeReached)
	// The scope is honoured in admission: the token is no cluster
	// administrator for the write protection although its user's RBAC holds
	// escalate (the control below, the same user without a scope).
	answered("escalate-scoped", ask(user, "escalate"), migEscalateDenied)
	answered("escalate-control", ask(impersonated, "escalate"), migEscalateAllowed)
	// The scoped branch's own check: patch on the named object is allowed.
	answered("patch-scoped", ask(user, "patch"), migPatchAllowed)
}

// probeDynamic builds a dynamic client from the kubeconfig, changed by set
// (impersonation, or the token only).
func probeDynamic(t *testing.T, set func(*rest.Config)) dynamic.Interface {
	t.Helper()
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}
	set(cfg)
	cfg.Timeout = 30 * time.Second
	dc, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("build a dynamic client: %v", err)
	}
	return dc
}

// probeImplicitFlow is (c): it asks the OAuth server for a token of the real
// client opengpuaas with the implicit flow (response_type=token), logs in as
// gpu-admin through the login form as a browser would, and stops at the
// redirect to the client's own redirect URI, which it never follows. A token
// in that redirect is deleted at once, with the grant if the probe made it.
func probeImplicitFlow(t *testing.T, tr *http.Transport, oauth oauthServer, password string) {
	t.Helper()
	ctx := t.Context()
	portal := &unstructured.Unstructured{}
	portal.SetGroupVersionKind(schema.GroupVersionKind{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthClient"})
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: portalOAuthClient}, portal); err != nil {
		t.Logf("PROBE implicit-flow RESULT: not tried, the OAuthClient %s cannot be read: %v", portalOAuthClient, err)
		return
	}
	redirects, _, _ := unstructured.NestedStringSlice(portal.Object, "redirectURIs")
	if len(redirects) == 0 {
		t.Logf("PROBE implicit-flow RESULT: not tried, the OAuthClient %s has no redirect URI", portalOAuthClient)
		return
	}
	grant := &unstructured.Unstructured{}
	grant.SetGroupVersionKind(schema.GroupVersionKind{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthClientAuthorization"})
	grantName := adminTestUser + ":" + portalOAuthClient
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: grantName}, grant); apierrors.IsNotFound(err) {
		t.Cleanup(func() { deleteProbeGrant(t, grantName) })
	}

	scope := "user:info user:check-access " + labelerScope
	token, outcome := implicitFlowToken(ctx, t, tr, oauth, portalOAuthClient, redirects[0], scope, adminTestUser, password)
	if token == "" {
		t.Logf("PROBE implicit-flow RESULT: no token: %s", outcome)
		return
	}
	scopes := tokenScopes(t, token)
	deleteExistingAccessToken(t, tokenObjectName(token), "the probe's implicit-flow token of "+adminTestUser)
	t.Logf("PROBE implicit-flow RESULT: issued: a user obtains a token of the client %s himself, outside the portal, with the scopes %v (the token is deleted)",
		portalOAuthClient, scopes)
}

// implicitFlowToken walks the implicit flow and returns the token, or "" and
// what happened instead. Neither the password nor the token is logged or
// returned in the outcome.
func implicitFlowToken(ctx context.Context, t *testing.T, tr *http.Transport, oauth oauthServer, clientID, redirect, scope, user, password string) (string, string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := noRedirect(tr, jar)
	u := *oauth.authorize
	u.RawQuery = url.Values{"client_id": {clientID}, "response_type": {"token"}, "scope": {scope}, "redirect_uri": {redirect}}.Encode()
	next, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	loginSent := false
	for range 8 {
		resp, err := c.Do(next) //nolint:bodyclose // readBody closes it on the next line; the linter loses it in the loop.
		if err != nil {
			return "", fmt.Sprintf("request to %s failed: %v", next.URL.Host+next.URL.Path, err)
		}
		body := readBody(resp)
		page := resp.Request.URL
		if loc, err := resp.Location(); err == nil {
			if !oauth.onIssuer(loc) {
				// Off the OAuth server: its answer, for the client's redirect URI.
				fragment, _ := url.ParseQuery(loc.Fragment)
				if token := fragment.Get("access_token"); token != "" {
					return token, "issued"
				}
				reason := loc.Query().Get("error")
				if reason == "" {
					reason = fragment.Get("error")
				}
				return "", fmt.Sprintf("redirected to %s with no access_token (error %q)", loc.Host+loc.Path, reason)
			}
			if next, err = http.NewRequestWithContext(ctx, http.MethodGet, loc.String(), nil); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Sprintf("status %d at %s", resp.StatusCode, page.Host+page.Path)
		}
		next = nil
		for _, f := range parseForms(body) {
			if !slices.Contains(f.inputs, "password") {
				continue
			}
			if loginSent {
				return "", "the login form is shown again: the login was refused"
			}
			action, err := page.Parse(f.action)
			if err != nil || !oauth.onIssuer(action) {
				return "", "the login form does not post to https on the issuer"
			}
			f.fields.Set("username", user)
			f.fields.Set("password", password)
			if next, err = http.NewRequestWithContext(ctx, http.MethodPost, action.String(), strings.NewReader(f.fields.Encode())); err != nil {
				t.Fatal(err)
			}
			next.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			loginSent = true
			break
		}
		if next == nil {
			link := chooseProvider(t, page, body, oauth)
			if link == nil {
				return "", fmt.Sprintf("page %s (status %d) is neither a login form nor an identity provider choice (a grant prompt?)", page.Host+page.Path, resp.StatusCode)
			}
			if next, err = http.NewRequestWithContext(ctx, http.MethodGet, link.String(), nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	return "", "no answer for the redirect URI within 8 steps"
}
