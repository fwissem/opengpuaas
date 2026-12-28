package portal

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// The Problems list of Observe (F3): what is wrong in the fleet, where, since
// when and what to do, from objects the page has read. Nothing here calls an
// API or shows an object's own text: messages of events and conditions, and
// class names, stay out; the words are those of observe_hints.go.

const (
	// maxProblems bounds the list of a page.
	maxProblems = 200
	// figuresStale is how old the start of a card's newest slot with a reading
	// may be before its figures count as missing: that slot and the one being
	// filled, the longest activity interval and the writer's delay.
	figuresStale = 2*v1alpha1.HistoryFineStep + maxActivityInterval + historyWriteLag
	// labelGPUPresent is GPU feature discovery's label of a node with GPUs.
	labelGPUPresent = "nvidia.com/gpu.present"
	// kindGPUUsageRecord is the involvedObject.kind of a billing record's events.
	kindGPUUsageRecord = "GPUUsageRecord"
	// untitledPool stands for a pool whose only name is its class.
	untitledPool = "pool without a display name"
)

// cardFigures is what a card's usage history says, for the Problems list.
// cardFiguresOf fills it: each of its times is the START of a slot.
type cardFigures struct {
	// LastReading is the newest slot with a memory, utilisation, power or
	// temperature reading; zero: none in the history. A healthy card reports
	// no Xid: that array says nothing about missing figures.
	LastReading time.Time
	// Xid is the code of the last Xid, XidSince the slot its report began in
	// and XidSeen the newest slot that shows it (lastXid); 0: none reported,
	// or no data. A code that a newer reading no longer shows is over: the
	// card was reset or its node restarted.
	Xid               int32
	XidSince, XidSeen time.Time
	// ECC is the number of uncorrected memory errors of the last 24 hours and
	// ECCSince the slot of the first (eccErrors on the fine ring); 0: none, or
	// not collected.
	ECC      int64
	ECCSince time.Time
	// PastLimit tells that no history of the card is kept any more
	// (fleetCard.pastLimit): figures it lacks are no problem, its errors are.
	PastLimit bool
}

// cardFiguresOf reads a card's figures from the fine ring of its history and that
// ring's Xid codes and uncorrected memory errors (nil when it has none). It is
// the one way to fill cardFigures: its dates are compared with each other.
func cardFiguresOf(fine *v1alpha1.UsageSeries, xid, ecc []int32) cardFigures {
	var f cardFigures
	if fine == nil {
		return f
	}
	end, step := fine.End.Time, time.Duration(fine.StepSeconds)*time.Second
	// A card cut into slices may give its temperature and power only.
	for _, values := range [][]int32{fine.MemoryMiB, fine.UtilizationPercent, fine.PowerWatts, fine.TemperatureCelsius} {
		for i := len(values) - 1; i >= 0; i-- {
			if values[i] == v1alpha1.NoReading {
				continue
			}
			if at := slotTime(i, len(values), end, step); at.After(f.LastReading) {
				f.LastReading = at
			}
			break
		}
	}
	f.Xid, f.XidSince, f.XidSeen = lastXid(xid, end, step)
	f.ECC, f.ECCSince = eccErrors(ecc, end, step)
	return f
}

// slotTime is the start of slot i of n slots, the newest at end.
func slotTime(i, n int, end time.Time, step time.Duration) time.Time {
	return end.Add(-time.Duration(n-1-i) * step)
}

// lastXid reads the Xid codes of a history's series (v1alpha1.UsageSeries,
// end and step its own): the code of the newest reading, when its report
// began and the newest slot that shows it. The monitoring keeps showing the
// last code, so the same code in consecutive slots is one report; a report in
// the oldest slot may be older than the series. 0 when none was reported
// since: some exporters write 0 for no error.
func lastXid(codes []int32, end time.Time, step time.Duration) (code int32, since, seen time.Time) {
	i := len(codes) - 1
	for i >= 0 && codes[i] == v1alpha1.NoReading {
		i--
	}
	if i < 0 || codes[i] == 0 {
		return 0, time.Time{}, time.Time{}
	}
	code, seen = codes[i], slotTime(i, len(codes), end, step)
	for i > 0 && codes[i-1] == code {
		i--
	}
	return code, slotTime(i, len(codes), end, step), seen
}

// eccErrors sums the uncorrected memory errors of a history's series and
// gives the slot of the first.
func eccErrors(counts []int32, end time.Time, step time.Duration) (sum int64, since time.Time) {
	for i, n := range counts {
		if n <= 0 {
			continue
		}
		if sum == 0 {
			since = slotTime(i, len(counts), end, step)
		}
		sum += int64(n)
	}
	return sum, since
}

