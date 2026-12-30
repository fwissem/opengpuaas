package portal

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// The Problems page of Observe (F3): the reads of buildProblems and the list.
// Everything is read with the portal's own rights, for an administrator
// checked afresh; nothing is written. What could not be read is said on the
// page, which then never claims that there is no problem.

const (
	routeObserveProblems = "/admin/observe/problems"
	// nodePageSize is how many nodes one call reads, maxProblemNodes the bound
	// of all; maxProblemEvents bounds the events read of one kind (eachEvent).
	nodePageSize     = 100
	maxProblemNodes  = 10 * nodePageSize
	maxProblemEvents = 500
	// maxObjectName is the longest name of an object.
	maxObjectName = 253
)

// problemsPage is the data of the Problems page.
type problemsPage struct {
	Rows  []problemRow
	Total int
	// Missing says what the list may lack, a sentence each.
	Missing []string
	// PastLimit tells that some of the cards chosen have no usage history
	// (fleetCard.pastLimit), which a note over the list says.
	PastLimit bool
	// list is what Rows are made from, for the file.
	list problemList
}

// problemRow is a problem with the address of its card, "" without one.
type problemRow struct {
	problem
	CardPath string
	// PoolPath is the page of a managed pool that says more (managedPoolAdvice).
	PoolPath string
}

// Counted is the row's number of errors, requests or billing records in words,
// "" without one.
func (r problemRow) Counted() string {
	switch {
	case r.Count == 0:
		return ""
	case r.Billing:
		return plural(int(r.Count), "record")
	case r.problem.Reason == problemMemoryErrors:
		return plural(int(r.Count), "error")
	}
	return plural(int(r.Count), "request")
}

// handleObserveProblemsPage serves the Problems page.
func (s *Server) handleObserveProblemsPage(w http.ResponseWriter, r *http.Request) {
	p, f, cards, ok := s.observed(w, r, routeObserveProblems)
	if !ok {
		return
	}
	p.Problems = s.problems(r.Context(), f, cards, p.Form.observeFilter, maxProblems)
	p.Form.offer(p.Problems.list.Places)
	s.renderObserve(w, r, "observe_problems", p)
}

// problems reads what the fleet f lacks and lists the problems of the filter,
// limit rows at most; cards are those the filter chooses, of which the first
// observeCardsPerPage have their history read.
func (s *Server) problems(ctx context.Context, f *fleet, cards []fleetCard, filter observeFilter, limit int) *problemsPage {
	in := problemsInput{Now: s.now(), AppNamespace: s.cfg.PolicyParams.Namespace, Inventory: f.inv, Pools: f.pools,
		Reservations: f.inv.reservations, Filter: filter, Limit: limit}
	p := &problemsPage{}
	if f.poolsUnread {
		p.Missing = append(p.Missing, "The pools' own state cannot be read now: their problems are missing.")
	}

	read := cards[:min(len(cards), observeCardsPerPage)]
	sources := []struct{ kind, namespace, what string }{
		{kindGPUReservation, "", "reservations"},
		{kindGPUPool, metav1.NamespaceDefault, "pools"},
		{kindNode, metav1.NamespaceDefault, "nodes"},
		{kindGPUUsageRecord, in.AppNamespace, "billing records"},
	}
	events, notes := make([][]corev1.Event, len(sources)), make([]string, len(sources)+2)
	var wg sync.WaitGroup
	for i, src := range sources {
		if src.namespace == "" && src.kind != kindGPUReservation {
			continue // no application namespace is set
		}
		wg.Go(func() { events[i], notes[i] = s.controllerEvents(ctx, src.kind, src.namespace, src.what) })
	}
	wg.Go(func() { in.Nodes, notes[len(sources)] = s.wholeNodes(ctx) })
	wg.Go(func() { in.Figures, notes[len(sources)+1] = s.figuresToJudge(ctx, f.cards, read) })
	wg.Wait()
	in.NodesUnread = notes[len(sources)] != ""
	p.PastLimit = slices.ContainsFunc(cards, func(c fleetCard) bool { return c.pastLimit })
	for _, e := range events {
		in.Events = append(in.Events, e...)
	}
	for _, n := range notes {
		if n != "" {
			p.Missing = append(p.Missing, n)
		}
	}
	if n := len(cards) - len(read); n > 0 {
		p.Missing = append(p.Missing, "The figures and errors of "+plural(n, "card")+" are not read: the page reads "+
			strconv.Itoa(observeCardsPerPage)+" at most. Choose a node or a pool to see the others.")
	}

	list := buildProblems(in)
	p.list, p.Total = list, list.Total
	paths := make(map[[2]string]string, len(f.cards))
	for i := range f.cards {
		c := &f.cards[i]
		paths[[2]string{c.Pool, "card " + strconv.Itoa(c.Number)}] = c.Path()
	}
	for i := range list.Rows {
		row := &list.Rows[i]
		page := s.managedPoolAdvice(row)
		p.Rows = append(p.Rows, problemRow{problem: *row, CardPath: paths[[2]string{row.poolName, row.Card}], PoolPath: page})
	}
	return p
}

