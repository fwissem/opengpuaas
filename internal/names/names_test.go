package names

import "testing"

func TestIsSystemNamespace(t *testing.T) {
	for name, want := range map[string]bool{
		"default": true, "openshift": true, "openshift-config": true, "kube-system": true, "kube-public": true, "kube-node-lease": true,
		"team-a": false, "dra-gpu-portal": false, "defaults": false, "openshiftx": false, "kubernetes": false, "my-kube-system": false, "": false,
	} {
		if got := IsSystemNamespace(name); got != want {
			t.Errorf("IsSystemNamespace(%q) = %v, want %v", name, got, want)
		}
	}
}
