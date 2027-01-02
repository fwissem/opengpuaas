package pools

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// scriptCmd prepares scripts/<name> with args against a stub oc (and a sleep
// that returns at once) whose every call but kustomize is appended to
// $STUB_DIR/log; dir is $STUB_DIR.
func scriptCmd(t *testing.T, name, stub string, args ...string) (cmd *exec.Cmd, dir string) {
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
	dir = t.TempDir()
	oc := "case \"$1\" in kustomize) exec \"$STUB_KUSTOMIZE\" kustomize \"$2\" ;; esac\necho \"$*\" >> \"$STUB_DIR/log\"\n" + stub
	for file, body := range map[string]string{"oc": oc, "sleep": "exit 0\n"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte("#!/bin/bash\n"+body), 0o700); err != nil { //nolint:gosec // an executable stub of the test
			t.Fatal(err)
		}
	}
	cmd = exec.CommandContext(t.Context(), bash, append([]string{filepath.ToSlash(script)}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"STUB_DIR="+filepath.ToSlash(dir), "STUB_KUSTOMIZE="+filepath.ToSlash(kustomize))
	return cmd, dir
}

// runScript runs scripts/<name> as scriptCmd prepares it. It returns the
// output, whether the script failed, and the log.
func runScript(t *testing.T, name, stub string, args ...string) (out string, failed bool, log string) {
	t.Helper()
	cmd, dir := scriptCmd(t, name, stub, args...)
	b, err := cmd.CombinedOutput()
	l, _ := os.ReadFile(filepath.Join(dir, "log"))
	return strings.ReplaceAll(string(b), "\r\n", "\n"), err != nil, strings.ReplaceAll(string(l), "\r\n", "\n")
}

// installRun is one run of scripts/install.sh against a stub oc.
type installRun struct {
	stdout, stderr string
	code           int        // the exact exit status
	log            string     // every oc call but kustomize, one per line
	applies        [][]string // kind/name of what each oc apply -f - was given, in order
}

// lastLine is the last line of standard output.
func (r installRun) lastLine() string {
	lines := strings.Split(strings.TrimRight(r.stdout, "\n"), "\n")
	return lines[len(lines)-1]
}

// runCmd runs a command made by scriptCmd for install.sh; a stub that
// records applies appends each one to $STUB_DIR/applied after a line
// "=== apply".
func runCmd(t *testing.T, cmd *exec.Cmd, dir string) installRun {
	t.Helper()
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	r := installRun{}
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("install.sh did not run: %v", err)
		}
		r.code = exitErr.ExitCode()
	}
	l, _ := os.ReadFile(filepath.Join(dir, "log"))
	a, _ := os.ReadFile(filepath.Join(dir, "applied"))
	r.stdout = strings.ReplaceAll(stdout.String(), "\r\n", "\n")
	r.stderr = strings.ReplaceAll(stderr.String(), "\r\n", "\n")
	r.log = strings.ReplaceAll(string(l), "\r\n", "\n")
	r.applies = parseApplies(string(a))
	return r
}

// runInstall runs scripts/install.sh with args against the stub oc.
func runInstall(t *testing.T, stub string, args ...string) installRun {
	t.Helper()
	cmd, dir := scriptCmd(t, "install.sh", stub, args...)
	return runCmd(t, cmd, dir)
}

// parseApplies reads what a stub recorded for each oc apply -f -: the
// kind/name of every document, apply by apply.
func parseApplies(recorded string) [][]string {
	var applies [][]string
	kindRE, nameRE := regexp.MustCompile(`(?m)^kind: (\S+)`), regexp.MustCompile(`(?m)^  name: (\S+)`)
	for _, block := range strings.Split(strings.ReplaceAll(recorded, "\r\n", "\n"), "=== apply\n")[1:] {
		var objs []string
		for _, doc := range strings.Split(block, "\n---\n") {
			k, n := kindRE.FindStringSubmatch(doc), nameRE.FindStringSubmatch(doc)
			if k != nil && n != nil {
				objs = append(objs, k[1]+"/"+n[1])
			}
		}
		applies = append(applies, objs)
	}
	return applies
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
	if !strings.Contains(out, "3. Metrics: the platform Prometheus scrapes") {
		t.Errorf("example overlay: step 8 does not name the platform Prometheus:\n%s", out)
	}
}

// TestInstallNamesTheScraper (decision 84, lab check of #236): step 8 names
// the Prometheus that scrapes in the overlay's monitoring mode.
func TestInstallNamesTheScraper(t *testing.T) {
	uwm, err := filepath.Abs(filepath.Join("testdata", "overlay-user-workload"))
	if err != nil {
		t.Fatal(err)
	}
	out, _, _ := runScript(t, "install.sh", "exit 1\n", "--print", filepath.ToSlash(uwm))
	if !strings.Contains(out, "3. Metrics: the user workload Prometheus scrapes") || strings.Contains(out, "the platform Prometheus scrapes") {
		t.Errorf("user workload overlay: step 8 does not name the user workload Prometheus:\n%s", out)
	}
}

