package pools

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fwissem/opengpuaas/internal/openshiftai/removaltest"
)

// removalStub runs $2, oa_remove or taken, for each cell, a file NAME.live in
// $1 with what the cluster answers, and leaves NAME.deleted and NAME.out,
// whose last line is the exit code. taken is the question of an install.
const removalStub = `set -u
oc() {
  case "$*" in
  "kustomize "*) kubectl kustomize "$2" ;;
  *" get servicemonitors.monitoring.coreos.com "*) grep '^ServiceMonitor/' "$cell.live" || true ;;
  *" patch configmap opengpuaas-policy-params "*) # as with the namespace gone, which changes no answer
    echo 'Error from server (NotFound): configmaps "opengpuaas-policy-params" not found' >&2; return 1 ;;
  "patch validatingadmissionpolicy controller-restrictions-profiles "*) ;;
  "-n default create --dry-run=server -f -") echo 'the hardware profiles of reservations are switched off: none may be offered' >&2; return 1 ;;
  "get gpureservations.opengpuaas.io -A "* | "get hardwareprofiles.infrastructure.opendatahub.io -A "*) ;;
  *" get "*) grep -v '^ServiceMonitor/' "$cell.live" || true ;;
  *" delete "*) echo "$4" >> "$cell.deleted" ;;
  *) echo "unexpected: $*" >&2; return 1 ;;
  esac
}
. ../../scripts/openshift-ai.sh
taken() { oa_look "$1" && oa_taken "$1"; }
oa_load || exit 1
for live in "$1"/*.live; do
  cell="${live%.live}"
  : > "$cell.deleted"
  ("$2" gpu-apps) > "$cell.out" 2>&1
  echo "exit $?" >> "$cell.out"
done
`

// liveState is the line of the scripts' question about an object of the
// option in a state of the table.
func liveState(object string, s removaltest.State) string {
	kind, name, _ := strings.Cut(object, "/")
	partOf, component := "", ""
	if s.Ours {
		partOf, component = "opengpuaas", "openshift-ai"
	}
	unclear := "(url)"
	if kind == "ClusterRoleBinding" {
		unclear = "(Group)"
	}
	var targets []string
	for _, target := range s.Targets {
		targets = append(targets, map[string]string{"here": "gpu-apps", "else": "elsewhere", "?": unclear, "?service": "(no-namespace)"}[target])
	}
	bound := map[string]string{"ClusterRoleBinding": "ClusterRole/", "ValidatingAdmissionPolicyBinding": "ValidatingAdmissionPolicy/"}[kind]
	if bound != "" {
		if s.Bound != "" {
			name = s.Bound
		}
		bound += name
	}
	return strings.Join([]string{object, partOf, component, "<no value>", strings.Join(targets, " "), bound}, "|") + "\n"
}

// TestScriptInstallTable: install.sh takes over no binding but its own (the
// "install" rows of the table), also where the operator would write it over.
func TestScriptInstallTable(t *testing.T) {
	cases, err := removaltest.Installs()
	if err != nil || len(cases) == 0 {
		t.Fatal(len(cases), err)
	}
	dir := t.TempDir()
	path := func(i int) string { return filepath.Join(dir, fmt.Sprintf("%02d", i)) }
	for i, c := range cases {
		live := liveState(c.Binding, c.State)
		if !c.Missing {
			live += liveState(c.Bound, removaltest.State{Ours: true})
		}
		if err := os.WriteFile(path(i)+".live", []byte(live), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.CommandContext(t.Context(), "bash", "-c", removalStub, "cells", filepath.ToSlash(dir), "taken").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for i, c := range cases {
		out, err := os.ReadFile(path(i) + ".out")
		if err != nil {
			t.Fatal(err)
		}
		if taken := strings.Contains(string(out), c.Binding+" ("); taken != (c.Want != "go") || !strings.Contains(string(out), "exit 0") {
			t.Errorf("%s: taken %v, want %v\n%s", c.Name, taken, c.Want != "go", out)
		}
	}
}

// TestScriptRemovalTable: what oa_remove does, by whose the option's objects
// are, is what the operator does (removaltest/removal.txt, which the
// operator's test reads too), but for another install's option, which only the
// script can meet. An uninstall and an install without the option
// ask the same function. With the namespace gone the answers are the same: here
// an administrator is there to look at what is held.
func TestScriptRemovalTable(t *testing.T) {
	cases, err := removaltest.Cases()
	if err != nil {
		t.Fatal(err)
	}
	yaml, err := exec.CommandContext(t.Context(), "kubectl", "kustomize", filepath.Join("..", "..", "deploy", "components", "openshift-ai")).Output()
	if err != nil {
		t.Fatal(err)
	}
	option := slices.Concat(parseApplies("=== apply\n" + string(yaml))...)
	if len(option) != len(optionList(t)) {
		t.Fatalf("the option's objects: %v", option)
	}
	type cell struct {
		removaltest.Case
		objects []string
	}
	var cells []cell
	for _, c := range cases {
		if len(c.Objects) == 2 {
			cells = append(cells, cell{c, c.Objects})
			continue
		}
		for _, o := range option {
			if strings.HasPrefix(o, c.Objects[0]+"/") {
				cells = append(cells, cell{c, []string{o}})
			}
		}
	}
	number := 0
	for part := range slices.Chunk(cells, 40) {
		number++
		t.Run(fmt.Sprintf("part %d", number), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := func(i int) string { return filepath.Join(dir, fmt.Sprintf("%02d", i)) }
			for i, c := range part {
				var live strings.Builder
				for _, o := range option {
					state := removaltest.State{Ours: true}
					if kind, _, _ := strings.Cut(o, "/"); kind == "MutatingWebhookConfiguration" || kind == "ClusterRoleBinding" {
						state.Targets = []string{"here"}
					}
					if j := slices.Index(c.objects, o); j >= 0 {
						state = c.States[j]
					}
					live.WriteString(liveState(o, state))
				}
				if err := os.WriteFile(path(i)+".live", []byte(live.String()), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if out, err := exec.CommandContext(t.Context(), "bash", "-c", removalStub, "cells", filepath.ToSlash(dir), "oa_remove").CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			for i, c := range part {
				out, err := os.ReadFile(path(i) + ".out")
				if err != nil {
					t.Fatal(err)
				}
				deleted, err := os.ReadFile(path(i) + ".deleted")
				if err != nil {
					t.Fatal(err)
				}
				stops := len(c.Want.Holds) > 0 && !c.Want.Another
				named := c.Want.Stays
				switch {
				case stops:
					named = c.Want.Holds
				case c.Want.Another: // it names the other namespace
					named = nil
				}
				var unnamed, stays []string
				for _, j := range named {
					stays = append(stays, c.objects[j])
					if !strings.Contains(string(out), c.objects[j]) {
						unnamed = append(unnamed, c.objects[j])
					}
				}
				want := slices.DeleteFunc(slices.Clone(option), func(o string) bool { return slices.Contains(stays, o) })
				if stops || c.Want.Another {
					want = nil
				}
				got := strings.Fields(string(deleted))
				slices.Sort(got)
				slices.Sort(want)
				failed := !strings.HasSuffix(strings.TrimSpace(string(out)), "exit 0")
				if !slices.Equal(got, want) || failed != stops || len(unnamed) > 0 {
					t.Errorf("%s: failed %v, want %v; deleted %v, want %v; not named %v\n%s", c.Name, failed, stops, got, want, unnamed, out)
				}
			}
		})
	}
}