// figuresToJudge are the figures of the cards chosen of all. When none of them
// has a recent one, others are read too, observeCardsPerPage in all at most:
// that a card gives none is a problem where others do, and nothing where the
// cluster measures none.
func (s *Server) figuresToJudge(ctx context.Context, all, chosen []fleetCard) (map[string]cardFigures, string) {
	figures, note := s.cardFigures(ctx, chosen)
	if len(chosen) == 0 || note != "" {
		return figures, note
	}
	for _, f := range figures {
		if s.now().Sub(f.LastReading) <= figuresStale {
			return figures, ""
		}
	}
	var others []fleetCard
	for i := range all {
		if len(chosen)+len(others) == observeCardsPerPage {
			break
		}
		if _, read := figures[all[i].card.ID]; !read {
			others = append(others, all[i])
		}
	}
	more, note := s.cardFigures(ctx, others)
	maps.Copy(figures, more)
	return figures, note
}

// cardFigures are the figures of cards by inventory ID, without those whose
// history cannot be read; note says how many.
func (s *Server) cardFigures(ctx context.Context, cards []fleetCard) (figures map[string]cardFigures, note string) {
	figures = make(map[string]cardFigures, len(cards))
	var mu sync.Mutex
	failed, noNamespace := 0, false
	s.eachCardHistory(ctx, cards, func(i int, spec *v1alpha1.GPUUsageHistorySpec, err error) {
		var fig cardFigures
		if spec != nil && spec.Fine != nil {
			// A history that is no longer written keeps its slots: only the
			// memory errors of the last 24 hours count.
			ecc, step := spec.Fine.ECCUncorrected, time.Duration(spec.Fine.StepSeconds)*time.Second
			for len(ecc) > 0 && s.now().Sub(slotTime(0, len(ecc), spec.Fine.End.Time, step)) > 24*time.Hour+step {
				ecc = ecc[1:]
			}
			fig = cardFiguresOf(spec.Fine, spec.Fine.XidCode, ecc)
		}
		fig.PastLimit = cards[i].pastLimit
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			failed++
			noNamespace = noNamespace || errors.Is(err, errNoAppNamespace)
			return
		}
		figures[cards[i].card.ID] = fig
	})
	switch {
	case noNamespace:
		return figures, "The portal reads no usage history: the cards' errors and missing figures are not known."
	case failed > 0:
		return figures, "The usage history of " + plural(failed, "card") + " cannot be read now: their errors and missing figures are not known."
	}
	return figures, ""
}

