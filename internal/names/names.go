// Package names holds small helpers on Kubernetes names that the portal and
// the operator share.
package names

import "strings"

// IsSystemNamespace tells whether name is a system namespace the application
// never writes or uses: default, openshift, openshift-* and kube-*.
func IsSystemNamespace(name string) bool {
	return name == "default" || name == "openshift" || strings.HasPrefix(name, "openshift-") || strings.HasPrefix(name, "kube-")
}
