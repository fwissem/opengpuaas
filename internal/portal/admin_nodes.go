package portal

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The node switch of Pools and cards (decision 91, F13 part 4): per GPU node
// one switch "Managed by OpenGPUaaS", which writes only the node label
// opengpuaas.io/managed (v1alpha1.LabelManaged), with the administrator's OWN
// token, as the Namespaces page writes namespace labels (decision 24). The
// portal's ServiceAccount writes no node. Both ways go through a
// confirmation page; bringing a node back is refused while pods use its
// device-plugin GPUs, read live with the administrator's token, never from the
// GPUPool status (decision 89, security review S1).
const (
	routeAdminNode = "/admin/nodes/{node}/managed"
	resourceNodes  = "nodes"
	kindNode       = "Node"
	formManaged    = "managed"
	nodesCard      = routeAdminPools + "#nodes"
	backNodesText  = "Back to the nodes"
	// guideNodes is the guide's section on using a node outside OpenGPUaaS.
	guideNodes = routeAdminGuide + "#nodes-outside-opengpuaas"
	// reasonAdminNodeUnmanaged and reasonAdminNodeManaged record a switch,
	// on the Node (cluster-scoped: the event lives in the default namespace).
	reasonAdminNodeUnmanaged = "AdminNodeUnmanaged"
	reasonAdminNodeManaged   = "AdminNodeManaged"
	labelTrue                = "true"

	textNodesNotAllowed = "Only an administrator who may change nodes switches them here. The portal uses your own rights."
)

// NodeClient reads the GPU nodes and labels them with token, the
// administrator's own access token: the whole GPUs a node advertises (the
// device plugin's nvidia.com/gpu), the pods on it that use a device-plugin
// GPU (whole, shared or a MIG device), and the
// merge patch of its label.
type NodeClient interface {
	Node(ctx context.Context, token, node string) (NodeFacts, error)
	GPUPods(ctx context.Context, token, node string) ([]string, error)
	Patch(ctx context.Context, token, node string, patch []byte) error
}

// NodeFacts is what the switch reads of a node: its UID, the identity the
// confirmation carries to the write (W22 section 11), and the whole GPUs it
// advertises (the device plugin's nvidia.com/gpu).
type NodeFacts struct {
	UID  types.UID
	GPUs int64
}

// formStack carries the setting switchGPUStack the confirmation was drawn
// under: on, off or unknown.
const formStack = "stack"

// nodeLabelPatch is the merge patch of the label to to. Its metadata.uid is
// the node the administrator confirmed: the API server refuses the patch on
// another object of the same name (W22 section 11, proven by
// TestNodePatchRefusedOnRecreatedNode), while a status change of the same
// node does not conflict, as a resourceVersion would.
func nodeLabelPatch(uid types.UID, to string) []byte {
	type meta struct {
		UID    types.UID         `json:"uid"`
		Labels map[string]string `json:"labels"`
	}
	b, err := json.Marshal(struct {
		Metadata meta `json:"metadata"`
	}{meta{UID: uid, Labels: map[string]string{v1alpha1.LabelManaged: to}}})
	if err != nil {
		panic(err) // strings only: cannot fail
	}
	return b
}

// gpuStackSetting is the controller's setting switchGPUStack (decision 90),
// read from its one source, the policy parameters: on, off, or unknown when
// they cannot be read or the value is invalid (the controller then keeps a
// last valid value the portal cannot see).
type gpuStackSetting string

const (
	stackOn      gpuStackSetting = "on"
	stackOff     gpuStackSetting = "off"
	stackUnknown gpuStackSetting = "unknown"
)

// stackSettingOf reads switchGPUStack from params, nil when they could not be
// read.
func stackSettingOf(params map[string]string) gpuStackSetting {
	if params == nil {
		return stackUnknown
	}
	on, err := pools.ParseSwitchGPUStack(params[pools.ParamSwitchGPUStack])
	switch {
	case err != nil:
		return stackUnknown
	case on:
		return stackOn
	}
	return stackOff
}

// stackSettingFrom is the setting in the policy parameters data, read with
// err: unknown when the portal reads none (--policy-params empty) or they
// cannot be read.
func (s *Server) stackSettingFrom(data map[string]string, err error) gpuStackSetting {
	if s.cfg.PolicyParams.Name == "" || err != nil {
		return stackUnknown
	}
	if data == nil {
		data = map[string]string{}
	}
	return stackSettingOf(data)
}

