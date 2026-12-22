package portal

import (
	"bytes"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/fwissem/opengpuaas/internal/portal/ui"
)

func TestGuideTopics(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, tc := range []struct {
		root, user string
		slugs      []string
	}{
		{"/help", "alice", strings.Fields("getting-started reserve-a-gpu use-it-in-your-pod extend-or-renew release waiting-list quotas-and-costs idle-release faq-and-troubleshooting")},
		{"/admin/guide", "root", strings.Fields("pools-and-sizes teams settings health-and-cards observe operations backup-and-restore reference")},
	} {
		folder := "user"
		if tc.user == "root" {
			folder = "admin"
		}
		for _, dir := range []fs.FS{os.DirFS("../../docs"), ui.Docs()} {
			files, err := fs.Glob(dir, folder+"/*.md")
			if err != nil || len(files) != len(tc.slugs) {
				t.Fatalf("unexpected topic inventory for %s: %v", folder, err)
			}
		}
		full := s.do("GET", tc.root, tc.user).Body.String()
		for i, slug := range tc.slugs {
			name := folder + "/" + slug + ".md"
			want, err := os.ReadFile("../../docs/" + name)
			if err != nil {
				t.Fatal(err)
			}
			got, err := fs.ReadFile(ui.Docs(), name)
			if err != nil || !bytes.Equal(want, got) {
				t.Errorf("stale embedded %s", name)
			}
			path := tc.root + "/" + slug
			rec := s.do("GET", path, tc.user)
			html := rec.Body.String()
			if !strings.Contains(html, `href="`+path+`" aria-current="location"`) || strings.Count(html, `aria-current="location"`) != 1 {
				t.Errorf("wrong topic highlighted on %s", path)
			}
			if rec.Code != 200 || !strings.Contains(full, `href="`+path+`"`) || strings.Count(html, "<h1>") != 1 || strings.Contains(html, "<!-- part") {
				t.Errorf("broken guide topic %s", path)
			}
			if strings.Contains(html, `rel="prev"`) != (i > 0) || strings.Contains(html, `rel="next"`) != (i+1 < len(tc.slugs)) {
				t.Errorf("wrong neighbors on %s", path)
			}
			if tc.user == "root" && s.do("GET", path, "alice").Code != 404 {
				t.Errorf("admin topic exposed: %s", path)
			}
		}
		if s.do("GET", tc.root+"/unknown", tc.user).Code != 404 {
			t.Error("unknown topic accepted")
		}
	}
}
