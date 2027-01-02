package portal

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// The change of the nodes of a managed pool: a fold on its page, one confirmed
// write with the administrator's own token.

// routeAdminPoolNodes changes the nodes.
const routeAdminPoolNodes = routeAdminPool + "/nodes"

// poolNodesForm is the fold: the nodes to choose from. Why says why it cannot be
// offered now.
type poolNodesForm struct {
	Why   string
	All   bool
	Open  bool
	Nodes []newPoolNode
}

// poolSays is a refusal of a change before its write, in the words of the page,
// which says after it that nothing was changed.
type poolSays struct {
	code int
	text string
}

func (e poolSays) Error() string { return e.text }

// poolNodesFold is the fold for the pool c, ticked as it is, or as form says
// when it was sent.
func (s *Server) poolNodesFold(r *http.Request, id auth.Identity, c *v1alpha1.GPUPoolClass, form url.Values) *poolNodesForm {
	token, err := s.authn.Token(r)
	if err != nil {
		return &poolNodesForm{Why: s.noVerdict(id, err)}
	}
	state, err := s.poolState(r.Context(), token)
	if err != nil {
		return &poolNodesForm{Why: s.noVerdict(id, err)}
	}
	nodes, why := s.poolNodeList(r.Context(), state, c)
	fold := &poolNodesForm{Why: why, All: c.Spec.AllNodes, Open: form != nil, Nodes: nodes}
	ticked := c.Spec.Nodes
	if form != nil {
		fold.All, ticked = form.Get(formPoolNodes) == poolNodesAll, form[formPoolNode]
	}
	for i := range fold.Nodes {
		fold.Nodes[i].Ticked = slices.Contains(ticked, fold.Nodes[i].Name)
	}
	return fold
}

// poolNodeList are the nodes that publish the card of the pool c, with the other
// pools that have them, and those that it has or asks for and that publish none
// now. When that cannot be told, it says why.
func (s *Server) poolNodeList(ctx context.Context, state pools.ClusterState, c *v1alpha1.GPUPoolClass) ([]newPoolNode, string) {
	state.Classes = slices.DeleteFunc(slices.Clone(state.Classes), func(o v1alpha1.GPUPoolClass) bool { return o.UID == c.UID })
	models, why := s.newPoolModels(ctx, state)
	if models == nil {
		return nil, why
	}
	var nodes []newPoolNode
	if i := slices.IndexFunc(models, func(m newPoolModel) bool { return m.Model == c.Spec.Model }); i >= 0 {
		nodes = models[i].Nodes
	}
	for _, name := range slices.Concat(c.Spec.Nodes, nodesInForce(c).Nodes) {
		if !slices.ContainsFunc(nodes, func(n newPoolNode) bool { return n.Name == name }) {
			nodes = append(nodes, newPoolNode{Name: name, Unseen: true})
		}
	}
	slices.SortFunc(nodes, func(a, b newPoolNode) int { return strings.Compare(a.Name, b.Name) })
	return nodes, ""
}

// poolNodesLook is what a change of nodes is decided on: the pool as it is, the
// nodes wanted, and what follows, in lines.
type poolNodesLook struct {
	class v1alpha1.GPUPoolClass
	to    v1alpha1.PoolClassNodes
	lines []string
}

// lookAtPoolNodes reads the cluster and asks the operator's own check about the
// nodes of form for the pool name. Its errors are those of the writer, or
// poolSays.
func (s *Server) lookAtPoolNodes(ctx context.Context, id auth.Identity, token, name string, form url.Values) (poolNodesLook, error) {
	var look poolNodesLook
	state, err := s.poolState(ctx, token)
	if err != nil {
		return look, poolSays{http.StatusServiceUnavailable, s.noVerdict(id, err)}
	}
	i := slices.IndexFunc(state.Classes, func(c v1alpha1.GPUPoolClass) bool { return c.Name == name })
	if i < 0 {
		return look, ErrPoolGone
	}
	look.class = state.Classes[i]
	c := &look.class
	if !c.DeletionTimestamp.IsZero() {
		return look, ErrPoolBeingDeleted
	}
	nodes, why := s.poolNodeList(ctx, state, c)
	if why != "" {
		return look, poolSays{http.StatusServiceUnavailable, why}
	}
	to, problem := poolNodesChoice(form, nodes, c.Spec.Nodes)
	if problem == ticksAndEveryNode {
		problem += " If you ticked none, somebody changed the pool meanwhile: load its page again."
	}
	if problem != "" {
		return look, poolSays{http.StatusUnprocessableEntity, problem}
	}
	look.to = to
	if pools.SameNodes(nodesOf(c), to) {
		return look, ErrPoolAsWanted
	}
	proposal, err := pools.Propose(ctx, state, pools.PoolCandidate{UID: c.UID, Name: name, Model: c.Spec.Model, Nodes: to})
	switch {
	case err != nil:
		return look, poolSays{http.StatusServiceUnavailable, s.noVerdict(id, err)}
	case !proposal.Good():
		return look, poolSays{http.StatusUnprocessableEntity, proposal.Verdict.Message}
	}
	var all v1alpha1.GPUReservationList
	if err := s.kube.List(ctx, &all); err != nil {
		s.log.Error("listing the reservations failed", "error", err)
		return look, poolSays{http.StatusServiceUnavailable, reservationsUnread}
	}
	look.lines = poolNodeLines(c, to, nodes, all.Items)
	if proposal.Verdict.Accepted && proposal.Verdict.Reason != pools.ReasonPoolAccepted {
		look.lines = append(look.lines, "Warning: "+proposal.Verdict.Message)
	}
	return look, nil
}

