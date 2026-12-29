package pools

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const pluginCmd = "scripts/grant-rights.sh --daemonset nvidia-dra/dra-gpu@dra-gpu-uid opengpuaas"

// TestInstallGivesPluginRight: install.sh gives the right to the DaemonSet
// it is told, checked before its first write and given once the product
// runs; told none, it gives none and prints the command.
func TestInstallGivesPluginRight(t *testing.T) {
	t.Setenv("STUB_FAIL", "none")
	t.Setenv("STUB_LIVE", "")
	overlay := exampleOverlay(t)
	const named = "nvidia-dra/dra-gpu@dra-gpu-uid"
	again, _ := nvidiaPlugin(rightTarget, true)
	again.UID = "again"
	for _, tc := range []struct {
		name   string
		args   []string
		spoil  func(*fakeCluster)
		code   int
		rights int
		wants  []string
		writes bool // the overlay was applied
	}{
		{"named", []string{"--plugin-daemonset", named}, nil, 0, 2, []string{"The controller may read the DaemonSet nvidia-dra/dra-gpu", "== 9. Done"}, true},
		{"not named", nil, nil, 0, 0, []string{pluginCmd, "== 9. Done"}, true},
		{"not NVIDIA's", []string{"--plugin-daemonset", "nvidia-dra/other"}, nil, 1, 0, []string{"does not exist", "Nothing was changed"}, false},
		{"made again since the start", []string{"--plugin-daemonset", named}, func(c *fakeCluster) {
			c.Rules = []fakeRule{{On: "get daemonsets.apps", Do: "swap", Object: toObj(t, "DaemonSet", again)}}
		}, 1, 0, []string{"not the one", "Everything else is installed", pluginCmd}, true},
		{"unreadable, not named", nil, func(c *fakeCluster) { c.Dead = true }, 0, 0, []string{"scripts/grant-rights.sh opengpuaas", "== 9. Done"}, true},
		{"print", []string{"--print", "--plugin-daemonset", named}, nil, 0, 0, []string{"grant-rights.sh --daemonset " + named + " opengpuaas", "== 9. Done"}, false},
		{"type check only", []string{"--typecheck-only", "--plugin-daemonset", named}, nil, 2, 0, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := installedCluster(t, false)
			c.others = optionStub
			if tc.spoil != nil {
				tc.spoil(c)
			}
			out, code, writes := c.run(t, "install.sh", append(append([]string{"--no-preflight"}, tc.args...), overlay)...)
			wantRun(t, out, code, tc.code, tc.wants...)
			applied := slices.IndexFunc(writes, func(l string) bool { return strings.HasPrefix(l, "apply ") })
			created := slices.IndexFunc(writes, func(l string) bool { return strings.HasPrefix(l, "create -f - -o go-template") })
			if (applied >= 0) != tc.writes || (created >= 0) != (tc.rights > 0) || created >= 0 && created < applied || len(c.rights()) != tc.rights {
				t.Errorf("rights %q, writes %q", c.rights(), writes)
			}
		})
	}
}

// TestPreflightPrintsPluginOption: the preflight prints the option of
// install.sh ready to copy, and is never failed by the search.
func TestPreflightPrintsPluginOption(t *testing.T) {
	c := installedCluster(t, false)
	c.others = "exit 0\n"
	out, _, writes := c.run(t, "preflight.sh", "--skip-pull-check", exampleOverlay(t))
	if !strings.Contains(out, "install.sh --plugin-daemonset nvidia-dra/dra-gpu@dra-gpu-uid") || len(writes) != 0 {
		t.Errorf("no option to copy, or written %q:\n%s", writes, out)
	}
	c.Dead = true
	if out, _, _ = c.run(t, "preflight.sh", "--skip-pull-check", exampleOverlay(t)); !strings.Contains(out, "WARN  the GPU plugin's DaemonSet") {
		t.Errorf("an unreadable cluster is not a WARN:\n%s", out)
	}
}

