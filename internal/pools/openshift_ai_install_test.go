package pools

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	optionHook    = "MutatingWebhookConfiguration/opengpuaas-openshift-ai"
	optionBinding = "ValidatingAdmissionPolicyBinding/openshift-ai-workbenches"
	optionPolicy  = "ValidatingAdmissionPolicy/openshift-ai-workbenches"
	optionGrant   = "ClusterRoleBinding/opengpuaas-openshift-ai"
)

// optionStub is a cluster that holds $STUB_LIVE of the option, where the
// deletion of $STUB_FAIL fails and the helper's rollout ends with
// $STUB_ROLLOUT; the Route is admitted. What is applied is recorded, with a
// mark at the helper's rollout.
const optionStub = `case "$*" in
"get customresourcedefinition "*) echo 'Error from server (NotFound): not found' >&2; exit 1 ;;
*" get servicemonitors "*) echo 'error: the server does not have a resource type "servicemonitors"' >&2; exit 1 ;;
*" get "*"-o go-template="*"part-of"*) printf '%s' "$STUB_LIVE" ;;
*" delete $STUB_FAIL "*) echo 'Error from server (InternalError)' >&2; exit 1 ;;
"apply -f -") { echo "=== apply"; cat; } >> "$STUB_DIR/applied" ;;
"get validatingadmissionpolicy "*) echo '1|1|{}' ;;
*" rollout status deployment/opengpuaas-openshift-ai "*) echo "=== rollout" >> "$STUB_DIR/applied"; exit "${STUB_ROLLOUT:-0}" ;;
*" get secret "*".data.client_secret"*) printf 'bm90LWEtc2VjcmV0' ;; # not-a-secret
*" get route opengpuaas -o jsonpath={.spec.host}") printf 'gpu.apps.example.com' ;;
*" get route opengpuaas -o jsonpath="*routerName*) printf 'default|gpu.apps.example.com|True|\n' ;;
esac
exit 0
`

// liveOption is a line of the scripts' question about an object: its labels
// and the namespace it serves.
func liveOption(object, partOf, component, manager, ns string) string {
	return strings.Join([]string{object, partOf, component, manager, ns}, "|") + "\n"
}

// TestUninstallRemovesOpenShiftAI: uninstall.sh removes what an install of
// the option in this namespace left, whether or not the overlay still has it:
// the webhook configuration, the bindings, then the rest, each step only
// once the one before is done. A cluster that never had the option,
// somebody else's object of the same name, another namespace's install and
// the operator's lose nothing.
func TestUninstallRemovesOpenShiftAI(t *testing.T) {
	ours := func(o, ns string) string {
		return liveOption(o, "opengpuaas", "openshift-ai", "<no value>", ns)
	}
	installed := ours(optionPolicy, "") + ours(optionGrant, "opengpuaas") + ours(optionBinding, "") + ours(optionHook, "opengpuaas")
	all := []string{optionHook, optionBinding, optionPolicy, optionGrant}
	list := optionList(t)
	for name, c := range map[string]struct {
		overlay, live, fail string
		want                []string
		failed              bool
		says                string
	}{
		"installed":              {exampleOverlay(t), installed, "none", all, false, ""},
		"installed, still in it": {testOverlay(t, "openshift-ai"), installed, "none", all, false, ""},
		"never installed":        {testOverlay(t, "openshift-ai"), "", "none", nil, false, "is not installed"},
		"somebody else's": {
			exampleOverlay(t), liveOption(optionPolicy, "", "", "", "") + liveOption(optionHook, "<no value>", "<no value>", "<no value>", "other"),
			"none", nil, false, "somebody else's",
		},
		"one of them somebody else's": {
			exampleOverlay(t), liveOption(optionPolicy, "", "", "", "") + ours(optionHook, "opengpuaas"),
			"none", []string{optionHook}, false, "somebody else's",
		},
		"another namespace's":     {exampleOverlay(t), strings.ReplaceAll(installed, "|opengpuaas\n", "|gpu-x\n"), "none", nil, false, "serves the namespace gpu-x"},
		"the operator's":          {exampleOverlay(t), strings.ReplaceAll(installed, "<no value>", "opengpuaas-operator"), "none", nil, false, "installed by the operator"},
		"the webhook does not go": {exampleOverlay(t), installed, optionHook, []string{optionHook}, true, "was not touched"},
		"a binding does not go":   {exampleOverlay(t), installed, optionBinding, []string{optionHook, optionBinding}, true, "was not touched"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("STUB_LIVE", c.live)
			t.Setenv("STUB_FAIL", c.fail)
			out, failed, log := runScript(t, "uninstall.sh", optionStub, "--yes", c.overlay)
			if failed != c.failed || !strings.Contains(out, c.says) {
				t.Errorf("failed %v, want %v and %q:\n%s", failed, c.failed, c.says, out)
			}
			var got []string
			for _, o := range deletions(log) {
				if slices.ContainsFunc(list, func(l string) bool { return strings.EqualFold(l, o) }) {
					got = append(got, o)
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("deleted %v, want %v", got, c.want)
			}
		})
	}
}