// problemsInput is what the Problems list is computed from. What was not read
// is left empty: nothing is then said about it.
type problemsInput struct {
	Now time.Time
	// AppNamespace is the application's namespace, where the billing records
	// and their events live.
	AppNamespace string
	Inventory    *InventoryView
	Pools        []v1alpha1.GPUPool
	// Nodes are the cluster's nodes as slimNode keeps them. NodesUnread tells
	// that they are not all: nothing is then concluded from one that is absent.
	Nodes       []corev1.Node
	NodesUnread bool
	// Reservations are all of them: they also tell the state of the activity
	// source (sourceDownSince).
	Reservations []v1alpha1.GPUReservation
	// Events are the events as listed, of any kind and writer.
	Events []corev1.Event
	// Figures are, by inventory card ID, those of the cards whose history was
	// read.
	Figures map[string]cardFigures
	Filter  observeFilter
	// Limit bounds the rows; 0: maxProblems.
	Limit int
}

// problem is one row of the list. Every text in it is the portal's own or a
// name, never a class name.
type problem struct {
	// Reason is the raw name, cleaned, for a page's fold.
	Reason    string
	What, Fix string
	Level     problemLevel
	// Where: what does not apply is empty.
	Node, Card, Pool, Model      string
	Team, Namespace, Reservation string
	// Since is when it began; zero: not known.
	Since time.Time
	// Count is a number of errors, requests or billing records; 0: no count.
	Count int64
	// FromEvent tells that only an event says so: whoever may create events
	// in the namespace can write one.
	FromEvent bool
	// Billing tells that it is of a billing record: whose is not known.
	Billing bool
	// poolName is the pool's object name, for the filter only.
	poolName string
}

// problemList is the bounded list, and how many problems there are in all.
type problemList struct {
	Rows  []problem
	Total int
	// Unread is the number of cards whose figures were not read: the list
	// cannot say that theirs are missing, nor what errors they reported.
	Unread int
	// Places are those of every problem found, before the filter.
	Places problemPlaces
}

// problemPlaces are the nodes, models, teams and pools (title by name) that
// problems name: what a filter can choose, though no card may show it.
type problemPlaces struct {
	Nodes, Models, Teams []string
	Pools                map[string]string
}

func (f *problemFinder) places() problemPlaces {
	out := problemPlaces{Pools: map[string]string{}}
	for i := range f.rows {
		p := &f.rows[i]
		out.Nodes, out.Teams = append(out.Nodes, p.Node), append(out.Teams, p.Team)
		in := f.nodePools[p.Node]
		if p.poolName != "" {
			in = []string{p.poolName}
		}
		for _, name := range in {
			out.Pools[name], out.Models = cmp.Or(f.titles[name], untitledPool), append(out.Models, f.models[name])
		}
	}
	return out
}

// buildProblems lists the problems: errors first, at each level the fleet's
// before those of reservations and what the status proves before what only an
// event says, then the newest. Events on reservations come last whatever
// their level: a team can write them. The bound keeps the fleet's rows before
// any reservation's, so that nothing a team writes or asks for hides one.
func buildProblems(in problemsInput) problemList {
	f := newProblemFinder(in)
	f.pools()
	f.cards()
	f.nodes()
	f.figures()
	f.reservations()
	f.refusals()
	f.events()

	places := f.places()
	rows := slices.DeleteFunc(f.rows, func(p problem) bool { return !f.matches(p) })
	slices.SortFunc(rows, compareProblems)
	list := problemList{Rows: rows, Total: len(rows), Unread: f.unread, Places: places}
	if limit := cmp.Or(in.Limit, maxProblems); len(rows) > limit {
		// Many requests may wait for one cause: the fleet's rows stay.
		slices.SortStableFunc(rows, func(a, b problem) int { return cmp.Compare(a.party(), b.party()) })
		list.Rows = slices.Clip(rows[:limit])
		slices.SortFunc(list.Rows, compareProblems)
	}
	return list
}

// party tells whom a row is about, the fleet first: 0 the fleet, 1 a
// reservation, 2 a reservation by an event, which its team can write.
func (p problem) party() int {
	switch {
	case p.Namespace == "":
		return 0
	case !p.FromEvent:
		return 1
	}
	return 2
}

