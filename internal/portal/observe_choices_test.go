package portal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// optionsOf are the values and texts the filter name of a page offers.
func optionsOf(body, name string) map[string]string {
	out := map[string]string{}
	sel := regexp.MustCompile(`(?s)<select id="observe-` + name + `".*?</select>`).FindString(body)
	for _, m := range regexp.MustCompile(`<option value="([^"]+)"[^>]*>([^<]*)</option>`).FindAllStringSubmatch(sel, -1) {
		out[m[1]] = m[2]
	}
	return out
}

// TestObserveProblemsOffersWhatItLists: the filters of Problems offer the
// node, the pool, the model and the team of every row, also those that no card
// shows; the choice then keeps the row. The other pages offer what they show.
func TestObserveProblemsOffersWhatItLists(t *testing.T) {
	t.Parallel()
	s := problemsServer(t)
	now := s.clk.Now()
	s.kube.nodes = append(s.kube.nodes, wholeNode("node-bare", corev1.ConditionFalse, now), wholeNode("node-quiet", corev1.ConditionTrue, now))
	const unlisted = "gpu-unlisted.example.com"
	gp := v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: unlisted, UID: "u"}}
	gp.Status.Model = "MODEL-X"
	gp.Status.Conditions = []metav1.Condition{{Type: v1alpha1.PoolConditionListed, Status: metav1.ConditionFalse, Reason: "NotListed", LastTransitionTime: metav1.NewTime(now)}}
	s.kube.gpuPools = append(s.kube.gpuPools, gp)

	body := observe(t, s, problemsPath)
	for _, tt := range []struct{ filter, value, text, reason string }{
		{"team", "team-d", "team-d", v1alpha1.ReasonOverQuota},  // holds nothing
		{"node", "node-bare", "node-bare", problemNodeNotReady}, // publishes no card
		{"pool", unlisted, untitledPool, "NotListed"},
		{"model", "MODEL-X", "MODEL-X", "NotListed"},
	} {
		if text, ok := optionsOf(body, tt.filter)[tt.value]; !ok || text != tt.text {
			t.Errorf("the filter %s offers %v, want %s as %q", tt.filter, optionsOf(body, tt.filter), tt.value, tt.text)
		}
		q := "?" + url.Values{tt.filter: {tt.value}}.Encode()
		chosen := observe(t, s, problemsPath+q)
		if rows := problemRows(chosen); len(rows) != 1 || !strings.Contains(chosen, "<code>"+tt.reason+"</code>") || strings.Contains(chosen, "is ignored") {
			t.Errorf("%s: %q, want the one row of %s", q, rows, tt.reason)
		}
		if len(observeFile(t, s, "/admin/observe/problems.csv"+q)) != 1 {
			t.Errorf("%s: the file has other rows than the page", q)
		}
		if _, ok := optionsOf(observe(t, s, "/admin/observe"), tt.filter)[tt.value]; ok {
			t.Errorf("the Overview offers %s, of which it shows nothing", tt.value)
		}
	}
	s.kube.gpuPools[len(s.kube.gpuPools)-1].Spec.DisplayName = "Old cards"
	if got := optionsOf(observe(t, s, problemsPath+"?pool="+unlisted), "pool")[unlisted]; got != "Old cards" {
		t.Errorf("the chosen pool reads %q, want its display name", got)
	}
	// What is offered on the page stays whole when something is chosen.
	if got := optionsOf(observe(t, s, problemsPath+"?node=node-b"), "team"); got["team-d"] == "" || got["team-a"] == "" {
		t.Errorf("with a node chosen the teams are %v", got)
	}
	if strings.Contains(regexp.MustCompile(`value="[^"]*"`).ReplaceAllString(body, ""), unlisted) {
		t.Error("the page shows a class name")
	}
	if body := observe(t, s, "/admin/observe/cards?pool="+unlisted); strings.Contains(regexp.MustCompile(`"[^"]*"`).ReplaceAllString(body, ""), unlisted) {
		t.Error("the Cards page shows a class name")
	}
}

