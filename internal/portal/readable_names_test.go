package portal

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Readable names: the pages and the inventory API name pools and devices as
// the Catalog does, and keep the raw names reachable (a details element on a
// page; name, and the card attribute, in the API).

func containsAll(t *testing.T, what, body string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Errorf("%s lacks %q", what, want)
		}
	}
}

func TestInventoryViewReadableNames(t *testing.T) {
	t.Parallel()
	r := newInvReader()
	inv, _ := newInventory(t, r)
	v, err := inv.View(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	a := poolNamed(t, v, "pool-a")
	if a.ReadableName != "SIM-A-80GB 80 GB" || a.Name != "pool-a" {
		t.Errorf("pool-a: readableName %q, name %q", a.ReadableName, a.Name)
	}
	if b := poolNamed(t, v, "pool-b"); b.ReadableName != modelB+" 80 GB" {
		t.Errorf("pool-b readableName %q", b.ReadableName)
	}
	// Both cards sit on node-a, so the attribute orders them.
	if n0, n1 := cardNamed(t, a, "GPU-0").Number, cardNamed(t, a, "GPU-1").Number; n0 != 1 || n1 != 2 {
		t.Errorf("card numbers %d and %d, want 1 and 2", n0, n1)
	}

	// The display name of the GPUPool replaces the computed name.
	r.gpuPools = append(r.gpuPools[:0], gpuPool("pool-a", true, "20Gi", "80Gi"))
	r.gpuPools[0].Spec.DisplayName = "Sim A"
	inv, _ = newInventory(t, r)
	v, err = inv.View(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if got := poolNamed(t, v, "pool-a").ReadableName; got != "Sim A" {
		t.Errorf("with a display name: %q", got)
	}
	// A pool whose class is missing is still named: by its display name or its own.
	delete(r.classes, "pool-b")
	inv, _ = newInventory(t, r)
	if v, err = inv.View(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if b := poolNamed(t, v, "pool-b"); b.Problem == "" || b.ReadableName != "pool-b" {
		t.Errorf("pool with no class: %+v", b)
	}
}

func TestInventoryAPIReadableNames(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	rec := s.do("GET", "/api/v1/inventory", "alice")
	if rec.Code != 200 {
		t.Fatalf("code = %d", rec.Code)
	}
	var v struct {
		Pools []struct {
			Name, ReadableName string
			Cards              []struct {
				Attribute string
				Number    int
			}
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	p := v.Pools[0]
	if p.Name != "pool-a" || p.ReadableName != "SIM-A-80GB 80 GB" || len(p.Cards) != 2 || p.Cards[0].Number != 1 || p.Cards[1].Number != 2 || p.Cards[0].Attribute != "GPU-0" {
		t.Errorf("pool-a in the API: %+v", p)
	}
	containsAll(t, "the API body", rec.Body.String(), `"name":"pool-a"`, `"readableName":"SIM-A-80GB 80 GB"`, `"number":1`)
}

func TestInventoryPageReadableNames(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/inventory", "alice").Body.String()
	containsAll(t, "the inventory page", body,
		// The size said once (decision 37); the API keeps the computed name.
		"<h2>SIM-A 80"+nb+"GB</h2>",
		"<h2>&lt;script&gt;alert(1)&lt;/script&gt; 80"+nb+"GB</h2>",
		"<strong>Card 1</strong>", "<strong>Card 2</strong>",
		// The raw names stay in the page, inside a details element.
		"<summary>Driver and raw names</summary>", "<code>SIM-A-80GB</code>", "<code>pool-a</code>", "<code>pool-b</code>", "<code>GPU-0</code>", "<code>GPU-1</code>",
	)
	if strings.Contains(body, "<h2>pool-a</h2>") {
		t.Error("the raw pool name is still the title")
	}
	// No node name for an ordinary user.
	if strings.Contains(body, "node-a") {
		t.Error("the inventory page names a node")
	}
}

func TestNamespacesPageReadableNames(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	a := reservedAssignment("team-b", "long", now.Add(-time.Hour), now.Add(23*time.Hour))
	a.Status.ResourcePool = "node-a"
	s.kube.put(a)
	body := s.do("GET", "/namespaces", "alice").Body.String()
	containsAll(t, "My namespaces", body,
		"SIM-A-80GB #1, 20 GB slice", "SIM-A 80"+nb+"GB",
		"<details>", "<code>card-0-part-1</code>", "<code>GPU-0</code>", "<code>pool-a</code>",
		"<dt>Model</dt><dd><code>SIM-A-80GB</code></dd>",
	)
	if strings.Contains(body, "node-a") {
		t.Error("My namespaces names the node")
	}
	var v NamespaceView
	rec := s.do("GET", "/api/v1/namespaces/team-b/assignments", "alice")
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || len(v.Assignments) != 1 {
		t.Fatalf("API: %v %s", err, rec.Body.String())
	}
	if got := v.Assignments[0]; got.ReadableDevice != "SIM-A-80GB #1, 20 GB slice" || got.Device != "card-0-part-1" {
		t.Errorf("assignment in the API: readableDevice %q, device %q", got.ReadableDevice, got.Device)
	}
}

// The stored status.readableDevice is shown when the inventory cannot name
// the device (the class is gone), and the raw device when there is neither.
func TestNamespacesPageReadableDeviceFallback(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	a := reservedAssignment("team-b", "long", now.Add(-time.Hour), now.Add(23*time.Hour))
	a.Status.ReadableDevice = "Stored name #7, 20 GB slice"
	a.Status.Device = "gone-device"
	s.kube.put(a)
	body := s.do("GET", "/namespaces", "alice").Body.String()
	containsAll(t, "My namespaces", body, "Stored name #7, 20 GB slice", "<code>gone-device</code>")
	b := reservedAssignment("team-b", "bare", now.Add(-time.Hour), now.Add(23*time.Hour))
	b.Status.Device = "other-gone-device"
	s.kube.put(b)
	containsAll(t, "My namespaces", s.do("GET", "/namespaces", "alice").Body.String(), "<code>other-gone-device</code>", "other-gone-device <span")
}

func TestAdminPagesReadableNames(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	a := reservedAssignment("team-a", "first", now.Add(-time.Hour), now.Add(5*time.Hour))
	a.Status.ResourcePool = "node-a"
	s.kube.put(a)
	body := s.do("GET", "/admin", "root").Body.String()
	containsAll(t, "the Admin page", body, "SIM-A-80GB #1, 20 GB slice", `<tr class="detail" id="detail-team-a/first">`, "<code>card-0-part-1</code>", "<code>GPU-0</code>", "<code>pool-a</code>", "<code>node-a</code>")

	// Fragmentation: the pool title, the card number, the holder's device.
	for _, g := range s.srv.inventory.reader.(*invReader).assignments {
		g.Name = "frag-" + g.Name
		s.kube.put(&g)
	}
	whole := reservedAssignment("team-a", "whole", now.Add(-time.Hour), now.Add(5*time.Hour))
	whole.Spec.Memory, whole.Status.Device, whole.Status.ResourcePool = sliceOf("80Gi"), "card-1-full", "node-a"
	s.kube.put(whole)
	body = s.do("GET", "/admin/pools", "root").Body.String()
	containsAll(t, "the fragmentation page", body, "SIM-A 80"+nb+"GB", "<strong>Card 1</strong>", "<strong>Card 2</strong>", "SIM-A-80GB #1, 20 GB slice", "SIM-A-80GB #2, whole card", "<code>card-0-part-0</code>", "<code>pool-a</code>", "<code>GPU-0</code>")
}

func TestAssignPageReadableNames(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	containsAll(t, "the Assign form", body,
		`id="pool-pool-a" name="pool" value="pool-a" checked>`, `<label for="pool-pool-a">SIM-A 80`+nb+`GB</label>`,
		"<code>pool-a</code>", "Namespace team-b, GPU type SIM-A 80"+nb+"GB.")
}

// One request builds the catalog once: a failing inventory is warned about
// once, however many namespaces the page shows.
func TestNamespacesPageWarnsOnceWithoutInventory(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.srv.inventory.reader.(*invReader).listErr = errTest
	if rec := s.do("GET", "/namespaces", "alice"); rec.Code != 200 {
		t.Fatalf("GET /namespaces: %d", rec.Code)
	}
	if n := strings.Count(s.logs.String(), "inventory unavailable"); n != 1 {
		t.Errorf("%d inventory warnings for one request, want 1\n%s", n, s.logs.String())
	}
}
