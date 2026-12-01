package operator

import (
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
// is skipped without them.
func TestExampleOverlayCopiesTeamLabel(t *testing.T) {
	var tool string
	for _, name := range []string{"kubectl", "oc"} {
		if p, err := exec.LookPath(name); err == nil {
			tool = p
			break
		}
	}
	if tool == "" {
		t.Skip("neither kubectl nor oc on PATH: cannot render the overlay")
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
	// A sibling of the example overlay, so that ../../base resolves as it does there
	// (kustomize refuses an absolute root).
	dir, err := os.MkdirTemp(filepath.Join("..", "..", "deploy", "overlays"), "render-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.WriteFile(filepath.Join(dir, "kustomization.yaml"), []byte(kust), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(tool, "kustomize", dir).CombinedOutput()
	if err != nil {
		t.Fatalf("%s kustomize: %v: %s", tool, err, out)
	}
	rendered := strings.ReplaceAll(string(out), "\r\n", "\n")
	if !strings.Contains(rendered, "teamLabel: example.com/squad") {
		t.Fatal("the ConfigMap does not carry the patched teamLabel")
	}
	// Each of the policies that carry the literal follows the ConfigMap.
	for _, policy := range []string{"controller-restrictions-pods", "controller-restrictions-claims"} {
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
