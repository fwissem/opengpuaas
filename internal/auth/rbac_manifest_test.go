package auth

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// rbacDir holds the shipped ClusterRoles.
var rbacDir = filepath.Join("..", "..", "deploy", "base", "rbac")

// adminRoleName is the default --admin-cluster-role, the only role that may
// grant the admin marker.
const adminRoleName = "gaas-admin"

func loadClusterRoles(t *testing.T) []rbacv1.ClusterRole {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(rbacDir, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var roles []rbacv1.ClusterRole
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, doc := range bytes.Split(data, []byte("\n---")) {
			var meta struct {
				Kind string `json:"kind"`
			}
			if err := yaml.Unmarshal(doc, &meta); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
			if meta.Kind != "ClusterRole" {
				continue
			}
			var role rbacv1.ClusterRole
			if err := yaml.UnmarshalStrict(doc, &role); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
			roles = append(roles, role)
		}
	}
	if len(roles) == 0 {
		t.Fatalf("no ClusterRole in %s", rbacDir)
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
		return r == rbacv1.ResourceAll || r == AdminResource || r == "gpuassignments/*" || r == "*/admin"
	})
	return match(rule.Verbs, AdminVerb) && match(rule.APIGroups, APIGroup) && resourceMatch
}

// TestAggregatedRolesNeverGrantAdmin keeps the roles aggregated into the
// default view, edit and admin roles explicit, so that no namespace editor
// becomes a portal administrator.
func TestAggregatedRolesNeverGrantAdmin(t *testing.T) {
	aggregated := 0
	for _, role := range loadClusterRoles(t) {
		isAggregated := false
		for k := range role.Labels {
			if strings.HasPrefix(k, "rbac.authorization.k8s.io/aggregate-to-") {
				isAggregated = true
			}
		}
		if !isAggregated {
			if role.Name != adminRoleName {
				for _, rule := range role.Rules {
					if grantsMarker(rule) {
						t.Errorf("ClusterRole %s grants the admin marker; only %s may", role.Name, adminRoleName)
					}
				}
			}
			continue
		}
		aggregated++
		for _, rule := range role.Rules {
			for _, v := range rule.Verbs {
				if v == rbacv1.VerbAll || v == AdminVerb {
					t.Errorf("aggregated ClusterRole %s has verb %q; verbs must be explicit and never %q", role.Name, v, AdminVerb)
				}
			}
			for _, g := range rule.APIGroups {
				if g == rbacv1.APIGroupAll {
					t.Errorf("aggregated ClusterRole %s names API group *", role.Name)
				}
			}
			for _, r := range rule.Resources {
				if strings.Contains(r, "*") || r == AdminResource {
					t.Errorf("aggregated ClusterRole %s names resource %q; resources must be explicit", role.Name, r)
				}
			}
			if len(rule.NonResourceURLs) > 0 {
				t.Errorf("aggregated ClusterRole %s has non-resource URLs", role.Name)
			}
			if grantsMarker(rule) {
				t.Errorf("aggregated ClusterRole %s grants the admin marker", role.Name)
			}
		}
	}
	if aggregated == 0 {
		t.Fatal("no aggregated ClusterRole found")
	}
}

func TestGrantsMarker(t *testing.T) {
	marker := rbacv1.PolicyRule{APIGroups: []string{APIGroup}, Resources: []string{AdminResource}, Verbs: []string{AdminVerb}}
	if !grantsMarker(marker) {
		t.Fatal("the gaas-admin rule must match the marker")
	}
	for _, r := range []rbacv1.PolicyRule{
		{APIGroups: []string{APIGroup}, Resources: []string{"gpuassignments"}, Verbs: []string{"*"}},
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
