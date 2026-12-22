package portal

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/utils/ptr"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// observeFile is an Observe file for the administrator, by column.
func observeFile(t *testing.T, s testServer, path string) []map[string]string {
	t.Helper()
	rec := s.do(http.MethodGet, path, "root")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/csv; charset=utf-8" ||
		!strings.HasPrefix(rec.Header().Get("Content-Disposition"), `attachment; filename="opengpuaas-`) {
		t.Fatalf("GET %s: %d %q %q", path, rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Content-Disposition"))
	}
	recs, err := csv.NewReader(rec.Body).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for _, r := range recs[1:] {
		row := map[string]string{}
		for i, name := range recs[0] {
			row[name] = r[i]
		}
		out = append(out, row)
	}
	return out
}

func wantCells(t *testing.T, what string, row, want map[string]string) {
	t.Helper()
	for column, value := range want {
		if got, ok := row[column]; !ok || got != value {
			t.Errorf("%s: %s = %q (there: %v), want %q", what, column, got, ok, value)
		}
	}
}

// TestObserveFiles: each table of the Observe pages as a file, with its
// figures as numbers, no data as an empty cell with its reason, and no class
// name.
func TestObserveFiles(t *testing.T) {
	t.Parallel()
	s := problemsServer(t)
	now := s.clk.Now()
	putFigures(t, s, "pool-b", 0, 40*time.Minute, 81111, 91, 401, 71)
	putSliceFigures(s, s.invr.assignments[0], 18432, 71)
	outside(s, "node-c", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-c", Phase: v1alpha1.NodePhaseDraining, Reservations: 1,
		LastEnd: ptr.To(metav1.NewTime(now.Add(time.Hour)))})
	s.srv.inventory.Expire()
	card := cardPath(t, s, "pool-a", 0)

	models := observeFile(t, s, "/admin/observe/models.csv")
	wantCells(t, "models", models[len(models)-1], map[string]string{"model": "SIM-A-80GB", "nodes": "1", "cards": "2", "whole": "0", "sliced": "2", "slices_per_size": "20 GB × 2, 40 GB × 1, 80 GB × 1"})
	wantCells(t, "outside", observeFile(t, s, "/admin/observe/outside.csv")[0], map[string]string{"node": "node-c", "gpus": "", "model": ""})

	cards := observeFile(t, s, "/admin/observe/cards.csv")
	if len(cards) != 3 {
		t.Fatalf("%d lines of cards, want 3", len(cards))
	}
	wantCells(t, "the MIG card", cards[0], map[string]string{"card": "Card 1", "node": "node-a", "pool": "SIM-A 80 GB", "in_slices": "yes",
		"holders": "team-a/train, team-b/notebook", "compute_percent": "73", "memory_used_gb": "30", "temperature_celsius": "62", "power_watts": "300",
		"read_at": now.Add(-3 * time.Minute).UTC().Format(time.RFC3339), "last_xid": "79", "memory_errors": "3 uncorrected memory errors in 1 h", "health": "Healthy"})
	wantCells(t, "the free card", cards[1], map[string]string{"compute_percent": "0", "memory_used_gb": "0", "last_xid": "none",
		"holders": "", "memory_errors": "", "no_data_reason": "memory_errors: not collected (the exporter does not publish DCGM_FI_DEV_ECC_DBE_AGG_TOTAL)"})
	wantCells(t, "the stale card", cards[2], map[string]string{"compute_percent": "", "read_at": "", "last_xid": ""})
	if !strings.Contains(cards[2]["no_data_reason"], "compute_percent: last read 40 min ago") {
		t.Errorf("the stale card's reason: %q", cards[2]["no_data_reason"])
	}

	problems := observeFile(t, s, "/admin/observe/problems.csv?team=team-d")
	if len(problems) != 1 {
		t.Fatalf("problems of team-d: %v", problems)
	}
	wantCells(t, "the problem", problems[0], map[string]string{"level": "Warning", "problem": "Over the team's limit", "reservation": "big", "pool": "SIM-A 80 GB"})

	held := observeFile(t, s, card+"/slices.csv")
	if len(held) != 3 {
		t.Fatalf("%d slices, want 3", len(held))
	}
	wantCells(t, "the slice", held[0], map[string]string{"slice": "20 GB", "state": "In use", "team": "team-a", "reservation": "train", "compute_percent": "71", "memory_used_gb": "18"})
	wantCells(t, "the free slice", held[2], map[string]string{"slice": "40 GB", "state": "Free", "compute_percent": ""})

	events := observeFile(t, s, card+"/events.csv")
	wantCells(t, "the event", events[0], map[string]string{"reservation": "team-a/train", "what": "A pod could not be stopped", "type": "Warning",
		"details": "raw text of SIM-A 80 GB", "count": "1", "other_source": "no"})

	for _, p := range []string{"models.csv", "outside.csv", "cards.csv", "problems.csv"} {
		if b := s.do(http.MethodGet, "/admin/observe/"+p, "root").Body.String(); strings.Contains(b, "pool-a") || strings.Contains(b, "pool-b") {
			t.Errorf("%s holds a class name", p)
		}
	}
}

