//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// labelerRoleName is the role scope of the portal's tokens (decision 24),
// bound to nobody.
const labelerRoleName = "opengpuaas-namespace-labeler"

// TestPortalAdminNamespaces walks the Admin Namespaces page (decision 24)
// with the real proxy tokens, which carry the labeler role scope:
//   - alice gets 404 on the page and on a save;
//   - gpu-admin, a portal administrator who may not patch namespaces, gets a
//     403 and the namespace is unchanged, with no event;
//   - bound for the scenario to a role that may patch namespaces, gpu-admin
//     raises the namespace to level gold: the label is set by gpu-admin's own
//     token, with the trail entry and the event in default.
//
// The binding is removed in cleanup. No binding names the labeler role.
func TestPortalAdminNamespaces(t *testing.T) {
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	ns := newTestNamespace(t, "e2e-labels")
	labelTeam(t, ns)
	levelKey, _ := paramValue(t, "levelLabel")
	page := "/admin/teams-namespaces"
	action := "/admin/namespaces/" + ns

	noLabelerBinding(t)

	alice := portalLogin(t, host, tr, oauth, testUser, password)
	if code, _, _, err := portalDo(alice, http.MethodGet, host, page, nil); err != nil || code != http.StatusNotFound {
		t.Errorf("GET %s as %s: %d (%v), want 404", page, testUser, code, err)
	}
	if code, _, _, err := portalPost(alice, host, action, url.Values{"level": {"gold"}}); err != nil || code != http.StatusNotFound {
		t.Errorf("POST %s as %s: %d (%v), want 404", action, testUser, code, err)
	}

	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)
	save := func() (int, string) {
		t.Helper()
		code, _, body, err := portalDo(admin, http.MethodGet, host, page, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("GET %s as %s: %d (%v)", page, adminTestUser, code, err)
		}
		form := pageForm(t, string(body), action)
		form.fields.Set("level", "gold")
		code, _, resp, err := portalPost(admin, host, action, form.fields)
		if err != nil {
			t.Fatalf("POST %s: %v", action, err)
		}
		return code, resp
	}

	// Without patch on namespaces: 403, nothing changes.
	if code, body := save(); code != http.StatusForbidden || !strings.Contains(body, "patch") {
		t.Fatalf("save by a portal administrator who may not patch namespaces: %d %.300s, want 403", code, body)
	}
	if v := namespaceLabels(t, ns)[levelKey]; v != "default" {
		t.Fatalf("after a refused save the level is %q, want default", v)
	}
	if n := labelEvents(t, ns); n != 0 {
		t.Fatalf("%d events after a refused save", n)
	}

	// With it, for the scenario only.
	bindNamespacePatcher(t)
	poll(t, time.Minute, "the save once gpu-admin may patch namespaces", func(context.Context) (bool, string) {
		code, body := save()
		return code == http.StatusSeeOther, http.StatusText(code) + ": " + body
	})
	got := namespaceLabels(t, ns)
	if got[levelKey] != "gold" || got[teamKey(t)] != ns {
		t.Errorf("labels %v, want level gold and the team unchanged", got)
	}
	var obj corev1.Namespace
	if err := k8sClient.Get(opCtx(t), client.ObjectKey{Name: ns}, &obj); err != nil {
		t.Fatal(err)
	}
	if trail := trailOf(t, &obj); len(trail) != 1 || trail[0].By != adminTestUser || !strings.Contains(trail[0].What, "gold") {
		t.Errorf("trail %+v, want one entry by %s", trail, adminTestUser)
	}
	if n := labelEvents(t, ns); n != 1 {
		t.Errorf("%d AdminNamespaceLabelled events for %s, want 1", n, ns)
	}
}

// namespaceLabels reads the labels of ns.
func namespaceLabels(t *testing.T, ns string) map[string]string {
	t.Helper()
	var obj corev1.Namespace
	if err := k8sClient.Get(opCtx(t), client.ObjectKey{Name: ns}, &obj); err != nil {
		t.Fatalf("get namespace %s: %v", ns, err)
	}
	return obj.Labels
}

// labelEvents counts the portal's label events on ns (in default).
func labelEvents(t *testing.T, ns string) int {
	t.Helper()
	var list corev1.EventList
	if err := k8sClient.List(opCtx(t), &list, client.InNamespace(metav1.NamespaceDefault)); err != nil {
		t.Fatalf("list events in default: %v", err)
	}
	n := 0
	for _, e := range list.Items {
		if e.Reason == "AdminNamespaceLabelled" && e.InvolvedObject.Kind == "Namespace" && e.InvolvedObject.Name == ns {
			n++
		}
	}
	return n
}

// bindNamespacePatcher lets gpu-admin get and patch namespaces, as a
// cluster administrator may, until the test ends. The suite has no
// t.Parallel, so preflight's namespace-writer check never sees it.
func bindNamespacePatcher(t *testing.T) {
	t.Helper()
	name := "e2e-namespace-patcher"
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name},
		Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get", "patch"}}}}
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
		Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: adminTestUser}}}
	for _, obj := range []client.Object{role, binding} {
		// A run that was aborted leaves the fixed-name objects: replace them.
		if err := k8sClient.Delete(opCtx(t), obj.DeepCopyObject().(client.Object)); err != nil && !apierrors.IsNotFound(err) {
			t.Fatalf("delete a leftover %s: %v", obj.GetName(), err)
		}
		if err := k8sClient.Create(opCtx(t), obj); err != nil {
			t.Fatalf("create %s: %v", obj.GetName(), err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := k8sClient.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete %s: %v", obj.GetName(), err)
			}
		})
	}
}

// noLabelerBinding fails when any binding names the labeler role: it is a
// scope reference, and bound it would grant its subjects a namespace write.
func noLabelerBinding(t *testing.T) {
	t.Helper()
	var crbs rbacv1.ClusterRoleBindingList
	var rbs rbacv1.RoleBindingList
	if err := k8sClient.List(opCtx(t), &crbs); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.List(opCtx(t), &rbs); err != nil {
		t.Fatal(err)
	}
	for _, b := range crbs.Items {
		if b.RoleRef.Name == labelerRoleName {
			t.Errorf("ClusterRoleBinding %s binds %s", b.Name, labelerRoleName)
		}
	}
	for _, b := range rbs.Items {
		if b.RoleRef.Kind == "ClusterRole" && b.RoleRef.Name == labelerRoleName {
			t.Errorf("RoleBinding %s/%s binds %s", b.Namespace, b.Name, labelerRoleName)
		}
	}
}
