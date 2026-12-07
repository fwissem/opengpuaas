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

// moreRightsStub is fullRunStub with answers for the rights decision 64 adds.
// Impersonation of users, groups, systemusers and systemgroups is asked of
// the core group and of user.openshift.io by ResourceAccessReviews on oc
// create's standard input, each with every field of the review's Action (a
// missing one is refused, as a client-side schema check would); who-can's
// answer, which resolves the bare names to user.openshift.io, names oauth-only.
const moreRightsStub = `case "$*" in
"create -f - -o json")
  in="$(cat)"
  for f in '"kind":"ResourceAccessReview"' '"verb":"impersonate"' '"namespace":""' '"resourceAPIVersion":""' '"resourceName":""' '"path":""' '"isNonResourceURL":false'; do
    case "$in" in *"$f"*) ;; *) echo "error: missing required field $f" >&2; exit 1 ;; esac
  done
  case "$in" in
    *'"resourceAPIGroup":""'*'"resource":"users"'*) echo '{"users": ["mallory"], "groups": []}' ;;
    *'"resourceAPIGroup":""'*'"resource":"groups"'*) echo '{"users": [], "groups": ["sudoers"]}' ;;
    *'"resourceAPIGroup":"user.openshift.io"'*'"resource":"users"'*) echo '{"users": ["ollie"], "groups": []}' ;;
    *'"resourceAPIGroup":""'*'"resource":"systemusers"'*) echo '{"users": ["sam"], "groups": []}' ;;
    *'"resourceAPIGroup":"user.openshift.io"'*'"resource":"systemgroups"'*) echo '{"users": [], "groups": ["wheel"]}' ;;
    *) echo '{"users": [], "groups": []}' ;;
  esac; exit 0 ;;
"adm policy who-can impersonate users --all-namespaces -o json") echo '{"users": ["oauth-only"], "groups": []}'; exit 0 ;;
"adm policy who-can get pods --subresource=exec -n opengpuaas -o json") echo '{"users": ["oscar"], "groups": []}'; exit 0 ;;
"adm policy who-can get nodes --subresource=proxy --all-namespaces -o json") echo '{"users": ["system:serviceaccount:metrics:scraper"], "groups": []}'; exit 0 ;;
"adm policy who-can bind clusterroles.rbac.authorization.k8s.io -n opengpuaas -o json") echo '{"users": ["peggy"], "groups": []}'; exit 0 ;;
"adm policy who-can escalate roles.rbac.authorization.k8s.io -n opengpuaas -o json") echo '{"users": ["quinn"], "groups": []}'; exit 0 ;;
"adm policy who-can update namespaces --subresource=finalize --all-namespaces -o json") echo '{"users": ["janitor"], "groups": []}'; exit 0 ;;
"adm policy who-can patch namespaces --subresource=status -n team-a -o json") echo '{"users": ["tina"], "groups": []}'; exit 0 ;;
esac
` + fullRunStub

// TestPreflightMoreTokenRights runs the whole preflight against
// moreRightsStub (decision 64):
//   - check 12b asks impersonation of users, groups, systemusers and
//     systemgroups by ResourceAccessReviews of both the core group and
//     user.openshift.io, never through who-can, which picks one by discovery
//     (O-7, review of #177 L1, L2);
//   - it asks get on pods/exec (a WebSocket exec is a get) and nodes/proxy
//     (O-14), and bind and escalate on roles in the namespace, which let a
//     binder grant itself any of the rights checked (O-4);
//   - check 16 asks update and patch on namespaces/status and update on
//     namespaces/finalize, whose strategies keep the labels a write sets
//     (O-9).
func TestPreflightMoreTokenRights(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/preflight.sh: %v", err)
	}
	kustomize, err := exec.LookPath("kubectl")
	if err != nil {
		t.Fatalf("kubectl is needed to render the overlay: %v", err)
	}
	script, _ := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	overlay, _ := filepath.Abs(filepath.Join("..", "..", "deploy", "overlays", "example"))
	dir := t.TempDir()
	for name, body := range map[string]string{"oc": moreRightsStub, "sleep": "exit 0\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body), 0o700); err != nil { //nolint:gosec // an executable stub of the test
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), bash, filepath.ToSlash(script), "--skip-pull-check", filepath.ToSlash(overlay))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"STUB_DIR="+filepath.ToSlash(dir), "STUB_KUSTOMIZE="+filepath.ToSlash(kustomize), "STUB_UNKNOWN=0", "PREFLIGHT_MIG_SETTLE_SECONDS=0")
	b, _ := cmd.CombinedOutput() // other checks fail against the stub by design
	out := strings.ReplaceAll(string(b), "\r\n", "\n")
	for _, w := range []string{
		"user mallory (impersonate:users, cluster-wide)",
		"group sudoers (impersonate:groups, cluster-wide)",
		"user ollie (impersonate:users.user.openshift.io, cluster-wide)",
		"user sam (impersonate:systemusers, cluster-wide)",
		"group wheel (impersonate:systemgroups.user.openshift.io, cluster-wide)",
		"user oscar (get:pods/exec, namespace opengpuaas)",
		"serviceaccount metrics/scraper (get:nodes/proxy, cluster-wide)",
		"user peggy (bind:clusterroles.rbac.authorization.k8s.io, namespace opengpuaas)",
		"user quinn (escalate:roles.rbac.authorization.k8s.io, namespace opengpuaas)",
		"user janitor (update:namespaces/finalize, cluster-wide)",
		"user tina (patch:namespaces/status, namespace team-a)",
	} {
		if !strings.Contains(out, w) {
			t.Errorf("no %q in:\n%s", w, out)
		}
	}
	if strings.Contains(out, "oauth-only") {
		t.Errorf("impersonation was asked through who-can, which resolves users to user.openshift.io:\n%s", out)
	}

	// A refused review: check 12b warns, naming the command that failed (review of #177 N1).
	refused := "case \"$*\" in \"create -f - -o json\") cat >/dev/null; echo 'error: forbidden' >&2; exit 1 ;; esac\n" + fullRunStub
	if err := os.WriteFile(filepath.Join(dir, "oc"), []byte("#!/bin/bash\n"+refused), 0o700); err != nil { //nolint:gosec // an executable stub of the test
		t.Fatal(err)
	}
	cmd = exec.CommandContext(t.Context(), bash, filepath.ToSlash(script), "--skip-pull-check", filepath.ToSlash(overlay))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"STUB_DIR="+filepath.ToSlash(dir), "STUB_KUSTOMIZE="+filepath.ToSlash(kustomize), "STUB_UNKNOWN=0", "PREFLIGHT_MIG_SETTLE_SECONDS=0")
	b, _ = cmd.CombinedOutput()
	out = strings.ReplaceAll(string(b), "\r\n", "\n")
	if w := "WARN  controller token: cannot ask who can obtain the controller's token in namespace opengpuaas (needs a cluster administrator): oc create -f - (ResourceAccessReview, impersonate users): error: forbidden"; !strings.Contains(out, w) {
		t.Errorf("no %q in:\n%s", w, out)
	}
}
