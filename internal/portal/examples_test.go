package portal

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/internal/portal/ui"
)

// guideYAML matches a fenced yaml block of a guide.
var guideYAML = regexp.MustCompile("(?s)```yaml\n(.*?)```")

// TestUserGuideExamples: the section "Examples that use your reservation" of
// the embedded user guide holds three Pod manifests (notebook, vLLM,
// Triton) that parse, name the reservation's claim under resourceClaims and
// in their container's resources.claims, as the portal's snippet does, and
// take their image from the administrator's registry (a placeholder, no
// internet registry).
func TestUserGuideExamples(t *testing.T) {
	t.Parallel()
	src, err := fs.ReadFile(ui.Docs(), "user-guide.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(src), "\n## Examples that use your reservation\n")
	if !ok {
		t.Fatal("the user guide has no section Examples that use your reservation")
	}
	if i := strings.Index(section, "\n## "); i >= 0 {
		section = section[:i]
	}
	blocks := guideYAML.FindAllStringSubmatch(section, -1)
	if len(blocks) != 3 {
		t.Fatalf("%d yaml blocks, want 3 (notebook, vLLM, Triton)", len(blocks))
	}
	for i, name := range []string{"notebook", "vllm", "triton"} {
		var pod corev1.Pod
		if err := yaml.UnmarshalStrict([]byte(blocks[i][1]), &pod); err != nil {
			t.Errorf("example %d (%s) does not parse: %v", i, name, err)
			continue
		}
		if pod.Kind != "Pod" || pod.Name != name || len(pod.Spec.Containers) != 1 {
			t.Errorf("example %d: kind %q, name %q, %d containers; want one Pod %s", i, pod.Kind, pod.Name, len(pod.Spec.Containers), name)
			continue
		}
		rc := pod.Spec.ResourceClaims
		if len(rc) != 1 || rc[0].ResourceClaimName == nil || *rc[0].ResourceClaimName != "gpur-my-gpu" {
			t.Errorf("%s: resourceClaims %+v, want the claim gpur-my-gpu", name, rc)
			continue
		}
		c := pod.Spec.Containers[0]
		if len(c.Resources.Claims) != 1 || c.Resources.Claims[0].Name != rc[0].Name {
			t.Errorf("%s: container claims %+v, want %q", name, c.Resources.Claims, rc[0].Name)
		}
		if !strings.HasPrefix(c.Image, "<your-registry>/") {
			t.Errorf("%s: image %q, want the administrator's registry placeholder", name, c.Image)
		}
	}
}

// TestPodSnippetLinksToExamples: the "Use it in a pod" card links to the
// examples of the Help page.
func TestPodSnippetLinksToExamples(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "long", now.Add(-time.Hour), now.Add(23*time.Hour)))
	block := assignmentOf(t, s.do("GET", "/namespaces", "alice").Body.String(), "team-b", "long")
	if !strings.Contains(block, `<a href="/help#examples-that-use-your-reservation">More examples</a>`) {
		t.Errorf("no link to the examples:\n%s", block)
	}
	if !strings.Contains(string(userGuide().Body), `id="examples-that-use-your-reservation"`) {
		t.Error("the Help page has no anchor examples-that-use-your-reservation")
	}
}
