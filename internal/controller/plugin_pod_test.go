package controller

import (
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// realPluginPod is the pod of NVIDIA's kubelet plugin read on a real card.
func realPluginPod(t *testing.T) *corev1.Pod {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "inventory", "testdata", "nvidia-plugin-pod.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{}
	if err := yaml.UnmarshalStrict(raw, pod); err != nil {
		t.Fatal(err)
	}
	return pod
}

// TestIdentifiedRealPluginPod: the switch knows NVIDIA's plugin by its real
// pod, and holds when the same pod of another namespace is there instead of it
// or beside it.
func TestIdentifiedRealPluginPod(t *testing.T) {
	drivers := []string{inventory.NVIDIADriver}
	look := func(pods ...corev1.Pod) stackLook { return stackLook{plugins: inventory.DRAPlugins(pods, drivers)} }
	pod := *realPluginPod(t)
	other := *pod.DeepCopy()
	other.Namespace = "team-a"

	known := look(pod).identified(drivers, nil)
	if want := (inventory.PluginOwner{Namespace: "gpu", Name: "dra", UID: "dra-uid"}); len(known) != 1 || known[inventory.NVIDIADriver] != want {
		t.Fatalf("identified %v, want %v", known, want)
	}
	if got := look(other).identified(drivers, known); got != nil {
		t.Errorf("the pod of another namespace passed for the known plugin: %v", got)
	}
	for _, k := range []map[string]inventory.PluginOwner{nil, known} {
		if got := look(pod, other).identified(drivers, k); got != nil {
			t.Errorf("two plugins, %v known, passed for one: %v", k, got)
		}
	}
}