func compareProblems(a, b problem) int {
	rank := func(last bool) int {
		if last {
			return 1
		}
		return 0
	}
	return cmp.Or(
		cmp.Compare(rank(a.party() == 2), rank(b.party() == 2)),
		cmp.Compare(b.Level, a.Level),
		cmp.Compare(a.party(), b.party()),
		cmp.Compare(rank(a.FromEvent), rank(b.FromEvent)),
		b.Since.Compare(a.Since),
		cmp.Compare(a.Node, b.Node),
		cmp.Compare(a.Pool, b.Pool),
		cmp.Compare(a.Card, b.Card),
		cmp.Compare(a.Namespace, b.Namespace),
		cmp.Compare(a.Reservation, b.Reservation),
		cmp.Compare(a.Reason, b.Reason),
		cmp.Compare(a.poolName, b.poolName),
	)
}

// problemKey is what makes two rows the same problem.
type problemKey struct{ reason, node, card, pool, namespace, name string }

// problemFinder collects the rows, with what several sources need to know.
type problemFinder struct {
	in   problemsInput
	rows []problem
	seen map[problemKey]int // the row's index
	// warnings are the events that count (controllerWarnings).
	warnings []*corev1.Event
	// titles and models are those of the pools, by name.
	titles, models map[string]string
	// outside are the nodes outside OpenGPUaaS, never said to be broken;
	// returning those coming back; waiting those whose switch says it waits.
	outside, returning, waiting map[string]bool
	// notReady are the GPU nodes that are not ready, which says it all;
	// pluginOff those read that offer no device-plugin GPU.
	notReady, pluginOff map[string]bool
	// emptied are the pools that have no card because their nodes were taken
	// out on purpose.
	emptied map[string]bool
	// cardsRead are the pools whose cards the inventory shows, hasCard those
	// that have one.
	cardsRead, hasCard map[string]bool
	// nodePools are, by node, the pools of its cards. A card whose slice names
	// no single node is in none; nodeless tells that there is one.
	nodePools map[string][]string
	nodeless  bool
	// sick are the unhealthy cards of the inventory, by pool and attribute.
	sick map[[2]string]bool
	// unread counts the cards whose figures were not read.
	unread int
	// refused counts the rows of refused requests, by pool and reason.
	refused map[[2]string]int64
	// teamCards are the cards the filter's team holds something on, by pool and
	// the row's words for the card; teamNodes the nodes it holds a GPU of.
	teamCards map[[2]string]bool
	teamNodes map[string]bool
}

func newProblemFinder(in problemsInput) *problemFinder {
	f := &problemFinder{
		in: in, seen: map[problemKey]int{}, warnings: controllerWarnings(in), cardsRead: map[string]bool{}, hasCard: map[string]bool{},
		titles: map[string]string{}, models: map[string]string{},
		outside: map[string]bool{}, returning: map[string]bool{}, waiting: map[string]bool{},
		notReady: map[string]bool{}, pluginOff: map[string]bool{}, emptied: map[string]bool{}, nodePools: map[string][]string{},
		sick: map[[2]string]bool{}, refused: map[[2]string]int64{},
		teamCards: map[[2]string]bool{}, teamNodes: map[string]bool{},
	}
	title := func(name, readable, display string) {
		switch {
		case display != "":
			f.titles[name] = display
		case readable != "" && readable != name:
			f.titles[name] = readableName(readable) // as on the other pages
		}
	}
	if in.Inventory != nil {
		for _, p := range in.Inventory.Pools {
			title(p.Name, p.ReadableName, "")
			f.models[p.Name], f.cardsRead[p.Name], f.hasCard[p.Name] = p.Model, p.Problem == "", len(p.Cards) > 0
			for _, c := range p.Cards {
				f.nodeless = f.nodeless || c.node == ""
				if c.node != "" && !slices.Contains(f.nodePools[c.node], p.Name) {
					f.nodePools[c.node] = append(f.nodePools[c.node], p.Name)
				}
			}
		}
	}
	for i := range in.Pools {
		p := &in.Pools[i]
		title(p.Name, p.Status.ReadableName, p.Spec.DisplayName)
		f.models[p.Name] = cmp.Or(p.Status.Model, f.models[p.Name])
		for _, n := range p.Status.UnmanagedNodes {
			if n.Phase == v1alpha1.NodePhaseReturning {
				f.returning[n.Node] = true
			} else {
				f.outside[n.Node] = true
			}
			f.waiting[n.Node] = f.waiting[n.Node] || n.GPUStackMessage != ""
		}
	}
	// The label is the one source of truth; the status may be a pass behind.
	for i := range in.Nodes {
		n := &in.Nodes[i]
		if n.Labels[v1alpha1.LabelManaged] == v1alpha1.LabelManagedFalse {
			f.outside[n.Name] = true
		} else {
			delete(f.outside, n.Name)
		}
	}
	// A GPU node in OpenGPUaaS without a card in a pool may be what empties one,
	// also one that was not read.
	without := in.NodesUnread || slices.ContainsFunc(in.Nodes, func(n corev1.Node) bool {
		return !f.outside[n.Name] && f.isGPUNode(&n) && len(f.nodePools[n.Name]) == 0
	})
	// Said only when all that was read agrees: the pool's cards were read and it
	// has none, and each node its status names is labelled outside.
	labelledOutside := func(st v1alpha1.UnmanagedNodeStatus) bool {
		return slices.ContainsFunc(in.Nodes, func(n corev1.Node) bool {
			return n.Name == st.Node && n.Labels[v1alpha1.LabelManaged] == v1alpha1.LabelManagedFalse
		})
	}
	for i := range in.Pools {
		p := &in.Pools[i]
		noCard := f.cardsRead[p.Name] && !f.hasCard[p.Name] && p.Status.Cards == 0
		out := p.Status.UnmanagedNodes
		f.emptied[p.Name] = noCard && !without && len(out) > 0 &&
			!slices.ContainsFunc(out, func(st v1alpha1.UnmanagedNodeStatus) bool { return !labelledOutside(st) })
	}
	f.heldByTeam(in.Filter.Team)
	return f
}