// TestUninstallTakesPluginRightAway: before uninstall.sh deletes anything of
// the product, the controller's right on NVIDIA's DaemonSet is proven gone;
// a grant that may serve its account stops it, --force or not, since whoever
// makes the namespace and the account again would have it.
func TestUninstallTakesPluginRightAway(t *testing.T) {
	t.Setenv("STUB_FAIL", "none")
	t.Setenv("STUB_LIVE", "")
	for _, tc := range []struct {
		name  string
		spoil func(*testing.T, *fakeCluster)
		stops bool
		own   int // deletions of the right's own objects
	}{
		{"no right", nil, false, 0},
		{"the right", func(t *testing.T, c *fakeCluster) { c.grant(t, rightTarget) }, false, 2},
		{"a broken-off Role", func(t *testing.T, c *fakeCluster) {
			c.grant(t, rightTarget)
			c.drop(t, "RoleBinding", "nvidia-dra", rightName)
		}, false, 1},
		{"a changed right", func(t *testing.T, c *fakeCluster) {
			role, _ := c.grant(t, rightTarget)
			role["rules"].([]any)[0].(jsonObj)["verbs"] = []any{"*"}
		}, true, 0},
		{"a grant to the account's group", func(t *testing.T, c *fakeCluster) {
			_, b := c.grant(t, "other-dra/dra-gpu")
			b["subjects"] = []any{jsonObj{"kind": "Group", "name": "system:serviceaccounts:opengpuaas"}}
		}, true, 0},
		{"not proven", func(t *testing.T, c *fakeCluster) {
			c.grant(t, rightTarget)
			c.Rules = []fakeRule{{On: "auth can-i", Do: "fail"}}
		}, true, 1},
		{"unreadable", func(_ *testing.T, c *fakeCluster) { c.Dead = true }, true, 0},
		{"somebody else's", func(t *testing.T, c *fakeCluster) {
			c.Objects = append(c.Objects, yamlObj(t, `{kind: Role, metadata: {name: opengpuaas-plugin-reader, namespace: team-a}, rules: []}`))
		}, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := installedCluster(t, false)
			c.others = optionStub
			if tc.spoil != nil {
				tc.spoil(t, c)
			}
			out, code, writes := c.run(t, "uninstall.sh", "--yes", "--force", exampleOverlay(t))
			own := 0
			for own < len(writes) && strings.HasPrefix(writes[own], "delete --raw ") {
				own++
			}
			if (code != 0) != tc.stops || (len(writes) == own) != tc.stops || own != tc.own {
				t.Errorf("exit %d, the right's own deletions %d, writes %q:\n%s", code, own, writes, out)
			}
			if tc.stops && !strings.Contains(out, "Nothing of OpenGPUaaS was removed") {
				t.Errorf("does not say that it stopped:\n%s", out)
			}
		})
	}
}

// TestNoShippedRightOnDaemonSets: no role the product ships, its operator's
// included, gives more on DaemonSets than list: get on NVIDIA's one comes
// from scripts/grant-rights.sh alone.
func TestNoShippedRightOnDaemonSets(t *testing.T) {
	files, rules := 0, 0
	var walk func(file string, v any)
	walk = func(file string, v any) {
		switch v := v.(type) {
		case []any:
			for _, e := range v {
				walk(file, e)
			}
		case map[string]any:
			verbs, _ := v["verbs"].([]any)
			resources, _ := v["resources"].([]any)
			if verbs != nil && resources != nil {
				rules++
				if (slices.Contains(resources, "daemonsets") || slices.Contains(resources, "*")) && slices.ContainsFunc(verbs, func(verb any) bool { return verb != "list" }) {
					t.Errorf("%s: a role may %v %v", file, verbs, resources)
				}
			}
			for _, e := range v {
				walk(file, e)
			}
		}
	}
	for _, dir := range []string{"deploy", "bundle", "config"} {
		root := filepath.Join("..", "..", dir)
		if _, err := os.Stat(root); err != nil {
			continue
		}
		if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || filepath.Ext(path) != ".yaml" {
				return err
			}
			b, err := os.ReadFile(path) //nolint:gosec // the repository's manifests
			if err != nil {
				return err
			}
			files++
			for _, doc := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n---\n") {
				var v any
				if err := yaml.Unmarshal([]byte(doc), &v); err != nil {
					return err
				}
				walk(path, v)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if files < 50 || rules < 50 {
		t.Fatalf("read %d files and %d rules: this test proves nothing", files, rules)
	}
}