// slimNode is what a problem needs of n and nothing else: its identity, the
// three labels buildProblems reads, whether it is ready and since when, and its
// device-plugin GPUs.
func slimNode(n *corev1.Node) corev1.Node {
	slim := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n.Name, UID: n.UID, Labels: map[string]string{}}}
	for _, name := range []string{labelGPUPresent, v1alpha1.LabelManaged, v1alpha1.LabelMIGConfigState} {
		if v, ok := n.Labels[name]; ok {
			slim.Labels[name] = v
		}
	}
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			slim.Status.Conditions = []corev1.NodeCondition{{Type: c.Type, Status: c.Status, LastTransitionTime: c.LastTransitionTime}}
		}
	}
	if len(n.Status.Allocatable) == 0 {
		return slim
	}
	slim.Status.Allocatable = corev1.ResourceList{}
	for name, count := range n.Status.Allocatable {
		if inventory.IsDevicePluginGPU(name) {
			slim.Status.Allocatable[name] = count
		}
	}
	if len(slim.Status.Allocatable) == 0 {
		// None: said as 0, for an empty list means that they were not read.
		slim.Status.Allocatable["nvidia.com/gpu"] = resource.Quantity{}
	}
	return slim
}

// wholeNodes are the cluster's nodes, read whole and kept as slimNode has them,
// maxProblemNodes at most; note says what is missing.
func (s *Server) wholeNodes(ctx context.Context) (nodes []corev1.Node, note string) {
	for next := ""; ; {
		var list corev1.NodeList // of its own: a decoder keeps what a page leaves out
		if err := s.kube.List(ctx, &list, client.Limit(int64(min(nodePageSize, maxProblemNodes-len(nodes)))), client.Continue(next)); err != nil {
			s.log.Error("listing the nodes failed; their problems are not shown", "read", len(nodes), "error", err)
			return nil, "The nodes cannot be read now: their problems are missing."
		}
		for i := range list.Items {
			nodes = append(nodes, slimNode(&list.Items[i]))
		}
		switch next = list.Continue; {
		case next == "":
			return nodes, ""
		case len(nodes) >= maxProblemNodes:
			return nodes, "Only the first " + strconv.Itoa(len(nodes)) + " nodes are read: problems of the others are missing."
		}
	}
}

// controllerEvents are the warnings that claim the controller as their source
// on the objects of kind, in namespace ("" for all), without their texts.
// buildProblems checks the claim against the objects.
func (s *Server) controllerEvents(ctx context.Context, kind, namespace, what string) (events []corev1.Event, note string) {
	more, err := s.eachEvent(ctx, maxProblemEvents, func(e *corev1.Event) {
		o := e.InvolvedObject
		if max(len(e.Reason), len(e.ReportingController), len(e.Source.Component), len(o.Name), len(o.Namespace), len(o.APIVersion), len(o.UID)) > maxObjectName {
			return // the controller writes none like it
		}
		events = append(events, corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Namespace: e.Namespace, CreationTimestamp: e.CreationTimestamp},
			InvolvedObject: corev1.ObjectReference{Kind: o.Kind, APIVersion: o.APIVersion, Namespace: o.Namespace, Name: o.Name, UID: o.UID},
			Type:           e.Type, Reason: e.Reason, ReportingController: e.ReportingController, Source: corev1.EventSource{Component: e.Source.Component},
			FirstTimestamp: e.FirstTimestamp, LastTimestamp: e.LastTimestamp, EventTime: e.EventTime,
		})
	}, client.InNamespace(namespace), client.MatchingFields{"involvedObject.kind": kind, "type": corev1.EventTypeWarning, "source": controller.ControllerName})
	switch {
	case err != nil:
		s.log.Error("listing the controller's warnings failed; some problems are not shown", "kind", kind, "error", err)
		return events, "The events of the " + what + " cannot be read now: some of their problems are missing."
	case more:
		return events, "The cluster holds more than " + strconv.Itoa(maxProblemEvents) + " warnings on the " + what + ": some of their problems may be missing."
	}
	return events, ""
}

// Began is when the problem began, nil when that is not known.
func (r problemRow) Began() *time.Time {
	if r.Since.IsZero() {
		return nil
	}
	return &r.Since
}
