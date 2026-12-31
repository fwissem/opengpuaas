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
)

// TestInstallPrint runs scripts/install.sh --print, with the bash and oc of
// E2E_BASH and E2E_OC, on the example overlay (deploy/overlays/example): it
// exits 0, shows the preflight and every step's commands for the overlay's
// namespace and objects, and prints no secret: the two Secrets and the
// OAuthClient's secret appear only as shell variables, never as values.
// --print changes nothing on the cluster.
func TestInstallPrint(t *testing.T) {
	const why = "scripts/install.sh --print runs through bash and renders the overlay with oc"
	bash := toolPath(t, bashEnv, "bash", why)
	oc := toolPath(t, ocEnv, "oc", why)
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	const overlay = "deploy/overlays/example"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, "scripts/install.sh", "--print", "--admin-user", "gpu-admin", overlay)
	cmd.Dir = root
	// The script runs the oc of its PATH: put the chosen one first.
	cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(oc)+string(os.PathListSeparator)+os.Getenv("PATH"))
	b, err := cmd.CombinedOutput()
	out := strings.ReplaceAll(string(b), "\r\n", "\n")
	if err != nil {
		t.Fatalf("install.sh --print: %v:\n%s", err, out)
	}
	for _, w := range []string{
		"+ scripts/preflight.sh --skip-pull-check " + overlay,
		"== 1. Apply the overlay",
		"customresourcedefinition/gpureservations.opengpuaas.io",
		"+ oc kustomize " + overlay + " | oc apply -f -",
		"+ oc label namespace opengpuaas openshift.io/cluster-monitoring=true --overwrite",
		"== 2. Portal administrators",
		"grant-admin.sh --user gpu-admin",
		"== 3. Create the two Secrets",
		"+ oc -n opengpuaas create secret generic opengpuaas-portal-session --from-file=session_secret=\"$secretfile\"",
		"+ oc -n opengpuaas create secret generic opengpuaas-portal-oauth-client --from-file=client_secret=\"$secretfile\"",
		"== 4. Point the OAuthClient at the Route",
		"+ oc patch oauthclient opengpuaas --type=merge --patch-file=\"$patch\"",
		"== 5. Tell the portal its public URL",
		"== 6. Serving certificates",
		"+ oc -n opengpuaas rollout status deployment/opengpuaas-controller",
		"+ oc -n opengpuaas rollout status deployment/opengpuaas-portal",
		"== 8. The controller's right to read the GPU plugin's DaemonSet",
		"grant-rights.sh opengpuaas",
		"== 9. Done",
	} {
		if !strings.Contains(out, w) {
			t.Errorf("no %q in the output:\n%s", w, out)
		}
	}
	// --print runs neither the preflight nor anything that writes.
	if strings.Contains(out, "Result:") {
		t.Errorf("--print ran the preflight:\n%s", out)
	}
	// No secret value: each secret is only named through its variable.
	for _, line := range strings.Split(out, "\n") {
		secretLine := strings.Contains(line, "_secret=") || strings.Contains(line, `"secret":`)
		if secretLine && !strings.Contains(line, `"$secretfile"`) && !strings.Contains(line, `"$secret"`) {
			t.Errorf("a line may print a secret value: %s", line)
		}
		if strings.Contains(line, "sha256~") {
			t.Errorf("a line prints a login token: %s", line)
		}
	}
}
