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
// and whether it failed. It fails the test when bash or oc is missing.
func namespaceWritersCheck(ctx context.Context, t *testing.T) (string, bool) {
	t.Helper()
	return preflightRun(ctx, t, true, "--check", "namespace-writers")
}

// preflightRun runs scripts/preflight.sh with args, as namespaceWritersCheck
// says. needsOC is false for a run that reads nothing from the cluster (a
// dump): then only bash is needed.
func preflightRun(ctx context.Context, t *testing.T, needsOC bool, args ...string) (string, bool) {
	t.Helper()
	bash := toolPath(t, bashEnv, "bash", "the preflight runs through bash")
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	// The script runs the oc of its PATH: put the chosen one first.
	cmd := exec.CommandContext(ctx, bash, append([]string{filepath.ToSlash(script)}, args...)...)
	cmd.Env = os.Environ()
	if needsOC {
		oc := toolPath(t, ocEnv, "oc", "the preflight asks the cluster")
		cmd.Env = append(cmd.Env, "PATH="+filepath.ToSlash(filepath.Dir(oc))+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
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

// sharingDump is the dump check 17 reads (see check_sharing in
// scripts/preflight.sh): one pool class, with a device configuration when
// config is set, and one device of its driver with the given
// allowMultipleAllocations (empty: the field is absent).
func sharingDump(config bool, allow string) string {
	d := "@@pools gpu-a.example.com\n@@drivers gpu-a.example.com\n@@class gpu-a.example.com\n"
	if config {
		d += "@@config\n"
	}
	return d + "@@slices\n@@slice gpu-a.example.com node-a 1\n@@dev gpu-0-full " + allow + "\n"
}

// TestPreflightFailsOnSharedClass proves check 17 on a dump. A temporary
// DeviceClass with a configuration for a listed pool cannot be created on the
// live cluster without breaking the pool, and a device that allows multiple
// allocations is the driver's to publish, so the check runs on dumps through
// --check sharing --dump, which needs bash only (nothing is read from the
// cluster): a class with a configuration and a shared device
// each FAIL and name what they found; a clean dump, and one whose field is
// explicitly false, PASS.
func TestPreflightFailsOnSharedClass(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for _, c := range []struct {
		name   string
		dump   string
		failed bool
		want   string
	}{
		{"a class with a configuration", sharingDump(true, ""), true, "DeviceClasses with a device configuration: gpu-a.example.com"},
		{"a device that allows multiple allocations", sharingDump(false, "true"), true, "the driver gpu-a.example.com publishes 1 device that allows multiple allocations"},
		{"a clean cluster", sharingDump(false, ""), false, "PASS  pool sharing"},
		{"the field set to false", sharingDump(false, "false"), false, "PASS  pool sharing"},
	} {
		t.Run(c.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "dump.txt")
			if err := os.WriteFile(file, []byte(c.dump), 0o600); err != nil {
				t.Fatal(err)
			}
			out, failed := preflightRun(ctx, t, false, "--check", "sharing", "--dump", filepath.ToSlash(file))
			if failed != c.failed || !strings.Contains(out, c.want) {
				t.Errorf("failed %v, want %v, and %q in:\n%s", failed, c.failed, c.want, out)
			}
			if c.failed && !strings.Contains(out, "FAIL  pool sharing") {
				t.Errorf("no FAIL line for pool sharing:\n%s", out)
			}
		})
	}
}
