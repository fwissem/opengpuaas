package auth

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// deployDir holds every shipped manifest.
var deployDir = filepath.Join("..", "..", "deploy")

// adminRoleName is the default --admin-cluster-role, the only role that may
// grant the admin marker.
const adminRoleName = "opengpuaas-admin"

// shippedRole is a Role or ClusterRole found under deploy/.
type shippedRole struct {
	file, kind, name string
	labels           map[string]string
	rules            []rbacv1.PolicyRule
}

func loadRoles(t *testing.T) []shippedRole {
	t.Helper()
	var roles []shippedRole
	err := filepath.WalkDir(deployDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if ext := filepath.Ext(path); ext != ".yaml" && ext != ".yml" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, doc := range bytes.Split(data, []byte("\n---")) {
			var obj any
			if err := yaml.Unmarshal(doc, &obj); err != nil {
				t.Errorf("%s: %v", path, err)
				continue
			}
			m, ok := obj.(map[string]any)
			if !ok || (m["kind"] != "ClusterRole" && m["kind"] != "Role") {
				continue
			}
			var role rbacv1.ClusterRole // a Role has the same fields
			if err := yaml.Unmarshal(doc, &role); err != nil {
				t.Errorf("%s: %v", path, err)
				continue
			}
			roles = append(roles, shippedRole{file: path, kind: m["kind"].(string), name: role.Name, labels: role.Labels, rules: role.Rules})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(roles) == 0 {
		t.Fatalf("no role under %s", deployDir)
	}
	return roles
}

// grantsMarker reports whether rule matches the admin marker permission,
// as the RBAC authorizer would.
func grantsMarker(rule rbacv1.PolicyRule) bool {
	match := func(list []string, v string) bool {
		return slices.Contains(list, rbacv1.VerbAll) || slices.Contains(list, v)
	}
	resourceMatch := slices.ContainsFunc(rule.Resources, func(r string) bool {
		return r == rbacv1.ResourceAll || r == AdminResource || r == "gpureservations/*" || r == "*/admin"
	})
	return match(rule.Verbs, AdminVerb) && match(rule.APIGroups, APIGroup) && resourceMatch
}

func aggregated(labels map[string]string) bool {
	for k := range labels {
		if strings.HasPrefix(k, "rbac.authorization.k8s.io/aggregate-to-") {
			return true
		}
	}
	return false
}

// TestOnlyAdminRoleGrantsMarker scans every role under deploy/: only
// opengpuaas-admin may grant the admin marker.
func TestOnlyAdminRoleGrantsMarker(t *testing.T) {
	t.Parallel()
	for _, role := range loadRoles(t) {
		if role.kind == "ClusterRole" && role.name == adminRoleName {
			continue
		}
		for _, rule := range role.rules {
			if grantsMarker(rule) {
				t.Errorf("%s %s (%s) grants the admin marker; only %s may", role.kind, role.name, role.file, adminRoleName)
			}
		}
	}
}

// TestAdminRole checks that opengpuaas-admin exists, is not aggregated into any
// default role, and grants the marker with exactly one dedicated rule.
func TestAdminRole(t *testing.T) {
	t.Parallel()
	marker := rbacv1.PolicyRule{APIGroups: []string{APIGroup}, Resources: []string{AdminResource}, Verbs: []string{AdminVerb}}
	found := 0
	for _, role := range loadRoles(t) {
		if role.kind != "ClusterRole" || role.name != adminRoleName {
			continue
		}
		found++
		if aggregated(role.labels) {
			t.Errorf("%s is aggregated into a default role", adminRoleName)
		}
		exact, granting := 0, 0
		for _, rule := range role.rules {
			if grantsMarker(rule) {
				granting++
			}
			if slices.Equal(rule.APIGroups, marker.APIGroups) && slices.Equal(rule.Resources, marker.Resources) &&
				slices.Equal(rule.Verbs, marker.Verbs) && len(rule.ResourceNames) == 0 && len(rule.NonResourceURLs) == 0 {
				exact++
			}
		}
		if exact != 1 || granting != 1 {
			t.Errorf("%s: want exactly the rule %+v granting the marker; %d exact, %d granting", adminRoleName, marker, exact, granting)
		}
	}
	if found != 1 {
		t.Fatalf("ClusterRole %s found %d times under %s, want 1", adminRoleName, found, deployDir)
	}
}

// TestAggregatedRolesExplicit keeps the roles aggregated into the default
// view, edit and admin roles explicit, so that no namespace editor becomes a
// portal administrator.
func TestAggregatedRolesExplicit(t *testing.T) {
	t.Parallel()
	n := 0
	for _, role := range loadRoles(t) {
		if !aggregated(role.labels) {
			continue
		}
		n++
		for _, rule := range role.rules {
			for _, v := range rule.Verbs {
				if v == rbacv1.VerbAll || v == AdminVerb {
					t.Errorf("aggregated %s has verb %q; verbs must be explicit and never %q", role.name, v, AdminVerb)
				}
			}
			for _, g := range rule.APIGroups {
				if g == rbacv1.APIGroupAll {
					t.Errorf("aggregated %s names API group *", role.name)
				}
			}
			for _, r := range rule.Resources {
				if strings.Contains(r, "*") || r == AdminResource {
					t.Errorf("aggregated %s names resource %q; resources must be explicit", role.name, r)
				}
			}
			if len(rule.NonResourceURLs) > 0 {
				t.Errorf("aggregated %s has non-resource URLs", role.name)
			}
		}
	}
	if n == 0 {
		t.Fatal("no aggregated ClusterRole found")
	}
}

func TestGrantsMarker(t *testing.T) {
	t.Parallel()
	marker := rbacv1.PolicyRule{APIGroups: []string{APIGroup}, Resources: []string{AdminResource}, Verbs: []string{AdminVerb}}
	if !grantsMarker(marker) {
		t.Fatal("the opengpuaas-admin rule must match the marker")
	}
	for _, r := range []rbacv1.PolicyRule{
		{APIGroups: []string{APIGroup}, Resources: []string{"gpureservations"}, Verbs: []string{"*"}},
		{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"get", "list", "watch"}},
	} {
		if grantsMarker(r) {
			t.Errorf("rule %+v must not match the marker", r)
		}
	}
	if !grantsMarker(rbacv1.PolicyRule{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"*"}}) {
		t.Fatal("a full wildcard rule matches the marker")
	}
}

