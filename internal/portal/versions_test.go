package portal

import (
	"encoding/json"
	"html"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/utils/ptr"
)

// setVersions gives every device of the driver the two version attributes
// (an empty value leaves one out); devices for which only is false keep
// theirs.
func setVersions(r *invReader, driver, driverVersion, cudaVersion string, only func(name string) bool) {
	for i := range r.slices {
		if r.slices[i].Spec.Driver != driver {
			continue
		}
		for j := range r.slices[i].Spec.Devices {
			d := &r.slices[i].Spec.Devices[j]
			if only != nil && !only(d.Name) {
				continue
			}
			if driverVersion != "" {
				d.Attributes["driverVersion"] = resourcev1.DeviceAttribute{VersionValue: ptr.To(driverVersion)}
			}
			if cudaVersion != "" {
				d.Attributes["cudaDriverVersion"] = resourcev1.DeviceAttribute{VersionValue: ptr.To(cudaVersion)}
			}
		}
	}
}

// TestInventoryVersions: the API JSON carries each pool's versions, and the
// Inventory and Admin Pools pages show one line per pool.
func TestInventoryVersions(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	setVersions(s.invr, driverA, "580.65.6", "13.0.0", nil)

	rec := s.do("GET", "/api/v1/inventory", "alice")
	if rec.Code != 200 {
		t.Fatalf("code = %d", rec.Code)
	}
	var raw struct {
		Pools []map[string]any `json:"pools"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	seen := map[any]bool{}
	for _, p := range raw.Pools {
		seen[p["name"]] = true
		switch p["name"] {
		case "pool-a":
			if p["driverVersion"] != "580.65.6" || p["cudaVersion"] != "13.0.0" {
				t.Errorf("pool-a JSON = %v", p)
			}
		case "pool-b":
			if _, ok := p["driverVersion"]; ok {
				t.Errorf("pool-b JSON carries a driver version: %v", p)
			}
		}
	}
	if !seen["pool-a"] || !seen["pool-b"] {
		t.Errorf("the API lists pools %v, want pool-a and pool-b", seen)
	}

	for _, page := range []struct{ path, user string }{{"/inventory", "alice"}, {"/admin/pools", "root"}} {
		body := html.UnescapeString(s.do("GET", page.path, page.user).Body.String())
		if !strings.Contains(body, "Driver 580.65.6, CUDA 13.0.0") {
			t.Errorf("%s: no versions line for pool-a", page.path)
		}
		if !strings.Contains(body, "Driver and CUDA versions not published") {
			t.Errorf("%s: no not-published line for pool-b", page.path)
		}
	}
}

func TestInventoryVersionsMixed(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	setVersions(s.invr, driverA, "580.65.6", "13.0.0", nil)
	setVersions(s.invr, driverA, "570.172.8", "", func(name string) bool { return strings.HasPrefix(name, "card-1-") })
	body := html.UnescapeString(s.do("GET", "/inventory", "alice").Body.String())
	if !strings.Contains(body, "Driver mixed: 570.172.8 / 580.65.6, CUDA 13.0.0") {
		t.Errorf("no mixed versions line:\n%s", body)
	}
}

func TestVersionsText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, driver, cuda, want string }{
		{name: "both", driver: "580.65.6", cuda: "13.0.0", want: "Driver 580.65.6, CUDA 13.0.0"},
		{name: "neither", want: "Driver and CUDA versions not published"},
		{name: "driver only", driver: "580.65.6", want: "Driver 580.65.6, CUDA not published"},
		{name: "cuda only", cuda: "13.0.0", want: "Driver not published, CUDA 13.0.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := versionsText(tc.driver, tc.cuda); got != tc.want {
				t.Errorf("versionsText(%q, %q) = %q, want %q", tc.driver, tc.cuda, got, tc.want)
			}
		})
	}
}
