package portal

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// nodesOffLab keeps the journey A-nodes off the lab.
const nodesOffLab = "it takes real nodes out of the pools that other scenarios use; TestUnmanagedNodeLeavesPoolB covers the cluster side"

// journeyNodes is the cluster behind the node switch in a browser journey: a
// label patch counts at once, and the pool publishes the node by the
// controller's own rule (pools.UnmanagedNodes).
type journeyNodes struct {
	*fakeNodes
	s testServer
}

func (n journeyNodes) Patch(ctx context.Context, token, node string, body []byte) error {
	if err := n.fakeNodes.Patch(ctx, token, node, body); err != nil {
		return err
	}
	var patch metav1.PartialObjectMetadata
	if err := json.Unmarshal(body, &patch); err != nil {
		return err
	}
	n.s.invr.mu.Lock()
	n.s.invr.unmanaged = slices.DeleteFunc(n.s.invr.unmanaged, func(name string) bool { return name == node })
	if patch.Labels[v1alpha1.LabelManaged] == v1alpha1.LabelManagedFalse {
		n.s.invr.unmanaged = append(n.s.invr.unmanaged, node)
	}
	labelled := map[string]bool{}
	for _, name := range n.s.invr.unmanaged {
		labelled[name] = true
	}
	n.s.invr.mu.Unlock()

	n.s.kube.mu.Lock()
	defer n.s.kube.mu.Unlock()
	var held []v1alpha1.GPUReservation
	for _, a := range n.s.kube.assignments {
		held = append(held, *a.DeepCopy())
	}
	// One pool lists every node: each pool of a node publishes the same entry.
	st := &n.s.kube.gpuPools[0].Status
	published, err := pools.UnmanagedNodes(pools.NodeFacts{
		Stored: st.UnmanagedNodes, Cards: []inventory.Card{{Node: node}}, Unmanaged: labelled,
		Reservations: held, ReservationsKnown: true,
		GPUPods: func(name string) ([]string, error) { return n.GPUPods(ctx, token, name) },
	})
	if err != nil {
		return err
	}
	st.UnmanagedNodes = published
	return nil
}

// seedNodeJourney gives the administrator three GPU nodes: one with a
// reservation, one with none, and one outside OpenGPUaaS whose GPUs a pod uses.
func seedNodeJourney(_ *testing.T, s testServer, fx map[string]string) {
	fx["nodeHeld"], fx["nodeFree"], fx["nodeBusy"], fx["pod"] = "node-a", "node-b", "node-c", "ml/train-1"
	seedJourneyReservation(s, fx)
	s.sar.mu.Lock()
	s.sar.rules = append(s.sar.rules, rule{"group:portal-admins", verbPatch, "", resourceNodes, "", ""})
	s.sar.mu.Unlock()
	s.kube.gpuPools = []v1alpha1.GPUPool{poolObject(fx["poolSlice"]), poolObject(fx["poolSecond"])}
	outside(s, fx["nodeBusy"], fx["poolSlice"], &v1alpha1.UnmanagedNodeStatus{Node: fx["nodeBusy"], Phase: v1alpha1.NodePhaseUnmanaged})
	s.srv.SetNodeClient(journeyNodes{fakeNodes: &fakeNodes{pods: map[string][]string{fx["nodeBusy"]: {fx["pod"]}}}, s: s})
}

// nodeJourneyProblem says what is wrong with the cluster after the journey:
// want the free node out and back, then the held one out, each as the
// administrator, no write on the busy node, and the reservation still there.
func nodeJourneyProblem(s testServer, fx map[string]string) string {
	marked, ok := s.srv.nodes.(markingNodes)
	if !ok {
		return "the portal has no node client"
	}
	nodes, ok := marked.NodeClient.(journeyNodes)
	if !ok {
		return "the portal has another node client"
	}
	label := func(node, managed string) patchCall {
		return patchCall{token: tokenRoot, name: node, body: fmt.Sprintf(`{"metadata":{"uid":"uid-%s","labels":{"opengpuaas.io/managed":"%s"}}}`, node, managed)}
	}
	want := []patchCall{label(fx["nodeFree"], "false"), label(fx["nodeFree"], "true"), label(fx["nodeHeld"], "false")}
	if got := nodes.made(); !slices.Equal(got, want) {
		return fmt.Sprintf("want %d label changes, the free node out and back and the held node out; got %d, or others", len(want), len(got))
	}
	if s.kube.get(fx["namespace"], fx["reservation"]) == nil {
		return "the reservation on the node taken out is gone"
	}
	return ""
}

func nodeJourneyCase() journeyCase {
	return journeyCase{seed: seedNodeJourney, verify: func(t *testing.T, s testServer, fx map[string]string) {
		if problem := nodeJourneyProblem(s, fx); problem != "" {
			t.Error(problem)
		}
	}}
}

// TestNodeJourney: the fixture draws the three nodes and records no write, a
// journey that did nothing does not pass, and a switch shows on the page.
func TestNodeJourney(t *testing.T) {
	s := newTestServer(t)
	fx := map[string]string{"namespace": "team-b", "reservation": "ci-reservation", "poolSlice": "pool-a", "poolSecond": "pool-b"}
	seedNodeJourney(t, s, fx)
	page := textOf(nodesSection(t, s))
	for _, want := range []string{"Node node-a", "1 reservation", "Node node-b", "no reservation", "Node node-c", "Not managed"} {
		if !strings.Contains(page, want) {
			t.Errorf("the nodes do not say %q: %s", want, page)
		}
	}
	if nodeJourneyProblem(s, fx) == "" {
		t.Error("a journey that switched no node passes")
	}
	rec := s.adminPost(t, "/admin/nodes/node-a/managed", "root", nodeForm("false", "true"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("take node-a out: %d %s", rec.Code, rec.Body.String())
	}
	if page := textOf(nodesSection(t, s)); !strings.Contains(page, "Leaving OpenGPUaaS - 1 reservation left, last ends") {
		t.Errorf("node-a is not leaving: %s", page)
	}
}