// TestInstallChecksOverlayIdentities (decision 79, review R2 and R3): an
// overlay that moves the namespace but leaves the updates binding of
// gpureservation-policy, or an identity literal, on the base's namespace is
// refused before anything is written, even with --no-preflight: an updates
// binding (parameterNotFoundAction Allow) that reads a missing ConfigMap
// turns the update rules off, and an identity in another namespace can be
// taken by whoever creates it. The example overlay passes.
func TestInstallChecksOverlayIdentities(t *testing.T) {
	overlay, err := filepath.Abs(filepath.Join("testdata", "overlays", "renamed-namespace"))
	if err != nil {
		t.Fatal(err)
	}
	out, failed, log := runScript(t, "install.sh", "exit 0\n", "--no-preflight", filepath.ToSlash(overlay))
	if !failed {
		t.Errorf("install.sh accepted the overlay:\n%s", out)
	}
	for _, want := range []string{
		"the overlay names other identities or parameters than its own namespace",
		"ValidatingAdmissionPolicyBinding gpureservation-policy-updates reads the parameters opengpuaas/opengpuaas-policy-params, want gpu-x/opengpuaas-policy-params",
		`ValidatingAdmissionPolicy gpureservation-static-policy: variable controllerServiceAccount is "system:serviceaccount:opengpuaas:opengpuaas-controller", want "system:serviceaccount:gpu-x:opengpuaas-controller"`,
		`ValidatingAdmissionPolicy gpureservation-static-policy: variable portalServiceAccount is "system:serviceaccount:opengpuaas:opengpuaas-portal", want "system:serviceaccount:gpu-x:opengpuaas-portal"`,
		`ConfigMap opengpuaas-policy-params: portalServiceAccount is "system:serviceaccount:opengpuaas:opengpuaas-portal", want "system:serviceaccount:gpu-x:opengpuaas-portal"`,
		"Nothing was changed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("install.sh output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ValidatingAdmissionPolicyBinding gpureservation-policy reads") {
		t.Errorf("the patched creates binding was reported:\n%s", out)
	}
	if log != "" {
		t.Errorf("install.sh called oc: %q\n%s", log, out)
	}

	out, _, _ = runScript(t, "install.sh", "exit 0\n", "--no-preflight", "--print", exampleOverlay(t))
	if strings.Contains(out, "names other identities") || !strings.Contains(out, "== 1.") {
		t.Errorf("install.sh refused the example overlay:\n%s", out)
	}
}

// appliedObjects runs install.sh on the example overlay against a stub oc
// that accepts everything and type-checks every policy at once, and returns,
// for each oc apply, the kind/name of the objects it was given, in order.
func appliedObjects(t *testing.T) [][]string {
	t.Helper()
	stub := `case "$1 $2" in
"apply -f") { echo "=== apply"; cat; } >> "$STUB_DIR/applied" ;;
"get validatingadmissionpolicy") echo '1|1|{}' ;;
esac
exit 0
`
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed: %v", err)
	}
	kustomize, err := exec.LookPath("kubectl")
	if err != nil {
		t.Fatalf("kubectl is needed to render the overlay: %v", err)
	}
	script, _ := filepath.Abs(filepath.Join("..", "..", "scripts", "install.sh"))
	dir := t.TempDir()
	oc := "case \"$1\" in kustomize) exec \"$STUB_KUSTOMIZE\" kustomize \"$2\" ;; esac\n" + stub
	for file, body := range map[string]string{"oc": oc, "sleep": "exit 0\n"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte("#!/bin/bash\n"+body), 0o700); err != nil { //nolint:gosec // an executable stub of the test
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), bash, filepath.ToSlash(script), "--no-preflight", exampleOverlay(t))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"STUB_DIR="+filepath.ToSlash(dir), "STUB_KUSTOMIZE="+filepath.ToSlash(kustomize))
	_ = cmd.Run() // the later steps fail against the stub; only the applies matter
	b, err := os.ReadFile(filepath.Join(dir, "applied"))
	if err != nil {
		t.Fatalf("nothing applied: %v", err)
	}
	return parseApplies(string(b))
}

