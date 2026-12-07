package pools

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// tokenPathsStub is fullRunStub with the controller's activity source set to
// prometheus, the routers' "name=namespaceOwnership" lines ($STUB_ROUTERS,
// "FAIL" for a refused read), the API server's audit settings ($STUB_AUDIT,
// "FAIL" for a refused read; a successful read also warns on stderr), the
// Thanos Route and a login token, and who-can answers for the workload
// resources of check 12b.
const tokenPathsStub = `case "$*" in
"kustomize "*) "$STUB_KUSTOMIZE" kustomize "$2" | sed 's/^\( *\)- --pools=\(.*\)$/\1- --pools=\2\n\1- --activity-source=prometheus/'; exit ;;
"whoami -t") echo sha256~installer-token; exit 0 ;;
"-n openshift-ingress-operator get ingresscontrollers "*)
  [ "$STUB_ROUTERS" = FAIL ] && { echo "forbidden" >&2; exit 1; }
  printf "$STUB_ROUTERS"; exit 0 ;;
"-n openshift-monitoring get route thanos-querier "*) echo thanos-querier-openshift-monitoring.apps.example.com; exit 0 ;;
"get namespace nvidia-gpu-operator") exit 0 ;;
"get apiservers.config.openshift.io cluster "*)
  [ "$STUB_AUDIT" = FAIL ] && { echo "forbidden" >&2; exit 1; }
  echo "Warning: a client warning" >&2
  printf "$STUB_AUDIT"; exit 0 ;;
"adm policy who-can patch replicasets.apps -n opengpuaas -o json") echo '{"users": ["ivan"], "groups": []}'; exit 0 ;;
"adm policy who-can update replicasets.apps -n opengpuaas -o json") echo '{"users": ["judy"], "groups": []}'; exit 0 ;;
"adm policy who-can create jobs.batch -n opengpuaas -o json") echo '{"users": ["grace"], "groups": []}'; exit 0 ;;
"adm policy who-can create deploymentconfigs.apps.openshift.io -n opengpuaas -o json") echo '{"users": ["heidi"], "groups": []}'; exit 0 ;;
"adm policy who-can create replicationcontrollers -n opengpuaas -o json")
  echo '{"users": ["system:serviceaccount:opengpuaas:deployer", "system:serviceaccount:opengpuaas:opengpuaas-controller"], "groups": []}'; exit 0 ;;
esac
` + fullRunStub

