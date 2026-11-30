// Package sysns holds the rule that tells the system namespaces the portal
// and the operator never write or use: default, openshift, openshift-* and
// kube-*. The admission policies carry the same rule as CEL; the tests of
// the portal pin them to the tables here.
package sysns

import "strings"

var (
	names    = []string{"default", "openshift"}
	prefixes = []string{"openshift-", "kube-"}
)

// Names returns the system namespaces that are matched by their whole name.
func Names() []string { return append([]string(nil), names...) }

// Prefixes returns the prefixes of the system namespaces.
func Prefixes() []string { return append([]string(nil), prefixes...) }

// IsSystem tells whether name is a system namespace.
func IsSystem(name string) bool {
	for _, n := range names {
		if name == n {
			return true
		}
	}
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}
