package portal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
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
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The node switch of Pools and cards (decision 91, F13 part 4): per GPU node
// one switch "Managed by OpenGPUaaS", which writes only the node label
// opengpuaas.io/managed (v1alpha1.LabelManaged), with the administrator's OWN
// token, as the Namespaces page writes namespace labels (decision 24). The
// portal's ServiceAccount writes no node. Both ways go through a
// confirmation page; bringing a node back is refused while pods use its
// whole GPUs, read live with the administrator's token, never from the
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
// device plugin's nvidia.com/gpu), the pods on it that use them, and the
// merge patch of its label.
type NodeClient interface {
	GPUs(ctx context.Context, token, node string) (int64, error)
	GPUPods(ctx context.Context, token, node string) ([]string, error)
	Patch(ctx context.Context, token, node string, patch []byte) error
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

func (c userNodes) GPUs(ctx context.Context, token, node string) (int64, error) {
	cs, err := c.client(token)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, patchTimeout)
	defer cancel()
	n, err := cs.Nodes().Get(ctx, node, metav1.GetOptions{})
	if err != nil {
		return 0, err
	}
	q := n.Status.Allocatable[inventory.ResourceGPU]
	return q.Value(), nil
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
// status.unmanagedNodes (a node outside whose slices are gone).
func gpuNodes(inv *InventoryView, objs []v1alpha1.GPUPool, listed []string, gas []v1alpha1.GPUReservation, now time.Time) []nodeRow {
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
			r.Outside = outsideLine(int64(r.outsideCards))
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
// back while pods use its whole GPUs; "" for a managed node.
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
	case st != nil && st.Phase == v1alpha1.NodePhaseReturning:
		return "Coming back - waiting for " + plural(int(st.GPUPods), "pod") + " to stop"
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

// nodeRows fills Pools and cards' nodes for id: the switch is offered when
// id may patch nodes (the cached review; the confirmation and the write ask
// afresh), and a node outside counts its whole GPUs as the administrator's
// token reads them, else its cards. why says why no switch is offered.
func (s *Server) nodeRows(r *http.Request, id auth.Identity, inv *InventoryView, objs []v1alpha1.GPUPool, gas []v1alpha1.GPUReservation) (rows []nodeRow, why string) {
	rows = gpuNodes(inv, objs, s.cfg.Pools, gas, s.now())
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
		if rows[i].Outside == "" {
			continue
		}
		gpus, err := s.nodes.GPUs(ctx, token, rows[i].Name)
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

// nodeHolder is a reservation left on a node, and when it ends in words.
type nodeHolder struct{ Namespace, Name, Ends string }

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
	// are the pods that use its whole GPUs.
	Refusal string
	Pods    []string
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
	rows := gpuNodes(inv, objs.Items, s.cfg.Pools, gas.Items, s.now())
	i := slices.IndexFunc(rows, func(n nodeRow) bool { return n.Name == node })
	if i < 0 {
		return refuse(http.StatusNotFound, "No such node", notGPU)
	}
	row := rows[i]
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
	page := &nodeSwitchPage{Node: node, From: row.From(), Off: to == v1alpha1.LabelManagedFalse}
	if page.Off {
		s.offPage(page, row, gas.Items)
	} else if err := s.backPage(r, id, page); err != nil {
		s.refuseAuth(w, r, err)
		return nil, false
	}
	return page, true
}

// offPage fills the confirmation of taking row's node out: what stops, the
// reservations left and the last end, the change to whole cards.
func (s *Server) offPage(page *nodeSwitchPage, row nodeRow, gas []v1alpha1.GPUReservation) {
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
	endless := false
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
		h := nodeHolder{Namespace: ga.Namespace, Name: ga.Name, Ends: "no end date"}
		if end, never := reservation.End(&ga); never {
			endless = true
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
	case endless:
		page.Effects = append(page.Effects, plural(len(page.Holders), "reservation")+" left run to their end; one has no end date. Delete it below to free the node.")
	default:
		page.Effects = append(page.Effects, plural(len(page.Holders), "reservation")+" left run to their end; the last ends "+
			last.UTC().Format(timeFormat)+". Delete one now to free the node sooner.")
	}
	page.Setup = "Then the node's GPU setup changes to whole cards for other applications (MIG off), which needs one reboot of the node on some clouds."
	page.Undo = "It can be undone: bring the node back once no pod uses its whole GPUs."
	page.Verb = "Take out of OpenGPUaaS"
}

// backPage fills the confirmation of bringing page's node back, or its
// refusal while pods use its whole GPUs, read with the administrator's
// token (E13: unreadable is no "none"). The error is the token's.
func (s *Server) backPage(r *http.Request, id auth.Identity, page *nodeSwitchPage) error {
	page.Effects = []string{"Its whole GPUs stop being offered to other applications: the node's GPU setup goes back to its MIG layout and the node rejoins its pools."}
	page.Setup = "This needs one reboot of the node on some clouds."
	page.Undo = "It can be undone: take the node out again."
	page.Verb = "Bring back to OpenGPUaaS"
	token, err := s.authn.Token(r)
	if err != nil {
		return err
	}
	pods, err := s.nodes.GPUPods(r.Context(), token, page.Node)
	switch {
	case err != nil:
		s.log.Warn("reading the pods on a node with the administrator's token failed", "user", id.User, "node", page.Node,
			"reason", apierrors.ReasonForError(err), "message", apiMessage(err))
		page.Refusal = "Not possible now: the pods on the node cannot be read with your rights, so whether they use its whole GPUs is not known. Nothing was changed."
	case len(pods) > 0:
		page.Refusal = "Not possible yet: " + plural(len(pods), "pod") + " use the node's whole GPUs. Stop them, then try again. Nothing was changed."
		page.Pods = pods
	}
	return nil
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
// the confirmation showed and, to bring it back, no pod on its whole GPUs.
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
	body := []byte(`{"metadata":{"labels":{"` + v1alpha1.LabelManaged + `":"` + to + `"}}}`)
	if !s.adminWritten(w, r, id, s.nodes.Patch(r.Context(), token, page.Node, body), nil, true, nodesCard, backNodesText) {
		return
	}
	reason, what, flash := reasonAdminNodeManaged, "Node "+page.Node+" brought back to OpenGPUaaS", "node-on"
	if page.Off {
		reason, what, flash = reasonAdminNodeUnmanaged, "Node "+page.Node+" taken out of OpenGPUaaS", "node-off"
	}
	ref := &corev1.ObjectReference{Kind: kindNode, APIVersion: "v1", Name: page.Node}
	s.adminAudit(r.Context(), id, verbPatch, resourceNodes, "", page.Node, ref, reason, what+" (by "+id.User+")", "from", page.From, "to", to)
	redirectDone(w, r, nodesCard, flash)
}