// TestObserveProblemsNodesCutShort: that a pool was emptied on purpose is said
// only when every node was read: one past the bound may be the cause.
func TestObserveProblemsNodesCutShort(t *testing.T) {
	t.Parallel()
	server := func(late ...corev1.Node) testServer {
		s := observeServer(t)
		now := s.clk.Now()
		s.invr.slices = s.invr.slices[:len(s.invr.slices)-1] // node-b publishes nothing
		refused := assignment("wait", "pool-b", "", "", v1alpha1.PhasePending)
		refused.Namespace, refused.Status.Team = "team-d", "team-d"
		refused.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonNoDevicePublished}}
		s.invr.assignments = []v1alpha1.GPUReservation{refused}
		out := wholeNode("node-b", corev1.ConditionTrue, now)
		out.Labels[v1alpha1.LabelManaged] = v1alpha1.LabelManagedFalse
		s.kube.nodes = append(s.kube.nodes, out, wholeNode("node-a", corev1.ConditionTrue, now))
		for i := range maxProblemNodes - 2 {
			n := wholeNode(fmt.Sprintf("cpu-%04d", i), corev1.ConditionTrue, now)
			n.Labels = nil
			s.kube.nodes = append(s.kube.nodes, n)
		}
		s.kube.nodes = append(s.kube.nodes, late...)
		gp := &s.kube.gpuPools[1]
		gp.Status.UnmanagedNodes = []v1alpha1.UnmanagedNodeStatus{{Node: "node-b", Phase: v1alpha1.NodePhaseUnmanaged}}
		gp.Status.Conditions = []metav1.Condition{{Type: v1alpha1.PoolConditionSlicesSeen, Status: metav1.ConditionFalse, Reason: v1alpha1.PoolReasonNoDevices}}
		return s
	}
	has := func(body, reason string) bool { return strings.Contains(body, "<code>"+reason+"</code>") }

	whole := observe(t, server(), problemsPath)
	if !has(whole, problemPoolEmptied) || has(whole, v1alpha1.PoolReasonNoDevices) || strings.Contains(whole, "nodes are read") {
		t.Errorf("a pool emptied on purpose, all nodes read: %q", problemRows(whole))
	}
	cut := observe(t, server(wholeNode("node-late", corev1.ConditionTrue, newFakeClock().Now())), problemsPath)
	if has(cut, problemPoolEmptied) || !has(cut, v1alpha1.PoolReasonNoDevices) || !has(cut, v1alpha1.ReasonNoDevicePublished) || !strings.Contains(cut, "Only the first 1000 nodes are read") {
		t.Errorf("a list of nodes cut short: %q", problemRows(cut))
	}
}

// shortPages answers with at most seven objects a page, as an API server may.
type shortPages struct{ Kube }

func (k shortPages) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if limit := (&client.ListOptions{}).ApplyOptions(opts).Limit; limit > 7 {
		opts = append(opts, client.Limit(7))
	}
	return k.Kube.List(ctx, list, opts...)
}

// TestObserveBoundsWithShortPages: the bounds hold to the object, whatever the
// size of the pages the API gives.
func TestObserveBoundsWithShortPages(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	for i := range maxProblemNodes + 50 {
		s.kube.nodes = append(s.kube.nodes, wholeNode(fmt.Sprintf("n-%04d", i), corev1.ConditionTrue, s.clk.Now()))
	}
	for i := range maxProblemEvents + 50 {
		s.kube.events = append(s.kube.events, controllerWarning("team-a", kindGPUReservation, fmt.Sprintf("x-%d", i), "u", "PodStopFailed", s.clk.Now()))
	}
	s.srv.kube = shortPages{s.srv.kube}
	if nodes, note := s.srv.wholeNodes(t.Context()); len(nodes) != 1000 || !strings.Contains(note, "first 1000 nodes") {
		t.Errorf("%d nodes, note %q", len(nodes), note)
	}
	if events, note := s.srv.controllerEvents(t.Context(), kindGPUReservation, "", "reservations"); len(events) != 500 || !strings.Contains(note, "more than 500") {
		t.Errorf("%d events, note %q", len(events), note)
	}
}

// TestObserveFileLinksAreNamed: each link to a file says which table it gives:
// a screen reader lists links without their headings.
func TestObserveFileLinksAreNamed(t *testing.T) {
	t.Parallel()
	s := problemsServer(t)
	outside(s, "node-c", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-c", Phase: v1alpha1.NodePhaseUnmanaged})
	s.srv.inventory.Expire()
	for page, names := range map[string][]string{
		"/admin/observe":            {"the cards by model", "the nodes outside OpenGPUaaS"},
		"/admin/observe/cards":      {"the cards", "the nodes outside OpenGPUaaS"},
		problemsPath:                {"the problems"},
		routeObserveTime:            {"the capacity by the hour", "the idle share and demand by the day", "the top consumers"},
		cardPath(t, s, "pool-a", 0): {"the slices", "the use over time", "the recent events"},
		cardPath(t, s, "pool-b", 0): {"the reservation"},
	} {
		var got []string
		for _, m := range regexp.MustCompile(` download aria-label="Download CSV of ([^"]+)">Download CSV</a>`).FindAllStringSubmatch(observe(t, s, page), -1) {
			got = append(got, m[1])
		}
		if strings.Join(got, "|") != strings.Join(names, "|") || strings.Count(observe(t, s, page), " download") != len(names) {
			t.Errorf("%s: files named %q, want %q", page, got, names)
		}
	}
}

// TestObserveProblemsNoneInPart: with a filter and a failed read the page does
// not say that no problem matches.
func TestObserveProblemsNoneInPart(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	s.kube.nodes = []corev1.Node{wholeNode("node-a", corev1.ConditionTrue, s.clk.Now()), wholeNode("node-b", corev1.ConditionTrue, s.clk.Now())}
	putFigures(t, s, "pool-a", 0, 3*time.Minute, 1, 1, 1, 1)
	putFigures(t, s, "pool-a", 1, 3*time.Minute, 1, 1, 1, 1)
	s.kube.eventsErr = errors.New("the API is down")
	rec := s.do(http.MethodGet, problemsPath+"?node=node-a", "root").Body.String()
	containsAll(t, "a filter and a failed read", rec, "No matching problem in what could be read", "Clear the filters")
	if strings.Contains(rec, "No problem matches the filters") {
		t.Error("the page is sure although a read failed")
	}
}