// heldByTeam notes the cards and nodes team holds a GPU of, as the other
// Observe pages choose them; also a node whose devices are gone.
func (f *problemFinder) heldByTeam(team string) {
	if team == "" {
		return
	}
	for i := range f.in.Reservations {
		if ga := &f.in.Reservations[i]; ga.Status.Team == team && ga.Status.Node != "" && holdsDevice(ga) {
			f.teamNodes[ga.Status.Node] = true
		}
	}
	holders := holdersOf(f.in.Reservations)
	f.eachCard(func(pool string, c *CardView, row problem) {
		if c.card == nil {
			return
		}
		for i := range c.card.Members {
			if ga := holders.of(pool, c.Attribute, &c.card.Members[i]); ga != nil && ga.Status.Team == team {
				f.teamCards[[2]string{pool, row.Card}] = true
				if c.node != "" { // a pool's own row has no node either
					f.teamNodes[c.node] = true
				}
			}
		}
	})
}

func (f *problemFinder) isGPUNode(n *corev1.Node) bool {
	return n.Labels[labelGPUPresent] == labelTrue || n.Labels[v1alpha1.LabelMIGConfigState] != "" || len(f.nodePools[n.Name]) > 0
}

// inPool completes a row of the pool name.
func (f *problemFinder) inPool(p problem, name string) problem {
	if name != "" {
		p.poolName, p.Pool, p.Model = name, cmp.Or(f.titles[name], untitledPool), f.models[name]
	}
	return p
}

// onNode is a row of a node, with every pool and model of its cards.
func (f *problemFinder) onNode(node string) problem {
	var titles, models []string
	for _, name := range f.nodePools[node] {
		p := f.inPool(problem{}, name)
		if !slices.Contains(titles, p.Pool) {
			titles = append(titles, p.Pool)
		}
		if p.Model != "" && !slices.Contains(models, p.Model) {
			models = append(models, p.Model)
		}
	}
	return problem{Node: node, Pool: strings.Join(titles, ", "), Model: strings.Join(models, ", ")}
}

// matches tells whether the page's filter keeps p: a row of a node is in each
// pool of its cards, and a team's are those of its reservations, of the cards it
// holds something on and of their nodes. A problem of no node, pool or team in
// particular (the source of every figure, a billing record) concerns them all.
func (f *problemFinder) matches(p problem) bool {
	want := f.in.Filter
	if p.Node == "" && p.poolName == "" && p.Namespace == "" {
		return true
	}
	if want.Node != "" && want.Node != p.Node || want.Team != "" && !f.ofTeam(p) {
		return false
	}
	if want.Pool == "" && want.Model == "" {
		return true
	}
	in := f.nodePools[p.Node]
	if p.poolName != "" {
		in = []string{p.poolName}
	}
	return slices.ContainsFunc(in, func(name string) bool {
		return (want.Pool == "" || want.Pool == name) && (want.Model == "" || sameModel(want.Model, f.models[name]))
	})
}

// ofTeam tells that p concerns the filter's team.
func (f *problemFinder) ofTeam(p problem) bool {
	switch {
	case p.Namespace != "":
		return p.Team == f.in.Filter.Team
	case p.Card != "":
		return f.teamCards[[2]string{p.poolName, p.Card}]
	}
	return f.teamNodes[p.Node] // false for a pool's own row
}

