package pools

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func testOverlay(t *testing.T, name string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("testdata", "overlays", name))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.ToSlash(p)
}

// optionList is what deploy/components/openshift-ai renders, kind/name in
// lower-case kinds: the one list of the option's objects.
func optionList(t *testing.T) []string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "kubectl", "kustomize", filepath.Join("..", "..", "deploy", "components", "openshift-ai")).Output()
	if err != nil {
		t.Fatalf("kubectl kustomize: %v", err)
	}
	var objs []string
	for _, doc := range strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n---\n") {
		k, n := regexp.MustCompile(`(?m)^kind: (\S+)`).FindStringSubmatch(doc), regexp.MustCompile(`(?m)^  name: (\S+)`).FindStringSubmatch(doc)
		objs = append(objs, strings.ToLower(k[1])+"/"+n[1])
	}
	if len(objs) != 15 {
		t.Fatalf("the component renders %d objects, want 15: %v", len(objs), objs)
	}
	return objs
}

// deletions returns kind/name of every oc delete of the log, in order.
func deletions(log string) []string {
	var out []string
	for line := range strings.SplitSeq(log, "\n") {
		_, args, ok := strings.Cut(line, "delete ")
		if !ok {
			continue
		}
		kind := ""
		for _, f := range strings.Fields(args) {
			switch {
			case strings.HasPrefix(f, "-"):
			case strings.Contains(f, "/"): // kind/name
				out = append(out, f)
			case kind == "":
				kind = f
			default:
				out = append(out, kind+"/"+f)
			}
		}
	}
	return out
}

// TestUninstallRemovesOpenShiftAI: uninstall.sh removes the option's
// cluster-scoped objects, the webhook configuration before anything else,
// also from an overlay that no longer includes the option; the namespaced
// ones go with the namespace.
func TestUninstallRemovesOpenShiftAI(t *testing.T) {
	stub := `case "$*" in
"get customresourcedefinition "*) echo 'Error from server (NotFound): not found' >&2; exit 1 ;;
esac
exit 0
`
	for name, overlay := range map[string]string{"with the option": testOverlay(t, "openshift-ai"), "without it": exampleOverlay(t)} {
		out, failed, log := runScript(t, "uninstall.sh", stub, "--yes", overlay)
		if failed {
			t.Fatalf("%s: uninstall.sh failed:\n%s", name, out)
		}
		got := deletions(log)
		if len(got) == 0 || got[0] != "mutatingwebhookconfiguration/opengpuaas-openshift-ai" {
			t.Errorf("%s: the first deletion is not the webhook configuration: %v", name, got)
		}
		for _, o := range optionList(t) {
			kind, _, _ := strings.Cut(o, "/")
			clusterScoped := kind == "mutatingwebhookconfiguration" || strings.HasPrefix(kind, "validatingadmissionpolicy") || strings.HasPrefix(kind, "clusterrole")
			if clusterScoped && !slices.Contains(got, o) {
				t.Errorf("%s: %s is not deleted", name, o)
			}
		}
		seen := map[string]bool{}
		for _, o := range got {
			if seen[o] {
				t.Errorf("%s: %s is deleted twice", name, o)
			}
			seen[o] = true
		}
	}
}

// TestInstallOpenShiftAI: install.sh with an overlay without the option
// removes every object an earlier install of the option left, the webhook
// first and each binding before its policy (oc apply does not prune); with
// the option it removes none of them, and waits for the helper and its
// certificate as for the other Deployments.
func TestInstallOpenShiftAI(t *testing.T) {
	list := optionList(t)
	out, failed, _ := runScript(t, "install.sh", "exit 1\n", "--print", exampleOverlay(t))
	if failed {
		t.Fatalf("install.sh --print failed:\n%s", out)
	}
	var got []string
	for _, o := range deletions(out) {
		if slices.Contains(list, o) {
			got = append(got, o)
		}
	}
	for _, o := range list {
		if !slices.Contains(got, o) {
			t.Errorf("without the option, install.sh does not delete %s", o)
		}
	}
	if len(got) == 0 || got[0] != "mutatingwebhookconfiguration/opengpuaas-openshift-ai" {
		t.Errorf("the first deletion is not the webhook configuration: %v", got)
	}
	for _, p := range []string{"openshift-ai-workbenches", "openshift-ai-model-servers", "openshift-ai-llm-services"} {
		if b, v := slices.Index(got, "validatingadmissionpolicybinding/"+p), slices.Index(got, "validatingadmissionpolicy/"+p); b > v {
			t.Errorf("the policy %s goes before its binding: %v", p, got)
		}
	}
	const rollout, cert = "rollout status deployment/opengpuaas-openshift-ai", "opengpuaas-openshift-ai-tls"
	if strings.Contains(out, rollout) || strings.Contains(out, cert) {
		t.Errorf("without the option, install.sh waits for the helper:\n%s", out)
	}

	out, failed, _ = runScript(t, "install.sh", "exit 1\n", "--print", testOverlay(t, "openshift-ai"))
	if failed || !strings.Contains(out, rollout) || !strings.Contains(out, cert) {
		t.Errorf("with the option (failed %v): no wait for the helper or its certificate:\n%s", failed, out)
	}
	for _, o := range deletions(out) {
		if slices.Contains(list, o) {
			t.Errorf("with the option, install.sh deletes %s", o)
		}
	}
}

