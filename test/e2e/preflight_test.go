//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// namespaceWritersCheck runs check 16 of scripts/preflight.sh alone, through
// bash with the oc of E2E_OC (see grantAdminScript), and returns its output
// and whether it failed. It skips the test when bash or oc is missing.
func namespaceWritersCheck(ctx context.Context, t *testing.T) (string, bool) {
	t.Helper()
	const why = "the preflight needs both"
	bash, oc := toolPath(t, bashEnv, "bash", why), toolPath(t, ocEnv, "oc", why)
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	// The script runs the oc of its PATH: put the chosen one first.
	cmd := exec.CommandContext(ctx, bash, filepath.ToSlash(script), "--check", "namespace-writers")
	cmd.Env = append(os.Environ(), "PATH="+filepath.ToSlash(filepath.Dir(oc))+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	return string(out), err != nil
}

// namesLabeler reports whether the check's output blames e2e-labeler.
func namesLabeler(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "FAIL") && strings.Contains(line, "user e2e-labeler") {
			return true
		}
	}
	return false
}

// TestPreflightFailsOnNamespaceWriter binds a ClusterRole that can patch
// namespaces to the user e2e-labeler: check 16 must FAIL and name that user,
// and must stop naming it once the binding is gone.
func TestPreflightFailsOnNamespaceWriter(t *testing.T) {
	const name = "opengpuaas-e2e-namespace-labeler"
	role := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"patch"}}},
	}
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: "e2e-labeler"}},
	}
	remove := func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for _, o := range []client.Object{binding, role} {
			if err := k8sClient.Delete(ctx, o); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete %T %s: %v", o, name, err)
			}
		}
	}
	t.Cleanup(remove)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, o := range []client.Object{role, binding} {
		if err := k8sClient.Create(ctx, o); err != nil {
			t.Fatalf("create %T %s: %v", o, name, err)
		}
	}

	poll(t, time.Minute, "check 16 names e2e-labeler", func(ctx context.Context) (bool, string) {
		out, failed := namespaceWritersCheck(ctx, t)
		return failed && namesLabeler(out), out
	})

	remove()
	// A clean cluster passes: the portal no longer patches namespaces, the
	// operator's own ServiceAccount is ignored by rule, and the installer's
	// leftovers of the development environment are acknowledged through
	// PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS, which the script inherits from
	// this process's environment.
	poll(t, time.Minute, "check 16 passes and names no subject", func(ctx context.Context) (bool, string) {
		out, failed := namespaceWritersCheck(ctx, t)
		return !failed && !strings.Contains(out, "FAIL") && strings.Contains(out, "PASS  namespace labels: only cluster administrators"), out
	})
}
