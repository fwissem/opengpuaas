package pools

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const testModel = "NVIDIA A100-SXM4-80GB"

func allNodes() v1alpha1.PoolClassNodes { return v1alpha1.PoolClassNodes{AllNodes: true} }

func onlyNodes(names ...string) v1alpha1.PoolClassNodes {
	return v1alpha1.PoolClassNodes{Nodes: names}
}

// TestPoolClassYAML: the text an administrator puts in Git, to the letter.
func TestPoolClassYAML(t *testing.T) {
	for name, c := range map[string]struct {
		on   v1alpha1.PoolClassNodes
		want string
	}{
		"every node": {allNodes(), `apiVersion: opengpuaas.io/v1alpha1
kind: GPUPoolClass
metadata:
  name: training.example.com
spec:
  allNodes: true
  model: NVIDIA A100-SXM4-80GB
`},
		"chosen nodes": {onlyNodes("node-b", "node-a", "node-b"), `apiVersion: opengpuaas.io/v1alpha1
kind: GPUPoolClass
metadata:
  name: training.example.com
spec:
  model: NVIDIA A100-SXM4-80GB
  nodes:
  - node-a
  - node-b
`},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := PoolClassYAML(NewPoolClass("training.example.com", testModel, c.on))
			if err != nil || got != c.want {
				t.Errorf("error %v, YAML:\n%s\nwant:\n%s", err, got, c.want)
			}
		})
	}
}

// TestPoolClassYAMLIsTheObject: read back, the text is the object the portal
// sends, also for names YAML would take for a number, a truth value or
// nothing, and whatever the portal or the cluster added to the object stays
// out of the text.
func TestPoolClassYAMLIsTheObject(t *testing.T) {
	for _, model := range []string{testModel, "100", "1e3", "true", "null", "0x10", "no", "1.0", "2026-12-26", "-"} {
		pc := NewPoolClass("training.example.com", model, onlyNodes("1234", "true", "node-a"))
		sent := pc.DeepCopy()
		sent.Annotations = map[string]string{"opengpuaas.io/trail": "[]"}
		sent.Labels = map[string]string{"example.com/a": "b"}
		sent.Finalizers = []string{"opengpuaas.io/pool"}
		sent.UID, sent.ResourceVersion = "u-1", "7"
		sent.Status.ObservedGeneration = 3
		text, err := PoolClassYAML(sent)
		if err != nil {
			t.Fatal(err)
		}
		var got v1alpha1.GPUPoolClass
		if err := yaml.UnmarshalStrict([]byte(text), &got); err != nil {
			t.Fatalf("model %q: %v in\n%s", model, err, text)
		}
		a, _ := json.Marshal(got)
		b, _ := json.Marshal(pc)
		if string(a) != string(b) || got.Spec.Model != model || len(got.Spec.Nodes) != 3 {
			t.Errorf("model %q: read back %s, want %s", model, a, b)
		}
	}
}

// TestNewPoolClassNamesNoNode: no node chosen is never read as every node.
// The object says neither, which the kind refuses.
func TestNewPoolClassNamesNoNode(t *testing.T) {
	for name, on := range map[string]v1alpha1.PoolClassNodes{"none": {}, "an empty list": onlyNodes()} {
		text, err := PoolClassYAML(NewPoolClass("training.example.com", testModel, on))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(text, "odes") {
			t.Errorf("%s: the text names nodes:\n%s", name, text)
		}
	}
}

// TestNewPoolClassKeepsTheCallersList: sorting works on a copy.
func TestNewPoolClassKeepsTheCallersList(t *testing.T) {
	list := []string{"node-b", "node-a"}
	NewPoolClass("training.example.com", testModel, v1alpha1.PoolClassNodes{Nodes: list})
	if !slices.Equal(list, []string{"node-b", "node-a"}) {
		t.Errorf("the caller's list became %v", list)
	}
}

func TestSameNodes(t *testing.T) {
	for _, c := range []struct {
		name string
		a, b v1alpha1.PoolClassNodes
		want bool
	}{
		{"every node", allNodes(), allNodes(), true},
		{"another order", onlyNodes("a", "b"), onlyNodes("b", "a"), true},
		{"one more", onlyNodes("a", "b"), onlyNodes("a"), false},
		{"another one", onlyNodes("a"), onlyNodes("b"), false},
		{"every node and one", allNodes(), onlyNodes("a"), false},
		{"every node and none", allNodes(), onlyNodes(), false},
	} {
		if got := SameNodes(c.a, c.b); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
		if got := SameNodes(c.b, c.a); got != c.want {
			t.Errorf("%s, turned round: %v, want %v", c.name, got, c.want)
		}
	}
}
