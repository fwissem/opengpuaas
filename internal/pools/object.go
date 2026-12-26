package pools

import (
	"fmt"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// NewPoolClass is the GPUPoolClass of a managed pool: the object the portal
// sends, and the one PoolClassYAML writes for Git. A choice that names no
// node stays one: the kind refuses it, it is never read as every node.
func NewPoolClass(name, model string, on v1alpha1.PoolClassNodes) *v1alpha1.GPUPoolClass {
	return &v1alpha1.GPUPoolClass{
		TypeMeta:   metav1.TypeMeta{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUPoolClass"},
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.GPUPoolClassSpec{Model: model, AllNodes: on.AllNodes, Nodes: nodeSet(on.Nodes)},
	}
}

// PoolClassYAML is pc as a file for Git: what an administrator decides, its
// name and its spec, without what the portal or the cluster adds.
func PoolClassYAML(pc *v1alpha1.GPUPoolClass) (string, error) {
	type meta struct {
		Name string `json:"name"`
	}
	b, err := yaml.Marshal(struct {
		APIVersion string                    `json:"apiVersion"`
		Kind       string                    `json:"kind"`
		Metadata   meta                      `json:"metadata"`
		Spec       v1alpha1.GPUPoolClassSpec `json:"spec"`
	}{v1alpha1.GroupVersion.String(), "GPUPoolClass", meta{pc.Name}, pc.Spec})
	if err != nil {
		return "", fmt.Errorf("write GPUPoolClass %s as YAML: %w", pc.Name, err)
	}
	return string(b), nil
}

// SameNodes tells whether two choices name the same nodes, in any order.
func SameNodes(a, b v1alpha1.PoolClassNodes) bool {
	return a.AllNodes == b.AllNodes && slices.Equal(nodeSet(a.Nodes), nodeSet(b.Nodes))
}

// nodeSet is a sorted copy of nodes, each once: the kind refuses a double.
func nodeSet(nodes []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(nodes)))
}
