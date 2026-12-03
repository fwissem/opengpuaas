package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/sysns"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The messages of namespace-label-fence (decision 24).
const (
	fenceLabelDenial      = "only the team, organisation and level labels may change with a portal token"
	fenceAnnotationDenial = "only the trail annotation may change with a portal token"
	fenceFieldDenial      = "nothing but labels and the trail may change with a portal token"
	fenceSystemDenial     = "labels are not changed from the portal"
)

// labelerIdentity is a portal administrator's forwarded token: a cluster
// administrator (envtest runs no OpenShift scope authorizer, so RBAC
// allows the patch) whose token carries the labeler role scope, which
// OpenShift puts in the user's extra. Only the fence stands between it and
// any change of a namespace.
var labelerIdentity = rest.ImpersonationConfig{
	UserName: "labeler-admin",
	Groups:   []string{"system:masters"},
	Extra: map[string][]string{
		"scopes.authorization.openshift.io": {"user:info", "user:check-access", "role:opengpuaas-namespace-labeler:*"},
	},
}

// patchNamespace sends a merge patch of namespace name as c.
func patchNamespace(ctx context.Context, c client.Client, name, patch string, opts ...client.PatchOption) error {
	return c.Patch(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, client.RawPatch(types.MergePatchType, []byte(patch)), opts...)
}

// TestPolicyNamespaceLabelFence: a token with the labeler scope may change
// the team, organisation and level labels and the trail annotation of a
// namespace that is not a system namespace, and nothing else; a cluster
// administrator's token without the scope is not matched.
func TestPolicyNamespaceLabelFence(t *testing.T) {
	ctx := testCtx(t)
	ns := newNamespaceWithoutPools(t, true)
	if err := patchNamespace(ctx, adminClient, ns, `{"metadata":{"labels":{"example.com/other":"a"},"annotations":{"example.com/note":"a"}}}`); err != nil {
		t.Fatal(err)
	}
	labeler := clientAs(t, labelerIdentity)
	patch := func(p string) error { return patchNamespace(ctx, labeler, ns, p, client.DryRunAll) }

	// The three keys of deploy/base (organisations are off there: the
	// literal is empty, so the organisation key is not one of them) and the trail.
	wantAllowed(t, "team, level and trail", patch(`{"metadata":{"labels":{"`+teams.DefaultTeamKey+`":"team-b","`+
		teams.DefaultLevelKey+`":"gold"},"annotations":{"opengpuaas.io/trail":"[]"}}}`))
	wantAllowed(t, "level removed", patch(`{"metadata":{"labels":{"`+teams.DefaultLevelKey+`":null}}}`))

	wantDenied(t, "another label changed", patch(`{"metadata":{"labels":{"example.com/other":"b"}}}`), fenceLabelDenial)
	wantDenied(t, "another label added", patch(`{"metadata":{"labels":{"example.com/new":"x"}}}`), fenceLabelDenial)
	wantDenied(t, "another label removed", patch(`{"metadata":{"labels":{"example.com/other":null}}}`), fenceLabelDenial)
	wantDenied(t, "the organisation label, off in base", patch(`{"metadata":{"labels":{"opengpuaas.io/organisation":"x"}}}`), fenceLabelDenial)
	wantDenied(t, "another annotation", patch(`{"metadata":{"annotations":{"example.com/note":"b"}}}`), fenceAnnotationDenial)
	wantDenied(t, "an annotation removed", patch(`{"metadata":{"annotations":{"example.com/note":null}}}`), fenceAnnotationDenial)
	// spec.finalizers are written through namespaces/finalize only (an
	// update of the namespace keeps them), which the scope does not allow.
	wantDenied(t, "a finalizer", patch(`{"metadata":{"finalizers":["example.com/x"]}}`), fenceFieldDenial)
	wantDenied(t, "an owner", patch(`{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"ConfigMap","name":"x","uid":"00000000-0000-0000-0000-000000000001"}]}}`), fenceFieldDenial)

	// System namespaces, even for the three keys.
	if err := adminClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "openshift-fence-" + randomSuffix(t)}}); err != nil {
		t.Fatal(err)
	}
	var list corev1.NamespaceList
	if err := adminClient.List(ctx, &list); err != nil {
		t.Fatal(err)
	}
	system := 0
	for _, n := range list.Items {
		if !sysns.IsSystem(n.Name) {
			continue
		}
		system++
		wantDenied(t, "team label of "+n.Name, patchNamespace(ctx, labeler, n.Name,
			`{"metadata":{"labels":{"`+teams.DefaultTeamKey+`":"team-b"}}}`, client.DryRunAll), fenceSystemDenial)
	}
	if system < 3 {
		t.Errorf("only %d system namespaces checked, want default, kube-* and openshift-*", system)
	}

	// Without the scope the fence does not match: a cluster administrator
	// changes anything, as with oc. envtest's admin is an x509 user with no
	// extra at all (as a break-glass kubeconfig or a legacy ServiceAccount
	// token): the match condition must not fail on it, or failurePolicy Fail
	// would refuse every namespace update in the cluster. A real write, not
	// only a dry run.
	wantAllowed(t, "identity without extra, a label written", patchNamespace(ctx, adminClient, ns,
		`{"metadata":{"labels":{"example.com/no-extra":"x"}}}`))
	noExtra := rest.ImpersonationConfig{UserName: "no-extra-admin", Groups: []string{"system:masters"}}
	wantAllowed(t, "impersonated identity without extra", patchNamespace(ctx, clientAs(t, noExtra), ns,
		`{"metadata":{"labels":{"example.com/no-extra":"y"}}}`))
	wantAllowed(t, "unscoped cluster admin, another label", patchNamespace(ctx, adminClient, ns,
		`{"metadata":{"labels":{"example.com/other":"b"},"annotations":{"example.com/note":"b"}}}`, client.DryRunAll))
	wantAllowed(t, "unscoped cluster admin, kube-system", patchNamespace(ctx, adminClient, "kube-system",
		`{"metadata":{"labels":{"example.com/other":"b"}}}`, client.DryRunAll))
	other := labelerIdentity
	other.Extra = map[string][]string{"scopes.authorization.openshift.io": {"user:full"}}
	wantAllowed(t, "a token with another scope", patchNamespace(ctx, clientAs(t, other), ns,
		`{"metadata":{"labels":{"example.com/other":"b"}}}`, client.DryRunAll))
}
