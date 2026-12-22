package portal

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
)

// pastLimitServer is a site of three cards more than the controller keeps the
// usage history of; the last card has none for that reason. The others of its
// node are measured.
func pastLimitServer(t *testing.T) (s testServer, path string) {
	t.Helper()
	s = manyCards(t, controller.MaxCardHistories+3)
	putFigures(t, s, "pool-a", 1, 3*time.Minute, 1024, 1, 1, 1)
	// Of the node before the last, whose very last card gives none.
	for i := controller.MaxCardHistories - 5; i < controller.MaxCardHistories-1; i++ {
		putFigures(t, s, "pool-a", i, 3*time.Minute, 1024, 1, 1, 1)
	}
	seen := map[string]bool{}
	for _, sl := range s.invr.slices {
		if n := *sl.Spec.NodeName; !seen[n] {
			seen[n] = true
			s.kube.nodes = append(s.kube.nodes, wholeNode(n, corev1.ConditionTrue, s.clk.Now()))
		}
	}
	return s, cardPath(t, s, "pool-a", controller.MaxCardHistories+2)
}

const (
	limitNote = "This cluster has 515 cards. The controller keeps the usage history of 512 at most, so the figures and the errors of the other 3 are not known."
	limitWhy  = "past the 512 cards that have a usage history"
)

// TestObserveSaysTheCardLimit: a site with more cards than the controller
// keeps the history of says so on the pages and in the files of the cards, once
// each; one within the limit does not.
func TestObserveSaysTheCardLimit(t *testing.T) {
	t.Parallel()
	s, path := pastLimitServer(t)
	for _, p := range []string{"/admin/observe", "/admin/observe/cards", "/admin/observe/cards?node=node-000", problemsPath, path} {
		if n := strings.Count(observe(t, s, p), limitNote); n != 1 {
			t.Errorf("%s says it %d times, want once", p, n)
		}
	}
	for _, p := range []string{"/admin/observe/cards.csv", "/admin/observe/problems.csv"} {
		if n := strings.Count(s.do(http.MethodGet, p, "root").Body.String(), "keeps the usage history of 512 at most"); n != 1 {
			t.Errorf("%s says it %d times, want once", p, n)
		}
	}
	within := manyCards(t, controller.MaxCardHistories)
	for _, p := range []string{"/admin/observe", problemsPath} {
		if strings.Contains(observe(t, within, p), "usage history of 512") {
			t.Errorf("%s speaks of the limit with 512 cards", p)
		}
	}
}

// TestObserveCardPastTheLimit: such a card says why it has no figure, no error
// and no chart, and promises no first measurement; one within the limit still
// waits for its first.
func TestObserveCardPastTheLimit(t *testing.T) {
	t.Parallel()
	s, path := pastLimitServer(t)
	page := observe(t, s, path)
	containsAll(t, "the card's page", page, "no data: "+limitWhy, "No usage history is kept for this card: the controller keeps those of 512 cards at most.")
	for _, bad := range []string{"no measurement yet", "The first is expected", "No measurements yet"} {
		if strings.Contains(page, bad) {
			t.Errorf("the page of a card past the limit says %q", bad)
		}
	}
	if b := observe(t, s, path+"?range=14d"); !strings.Contains(b, "No usage history is kept for this card") {
		t.Error("the 14 days of a card past the limit do not say why they are empty")
	}
	node := fmt.Sprintf("node-%03d", controller.MaxCardHistories/8)
	containsAll(t, "the Cards page", observe(t, s, "/admin/observe/cards?node="+node), "no data: "+limitWhy)
	rows := observeFile(t, s, "/admin/observe/cards.csv?node="+node)
	if why := rows[0]["no_data_reason"]; !strings.Contains(why, limitWhy) {
		t.Errorf("the file's reason: %q", why)
	}

	first := observe(t, s, cardPath(t, s, "pool-a", 0))
	if strings.Contains(first, limitWhy) || !strings.Contains(first, "no measurement yet") {
		t.Error("a card within the limit is said to be past it")
	}

	// It lost its place a while ago, or a moment ago: what was read then is
	// shown while it is current, and no longer.
	putFigures(t, s, "pool-a", controller.MaxCardHistories+2, 3*time.Minute, 2048, 55, 1, 1)
	b := observe(t, s, path)
	wantTiles(t, b, map[string]string{"Compute": "55 %"})
	if strings.Contains(b, "No usage history is kept") {
		t.Error("the charts of a card that still has a history are gone")
	}
	putFigures(t, s, "pool-a", controller.MaxCardHistories+2, 50*time.Minute, 2048, 55, 1, 1)
	containsAll(t, "a reading of 50 min ago", observe(t, s, path), "no data: "+limitWhy)
}

// TestObserveCardLimitWithoutASource: where nothing is measured, that is the
// reason, for every card.
func TestObserveCardLimitWithoutASource(t *testing.T) {
	t.Parallel()
	s := manyCards(t, controller.MaxCardHistories+3)
	for i := range s.invr.assignments {
		s.invr.assignments[i].Status.Usage = nil
		s.invr.assignments[i].Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(s.clk.Now().Add(-time.Hour))}}
	}
	body := observe(t, s, cardPath(t, s, "pool-a", controller.MaxCardHistories+2))
	if !strings.Contains(body, whySourceOff) || strings.Contains(body, "usage history of 512") || strings.Contains(body, limitWhy) {
		t.Error("the page speaks of the limit where nothing is measured")
	}
}

// TestObserveProblemsPastTheLimit: that such a card gives no figure is no fault
// of the exporter, and a page that knows nothing of it does not say that there
// is no problem.
func TestObserveProblemsPastTheLimit(t *testing.T) {
	t.Parallel()
	s, _ := pastLimitServer(t)
	node := fmt.Sprintf("node-%03d", controller.MaxCardHistories/8)
	for _, q := range []string{"?node=" + node, "?node=" + node + "&pool=pool-a"} {
		body := observe(t, s, problemsPath+q)
		if rows := problemRows(body); len(rows) != 0 {
			t.Errorf("%s: %q, want no row", q, rows)
		}
		if strings.Contains(body, "No problem matches the filters") || !strings.Contains(body, "No matching problem in what could be read") {
			t.Errorf("%s: the page is sure of cards it knows nothing of", q)
		}
	}
	// One within the limit that gives none is still a problem.
	last := fmt.Sprintf("node-%03d", controller.MaxCardHistories/8-1)
	if rows := problemRows(observe(t, s, problemsPath+"?node="+last)); len(rows) != 4 {
		t.Errorf("%d rows of %s, want its 4 cards without figures: %q", len(rows), last, rows)
	}
	// A card that lost its place just after an error still tells the error.
	lost := controller.MaxCardHistories + 2
	putFigures(t, s, "pool-a", lost, 3*time.Minute, 1024, 1, 1, 1)
	putErrors(t, s, "pool-a", lost, 8, 79)
	h := s.kube.histories["opengpuaas/"+controller.CardHistoryName("pool-a", poolCards(t, s, "pool-a")[lost].card.ID)].Spec.Fine
	for _, v := range [][]int32{h.MemoryMiB, h.UtilizationPercent, h.PowerWatts, h.TemperatureCelsius} {
		for i := len(v) - 8; i < len(v); i++ {
			v[i] = v1alpha1.NoReading
		}
	}
	containsAll(t, "the error", strings.Join(problemRows(observe(t, s, problemsPath+"?node="+node)), "\n"), "Xid 79")
}