// TestInstallAppliesStaticPolicyFirst (decision 79, review R1): install.sh's
// pass 2 puts gpureservation-static-policy and its binding, and the binding
// gpureservation-policy-updates, in force before it applies the trimmed
// gpureservation-policy, and the creates binding last, each in its own
// apply: on an upgrade the old full policy stays in force until then, so
// no rule it hands over is ever unenforced.
func TestInstallAppliesStaticPolicyFirst(t *testing.T) {
	const (
		staticBinding = "ValidatingAdmissionPolicyBinding/gpureservation-static-policy"
		updates       = "ValidatingAdmissionPolicyBinding/gpureservation-policy-updates"
		trimmed       = "ValidatingAdmissionPolicy/gpureservation-policy"
		creates       = "ValidatingAdmissionPolicyBinding/gpureservation-policy"
	)
	applies := appliedObjects(t)
	// The first apply of each object, by its index in applies; the whole
	// overlay (with the Deployments) applies them all again afterwards.
	first := map[string]int{}
	whole := -1
	for i, objs := range applies {
		for _, o := range objs {
			if strings.HasPrefix(o, "Deployment/") && whole < 0 {
				whole = i
			}
			if _, seen := first[o]; !seen {
				first[o] = i
			}
		}
	}
	for _, o := range []string{staticBinding, updates, trimmed, creates} {
		i, ok := first[o]
		if !ok || i >= whole {
			t.Fatalf("%s is not applied before the whole overlay (apply %d, whole overlay %d): %v", o, i, whole, applies)
		}
	}
	if first[staticBinding] >= first[trimmed] || first[updates] >= first[trimmed] || first[trimmed] >= first[creates] {
		t.Errorf("applies %v: want %s and %s, then %s, then %s, each in a later apply", applies, staticBinding, updates, trimmed, creates)
	}
}

// cleanCluster is a stub oc for step 1 of install.sh: every apply is
// accepted and recorded, every CustomResourceDefinition exists unchanged,
// and every shadow policy is type-checked at once without a warning. A test
// writes its own cases before it: the first match wins.
const cleanCluster = `case "$1 $2" in
"apply -f") { echo "=== apply"; cat; } >> "$STUB_DIR/applied"; exit 0 ;;
"diff -f") cat >/dev/null; exit 0 ;;
"get validatingadmissionpolicy") case "$*" in *" -l "*) exit 0 ;; esac; echo '1|1|{}'; exit 0 ;;
esac
exit 0
`

// Stub cases for the type check of the shadows (written before cleanCluster).
const (
	// The #202 case: the shadow of controller-restrictions-quotas gets an
	// expression warning.
	brokenQuotas = `case "$*" in
"get validatingadmissionpolicy controller-restrictions-quotas-typecheck -o jsonpath={range"*) echo "spec.validations[0].expression: undefined field 'hard'"; exit 0 ;;
"get validatingadmissionpolicy controller-restrictions-quotas-typecheck "*) echo '1|1|{"expressionWarnings":[{}]}'; exit 0 ;;
esac
`
	// The API server refuses the shadow of gpu-stack-node-writes at apply
	// (the attempt is recorded: oc applies the other shadows).
	refusedShadow = `case "$1 $2" in
"apply -f") in="$(cat)"; { echo "=== apply"; printf '%s\n' "$in"; } >> "$STUB_DIR/applied"; case "$in" in *-typecheck*)
  echo 'Error from server (Invalid): error when creating "STDIN": ValidatingAdmissionPolicy.admissionregistration.k8s.io "gpu-stack-node-writes-typecheck" is invalid: spec.validations[0].expression: Invalid value: compilation failed'  >&2
  touch "$STUB_DIR/refused"; exit 1 ;; esac
  exit 0 ;;
esac
`
	// The API server fails the shadow apply for a reason that says nothing
	// about the policy (it still answers afterwards).
	internalErrorShadow = `case "$1 $2" in
"apply -f") in="$(cat)"; { echo "=== apply"; printf '%s\n' "$in"; } >> "$STUB_DIR/applied"; case "$in" in *-typecheck*)
  echo 'Error from server (InternalError): error when creating "STDIN": Internal error occurred: resource quota evaluation timed out for "gpu-stack-node-writes-typecheck"' >&2
  exit 1 ;; esac
  exit 0 ;;
esac
`
	// The type check of controller-restrictions-quotas never arrives for
	// the current generation (one shadow: each round is one oc call each).
	pendingCheck = `case "$*" in
"get validatingadmissionpolicy controller-restrictions-quotas-typecheck "*) echo '2|1|{}'; exit 0 ;;
esac
`
)

// checkPass1Only fails the test when install.sh applied anything but
// CustomResourceDefinitions and <name>-typecheck shadow policies, or when,
// having applied shadows (a refused attempt included), it did not delete them
// by their label after its last apply.
func checkPass1Only(t *testing.T, r installRun) {
	t.Helper()
	shadows := false
	for _, objs := range r.applies {
		for _, o := range objs {
			isShadow := strings.HasPrefix(o, "ValidatingAdmissionPolicy/") && strings.HasSuffix(o, "-typecheck")
			shadows = shadows || isShadow
			if !isShadow && !strings.HasPrefix(o, "CustomResourceDefinition/") {
				t.Errorf("install.sh applied %s, beyond pass 1 of step 1", o)
			}
		}
	}
	if !shadows {
		return
	}
	lastApply, lastDelete := -1, -1
	for i, l := range strings.Split(r.log, "\n") {
		if l == "apply -f -" {
			lastApply = i
		}
		if strings.HasPrefix(l, "delete validatingadmissionpolicy -l opengpuaas.io/typecheck-shadow=true") {
			lastDelete = i
		}
	}
	if lastDelete < lastApply {
		t.Errorf("the shadow policies were not deleted by their label after the last apply:\n%s", r.log)
	}
}