// gpuStackSetting reads the setting now, as the confirmation and the write do.
func (s *Server) gpuStackSetting(ctx context.Context) gpuStackSetting {
	data, err := s.readParams(ctx)
	if err != nil && !apierrors.IsNotFound(err) {
		s.log.Warn("the policy parameters cannot be read; the node switch promises no GPU setup change", "error", err)
	}
	return s.stackSettingFrom(data, err)
}

// The words of the setting.
const (
	stackOffWords     = "switching GPU setups is off in the settings"
	stackUnknownWords = "the settings cannot be read now"
)

// stepWords say a step of the GPU stack switch (decision 90) in words.
var stepWords = map[v1alpha1.GPUStackStep]string{
	v1alpha1.GPUStackDRAPluginOff:    "switching to whole cards, the DRA driver leaving the node",
	v1alpha1.GPUStackMIGOff:          "switching to whole cards, MIG being turned off",
	v1alpha1.GPUStackDevicePluginOn:  "switching to whole cards, the device plugin starting",
	v1alpha1.GPUStackWholeCards:      "on whole cards",
	v1alpha1.GPUStackDevicePluginOff: "going back to the pools, the device plugin stopping",
	v1alpha1.GPUStackMIGRestore:      "going back to the pools, the MIG layout being restored",
	v1alpha1.GPUStackDRAPluginOn:     "going back to the pools, the DRA driver returning to the node",
}

func stepText(step v1alpha1.GPUStackStep) string {
	return cmp.Or(stepWords[step], string(step))
}

// stackLine says where a node's GPU setup stands (W22 sections 6 and 13):
// from the step and message the controller publishes and the setting set.
// Whole GPUs are promised only once the controller publishes WholeCards;
// gpus are those the node advertises, else its cards (0: not known). A
// managed node with no step has no line.
func stackLine(managed bool, st *v1alpha1.UnmanagedNodeStatus, set gpuStackSetting, gpus int64) string {
	var step v1alpha1.GPUStackStep
	var msg string
	if st != nil {
		step, msg = st.GPUStack, st.GPUStackMessage
	}
	switch {
	case step == v1alpha1.GPUStackWholeCards && msg == "":
		return outsideLine(gpus)
	case step != "" && set == stackOff:
		line := "GPU setup switch paused while " + stepText(step) + ": " + stackOffWords + ", so nothing changes on the node until it is on again."
		if msg != "" {
			line += " Last problem: " + msg
		}
		return line
	case step != "" && msg != "":
		return "GPU setup switch stopped while " + stepText(step) + ": " + msg
	case step != "" && set == stackUnknown:
		return "GPU setup: " + stepText(step) + ". Whether it goes on is not known: " + stackUnknownWords + "."
	case step != "":
		return "GPU setup: " + stepText(step) + "."
	case managed:
		return ""
	case set == stackOff:
		return "OpenGPUaaS does not change its GPU setup: " + stackOffWords + "."
	case set == stackUnknown:
		return "Whether OpenGPUaaS changes its GPU setup is not known: " + stackUnknownWords + "."
	case st != nil && st.Phase == v1alpha1.NodePhaseDraining:
		return "Its GPU setup changes to whole cards once the last reservation ends."
	}
	return "Waiting for OpenGPUaaS to change its GPU setup to whole cards."
}

// nodesIntro is the Nodes section's sentence under the setting set.
func nodesIntro(set gpuStackSetting) string {
	const out = "Every GPU node is in OpenGPUaaS until you take it out. A node taken out leaves its pools"
	switch set {
	case stackOn:
		return out + "; once its last reservation ends, OpenGPUaaS switches its GPU setup to whole cards for other applications."
	case stackOff:
		return out + ". OpenGPUaaS does not change its GPU setup: " + stackOffWords + "."
	}
	return out + ". Whether OpenGPUaaS then changes its GPU setup is not known: " + stackUnknownWords + "."
}

// UserNodeClient reads and patches through a client made for each call from
// base without any of its credentials, as UserNamespacePatcher does,
// carrying token only. The token is never kept.
func UserNodeClient(base *rest.Config) NodeClient { return userNodes{base: base} }

type userNodes struct{ base *rest.Config }

