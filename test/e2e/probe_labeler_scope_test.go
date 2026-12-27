//go:build e2e && labelerprobe

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The probe of decision 24 (its open point O0): can a portal administrator's
// own OAuth token, scoped to role:opengpuaas-namespace-labeler:*, patch a
// Namespace's labels exactly where his RBAC allows it, and do the token's
// scopes reach admission so that a policy can fence that token? It runs on a
// cluster with the e2e suite's prerequisites, with a cluster administrator's
// kubeconfig, and only with the labelerprobe build tag:
//
//	go test -tags e2e,labelerprobe -count=1 -v -run '^TestProbeLabelerScope$' ./test/e2e/
//
// It creates a throwaway OAuthClient, the labeler ClusterRole, a writer
// ClusterRole and binding for gpu-admin, a test namespace and a policy that
// matches only that namespace, and deletes them all again. It never touches
// the portal's OAuthClient, policies or deployment. Each check logs one
// "PROBE <check> PASS|FAIL" line; any FAIL (or a fatal setup error) fails it.
//
// It proves the assumption decision 24 rests on, on a cluster that does not
// run the decision yet: where the labeler ClusterRole already exists (the
// deployment ships it, and namespace-label-fence refuses the probe's own
// label), it stops at setup. The suite's TestPortalAdminNamespaces covers an
// installed cluster.
const (
	labelerRole      = "opengpuaas-namespace-labeler"
	labelerScope     = "role:" + labelerRole + ":*"
	probeOAuthClient = "opengpuaas-probe-labeler"
	probeWriterRole  = "opengpuaas-probe-namespace-writer"
	probePolicy      = "opengpuaas-probe-labeler-scope"
	probeLabel       = "opengpuaas.io/probe"
	scopesExtraKey   = "scopes.authorization.openshift.io"
	scopeReachedMsg  = "probe: the labeler scope reached admission"
	scopeMissingMsg  = "probe: the policy is active but the request carries no labeler scope"
	probeSettle      = 90 * time.Second
)

func TestProbeLabelerScope(t *testing.T) {
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	ns := newTestNamespace(t, "e2e-probe-labeler")

	createProbeObject(t, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: labelerRole},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get", "patch"}}},
	}, "ClusterRole "+labelerRole)

	oc := &unstructured.Unstructured{Object: map[string]any{
		"grantMethod":              "auto",
		"respondWithChallenges":    true,
		"accessTokenMaxAgeSeconds": int64(600),
		"redirectURIs":             []any{"https://" + oauth.host + "/oauth/token/implicit"},
		"scopeRestrictions": []any{
			map[string]any{"literals": []any{"user:info", "user:check-access"}},
			map[string]any{"clusterRole": map[string]any{
				"roleNames": []any{labelerRole}, "namespaces": []any{"*"}, "allowEscalation": false,
			}},
		},
	}}
	oc.SetGroupVersionKind(schema.GroupVersionKind{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthClient"})
	oc.SetName(probeOAuthClient)
	createProbeObject(t, oc, "OAuthClient "+probeOAuthClient)
	t.Cleanup(func() { deleteProbeGrant(t, adminTestUser+":"+probeOAuthClient) })

	token := clientChallengeToken(t, tr, oauth, probeOAuthClient, "user:info user:check-access "+labelerScope, adminTestUser, password)
	scopes := tokenScopes(t, token)
	probeResult(t, "token-scope", slices.Contains(scopes, labelerScope), fmt.Sprintf("the token's scopes: %v", scopes))

	user := userClientset(t, token)
	patch := func(value string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		body := fmt.Sprintf(`{"metadata":{"labels":{%q:%q}}}`, probeLabel, value)
		_, err := user.CoreV1().Namespaces().Patch(ctx, ns, types.MergePatchType, []byte(body), metav1.PatchOptions{})
		return err
	}

	// (1a) RBAC(user): gpu-admin holds no patch on namespaces, so the scoped
	// token must not patch either.
	err := patch("unbound")
	probeResult(t, "rbac-unbound", apierrors.IsForbidden(err), fmt.Sprintf("want Forbidden, got %v", err))

	// (1b) Bound to a role with patch (and list, which the labeler role
	// lacks), the same token patches the Namespace: the role scope with
	// namespace * covers a cluster-scoped Namespace.
	createProbeObject(t, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: probeWriterRole},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get", "list", "patch"}}},
	}, "ClusterRole "+probeWriterRole)
	createProbeObject(t, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: probeWriterRole},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: probeWriterRole},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: adminTestUser}},
	}, "ClusterRoleBinding "+probeWriterRole)
	err = settle(func() (bool, error) {
		err := patch("bound")
		return !apierrors.IsForbidden(err), err
	})
	probeResult(t, "rbac-bound", err == nil && nsLabel(t, ns) == "bound", fmt.Sprintf("want the patch to succeed, got %v", err))

	// (1c) RBAC(user) ∩ role: the user may now list namespaces, the role
	// scope may not.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	_, err = user.CoreV1().Namespaces().List(ctx, metav1.ListOptions{Limit: 1})
	cancel()
	probeResult(t, "scope-narrows", apierrors.IsForbidden(err), fmt.Sprintf("want list namespaces Forbidden, got %v", err))

	// (2) The token's scopes reach admission: a policy that matches only the
	// test namespace denies gpu-admin's patch, saying whether it saw the
	// scope.
	scoped := "'" + scopesExtraKey + "' in request.userInfo.extra && request.userInfo.extra['" + scopesExtraKey +
		"'].exists(s, s.startsWith('role:" + labelerRole + ":'))"
	fail := admissionregistrationv1.Ignore
	createProbeObject(t, &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: probePolicy},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
						Rule: admissionregistrationv1.Rule{
							APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"},
						},
					},
				}},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{Name: "probe-namespace", Expression: "object.metadata.name == '" + ns + "'"},
				{Name: "probe-user", Expression: "request.userInfo.username == '" + adminTestUser + "'"},
			},
			Validations: []admissionregistrationv1.Validation{
				{Expression: "!(" + scoped + ")", Message: scopeReachedMsg},
				{Expression: scoped, Message: scopeMissingMsg},
			},
		},
	}, "ValidatingAdmissionPolicy "+probePolicy)
	createProbeObject(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: probePolicy},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        probePolicy,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}, "ValidatingAdmissionPolicyBinding "+probePolicy)
	err = settle(func() (bool, error) {
		err := patch("admission")
		denied := err != nil && (strings.Contains(err.Error(), scopeReachedMsg) || strings.Contains(err.Error(), scopeMissingMsg))
		return denied, err
	})
	probeResult(t, "scope-admission", err != nil && strings.Contains(err.Error(), scopeReachedMsg),
		fmt.Sprintf("want the denial %q, got %v", scopeReachedMsg, err))
}

