package pools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runScript runs scripts/<name> with args against a stub oc (and a sleep
// that returns at once) whose every call but kustomize is appended to
// $STUB_DIR/log. It returns the output, whether the script failed, and the
// log.
func runScript(t *testing.T, name, stub string, args ...string) (out string, failed bool, log string) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/%s: %v", name, err)
	}
	kustomize, err := exec.LookPath("kubectl")
	if err != nil {
		t.Fatalf("kubectl is needed to render the overlay: %v", err)
	}
	script, _ := filepath.Abs(filepath.Join("..", "..", "scripts", name))
	dir := t.TempDir()
	oc := "case \"$1\" in kustomize) exec \"$STUB_KUSTOMIZE\" kustomize \"$2\" ;; esac\necho \"$*\" >> \"$STUB_DIR/log\"\n" + stub
	for file, body := range map[string]string{"oc": oc, "sleep": "exit 0\n"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte("#!/bin/bash\n"+body), 0o700); err != nil { //nolint:gosec // an executable stub of the test
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), bash, append([]string{filepath.ToSlash(script)}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"STUB_DIR="+filepath.ToSlash(dir), "STUB_KUSTOMIZE="+filepath.ToSlash(kustomize))
	b, err := cmd.CombinedOutput()
	l, _ := os.ReadFile(filepath.Join(dir, "log"))
	return strings.ReplaceAll(string(b), "\r\n", "\n"), err != nil, strings.ReplaceAll(string(l), "\r\n", "\n")
}

func exampleOverlay(t *testing.T) string {
	t.Helper()
	overlay, err := filepath.Abs(filepath.Join("..", "..", "deploy", "overlays", "example"))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.ToSlash(overlay)
}

// TestInstallRunsPreflight: install.sh runs the preflight (without its pull
// check) before step 1 and stops on any FAIL, before writing anything
// (decision 64, audit O-10); --no-preflight skips it, and --print only shows
// it. Against a stub where oc is not logged in, the preflight fails.
func TestInstallRunsPreflight(t *testing.T) {
	const notLoggedIn = "exit 1\n"
	overlay := exampleOverlay(t)

	out, failed, log := runScript(t, "install.sh", notLoggedIn, overlay)
	if !failed || !strings.Contains(out, "FAIL  oc is not logged in") || !strings.Contains(out, "the preflight failed") {
		t.Errorf("install.sh did not stop on the preflight's FAIL (failed %v):\n%s", failed, out)
	}
	if strings.Contains(out, "== 1.") {
		t.Errorf("install.sh started step 1 after a failed preflight:\n%s", out)
	}
	for _, l := range strings.Split(log, "\n") {
		if strings.HasPrefix(l, "apply") || strings.HasPrefix(l, "create") || strings.HasPrefix(l, "label") || strings.HasPrefix(l, "patch") {
			t.Errorf("install.sh wrote to the cluster after a failed preflight: oc %s", l)
		}
	}

	out, _, _ = runScript(t, "install.sh", notLoggedIn, "--no-preflight", overlay)
	if strings.Contains(out, "Result:") || !strings.Contains(out, "== 1.") {
		t.Errorf("with --no-preflight install.sh ran the preflight or did not reach step 1:\n%s", out)
	}

	out, _, _ = runScript(t, "install.sh", notLoggedIn, "--print", overlay)
	if strings.Contains(out, "Result:") || !strings.Contains(out, "preflight.sh --skip-pull-check "+overlay) {
		t.Errorf("with --print install.sh ran the preflight or did not show it:\n%s", out)
	}
}

