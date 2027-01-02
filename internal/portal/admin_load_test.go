package portal

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Bounds of the Admin view's assignments page on the fakes: the handler's
// time and the body's size, whatever the number of assignments and events.
const (
	// adminPageTimeBound only catches a hang: the test runs under -race next to
	// the gate's other packages, where a tight wall-clock bound flakes. The
	// call and size bounds below carry the property.
	adminPageTimeBound = 30 * time.Second
	// adminPageSizeBound bounds what the rows and the events add to the page
	// with none: the shell, the tiles and the cards are a fixed cost.
	adminPageSizeBound = 512 << 10
)

// eventLists counts the history's list calls the fake saw.
func (k *fakeKube) eventLists() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	n := 0
	for _, o := range k.listOpts {
		if o.FieldSelector != nil && o.FieldSelector.String() == "involvedObject.kind=GPUReservation" {
			n++
		}
	}
	return n
}

// apiCalls returns the fake's list and get calls so far.
func (k *fakeKube) apiCalls() (lists, gets int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.listOpts), k.gets
}

func TestAdminPageLoadBounded(t *testing.T) {
	for _, tc := range []struct {
		name                string
		namespaces, perNS   int
		events              int
		wantRows, wantTotal int
	}{
		{name: "no assignments"},
		{name: "many", namespaces: 100, perNS: 20, events: 5000, wantRows: adminTableCap, wantTotal: 2000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newAdminServer(t)
			now := s.clk.Now()
			// Realistic names: namespace/name of 42 characters.
			nsName := func(i int) string { return fmt.Sprintf("load-research-team-%03d", i) }
			gaName := func(j int) string { return fmt.Sprintf("training-job-a100-%02d", j) }
			s.kube.mu.Lock()
			for i := range tc.namespaces {
				ns := nsName(i)
				s.kube.namespaces[ns] = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: teamed(ns)}}
			}
			for i := range tc.events {
				s.kube.events = append(s.kube.events, assignmentEvent(nsName(i%max(tc.namespaces, 1)), gaName(i%20),
					fmt.Sprintf("Reason%04d", i), strings.Repeat("m", 200), now.Add(-time.Duration(i)*time.Second)))
			}
			s.kube.mu.Unlock()
			for i := range tc.namespaces {
				for j := range tc.perNS {
					s.kube.put(reservedAssignment(nsName(i), gaName(j), now.Add(-time.Hour), now.Add(5*time.Hour)))
				}
			}

			lists0, gets0 := s.kube.apiCalls()
			start := time.Now()
			rec := s.do("GET", "/admin", "root")
			took := time.Since(start)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /admin: %d %s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			t.Logf("%s: %d bytes in %v", tc.name, len(body), took)
			if took > adminPageTimeBound {
				t.Errorf("GET /admin took %v, above %v", took, adminPageTimeBound)
			}
			// The empty page from a server of its own: this one's history is
			// cached once read.
			empty := len(newAdminServer(t).do("GET", "/admin", "root").Body.String())
			if grown := len(body) - empty; grown > adminPageSizeBound {
				t.Errorf("GET /admin is %d bytes, %d above the empty page's %d: above %d", len(body), grown, empty, adminPageSizeBound)
			}
			if !strings.HasSuffix(strings.TrimSpace(body), "</html>") {
				t.Error("the page is not complete")
			}
			// The API calls do not grow with the rows: the assignments, the
			// namespaces (one list), the policy parameters, the history (of
			// each kind, assignments, pools, teams, the install object, at
			// most 500 events, ten a list: the fake gives every kind them
			// all); the CSRF and admin checks are not kube calls.
			historyLists := max(min(tc.events, maxHistoryEvents)/eventPageHeld, 1)
			lists1, gets1 := s.kube.apiCalls()
			if lists, gets := lists1-lists0, gets1-gets0; lists > 2+4*historyLists || gets > namespaceGetMax+1 {
				t.Errorf("GET /admin made %d lists and %d gets", lists, gets)
			}
			if rows := strings.Count(body, `<th scope="row">`); rows != tc.wantRows {
				t.Errorf("table rows %d, want %d", rows, tc.wantRows)
			}
			wantShowing := fmt.Sprintf("Showing %d of %d", tc.wantRows, tc.wantTotal)
			if !strings.Contains(body, wantShowing) {
				t.Errorf("the page lacks %q", wantShowing)
			}
			capped := strings.Contains(body, fmt.Sprintf("First %d reservations", adminTableCap))
			if capped != (tc.wantTotal > adminTableCap) {
				t.Errorf("table cap notice shown=%v, want %v", capped, tc.wantTotal > adminTableCap)
			}
			if tc.events == 0 {
				if !strings.Contains(body, "No event (events are kept") || !strings.Contains(body, "No reservations yet") {
					t.Error("the empty page lacks its empty rows")
				}
			} else {
				if n := strings.Count(body, "<td>load-"); n != historySize {
					t.Errorf("history rows %d, want %d", n, historySize)
				}
				if !strings.Contains(body, "Some events may be missing. Read limit / 500 per kind") {
					t.Error("a capped history is not reported")
				}
				// The rows of the history are the newest of the page read.
				if !strings.Contains(body, ">Reason0000<") || strings.Contains(body, ">Reason0050<") {
					t.Error("the history is not the newest events")
				}
			}
			if n := s.kube.eventLists(); n != historyLists {
				t.Errorf("the history took %d list calls, want %d", n, historyLists)
			}
			for _, o := range s.kube.listOpts {
				if o.FieldSelector != nil && o.Limit != eventPageHeld {
					t.Errorf("events listed with limit %d, want %d", o.Limit, eventPageHeld)
				}
			}
		})
	}
}