// openShiftAIStub is fullRunStub with OpenShift AI: the kinds it serves
// ($STUB_OA_KINDS) and the version its DataScienceCluster reports.
const openShiftAIStub = `case "$*" in
"api-resources --api-group="*) for k in $STUB_OA_KINDS; do case "$k" in *".${2#--api-group=}") echo "$k" ;; esac; done; exit 0 ;;
"get datascienceclusters.datasciencecluster.opendatahub.io -o jsonpath="*) printf '%s' "$STUB_OA_VERSION"; exit 0 ;;
esac
` + fullRunStub

// TestPreflightOpenShiftAI: an overlay with the option needs OpenShift AI
// 3.5 or later with workbenches or model servers, and must name its own
// namespace and team label in the option's objects; without the option
// nothing is checked.
func TestPreflightOpenShiftAI(t *testing.T) {
	script, _ := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	kustomize, err := exec.LookPath("kubectl")
	if err != nil {
		t.Fatal(err)
	}
	const (
		both    = "notebooks.kubeflow.org inferenceservices.serving.kserve.io"
		found   = "PASS  OpenShift AI option: OpenShift AI 3."
		agrees  = "PASS  OpenShift AI option: its objects name"
		missing = "FAIL  OpenShift AI option: the cluster has no OpenShift AI"
		old     = "FAIL  OpenShift AI option: OpenShift AI "
		unread  = "FAIL  OpenShift AI option: the version of OpenShift AI cannot be read"
		wrong   = "FAIL  OpenShift AI option: the overlay"
	)
	for name, c := range map[string]struct {
		overlay, kinds, version string
		want                    []string
	}{
		"3.6":                    {"openshift-ai", both, "3.6.0", []string{found, agrees}},
		"3.5, workbenches alone": {"openshift-ai", "notebooks.kubeflow.org", "3.5.2", []string{found, agrees}},
		"3.10":                   {"openshift-ai", both, "3.10.0", []string{found, agrees}},
		"4.0":                    {"openshift-ai", both, "4.0.0", []string{"PASS  OpenShift AI option: OpenShift AI 4.0.0"}},
		"3.4":                    {"openshift-ai", both, "3.4.1", []string{old + "3.4.1"}},
		"2.25":                   {"openshift-ai", both, "2.25.0", []string{old + "2.25.0"}},
		"no OpenShift AI":        {"openshift-ai", "", "", []string{missing}},
		"no version":             {"openshift-ai", both, "", []string{unread}},
		"renamed, not replaced":  {"openshift-ai-renamed", both, "3.6.0", []string{wrong, "gpu-x", "example.com/squad"}},
		"without the option":     {"", both, "3.6.0", nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			overlay := exampleOverlay(t)
			if c.overlay != "" {
				overlay = testOverlay(t, c.overlay)
			}
			dir := t.TempDir()
			for name, body := range map[string]string{"oc": openShiftAIStub, "sleep": "exit 0\n"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body), 0o700); err != nil { //nolint:gosec // an executable stub of the test
					t.Fatal(err)
				}
			}
			args := []string{filepath.ToSlash(script), "--check", "openshift-ai", overlay}
			if name == "3.6" { // the full run holds the check too
				args = []string{filepath.ToSlash(script), "--skip-pull-check", overlay}
			}
			cmd := exec.CommandContext(t.Context(), bash, args...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "LC_ALL=C", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"STUB_DIR="+filepath.ToSlash(dir), "STUB_KUSTOMIZE="+filepath.ToSlash(kustomize), "STUB_UNKNOWN=0",
				"PREFLIGHT_MIG_SETTLE_SECONDS=0", "STUB_OA_KINDS="+c.kinds, "STUB_OA_VERSION="+c.version)
			b, _ := cmd.CombinedOutput() // other checks fail against the stub by design
			var lines []string
			for line := range strings.SplitSeq(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
				if strings.Contains(line, "OpenShift AI option") {
					lines = append(lines, line)
				}
			}
			got := strings.Join(lines, "\n")
			if (len(lines) == 0) != (len(c.want) == 0) {
				t.Errorf("lines of the check:\n%s", got)
			}
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("no %q in:\n%s", w, got)
				}
			}
			if slices.ContainsFunc(c.want, func(w string) bool { return strings.HasPrefix(w, "FAIL") }) != strings.Contains(got, "FAIL") {
				t.Errorf("a FAIL too many or missing:\n%s", got)
			}
		})
	}
}