// TestPreflightTokenPaths runs the whole preflight against tokenPathsStub
// (decision 56):
//   - check 19 sends the login's token through the Thanos Route only when
//     the IngressControllers were listed, at least one, and every one keeps
//     a host to one namespace (O-1);
//   - check 12c warns unless the API server logs request bodies for the
//     application's ServiceAccounts, by the profile or by the first matching
//     customRules entry, a warning on stderr not read as the profile (O-2);
//   - check 12b asks who can create the workload resources that make pods,
//     the deployer's expected right not counted (O-4), and who can change
//     the ReplicaSets, whose template the controller's Deployment fills.
func TestPreflightTokenPaths(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/preflight.sh: %v", err)
	}
	var kustomize string
	for _, name := range []string{"kubectl", "oc"} {
		if p, err := exec.LookPath(name); err == nil {
			kustomize = p
			break
		}
	}
	if kustomize == "" {
		t.Fatal("neither kubectl nor oc on PATH: the overlay cannot be rendered")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	overlay, err := filepath.Abs(filepath.Join("..", "..", "deploy", "overlays", "example"))
	if err != nil {
		t.Fatal(err)
	}
	const (
		notSent    = "WARN  activity source prometheus: the DCGM series were not checked: the token was not sent"
		bodiesWarn = "WARN  audit log: the API server logs no request bodies for the application's ServiceAccounts"
		bodiesPass = "PASS  audit log: the API server logs request bodies for the application's ServiceAccounts"
	)
	for _, c := range []struct {
		name, routers, audit string
		sent                 bool
		want, notWant        []string
	}{
		{
			name: "shared router, default audit", routers: `default=InterNamespaceAllowed\nsharded=\n`, audit: `\n`,
			want:    []string{notSent, bodiesWarn + " (Default, the profile)"},
			notWant: []string{bodiesPass},
		},
		{
			name: "strict routers, bodies logged", routers: `default=Strict\nsharded=\n`, audit: `WriteRequestBodies\n`, sent: true,
			want:    []string{"WARN  activity source prometheus: the Thanos querier holds no DCGM_FI_DEV_FB_USED series", bodiesPass + " (WriteRequestBodies, the profile)"},
			notWant: []string{notSent, bodiesWarn},
		},
		{
			name: "unset ownership, a rule for the namespace", routers: `default=\n`, audit: `Default\nsystem:serviceaccounts:opengpuaas=AllRequestBodies\n`, sent: true,
			want:    []string{bodiesPass + " (AllRequestBodies, customRules group system:serviceaccounts:opengpuaas)"},
			notWant: []string{notSent},
		},
		{
			name: "an earlier rule decides", routers: `default=Strict\n`, audit: `WriteRequestBodies\nsystem:authenticated=None\nsystem:serviceaccounts:opengpuaas=WriteRequestBodies\nother=AllRequestBodies\n`, sent: true,
			want: []string{bodiesWarn + " (None, customRules group system:authenticated)"},
		},
		{
			name: "audit unreadable", routers: `default=Strict\n`, audit: "FAIL", sent: true,
			want: []string{"WARN  audit log: cannot read the API server's audit settings (apiservers.config.openshift.io cluster): forbidden"},
		},
		{name: "shared on the second router only", routers: `default=Strict\nsharded=InterNamespaceAllowed\n`, audit: `\n`, want: []string{notSent}},
		{name: "routers unreadable", routers: "FAIL", audit: `\n`, want: []string{notSent}},
		{name: "no router listed", routers: "", audit: `\n`, want: []string{notSent}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range map[string]string{
				"oc":    tokenPathsStub,
				"sleep": "exit 0\n",
				// The curl of check 19: records what it was sent and answers with no series.
				"curl": "cat > \"$STUB_DIR/curl-stdin\"\necho '{\"status\":\"success\",\"data\":{\"resultType\":\"vector\",\"result\":[]}}'\n",
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body), 0o700); err != nil { //nolint:gosec // an executable stub of the test
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), bash, filepath.ToSlash(script), "--skip-pull-check", filepath.ToSlash(overlay))
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "LC_ALL=C", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"STUB_DIR="+filepath.ToSlash(dir), "STUB_KUSTOMIZE="+filepath.ToSlash(kustomize), "STUB_UNKNOWN=0",
				"PREFLIGHT_MIG_SETTLE_SECONDS=0", "STUB_ROUTERS="+c.routers, "STUB_AUDIT="+c.audit)
			b, _ := cmd.CombinedOutput() // other checks fail against the stub by design
			out := strings.ReplaceAll(string(b), "\r\n", "\n")
			sent, err := os.ReadFile(filepath.Join(dir, "curl-stdin"))
			if c.sent != (err == nil) {
				t.Errorf("curl called: %v, want %v:\n%s", err == nil, c.sent, out)
			}
			if c.sent && !strings.Contains(string(sent), "sha256~installer-token") {
				t.Errorf("curl was not given the login's token on its standard input: %q", sent)
			}
			want := slices.Concat(c.want, []string{
				"user grace (create:jobs.batch, namespace opengpuaas)",
				"user heidi (create:deploymentconfigs.apps.openshift.io, namespace opengpuaas)",
				"serviceaccount opengpuaas/opengpuaas-controller (create:replicationcontrollers, namespace opengpuaas)",
				"user ivan (patch:replicasets.apps, namespace opengpuaas)",
				"user judy (update:replicasets.apps, namespace opengpuaas)",
			})
			for _, w := range want {
				if !strings.Contains(out, w) {
					t.Errorf("no %q in:\n%s", w, out)
				}
			}
			// The deployer's workload creation is expected (decision 56), like its pod creation (decision 52).
			for _, nw := range slices.Concat(c.notWant, []string{"opengpuaas/deployer (create:replicationcontrollers,"}) {
				if strings.Contains(out, nw) {
					t.Errorf("%q in:\n%s", nw, out)
				}
			}
		})
	}
}
