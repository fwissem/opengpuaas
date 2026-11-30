package sysns

import (
	"slices"
	"testing"
)

func TestIsSystem(t *testing.T) {
	for name, want := range map[string]bool{
		"default": true, "openshift": true, "openshift-config": true, "kube-system": true, "kube-public": true, "kube-node-lease": true,
		"team-a": false, "dra-gpu-portal": false, "defaults": false, "openshiftx": false, "kubernetes": false, "my-kube-system": false, "": false,
	} {
		if got := IsSystem(name); got != want {
			t.Errorf("IsSystem(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestTablesAreCopies(t *testing.T) {
	Names()[0] = "x"
	Prefixes()[0] = "x"
	if !slices.Equal(Names(), []string{"default", "openshift"}) || !slices.Equal(Prefixes(), []string{"openshift-", "kube-"}) {
		t.Errorf("the tables changed: %v %v", Names(), Prefixes())
	}
}
