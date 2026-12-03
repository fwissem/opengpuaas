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

// TestReadableNamesShownRawReachable reserves a 20Gi slice of gpu-a and reads
// the names three ways: the portal's pages name the pool and the device the
// way people say them (model and card memory, card number, size), and keep
// the raw names (DeviceClass, device, card uuid) in the page and in the
// inventory API; `oc get gpur` prints the readable device in its GPU column
// and the raw one in the wide Device column; a display name on the GPUPool
// replaces the computed name on the pages. The cleanup restores the spec.
func TestReadableNamesShownRawReachable(t *testing.T) {
	requireAssignmentAPI(t)
	const poolA = "gpu-a.example.com"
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

	// The inventory: the readable pool name and card numbers, the raw pool
	// name and card uuid in the page, the API keeping name and the card
	// attribute and adding readableName and number.
	inv := waitPage("/inventory", "the inventory page names pool "+poolA, "SIM-A-80GB 80 GB", "Card #1")
	for _, raw := range []string{poolA, card} {
		if !strings.Contains(inv, raw) {
			t.Errorf("the inventory page lost the raw name %s", raw)
		}
	}
	// The reserved slice is in its own card's slice bar as "20Gi in use"
	// (the card's rows: from its identity to the end of its tbody), never
	// with who holds it.
	inUse := regexp.MustCompile(`<ul class="slicebar" aria-label="[^"]*">.*<li class="seg seg-used seg-\d"><strong>20Gi</strong> in use</li>`)
	poll(t, 2*time.Minute, "the bar of card "+card+" shows the slice in use", func(context.Context) (bool, string) {
		code, b := get("/inventory")
		inv = b
		_, rows, _ := strings.Cut(b, "<code>"+card+"</code>")
		rows, _, _ = strings.Cut(rows, "</tbody>")
		return code == http.StatusOK && inUse.MatchString(rows), fmt.Sprintf("status %d, rows of the card:\n%s", code, rows)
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
		if p.ReadableName != "SIM-A-80GB 80 GB" || !cardSeen {
			t.Errorf("pool %s in the API: readableName %q, card %s seen %v", poolA, p.ReadableName, card, cardSeen)
		}
		if len(p.Cards) > 1 && !strings.Contains(inv, "Card #2") {
			t.Errorf("the pool has %d cards and the page shows no Card #2", len(p.Cards))
		}
	}
	if !found {
		t.Fatalf("the inventory API lists no pool %s", poolA)
	}

	// My namespaces: the readable device; the raw names in the details.
	named := regexp.MustCompile(`SIM-A-80GB #(\d+), 20 GB slice`)
	var n string
	nsPage := waitPage("/namespaces", "My namespaces names the device of "+ga.Name, "SIM-A-80GB #")
	if m := named.FindStringSubmatch(nsPage); m != nil {
		n = m[1]
	} else {
		t.Fatalf("My namespaces has no \"SIM-A-80GB #n, 20 GB slice\"")
	}
	for _, raw := range []string{poolA, device, card} {
		if !strings.Contains(nsPage, "<code>"+raw+"</code>") {
			t.Errorf("My namespaces lacks the raw name %s in its details", raw)
		}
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
	waitPage("/inventory", "the inventory page shows the display name", "Sim A", poolA)
	waitPage("/namespaces", "My namespaces shows the display name in the device name", "Sim A #"+n+", 20 GB slice")
	var gpuPoolStatus v1alpha1.GPUPool
	poll(t, time.Minute, "status.readableName follows the display name", func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: poolA}, &gpuPoolStatus); err != nil {
			return false, err.Error()
		}
		return gpuPoolStatus.Status.ReadableName == "Sim A", gpuPoolStatus.Status.ReadableName
	})
}
