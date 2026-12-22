package pools

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// removalStub runs oa_remove for each cell, a file NAME.live in $1 with what
// the cluster answers, and leaves NAME.deleted and NAME.out, whose last line
// is the exit code.
const removalStub = `set -u
oc() {
  case "$*" in
  "kustomize "*) kubectl kustomize "$2" ;;
  *" get servicemonitors.monitoring.coreos.com "*) grep '^ServiceMonitor/' "$cell.live" || true ;;
  *" patch configmap opengpuaas-policy-params "*) # gone with the namespace
    case "$cell" in *-true) echo 'Error from server (NotFound): configmaps "opengpuaas-policy-params" not found' >&2; return 1 ;; esac ;;
  "patch validatingadmissionpolicy controller-restrictions-profiles "*) ;;
  "-n default create --dry-run=server -f -") echo 'the hardware profiles of reservations are switched off: none may be offered' >&2; return 1 ;;
  "get gpureservations.opengpuaas.io -A "* | "get hardwareprofiles.infrastructure.opendatahub.io -A "*) ;;
  *" get "*) grep -v '^ServiceMonitor/' "$cell.live" || true ;;
  *" delete "*) echo "$4" >> "$cell.deleted" ;;
  *) echo "unexpected: $*" >&2; return 1 ;;
  esac
}
. ../../scripts/openshift-ai.sh
oa_load || exit 1
for live in "$1"/*.live; do
  cell="${live%.live}"
  : > "$cell.deleted"
  (oa_remove gpu-apps) > "$cell.out" 2>&1
  echo "exit $?" >> "$cell.out"
done
`

// TestScriptRemovalCells: the table of TestOptionRemovalCells (package
// operator) for the script: every object that oa_remove can delete, in every
// state of ownership. An uninstall and an install without the option ask the
// same function. With the namespace gone only the cluster-scoped objects
// answer, and the answers are the same: here an administrator is there to
// look at what is held.
func TestScriptRemovalCells(t *testing.T) {
	const (
		remove = "remove" // it goes, with everything
		leave  = "leave"  // it stays, named; the rest goes
		hold   = "hold"   // everything stays, and it is named
	)
	type cell struct {
		name                  string
		partOf, component, by string
		targets, want         string
	}
	const partOf, component = "opengpuaas", "openshift-ai"
	labels := func(name, targets, ours, foreign string) []cell {
		return []cell{
			{"our labels, " + name, partOf, component, "<no value>", targets, ours},
			{"no label, " + name, "", "", "", targets, foreign},
			{"one label, " + name, partOf, "<no value>", "", targets, foreign},
		}
	}
	// alone is what becomes of an unlabelled object that serves another
	// namespace only; a labelled one is another install's beside ours.
	combined := func(alone string) []cell {
		return slices.Concat(
			labels("here", "gpu-apps ", remove, hold),
			labels("here twice", "gpu-apps gpu-apps ", remove, hold),
			labels("elsewhere", "elsewhere ", hold, alone),
			labels("here and elsewhere", "gpu-apps elsewhere ", hold, hold),
			labels("elsewhere and here", "elsewhere gpu-apps ", hold, hold),
			labels("here and unclear", "gpu-apps (unclear) ", hold, hold),
			labels("unclear", "(unclear) ", hold, hold),
			labels("unclear and elsewhere", "(unclear) elsewhere ", hold, hold))
	}
	cells := func(kind string) []cell {
		serves := ""
		var out []cell
		switch kind {
		case "MutatingWebhookConfiguration":
			serves, out = "gpu-apps ", combined(leave)
		case "ClusterRoleBinding": // a subject elsewhere has its rights from our role
			serves, out = "gpu-apps ", slices.Concat(combined(hold),
				labels("here, of another role", "gpu-apps (another-role) ", hold, hold),
				labels("elsewhere, of another role", "elsewhere (another-role) ", hold, leave))
		case "ValidatingAdmissionPolicyBinding":
			out = slices.Concat(labels("of our policy", "", remove, hold), labels("of another policy", "(another-policy) ", hold, leave))
		case "ValidatingAdmissionPolicy", "ClusterRole", "ServiceAccount", "Service", "Deployment", "NetworkPolicy", "ServiceMonitor":
			out = labels("", "", remove, leave)
		default:
			t.Fatalf("no cells for the kind %s: decide whose its objects are", kind)
		}
		return append(out, cell{"the operator's", partOf, component, "opengpuaas-operator", serves, hold})
	}

	yaml, err := exec.CommandContext(t.Context(), "kubectl", "kustomize", filepath.Join("..", "..", "deploy", "components", "openshift-ai")).Output()
	if err != nil {
		t.Fatal(err)
	}
	var option []string
	for _, o := range parseApplies("=== apply\n" + strings.ReplaceAll(string(yaml), "\r\n", "\n")) {
		option = append(option, o...)
	}
	if len(option) != len(optionList(t)) {
		t.Fatalf("the option's objects: %v", option)
	}
	for _, subject := range option {
		t.Run(subject, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			kind, _, _ := strings.Cut(subject, "/")
			path := func(i int, gone bool) string { return filepath.Join(dir, fmt.Sprintf("%02d-%v", i, gone)) }
			live := map[string][]string{} // the objects that answer
			table := cells(kind)
			for i, c := range table {
				for _, gone := range []bool{false, true} {
					var text strings.Builder
					for _, o := range option {
						k, _, _ := strings.Cut(o, "/")
						clusterScoped := slices.Contains([]string{"MutatingWebhookConfiguration", "ClusterRoleBinding", "ClusterRole", "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"}, k)
						if gone && !clusterScoped {
							continue
						}
						serves := ""
						if k == "MutatingWebhookConfiguration" || k == "ClusterRoleBinding" {
							serves = "gpu-apps "
						}
						if o == subject {
							text.WriteString(liveOption(o, c.partOf, c.component, c.by, c.targets))
						} else {
							text.WriteString(liveOption(o, partOf, component, "<no value>", serves))
						}
						live[path(i, gone)] = append(live[path(i, gone)], o)
					}
					if gone && !slices.Contains(live[path(i, gone)], subject) {
						continue // it went with the namespace
					}
					if err := os.WriteFile(path(i, gone)+".live", []byte(text.String()), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if out, err := exec.CommandContext(t.Context(), "bash", "-c", removalStub, "cells", filepath.ToSlash(dir)).CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			for i, c := range table {
				for _, gone := range []bool{false, true} {
					out, err := os.ReadFile(path(i, gone) + ".out")
					if os.IsNotExist(err) && gone {
						continue
					}
					deleted, err2 := os.ReadFile(path(i, gone) + ".deleted")
					if err != nil || err2 != nil {
						t.Fatal(err, err2)
					}
					want := slices.Clone(live[path(i, gone)])
					switch c.want {
					case leave:
						want = slices.DeleteFunc(want, func(o string) bool { return o == subject })
					case hold:
						want = nil
					}
					got := strings.Fields(string(deleted))
					slices.Sort(got)
					slices.Sort(want)
					failed := !strings.HasSuffix(strings.TrimSpace(string(out)), "exit 0")
					if !slices.Equal(got, want) || failed != (c.want == hold) || !strings.Contains(string(out), subject) {
						t.Errorf("%s, namespace gone %v: want %s; failed %v, deleted %v\n%s", c.name, gone, c.want, failed, got, out)
					}
				}
			}
		})
	}
}