func (c userNodes) client(token string) (corev1client.CoreV1Interface, error) {
	if token == "" {
		// The anonymous copy would send the request unauthenticated.
		return nil, errors.New("no token for the administrator's request")
	}
	cfg := rest.AnonymousClientConfig(c.base)
	cfg.BearerToken = token
	cs, err := corev1client.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("client for the administrator's token: %w", err)
	}
	return cs, nil
}

func (c userNodes) Node(ctx context.Context, token, node string) (NodeFacts, error) {
	cs, err := c.client(token)
	if err != nil {
		return NodeFacts{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, patchTimeout)
	defer cancel()
	n, err := cs.Nodes().Get(ctx, node, metav1.GetOptions{})
	if err != nil {
		return NodeFacts{}, err
	}
	q := n.Status.Allocatable[inventory.ResourceGPU]
	return NodeFacts{UID: n.UID, GPUs: q.Value()}, nil
}

func (c userNodes) GPUPods(ctx context.Context, token, node string) ([]string, error) {
	cs, err := c.client(token)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, patchTimeout)
	defer cancel()
	list, err := cs.Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("spec.nodeName", node).String()})
	if err != nil {
		return nil, err
	}
	return inventory.GPUPods(list.Items), nil
}

func (c userNodes) Patch(ctx context.Context, token, node string, patch []byte) error {
	cs, err := c.client(token)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, patchTimeout)
	defer cancel()
	_, err = cs.Nodes().Patch(ctx, node, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: eventComponent})
	return err
}

// SetNodeClient sets how the node switch reads and labels nodes; without one
// the nodes show without a switch and the switch answers 503.
func (s *Server) SetNodeClient(c NodeClient) {
	if c == nil {
		s.nodes = nil
		return
	}
	s.nodes = markingNodes{NodeClient: c}
}

// markingNodes marks the request before the label patch, as markingKube
// does for the portal's own writes.
type markingNodes struct{ NodeClient }

func (m markingNodes) Patch(ctx context.Context, token, node string, patch []byte) error {
	markWrite(ctx)
	return m.NodeClient.Patch(ctx, token, node, patch)
}

// nodeRow is a GPU node on Pools and cards.
type nodeRow struct {
	Name string
	// Managed: the label is not false.
	Managed bool
	// Cards are the node's cards in the pools, Pools their titles.
	Cards int
	Pools string
	// Reservations are the reservations holding a device on the node.
	Reservations int
	// Outside is the greyed card's line and Phase where the node stands, in
	// words; both empty for a managed node with nothing published.
	Outside, Phase string
	// outsideCards are its cards seen outside OpenGPUaaS; st its published
	// entry, nil for none.
	outsideCards int
	st           *v1alpha1.UnmanagedNodeStatus
}

// Line says what a managed node holds: its cards and pools, its reservations.
func (n nodeRow) Line() string {
	line := plural(n.Cards, "card")
	if n.Pools != "" {
		line += " in " + n.Pools
	}
	if n.Reservations == 0 {
		return line + "; no reservation"
	}
	return line + "; " + plural(n.Reservations, "reservation")
}

// From is the switch's state as the form carries it.
func (n nodeRow) From() string { return managedValue(n.Managed) }

func managedValue(managed bool) string {
	if managed {
		return labelTrue
	}
	return v1alpha1.LabelManagedFalse
}