const reservationsUnread = "The reservations cannot be read now. Try again."

// poolNodeLines are what the administrator confirms. Every node that comes or
// goes is named, against the nodes in force and those asked for last: they
// differ while a change waits or is refused, and a change must not hide behind
// a number.
func poolNodeLines(c *v1alpha1.GPUPoolClass, to v1alpha1.PoolClassNodes, nodes []newPoolNode, all []v1alpha1.GPUReservation) []string {
	ofPool := slices.DeleteFunc(slices.Clone(all), func(ga v1alpha1.GPUReservation) bool { return ga.Spec.Pool != c.Name })
	asked, inForce := nodesOf(c), nodesInForce(c)
	every := asked.AllNodes || inForce.AllNodes
	known := map[string]newPoolNode{}
	for _, n := range nodes {
		known[n.Name] = n
	}
	if every {
		// What runs on a node that publishes nothing now counts too.
		for i := range ofPool {
			if st := ofPool[i].Status; st.Device != "" {
				name := cmp.Or(st.Node, st.ResourcePool)
				if _, ok := known[name]; !ok {
					known[name] = newPoolNode{Name: name}
				}
			}
		}
	}

	var added, stays, waits, dropped, removed []string
	held := false
	for _, name := range slices.Sorted(maps.Keys(known)) {
		n := known[name]
		// Who asks for every node does not get the one that another pool has. One
		// in force is here, whoever else has cards on it.
		wasAsked := slices.Contains(asked.Nodes, name) || asked.AllNodes && n.Pool == ""
		wasInForce := hasNode(inForce, name)
		withCards := name + " (" + cmp.Or(n.Cards, "its cards are not counted") + ")"
		switch {
		case hasNode(to, name) && !wasAsked && !wasInForce:
			added = append(added, withCards)
		case hasNode(to, name) && !wasAsked:
			stays = append(stays, name)
		case hasNode(to, name) && !wasInForce:
			waits = append(waits, withCards)
		case !hasNode(to, name) && (wasAsked || wasInForce):
			runs := "no reservation runs there"
			if n := len(nodeHolders(name, ofPool)); n > 0 {
				held, runs = true, plural(n, "reservation")+map[bool]string{true: " runs there", false: " run there"}[n == 1]
			}
			if wasInForce {
				removed = append(removed, name+" ("+runs+")")
			} else {
				dropped = append(dropped, name+" ("+runs+")")
			}
		}
	}

	var lines []string
	switch {
	case to.AllNodes:
		lines = append(lines, "From now on every node with this card, also nodes added later. Added now: "+orNone(strings.Join(added, ", "))+".")
		added = nil
	case every:
		lines = append(lines, "From now on these nodes only: "+strings.Join(to.Nodes, ", ")+". A node added later is not in the pool.")
	}
	for _, l := range []struct {
		what  string
		names []string
	}{{"Added", added}, {"Stays in the pool", stays}, {"Asked for already, not in the pool yet", waits}, {"No longer asked for", dropped}, {"Removed", removed}} {
		if len(l.names) > 0 {
			lines = append(lines, l.what+": "+strings.Join(l.names, ", ")+".")
		}
	}
	if held {
		lines = append(lines, "What runs there keeps its GPU until it ends. More time is not granted while the node is out of the pool; time asked for with oc is kept, and granted if the node comes back.")
	}
	if inForce.AllNodes || len(inForce.Nodes) > 0 {
		lines = append(lines, "Until the operator accepts the change, the old nodes stay in force.")
	} else {
		lines = append(lines, "The operator decides after the write.")
	}
	return append(lines, "If this pool is also in a Git file, change the file too: its next sync can change the nodes again, or fail.",
		"It can be undone: choose the old nodes again, unless another pool has taken them meanwhile.")
}