// TestObserveFilesSayWhatIsMissing: a page of the cards is a page of them, a
// failed read is a line of the file, and a filter no page takes is refused:
// a file of everything must not pass for a filtered one.
func TestObserveFilesSayWhatIsMissing(t *testing.T) {
	t.Parallel()
	s := manyCards(t, 70)
	first, second := observeFile(t, s, "/admin/observe/cards.csv"), observeFile(t, s, "/admin/observe/cards.csv?page=2")
	if len(first) != 65 || first[64]["card"] != "Only cards 1 to 64 of 70 are in this file" || len(second) != 7 || second[6]["card"] != "Only cards 65 to 70 of 70 are in this file" {
		t.Errorf("%d and %d lines, the last %v and %v", len(first), len(second), first[len(first)-1], second[len(second)-1])
	}
	s = observeServer(t)
	s.kube.listErrs = map[string]error{"*v1.NodeList": errors.New("the API is down")}
	lines := observeFile(t, s, "/admin/observe/problems.csv")
	if last := lines[len(lines)-1]["problem"]; last != "The nodes cannot be read now: their problems are missing." {
		t.Errorf("the last line %q", last)
	}
	delete(s.invr.classes, "pool-b")
	s.srv.inventory.Expire()
	lines = observeFile(t, s, "/admin/observe/cards.csv")
	if last := lines[len(lines)-1]["card"]; last != "GPU pool 2 is not in these figures: its device class does not exist." {
		t.Errorf("the last line %q", last)
	}
	for _, q := range []string{"pool=zzz", "node=%00", "page=x"} {
		if rec := s.do(http.MethodGet, "/admin/observe/cards.csv?"+q, "root"); rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "zzz") {
			t.Errorf("?%s: %d, want 400 without the value", q, rec.Code)
		}
	}
	if rec := s.do(http.MethodGet, "/admin/observe/cards/card-0000000000000000/slices.csv", "root"); rec.Code != http.StatusNotFound {
		t.Errorf("a card that is not there: %d", rec.Code)
	}
}

