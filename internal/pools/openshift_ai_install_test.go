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
	optionRight   = "ClusterRoleBinding/opengpuaas-controller-openshift-ai"
)

// optionStub is a cluster that holds $STUB_LIVE of the option, where the
// deletion of $STUB_FAIL fails and the helper's rollout ends with
// $STUB_ROLLOUT; the service CA's certificate is there as $STUB_CA says; the
// Route is admitted. What is applied is recorded, with a mark at the helper's
// rollout and at the certificate. Once the profiles are switched off, the
// reservations name theirs for $STUB_OFFERED more questions.
const optionStub = `case "$*" in
*" patch configmap opengpuaas-policy-params "*'"openShiftAIProfiles":"false"'*) [ "$STUB_FAIL" = switch ] && exit 1; echo off > "$STUB_DIR/off" ;;
"get gpureservations.opengpuaas.io -A -o go-template="*openshiftAIProfile*)
  [ -f "$STUB_DIR/off" ] || { echo gpur-a; exit 0; }
  [ "$STUB_FAIL" = reservations ] && exit 1
  echo x >> "$STUB_DIR/asked"
  [ "$(wc -l < "$STUB_DIR/asked")" -gt "${STUB_OFFERED:-0}" ] || printf 'gpur-a\ngpur-b\n' ;;
"get customresourcedefinition "*) echo 'Error from server (NotFound): not found' >&2; exit 1 ;;
*" get servicemonitors.monitoring.coreos.com "*"--field-selector metadata.name=opengpuaas-openshift-ai "*)
  case "${STUB_MONITOR:-}" in
  "") echo "error: the server doesn't have a resource type \"servicemonitors\"" >&2; exit 1 ;;
  unreadable) echo 'Error from server (Forbidden): servicemonitors.monitoring.coreos.com is forbidden' >&2; exit 1 ;;
  *) printf '%s\n' "$STUB_MONITOR" ;;
  esac ;;
*" get "*"-o go-template="*"part-of"*) printf '%s' "$STUB_LIVE" ;;
*" delete $STUB_FAIL "*) echo 'Error from server (InternalError)' >&2; exit 1 ;;
"apply -f -") { echo "=== apply"; cat; } >> "$STUB_DIR/applied" ;;
"get validatingadmissionpolicy "*) echo '1|1|{}' ;;
*" rollout status deployment/opengpuaas-openshift-ai "*) echo "=== rollout" >> "$STUB_DIR/applied"; exit "${STUB_ROLLOUT:-0}" ;;
"get mutatingwebhookconfiguration opengpuaas-openshift-ai -o jsonpath="*caBundle*)
  echo x >> "$STUB_DIR/ca"
  case "$STUB_CA" in
  never) ;;
  unreadable) echo 'Error from server (InternalError)' >&2; exit 1 ;;
  late) [ "$(wc -l < "$STUB_DIR/ca")" -ge 3 ] && { echo "=== certificate" >> "$STUB_DIR/applied"; printf 'Y2E='; } ;;
  *) echo "=== certificate" >> "$STUB_DIR/applied"; printf 'Y2E=' ;;
  esac ;;
*" get secret "*".data.client_secret"*) printf 'bm90LWEtc2VjcmV0' ;; # not-a-secret
*" get route opengpuaas -o jsonpath={.spec.host}") printf 'gpu.apps.example.com' ;;
*" get route opengpuaas -o jsonpath="*routerName*) printf 'default|gpu.apps.example.com|True|\n' ;;
esac
exit 0
`

