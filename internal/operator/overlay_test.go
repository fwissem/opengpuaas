package operator

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestExampleOverlayCopiesTeamLabel is the render test of the team label key
// (O3): the one line an overlay changes, data.teamLabel of the policy
// parameters, must reach the literal variable teamLabel of the cluster-wide
// policies, through the example overlay's replacements block, even when the
// same kustomization patches the ConfigMap itself. It needs kubectl or oc and
// fails without them.
func TestExampleOverlayCopiesTeamLabel(t *testing.T) {
	var tool string
	for _, name := range []string{"kubectl", "oc"} {
		if p, err := exec.LookPath(name); err == nil {
			tool = p
			break
		}
	}
	if tool == "" {
		t.Fatal("neither kubectl nor oc on PATH: the gate cannot render the kustomization without one (make verify requires them)")
	}
	overlay, err := os.ReadFile(filepath.Join("..", "..", "deploy", "overlays", "example", "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	// The overlay as a site would keep it: the same file with a patch added to the
	// same kustomization.
	kust := string(overlay) + `
patches:
  - target:
      kind: ConfigMap
      name: opengpuaas-policy-params
    patch: |-
      - op: replace
        path: /data/teamLabel
        value: example.com/squad
`
	// A copy of deploy/base with the overlay beside it, so that ../../base resolves
	// as it does in the repository; nothing is created under deploy/. kustomize
	// refuses an absolute root, so it runs from the temporary tree.
	tmp := t.TempDir()
	copyTree(t, filepath.Join("..", "..", "deploy", "base"), filepath.Join(tmp, "base"))
	dir := filepath.Join(tmp, "overlays", "render")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "kustomization.yaml"), []byte(kust), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(tool, "kustomize", filepath.Join("overlays", "render"))
	cmd.Dir = tmp
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s kustomize: %v: %s", tool, err, out)
	}
	rendered := strings.ReplaceAll(string(out), "\r\n", "\n")
	if !strings.Contains(rendered, "teamLabel: example.com/squad") {
		t.Fatal("the ConfigMap does not carry the patched teamLabel")
	}
	// Each of the policies that carry the literal follows the ConfigMap.
	for _, policy := range []string{"controller-restrictions-pods", "controller-restrictions-claims", "gpureservation-team-policy"} {
		doc := ""
		for _, d := range strings.Split(rendered, "\n---\n") {
			if strings.Contains(d, "kind: ValidatingAdmissionPolicy\n") && strings.Contains(d, "\n  name: "+policy+"\n") {
				doc = d
			}
		}
		if doc == "" {
			t.Fatalf("policy %s is not rendered", policy)
		}
		if !strings.Contains(doc, "- expression: '\"example.com/squad\"'\n    name: teamLabel") {
			t.Errorf("policy %s does not carry the patched team label:\n%s", policy, doc)
		}
	}
}

// copyTree copies the files under src to dst (no symlinks: Windows).
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o750)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestExampleOverlayRenamedNamespace renders the example overlay with the
// application namespace renamed, as docs/install.md tells a site to do it:
// the overlay's namespace field and the two patches its comments mark
// "Namespace rename, mandatory". Kustomize rewrites neither field, so the
// patches must: spec.paramRef.namespace of the gpureservation-policy binding
// (without it every GPUReservation write is refused) and the namespace in the
// match condition of policy-params-protection (without it the parameter
// ConfigMap is unguarded). It needs kubectl or oc and fails without them.
func TestExampleOverlayRenamedNamespace(t *testing.T) {
	const renamed = "my-namespace"
	overlay, err := os.ReadFile(filepath.Join("..", "..", "deploy", "overlays", "example", "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	patches := renamePatches(string(overlay))
	if strings.Count(patches, "- target:") != 2 {
		t.Fatalf("the example overlay does not comment two patches marked \"Namespace rename, mandatory\":\n%s", patches)
	}
	// The example's patches name the namespace my-namespace.
	kust := string(overlay) + "namespace: " + renamed + "\npatches:\n" + patches
	rendered := renderKustomization(t, kust)

	binding := renderedDoc(t, rendered, "ValidatingAdmissionPolicyBinding", "gpureservation-policy")
	if !strings.Contains(binding, "\n  paramRef:\n    name: opengpuaas-policy-params\n    namespace: "+renamed+"\n") {
		t.Errorf("the gpureservation-policy binding does not read its parameters from %s:\n%s", renamed, binding)
	}
	policy := renderedDoc(t, rendered, "ValidatingAdmissionPolicy", "policy-params-protection")
	if !strings.Contains(policy, `request.namespace == "`+renamed+`" && request.name == "opengpuaas-policy-params"`) {
		t.Errorf("policy-params-protection does not guard the parameters in %s:\n%s", renamed, policy)
	}
	if strings.Contains(policy, `request.namespace == "opengpuaas"`) {
		t.Errorf("policy-params-protection still matches the namespace opengpuaas:\n%s", policy)
	}
}

// renamePatches returns, uncommented, the patch entries of the example
// overlay that follow a "# Namespace rename, mandatory" comment, up to the
// first line outside that commented patches block.
func renamePatches(overlay string) string {
	var b strings.Builder
	inRename := false
	for _, line := range strings.Split(strings.ReplaceAll(overlay, "\r\n", "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "#   # Namespace rename, mandatory"):
			inRename = true
		case !inRename:
		case strings.HasPrefix(line, "#   #"):
			// A comment inside the block.
		case strings.HasPrefix(line, "#   - "), strings.HasPrefix(line, "#     "):
			b.WriteString(strings.TrimPrefix(line, "# ") + "\n")
		default:
			inRename = false
		}
	}
	return b.String()
}

// renderKustomization renders kust as an overlay beside a copy of
// deploy/base, as TestExampleOverlayCopiesTeamLabel does, and returns the
// output with LF line ends.
func renderKustomization(t *testing.T, kust string) string {
	t.Helper()
	var tool string
	for _, name := range []string{"kubectl", "oc"} {
		if p, err := exec.LookPath(name); err == nil {
			tool = p
			break
		}
	}
	if tool == "" {
		t.Fatal("neither kubectl nor oc on PATH: the gate cannot render the kustomization without one (make verify requires them)")
	}
	tmp := t.TempDir()
	copyTree(t, filepath.Join("..", "..", "deploy", "base"), filepath.Join(tmp, "base"))
	copyTree(t, filepath.Join("..", "..", "deploy", "components"), filepath.Join(tmp, "components"))
	dir := filepath.Join(tmp, "overlays", "render")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "kustomization.yaml"), []byte(kust), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), tool, "kustomize", filepath.Join("overlays", "render"))
	cmd.Dir = tmp
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s kustomize: %v: %s", tool, err, out)
	}
	return strings.ReplaceAll(string(out), "\r\n", "\n")
}