// gpuNodes are the GPU nodes of the listed pools, sorted: those of their
// cards, managed or outside OpenGPUaaS, and those of their published
// status.unmanagedNodes (a node outside whose slices are gone); set is the
// setting switchGPUStack.
func gpuNodes(inv *InventoryView, objs []v1alpha1.GPUPool, listed []string, gas []v1alpha1.GPUReservation, now time.Time, set gpuStackSetting) []nodeRow {
	rows := map[string]*nodeRow{}
	titles := map[string][]string{}
	row := func(node, title string) *nodeRow {
		r, ok := rows[node]
		if !ok {
			r = &nodeRow{Name: node, Managed: !inv.outside[node]}
			rows[node] = r
		}
		if title != "" && !slices.Contains(titles[node], title) {
			titles[node] = append(titles[node], title)
		}
		return r
	}
	for _, pv := range inv.Pools {
		for _, c := range pv.Cards {
			if c.node != "" {
				row(c.node, readableName(pv.ReadableName)).Cards++
			}
		}
		if cp, ok := inv.catalog.Pool(pv.Name); ok && cp.Inventory != nil {
			for _, c := range cp.Inventory.Unmanaged {
				if c.Node != "" {
					row(c.Node, readableName(pv.ReadableName)).outsideCards++
				}
			}
		}
	}
	for i := range objs {
		if !slices.Contains(listed, objs[i].Name) {
			continue
		}
		for j := range objs[i].Status.UnmanagedNodes {
			st := &objs[i].Status.UnmanagedNodes[j]
			// Every pool publishes the same entry for a node (review C2).
			if r := row(st.Node, ""); r.st == nil {
				r.st = st
			}
		}
	}
	out := make([]nodeRow, 0, len(rows))
	for _, node := range slices.Sorted(maps.Keys(rows)) {
		r := rows[node]
		r.Pools = strings.Join(titles[node], " and ")
		r.Reservations = len(nodeHolders(node, gas))
		r.Phase = nodePhase(r.Managed, r.st, now)
		if r.Phase != "" {
			r.Outside = stackLine(r.Managed, r.st, set, int64(r.outsideCards))
		}
		out = append(out, *r)
	}
	return out
}

// nodeHolders are the reservations holding a device on node, by the node or
// the driver's resource pool they record. shortcut: one reserved before
// status.node and status.resourcePool existed is not counted here; the
// published Draining entry counts it once the node is out (decision 89).
func nodeHolders(node string, gas []v1alpha1.GPUReservation) []v1alpha1.GPUReservation {
	var out []v1alpha1.GPUReservation
	for i := range gas {
		ga := &gas[i]
		switch ga.Status.Phase {
		case v1alpha1.PhaseReserved, v1alpha1.PhaseReleasing, v1alpha1.PhaseExpired:
		default:
			continue
		}
		if ga.Status.Device != "" && (ga.Status.Node == node || ga.Status.ResourcePool == node) {
			out = append(out, *ga)
		}
	}
	return out
}

// nodePhase is where a node stands, in words: leaving, outside, or coming
// back while pods use its GPUs (any device-plugin name, inventory.GPUPods); "" for a managed node.
func nodePhase(managed bool, st *v1alpha1.UnmanagedNodeStatus, now time.Time) string {
	switch {
	case !managed && st != nil && st.Phase == v1alpha1.NodePhaseDraining:
		left := "Leaving OpenGPUaaS - " + plural(int(st.Reservations), "reservation") + " left"
		switch {
		case st.LastEnd == nil:
			return left + ", with no end date"
		case !st.LastEnd.After(now):
			return left + ", being released"
		}
		return left + ", last ends " + st.LastEnd.UTC().Format(timeFormat)
	case !managed:
		return "Not managed"
	case st != nil && st.Phase == v1alpha1.NodePhaseReturning && st.GPUPods > 0:
		return "Coming back - waiting for " + plural(int(st.GPUPods), "pod") + " to stop"
	case st != nil && st.Phase == v1alpha1.NodePhaseReturning:
		// No pod left: the switch back of its GPU setup is not done yet.
		return "Coming back"
	}
	return ""
}

// outsideLine is the greyed card's line for a node with gpus whole GPUs
// (0: not known).
func outsideLine(gpus int64) string {
	if gpus <= 0 {
		return "Not managed - its whole GPUs are for other applications"
	}
	return "Not managed - " + plural(int(gpus), "whole GPU") + " for other applications"
}

// nodeRows fills Pools and cards' nodes for id under the setting set: the
// switch is offered when id may patch nodes (the cached review; the
// confirmation and the write ask afresh), and a node the controller switched
// to whole cards counts them as the administrator's token reads them, else
// its cards. why says why no switch is offered.
func (s *Server) nodeRows(r *http.Request, id auth.Identity, inv *InventoryView, objs []v1alpha1.GPUPool, gas []v1alpha1.GPUReservation,
	set gpuStackSetting) (rows []nodeRow, why string) {
	rows = gpuNodes(inv, objs, s.cfg.Pools, gas, s.now(), set)
	ctx := r.Context()
	if s.nodes == nil {
		return rows, "Switching nodes is not set up on this portal."
	}
	ok, err := s.checker.Can(ctx, id, verbPatch, "", resourceNodes, "", "")
	switch {
	case err != nil:
		s.log.Warn("access review failed: the nodes are drawn without their switch", "user", id.User, "error", err)
		why = "Your rights cannot be checked now, so the switches are not shown."
	case !ok:
		why = textNodesNotAllowed
	}
	token, err := s.authn.Token(r)
	if err != nil {
		return rows, why
	}
	for i := range rows {
		if st := rows[i].st; st == nil || st.GPUStack != v1alpha1.GPUStackWholeCards || st.GPUStackMessage != "" {
			continue
		}
		facts, err := s.nodes.Node(ctx, token, rows[i].Name)
		gpus := facts.GPUs
		if err != nil {
			s.log.Warn("reading a node's whole GPUs with the administrator's token failed", "node", rows[i].Name,
				"reason", apierrors.ReasonForError(err), "message", apiMessage(err))
		}
		if gpus > 0 {
			rows[i].Outside = outsideLine(gpus)
		}
	}
	return rows, why
}