// TestInstallSkipsPlatformLabel (decision 84): install.sh reads the
// user-workload marker from the rendered overlay. With it, install.sh never
// sets the platform label, removes it and the platform Prometheus' Role and
// RoleBinding (idempotent) and waits for the
// scraper's token by its length only; without it, it labels the namespace
// as before, deletes the scraper's token Secret and ServiceAccount an
// earlier user workload install left (oc apply does not prune) and waits for
// no token.
func TestInstallSkipsPlatformLabel(t *testing.T) {
	const (
		setLabel      = "+ oc label namespace opengpuaas openshift.io/cluster-monitoring=true --overwrite"
		removeLabel   = "+ oc label namespace opengpuaas openshift.io/cluster-monitoring-"
		removeRole    = "+ oc -n opengpuaas delete rolebinding,role prometheus-k8s --ignore-not-found"
		removeScraper = "+ oc -n opengpuaas delete secret/opengpuaas-metrics-scraper-token serviceaccount/opengpuaas-metrics-scraper --ignore-not-found"
		tokenWait     = "opengpuaas-metrics-scraper-token -o jsonpath='{.data.token}' | wc -c"
	)
	uwm, err := filepath.Abs(filepath.Join("testdata", "overlay-user-workload"))
	if err != nil {
		t.Fatal(err)
	}
	out, failed, _ := runScript(t, "install.sh", "exit 1\n", "--print", filepath.ToSlash(uwm))
	if failed || !strings.Contains(out, removeLabel+"\n") || !strings.Contains(out, removeRole+"\n") || strings.Contains(out, "cluster-monitoring=true") ||
		strings.Contains(out, removeScraper) || !strings.Contains(out, tokenWait) {
		t.Errorf("user workload overlay (failed %v): want %q, %q and the token wait %q, and no platform label:\n%s", failed, removeLabel, removeRole, tokenWait, out)
	}
	out, failed, _ = runScript(t, "install.sh", "exit 1\n", "--print", exampleOverlay(t))
	if failed || !strings.Contains(out, setLabel+"\n") || !strings.Contains(out, removeScraper+"\n") || strings.Contains(out, removeLabel) || strings.Contains(out, removeRole) || strings.Contains(out, tokenWait) {
		t.Errorf("example overlay (failed %v): want %q and %q only:\n%s", failed, setLabel, removeScraper, out)
	}
}

// TestOverlaysPointAtInstall: no shipped overlay tells the administrator to
// apply it with oc apply -k, which skips the preflight and install.sh's type
// check of the policies (decision 64, audit R-5/O-16).
func TestOverlaysPointAtInstall(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "deploy", "overlays", "*", "kustomization.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no overlays: %v", err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "oc apply -k") {
			t.Errorf("%s says oc apply -k: name scripts/install.sh instead", f)
		}
	}
}

// TestUninstallRefusesUnknownReservations: uninstall.sh deletes nothing when
// it cannot tell whether GPUReservations remain, a failed list or a failed
// CRD lookup (decision 64, audit O-12): deleting the namespace and the CRD
// under live reservations strands their claims. --force goes on, as it does
// for reservations that exist.
func TestUninstallRefusesUnknownReservations(t *testing.T) {
	overlay := exampleOverlay(t)
	listFails := `case "$*" in
"get customresourcedefinition gpureservations.opengpuaas.io"*) echo customresourcedefinition.apiextensions.k8s.io/gpureservations.opengpuaas.io ;;
"get gpureservations.opengpuaas.io -A -o name") echo 'Error from server (Forbidden): gpureservations.opengpuaas.io is forbidden' >&2; exit 1 ;;
"get customresourcedefinition gpuusagerecords.opengpuaas.io"*) echo 'Error from server (NotFound): customresourcedefinitions.apiextensions.k8s.io "gpuusagerecords.opengpuaas.io" not found' >&2; exit 1 ;;
esac
exit 0
`
	crdFails := `case "$*" in
"get customresourcedefinition gpureservations.opengpuaas.io"*) echo 'Unable to connect to the server: dial tcp: connection refused' >&2; exit 1 ;;
"get customresourcedefinition gpuusagerecords.opengpuaas.io"*) echo 'Error from server (NotFound): customresourcedefinitions.apiextensions.k8s.io "gpuusagerecords.opengpuaas.io" not found' >&2; exit 1 ;;
esac
exit 0
`
	for _, c := range []struct {
		name, stub string
		force      bool
	}{
		{"list fails", listFails, false},
		{"crd lookup fails", crdFails, false},
		{"list fails, force", listFails, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			args := []string{"--yes", overlay}
			if c.force {
				args = append([]string{"--force"}, args...)
			}
			out, failed, log := runScript(t, "uninstall.sh", c.stub, args...)
			deleted := strings.Contains(log, "delete ")
			if c.force {
				if !deleted {
					t.Errorf("with --force uninstall.sh deleted nothing:\n%s", out)
				}
				return
			}
			if !failed || deleted {
				t.Errorf("uninstall.sh went on (failed %v, deleted %v):\n%s\nlog:\n%s", failed, deleted, out, log)
			}
		})
	}
}