func ofReservation(ga *v1alpha1.GPUReservation) problem {
	return problem{Node: ga.Status.Node, Team: ga.Status.Team, Namespace: ga.Namespace, Reservation: ga.Name}
}

// add lists the reason at p's place with its hint, unless it is no problem or
// is listed there already.
func (f *problemFinder) add(p problem, reason string) {
	f.addHint(p, reason, hintFor(reason))
}

func (f *problemFinder) addHint(p problem, reason string, h problemHint) {
	p.Reason = cleanText(reason, maxRawReasonChars)
	key := problemKey{p.Reason, p.Node, p.Card, p.poolName, p.Namespace, p.Reservation}
	if h == notProblem {
		return
	}
	p.Since = p.Since.UTC()
	if i, listed := f.seen[key]; listed {
		// The same problem again: it began with the first, as far as known.
		if was := f.rows[i].Since; !p.Since.IsZero() && (was.IsZero() || p.Since.Before(was)) {
			f.rows[i].Since = p.Since
		}
		return
	}
	f.seen[key] = len(f.rows)
	p.What, p.Fix, p.Level = cmp.Or(p.What, h.What), h.Fix, h.Level
	f.rows = append(f.rows, p)
}

// pools reads the conditions of the pools. False is wrong in each of them but
// MIGModeMismatch and Open, a type this version does not know included.
func (f *problemFinder) pools() {
	said := map[string]bool{}
	for i := range f.in.Pools {
		p := &f.in.Pools[i]
		conds := p.Status.Conditions
		// These two leave nothing else to say about the pool.
		alone := ""
		for _, typ := range []string{v1alpha1.PoolConditionListed, v1alpha1.PoolConditionDeviceClassFound} {
			if alone == "" && meta.IsStatusConditionFalse(conds, typ) {
				alone = typ
			}
		}
		for _, c := range conds {
			bad := metav1.ConditionFalse
			if c.Type == v1alpha1.ConditionMIGModeMismatch {
				bad = metav1.ConditionTrue
			}
			switch {
			case c.Status != bad, alone != "" && c.Type != alone:
				continue
			case c.Type == v1alpha1.PoolConditionOpen:
				continue // no fault of the pool; a request that waits for it is a row
			case c.Type == v1alpha1.PoolConditionSlicesSeen && f.emptied[p.Name]:
				continue
			case c.Type == v1alpha1.PoolConditionCardsHealthy && f.cardsRead[p.Name]:
				continue // cards names them one by one
			}
			f.add(f.inPool(problem{Since: c.LastTransitionTime.Time}, p.Name), c.Reason)
		}
		said[p.Name] = alone != ""
	}
	if f.in.Inventory == nil {
		return
	}
	for _, p := range f.in.Inventory.Pools {
		if p.Problem != "" && !said[p.Name] {
			f.add(f.inPool(problem{}, p.Name), problemPoolNotShown)
		}
	}
}

// eachCard calls do for the cards of the inventory that are in OpenGPUaaS,
// with their row.
func (f *problemFinder) eachCard(do func(pool string, c *CardView, row problem)) {
	if f.in.Inventory == nil {
		return
	}
	for _, p := range f.in.Inventory.Pools {
		for i := range p.Cards {
			if c := &p.Cards[i]; !f.outside[c.node] {
				do(p.Name, c, f.inPool(problem{Node: c.node, Card: "card " + strconv.Itoa(c.Number)}, p.Name))
			}
		}
	}
}

// cards lists the unhealthy cards and the errors they reported.
func (f *problemFinder) cards() {
	// The controller dates a card's health on the reservations that hold it
	// only: the pool's date may be another card's.
	since := map[[2]string]time.Time{}
	for i := range f.in.Reservations {
		ga := &f.in.Reservations[i]
		c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionCardHealthy)
		if c == nil || c.Status != metav1.ConditionFalse || ga.Status.Card == "" {
			continue
		}
		card := [2]string{ga.Spec.Pool, ga.Status.Card}
		if at, dated := since[card]; !dated || c.LastTransitionTime.Time.Before(at) {
			since[card] = c.LastTransitionTime.Time
		}
	}
	f.eachCard(func(pool string, c *CardView, row problem) {
		if c.Health != "" {
			f.sick[[2]string{pool, c.Attribute}] = true
			reason := v1alpha1.PoolReasonCardsUnhealthy
			if c.card != nil && c.card.Health != "" {
				reason = string(c.card.Health)
			}
			unhealthy := row
			unhealthy.Since = since[[2]string{pool, c.Attribute}]
			f.add(unhealthy, reason)
		}
		if c.card == nil {
			return
		}
		fig := f.in.Figures[c.card.ID]
		if fig.Xid > 0 && !fig.XidSeen.Before(fig.LastReading) {
			xid := row
			xid.Since = fig.XidSince
			f.addHint(xid, problemXidReported, xidHint(fig.Xid))
		}
		if fig.ECC > 0 {
			ecc := row
			ecc.Since, ecc.Count = fig.ECCSince, fig.ECC
			f.add(ecc, problemMemoryErrors)
		}
	})
}

