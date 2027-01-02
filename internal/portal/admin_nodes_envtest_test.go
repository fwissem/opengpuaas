//go:build envtest

// The node switch against a real API server (W22-F13-INTEGRATION-01 sections
// 11 and 12). Run with KUBEBUILDER_ASSETS set:
//
//	go test -tags envtest -run TestNodePatch ./internal/portal/
package portal

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestNodePatchRefusedOnRecreatedNode: the label patch the portal sends,
// with the administrator's own token through UserNodeClient, carries the
// confirmed node's UID. The API server applies it to that node, also after
// an unrelated change of the node (no resourceVersion lock), and refuses it
// on a node deleted and created again with the same name, leaving the new
// node untouched; the refusal is one the switch shows as "confirm again".
// A tenant's token is refused by the cluster although the client is built
// from the portal's own, all-powerful, configuration: only the token passed
// is ever sent.
func TestNodePatchRefusedOnRecreatedNode(t *testing.T) {
	tokens := filepath.Join(t.TempDir(), "tokens.csv")
	if err := os.WriteFile(tokens, []byte("admin-token,node-admin,1,\"system:masters\"\ntenant-token,alice,2,\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := &envtest.Environment{BinaryAssetsDirectory: os.Getenv("KUBEBUILDER_ASSETS")}
	env.ControlPlane.GetAPIServer().Configure().Append("token-auth-file", tokens)
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest (is KUBEBUILDER_ASSETS set?): %v", err)
	}
	t.Cleanup(func() {
		// On Windows envtest cannot signal its servers; hack/envtest-owned.sh stops them.
		if err := env.Stop(); err != nil {
			t.Logf("stop envtest: %v", err)
		}
	})
	cfg.Timeout = 30 * time.Second
	ctx := t.Context()
	admin := kubernetes.NewForConfigOrDie(cfg)
	nodes := UserNodeClient(cfg)
	const name = "gpu-node-1"
	create := func() *corev1.Node {
		t.Helper()
		n, err := admin.CoreV1().Nodes().Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	label := func() (string, bool) {
		t.Helper()
		n, err := admin.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		v, ok := n.Labels[v1alpha1.LabelManaged]
		return v, ok
	}

	first := create()
	facts, err := nodes.Node(ctx, "admin-token", name)
	if err != nil || facts.UID != first.UID {
		t.Fatalf("Node with the admin's token: %+v %v, want uid %s", facts, err, first.UID)
	}
	// An unrelated change after the confirmation read: no conflict.
	first.Labels = map[string]string{"unrelated": "x"}
	if _, err := admin.CoreV1().Nodes().Update(ctx, first, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := nodes.Patch(ctx, "admin-token", name, nodeLabelPatch(facts.UID, v1alpha1.LabelManagedFalse)); err != nil {
		t.Fatalf("patch of the confirmed node after an unrelated change: %v", err)
	}
	if v, _ := label(); v != v1alpha1.LabelManagedFalse {
		t.Fatalf("label %q after the patch, want false", v)
	}

	// A tenant's token: the cluster refuses, nothing changes.
	err = nodes.Patch(ctx, "tenant-token", name, nodeLabelPatch(facts.UID, labelTrue))
	if !apierrors.IsForbidden(err) {
		t.Errorf("patch with a tenant's token: %v, want Forbidden", err)
	}
	if v, _ := label(); v != v1alpha1.LabelManagedFalse {
		t.Errorf("label %q after the tenant's patch, want false", v)
	}

	// Deleted and created again with the same name: the old confirmation's
	// patch is refused by the API server.
	if err := admin.CoreV1().Nodes().Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	second := create()
	if second.UID == first.UID {
		t.Fatal("the recreated node has the same uid")
	}
	err = nodes.Patch(ctx, "admin-token", name, nodeLabelPatch(first.UID, v1alpha1.LabelManagedFalse))
	if err == nil {
		t.Fatal("the API server applied a patch confirmed for the deleted node to the new one")
	}
	t.Logf("the API server's refusal: %v (reason %s)", err, apierrors.ReasonForError(err))
	if !uidRefused(err) {
		t.Errorf("the refusal %v is not recognised as a recreated node", err)
	}
	if v, ok := label(); ok {
		t.Errorf("the new node got the label %q", v)
	}
	// The new node, confirmed afresh, is switched.
	if err := nodes.Patch(ctx, "admin-token", name, nodeLabelPatch(second.UID, v1alpha1.LabelManagedFalse)); err != nil {
		t.Errorf("patch of the new node with its own uid: %v", err)
	}
}
