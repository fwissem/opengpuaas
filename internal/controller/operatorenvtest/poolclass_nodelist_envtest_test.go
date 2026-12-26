package operatorenvtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/internal/portal"
)

// TestPoolClassNodeTwice: the API server takes the rule with the kind, lets
// the longest list pass and refuses a node named twice in it, in plain words
// and with the name.
func TestPoolClassNodeTwice(t *testing.T) {
	protectPoolClasses(t)
	longest := make([]string, 256)
	for i := range longest {
		longest[i] = strings.Repeat("a", 250) + fmt.Sprintf("%03d", 255-i)
	}
	create := func(nodes []string) error {
		pc := newPoolClass("longest.example.com")
		pc.Spec.AllNodes, pc.Spec.Nodes = false, nodes
		return admin.Create(ctx, pc, client.DryRunAll)
	}
	if err := create(longest); err != nil {
		t.Errorf("256 names of 253 characters: %v", err)
	}
	twice := slices.Clone(longest)
	twice[255] = twice[254]
	for name, nodes := range map[string][]string{"in the longest list": twice, "in a short one": {"node-a", "node-b", "node-a"}} {
		err := create(nodes)
		if last := nodes[len(nodes)-1]; !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "a node is named twice") || !strings.Contains(err.Error(), last+" already exists") {
			t.Errorf("%s: %.600v, want invalid, with the reason and the name", name, err)
		}
	}
}

// TestPoolClassNodeOrder: the order of the list is a part of it. Who may not
// write the pool may not change the order either; the portal writes sorted
// names and takes another order for the same choice.
func TestPoolClassNodeOrder(t *testing.T) {
	_, w := portalPools(t)
	const name = "order.example.com"
	freshPool(t, w, name, theNodes("node-b", "node-a"))
	stored := func(want ...string) {
		t.Helper()
		if got := classNow(t, name).Spec.Nodes; !slices.Equal(got, want) {
			t.Errorf("stored %v, want %v", got, want)
		}
	}
	stored("node-a", "node-b")
	const same, turned = `{"spec":{"nodes":["node-a","node-b"]}}`, `{"spec":{"nodes":["node-b","node-a"]}}`
	if err := mergePatch(editor, name, same); err != nil {
		t.Errorf("a write that changes nothing: %v", err)
	}
	if err := refusedByPoolClassPolicy(mergePatch(editor, name, turned)); err != nil {
		t.Errorf("another order by an editor: %v", err)
	}
	if err := mergePatch(clientAs(t, poolAdminUser), name, turned); err != nil {
		t.Errorf("another order by an administrator: %v", err)
	}
	stored("node-b", "node-a")
	if err := w.ChangeNodes(ctx, tokenAdmin, confirmedPool(classNow(t, name)), theNodes("node-a", "node-b"), changedNote, noCheck); !errors.Is(err, portal.ErrPoolAsWanted) {
		t.Errorf("the same nodes in the portal: %v, want %v", err, portal.ErrPoolAsWanted)
	}
	if err := w.ChangeNodes(ctx, tokenAdmin, confirmedPool(classNow(t, name)), theNodes("node-c", "node-b", "node-a"), changedNote, noCheck); err != nil {
		t.Errorf("one more node: %v", err)
	}
	stored("node-a", "node-b", "node-c")
}

// TestPoolClassNodeListBecomesOneChoice: an object whose list has two owners
// while the kind still joins lists keeps its nodes when the kind changes.
// From then on both own the whole list: a different one is a conflict, and
// one written replaces it. The old kind lives in a group of its own, so that
// no other test meets it.
func TestPoolClassNodeListBecomesOneChoice(t *testing.T) {
	const group, name = "before.example.com", "owned.example.com"
	file, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "base", "crd", "opengpuaas.io_gpupoolclasses.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	crd := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(file, &crd.Object); err != nil {
		t.Fatal(err)
	}
	crd.SetName("gpupoolclasses." + group)
	// nodesSchema changes the node list of a CRD.
	nodesSchema := func(crd *unstructured.Unstructured, change func(nodes map[string]any)) {
		t.Helper()
		versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
		at := []string{"schema", "openAPIV3Schema", "properties", "spec", "properties", "nodes"}
		nodes, found, err := unstructured.NestedMap(versions[0].(map[string]any), at...)
		if err != nil || !found {
			t.Fatalf("no spec.nodes: %v", err)
		}
		change(nodes)
		if err := errors.Join(unstructured.SetNestedMap(versions[0].(map[string]any), nodes, at...), unstructured.SetNestedSlice(crd.Object, versions, "spec", "versions")); err != nil {
			t.Fatal(err)
		}
	}
	var rules any
	nodesSchema(crd, func(nodes map[string]any) {
		rules = nodes["x-kubernetes-validations"]
		delete(nodes, "x-kubernetes-validations")
		nodes["x-kubernetes-list-type"] = "set"
	})
	if err := unstructured.SetNestedField(crd.Object, group, "spec", "group"); err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(ctx, crd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), crd) })

	class := func(nodes ...string) *unstructured.Unstructured {
		out := &unstructured.Unstructured{}
		if err := yaml.Unmarshal([]byte(gitFile(t, name, realModel, theNodes(nodes...))), &out.Object); err != nil {
			t.Fatal(err)
		}
		out.SetAPIVersion(group + "/v1alpha1")
		return out
	}
	git := func(opts []client.ApplyOption, nodes ...string) error {
		return admin.Apply(ctx, client.ApplyConfigurationFromUnstructured(class(nodes...)), append(opts, client.FieldOwner("git"))...)
	}
	nodesNow := func() string {
		t.Helper()
		u := class()
		if err := admin.Get(ctx, client.ObjectKey{Name: name}, u); err != nil {
			t.Fatal(err)
		}
		nodes, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "nodes")
		slices.Sort(nodes)
		return strings.Join(nodes, " ")
	}

	eventually(t, "the old kind is served", func() error {
		return client.IgnoreAlreadyExists(admin.Create(ctx, class("node-b", "node-c"), client.FieldOwner("opengpuaas-portal")))
	})
	if err := git(nil, "node-a", "node-b"); err != nil {
		t.Fatalf("Git's list joins the portal's: %v", err)
	}
	if got := nodesNow(); got != "node-a node-b node-c" {
		t.Fatalf("under the old kind: %s, want the two lists joined", got)
	}

	if err := admin.Get(ctx, client.ObjectKeyFromObject(crd), crd); err != nil {
		t.Fatal(err)
	}
	nodesSchema(crd, func(nodes map[string]any) {
		nodes["x-kubernetes-list-type"], nodes["x-kubernetes-validations"] = "atomic", rules
	})
	if err := admin.Update(ctx, crd); err != nil {
		t.Fatalf("the kind changes: %v", err)
	}
	eventually(t, "Git's old list is a conflict", func() error {
		if err := git([]client.ApplyOption{client.DryRunAll}, "node-a", "node-b"); !apierrors.IsConflict(err) {
			return fmt.Errorf("%v, want a conflict", err)
		}
		return nil
	})
	if got := nodesNow(); got != "node-a node-b node-c" {
		t.Errorf("the change of the kind changed the pool: %s", got)
	}
	if err := git(nil, "node-a", "node-b", "node-c"); err != nil {
		t.Errorf("Git writes the list as it is: %v", err)
	}
	if err := git([]client.ApplyOption{client.ForceOwnership}, "node-a", "node-b"); err != nil {
		t.Errorf("Git takes the list over: %v", err)
	}
	if got := nodesNow(); got != "node-a node-b" {
		t.Errorf("after Git took it over: %s, want its list alone", got)
	}
}