// probeResult logs one PASS line, or fails the test with one FAIL line.
func probeResult(t *testing.T, check string, ok bool, detail string) {
	t.Helper()
	if ok {
		t.Logf("PROBE %s PASS", check)
		return
	}
	t.Errorf("PROBE %s FAIL: %s", check, detail)
}

// settle retries try every 2 s until it reports done or the settle time
// (RBAC and policy propagation) runs out, and returns its last error.
func settle(try func() (bool, error)) error {
	deadline := time.Now().Add(probeSettle)
	for {
		done, err := try()
		if done || time.Now().After(deadline) {
			return err
		}
		time.Sleep(2 * time.Second)
	}
}

// createProbeObject creates obj and deletes it when the test ends. An object
// that exists already is not the probe's, so the probe stops rather than
// adopt or delete it.
func createProbeObject(t *testing.T, obj client.Object, what string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := k8sClient.Create(ctx, obj); err != nil {
		if apierrors.IsAlreadyExists(err) {
			t.Fatalf("%s exists already: the probe deletes only what it created, so it stops here", what)
		}
		t.Fatalf("create %s: %v", what, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete %s: %v", what, err)
		}
	})
}

func deleteProbeGrant(t *testing.T, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	grant := &unstructured.Unstructured{}
	grant.SetGroupVersionKind(schema.GroupVersionKind{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthClientAuthorization"})
	grant.SetName(name)
	if err := k8sClient.Delete(ctx, grant); err != nil && !apierrors.IsNotFound(err) {
		t.Errorf("delete the probe's grant %s: %v", name, err)
	}
}

// tokenScopes reads the scopes of a token's OAuthAccessToken object.
func tokenScopes(t *testing.T, token string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tok := &unstructured.Unstructured{}
	tok.SetGroupVersionKind(schema.GroupVersionKind{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthAccessToken"})
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: tokenObjectName(token)}, tok); err != nil {
		t.Fatalf("read the probe token's object: %s", apierrors.ReasonForError(err))
	}
	scopes, _, _ := unstructured.NestedStringSlice(tok.Object, "scopes")
	return scopes
}

// userClientset talks to the API server with the token only: the anonymous
// copy of the kubeconfig keeps the server and its CA and drops every
// credential of the cluster administrator.
func userClientset(t *testing.T, token string) kubernetes.Interface {
	t.Helper()
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	base, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}
	cfg := rest.AnonymousClientConfig(base)
	cfg.BearerToken = token
	cfg.Timeout = 30 * time.Second
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("build the token's client: %v", err)
	}
	return cs
}

func nsLabel(t *testing.T, name string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var ns corev1.Namespace
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &ns); err != nil {
		t.Fatalf("read namespace %s: %v", name, err)
	}
	return ns.Labels[probeLabel]
}