// nodeHolder is a reservation left on a node, and when it ends in words; UID
// goes on its delete link, as on every other.
type nodeHolder struct{ Namespace, Name, UID, Ends string }

// nodeSwitchPage is the confirmation of a switch of Node to Off (taken out)
// or back, drawn from the state From.
type nodeSwitchPage struct {
	Node, From string
	Off        bool
	// Effects say what happens, Holders follow them (taking a node out),
	// Setup says what changes on the node, Undo whether it can be undone.
	Effects     []string
	Holders     []nodeHolder
	Setup, Undo string
	Verb        string
	// Refusal replaces the form: why the node cannot come back now; Pods
	// are the pods that use its device-plugin GPUs.
	Refusal string
	Pods    []string
	// UID is the node confirmed, Stack the setting switchGPUStack the page
	// was drawn under; the form carries both to the write.
	UID   types.UID
	Stack gpuStackSetting
}

// nodeSwitch checks a switch of the route's node to to ("" on a confirmation
// page: the other state) for id, as the confirmation and the write both do,
// and reads what the confirmation shows; it writes the refusal and returns
// false otherwise. review is a fresh access review.
func (s *Server) nodeSwitch(w http.ResponseWriter, r *http.Request, id auth.Identity, review accessReview, to string) (*nodeSwitchPage, bool) {
	ctx := r.Context()
	node := r.PathValue("node")
	refuse := func(code int, title, msg string) (*nodeSwitchPage, bool) {
		s.adminRefuse(w, r, id, nodesCard, backNodesText, code, title, msg)
		return nil, false
	}
	if s.nodes == nil {
		s.log.Error("node switch refused: no node client configured")
		s.refuseUnavailable(w, r)
		return nil, false
	}
	notGPU := "Node " + shorten(node, 64) + " is not a GPU node of OpenGPUaaS. Nothing was changed."
	if len(validation.IsDNS1123Subdomain(node)) > 0 {
		return refuse(http.StatusNotFound, "No such node", notGPU)
	}
	if to != "" && to != labelTrue && to != v1alpha1.LabelManagedFalse {
		return refuse(http.StatusBadRequest, invalidTitle, "Managed by OpenGPUaaS is true or false. Nothing was changed.")
	}
	ok, err := review(ctx, id, verbPatch, "", resourceNodes, "", node)
	if err != nil {
		s.log.Error("access review failed", "user", id.User, "error", err)
		s.refuseUnavailable(w, r)
		return nil, false
	}
	if !ok {
		s.log.Info("node switch refused: the administrator may not patch the node", "user", id.User, "node", node)
		return refuse(http.StatusForbidden, "Not allowed",
			"You cannot switch this node. The portal uses your own rights, and this needs an administrator who may change nodes. Nothing was changed.")
	}
	inv, err := s.inventory.View(ctx, false)
	if err != nil {
		s.log.Error("inventory failed", "error", err)
		s.refuseUnavailable(w, r)
		return nil, false
	}
	var objs v1alpha1.GPUPoolList
	var gas v1alpha1.GPUReservationList
	if err := errors.Join(s.kube.List(ctx, &objs), s.kube.List(ctx, &gas)); err != nil {
		s.log.Error("reading the pools and reservations for the node switch failed", "error", err)
		s.refuseUnavailable(w, r)
		return nil, false
	}
	set := s.gpuStackSetting(ctx)
	rows := gpuNodes(inv, objs.Items, s.cfg.Pools, gas.Items, s.now(), set)
	i := slices.IndexFunc(rows, func(n nodeRow) bool { return n.Name == node })
	if i < 0 {
		return refuse(http.StatusNotFound, "No such node", notGPU)
	}
	row := rows[i]
	// The node's identity now, read with the administrator's own token.
	token, err := s.authn.Token(r)
	if err != nil {
		s.refuseAuth(w, r, err)
		return nil, false
	}
	facts, err := s.nodes.Node(ctx, token, node)
	switch {
	case apierrors.IsNotFound(err):
		return refuse(http.StatusNotFound, "No such node", goneText(node))
	case apierrors.IsForbidden(err):
		s.log.Info("node switch refused: the administrator may not read the node", "user", id.User, "node", node, "message", apiMessage(err))
		return refuse(http.StatusForbidden, "Not allowed", "Your rights do not let you read the node, so its switch cannot be confirmed. Nothing was changed.")
	case err != nil:
		s.log.Error("reading the node with the administrator's token failed", "user", id.User, "node", node,
			"reason", apierrors.ReasonForError(err), "message", apiMessage(err))
		s.refuseUnavailable(w, r)
		return nil, false
	}
	// The label as it is now, not as the cached inventory last read it.
	outsideNow, _, err := inventory.ReadUnmanagedNodes(ctx, s.inventory.reader)
	if err != nil {
		s.log.Error("reading the nodes outside OpenGPUaaS failed", "error", err)
		s.refuseUnavailable(w, r)
		return nil, false
	}
	row.Managed = !outsideNow[node]
	if to == "" {
		to = managedValue(!row.Managed)
	}
	page := &nodeSwitchPage{Node: node, From: row.From(), Off: to == v1alpha1.LabelManagedFalse, UID: facts.UID, Stack: set}
	if page.Off {
		s.offPage(page, row, gas.Items, set)
	} else {
		s.backPage(ctx, id, token, page, row.st, set)
	}
	return page, true
}

