package operator

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
