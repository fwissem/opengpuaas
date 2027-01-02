//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestReadableNamesShownRawReachable reserves a slice of the first pool and reads
// the names three ways: the portal's pages name the pool and the device the
// way people say them (model and card memory, card number, size), keep the
// raw device and card uuid in the page and the DeviceClass in the inventory
// API only (F15 c); `oc get gpur` prints the readable device in its GPU column
// and the raw one in the wide Device column; a display name on the GPUPool
// replaces the computed name on the pages. The cleanup restores the spec.
func TestReadableNamesShownRawReachable(t *testing.T) {
	requireAssignmentAPI(t)
	pool := card.first
	poolA := pool.name
	slice := gbLabel(pool.slice)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)

	mine := newTestNamespace(t, "e2e-readable")
	labelTeam(t, mine)
	grantEdit(t, mine)

	ga := newAssignment(mine, "e2e-readable")
	ga.Spec.Pool = poolA
	createAssignment(t, ga)
	ga = waitReserved(t, ga)
	device, card := ga.Status.Device, ga.Status.Card
	if device == "" || card == "" {
		t.Fatalf("reserved without a device or card: device %q, card %q", device, card)
	}
	session := portalLogin(t, host, tr, oauth, testUser, password)

	get := func(path string) (int, string) {
		code, _, body, err := portalDo(session, http.MethodGet, host, path, nil)
		if err != nil {
			return 0, err.Error()
		}
		return code, string(body)
	}
	// waitPage polls the page until it has every text and none of the others
	// (the access reviews, the namespace list and the inventory are cached
	// for a few seconds).
	waitPage := func(path, what string, wants ...string) string {
		var body string
		poll(t, 2*time.Minute, what, func(context.Context) (bool, string) {
			code, b := get(path)
			body = b
			if code != http.StatusOK {
				return false, fmt.Sprintf("status %d", code)
			}
			for _, w := range wants {
				if !strings.Contains(b, w) {
					return false, "lacks " + w
				}
			}
			return true, ""
		})
		return body
	}

	// The inventory: the readable pool name and card numbers, the card uuid
	// in the page, never the DeviceClass (F15 c: a user reads no class
	// name), the API keeping name and the card attribute and adding
	// readableName and number.
	// The page says the size once (decision 37): "SIM-A 80 GB", a no-break
	// space before GB (pageTitle); the API keeps the computed name.
	inv := waitPage("/inventory", "the inventory page names pool "+poolA, pool.pageTitle(), "<strong>Card 1</strong>")
	// F9 wording F19, F15 c: the raw names are an administrator's.
	if strings.Contains(inv, card) {
		t.Errorf("a user's inventory page shows the raw name %s", card)
	}
	if strings.Contains(textOfHTML(inv), poolA) {
		t.Errorf("the inventory page shows the DeviceClass %s", poolA)
	}
	// The reserved slice is in its own card's slice bar as a block of its size in
	// use (named by the reader's team, or "in use"), never with the
	// reservation's name. The card's number is the one the API gives its
	// attribute, in the pool's section.
	inUse := regexp.MustCompile(`<li class="seg seg-used seg-\d[^"]*" title="[^"]*"><strong>` + regexp.QuoteMeta(noBreak(slice)) + `</strong>, [^<]+</li>`)
	poll(t, 2*time.Minute, "the bar of card "+card+" shows the slice in use", func(context.Context) (bool, string) {
		var numbers struct {
			Pools []struct {
				Name  string `json:"name"`
				Cards []struct {
					Attribute string `json:"attribute"`
					Number    int    `json:"number"`
				} `json:"cards"`
			} `json:"pools"`
		}
		if err := portalJSON(session, host, "/api/v1/inventory", nil, &numbers); err != nil {
			return false, err.Error()
		}
		n := 0
		for _, p := range numbers.Pools {
			for _, c := range p.Cards {
				if p.Name == poolA && c.Attribute == card {
					n = c.Number
				}
			}
		}
		if n == 0 {
			return false, "no number for card " + card
		}
		code, b := get("/inventory")
		inv = b
		_, section, _ := strings.Cut(b, `id="pool-`+poolA+`"`)
		section, _, _ = strings.Cut(section, "</section>")
		_, bar, _ := strings.Cut(section, fmt.Sprintf(`<ul class="slicebar" aria-label="Card %d,`, n))
		bar, _, _ = strings.Cut(bar, "</ul>")
		return code == http.StatusOK && inUse.MatchString(bar), fmt.Sprintf("status %d, bar of card %d:\n%s", code, n, bar)
	})
	if strings.Contains(inv, mine+"/"+ga.Name) {
		t.Errorf("the inventory page names the holder %s/%s", mine, ga.Name)
	}
	var api struct {
		Pools []struct {
			Name         string `json:"name"`
			ReadableName string `json:"readableName"`
			Cards        []struct {
				Attribute string `json:"attribute"`
				Number    int    `json:"number"`
			} `json:"cards"`
		} `json:"pools"`
	}
	if err := portalJSON(session, host, "/api/v1/inventory", nil, &api); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range api.Pools {
		if p.Name != poolA {
			continue
		}
		found = true
		cardSeen := false
		for _, c := range p.Cards {
			cardSeen = cardSeen || c.Attribute == card
			if c.Number < 1 {
				t.Errorf("card %q has number %d", c.Attribute, c.Number)
			}
		}
		if p.ReadableName != pool.title() || !cardSeen {
			t.Errorf("pool %s in the API: readableName %q, card %s seen %v", poolA, p.ReadableName, card, cardSeen)
		}
		if len(p.Cards) > 1 && !strings.Contains(inv, "<strong>Card 2</strong>") {
			t.Errorf("the pool has %d cards and the page shows no Card 2", len(p.Cards))
		}
	}
	if !found {
		t.Fatalf("the inventory API lists no pool %s", poolA)
	}

	// My reservations: the readable device; the raw names in the details.
	named := regexp.MustCompile(regexp.QuoteMeta(pool.model) + ` #(\d+), ` + regexp.QuoteMeta(slice) + ` slice`)
	var n string
	nsPage := waitPage("/namespaces", "My reservations names the device of "+ga.Name, pool.model+" #")
	if m := named.FindStringSubmatch(nsPage); m != nil {
		n = m[1]
	} else {
		t.Fatalf("My reservations has no \"%s #n, %s slice\"", pool.model, slice)
	}
	for _, raw := range []string{device, card} {
		if !strings.Contains(nsPage, "<code>"+raw+"</code>") {
			t.Errorf("My reservations lacks the raw name %s in its details", raw)
		}
	}
	if strings.Contains(textOfHTML(nsPage), poolA) {
		t.Errorf("My reservations shows the DeviceClass %s", poolA)
	}

	// oc get gpur: GPU by default, Device with -o wide.
	poll(t, time.Minute, "oc get gpur prints the GPU and Device columns", func(ctx context.Context) (bool, string) {
		rows, priority, err := tableRows(ctx, "/apis/opengpuaas.io/v1alpha1/namespaces/"+url.PathEscape(mine)+"/gpureservations")
		if err != nil {
			return false, err.Error()
		}
		row, ok := rows[ga.Name]
		if !ok {
			return false, fmt.Sprint("no row in ", rows)
		}
		gpu, _ := row["GPU"].(string)
		switch {
		case !named.MatchString(gpu):
			return false, fmt.Sprintf("GPU column %q", gpu)
		case priority["GPU"] != 0:
			return false, "the GPU column has priority " + strconv.Itoa(int(priority["GPU"]))
		case row["Device"] != device || priority["Device"] != 1:
			return false, fmt.Sprintf("Device column %v, priority %d", row["Device"], priority["Device"])
		}
		return true, fmt.Sprint(row)
	})

	// A display name replaces the computed name on the pages, in the pool
	// title and in the device name, once the inventory cache has turned over.
	setPoolSpec(t, poolA, map[string]any{"displayName": "Sim A"})
	waitPage("/inventory", "the inventory page shows the display name", "Sim A")
	waitPage("/namespaces", "My reservations shows the display name in the device name", "Sim A #"+n+", "+slice+" slice")
	var gpuPoolStatus v1alpha1.GPUPool
	poll(t, time.Minute, "status.readableName follows the display name", func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: poolA}, &gpuPoolStatus); err != nil {
			return false, err.Error()
		}
		return gpuPoolStatus.Status.ReadableName == "Sim A", gpuPoolStatus.Status.ReadableName
	})
}