// goneText refuses a switch of a node that no longer exists.
func goneText(node string) string {
	return "Node " + shorten(node, 64) + " no longer exists. Nothing was changed."
}

// offPage fills the confirmation of taking row's node out under the setting
// set: what stops, the reservations left and the last end, what happens to
// its GPU setup.
func (s *Server) offPage(page *nodeSwitchPage, row nodeRow, gas []v1alpha1.GPUReservation, set gpuStackSetting) {
	stops := "No new reservation is placed on it."
	if row.Cards > 0 {
		stops = "No new reservation is placed on its " + plural(row.Cards, "card")
		if row.Pools != "" {
			stops += "; it leaves " + row.Pools
		}
		stops += "."
	}
	page.Effects = []string{stops}
	var last time.Time
	endless := 0
	holders := nodeHolders(page.Node, gas)
	// By end, the endless last, then by namespace and name: the store's
	// list order is no order.
	slices.SortFunc(holders, func(a, b v1alpha1.GPUReservation) int {
		ea, na := reservation.End(&a)
		eb, nb := reservation.End(&b)
		switch {
		case na != nb && na:
			return 1
		case na != nb:
			return -1
		case !na && !ea.Equal(eb):
			return ea.Compare(eb)
		}
		return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
	})
	for _, ga := range holders {
		h := nodeHolder{Namespace: ga.Namespace, Name: ga.Name, UID: string(ga.UID), Ends: "no end date"}
		if end, never := reservation.End(&ga); never {
			endless++
		} else {
			h.Ends = "ends " + end.UTC().Format(timeFormat)
			if end.After(last) {
				last = end
			}
		}
		page.Holders = append(page.Holders, h)
	}
	switch {
	case len(page.Holders) == 0:
		page.Effects = append(page.Effects, "No reservation runs on it now.")
	case endless == 1:
		page.Effects = append(page.Effects, plural(len(page.Holders), "reservation")+" left run to their end; one has no end date. Delete it below to free the node.")
	case endless > 1:
		page.Effects = append(page.Effects, plural(len(page.Holders), "reservation")+" left run to their end; "+strconv.Itoa(endless)+
			" have no end date. Delete them below to free the node.")
	default:
		page.Effects = append(page.Effects, plural(len(page.Holders), "reservation")+" left run to their end; the last ends "+
			last.UTC().Format(timeFormat)+". Delete one now to free the node sooner.")
	}
	switch set {
	case stackOn:
		page.Setup = "Once the last reservation ends, OpenGPUaaS switches the node's GPU setup to whole cards for other applications (MIG off), which needs one reboot of the node on some clouds."
	case stackOff:
		page.Setup = "OpenGPUaaS does not change the node's GPU setup: " + stackOffWords + " (switchGPUStack). Its GPU setup stays as it is."
	default:
		page.Setup = "Whether OpenGPUaaS then changes the node's GPU setup is not known: " + stackUnknownWords + ", so nothing is promised about it."
	}
	page.Undo = "It can be undone: bring the node back once no pod uses its GPUs."
	page.Verb = "Take out of OpenGPUaaS"
}

