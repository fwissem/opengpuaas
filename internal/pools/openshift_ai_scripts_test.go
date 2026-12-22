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
	if len(objs) != 19 {
		t.Fatalf("the component renders %d objects, want 19: %v", len(objs), objs)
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

// openShiftAIStub is fullRunStub with OpenShift AI: the kinds it serves
// ($STUB_OA_KINDS; with "broken" among them, an API of another product does
// not answer, which oc reports after what it found), the version its
// DataScienceCluster reports, and the objects with the option's names that are
// there ($STUB_LIVE).
const openShiftAIStub = `case "$*" in
"api-resources --api-group="*) [ "$STUB_OA_KINDS" = unreadable ] && { echo 'error: You must be logged in to the server' >&2; exit 1; }; for k in $STUB_OA_KINDS; do case "$k" in *".${2#--api-group=}") echo "$k" ;; esac; done; case " $STUB_OA_KINDS " in *" broken "*) echo 'error: unable to retrieve the complete list of server APIs: metrics.example.com/v1' >&2; exit 1 ;; esac; exit 0 ;;
"get datascienceclusters.datasciencecluster.opendatahub.io -o jsonpath="*) printf '%s' "$STUB_OA_VERSION"; exit 0 ;;
*" get "*"-o go-template="*"part-of"*) printf '%s' "$STUB_LIVE"; exit 0 ;;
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
		live                    string
	}{
		"kinds unreadable":       {"openshift-ai", "unreadable", "3.6.0", []string{"FAIL  OpenShift AI option: the kinds the cluster serves cannot be read"}, ""},
		"another API is broken":  {"openshift-ai", both + " broken", "3.6.0", []string{found, agrees}, ""},
		"broken, one kind":       {"openshift-ai", "inferenceservices.serving.kserve.io broken", "3.6.0", []string{found, agrees}, ""},
		"broken, no kind seen":   {"openshift-ai", "broken", "3.6.0", []string{"FAIL  OpenShift AI option: the kinds the cluster serves cannot be read"}, ""},
		"installed already":      {"openshift-ai", both, "3.6.0", []string{found, agrees}, liveOption(optionHook, "opengpuaas", "openshift-ai", "", "opengpuaas")},
		"a name taken":           {"openshift-ai", both, "3.6.0", []string{"FAIL  OpenShift AI option: its names are taken", optionPolicy}, liveOption(optionPolicy, "", "", "", "")},
		"the operator has it":    {"openshift-ai", both, "3.6.0", []string{"FAIL  OpenShift AI option: its names are taken", "the operator"}, liveOption(optionHook, "opengpuaas", "openshift-ai", "opengpuaas-operator", "opengpuaas")},
		"another namespace's":    {"openshift-ai", both, "3.6.0", []string{"FAIL  OpenShift AI option: its names are taken", "gpu-y"}, liveOption(optionHook, "opengpuaas", "openshift-ai", "", "gpu-y")},
		"off, somebody else's":   {"", both, "3.6.0", nil, liveOption(optionPolicy, "", "", "", "")},
		"3.6":                    {"openshift-ai", both, "3.6.0", []string{found, agrees}, ""},
		"3.5, workbenches alone": {"openshift-ai", "notebooks.kubeflow.org", "3.5.2", []string{found, agrees}, ""},
		"3.10":                   {"openshift-ai", both, "3.10.0", []string{found, agrees}, ""},
		"4.0":                    {"openshift-ai", both, "4.0.0", []string{"PASS  OpenShift AI option: OpenShift AI 4.0.0"}, ""},
		"3.4":                    {"openshift-ai", both, "3.4.1", []string{old + "3.4.1"}, ""},
		"2.25":                   {"openshift-ai", both, "2.25.0", []string{old + "2.25.0"}, ""},
		"no OpenShift AI":        {"openshift-ai", "", "", []string{missing}, ""},
		"no version":             {"openshift-ai", both, "", []string{unread}, ""},
		"renamed, not replaced": {"openshift-ai-renamed", both, "3.6.0", []string{
			wrong, "gpu-x", "example.com/squad", "the right on the hardware profiles to a controller in the namespace opengpuaas",
			"judges the hardware profiles of system:serviceaccount:opengpuaas:", "make hardware profiles by the label opengpuaas.io/team",
		}, ""},
		"without its webhook": {"openshift-ai-partial", both, "3.6.0", []string{"FAIL  OpenShift AI option: the overlay has only a part", "MutatingWebhookConfiguration/opengpuaas-openshift-ai"}, ""},
		"without the option":  {"", both, "3.6.0", nil, ""},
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
				"PREFLIGHT_MIG_SETTLE_SECONDS=0", "STUB_OA_KINDS="+c.kinds, "STUB_OA_VERSION="+c.version, "STUB_LIVE="+c.live)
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