// TestNoShippedRoleWritesDeviceClasses checks that no Role or ClusterRole
// under deploy/ may write DeviceClasses: a pool is created by a cluster
// administrator, together with the allowlists of the write-protection
// policies, never by the portal or the controller.
func TestNoShippedRoleWritesDeviceClasses(t *testing.T) {
	t.Parallel()
	for _, r := range loadRoles(t) {
		for _, rule := range r.rules {
			groups := slices.ContainsFunc(rule.APIGroups, func(g string) bool { return g == "resource.k8s.io" || g == "*" })
			resources := slices.ContainsFunc(rule.Resources, func(res string) bool { return res == "deviceclasses" || res == "*" })
			if !groups || !resources {
				continue
			}
			for _, v := range rule.Verbs {
				if !slices.Contains([]string{"get", "list", "watch"}, v) {
					t.Errorf("%s %s (%s) grants %s on deviceclasses", r.kind, r.name, r.file, v)
				}
			}
		}
	}
}

// TestAdminBindingScripts checks that the scripts that grant the portal
// administrator role agree with the manifests: grant-admin.sh binds
// opengpuaas-admin through the ClusterRoleBinding opengpuaas-admins, which no
// manifest ships (a fresh install has no administrator until one is given,
// and re-applying the overlay never resets the subjects), install.sh calls
// grant-admin.sh, and uninstall.sh deletes the binding by name, since it is
// not in the rendered overlay.
func TestAdminBindingScripts(t *testing.T) {
	t.Parallel()
	const binding = "opengpuaas-admins"
	scriptsDir := filepath.Join("..", "..", "scripts")
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(scriptsDir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	grant := read("grant-admin.sh")
	for _, want := range []string{"\nbinding=" + binding + "\n", "\nrole=" + adminRoleName + "\n"} {
		if !strings.Contains(grant, want) {
			t.Errorf("grant-admin.sh does not set %q", strings.TrimSpace(want))
		}
	}
	if !strings.Contains(read("install.sh"), `"$grant_admin"`) {
		t.Error("install.sh does not run grant-admin.sh")
	}
	if !strings.Contains(read("uninstall.sh"), "oc delete clusterrolebinding "+binding+" --ignore-not-found") {
		t.Errorf("uninstall.sh does not delete the ClusterRoleBinding %s", binding)
	}
	if !slices.ContainsFunc(loadRoles(t), func(r shippedRole) bool { return r.kind == "ClusterRole" && r.name == adminRoleName }) {
		t.Errorf("no ClusterRole %s is shipped", adminRoleName)
	}

	err := filepath.WalkDir(deployDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if ext := filepath.Ext(path); ext != ".yaml" && ext != ".yml" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, doc := range bytes.Split(data, []byte("\n---")) {
			var b rbacv1.ClusterRoleBinding // a RoleBinding has the same fields
			if err := yaml.Unmarshal(doc, &b); err != nil {
				t.Errorf("%s: %v", path, err)
				continue
			}
			if b.Kind != "ClusterRoleBinding" && b.Kind != "RoleBinding" {
				continue
			}
			if b.Name == binding || b.RoleRef.Name == adminRoleName {
				t.Errorf("%s ships %s %s to %s: the administrators are given at install, not shipped", path, b.Kind, b.Name, b.RoleRef.Name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
