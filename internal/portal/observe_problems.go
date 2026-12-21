package portal

import (
	"cmp"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
)

// The Problems list of Observe (F3): what is wrong in the fleet, where, since
// when and what to do, from objects the page has read. Nothing here calls an
// API or shows an object's own text: messages of events and conditions, and
// class names, stay out; the words are those of observe_hints.go.

const (
	// maxProblems bounds the list of a page.
	maxProblems = 200
	// figuresStale is how old a card's newest reading may be before its
	// figures count as missing: three slots of the history.
	figuresStale = 3 * v1alpha1.HistoryFineStep
	// labelGPUPresent is GPU feature discovery's label of a node with GPUs.
	labelGPUPresent = "nvidia.com/gpu.present"
	// kindGPUUsageRecord is the involvedObject.kind of a billing record's events.
	kindGPUUsageRecord = "GPUUsageRecord"
	// untitledPool stands for a pool whose only name is its class.
	untitledPool = "pool without a display name"
)

// cardFigures is what a card's usage history says, for the Problems list.
type cardFigures struct {
	// LastReading is the newest slot with a memory or utilisation reading;
	// zero: none in the history. A healthy card reports no Xid: that array
	// says nothing about missing figures.
	LastReading time.Time
	// Xid is the code of the last Xid and XidSince the start of its report
	// (lastXid); 0: none reported, or no data.
	Xid      int32
	XidSince time.Time
	// ECC is the number of uncorrected memory errors and ECCSince the slot of
	// the first (eccErrors); 0: none, or not collected.
	ECC      int64
	ECCSince time.Time
}

// slotTime is the start of slot i of n slots, the newest at end.
func slotTime(i, n int, end time.Time, step time.Duration) time.Time {
	return end.Add(-time.Duration(n-1-i) * step)
}

// lastXid reads the Xid codes of a history's series (v1alpha1.UsageSeries,
// end and step its own): the code of the newest reading and when its report
// began. The monitoring keeps showing the last code, so the same code in
// consecutive slots is one report; a report in the oldest slot may be older
// than the series. 0 when none was reported since.
func lastXid(codes []int32, end time.Time, step time.Duration) (code int32, since time.Time) {
	i := len(codes) - 1
	for i >= 0 && codes[i] == v1alpha1.NoReading {
		i--
	}
	if i < 0 || codes[i] == 0 {
		return 0, time.Time{}
	}
	code = codes[i]
	for i > 0 && codes[i-1] == code {
		i--
	}
	return code, slotTime(i, len(codes), end, step)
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
	Now       time.Time
	Inventory *InventoryView
	Pools     []v1alpha1.GPUPool
	// Nodes are the cluster's nodes: their labels, and their conditions when
	// read whole.
	Nodes []corev1.Node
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
	// Count is a number of errors or of requests; 0: no count.
	Count int64
	// FromEvent tells that only an event says so: whoever may create events
	// in the namespace can write one.
	FromEvent bool
	// poolName is the pool's object name, for the filter only.
	poolName string
}

// problemList is the bounded list, and how many problems there are in all.
type problemList struct {
	Rows  []problem
	Total int
}

// buildProblems lists the problems: errors first, then what the status proves
// before what only an event says, then the newest. Events on reservations come
// last whatever their level: a team can write them, and must not push a
// problem of the fleet out of the bounded list.
func buildProblems(in problemsInput) problemList {
	f := newProblemFinder(in)
	f.pools()
	f.cards()
	f.figures()
	f.nodes()
	f.reservations()
	f.refusals()
	f.events()

	rows := slices.DeleteFunc(f.rows, func(p problem) bool { return !in.Filter.matches(p) })
	slices.SortFunc(rows, compareProblems)
	list := problemList{Rows: rows, Total: len(rows)}
	if limit := cmp.Or(in.Limit, maxProblems); len(rows) > limit {
		list.Rows = slices.Clip(rows[:limit])
	}
	return list
}

