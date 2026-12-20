//go:build e2e && !dynamic

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The waiting list when a pool is full (Part B), on the simulated driver in
// static mode (decision 27), where the second pool's two 40Gi devices are
// independent of its 80Gi one. The metric is read with controllerScraper,
// which this tag set has.

// waitingChip is the status chip of a waiting reservation on the Admin view.
var waitingChip = regexp.MustCompile(`<td class="status-cell"><span class="status [^"]*"><span class="label[^"]*">Waiting</span>`)

// waitPlace waits until the reservation is at position of length in its
// waiting list.
func waitPlace(t *testing.T, ga *v1alpha1.GPUReservation, position, length int32) {
	t.Helper()
	waitForAssignment(t, ga, 2*time.Minute, fmt.Sprintf("position %d in the waiting list", position),
		func(g *v1alpha1.GPUReservation) bool {
			w := g.Status.Waiting
			return g.Status.Phase == v1alpha1.PhasePending && w != nil && w.Position == position && w.Length == length
		})
}

// TestPortalWaitingList: with the second pool's two 40Gi devices taken, a
// user joins its 40Gi waiting list twice through Assign; My reservations and
// the API show positions 1 and 2, the administrator sees Waiting on Admin >
// Reservations, and the gauge counts two. Releasing a filler reserves the
// first waiter, not the second, which moves to position 1.
func TestPortalWaitingList(t *testing.T) {
	s := newLevelsSession(t, "e2e-portal-waitlist")
	waitPoolBFree(t)
	var fillers []*v1alpha1.GPUReservation
	for _, name := range []string{"e2e-wl-fill-a", "e2e-wl-fill-b"} {
		ga := poolBAssignment(s.mine, name, "40Gi")
		createAssignment(t, ga)
		waitReserved(t, ga)
		fillers = append(fillers, ga)
	}

	path := "/assign?namespace=" + url.QueryEscape(s.mine) + "&pool=" + url.QueryEscape(secondPool)
	var waiters []*v1alpha1.GPUReservation
	for i, name := range []string{"e2e-wl-1", "e2e-wl-2"} {
		// The page says sizes in GB (decision 37); textOfHTML reads its
		// no-break space as a space. Who waits ahead, in the words of
		// decision 42: nobody, then one. The one list names the pool of the
		// note (F9 PR 3): "40 GB on <its title>: all in use. ...".
		tail := ": all in use. Nobody is waiting: a request would be first in the waiting list (best effort); your reservation's time runs while it waits."
		if i > 0 {
			tail = fmt.Sprintf(": all in use. %d waiting ahead of you: a request joins the waiting list (best effort); your reservation's time runs while it waits.", i)
		}
		want := regexp.MustCompile(`40 GB on [^:]+` + regexp.QuoteMeta(tail))
		body := s.page(t, path, "Assign offers to join the 40Gi waiting list", func(b string) bool {
			return want.MatchString(textOfHTML(b))
		})
		form := pageForm(t, body, "/assign")
		form.fields.Set("pick", secondPool+"/40Gi")
		form.fields.Set("days", "1")
		form.fields.Set("name", name)
		if code, _, resp, err := portalPost(s.c, s.host, "/assign", form.fields); err != nil || code != http.StatusSeeOther {
			t.Fatalf("POST /assign on the full 40Gi: %d (%v); body %.500s", code, err, textOfHTML(resp))
		}
		ga := poolBAssignment(s.mine, name, "40Gi")
		waitPlace(t, ga, int32(i+1), int32(i+1)) //nolint:gosec // G115: i is 0 or 1
		waiters = append(waiters, ga)
	}
	// A join does not requeue the first: its length follows at its next look.
	waitPlace(t, waiters[0], 1, 2)
	assertNoClaim(t, waiters[0])
	assertNoClaim(t, waiters[1])

	s.page(t, "/namespaces", "My reservations shows both places", func(b string) bool {
		text := textOfHTML(s.card(b))
		// The status sentence of decision 42, once per reservation.
		return strings.Contains(text, "slice; your reservation waits for one: position 1 in the waiting list (best effort); its time runs while it waits.") &&
			strings.Contains(text, "position 2 in the waiting list (best effort); its time runs while it waits.")
	})
	code, _, raw, err := portalDo(s.c, http.MethodGet, s.host, "/api/v1/namespaces/"+s.mine+"/assignments", nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET the API: %d (%v)", code, err)
	}
	var api struct {
		Assignments []struct {
			Name    string `json:"name"`
			Waiting *struct {
				Position int32 `json:"position"`
				Length   int32 `json:"length"`
			} `json:"waiting"`
		} `json:"assignments"`
	}
	if err := json.Unmarshal(raw, &api); err != nil {
		t.Fatalf("API JSON: %v", err)
	}
	places := map[string]string{}
	for _, a := range api.Assignments {
		if a.Waiting != nil {
			places[a.Name] = fmt.Sprintf("%d/%d", a.Waiting.Position, a.Waiting.Length)
		}
	}
	if places["e2e-wl-1"] != "1/2" || places["e2e-wl-2"] != "2/2" || len(places) != 2 {
		t.Errorf("API places %v, want e2e-wl-1 1/2 and e2e-wl-2 2/2", places)
	}

	host, oauth := portalHost(t), discoverOAuth(t)
	bindPortalAdmin(t)
	admin := portalLogin(t, host, ingressTransport(t, host, oauth), oauth, adminTestUser, userPassword(t))
	poll(t, 2*time.Minute, "Admin > Reservations shows Waiting", func(context.Context) (bool, string) {
		code, _, b, err := portalDo(admin, http.MethodGet, host, "/admin?namespace="+url.QueryEscape(s.mine), nil)
		if err != nil || code != http.StatusOK {
			return false, fmt.Sprintf("%d %v", code, err)
		}
		text := textOfHTML(string(b))
		// Decision 42: Waiting is the status chip (never a second, orange
		// one); the panel says the place.
		return waitingChip.MatchString(string(b)) &&
			strings.Contains(text, "Position 2 in the waiting list of its pool and size (best effort)."), text
	})

	scrape := controllerScraper(t, s.mine)
	series := map[string]string{"pool": secondPool, "size": "40Gi"}
	waitMetric(t, scrape, "opengpuaas_waiting_list_length", series, 2)

	deleteAssignment(t, fillers[0])
	waitReserved(t, waiters[0])
	waitPlace(t, waiters[1], 1, 1)
	assertNoClaim(t, waiters[1])
	waitMetric(t, scrape, "opengpuaas_waiting_list_length", series, 1)
}