// figures lists the missing usage figures: once for all when no card has a
// recent one (every card was read, or the reservations tell it), else by
// node, or by card on a node that has some or was read in part. Without any
// sign that figures ever came, the activity source is off by choice. A node
// that is not ready has none, and says so already.
func (f *problemFinder) figures() {
	type nodeFigures struct {
		stale         []problem
		fresh, unread int
	}
	byNode := map[string]*nodeFigures{}
	anyFresh, newest := false, time.Time{}
	f.eachCard(func(_ string, c *CardView, row problem) {
		if f.notReady[c.node] {
			return
		}
		n := byNode[c.node]
		if n == nil {
			n = &nodeFigures{}
			byNode[c.node] = n
		}
		var fig cardFigures
		read := false
		if c.card != nil {
			fig, read = f.in.Figures[c.card.ID]
		}
		if !read || fig.PastLimit && f.in.Now.Sub(fig.LastReading) > figuresStale {
			n.unread++
			f.unread++
			return
		}
		if fig.LastReading.After(newest) {
			newest = fig.LastReading
		}
		if f.in.Now.Sub(fig.LastReading) <= figuresStale {
			anyFresh = true
			n.fresh++
			return
		}
		row.Since = fig.LastReading
		n.stale = append(n.stale, row)
	})
	if !anyFresh {
		since, down := sourceDownSince(f.in.Reservations)
		switch {
		case down, !newest.IsZero() && f.unread == 0:
			if since.IsZero() {
				since = newest
			}
			f.add(problem{Since: since}, v1alpha1.ReasonSourceUnavailable)
			return
		case newest.IsZero():
			return
		}
	}
	for node, n := range byNode {
		if len(n.stale) == 0 {
			continue
		}
		if n.fresh > 0 || n.unread > 0 || node == "" {
			for _, row := range n.stale {
				f.add(row, problemFiguresMissing)
			}
			continue
		}
		row := f.onNode(node)
		for _, s := range n.stale {
			if s.Since.After(row.Since) {
				row.Since = s.Since
			}
		}
		f.add(row, problemFiguresMissing)
	}
}

// nodes lists what is wrong with the GPU nodes in OpenGPUaaS.
func (f *problemFinder) nodes() {
	unpublished := map[string]bool{}
	for _, e := range f.warnings {
		if e.InvolvedObject.Kind == kindNode && e.Reason == "NoDevicesPublished" {
			unpublished[e.InvolvedObject.Name] = true
		}
	}
	// Pools that cannot be read hide their cards, and a card that names no
	// single node may be any node's: no node is then said to have none.
	cardsKnown := f.in.Inventory != nil && !f.nodeless &&
		!slices.ContainsFunc(f.in.Inventory.Pools, func(p PoolView) bool { return p.Problem != "" })
	for i := range f.in.Nodes {
		n := &f.in.Nodes[i]
		migState := n.Labels[v1alpha1.LabelMIGConfigState]
		inPool := len(f.nodePools[n.Name]) > 0
		if f.outside[n.Name] || !f.isGPUNode(n) {
			continue
		}
		row := f.onNode(n.Name)
		if since, notReady := nodeNotReady(n); notReady {
			f.notReady[n.Name] = true
			row.Since = since
			f.add(row, problemNodeNotReady)
			continue
		}
		// The controller's event says it once; the node says it as long as it lasts.
		if len(n.Status.Allocatable) > 0 && inPool && !f.returning[n.Name] {
			if offersDevicePluginGPU(n) {
				f.add(row, "DevicePluginGPUs")
			} else {
				f.pluginOff[n.Name] = true
			}
		}
		// Any other state than these two is a layout being applied.
		settled := migState == "" || migState == v1alpha1.MIGConfigStateSuccess
		switch {
		case migState == v1alpha1.MIGConfigStateFailed:
			f.add(row, problemMIGLayoutFailed)
		case f.returning[n.Name]:
			if f.waiting[n.Name] {
				f.add(row, problemNodeReturning)
			}
		case cardsKnown && !inPool && settled && !unpublished[n.Name]:
			f.add(row, problemNodeWithoutCards)
		}
	}
}

