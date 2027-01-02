//go:build e2e

package e2e

import (
	"context"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestPortalHasNoNamespaceWrite proves the portal's ServiceAccount holds no
// right to write a namespace: a SubjectAccessReview for every write verb on
// namespaces, namespaces/status and namespaces/finalize is denied, and an
// impersonated dry-run patch gets an RBAC refusal (no admission policy
// of ours is involved).
func TestPortalHasNoNamespaceWrite(t *testing.T) {
	t.Parallel()
	portalSA := policyParameters(t)["portalServiceAccount"]
	if portalSA == "" {
		t.Fatal("the policy parameters name no portalServiceAccount")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Positive control: the portal still reads namespaces.
	review := func(verb, subresource, namespace string) *authorizationv1.SubjectAccessReview {
		t.Helper()
		// The groups the ServiceAccount really carries, so a group binding counts.
		sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   portalSA,
			Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + portalNamespace, "system:authenticated"},
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Verb: verb, Resource: "namespaces", Subresource: subresource, Namespace: namespace,
			},
		}}
		if err := k8sClient.Create(ctx, sar); err != nil {
			t.Fatalf("SubjectAccessReview %s namespaces %s: %v", verb, subresource, err)
		}
		return sar
	}
	if !review("get", "", "").Status.Allowed || !review("list", "", "").Status.Allowed {
		t.Fatal("the portal may not read namespaces; the denials below would prove nothing")
	}
	for _, sub := range []string{"", "status", "finalize"} {
		for _, verb := range []string{"create", "update", "patch", "delete", "deletecollection"} {
			if sub != "" && verb != "update" && verb != "patch" {
				continue
			}
			if sar := review(verb, sub, ""); sar.Status.Allowed {
				t.Errorf("the portal may %s namespaces/%s: %s", verb, sub, sar.Status.Reason)
			}
		}
	}

	// A RoleBinding in the portal's namespace would reach the Namespace object of the same name.
	if sar := review("patch", "", portalNamespace); sar.Status.Allowed {
		t.Errorf("the portal may patch namespace %s: %s", portalNamespace, sar.Status.Reason)
	}

	ns := newTestNamespace(t, "e2e-portal-nowrite")
	wantRefusal(t, "as the portal, a dry-run patch of a namespace",
		clientAs(t, portalSA).Patch(ctx, namespaceRef(ns), metadataPatch("labels", teamKey(t), "a-team"), client.DryRunAll),
		refusal{messages: []string{`User "` + portalSA + `" cannot patch resource "namespaces"`}})
}