// TestInstallTypeCheckStops pins the default path of step 1, pass 1 (decision
// of 29 Nov 2026; M4 of the F11 design): a shadow policy with an expression
// warning, a shadow the API server refuses, or a type check that does not
// arrive within the wait stops install.sh with exit status 1, before anything
// of pass 2, and the shadows are deleted.
func TestInstallTypeCheckStops(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, stub, want string }{
		{"warning", brokenQuotas, "ValidatingAdmissionPolicy controller-restrictions-quotas: an expression failed the API server's type check"},
		{"refused", refusedShadow, "the API server refused a policy"},
		{"pending", pendingCheck, "the API server did not type-check these shadow policies within 60 s"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel() // each run has its own stub directory
			r := runInstall(t, c.stub+cleanCluster, "--no-preflight", exampleOverlay(t))
			if r.code != 1 || !strings.Contains(r.stderr, c.want) {
				t.Errorf("exit status %d, want 1 and %q:\n%s\n%s", r.code, c.want, r.stdout, r.stderr)
			}
			if len(r.applies) == 0 {
				t.Errorf("no shadow was applied:\n%s", r.log)
			}
			checkPass1Only(t, r)
		})
	}
}

// Stub cases for the CustomResourceDefinition widgets.test.opengpuaas.io of
// the overlay typecheck-extra (written before cleanCluster).
const (
	widgetMissing = `case "$*" in
"get customresourcedefinition widgets.test.opengpuaas.io -o name") echo 'Error from server (NotFound): customresourcedefinitions.apiextensions.k8s.io "widgets.test.opengpuaas.io" not found' >&2; exit 1 ;;
esac
`
	gadgetMissing = `case "$*" in
"get customresourcedefinition gadgets.test.opengpuaas.io -o name") echo 'Error from server (NotFound): customresourcedefinitions.apiextensions.k8s.io "gadgets.test.opengpuaas.io" not found' >&2; exit 1 ;;
esac
`
	widgetChanged = `case "$1 $2" in
"diff -f") case "$(cat)" in *"name: widgets.test.opengpuaas.io"*) exit 1 ;; esac; exit 0 ;;
esac
`
	// The API server refuses the CRD at apply (a CEL rule that does not compile).
	widgetRefused = `case "$1 $2" in
"apply -f") in="$(cat)"; case "$in" in *"name: widgets.test.opengpuaas.io"*)
  echo 'The CustomResourceDefinition "widgets.test.opengpuaas.io" is invalid: spec.validation.openAPIV3Schema.properties[spec].x-kubernetes-validations[0].rule: Invalid value: compilation failed' >&2; exit 1 ;; esac
  { echo "=== apply"; printf '%s\n' "$in"; } >> "$STUB_DIR/applied"; exit 0 ;;
esac
`
	// The CRD apply fails for a reason that says nothing about the CRD.
	widgetConflict = `case "$1 $2" in
"apply -f") in="$(cat)"; case "$in" in *"name: widgets.test.opengpuaas.io"*)
  echo 'Error from server (Conflict): error when applying patch: Operation cannot be fulfilled on customresourcedefinitions.apiextensions.k8s.io "widgets.test.opengpuaas.io": the object has been modified' >&2; exit 1 ;; esac
  { echo "=== apply"; printf '%s\n' "$in"; } >> "$STUB_DIR/applied"; exit 0 ;;
esac
`
	// The API server answers no more once it refused a shadow.
	apiDownAfterRefusal = `[ -e "$STUB_DIR/refused" ] && case "$*" in "get validatingadmissionpolicy -l"*) echo 'Unable to connect to the server: dial tcp: connection refused' >&2; exit 1 ;; esac
`
)

// widgetExplain is what oc explain widgets --api-version=test.opengpuaas.io/v1
// --recursive prints for the stored version v1 of widgets.test.opengpuaas.io:
// with spec.node served or not (status.node is served either way), indented
// by unit spaces per level (2 from the OpenAPI v3 renderer, 3 from the v2
// one). Like the real oc, it refuses <plural>.<group> with --api-version: it
// reads the group as a field path.
func widgetExplain(specNode bool, unit int) string {
	fields := []string{"apiVersion\t<string>", "kind\t<string>", "metadata\t<ObjectMeta>", " name\t<string>", "spec\t<Object>"}
	if specNode {
		fields = append(fields, " node\t<string>")
	}
	fields = append(fields, " parts\t<[]Object>", "  size\t<integer> -required-", "status\t<Object>", " node\t<string>")
	var b strings.Builder
	for _, f := range fields {
		depth := len(f) - len(strings.TrimLeft(f, " ")) + 1
		b.WriteString(strings.Repeat(" ", depth*unit) + strings.TrimLeft(f, " ") + "\n")
	}
	return `case "$*" in
"explain widgets --api-version=test.opengpuaas.io/v1 --recursive") cat <<'EOF'
GROUP:      test.opengpuaas.io
KIND:       Widget
VERSION:    v1

DESCRIPTION:
    A widget.
FIELDS:
` + b.String() + `EOF
exit 0 ;;
"explain widgets.test.opengpuaas.io --api-version="*) echo 'error: field "test" does not exist' >&2; exit 1 ;;
"explain widgets "*) echo 'error: the server does not have this resource or version' >&2; exit 1 ;;
esac
`
}