func offersDevicePluginGPU(n *corev1.Node) bool {
	for name, count := range n.Status.Allocatable {
		if inventory.IsDevicePluginGPU(name) && count.Sign() > 0 {
			return true
		}
	}
	return false
}

// nodeNotReady tells that the node's Ready condition is not True, and since
// when; a node read without its conditions says nothing.
func nodeNotReady(n *corev1.Node) (time.Time, bool) {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.LastTransitionTime.Time, c.Status != corev1.ConditionTrue
		}
	}
	return time.Time{}, false
}

// reservations lists the requests refused or held back, and the reservations
// whose card or claim is lost. A running reservation that only cannot be
// renewed is no problem of the fleet.
func (f *problemFinder) reservations() {
	for i := range f.in.Reservations {
		ga := &f.in.Reservations[i]
		told := []string{v1alpha1.ConditionReserved, v1alpha1.ConditionCardHealthy, v1alpha1.ConditionDevicePublished}
		if ga.DeletionTimestamp != nil {
			told = []string{v1alpha1.ConditionReleased}
		}
		for _, typ := range told {
			c := meta.FindStatusCondition(ga.Status.Conditions, typ)
			if c == nil || c.Status == metav1.ConditionTrue {
				continue
			}
			gone := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionCardHealthy)
			switch {
			case typ == v1alpha1.ConditionCardHealthy && ga.Status.Card != "" && f.sick[[2]string{ga.Spec.Pool, ga.Status.Card}]:
				continue // the card's own row says it
			case typ == v1alpha1.ConditionDevicePublished && gone != nil && gone.Status == metav1.ConditionFalse &&
				gone.Reason == v1alpha1.ReasonCardGone:
				continue // told as the card gone
			}
			row := f.inPool(ofReservation(ga), ga.Spec.Pool)
			row.Since = c.LastTransitionTime.Time
			f.add(row, f.requestReason(ga.Spec.Pool, c.Reason))
			if typ == v1alpha1.ConditionReserved {
				f.refused[[2]string{ga.Spec.Pool, c.Reason}]++
			}
		}
		if ga.DeletionTimestamp != nil {
			continue
		}
		// What the controller cannot read holds every renewal of the pool: one
		// row for the pool.
		for _, typ := range []string{v1alpha1.ConditionPoolEnabled, v1alpha1.ConditionPoolAccess, v1alpha1.ConditionTeamAccess} {
			if c := meta.FindStatusCondition(ga.Status.Conditions, typ); c != nil && c.Status == metav1.ConditionUnknown {
				f.add(f.inPool(problem{Since: c.LastTransitionTime.Time}, ga.Spec.Pool), c.Reason)
			}
		}
	}
}

// requestReason is the reason of a request held back in the pool: that no
// device is published has another cause when its nodes were taken out.
func (f *problemFinder) requestReason(pool, reason string) string {
	if reason == v1alpha1.ReasonNoDevicePublished && f.emptied[pool] {
		return problemPoolEmptied
	}
	return reason
}

// refusals lists the requests the controller counted as refused or held back
// in the last 24 hours, when the reservations listed do not show them all: a
// refused one is deleted after a while.
func (f *problemFinder) refusals() {
	for i := range f.in.Pools {
		p := &f.in.Pools[i]
		d := p.Status.Demand
		if d == nil {
			continue
		}
		since := f.in.Now.Add(-24 * time.Hour)
		if d.Since.After(since) {
			since = d.Since.Time // the controller restarted meanwhile
		}
		for _, r := range d.Refused24h {
			if int64(r.Count) <= f.refused[[2]string{p.Name, r.Reason}] {
				continue
			}
			reason := f.requestReason(p.Name, r.Reason)
			row := f.inPool(problem{Since: since, Count: int64(r.Count)}, p.Name)
			row.What = "Requests refused or held back in the last 24 hours: " + hintFor(reason).What
			f.add(row, reason)
		}
	}
}

