package controller

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The F13 policies on Node updates: part 3's gpu-stack-node-writes and
// managed-label-protection, part 4's namespace-label-fence widened to nodes,
// and managed-node-delete-protection on Node deletions.
const (
	stackPolicy   = "gpu-stack-node-writes"
	managedPolicy = "managed-label-protection"
	fencePolicy   = "namespace-label-fence"
	deletePolicy  = "managed-node-delete-protection"
)

// byPolicy is the part of a denial that names the refusing policy.
func byPolicy(name string) string { return "ValidatingAdmissionPolicy '" + name + "'" }

// TestPolicySetF13NodeWrites (W22 section 12): the final policy set of
// deploy/base, installed as one, judges Node writes as decided together. An
// administrator, with the portal's scoped token or without it, sets and
// removes opengpuaas.io/managed; the controller writes only its GPU stack
// keys, on nodes outside or marked; the portal's ServiceAccount, a tenant, a
// kubelet and any other ServiceAccount never change opengpuaas.io/managed;
// a kubelet's heartbeat and another platform ServiceAccount's own labels and
// taints pass (owner note, 18 Dec: ordinary node operations keep working). The policy inventory
// is the one of deploy/base and of the operator's rendering, counted from
// those files.
func TestPolicySetF13NodeWrites(t *testing.T) {
	ctx := testCtx(t)

	// Inventory: the policies of the deploy/base kustomization are those the
	// suite installed and the operator renders, each with a Deny binding.
	source := baseKustomizationPolicies(t)
	if len(source) == 0 {
		t.Fatal("deploy/base lists no ValidatingAdmissionPolicy")
	}
	names := make([]string, 0, len(source))
	for name, p := range source {
		names = append(names, name)
		if slices.Contains([]string{stackPolicy, managedPolicy, fencePolicy, deletePolicy}, name) && p.Spec.ParamKind != nil {
			t.Errorf("%s reads parameters: a missing ConfigMap would decide node writes", name)
		}
	}
	slices.Sort(names)
	for _, want := range []string{stackPolicy, managedPolicy, fencePolicy, deletePolicy} {
		if _, ok := source[want]; !ok {
			t.Errorf("deploy/base does not ship %s", want)
		}
	}
	operator := vapNames(t, filepath.Join("..", "operator", "manifests", "base.yaml"))
	if !slices.Equal(operator, names) {
		t.Errorf("the operator renders %d policies %v, deploy/base lists %d %v", len(operator), operator, len(names), names)
	}
	var installed admissionregistrationv1.ValidatingAdmissionPolicyList
	if err := adminClient.List(ctx, &installed, client.MatchingLabels{"app.kubernetes.io/component": "admission-policies"}); err != nil {
		t.Fatal(err)
	}
	var inCluster []string
	for _, p := range installed.Items {
		inCluster = append(inCluster, p.Name)
	}
	slices.Sort(inCluster)
	if !slices.Equal(inCluster, names) {
		t.Errorf("the cluster has %d policies %v, deploy/base lists %d %v", len(inCluster), inCluster, len(names), names)
	}
	var bindings admissionregistrationv1.ValidatingAdmissionPolicyBindingList
	if err := adminClient.List(ctx, &bindings); err != nil {
		t.Fatal(err)
	}
	denies := map[string]bool{}
	for _, b := range bindings.Items {
		if slices.Contains(b.Spec.ValidationActions, admissionregistrationv1.Deny) {
			denies[b.Spec.PolicyName] = true
		}
	}
	for _, name := range names {
		if !denies[name] {
			t.Errorf("policy %s has no Deny binding in the cluster", name)
		}
	}

	// Nodes: one taken out (with the GPU stack switch's marks), one inside,
	// one with no label at all.
	suffix := randomSuffix(t)
	outside := createNode(t, "set-outside-"+suffix, map[string]string{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse,
		v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole, v1alpha1.LabelMIGConfig: "all-3g.40gb", "example.com/other": "a"}).Name
	inside := createNode(t, "set-inside-"+suffix, map[string]string{"example.com/other": "a"}).Name
	bare := createNode(t, "set-bare-"+suffix, nil).Name

	set := func(c client.Client, node string, labels map[string]any) error {
		body, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": labels}})
		if err != nil {
			return err
		}
		return patchNode(ctx, c, node, string(body), client.DryRunAll)
	}
	managed := func(v any) map[string]any { return map[string]any{v1alpha1.LabelManaged: v} }
	other := map[string]any{"example.com/other": "b"}

	// An administrator: through the portal (the scoped token, decision 91)
	// only the managed label; with an unscoped token, as with oc, anything.
	portalAdmin := clientAs(t, labelerIdentity)
	wantAllowed(t, "administrator through the portal takes a node out", set(portalAdmin, inside, managed(v1alpha1.LabelManagedFalse)))
	wantAllowed(t, "administrator through the portal brings a node back", set(portalAdmin, outside, managed(nil)))
	wantAllowed(t, "administrator through the portal sets it on a bare node", set(portalAdmin, bare, managed(v1alpha1.LabelManagedFalse)))
	wantDenied(t, "administrator through the portal, another label", set(portalAdmin, inside, other), byPolicy(fencePolicy))
	wantDenied(t, "administrator through the portal, the GPU stack label",
		set(portalAdmin, outside, map[string]any{v1alpha1.LabelGPUStack: nil}), byPolicy(fencePolicy))
	wantAllowed(t, "administrator takes a node out", set(adminClient, inside, managed(v1alpha1.LabelManagedFalse)))
	wantAllowed(t, "administrator brings a node back", set(adminClient, outside, managed(nil)))
	wantAllowed(t, "administrator, another label", set(adminClient, outside, other))

	// A tenant: no right on nodes at all.
	tenant := clientAs(t, aliceIdentity)
	wantDenied(t, "tenant takes a node out", set(tenant, inside, managed(v1alpha1.LabelManagedFalse)), `cannot patch resource "nodes"`)
	wantDenied(t, "tenant brings a node back", set(tenant, outside, managed(nil)), `cannot patch resource "nodes"`)

	// The portal's ServiceAccount: refused as it is, and by the policy even
	// were RBAC widened (the group system:masters).
	wantDenied(t, "portal ServiceAccount takes a node out", set(clientAs(t, portalIdentity), inside, managed(v1alpha1.LabelManagedFalse)), "")
	portalWide := portalIdentity
	portalWide.Groups = append(slices.Clone(portalIdentity.Groups), "system:masters")
	portalSA := clientAs(t, portalWide)
	wantDenied(t, "portal ServiceAccount with every right takes a node out", set(portalSA, inside, managed(v1alpha1.LabelManagedFalse)), byPolicy(managedPolicy))
	wantDenied(t, "portal ServiceAccount with every right brings a node back", set(portalSA, outside, managed(nil)), byPolicy(managedPolicy))

	// The controller: its GPU stack keys on a node outside, nothing else.
	controller := clientAs(t, controllerIdentity)
	wantAllowed(t, "controller removes the GPU stack label", set(controller, outside, map[string]any{v1alpha1.LabelGPUStack: nil}))
	wantAllowed(t, "controller changes the MIG layout", set(controller, outside, map[string]any{v1alpha1.LabelMIGConfig: "all-disabled"}))
	wantDenied(t, "controller brings a node back", set(controller, outside, managed(nil)), "ValidatingAdmissionPolicy '")
	wantDenied(t, "controller takes a node out", set(controller, inside, managed(v1alpha1.LabelManagedFalse)), "ValidatingAdmissionPolicy '")
	wantDenied(t, "controller, another label of a node outside", set(controller, outside, other), byPolicy(stackPolicy))
	wantDenied(t, "controller, a node inside", set(controller, inside, map[string]any{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole}), byPolicy(stackPolicy))

	// Another platform ServiceAccount (a GPU Operator's): its own labels on
	// every node pass, the managed label never.
	operatorSA := clientAs(t, rest.ImpersonationConfig{
		UserName: "system:serviceaccount:gpu-operator-ns:gpu-operator",
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:gpu-operator-ns", "system:masters"},
	})
	for _, node := range []string{outside, inside, bare} {
		wantAllowed(t, node+": another ServiceAccount's own labels", set(operatorSA, node,
			map[string]any{"nvidia.com/gpu.count": "1", v1alpha1.LabelMIGConfig: "all-1g.10gb"}))
	}
	for _, node := range []string{outside, inside} {
		wantAllowed(t, node+": another ServiceAccount's label and taint", patchNode(ctx, operatorSA, node,
			`{"metadata":{"labels":{"nvidia.com/gpu.present":"true"}},"spec":{"taints":[{"key":"nvidia.com/gpu","effect":"NoSchedule"}]}}`,
			client.DryRunAll))
	}
	wantDenied(t, "another ServiceAccount takes a node out", set(operatorSA, inside, managed(v1alpha1.LabelManagedFalse)), byPolicy(managedPolicy))
	wantDenied(t, "another ServiceAccount brings a node back", set(operatorSA, outside, managed(nil)), byPolicy(managedPolicy))

	// A kubelet: its heartbeat (a status update, no label change) and its
	// own label pass, the managed label never.
	kubelet := clientAs(t, nodeIdentity)
	heartbeat, err := json.Marshal(map[string]any{"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready",
		"status": "True", "reason": "KubeletReady", "lastHeartbeatTime": metav1.Now(), "lastTransitionTime": metav1.Now()}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range []string{outside, inside, bare} {
		wantAllowed(t, node+": kubelet heartbeat", kubelet.Status().Patch(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}},
			client.RawPatch(types.MergePatchType, heartbeat), client.DryRunAll))
	}
	wantAllowed(t, "kubelet's own label", set(kubelet, inside, map[string]any{"example.com/kubelet": "x"}))
	wantDenied(t, "kubelet brings its node back", set(kubelet, outside, managed(nil)), byPolicy(managedPolicy))
	// Nor by deleting it to register it again without the label (security
	// review M1 of the F13 fixes); an administrator still deletes it.
	deleteNode := func(c client.Client, node string) error {
		return c.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}, client.DryRunAll)
	}
	wantDenied(t, "kubelet deletes a node outside", deleteNode(kubelet, outside), byPolicy(deletePolicy))
	wantAllowed(t, "kubelet deletes a node without the label", deleteNode(kubelet, inside))
	wantAllowed(t, "administrator deletes a node outside", deleteNode(adminClient, outside))
}