// TestExampleOverlayOpenShiftAI renders the example overlay with the
// OpenShift AI option as its comments describe it, in another namespace, with
// another team label key and under either monitoring: every object of the
// option equals the one the operator renders with the same settings.
func TestExampleOverlayOpenShiftAI(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "deploy", "overlays", "example", "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	overlay := strings.ReplaceAll(string(data), "\r\n", "\n")
	_, rest, ok := strings.Cut(overlay, "# replacements: above; Kustomize does not follow into these fields by itself:\n")
	if !ok {
		t.Fatal("the example overlay no longer comments the option's replacements")
	}
	var entries strings.Builder
	for line := range strings.SplitSeq(rest, "\n") {
		if !strings.HasPrefix(line, "#   ") {
			break
		}
		entries.WriteString(strings.TrimPrefix(line, "# ") + "\n")
	}
	for _, mode := range []v1alpha1.MonitoringMode{v1alpha1.MonitoringPlatform, v1alpha1.MonitoringUserWorkload} {
		kust := strings.Replace(overlay, "\nreplacements:\n", "\nreplacements:\n"+entries.String(), 1) + `
namespace: gpu-apps
components:
  - ../../components/openshift-ai
`
		if mode == v1alpha1.MonitoringUserWorkload {
			kust += "  - ../../components/user-workload-monitoring\n"
		}
		kust += `patches:
  - target: {kind: ConfigMap, name: opengpuaas-policy-params}
    patch: '[{"op": "replace", "path": "/data/teamLabel", "value": "example.com/squad"}]'
`
		rendered := map[string]*unstructured.Unstructured{}
		objs, err := embeddedObjects("overlay", []byte(renderKustomization(t, kust)))
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range objs {
			if clusterScoped[u.GetKind()] {
				unstructured.RemoveNestedField(u.Object, "metadata", "namespace")
			}
			rendered[u.GetKind()+"/"+u.GetName()] = u
		}
		spec := optionOn(baseSpec())
		spec.Namespace, spec.TeamLabel, spec.Monitoring.Mode = "gpu-apps", "example.com/squad", mode
		spec.Images.Application = "registry.example.com/opengpuaas@sha256:" + strings.Repeat("0", 64)
		for _, want := range mustRender(t, spec)[PartOpenShiftAI] {
			key := want.GetKind() + "/" + want.GetName()
			got := rendered[key]
			if got == nil {
				t.Errorf("%s: the overlay has no %s", mode, key)
				continue
			}
			labels := want.GetLabels()
			delete(labels, ManagedByLabel)
			want.SetLabels(labels)
			if !reflect.DeepEqual(got.Object, want.Object) {
				g, _ := yaml.Marshal(got.Object)
				w, _ := yaml.Marshal(want.Object)
				t.Errorf("%s: %s differs:\n--- overlay\n%s\n--- operator\n%s", mode, key, g, w)
			}
		}
	}
}

// renderedDoc returns the rendered document of the given kind and name.
func renderedDoc(t *testing.T, rendered, kind, name string) string {
	t.Helper()
	for _, d := range strings.Split(rendered, "\n---\n") {
		if strings.Contains(d, "kind: "+kind+"\n") && strings.Contains(d, "\n  name: "+name+"\n") {
			return d
		}
	}
	t.Fatalf("%s %s is not rendered", kind, name)
	return ""
}