func TestAdminPageFiltersPastTheCap(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	for i := range adminTableCap + 10 {
		s.kube.put(reservedAssignment("team-a", fmt.Sprintf("gpu-%03d", i), now.Add(-time.Hour), now.Add(5*time.Hour)))
	}
	s.kube.put(reservedAssignment("team-c", "last", now.Add(-time.Hour), now.Add(5*time.Hour)))
	body := s.do("GET", "/admin", "root").Body.String()
	if !strings.Contains(body, fmt.Sprintf("Showing %d of %d", adminTableCap, adminTableCap+11)) || strings.Contains(body, "team-c/last") {
		t.Errorf("capped table:\n%s", body)
	}
	// A filter reaches the rows the cap left out, and says what it counts.
	body = s.do("GET", "/admin?namespace=team-c", "root").Body.String()
	if !strings.Contains(body, `>team-c/last</a></th>`) ||
		!strings.Contains(body, fmt.Sprintf("Showing 1 of 1 matching the filters (%d in all)", adminTableCap+11)) ||
		strings.Contains(body, fmt.Sprintf("First %d reservations", adminTableCap)) {
		t.Errorf("filtered table:\n%s", body)
	}
}

func TestAdminHistoryCached(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.events = append(s.kube.events, assignmentEvent("team-a", "x", "First", "m", now))
	if !strings.Contains(s.do("GET", "/admin", "root").Body.String(), ">First<") {
		t.Fatal("the history lacks the event")
	}
	s.kube.mu.Lock()
	// Pools, teams and the install object: where no team writes events, so
	// that none uses up their share.
	if n := s.kube.listKinds["*v1.EventList/default"]; n != 3 {
		t.Errorf("%d lists of events in the default namespace, want 3", n)
	}
	s.kube.events = append(s.kube.events, assignmentEvent("team-a", "x", "Second", "m", now.Add(time.Second)))
	s.kube.mu.Unlock()
	// Within the cache's life: no new list call, the same history.
	s.clk.Advance(historyCacheTTL - time.Second)
	if body := s.do("GET", "/admin", "root").Body.String(); strings.Contains(body, ">Second<") || s.kube.eventLists() != 1 {
		t.Errorf("the history was read again within %v (%d lists)", historyCacheTTL, s.kube.eventLists())
	}
	// A non-administrator gets 404 and nothing of the cached history.
	rec := s.do("GET", "/admin", "alice")
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "First") {
		t.Errorf("GET /admin as alice: %d\n%s", rec.Code, rec.Body.String())
	}
	// Aged out: read again.
	s.clk.Advance(time.Second)
	if body := s.do("GET", "/admin", "root").Body.String(); !strings.Contains(body, ">Second<") || s.kube.eventLists() != 2 {
		t.Errorf("the history was not read again after %v (%d lists)", historyCacheTTL, s.kube.eventLists())
	}
	// An event the portal records drops the cache at once.
	if err := s.srv.recordEvent(context.Background(), &corev1.ObjectReference{Kind: kindGPUReservation, Namespace: "team-a", Name: "x"}, "R", "m"); err != nil {
		t.Fatal(err)
	}
	s.do("GET", "/admin", "root")
	if n := s.kube.eventLists(); n != 3 {
		t.Errorf("after an event the portal recorded, %d lists, want 3", n)
	}
}

func TestFavicon(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, method := range []string{"GET", "HEAD"} {
		rec := s.do(method, "/favicon.ico", "")
		if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 || rec.Header().Get("Cache-Control") != faviconMaxAge {
			t.Errorf("%s /favicon.ico: %d %q %q", method, rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
		}
		if rec.Header().Get("Content-Security-Policy") == "" {
			t.Errorf("%s /favicon.ico lacks the security headers", method)
		}
	}
	if rec := s.do("POST", "/favicon.ico", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /favicon.ico: %d", rec.Code)
	}
	// The brand's icon (decision 39): the full name as shapes, about 15 KB.
	rec := s.do("GET", "/static/favicon.svg", "")
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "image/svg+xml") || rec.Body.Len() > 16<<10 {
		t.Errorf("GET /static/favicon.svg: %d %q %d bytes", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	if body := s.do("GET", "/inventory", "alice").Body.String(); !strings.Contains(body, `<link rel="icon" href="/static/favicon.svg" type="image/svg+xml">`) {
		t.Error("the pages do not name their icon")
	}
	if got := s.srv.routeName("/favicon.ico"); got != routeFavicon {
		t.Errorf("route label %q", got)
	}
}