// TestObserveFilesOfABadDay: the file says what the page says of a card that
// is unhealthy or in maintenance, of an event another source wrote, and of
// events that could not all be read.
func TestObserveFilesOfABadDay(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	taintDevices(s.invr, driverB, "Lost", "gpu-0")
	gp := gpuPool("pool-a", true, "20Gi")
	gp.Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-1", From: metav1.NewTime(s.clk.Now().Add(-time.Minute))}}
	s.invr.gpuPools = []v1alpha1.GPUPool{gp}
	cards := observeFile(t, s, "/admin/observe/cards.csv")
	wantCells(t, "the card in maintenance", cards[1], map[string]string{"health": "In maintenance"})
	if h := cards[2]["health"]; !strings.HasPrefix(h, "Unhealthy: ") {
		t.Errorf("the lost card's health is %q", h)
	}

	foreign := assignmentEvent("team-a", "train", "PodStopFailed", "m", s.clk.Now())
	foreign.Source.Component = "somebody"
	s.kube.events = append(s.kube.events, foreign)
	events := cardPath(t, s, "pool-a", 0) + "/events.csv"
	wantCells(t, "another source's event", observeFile(t, s, events)[0], map[string]string{"what": "PodStopFailed", "other_source": "yes"})
	s.kube.eventsErr = errors.New("the API is down")
	wantCells(t, "events unread", observeFile(t, s, events)[0], map[string]string{"when": "The events cannot be read now."})

	c := crowdedCard(t, 1, 150)
	lines := observeFile(t, c, cardPath(t, c, "pool-a", 0)+"/events.csv")
	if last := lines[len(lines)-1]["when"]; !strings.Contains(last, "Some events may be missing") {
		t.Errorf("the last line of a list cut short: %q", last)
	}
}

// TestObserveProblemsFileHoldsMoreThanThePage: the page shows 200 problems,
// its file 2000.
func TestObserveProblemsFileHoldsMoreThanThePage(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	for i := range maxProblems + 5 {
		s.kube.nodes = append(s.kube.nodes, wholeNode(fmt.Sprintf("down-%03d", i), corev1.ConditionUnknown, s.clk.Now()))
	}
	if lines := observeFile(t, s, "/admin/observe/problems.csv"); len(lines) != maxProblems+5 {
		t.Errorf("%d lines, want %d problems and no note", len(lines), maxProblems+5)
	}
}

// TestObserveFilesAreLogged: one line a download, with who, which file and the
// filters; none for a refused one.
func TestObserveFilesAreLogged(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	card := cardPath(t, s, "pool-a", 0)
	s.logs.Reset()
	s.do(http.MethodGet, "/admin/observe/cards.csv?team=team-a&pool=pool-a", "root")
	s.do(http.MethodGet, card+"/events.csv", "root")
	s.do(http.MethodGet, "/admin/observe/cards.csv", "alice")
	s.do(http.MethodGet, "/admin/observe/cards.csv?pool=zzz", "root")
	var got []string
	for _, l := range strings.Split(strings.TrimSpace(s.logs.String()), "\n") {
		var e map[string]any
		if json.Unmarshal([]byte(l), &e) == nil && e["msg"] == "admin CSV download" {
			got = append(got, fmt.Sprint(e["admin"], " ", e["table"], " ", e["path"], " ", e["filterTeam"], " ", e["filterPool"]))
		}
	}
	want := []string{"root cards /admin/observe/cards.csv team-a pool-a", "root card-events " + card + "/events.csv  "}
	if !slices.Equal(got, want) {
		t.Errorf("downloads logged:\n%q\nwant\n%q", got, want)
	}
}

// TestObservePagesLinkTheirFiles: each table has its link, with the filters
// and the page shown.
func TestObservePagesLinkTheirFiles(t *testing.T) {
	t.Parallel()
	s := problemsServer(t)
	outside(s, "node-c", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-c", Phase: v1alpha1.NodePhaseUnmanaged})
	s.srv.inventory.Expire()
	card := cardPath(t, s, "pool-a", 0)
	for page, links := range map[string][]string{
		"/admin/observe":                      {"/admin/observe/models.csv", "/admin/observe/outside.csv"},
		"/admin/observe/cards?team=team-a":    {"/admin/observe/cards.csv?team=team-a"},
		"/admin/observe/problems?node=node-b": {"/admin/observe/problems.csv?node=node-b"},
		card:                                  {card + "/slices.csv", card + "/events.csv"},
	} {
		body := observe(t, s, page)
		for _, l := range links {
			if !strings.Contains(body, `href="`+l+`" download`) {
				t.Errorf("%s has no link to %s", page, l)
			}
		}
	}
	m := manyCards(t, 70)
	containsAll(t, "page 2", observe(t, m, "/admin/observe/cards?page=2"), `href="/admin/observe/cards.csv?page=2" download`)
}