func compareProblems(a, b problem) int {
	rank := func(last bool) int {
		if last {
			return 1
		}
		return 0
	}
	return cmp.Or(
		cmp.Compare(rank(a.FromEvent && a.Namespace != ""), rank(b.FromEvent && b.Namespace != "")),
		cmp.Compare(b.Level, a.Level),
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

// matches tells whether the filter keeps p. A problem of no node, pool or
// team in particular (the source of every figure) concerns them all.
func (f observeFilter) matches(p problem) bool {
	if p.Node == "" && p.poolName == "" && p.Namespace == "" {
		return true
	}
	return (f.Node == "" || f.Node == p.Node) && (f.Model == "" || f.Model == p.Model) &&
		(f.Pool == "" || f.Pool == p.poolName) && (f.Team == "" || f.Team == p.Team)
}

// problemKey is what makes two rows the same problem.
type problemKey struct{ reason, node, card, pool, namespace, name string }

// problemFinder collects the rows, with what several sources need to know.
type problemFinder struct {
	in   problemsInput
	rows []problem
	seen map[problemKey]int // the row's index
	// titles and models are those of the pools, by name.
	titles, models map[string]string
	// outside are the nodes outside OpenGPUaaS, never said to be broken;
	// returning those coming back; waiting those whose switch says it waits.
	outside, returning, waiting map[string]bool
	// notReady are the GPU nodes that are not ready, which says it all.
	notReady map[string]bool
	// cardsRead are the pools whose cards the inventory shows.
	cardsRead map[string]bool
	// nodePools are, by node, the pools of its cards.
	nodePools map[string][]string
	// sick are the unhealthy cards of the inventory, by pool and attribute.
	sick map[[2]string]bool
	// refused counts the rows of refused requests, by pool and reason.
	refused map[[2]string]int64
}

func newProblemFinder(in problemsInput) *problemFinder {
	f := &problemFinder{
		in: in, seen: map[problemKey]int{}, cardsRead: map[string]bool{},
		titles: map[string]string{}, models: map[string]string{},
		outside: map[string]bool{}, returning: map[string]bool{}, waiting: map[string]bool{},
		notReady: map[string]bool{}, nodePools: map[string][]string{},
		sick: map[[2]string]bool{}, refused: map[[2]string]int64{},
	}
	title := func(name, readable, display string) {
		switch {
		case display != "":
			f.titles[name] = display
		case readable != "" && readable != name:
			f.titles[name] = readable
		}
	}
	if in.Inventory != nil {
		for _, p := range in.Inventory.Pools {
			title(p.Name, p.ReadableName, "")
			f.models[p.Name], f.cardsRead[p.Name] = p.Model, p.Problem == ""
			for _, c := range p.Cards {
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
			delete(f.returning, n.Name)
		} else {
			delete(f.outside, n.Name)
		}
	}
	return f
}

// inPool completes a row of the pool name.
func (f *problemFinder) inPool(p problem, name string) problem {
	if name != "" {
		p.poolName, p.Pool, p.Model = name, cmp.Or(f.titles[name], untitledPool), f.models[name]
	}
	return p
}

// onNode is a row of a node, in the pool of its cards when they have one.
func (f *problemFinder) onNode(node string) problem {
	p := problem{Node: node}
	if in := f.nodePools[node]; len(in) == 1 {
		p = f.inPool(p, in[0])
	}
	return p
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
		// The same problem again: it began with the first.
		if !p.Since.IsZero() && p.Since.Before(f.rows[i].Since) {
			f.rows[i].Since = p.Since
		}
		return
	}
	f.seen[key] = len(f.rows)
	p.What, p.Fix, p.Level = cmp.Or(p.What, h.What), h.Fix, h.Level
	f.rows = append(f.rows, p)
}

// pools reads the conditions of the pools. False is wrong in each of them but
// MIGModeMismatch, a type this version does not know included.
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
		// A pool whose nodes were taken out has no card on purpose.
		emptied := slices.ContainsFunc(p.Status.UnmanagedNodes, func(n v1alpha1.UnmanagedNodeStatus) bool { return f.outside[n.Node] })
		for _, c := range conds {
			bad := metav1.ConditionFalse
			if c.Type == v1alpha1.ConditionMIGModeMismatch {
				bad = metav1.ConditionTrue
			}
			switch {
			case c.Status != bad, alone != "" && c.Type != alone:
				continue
			case c.Type == v1alpha1.PoolConditionSlicesSeen && emptied:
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
	sick := map[string]int{}
	f.eachCard(func(pool string, c *CardView, _ problem) {
		if c.Health != "" {
			sick[pool]++
			f.sick[[2]string{pool, c.Attribute}] = true
		}
	})
	since := map[string]time.Time{}
	for i := range f.in.Pools {
		// The pool's date is the card's when only one is unhealthy.
		c := meta.FindStatusCondition(f.in.Pools[i].Status.Conditions, v1alpha1.PoolConditionCardsHealthy)
		if name := f.in.Pools[i].Name; sick[name] == 1 && c != nil && c.Status == metav1.ConditionFalse {
			since[name] = c.LastTransitionTime.Time
		}
	}
	f.eachCard(func(pool string, c *CardView, row problem) {
		if c.Health != "" {
			reason := v1alpha1.PoolReasonCardsUnhealthy
			if c.card != nil && c.card.Health != "" {
				reason = string(c.card.Health)
			}
			unhealthy := row
			unhealthy.Since = since[pool]
			f.add(unhealthy, reason)
		}
		if c.card == nil {
			return
		}
		fig := f.in.Figures[c.card.ID]
		if fig.Xid > 0 {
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
// recent one, else by node, or by card on a node that has some. Without any
// sign that figures ever came, the activity source is off by choice.
func (f *problemFinder) figures() {
	type nodeFigures struct {
		stale []problem
		fresh int
	}
	byNode := map[string]*nodeFigures{}
	anyFresh, newest := false, time.Time{}
	f.eachCard(func(_ string, c *CardView, row problem) {
		if c.card == nil {
			return
		}
		fig, read := f.in.Figures[c.card.ID]
		if !read {
			return
		}
		n := byNode[c.node]
		if n == nil {
			n = &nodeFigures{}
			byNode[c.node] = n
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
		if down || !newest.IsZero() {
			if since.IsZero() {
				since = newest
			}
			f.add(problem{Since: since}, v1alpha1.ReasonSourceUnavailable)
		}
		return
	}
	for node, n := range byNode {
		if n.fresh > 0 || node == "" {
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
	for i := range f.in.Events {
		if e := &f.in.Events[i]; e.InvolvedObject.Kind == kindNode && e.Reason == "NoDevicesPublished" {
			unpublished[e.InvolvedObject.Name] = true
		}
	}
	// Pools that cannot be read hide their cards: no node is then said to
	// have none.
	cardsKnown := f.in.Inventory != nil &&
		!slices.ContainsFunc(f.in.Inventory.Pools, func(p PoolView) bool { return p.Problem != "" })
	for i := range f.in.Nodes {
		n := &f.in.Nodes[i]
		migState := n.Labels[v1alpha1.LabelMIGConfigState]
		inPool := len(f.nodePools[n.Name]) > 0
		isGPUNode := n.Labels[labelGPUPresent] == labelTrue || migState != "" || inPool
		if f.outside[n.Name] || !isGPUNode {
			continue
		}
		row := f.onNode(n.Name)
		if since, notReady := nodeNotReady(n); notReady {
			f.notReady[n.Name] = true
			row.Since = since
			f.add(row, problemNodeNotReady)
			continue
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
		types := []string{v1alpha1.ConditionReserved, v1alpha1.ConditionCardHealthy, v1alpha1.ConditionDevicePublished}
		if ga.DeletionTimestamp != nil {
			types = []string{v1alpha1.ConditionReleased}
		}
		for _, typ := range types {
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
			f.add(row, c.Reason)
			if typ == v1alpha1.ConditionReserved {
				f.refused[[2]string{ga.Spec.Pool, c.Reason}]++
			}
		}
	}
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
			row := f.inPool(problem{Since: since, Count: int64(r.Count)}, p.Name)
			row.What = "Requests refused or held back in the last 24 hours: " + hintFor(r.Reason).What
			f.add(row, r.Reason)
		}
	}
}

// events lists the controller's warnings that no status tells, while they are
// still true as far as what was read can say. An event's message is never
// shown: whoever may create events in a namespace may write one that names
// the controller, and only on an object of that namespace.
func (f *problemFinder) events() {
	reservations := make(map[[2]string]*v1alpha1.GPUReservation, len(f.in.Reservations))
	for i := range f.in.Reservations {
		ga := &f.in.Reservations[i]
		reservations[[2]string{ga.Namespace, ga.Name}] = ga
	}
	for i := range f.in.Events {
		e := &f.in.Events[i]
		h := hintFor(e.Reason)
		if e.Type != corev1.EventTypeWarning || cmp.Or(e.ReportingController, e.Source.Component) != controller.ControllerName ||
			h == notProblem || h.Told == byStatus {
			continue
		}
		var row problem
		switch o := e.InvolvedObject; o.Kind {
		case kindGPUReservation:
			row = problem{Namespace: o.Namespace, Reservation: o.Name}
			ga := reservations[[2]string{o.Namespace, o.Name}]
			switch {
			case ga != nil && (o.UID == "" || o.UID == ga.UID):
				row = f.inPool(ofReservation(ga), ga.Spec.Pool)
			case h.Told != byEventAfterEnd:
				continue
			}
		case kindGPUPool:
			if !slices.ContainsFunc(f.in.Pools, func(p v1alpha1.GPUPool) bool { return p.Name == o.Name }) {
				continue
			}
			row = f.inPool(row, o.Name)
		case kindNode:
			if f.nodeEventOver(o.Name, e.Reason) {
				continue
			}
			row = f.onNode(o.Name)
		case kindGPUUsageRecord:
			// Its name is an identifier that says nothing to a reader.
		default:
			continue
		}
		row.Since, row.FromEvent = eventStart(e), true
		f.add(row, e.Reason)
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
	case f.outside[node]:
		return true
	case reason == "NoDevicesPublished" && len(f.nodePools[node]) > 0:
		return true
	}
	return len(f.in.Nodes) > 0 && !slices.ContainsFunc(f.in.Nodes, func(n corev1.Node) bool { return n.Name == node })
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