// liveOption is a line of the scripts' question about an object: its labels
// and the namespaces it serves, one for each webhook or subject.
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
	installed := ours(optionPolicy, "") + ours(optionGrant, "opengpuaas") + ours(optionRight, "opengpuaas") + ours(optionBinding, "") + ours(optionHook, "opengpuaas")
	all := []string{optionHook, optionGrant, optionRight, optionBinding, optionPolicy}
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
		"another namespace's": {exampleOverlay(t), strings.ReplaceAll(installed, "|opengpuaas\n", "|gpu-x\n"), "none", nil, false, "serves the namespace gpu-x"},
		// Left in place they would call a service that goes with the
		// namespace: nothing is removed at all.
		"the operator's": {exampleOverlay(t), strings.ReplaceAll(installed, "<no value>", "opengpuaas-operator"), "none", nil, true, "installed by the operator"},
		"serves this namespace without our labels": {
			exampleOverlay(t), ours(optionPolicy, "") + ours(optionGrant, "opengpuaas") + liveOption(optionHook, "", "", "", "opengpuaas"),
			"none", nil, true, "without the product's labels",
		},
		"its second webhook serves this namespace": {
			exampleOverlay(t), ours(optionPolicy, "") + liveOption(optionHook, "", "", "", "other opengpuaas "), "none", nil, true, optionHook + " (other opengpuaas)",
		},
		// The option is another install's, and somebody's webhook calls us.
		"another namespace's, and a webhook on this one": {
			exampleOverlay(t), ours(optionGrant, "gpu-x") + liveOption(optionHook, "", "", "", "opengpuaas"), "none", nil, true, optionHook + " (opengpuaas)",
		},
		// The labels say whose product it is, not whose install: neither
		// namespace may lose what the other's objects depend on.
		"labelled, for two namespaces": {
			exampleOverlay(t), ours(optionGrant, "opengpuaas") + ours(optionHook, "opengpuaas gpu-x "), "none", nil, true, optionHook + " (opengpuaas gpu-x)",
		},
		"labelled, a binding for two namespaces": {
			exampleOverlay(t), ours(optionGrant, "gpu-x opengpuaas ") + ours(optionHook, "opengpuaas "), "none", nil, true, optionGrant + " (gpu-x opengpuaas)",
		},
		"labelled, one for each namespace": {
			exampleOverlay(t), ours(optionGrant, "gpu-x ") + ours(optionHook, "opengpuaas "), "none", nil, true, optionGrant + " (gpu-x)",
		},
		// Two webhooks, or two subjects, of this namespace are not another's.
		"labelled, this namespace twice": {
			exampleOverlay(t), ours(optionPolicy, "") + ours(optionGrant, "opengpuaas opengpuaas ") + ours(optionBinding, "") + ours(optionHook, "opengpuaas opengpuaas "),
			"none", []string{optionHook, optionGrant, optionBinding, optionPolicy}, false, "",
		},
		"not labelled, this namespace twice": {
			exampleOverlay(t), ours(optionPolicy, "") + liveOption(optionHook, "", "", "", "opengpuaas opengpuaas "), "none", nil, true, "without the product's labels",
		},
		"another namespace, twice": {exampleOverlay(t), ours(optionGrant, "gpu-x gpu-x ") + ours(optionHook, "gpu-x gpu-x "), "none", nil, false, "serves the namespace gpu-x,"},
		// What names no namespace may be a call to this one: nobody can tell.
		"labelled, a URL beside this namespace": {
			exampleOverlay(t), ours(optionGrant, "opengpuaas") + ours(optionHook, "opengpuaas (url) "), "none", nil, true, optionHook + " (opengpuaas (url))",
		},
		"labelled, a URL alone": {exampleOverlay(t), ours(optionPolicy, "") + ours(optionHook, "(url) "), "none", nil, true, "cannot be told"},
		"not labelled, a URL": {
			exampleOverlay(t), ours(optionPolicy, "") + liveOption(optionHook, "", "", "", "(url) "), "none", nil, true, "cannot be told",
		},
		"labelled, a service without a namespace": {exampleOverlay(t), ours(optionHook, "(no-namespace) "), "none", nil, true, "cannot be told"},
		"labelled, a binding for a group too": {
			exampleOverlay(t), ours(optionGrant, "opengpuaas (Group) ") + ours(optionHook, "opengpuaas"), "none", nil, true, optionGrant + " (opengpuaas (Group))",
		},
		"the webhook does not go": {exampleOverlay(t), installed, optionHook, []string{optionHook}, true, "was not touched"},
		"a binding does not go":   {exampleOverlay(t), installed, optionBinding, []string{optionHook, optionGrant, optionRight, optionBinding}, true, "was not touched"},
		// A profile still offered starts workloads without a GPU once the
		// helper is gone: nothing is removed before the last is disabled.
		"profiles for a while":    {exampleOverlay(t), installed, "none", all, false, ""},
		"profiles for good":       {exampleOverlay(t), installed, "none", nil, true, "2 hardware profile(s) of reservations are still offered"},
		"the switch is refused":   {exampleOverlay(t), installed, "switch", nil, true, "could not switch the hardware profiles off"},
		"the reservations unread": {exampleOverlay(t), installed, "reservations", nil, true, "could not read the reservations"},
		"no right, no profile": {exampleOverlay(t), strings.Replace(installed, ours(optionRight, "opengpuaas"), "", 1), "switch",
			[]string{optionHook, optionGrant, optionBinding, optionPolicy}, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("STUB_OFFERED", map[string]string{"profiles for a while": "3", "profiles for good": "1000"}[name])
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
			// A failed removal ends the uninstall there: the namespace, the
			// roles and the CRDs are what the objects left depend on.
			if n := len(deletions(log)) - len(got); (n == 0) != c.failed {
				t.Errorf("%d other deletions, failed %v: %v", n, c.failed, deletions(log))
			}
		})
	}

	// The monitoring object, asked for by its name: ours goes, somebody
	// else's stays, and an answer that is an error stops before anything goes.
	const monitor = "ServiceMonitor/opengpuaas-openshift-ai"
	for name, c := range map[string]struct {
		live   string
		want   []string
		failed bool
		says   string
	}{
		"ours":            {strings.TrimSpace(ours(monitor, "")), append(slices.Clone(all), monitor), false, ""},
		"somebody else's": {strings.TrimSpace(liveOption(monitor, "", "", "", "")), all, false, monitor + " has a name"},
		"unreadable":      {"unreadable", nil, true, "is forbidden"},
	} {
		t.Setenv("STUB_LIVE", installed)
		t.Setenv("STUB_FAIL", "none")
		t.Setenv("STUB_MONITOR", c.live)
		out, failed, log := runScript(t, "uninstall.sh", optionStub, "--yes", testOverlay(t, "openshift-ai"))
		got := slices.DeleteFunc(deletions(log), func(o string) bool {
			return !slices.ContainsFunc(list, func(l string) bool { return strings.EqualFold(l, o) })
		})
		if failed != c.failed || !strings.Contains(out, c.says) || !slices.Equal(got, c.want) {
			t.Errorf("monitoring object %s: failed %v, deleted %v, want %v and %q:\n%s", name, failed, got, c.want, c.says, out)
		}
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
	// What the removal would stop on is said before the first write: stopped
	// there, the install would be half done.
	for name, live := range map[string]string{
		"the operator's":         liveOption(optionHook, "opengpuaas", "openshift-ai", "opengpuaas-operator", "opengpuaas"),
		"serves this, no labels": liveOption(optionHook, "", "", "", "opengpuaas"),
	} {
		t.Setenv("STUB_LIVE", live)
		if r := runInstall(t, optionStub, "--no-preflight", exampleOverlay(t)); r.code == 0 || len(r.applies) > 0 || len(deletions(r.log)) > 0 || !strings.Contains(r.stderr, optionHook) {
			t.Errorf("off, %s: exit %d, applied %v\n%s", name, r.code, r.applies, r.stderr)
		}
	}

	t.Setenv("STUB_LIVE", "")
	for name, c := range map[string]struct {
		rollout, ca string
		late        int // what is applied after the rollout: the webhook, the bindings, the controller's right
	}{
		"the helper starts":           {"0", "now", 3},
		"it does not":                 {"1", "now", 0},
		"the certificate is late":     {"0", "late", 3},
		"no certificate":              {"0", "never", 1},
		"the certificate is not read": {"0", "unreadable", 1},
	} {
		t.Setenv("STUB_ROLLOUT", c.rollout)
		t.Setenv("STUB_CA", c.ca)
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
		if has(early, optionHook) || has(early, optionBinding) || has(early, optionRight) || !has(early, optionPolicy) || !has(early, "Deployment/opengpuaas-openshift-ai") {
			t.Errorf("%s: applied before the rollout: %v", name, early)
		}
		if len(late) != c.late || (r.code == 0) != (c.late == 3) {
			t.Errorf("%s: applied after the rollout %v, exit %d, want %d\n%s", name, late, r.code, c.late, r.stderr)
			continue
		}
		if c.late > 0 && !slices.Equal(late[0], []string{optionHook}) {
			t.Errorf("%s: %v applied first, want the webhook", name, late[0])
		}
		if c.late == 3 {
			_, last, certified := strings.Cut(after, "=== certificate\n")
			if bound := parseApplies(last); !certified || len(bound) != 2 || len(bound[0]) != 4 || !slices.Contains(bound[0], optionBinding) || !slices.Equal(bound[1], []string{optionRight}) {
				t.Errorf("%s: applied once the certificate is there: %v, want the four bindings, then the controller's right", name, bound)
			}
		}
		if c.late == 1 && !strings.Contains(r.stderr, "are not bound") {
			t.Errorf("%s: does not say that the policies are not bound:\n%s", name, r.stderr)
		}
	}

	r := runInstall(t, optionStub, "--no-preflight", testOverlay(t, "openshift-ai-partial"))
	if r.code == 0 || len(r.applies) > 0 || !strings.Contains(r.stderr, optionHook) {
		t.Errorf("a part of the option: exit %d, applied %v\n%s", r.code, r.applies, r.stderr)
	}

	// oc apply would take an object of the same name over: refused, also
	// without the preflight, before anything is written.
	for name, live := range map[string]string{
		"somebody else's policy": liveOption(optionPolicy, "", "", "", ""),
		"the operator's option":  liveOption(optionHook, "opengpuaas", "openshift-ai", "opengpuaas-operator", "opengpuaas"),
		"another namespace's":    liveOption(optionHook, "opengpuaas", "openshift-ai", "", "gpu-y"),
		"another's and ours":     liveOption(optionHook, "opengpuaas", "openshift-ai", "", "opengpuaas gpu-y "),
	} {
		t.Setenv("STUB_LIVE", live)
		if r := runInstall(t, optionStub, "--no-preflight", testOverlay(t, "openshift-ai")); r.code == 0 || len(r.applies) > 0 || !strings.Contains(r.stderr, "are taken") {
			t.Errorf("%s: exit %d, applied %v\n%s", name, r.code, r.applies, r.stderr)
		}
	}
	t.Setenv("STUB_LIVE", "")
	for monitor, says := range map[string]string{
		strings.TrimSpace(liveOption("ServiceMonitor/opengpuaas-openshift-ai", "", "", "", "")): "are taken", "unreadable": "is forbidden",
	} {
		t.Setenv("STUB_MONITOR", monitor)
		if r := runInstall(t, optionStub, "--no-preflight", testOverlay(t, "openshift-ai")); r.code == 0 || len(r.applies) > 0 || !strings.Contains(r.stderr, says) {
			t.Errorf("the monitoring object %q: exit %d, applied %v\n%s", monitor, r.code, r.applies, r.stderr)
		}
	}
}