// explainShippedCRDs is a stub oc that serves the whole schema of each
// CustomResourceDefinition of deploy/base as oc explain --recursive prints it,
// read from the files apart from install.sh.
func explainShippedCRDs(t *testing.T) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", "deploy", "base", "crd", "opengpuaas.io_*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no CustomResourceDefinitions: %v", err)
	}
	var b strings.Builder
	var fields func(depth int, props map[string]apiextensionsv1.JSONSchemaProps)
	fields = func(depth int, props map[string]apiextensionsv1.JSONSchemaProps) {
		for _, name := range slices.Sorted(maps.Keys(props)) {
			p := props[name]
			b.WriteString(strings.Repeat("  ", depth) + name + "\t<" + p.Type + ">\n")
			fields(depth+1, p.Properties)
			if p.Items != nil && p.Items.Schema != nil {
				fields(depth+1, p.Items.Schema.Properties)
			}
		}
	}
	b.WriteString("case \"$*\" in\n")
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, v := range crd.Spec.Versions {
			if !v.Storage {
				continue
			}
			b.WriteString("\"explain " + crd.Spec.Names.Plural + " --api-version=" + crd.Spec.Group + "/" + v.Name + " --recursive\") cat <<'EOF'\nFIELDS:\n")
			fields(1, v.Schema.OpenAPIV3Schema.Properties)
			b.WriteString("EOF\nexit 0 ;;\n")
		}
	}
	b.WriteString("esac\n")
	return b.String()
}