// baseKustomizationPolicies returns the ValidatingAdmissionPolicies the
// deploy/base kustomization ships: the files its policies directory lists.
func baseKustomizationPolicies(t *testing.T) map[string]*admissionregistrationv1.ValidatingAdmissionPolicy {
	t.Helper()
	base := filepath.Join("..", "..", "deploy", "base")
	if !slices.Contains(kustomizationResources(t, base), "policies") {
		t.Fatal("deploy/base/kustomization.yaml does not list policies")
	}
	out := map[string]*admissionregistrationv1.ValidatingAdmissionPolicy{}
	dir := filepath.Join(base, "policies")
	for _, r := range kustomizationResources(t, dir) {
		objs, err := decodeManifests(filepath.Join(dir, r))
		if err != nil {
			t.Fatalf("policies resource %s: %v", r, err)
		}
		for _, obj := range objs {
			if p, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicy); ok {
				out[p.Name] = p
			}
		}
	}
	return out
}

// kustomizationResources returns the resources of dir/kustomization.yaml.
func kustomizationResources(t *testing.T, dir string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var k struct {
		Resources []string `json:"resources"`
	}
	if err := utilyaml.Unmarshal(raw, &k); err != nil {
		t.Fatalf("%s/kustomization.yaml: %v", dir, err)
	}
	return k.Resources
}

// vapNames returns the sorted names of the ValidatingAdmissionPolicies in
// the multi-document YAML file path, whatever its other kinds.
func vapNames(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	reader := utilyaml.NewYAMLReader(bufio.NewReader(f))
	var names []string
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if len(bytes.TrimSpace(doc)) == 0 {
			continue
		}
		var head struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := utilyaml.Unmarshal(doc, &head); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		if head.Kind == "ValidatingAdmissionPolicy" {
			names = append(names, head.Metadata.Name)
		}
	}
	slices.Sort(names)
	return names
}
