//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// poolVersions are the versions the simulated driver's ConfigMaps set
// (patch 0005), as the driver publishes them: semantic versions.
var poolVersions = []struct{ pool, driver, cuda string }{
	{"gpu-a.example.com", "580.65.6", "13.0.0"},
	{secondPool, "580.65.6", "13.0.0"},
	{thirdPool, "570.172.8", "12.8.0"},
}

// TestPoolVersionsFromDriver: each GPUPool's status carries the driver and
// CUDA versions the simulated driver publishes, the inventory API gives them
// per pool, and the Inventory page shows them in one line under each pool.
func TestPoolVersionsFromDriver(t *testing.T) {
	requireAssignmentAPI(t)
	for _, want := range poolVersions {
		poll(t, 2*time.Minute, "GPUPool "+want.pool+" carries the versions", func(ctx context.Context) (bool, string) {
			var gp v1alpha1.GPUPool
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: want.pool}, &gp); err != nil {
				return false, err.Error()
			}
			return gp.Status.DriverVersion == want.driver && gp.Status.CUDAVersion == want.cuda,
				fmt.Sprintf("driverVersion %q, cudaVersion %q", gp.Status.DriverVersion, gp.Status.CUDAVersion)
		})
	}

	host := portalHost(t)
	oauth := discoverOAuth(t)
	session := portalLogin(t, host, ingressTransport(t, host, oauth), oauth, testUser, userPassword(t))
	poll(t, 2*time.Minute, "the inventory API and page carry the versions", func(context.Context) (bool, string) {
		var api struct {
			Pools []struct {
				Name          string `json:"name"`
				DriverVersion string `json:"driverVersion"`
				CUDAVersion   string `json:"cudaVersion"`
			} `json:"pools"`
		}
		if err := portalJSON(session, host, "/api/v1/inventory", nil, &api); err != nil {
			return false, err.Error()
		}
		code, _, body, err := portalDo(session, http.MethodGet, host, "/inventory", nil)
		if err != nil || code != http.StatusOK {
			return false, fmt.Sprintf("GET /inventory: %d, %v", code, err)
		}
		// The page shows no DeviceClass to a user (decision 92): its pool
		// sections are matched by position, the page and the API listing the
		// pools in the same order, one section each.
		sections := strings.Split(string(body), `<section class="card">`)
		if len(sections) != len(api.Pools)+1 {
			return false, fmt.Sprintf("the inventory page has %d pool sections, the API %d pools", len(sections)-1, len(api.Pools))
		}
		for _, want := range poolVersions {
			at := -1
			for i, p := range api.Pools {
				if p.Name == want.pool && p.DriverVersion == want.driver && p.CUDAVersion == want.cuda {
					at = i
				}
			}
			if at < 0 {
				return false, fmt.Sprintf("API pool %s: %+v", want.pool, api.Pools)
			}
			line := fmt.Sprintf(`<p class="muted">Driver %s, CUDA %s</p>`, want.driver, want.cuda)
			if !strings.Contains(sections[at+1], line) {
				return false, "the inventory page lacks " + line + " for " + want.pool
			}
		}
		return true, ""
	})
}
