package portal

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
)

// The Problems page of Observe (F3): the reads of buildProblems and the list.
// Everything is read with the portal's own rights, for an administrator
// checked afresh; nothing is written. What could not be read is said on the
// page, which then never claims that there is no problem.

const (
	routeObserveProblems = "/admin/observe/problems"
	// problemPageSize is how many nodes or events one call reads: an event's
	// texts have no bound at the API, so only one page is held whole.
	problemPageSize = 100
	// maxProblemEvents bounds the events read of one kind, maxProblemNodes the
	// nodes.
	maxProblemEvents = 5 * problemPageSize
	maxProblemNodes  = 10 * problemPageSize
	// maxObjectName is the longest name of an object.
	maxObjectName = 253
)

// problemsPage is the data of the Problems page.
type problemsPage struct {
	Rows  []problemRow
	Total int
	// Missing says what the list may lack, a sentence each.
	Missing []string
	// list is what Rows are made from, for the file.
	list problemList
}

// problemRow is a problem with the address of its card, "" without one.
type problemRow struct {
	problem
	CardPath string
}

// Counted is the row's number of errors or requests in words, "" without one.
func (r problemRow) Counted() string {
	switch {
	case r.Count == 0:
		return ""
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
	wg.Go(func() { in.Figures, notes[len(sources)+1] = s.cardFigures(ctx, read) })
	wg.Wait()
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
	for _, row := range list.Rows {
		p.Rows = append(p.Rows, problemRow{problem: row, CardPath: paths[[2]string{row.poolName, row.Card}]})
	}
	return p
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
			fig = cardFiguresOf(spec.Fine, spec.Fine.XidCode, spec.Fine.ECCUncorrected)
		}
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

// wholeNodes are the cluster's nodes with what a problem needs of them: their
// identity, labels, conditions and allocatable resources.
func (s *Server) wholeNodes(ctx context.Context) (nodes []corev1.Node, note string) {
	for next := ""; ; {
		var list corev1.NodeList // of its own: a decoder keeps what a page leaves out
		if err := s.kube.List(ctx, &list, client.Limit(problemPageSize), client.Continue(next)); err != nil {
			s.log.Error("listing the nodes failed; their problems are not shown", "read", len(nodes), "error", err)
			return nil, "The nodes cannot be read now: their problems are missing."
		}
		for i := range list.Items {
			n := &list.Items[i]
			slim := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n.Name, UID: n.UID, Labels: n.Labels}}
			slim.Status.Conditions, slim.Status.Allocatable = n.Status.Conditions, n.Status.Allocatable
			nodes = append(nodes, slim)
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
	for next, read := "", 0; ; {
		var list corev1.EventList
		if err := s.kube.List(ctx, &list, client.InNamespace(namespace), client.Limit(problemPageSize), client.Continue(next),
			client.MatchingFields{"involvedObject.kind": kind, "type": corev1.EventTypeWarning, "source": controller.ControllerName}); err != nil {
			s.log.Error("listing the controller's warnings failed; some problems are not shown", "kind", kind, "read", read, "error", err)
			return events, "The events of the " + what + " cannot be read now: some of their problems are missing."
		}
		read += len(list.Items)
		for i := range list.Items {
			e := &list.Items[i]
			o := e.InvolvedObject
			if max(len(e.Reason), len(e.ReportingController), len(e.Source.Component), len(o.Name), len(o.Namespace), len(o.APIVersion), len(o.UID)) > maxObjectName {
				continue // the controller writes none like it
			}
			events = append(events, corev1.Event{
				ObjectMeta:     metav1.ObjectMeta{Namespace: e.Namespace, CreationTimestamp: e.CreationTimestamp},
				InvolvedObject: corev1.ObjectReference{Kind: o.Kind, APIVersion: o.APIVersion, Namespace: o.Namespace, Name: o.Name, UID: o.UID},
				Type:           e.Type, Reason: e.Reason, ReportingController: e.ReportingController, Source: corev1.EventSource{Component: e.Source.Component},
				FirstTimestamp: e.FirstTimestamp, LastTimestamp: e.LastTimestamp, EventTime: e.EventTime,
			})
		}
		switch next = list.Continue; {
		case next == "":
			return events, ""
		case read >= maxProblemEvents:
			return events, "The cluster holds more than " + strconv.Itoa(maxProblemEvents) + " warnings on the " + what + ": some of their problems may be missing."
		}
	}
}

// Began is when the problem began, nil when that is not known.
func (r problemRow) Began() *time.Time {
	if r.Since.IsZero() {
		return nil
	}
	return &r.Since
}