// controllerWarnings are the events that count: warnings of the controller
// that no status tells, on an object as it is now. Whoever may create events
// in a namespace may write one that names the controller, and the API server
// accepts there one whose object is a node or a pool given that namespace. So
// an event must be where the controller writes it (the object's namespace,
// the default one for a cluster-scoped object) and carry the object's UID; on
// a reservation it remains a team's word.
func controllerWarnings(in problemsInput) []*corev1.Event {
	type object struct{ kind, namespace, name string }
	current := map[object]types.UID{}
	for i := range in.Nodes {
		current[object{kindNode, "", in.Nodes[i].Name}] = in.Nodes[i].UID
	}
	for i := range in.Pools {
		current[object{kindGPUPool, "", in.Pools[i].Name}] = in.Pools[i].UID
	}
	for i := range in.Reservations {
		ga := &in.Reservations[i]
		current[object{kindGPUReservation, ga.Namespace, ga.Name}] = ga.UID
	}
	var out []*corev1.Event
	for i := range in.Events {
		e := &in.Events[i]
		h, o := hintFor(e.Reason), e.InvolvedObject
		if e.Type != corev1.EventTypeWarning || cmp.Or(e.ReportingController, e.Source.Component) != controller.ControllerName ||
			h == notProblem || h.Told == byStatus {
			continue
		}
		uid := current[object{o.Kind, o.Namespace, o.Name}]
		isCurrent := uid != "" && uid == o.UID
		isOurs := strings.HasPrefix(o.APIVersion, v1alpha1.GroupVersion.Group+"/")
		isClusterScoped := o.Namespace == "" && e.Namespace == metav1.NamespaceDefault
		ok := false
		switch o.Kind {
		case kindNode:
			ok = o.APIVersion == corev1.SchemeGroupVersion.String() && isClusterScoped && isCurrent
		case kindGPUPool:
			ok = isOurs && isClusterScoped && isCurrent
		case kindGPUReservation:
			// One that is gone cannot be checked, and the API server takes any
			// text for its name: it is shown only if it can be a name.
			mayBeGone := h.Told == byEventAfterEnd && len(validation.IsDNS1123Subdomain(o.Name)) == 0
			ok = isOurs && o.Namespace != "" && e.Namespace == o.Namespace && (isCurrent || mayBeGone)
		case kindGPUUsageRecord:
			// The controller names the record without its UID.
			ok = isOurs && in.AppNamespace != "" && o.Namespace == in.AppNamespace && e.Namespace == o.Namespace
		}
		if ok {
			out = append(out, e)
		}
	}
	return out
}

// events lists the controller's warnings while they are still true as far as
// what was read can say. An event's message is never shown.
func (f *problemFinder) events() {
	reservations := make(map[types.UID]*v1alpha1.GPUReservation, len(f.in.Reservations))
	for i := range f.in.Reservations {
		reservations[f.in.Reservations[i].UID] = &f.in.Reservations[i]
	}
	records := map[string]map[string]bool{} // the billing records of a reason
	for _, e := range f.warnings {
		var row problem
		switch o := e.InvolvedObject; o.Kind {
		case kindGPUReservation:
			row = problem{Namespace: o.Namespace, Reservation: o.Name}
			if ga := reservations[o.UID]; ga != nil && ga.Namespace == o.Namespace && ga.Name == o.Name {
				row = f.inPool(ofReservation(ga), ga.Spec.Pool)
			}
		case kindGPUPool:
			row = f.inPool(row, o.Name)
		case kindNode:
			if f.nodeEventOver(o.Name, e.Reason) {
				continue
			}
			row = f.onNode(o.Name)
		case kindGPUUsageRecord:
			// Its name is an identifier that says nothing to a reader: one row
			// for all, with their number.
			row.Billing = true
			if records[e.Reason] == nil {
				records[e.Reason] = map[string]bool{}
			}
			records[e.Reason][o.Name] = true
		}
		row.Since, row.FromEvent = eventStart(e), true
		f.add(row, e.Reason)
	}
	for i := range f.rows {
		if p := &f.rows[i]; p.Billing {
			p.Count = int64(len(records[p.Reason]))
		}
	}
}

// nodeEventOver tells that a warning on a node no longer holds, or is not to
// be said of it.
func (f *problemFinder) nodeEventOver(node, reason string) bool {
	switch {
	case f.notReady[node]:
		return true
	case reason == "GPUStackStuck":
		return !f.waiting[node]
	case f.outside[node], reason == "DevicePluginGPUs" && f.pluginOff[node]:
		return true
	}
	return reason == "NoDevicesPublished" && len(f.nodePools[node]) > 0
}

// eventStart is when the event was first seen.
func eventStart(e *corev1.Event) time.Time {
	for _, t := range []time.Time{e.FirstTimestamp.Time, e.EventTime.Time, e.LastTimestamp.Time} {
		if !t.IsZero() {
			return t
		}
	}
	return e.CreationTimestamp.Time
}