// backPage fills the confirmation of bringing page's node back under the
// setting set, from the switch st the controller publishes, or its refusal
// while pods use its GPUs (any device-plugin name), read with the administrator's token (E13:
// unreadable is no "none").
func (s *Server) backPage(ctx context.Context, id auth.Identity, token string, page *nodeSwitchPage, st *v1alpha1.UnmanagedNodeStatus, set gpuStackSetting) {
	page.Effects = []string{"The node rejoins its pools."}
	var step v1alpha1.GPUStackStep
	if st != nil {
		step = st.GPUStack
	}
	switch {
	case step == "":
		page.Setup = "OpenGPUaaS has published no change of the node's GPU setup, so none is undone."
	case set == stackOn:
		page.Setup = "First OpenGPUaaS puts its GPU setup back to its MIG layout, which needs one reboot of the node on some clouds."
		if step == v1alpha1.GPUStackWholeCards {
			page.Setup += " Its whole GPUs stop being offered to other applications."
		}
	case set == stackOff:
		page.Setup = "OpenGPUaaS changed its GPU setup (now " + stepText(step) + ") and " + stackOffWords +
			": it does not put the MIG layout back, so the node's cards return to the pools only once the setting is on again."
	default:
		page.Setup = "OpenGPUaaS changed its GPU setup (now " + stepText(step) + "); whether it puts the MIG layout back is not known: " + stackUnknownWords + "."
	}
	page.Undo = "It can be undone: take the node out again."
	page.Verb = "Bring back to OpenGPUaaS"
	pods, err := s.nodes.GPUPods(ctx, token, page.Node)
	switch {
	case err != nil:
		s.log.Warn("reading the pods on a node with the administrator's token failed", "user", id.User, "node", page.Node,
			"reason", apierrors.ReasonForError(err), "message", apiMessage(err))
		page.Refusal = "Not possible now: the pods on the node cannot be read with your rights, so whether they use its GPUs is not known. Nothing was changed."
	case len(pods) > 0:
		page.Refusal = "Not possible yet: " + plural(len(pods), "pod") + " use the node's GPUs. Stop them, then try again. Nothing was changed."
		page.Pods = pods
	}
}

// handleAdminNodeConfirm is GET on the switch's route: the confirmation of
// ?managed= (the other state when absent), after the same checks as the
// write. It writes nothing.
func (s *Server) handleAdminNodeConfirm(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	page, ok := s.nodeSwitch(w, r, id, s.checker.CanFresh, r.URL.Query().Get(formManaged))
	if ok {
		s.renderNodeSwitch(w, r, id, http.StatusOK, page)
	}
}

func (s *Server) renderNodeSwitch(w http.ResponseWriter, r *http.Request, id auth.Identity, code int, page *nodeSwitchPage) {
	// managedValue(!page.Off) is the switch's target: nothing to confirm
	// when the node is there already.
	if page.From != managedValue(!page.Off) {
		data, ok := s.adminPage(w, r, id, "pools")
		if !ok {
			return
		}
		data.AdminN = page
		s.renderStatus(w, r, code, "admin_node", data)
		return
	}
	redirectDone(w, r, nodesCard, "no-change")
}