// TestInstallOpenShiftAI: without the option, install.sh deletes what an
// earlier install of it left (oa_remove, as the uninstall); with it, the
// webhook and then the bindings are applied apart, after the helper's
// rollout, and not at all when that fails; an overlay with a part of the
// option is refused before anything is written.
func TestInstallOpenShiftAI(t *testing.T) {
	t.Setenv("STUB_FAIL", "none")
	for name, live := range map[string]string{
		"never installed": "",
		"installed":       liveOption(optionHook, "opengpuaas", "openshift-ai", "", "opengpuaas"),
	} {
		t.Setenv("STUB_LIVE", live)
		r := runInstall(t, optionStub, "--no-preflight", exampleOverlay(t))
		if deleted := slices.Contains(deletions(r.log), optionHook); deleted != (live != "") {
			t.Errorf("%s: deleted the webhook configuration: %v\n%s", name, deleted, r.log)
		}
		if strings.Contains(r.log, "deployment/opengpuaas-openshift-ai") {
			t.Errorf("%s: waits for the helper without the option", name)
		}
	}

	t.Setenv("STUB_LIVE", "")
	for name, code := range map[string]string{"the helper starts": "0", "it does not": "1"} {
		t.Setenv("STUB_ROLLOUT", code)
		cmd, dir := scriptCmd(t, "install.sh", optionStub, "--no-preflight", testOverlay(t, "openshift-ai"))
		r := runCmd(t, cmd, dir)
		recorded, err := os.ReadFile(filepath.Join(dir, "applied"))
		if err != nil {
			t.Fatal(err)
		}
		before, after, reached := strings.Cut(strings.ReplaceAll(string(recorded), "\r\n", "\n"), "=== rollout\n")
		if !reached {
			t.Fatalf("%s: the helper's rollout was not reached:\n%s\n%s", name, r.stdout, r.stderr)
		}
		has := func(applies [][]string, o string) bool {
			return slices.ContainsFunc(applies, func(a []string) bool { return slices.Contains(a, o) })
		}
		early, late := parseApplies(before), parseApplies(after)
		if has(early, optionHook) || has(early, optionBinding) || !has(early, optionPolicy) || !has(early, "Deployment/opengpuaas-openshift-ai") {
			t.Errorf("%s: applied before the rollout: %v", name, early)
		}
		if code == "1" {
			if len(late) > 0 || r.code == 0 {
				t.Errorf("%s: applied %v, exit %d", name, late, r.code)
			}
			continue
		}
		if len(late) != 2 || !slices.Equal(late[0], []string{optionHook}) || !slices.Contains(late[1], optionBinding) || len(late[1]) != 3 || r.code != 0 {
			t.Errorf("%s: applied after the rollout %v, exit %d, want the webhook, then the three bindings\n%s", name, late, r.code, r.stderr)
		}
	}

	r := runInstall(t, optionStub, "--no-preflight", testOverlay(t, "openshift-ai-partial"))
	if r.code == 0 || len(r.applies) > 0 || !strings.Contains(r.stderr, optionHook) {
		t.Errorf("a part of the option: exit %d, applied %v\n%s", r.code, r.applies, r.stderr)
	}
}