// nodesInForce are the nodes that the operator accepted last for the pool;
// empty: none yet.
func nodesInForce(c *v1alpha1.GPUPoolClass) v1alpha1.PoolClassNodes {
	if c.Status.Accepted == nil {
		return v1alpha1.PoolClassNodes{}
	}
	return *c.Status.Accepted
}

// hasNode tells whether the choice on has the node name.
func hasNode(on v1alpha1.PoolClassNodes, name string) bool {
	return on.AllNodes || slices.Contains(on.Nodes, name)
}

// poolToWrite is what the writes of a pool that exists begin with: who asks may
// do verb on it, asked fresh, and with which token. It answers otherwise.
func (s *Server) poolToWrite(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker, verb string) (name, token string, ok bool) {
	if !s.allowWrite(w, r, id) {
		return "", "", false
	}
	if name = r.PathValue("pool"); len(validation.IsDNS1123Subdomain(name)) > 0 {
		s.refuseNotFound(w, r)
		return "", "", false
	}
	if !s.allowPools(w, r, id, fresh.CanFresh, verb) {
		return "", "", false
	}
	if err := r.ParseForm(); err != nil {
		s.refuseBadForm(w, r)
		return "", "", false
	}
	token, err := s.authn.Token(r)
	if err != nil {
		s.refuseAuth(w, r, err)
		return "", "", false
	}
	return name, token, true
}

// poolStillMay asks the right again, on each try of a write.
func (s *Server) poolStillMay(ctx context.Context, id auth.Identity, fresh FreshChecker, verb string) error {
	switch right, err := poolRights(ctx, fresh.CanFresh, id, verb); {
	case err != nil:
		s.log.Error("access review failed", "user", id.User, "verb", verb, "resource", poolClassResource.Resource, "error", err)
		return errPoolRightUnread
	case right != poolRightYes:
		return errPoolRightGone
	}
	return nil
}

func (s *Server) handlePoolNodes(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	name, token, ok := s.poolToWrite(w, r, id, fresh, "patch")
	if !ok {
		return
	}
	ctx := r.Context()
	look, err := s.lookAtPoolNodes(ctx, id, token, name, r.PostForm)
	var says poolSays
	switch {
	case errors.As(err, &says):
		s.renderPool(w, r, id, name, poolAnswer{code: says.code, problem: says.text, form: r.PostForm})
		return
	case err != nil:
		s.poolWritten(w, r, id, name, err)
		return
	}
	c := &look.class
	seen := ConfirmedPool{Name: name, UID: c.UID, Generation: c.Generation}
	if !s.confirmChange(w, r, id, change{
		title: "Change the nodes of pool " + s.poolTitles(ctx, []v1alpha1.GPUPoolClass{*c})(name) + "?", verb: "Change the nodes", back: poolAddress(name),
		effects: look.lines, facts: true, seen: seen,
	}) {
		return
	}
	if !s.poolGuarded(w, r, id, name, admissionregistrationv1.Update) {
		return
	}
	err = s.poolWriter.ChangeNodes(ctx, token, seen, look.to, PoolNote{By: id.User, What: "Nodes changed"}, func(ctx context.Context, pc *v1alpha1.GPUPoolClass) error {
		if err := s.poolStillMay(ctx, id, fresh, "patch"); err != nil || pc.ResourceVersion == c.ResourceVersion {
			return err
		}
		// Something moved: the write goes on when all that was confirmed stands.
		again, err := s.lookAtPoolNodes(ctx, id, token, name, r.PostForm)
		switch {
		case errors.As(err, &says) && says.code == http.StatusServiceUnavailable:
			return ErrPoolUnreadable
		case errors.As(err, &says) || err == nil && !slices.Equal(again.lines, look.lines):
			return ErrPoolChanged
		}
		return err
	})
	about := []any{"nodes", nodesForLog(look.to), "before", nodesForLog(nodesOf(c)), "inForce", nodesForLog(nodesInForce(c))}
	if !s.poolWritten(w, r, id, name, err, append([]any{"verb", "patch", "uid", c.UID}, about...)...) {
		return
	}
	s.auditPool(ctx, id, "patch", name, c.UID, reasonAdminPoolNodes, "Nodes of the pool changed", about...)
	redirectDone(w, r, poolAddress(name), "pool-nodes-changed")
}

// nodesForLog is a choice of nodes in the audit line.
func nodesForLog(on v1alpha1.PoolClassNodes) string {
	if on.AllNodes {
		return poolNodesAll
	}
	return strings.Join(on.Nodes, ",")
}