// TestInstallTypecheckOnly (F11, design 0.3-f11-policy-typecheck revision 2):
// install.sh --typecheck-only runs pass 1 of step 1 only and ends with a
// machine-readable line; its exit status says who is at fault: 0 clean, 1 the
// overlay or the API server's verdict on it, 3 no verdict, 2 usage. It
// creates a missing CRD, leaves an unchanged one alone, and stops on one that
// would change unless --apply-crd; before the type check it waits until
// oc explain serves every path of the stored version's spec and status of
// every CRD of the overlay, written by this run or found unchanged.
func TestInstallTypecheckOnly(t *testing.T) {
	t.Parallel()
	servingCluster := explainShippedCRDs(t) + cleanCluster
	extra, err := filepath.Abs(filepath.Join("testdata", "overlays", "typecheck-extra"))
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := filepath.Abs(filepath.Join("testdata", "overlays", "typecheck-reserved-label"))
	if err != nil {
		t.Fatal(err)
	}
	unreadable, err := filepath.Abs(filepath.Join("testdata", "overlays", "typecheck-unreadable-crd"))
	if err != nil {
		t.Fatal(err)
	}
	const widget = "CustomResourceDefinition/widgets.test.opengpuaas.io"
	example, extraOverlay := exampleOverlay(t), filepath.ToSlash(extra)
	// The policies of the example overlay, counted apart from install.sh.
	kubectl, err := exec.LookPath("kubectl")
	if err != nil {
		t.Fatalf("kubectl is needed to render the overlay: %v", err)
	}
	rendered, err := exec.CommandContext(t.Context(), kubectl, "kustomize", example).Output()
	if err != nil {
		t.Fatal(err)
	}
	n := len(regexp.MustCompile(`(?m)^kind: ValidatingAdmissionPolicy\r?$`).FindAllIndex(rendered, -1))
	crds := len(regexp.MustCompile(`(?m)^kind: CustomResourceDefinition\r?$`).FindAllIndex(rendered, -1))
	okN, okExtra := "TYPECHECK RESULT=ok N="+strconv.Itoa(n), "TYPECHECK RESULT=ok N="+strconv.Itoa(n+1)
	for _, c := range []struct {
		name, stub string
		args       []string
		code       int
		last       string // the exact last line of standard output; "" for none
		check      func(t *testing.T, r installRun)
	}{
		{
			name: "clean", stub: servingCluster, args: []string{example}, code: 0, last: okN,
			check: func(t *testing.T, r installRun) {
				if !strings.HasPrefix(r.stdout, "--typecheck-only: ") {
					t.Errorf("the first line does not say what the mode may change:\n%s", r.stdout)
				}
				if len(r.applies) != 1 || len(r.applies[0]) != n {
					t.Errorf("want one apply of the %d shadows (no CRD: all unchanged), got %v", n, r.applies)
				}
				// An earlier run may have written them just now (review P262-1).
				if got := strings.Count(r.log, "explain "); got != crds {
					t.Errorf("read the served schema of %d CRDs, want all %d of the overlay, unchanged ones too:\n%s", got, crds, r.log)
				}
				if strings.Contains(r.stdout, "--no-preflight given") {
					t.Errorf("names a --no-preflight that was not given:\n%s", r.stdout)
				}
			},
		},
		{
			// Review L1: a refusal that says nothing about the policy is no verdict.
			name: "apply error", stub: internalErrorShadow + servingCluster, args: []string{example}, code: 3,
			last: "TYPECHECK RESULT=noresult WHY=apply-error",
		},
		{
			name: "warning", stub: brokenQuotas + servingCluster, args: []string{example}, code: 1,
			last: "TYPECHECK RESULT=failed POLICIES=controller-restrictions-quotas",
		},
		{
			name: "refused, API reachable", stub: refusedShadow + servingCluster, args: []string{example}, code: 1,
			last: "TYPECHECK RESULT=failed POLICIES=gpu-stack-node-writes",
		},
		{
			name: "refused, API gone", stub: apiDownAfterRefusal + refusedShadow + servingCluster, args: []string{example}, code: 3,
			last: "TYPECHECK RESULT=noresult WHY=api-unreachable",
		},
		{
			name: "API not reachable", stub: `case "$*" in "get validatingadmissionpolicy -l"*) exit 1 ;; esac` + "\n" + servingCluster,
			args: []string{example}, code: 3, last: "TYPECHECK RESULT=noresult WHY=api-unreachable",
			check: func(t *testing.T, r installRun) {
				if len(r.applies) != 0 {
					t.Errorf("applied %v before reaching the API server", r.applies)
				}
			},
		},
		{
			name: "pending", stub: pendingCheck + servingCluster, args: []string{example}, code: 3,
			last: "TYPECHECK RESULT=noresult WHY=typecheck-timeout",
		},
		{
			name: "leftover deletion fails", stub: `case "$*" in "delete validatingadmissionpolicy -l"*) exit 1 ;; esac` + "\n" + servingCluster,
			args: []string{example}, code: 3, last: "TYPECHECK RESULT=noresult WHY=shadow-delete-failed",
		},
		{
			name: "CRD not Established", stub: `case "$1" in wait) exit 1 ;; esac` + "\n" + servingCluster,
			args: []string{example}, code: 3, last: "TYPECHECK RESULT=noresult WHY=crd-not-established",
		},
		{
			name: "oc diff error", stub: `case "$1" in diff) cat >/dev/null; exit 2 ;; esac` + "\n" + servingCluster,
			args: []string{example}, code: 3, last: "TYPECHECK RESULT=noresult WHY=oc-diff-error",
			check: func(t *testing.T, r installRun) {
				if len(r.applies) != 0 {
					t.Errorf("applied %v after oc diff failed", r.applies)
				}
			},
		},
		{
			name: "extra policy, CRD missing", stub: widgetMissing + widgetExplain(true, 2) + servingCluster, args: []string{extraOverlay}, code: 0,
			last: okExtra,
			check: func(t *testing.T, r installRun) {
				if len(r.applies) != 2 || len(r.applies[0]) != 1 || r.applies[0][0] != widget || !slices.Contains(r.applies[1], "ValidatingAdmissionPolicy/widget-policy-typecheck") {
					t.Errorf("want the missing CRD alone, then the shadows with widget-policy's, got %v", r.applies)
				}
				if !strings.Contains(r.log, "apply -f -\nwait --for=condition=Established --timeout=60s customresourcedefinition/") {
					t.Errorf("the CRD was not applied with oc apply before the Established wait:\n%s", r.log)
				}
			},
		},
		{
			name: "CRD changed", stub: widgetChanged + servingCluster, args: []string{extraOverlay}, code: 1,
			last: "TYPECHECK RESULT=crd-changed CRDS=widgets.test.opengpuaas.io",
			check: func(t *testing.T, r installRun) {
				if len(r.applies) != 0 || strings.Contains(r.log, "delete ") {
					t.Errorf("changed the cluster although a CRD would change: %v\n%s", r.applies, r.log)
				}
				if !strings.Contains(r.stderr, "widgets.test.opengpuaas.io") || !strings.Contains(r.stderr, "--apply-crd") {
					t.Errorf("the message does not name the CRD and --apply-crd:\n%s", r.stderr)
				}
			},
		},
		{
			name: "CRD changed, --apply-crd", stub: widgetChanged + widgetExplain(true, 2) + servingCluster, args: []string{"--apply-crd", extraOverlay}, code: 0,
			last: okExtra,
			check: func(t *testing.T, r installRun) {
				if len(r.applies) != 2 || len(r.applies[0]) != 1 || r.applies[0][0] != widget {
					t.Errorf("want the changed CRD alone, then the shadows, got %v", r.applies)
				}
				// Review H1: the bare plural, the group in --api-version (oc reads
				// <plural>.<group> there as a field path).
				if !strings.Contains(r.log, "\nexplain widgets --api-version=test.opengpuaas.io/v1 --recursive\n") {
					t.Errorf("the served schema of the stored version was not read:\n%s", r.log)
				}
			},
		},
		{
			// Review L4: the OpenAPI v2 renderer indents 3 spaces per level.
			name: "explain indents 3", stub: widgetMissing + widgetExplain(true, 3) + servingCluster, args: []string{extraOverlay}, code: 0,
			last: okExtra,
		},
		{
			// Review L2 and L3: a CRD whose schema gives no path is not written.
			name: "CRD schema unreadable", stub: gadgetMissing + servingCluster, args: []string{filepath.ToSlash(unreadable)}, code: 3,
			last: "TYPECHECK RESULT=noresult WHY=crd-schema-unreadable",
			check: func(t *testing.T, r installRun) {
				if len(r.applies) != 0 {
					t.Errorf("wrote %v before reading its schema", r.applies)
				}
			},
		},
		{
			// Review N1: status.node is served, spec.node (the new path) is not.
			name: "schema never served", stub: widgetMissing + widgetExplain(false, 2) + servingCluster, args: []string{extraOverlay}, code: 3,
			last: "TYPECHECK RESULT=noresult WHY=schema-not-served",
			check: func(t *testing.T, r installRun) {
				if !strings.Contains(r.stderr, "spec.node") {
					t.Errorf("the message does not name the missing path spec.node:\n%s", r.stderr)
				}
				if len(r.applies) != 1 {
					t.Errorf("want the CRD applied and no shadow, got %v", r.applies)
				}
			},
		},
		{
			name: "CRD refused", stub: widgetMissing + widgetRefused + servingCluster, args: []string{extraOverlay}, code: 1,
			last: "TYPECHECK RESULT=failed CRDS=widgets.test.opengpuaas.io",
		},
		{
			// Review r262-2 N-b: a CRD apply that fails without "is invalid" is no verdict.
			name: "CRD apply error", stub: widgetMissing + widgetConflict + servingCluster, args: []string{extraOverlay}, code: 3,
			last: "TYPECHECK RESULT=noresult WHY=apply-error",
			check: func(t *testing.T, r installRun) {
				if len(r.applies) != 0 {
					t.Errorf("applied %v after the CRD apply failed", r.applies)
				}
			},
		},
		{
			// Review N3: an overlay the checks refuse is not a verdict on its policies.
			name: "overlay refused", stub: servingCluster, args: []string{filepath.ToSlash(reserved)}, code: 1,
			last: "TYPECHECK RESULT=overlay-refused WHY=reserved-label",
			check: func(t *testing.T, r installRun) {
				if r.log != "" {
					t.Errorf("called oc for an overlay it refuses:\n%s", r.log)
				}
			},
		},
		{
			name: "print", stub: servingCluster, args: []string{"--print", extraOverlay}, code: 0,
			check: func(t *testing.T, r installRun) {
				if r.log != "" || strings.Contains(r.stdout, "TYPECHECK") || !strings.Contains(r.stdout, "+ oc get validatingadmissionpolicy -l opengpuaas.io/typecheck-shadow=true -o name") {
					t.Errorf("--print called oc, gave a result or did not show the probe (log %q):\n%s", r.log, r.stdout)
				}
			},
		},
		{
			// Review L7: --print gives no TYPECHECK line, even when it stops.
			name: "print, overlay refused", stub: servingCluster, args: []string{"--print", filepath.ToSlash(reserved)}, code: 1,
			check: func(t *testing.T, r installRun) {
				if strings.Contains(r.stdout, "TYPECHECK") {
					t.Errorf("--print gave a result line:\n%s", r.stdout)
				}
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel() // each run has its own stub directory
			r := runInstall(t, c.stub, append([]string{"--typecheck-only"}, c.args...)...)
			if r.code != c.code {
				t.Errorf("exit status %d, want %d:\n%s\n%s", r.code, c.code, r.stdout, r.stderr)
			}
			if c.last != "" && r.lastLine() != c.last {
				t.Errorf("last line of standard output %q, want %q:\n%s\n%s", r.lastLine(), c.last, r.stdout, r.stderr)
			}
			checkPass1Only(t, r)
			if c.check != nil {
				c.check(t, r)
			}
		})
	}

	// Review P262-1: a run that writes the CRD and stops because its schema is
	// not served yet leaves it for the next run to find unchanged. That run
	// waits for the schema too: a type check that does not see the new field
	// could pass a policy that is wrong.
	t.Run("run again before the schema is served", func(t *testing.T) {
		t.Parallel()
		// The CRD is missing until the first apply; $STUB_DIR/served serves it.
		stub := "if [ -e \"$STUB_DIR/served\" ]; then :\n" + widgetExplain(true, 2) + "fi\n" +
			"if [ ! -e \"$STUB_DIR/applied\" ]; then :\n" + widgetMissing + "fi\n" +
			widgetExplain(false, 2) + servingCluster
		cmd, dir := scriptCmd(t, "install.sh", stub, "--typecheck-only", extraOverlay)
		again := func() installRun {
			c := exec.CommandContext(t.Context(), cmd.Path, cmd.Args[1:]...)
			c.Dir, c.Env = cmd.Dir, cmd.Env
			return runCmd(t, c, dir) // applies: those of the runs before it too
		}
		const notServed = "TYPECHECK RESULT=noresult WHY=schema-not-served"
		if r := again(); r.code != 3 || r.lastLine() != notServed || len(r.applies) != 1 || !strings.Contains(r.stderr, "was applied") {
			t.Fatalf("first run: exit status %d, last line %q, applies %v, want 3, %q and the CRD:\n%s", r.code, r.lastLine(), r.applies, notServed, r.stderr)
		}
		if r := again(); r.code != 3 || r.lastLine() != notServed || len(r.applies) != 1 || strings.Contains(r.stderr, "was applied") {
			t.Errorf("second run: exit status %d, last line %q, applies %v, want 3, %q and nothing written, nor said to be:\n%s",
				r.code, r.lastLine(), r.applies, notServed, r.stderr)
		}
		if err := os.WriteFile(filepath.Join(dir, "served"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if r := again(); r.code != 0 || r.lastLine() != okExtra {
			t.Errorf("once the schema is served: exit status %d, last line %q, want 0 and %q:\n%s", r.code, r.lastLine(), okExtra, r.stderr)
		}
	})

	// Neither a partial schema re-read nor a failed comparison may let
	// shadows through when spec.node is missing from the served schema.
	for _, fault := range []struct{ name, command, condition, output, diagnostic string }{
		{"partial schema after apply", "awk", "${FUNCNAME[1]-} == crd_schema", "widgets test.opengpuaas.io v1\\nstatus.node", "spec.node"},
		{"failed path producer", "printf", `-n ${want_paths-} && ${2-} == "$want_paths"`, "", "schema comparison failed"},
		{"failed path comparison", "awk", `$1 == *'!($0 in s)'*`, "", "schema comparison failed"},
	} {
		t.Run(fault.name, func(t *testing.T) {
			cmd, dir := scriptCmd(t, "install.sh", widgetMissing+widgetExplain(false, 2)+servingCluster, "--typecheck-only", extraOverlay)
			hook := filepath.Join(dir, "fault.sh")
			body := fault.command + `() {
  if [[ -s "$STUB_DIR/applied" && ` + fault.condition + ` ]]; then
    [[ ${FUNCNAME[0]} != awk ]] || cat >/dev/null
    builtin printf '` + fault.output + `'
    return 1
  fi
  command ` + fault.command + ` "$@"
}
`
			if err := os.WriteFile(hook, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd.Env = append(cmd.Env, "BASH_ENV="+filepath.ToSlash(hook))
			r := runCmd(t, cmd, dir)
			if r.code != 3 || r.lastLine() != "TYPECHECK RESULT=noresult WHY=schema-not-served" ||
				!strings.Contains(r.stderr, fault.diagnostic) || len(r.applies) != 1 || !slices.Equal(r.applies[0], []string{widget}) {
				t.Errorf("missing spec.node must stop before shadows: exit %d, last line %q, applies %v", r.code, r.lastLine(), r.applies)
			}
		})
	}

	// Usage errors (exit 2): --apply-crd alone, and arguments the mode would
	// ignore (review L6), refused before oc is called.
	for _, args := range [][]string{
		{"--apply-crd", example},
		{"--typecheck-only", "--admin-user", "someone", example},
		{"--typecheck-only", "--admin-group", "some-group", example},
		{"--typecheck-only", example, "portal.example.invalid"},
	} {
		r := runInstall(t, servingCluster, args...)
		if r.code != 2 || r.log != "" || !strings.Contains(r.stderr, "usage:") {
			t.Errorf("%v: exit status %d, want 2 with the usage and no oc call:\n%s", args, r.code, r.stderr)
		}
	}
	if r := runInstall(t, servingCluster, "--apply-crd", example); !strings.Contains(r.stderr, "--apply-crd needs --typecheck-only") {
		t.Errorf("--apply-crd alone does not say why:\n%s", r.stderr)
	}

	// oc not found: no result (exit 3), not a verdict on the overlay. PATH is
	// an empty directory (review M2: never a real oc that could reach a
	// cluster); nothing before the oc check runs an external command.
	cmd, dir := scriptCmd(t, "install.sh", "", "--typecheck-only", example)
	cmd.Env = append(cmd.Env, "PATH="+t.TempDir())
	if r := runCmd(t, cmd, dir); r.code != 3 || r.lastLine() != "TYPECHECK RESULT=noresult WHY=oc-not-found" {
		t.Errorf("without oc: exit status %d, last line %q, want 3 and WHY=oc-not-found:\n%s\n%s", r.code, r.lastLine(), r.stdout, r.stderr)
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
