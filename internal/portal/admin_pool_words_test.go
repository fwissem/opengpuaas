package portal

import (
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"github.com/fwissem/opengpuaas/internal/portal/ui"
)

// TestOldPoolWordsAreGone: with the operator the portal creates and deletes
// pools. Neither its pages nor the guide, which both kinds of install show, say
// the opposite.
func TestOldPoolWordsAreGone(t *testing.T) {
	t.Parallel()
	old := []string{
		"never creates or deletes one",
		"The portal creates no DeviceClass",
		"A pool is a DeviceClass that selects",
		"A pool is a `DeviceClass` that selects",
		"a cluster administrator adds the pool",
	}
	s := newPoolSite(t)
	texts := map[string]string{}
	for _, path := range []string{routeAdminPools, routeAdminNewPool, "/admin/settings"} {
		rec := s.do("GET", path, "root")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", path, rec.Code)
		}
		texts[path] = textOf(rec.Body.String())
	}
	guide, err := fs.ReadFile(ui.Docs(), "admin-guide.md")
	if err != nil {
		t.Fatal(err)
	}
	texts["the guide"] = string(guide)
	for where, text := range texts {
		for _, words := range old {
			if strings.Contains(text, words) {
				t.Errorf("%s says %q", where, words)
			}
		}
	}
	for _, words := range []string{"**Create a pool**", "**Open the pool**", "**Close the pool**", "**Delete the pool**", "**From now**", "Change not confirmed", "stays closed"} {
		if !strings.Contains(string(guide), words) {
			t.Errorf("the guide lacks %q", words)
		}
	}
}