// handleAdminNodeSwitch writes the node's label with the administrator's own
// token, after the fresh review, the confirmation, the lock on the state
// the confirmation showed and, to bring it back, no pod on its device-plugin
// GPUs.
func (s *Server) handleAdminNodeSwitch(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	if !s.allowWrite(w, r, id) {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.refuseBadForm(w, r)
		return
	}
	to := r.PostForm.Get(formManaged)
	if to == "" {
		s.adminRefuse(w, r, id, nodesCard, backNodesText, http.StatusBadRequest, invalidTitle, "Managed by OpenGPUaaS is true or false. Nothing was changed.")
		return
	}
	page, ok := s.nodeSwitch(w, r, id, fresh.CanFresh, to)
	if !ok {
		return
	}
	switch {
	case r.PostForm.Get(fieldConfirm) != confirmYes:
		s.renderNodeSwitch(w, r, id, http.StatusOK, page)
		return
	case r.PostForm.Get(formFrom) != page.From:
		s.adminRefuse(w, r, id, nodesCard, backNodesText, http.StatusConflict, changedTitle, changedAdminText)
		return
	case page.From == to:
		redirectDone(w, r, nodesCard, "no-change")
		return
	case page.Refusal != "":
		s.renderNodeSwitch(w, r, id, http.StatusConflict, page)
		return
	case r.PostForm.Get(formStack) != string(page.Stack):
		// What the confirmation said the switch causes is no longer true.
		s.log.Info("node switch refused: the GPU stack setting changed since the confirmation", "user", id.User, "node", page.Node,
			"confirmed", r.PostForm.Get(formStack), "now", string(page.Stack))
		s.adminRefuse(w, r, id, nodesCard, backNodesText, http.StatusConflict, changedTitle,
			"The setting for switching GPU setups changed since the confirmation (now "+string(page.Stack)+"). Nothing was changed. Open the switch again to see what it does now.")
		return
	case r.PostForm.Get(fieldUID) != string(page.UID):
		s.refuseRecreated(w, r, id, page.Node)
		return
	}
	// Without its fence a portal token could change any field of the node:
	// the portal sends nothing then.
	if err := s.policyGuards(r.Context(), fencePolicy, "", "v1", resourceNodes); err != nil {
		s.log.Error("node switch refused: namespace-label-fence cannot be read or does not guard nodes", "user", id.User, "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	token, err := s.authn.Token(r)
	if err != nil {
		s.refuseAuth(w, r, err)
		return
	}
	err = s.nodes.Patch(r.Context(), token, page.Node, nodeLabelPatch(page.UID, to))
	switch {
	case apierrors.IsNotFound(err):
		s.adminRefuse(w, r, id, nodesCard, backNodesText, http.StatusNotFound, "No such node", goneText(page.Node))
		return
	case uidRefused(err):
		s.refuseRecreated(w, r, id, page.Node)
		return
	case !s.adminWritten(w, r, id, err, nil, true, nodesCard, backNodesText):
		return
	}
	reason, what, flash := reasonAdminNodeManaged, "Node "+page.Node+" brought back to OpenGPUaaS", "node-on"
	if page.Off {
		reason, what, flash = reasonAdminNodeUnmanaged, "Node "+page.Node+" taken out of OpenGPUaaS", "node-off"
	}
	ref := &corev1.ObjectReference{Kind: kindNode, APIVersion: "v1", Name: page.Node}
	s.adminAudit(r.Context(), id, verbPatch, resourceNodes, "", page.Node, ref, reason, what+" (by "+id.User+")",
		"from", page.From, "to", to, "uid", string(page.UID), "gpuStackSetting", string(page.Stack))
	redirectDone(w, r, nodesCard, flash)
}

// refuseRecreated refuses a write whose confirmation named another object
// of the node's name, or none (an old page): the node was deleted and
// created again meanwhile (W22 section 11).
func (s *Server) refuseRecreated(w http.ResponseWriter, r *http.Request, id auth.Identity, node string) {
	s.log.Info("node switch refused: the node is not the one confirmed", "user", id.User, "node", node)
	s.adminRefuse(w, r, id, nodesCard, backNodesText, http.StatusConflict, changedTitle,
		"Node "+shorten(node, 64)+" was deleted and created again since the confirmation, or the confirmation is too old. Nothing was changed. Open the switch again to confirm this node.")
}

// uidRefused: the API server refused the patch for its metadata.uid, the
// node of that name being another object (a conflict on the precondition,
// or the UID as an immutable field).
func uidRefused(err error) bool {
	if apierrors.IsConflict(err) {
		return true
	}
	var st apierrors.APIStatus
	if !apierrors.IsInvalid(err) || !errors.As(err, &st) || st.Status().Details == nil {
		return false
	}
	return slices.ContainsFunc(st.Status().Details.Causes, func(c metav1.StatusCause) bool { return c.Field == "metadata.uid" })
}
