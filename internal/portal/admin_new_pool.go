package portal

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// The page that creates a managed pool: the cards first, in one confirmed
// write with the administrator's own token. Its price, teams and opening come
// after it, on the pages that exist.

// routeAdminNewPool stands apart from the pages of the pools: a pool may be
// called "new".
const routeAdminNewPool = "/admin/new-pool"

// The fields of the form.
const (
	formPoolModel = "model"
	formPoolNodes = "nodes"
	formPoolNode  = "node"
	formPoolName  = "name"

	poolNodesAll    = "all"
	poolNodesChosen = "chosen"
)

// maxPoolNodes, maxPoolModel and poolModelPattern are what the GPUPoolClass
// allows (TestNewPoolLimitsAreTheKinds).
const (
	maxPoolNodes = 256
	maxPoolModel = 64
)

var poolModelPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+( [A-Za-z0-9._-]+)*$`)

// poolModelFits tells whether a pool can have cards of the model.
func poolModelFits(model string) bool {
	return len(model) <= maxPoolModel && poolModelPattern.MatchString(model)
}

// newPoolPage is the data of the form.
type newPoolPage struct {
	Models []newPoolModel
	// Why says why there is no model, or that none can be chosen; Problem what
	// is wrong with the form that was sent.
	Why, Problem string
	// Some: only the nodes ticked. Name is the technical name typed.
	Some bool
	Name string
}

// newPoolModel is a card model that nodes of OpenGPUaaS publish.
type newPoolModel struct {
	// Where is how many cards there are, in words. Proposed is the technical
	// name of a pool without one typed.
	Model, Where, Proposed string
	Nodes                  []newPoolNode
	// Why says why no pool can have it; empty: one can.
	Why    string
	Chosen bool
}

// newPoolNode is a node with cards of a model; Pool is the pool that has them.
type newPoolNode struct {
	Name, Cards, Pool string
	Ticked            bool
	// Unseen: it is a node of the pool, and publishes no such card now.
	Unseen bool
}

// handleNewPoolPage is the form.
func (s *Server) handleNewPoolPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	if !s.allowPools(w, r, id, s.checker.CanFresh, "create") {
		return
	}
	token, err := s.authn.Token(r)
	if err != nil {
		s.refuseAuth(w, r, err)
		return
	}
	page := &newPoolPage{}
	if state, err := s.poolState(r.Context(), token); err != nil {
		page.Why = s.noVerdict(id, err)
	} else {
		page.Models, page.Why = s.newPoolModels(r.Context(), state)
	}
	s.renderNewPool(w, r, id, http.StatusOK, page, url.Values{formPoolModel: {r.URL.Query().Get(formPoolModel)}})
}

// renderNewPool shows page with what form says.
func (s *Server) renderNewPool(w http.ResponseWriter, r *http.Request, id auth.Identity, code int, page *newPoolPage, form url.Values) {
	free, last := 0, 0
	for i := range page.Models {
		m := &page.Models[i]
		if m.Why != "" {
			continue
		}
		free, last = free+1, i
		m.Chosen = m.Model == form.Get(formPoolModel)
		for j := range m.Nodes {
			m.Nodes[j].Ticked = m.Chosen && slices.Contains(form[formPoolNode], m.Nodes[j].Name)
		}
	}
	if free == 1 {
		page.Models[last].Chosen = true
	}
	page.Some, page.Name = form.Get(formPoolNodes) == poolNodesChosen, form.Get(formPoolName)
	pd, ok := s.adminPage(w, r, id, "pools")
	if !ok {
		return
	}
	pd.NewPool = page
	s.renderStatus(w, r, code, "admin_new_pool", pd)
}

// poolState is one reading of the cluster, for the form and for its check.
func (s *Server) poolState(ctx context.Context, token string) (pools.ClusterState, error) {
	ctx, cancel := context.WithTimeout(ctx, poolWriteTimeout)
	defer cancel()
	return s.poolJudge.cluster(ctx, token)
}

// noVerdict logs why the check gave no answer, and returns its sentence.
func (s *Server) noVerdict(id auth.Identity, err error) string {
	s.log.Warn("a pool cannot be judged now", "user", id.User, "error", err)
	var none *pools.NoVerdictError
	if errors.As(err, &none) {
		return none.Why
	}
	return "The cluster cannot be read now. Try again."
}

// newPoolModels are the card models that nodes of OpenGPUaaS publish, with the
// pools that have them already. Without one, or when that cannot be told, it
// says why.
func (s *Server) newPoolModels(ctx context.Context, state pools.ClusterState) ([]newPoolModel, string) {
	in := pools.PoolClassInput{HandMade: pools.HandMadeNames(state.Install)}
	product := pools.ProductAttribute(state.Install)
	published, err := inventory.NodeModels(ctx, in.SetDeviceClasses(state.DeviceClasses), state.Slices, product)
	if err != nil {
		return nil, s.cardsUnread(err)
	}
	title := s.poolTitles(ctx, state.Classes)
	var out []newPoolModel
	cards := map[[2]string]int{} // by model and node
	counted := map[[2]string]bool{}
	for _, m := range published { // sorted by model, then node
		if m.Model == "" || state.Options.UnmanagedNodes[m.Node] {
			continue
		}
		if len(out) == 0 || out[len(out)-1].Model != m.Model {
			out = append(out, newPoolModel{Model: m.Model, Proposed: proposePoolName(m.Model, m.Driver)})
		}
		p := &out[len(out)-1]
		if n := len(p.Nodes); n == 0 || p.Nodes[n-1].Name != m.Node {
			p.Nodes = append(p.Nodes, newPoolNode{Name: m.Node})
		}
		node := &p.Nodes[len(p.Nodes)-1]
		if len(m.Classes) > 0 {
			node.Pool = title(m.Classes[0])
		} else if i := slices.IndexFunc(state.Classes, func(c v1alpha1.GPUPoolClass) bool { return givesCards(&c, m) }); i >= 0 {
			node.Pool = title(state.Classes[i].Name)
		}
		if by := [2]string{m.Model, m.Driver}; !counted[by] {
			counted[by] = true
			list, err := cardsOfModel(ctx, state.Options, pools.ManagedPool{Name: "count", UID: "count", Driver: m.Driver, Attribute: product, Model: m.Model}, state.Slices)
			if err != nil {
				s.log.Warn("the cards of a model cannot be counted", "model", m.Model, "driver", m.Driver, "error", err)
			}
			for _, c := range list {
				cards[[2]string{m.Model, c.Node}]++
			}
		}
	}
	free := false
	for i := range out {
		p := &out[i]
		on, all := map[string]bool{}, 0
		for j := range p.Nodes {
			n := cards[[2]string{p.Model, p.Nodes[j].Name}]
			on[p.Nodes[j].Name], all = true, all+n
			if n > 0 {
				p.Nodes[j].Cards = plural(n, "card")
			}
		}
		if p.Where = "on " + nodeCount(on); all > 0 {
			p.Where = plural(all, "card") + " " + p.Where
		}
		switch {
		case !poolModelFits(p.Model):
			p.Why = "A pool cannot have a card with this name."
		case !slices.ContainsFunc(p.Nodes, func(n newPoolNode) bool { return n.Pool == "" }):
			p.Why = "Every node with this card is in a pool already."
		default:
			free = true
		}
		// Cards of several nodes have no node to tick.
		p.Nodes = slices.DeleteFunc(p.Nodes, func(n newPoolNode) bool { return n.Name == "" })
	}
	switch {
	case len(published) == 0:
		return nil, noCardsPublished
	case len(out) == 0:
		return nil, "Every card that names its model is on a node outside OpenGPUaaS."
	case !free:
		return out, "No card model is left for a new pool."
	}
	return out, ""
}

// poolTitles gives the name for people of a pool by its technical name.
func (s *Server) poolTitles(ctx context.Context, classes []v1alpha1.GPUPoolClass) func(name string) string {
	var settings v1alpha1.GPUPoolList
	if err := s.kube.List(ctx, &settings); err != nil {
		s.log.Warn("the names of the pools cannot be read; the page shows their card models", "error", err)
	}
	return func(name string) string {
		display, model := "", ""
		for i := range settings.Items {
			if settings.Items[i].Name == name {
				display = settings.Items[i].Spec.DisplayName
			}
		}
		for i := range classes {
			if classes[i].Name == name {
				model = classes[i].Spec.Model
			}
		}
		return readableName(pools.Title(display, name, model, nil))
	}
}

// newPoolChoice reads the form against the models published; problem says what
// is wrong with it.
func newPoolChoice(form url.Values, models []newPoolModel) (c pools.PoolCandidate, problem string) {
	c.Model = form.Get(formPoolModel)
	if c.Model == "" {
		return c, "Choose the card model."
	}
	i := slices.IndexFunc(models, func(m newPoolModel) bool { return m.Model == c.Model })
	if i < 0 {
		return c, "No node publishes a card of this model now."
	}
	if why := models[i].Why; why != "" {
		return c, why
	}
	if c.Nodes, problem = poolNodesChoice(form, models[i].Nodes, nil); problem != "" {
		return c, problem
	}
	c.Name = cmp.Or(strings.TrimSpace(form.Get(formPoolName)), models[i].Proposed)
	switch {
	case c.Name == "":
		return c, "Type a technical name."
	case len(validation.IsDNS1123Subdomain(c.Name)) > 0:
		return c, "The technical name holds lower case letters, digits, hyphens and dots only, and starts and ends with a letter or a digit. It has 253 characters at most."
	}
	return c, ""
}

const ticksAndEveryNode = "You ticked nodes and chose every node. Choose one of the two."

// poolNodesChoice reads the nodes of form, which are to be among nodes; problem
// says what is wrong. ticked are those that the page had ticked by itself.
func poolNodesChoice(form url.Values, nodes []newPoolNode, ticked []string) (on v1alpha1.PoolClassNodes, problem string) {
	names := slices.Compact(slices.Sorted(slices.Values(form[formPoolNode])))
	switch form.Get(formPoolNodes) {
	case poolNodesAll:
		if len(names) > 0 && !slices.Equal(names, slices.Sorted(slices.Values(ticked))) {
			return on, ticksAndEveryNode
		}
		return v1alpha1.PoolClassNodes{AllNodes: true}, ""
	case poolNodesChosen:
	default:
		return on, "Choose every node, or only some."
	}
	switch {
	case len(names) == 0:
		return on, "Tick at least one node."
	case len(names) > maxPoolNodes:
		return on, "A pool names " + strconv.Itoa(maxPoolNodes) + " nodes at most."
	}
	for _, name := range names {
		if !slices.ContainsFunc(nodes, func(n newPoolNode) bool { return n.Name == name }) {
			return on, "Node " + shorten(name, 64) + " has no card of this model now, or is outside OpenGPUaaS."
		}
	}
	return v1alpha1.PoolClassNodes{Nodes: names}, ""
}

// handleNewPool checks the form, asks for the confirmation, and creates the
// pool with the administrator's own token.
func (s *Server) handleNewPool(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	if !s.allowWrite(w, r, id) || !s.allowPools(w, r, id, fresh.CanFresh, "create") {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.refuseBadForm(w, r)
		return
	}
	token, err := s.authn.Token(r)
	if err != nil {
		s.refuseAuth(w, r, err)
		return
	}
	ctx := r.Context()
	page := &newPoolPage{}
	again := func(code int, problem string) {
		if !strings.Contains(problem, "Nothing was ") {
			problem += " Nothing was written."
		}
		page.Problem = problem
		s.renderNewPool(w, r, id, code, page, r.PostForm)
	}
	state, err := s.poolState(ctx, token)
	if err != nil {
		again(http.StatusServiceUnavailable, s.noVerdict(id, err))
		return
	}
	// The button pressed twice: the pool of the first press answers.
	if r.PostForm.Get(fieldConfirm) == confirmYes && poolIsThere(r.PostForm, state.Classes) {
		redirectDone(w, r, poolAddress(r.PostForm.Get(formPoolName)), "pool-as-wanted")
		return
	}
	var why string
	if page.Models, why = s.newPoolModels(ctx, state); len(page.Models) == 0 {
		again(http.StatusServiceUnavailable, why)
		return
	}
	c, problem := newPoolChoice(r.PostForm, page.Models)
	if problem != "" {
		again(http.StatusUnprocessableEntity, problem)
		return
	}
	proposal, err := pools.Propose(ctx, state, c)
	if err != nil {
		again(http.StatusServiceUnavailable, s.noVerdict(id, err))
		return
	}
	if !proposal.Good() {
		again(http.StatusUnprocessableEntity, proposal.Verdict.Message)
		return
	}
	o := s.readPool(ctx, c.Name)
	if o.settingsUnread {
		again(http.StatusServiceUnavailable, "Whether this pool has settings already cannot be read now. Nothing was written. Try again.")
		return
	}
	pc := pools.NewPoolClass(c.Name, c.Model, c.Nodes)
	yaml, err := pools.PoolClassYAML(pc)
	if err != nil {
		s.log.Error("writing the file of a managed pool failed", "pool", c.Name, "error", err)
		s.refuseInternal(w, r)
		return
	}
	// The name shown is the name confirmed, whatever would be proposed later.
	r.PostForm.Set(formPoolName, c.Name)
	if !s.confirmChange(w, r, id, change{
		title: "Create pool " + readableName(pools.Title("", c.Name, c.Model, nil)) + "?", verb: "Create pool", back: routeAdminPools,
		effects: newPoolLines(c, proposal, o, s.now()), undo: "Undo: delete the pool. Its technical name is then lost for ever, unless the pool was never accepted.",
		facts: true, plain: true, yaml: yaml,
	}) {
		return
	}
	// Without its protection the operator trusts no pool: nothing is sent then.
	if err := s.poolProtection(ctx, admissionregistrationv1.Create); err != nil {
		s.log.Error("a pool was not created: the write protection of the pools cannot be read, or does not guard a creation", "user", id.User, "error", err)
		again(http.StatusServiceUnavailable, poolUnguarded+" Nothing was written. Try again.")
		return
	}
	about := []any{"model", c.Model, "nodes", nodesForLog(c.Nodes)}
	if !s.poolWritten(w, r, id, c.Name, s.poolWriter.Create(ctx, token, pc, PoolNote{By: id.User, What: "Pool created"}), append([]any{"verb", "create", "uid", ""}, about...)...) {
		return
	}
	s.auditPool(ctx, id, "create", c.Name, "", reasonAdminPoolCreated, "Pool created", about...)
	redirectDone(w, r, poolAddress(c.Name), "pool-created")
}

// poolIsThere tells whether the pool that form asks for is one of classes, with
// the same cards.
func poolIsThere(form url.Values, classes []v1alpha1.GPUPoolClass) bool {
	want := v1alpha1.PoolClassNodes{AllNodes: form.Get(formPoolNodes) == poolNodesAll, Nodes: form[formPoolNode]}
	return slices.ContainsFunc(classes, func(c v1alpha1.GPUPoolClass) bool {
		return c.Name == form.Get(formPoolName) && c.Spec.Model == form.Get(formPoolModel) && c.DeletionTimestamp.IsZero() && pools.SameNodes(nodesOf(&c), want)
	})
}

// newPoolLines are what the administrator confirms, without a word that moves
// by itself. Every node is named: a change must not hide behind a number.
func newPoolLines(c pools.PoolCandidate, p pools.PoolProposal, o poolObjects, now time.Time) []string {
	on := "on every node, also nodes added later."
	if !c.Nodes.AllNodes {
		on = "on these nodes only: " + strings.Join(c.Nodes.Nodes, ", ") + "."
	}
	lines := []string{"It gives the cards of the model " + c.Model + " " + on, cardsNow(p.Cards)}
	if p.Verdict.Accepted && p.Verdict.Reason != pools.ReasonPoolAccepted {
		lines = append(lines, "Warning: "+p.Verdict.Message)
	}
	lines = append(lines, newPoolOpens(o, now)...)
	return append(lines,
		"Preparation takes about five minutes (an estimate). New requests and changes in every pool wait a moment meanwhile. What runs is not touched. This page must be loaded again after it.",
		"The operator decides after the write: it also looks for older GPU claims on these cards.",
		"Fixed: the card model, and the technical name "+c.Name+".")
}

// cardsNow are the cards and sizes that the driver publishes, counted as the
// pool will have them.
func cardsNow(p *inventory.Pool) string {
	if p == nil {
		return "Its cards and sizes are known after the preparation. They come from the driver."
	}
	on := map[string]bool{}
	for i := range p.Cards {
		on[p.Cards[i].Node] = true
	}
	var sizes []string
	for i := range p.Sizes {
		sizes = append(sizes, strconv.Itoa(p.Sizes[i].Total)+" x "+pools.MemoryLabel(p.Sizes[i].Memory))
	}
	return "Cards now: " + strconv.Itoa(len(p.Cards)) + " on " + nodeCount(on) + ". Sizes now: " + orNone(strings.Join(sizes, ", ")) + ". They come from the driver."
}

// newPoolOpens says whether the new pool stays closed: settings from Git, or of
// an earlier try, can open it by themselves, at their price and for their teams.
func newPoolOpens(o poolObjects, now time.Time) []string {
	if o.settings == nil {
		return []string{"The pool starts closed. Nobody can reserve until you open it."}
	}
	line := "This pool has settings already"
	if name := o.settings.Spec.DisplayName; name != "" {
		line += ", with the name " + readableName(name)
	}
	reasons, price := pools.PoolClosed(o.settings, o.teams, pools.ClassState{Ready: true}, o.levels, now)
	if len(reasons) == 0 {
		line += ". It opens by itself when it is ready."
	} else {
		line += ". It stays closed for now: " + pools.ClosedText(reasons, price)
	}
	if o.settings.Spec.DeviceClassName != o.name {
		return []string{line} // settings of another pool give this one nothing
	}
	return []string{line, poolPriceInWords(o.settings, now), poolAccessInWords(o.settings, o.teams)}
}

// poolPriceInWords is the price of a pool that is in force, and each one that
// is to come.
func poolPriceInWords(gp *v1alpha1.GPUPool, now time.Time) string {
	cost := func(perGB, perCard, unit string) string {
		var out []string
		if perGB != "" {
			out = append(out, perGB+" "+unit+" per GB-hour")
		}
		if perCard != "" && gp.Spec.IsWholeCard() {
			out = append(out, perCard+" "+unit+" per card-hour")
		}
		return orNone(strings.Join(out, ", "))
	}
	p := pricingOf(gp, now)
	line := "Price now: none."
	if p.HasInForce {
		line = "Price now: " + cost(p.InForcePerGB, p.InForcePerCard, p.InForceUnit) + levelPrices(p.InForceFactors) + "."
	}
	for _, row := range p.Rows {
		if !row.Applied {
			line += " From " + row.Value + ": " + cost(row.PerGB, row.PerCard, priceUnit(row.Unit)) + levelPrices(row.Factors) + "."
		}
	}
	return line
}

// levelPrices adds to a price the service levels that pay a multiple of it.
func levelPrices(factors []v1alpha1.LevelFactor) string {
	if len(factors) == 0 {
		return ""
	}
	var out []string
	for _, f := range factors {
		out = append(out, f.Level+" x "+f.Factor)
	}
	slices.Sort(out)
	return ". Some service levels pay another price: " + strings.Join(out, ", ")
}

// poolAccessInWords is who may use a managed pool, every team by its name.
func poolAccessInWords(gp *v1alpha1.GPUPool, all []v1alpha1.GPUTeam) string {
	var on, off []string
	for i := range all {
		t := &all[i].Spec
		access := v1alpha1.PoolAccess("")
		for _, p := range t.Pools {
			if p.Pool == gp.Name {
				access = p.Access
			}
		}
		switch {
		case !t.Enabled || access == v1alpha1.PoolAccessOff:
			off = append(off, t.Team)
		case access == v1alpha1.PoolAccessOn:
			on = append(on, t.Team)
		}
	}
	slices.Sort(on)
	slices.Sort(off)
	except := ""
	if len(off) > 0 {
		except = " except " + strings.Join(off, ", ")
	}
	switch {
	case gp.Spec.OpenToEveryTeam(true):
		return "Access: every team" + except + "."
	case gp.Spec.Level != "" && len(on) > 0:
		return "Access: the access level " + gp.Spec.Level + " and above" + except + ", and these teams: " + strings.Join(on, ", ") + "."
	case gp.Spec.Level != "":
		return "Access: the access level " + gp.Spec.Level + " and above" + except + "."
	case len(on) > 0:
		return "Access: these teams: " + strings.Join(on, ", ") + "."
	}
	return "Access: no team."
}

// nodeCount is how many nodes on names, in words; cards of several nodes have
// the name "".
func nodeCount(on map[string]bool) string {
	if on[""] {
		return "several nodes"
	}
	return plural(len(on), "node")
}

// poolAuditTimeout bounds all that follows a write that was made: the look for
// the UID, which gets at most poolUIDTimeout of it, and the event.
const (
	poolAuditTimeout = 5 * time.Second
	poolUIDTimeout   = 2 * time.Second
)

// auditPool logs a write of a managed pool that was made, and records its event
// on uid. In its own time, as the write stands, and before the listener stops
// writing: the page must still say so. The event may be what is lost.
func (s *Server) auditPool(ctx context.Context, id auth.Identity, verb, name string, uid types.UID, reason, what string, attrs ...any) {
	end := time.Now().Add(poolAuditTimeout)
	if limit, ok := ctx.Deadline(); ok {
		// The request began RequestTimeout before its limit.
		if last := limit.Add(WriteTimeout - s.cfg.RequestTimeout - time.Second); last.Before(end) {
			end = last
		}
	}
	ctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), end)
	defer cancel()
	if uid == "" { // the event names the pool without it too
		readCtx, stop := context.WithTimeout(ctx, poolUIDTimeout)
		defer stop()
		var pc v1alpha1.GPUPoolClass
		if err := s.kube.Get(readCtx, client.ObjectKey{Name: name}, &pc); err != nil {
			s.poolUnread(name, "GPUPoolClass", err)
		}
		uid = pc.UID
	}
	ref := &corev1.ObjectReference{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUPoolClass", Name: name, UID: uid}
	s.auditWithin(ctx, id, verb, poolClassResource.Resource, "", name, ref, reason, what+" (by "+id.User+")", attrs...)
}
