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

// TestInstallGivesPluginRight: install.sh finds NVIDIA's DaemonSet and gives
// the right once the product runs. One it is told is checked before its first
// write. Without a proven one, or when a check fails, the installation still
// finishes, says so and prints the command.
func TestInstallGivesPluginRight(t *testing.T) {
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
		{"found", nil, nil, 0, 2, []string{"The controller may read the DaemonSet nvidia-dra/dra-gpu", "== 9. Done"}, true},
		{"named, a user's binding elsewhere", []string{"--plugin-daemonset", named}, func(c *fakeCluster) { c.userBinding(t, "team-a") }, 0, 2, []string{"left alone", "== 9. Done"}, true},
		{"half given", nil, func(c *fakeCluster) { c.Rules = []fakeRule{{On: "create -f - -o", Do: "dead", Skip: 1}} }, 0, 2,
			[]string{"could not be taken back", "then run: " + removeCmd, "when it names a command to take something back, run that first", "== 9. Done"}, true},
		{"not proven", nil, func(c *fakeCluster) {
			i := c.Index("ValidatingAdmissionPolicy", "", "slices-nvidia-dra")
			c.Objects = slices.Delete(c.Objects, i, i+1)
		}, 0, 0, []string{"0 DaemonSets are proven", pluginCmd, "WARNING: everything else is installed", "== 9. Done"}, true},
		{"no plugin", nil, func(c *fakeCluster) {
			i := c.Index("Pod", "nvidia-dra", "dra-gpu-abcde")
			c.Objects = slices.Delete(c.Objects, i, i+1)
		}, 0, 0, []string{"No pod of NVIDIA's GPU plugin", "scripts/grant-rights.sh opengpuaas", "== 9. Done"}, true},
		{"not NVIDIA's", []string{"--plugin-daemonset", "nvidia-dra/other"}, nil, 1, 0, []string{"does not exist", "Nothing was changed"}, false},
		{"made again since the start", []string{"--plugin-daemonset", named}, func(c *fakeCluster) {
			c.Rules = []fakeRule{{On: "get daemonsets.apps", Do: "swap", Object: toObj(t, "DaemonSet", again)}}
		}, 0, 0, []string{"not the one", "everything else is installed", pluginCmd, "== 9. Done"}, true},
		{"unreadable", nil, func(c *fakeCluster) { c.Dead = true }, 0, 0, []string{"scripts/grant-rights.sh opengpuaas", "== 9. Done"}, true},
		{"print", []string{"--print", "--plugin-daemonset", named}, nil, 0, 0, []string{"grant-rights.sh --daemonset " + named + " opengpuaas", "== 9. Done"}, false},
		{"type check only", []string{"--typecheck-only", "--plugin-daemonset", named}, nil, 2, 0, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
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

// TestPreflightShowsPluginRight: the preflight says which DaemonSet
// install.sh will let the controller read, or why none, and writes nothing.
func TestPreflightShowsPluginRight(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		spoil      func(*testing.T, *fakeCluster)
	}{
		{"found", "PASS  the GPU plugin's DaemonSet: install.sh lets the controller read nvidia-dra/dra-gpu, nothing", func(*testing.T, *fakeCluster) {}},
		{"already", "PASS  the GPU plugin's DaemonSet: install.sh lets the controller read nvidia-dra/dra-gpu, nothing", func(t *testing.T, c *fakeCluster) { c.grant(t, rightTarget) }},
		{"right for another", "WARN  the GPU plugin's DaemonSet: install.sh gives the controller no right to read it (scripts/grant-rights.sh): The controller already has the right to read the DaemonSet team-a/decoy",
			func(t *testing.T, c *fakeCluster) { c.grant(t, "team-a/decoy") }},
		{"none", "PASS  the GPU plugin's DaemonSet: No pod", func(t *testing.T, c *fakeCluster) { c.drop(t, "Pod", "nvidia-dra", "dra-gpu-abcde") }},
		{"being deleted", "WARN  the GPU plugin's DaemonSet: install.sh gives the controller no right to read it (scripts/grant-rights.sh). To name one during the installation: install.sh --plugin-daemonset with the value printed here. the DaemonSet nvidia-dra/dra-gpu is being deleted", func(t *testing.T, c *fakeCluster) {
			c.get(t, "DaemonSet", "nvidia-dra", "dra-gpu")["metadata"].(jsonObj)["deletionTimestamp"] = "2026-01-01T00:00:00Z"
		}},
		{"not installed yet", "PASS  the GPU plugin's DaemonSet: install.sh lets the controller read nvidia-dra/dra-gpu, nothing", func(t *testing.T, c *fakeCluster) { c.drop(t, "Namespace", "", "opengpuaas") }},
		{"the script would refuse", "WARN  the GPU plugin's DaemonSet: install.sh lets the controller read nvidia-dra/dra-gpu only once this is put right:\n  a RoleBinding of opengpuaas that is not the product's: \"team-edit\"", func(t *testing.T, c *fakeCluster) {
			c.Objects = append(c.Objects, yamlObj(t, `{kind: RoleBinding, metadata: {name: team-edit, namespace: opengpuaas},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: edit}, subjects: [{kind: User, name: u}]}`))
		}},
		{"not proven", "install.sh --plugin-daemonset with the value printed here. GPU plugin found: nvidia-dra/dra-gpu", func(t *testing.T, c *fakeCluster) {
			c.drop(t, "ValidatingAdmissionPolicy", "", "slices-nvidia-dra")
		}},
		{"unreadable", "WARN  the GPU plugin's DaemonSet: install.sh gives", func(_ *testing.T, c *fakeCluster) { c.Dead = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := installedCluster(t, false)
			c.others = "exit 0\n"
			tc.spoil(t, c)
			out, _, writes := c.run(t, "preflight.sh", "--skip-pull-check", exampleOverlay(t))
			if !strings.Contains(out, tc.want) || len(writes) != 0 {
				t.Errorf("no %q, or written %q:\n%s", tc.want, writes, out)
			}
		})
	}
}

// TestUninstallTakesPluginRightAway: before uninstall.sh deletes anything of
// the product, the controller's right on NVIDIA's DaemonSet is proven gone;
// a grant that may serve its account stops it, since whoever makes the
// namespace and the account again would have it. --force passes over one that
// a user made in a namespace of his own.
func TestUninstallTakesPluginRightAway(t *testing.T) {
	for _, tc := range []struct {
		name  string
		spoil func(*testing.T, *fakeCluster)
		stops bool
		own   int // deletions of the right's own objects
	}{
		{"no right", nil, false, 0},
		{"a user's binding elsewhere", func(t *testing.T, c *fakeCluster) { c.grant(t, rightTarget); c.userBinding(t, "team-a") }, false, 2},
		{"a user's binding elsewhere, not forced", func(t *testing.T, c *fakeCluster) { c.grant(t, rightTarget); c.userBinding(t, "team-a") }, true, 2},
		{"a binding in the driver's namespace", func(t *testing.T, c *fakeCluster) { c.grant(t, rightTarget); c.userBinding(t, "nvidia-dra") }, true, 1},
		{"the right", func(t *testing.T, c *fakeCluster) { c.grant(t, rightTarget) }, false, 2},
		{"a changed right", func(t *testing.T, c *fakeCluster) {
			role, _ := c.grant(t, rightTarget)
			role["rules"].([]any)[0].(jsonObj)["verbs"] = []any{"*"}
		}, true, 1},
		{"a user's Role with our label", func(t *testing.T, c *fakeCluster) {
			c.grant(t, rightTarget)
			c.Objects = append(c.Objects, yamlObj(t, `{kind: Role, metadata: {name: x, namespace: team-a, labels: {opengpuaas.io/plugin-reader: opengpuaas}}, rules: []}`))
		}, false, 2},
		{"a grant to the account's group", func(t *testing.T, c *fakeCluster) {
			_, b := c.grant(t, "other-dra/dra-gpu")
			b["subjects"] = []any{jsonObj{"kind": "Group", "name": "system:serviceaccounts:opengpuaas"}}
		}, true, 0},
		{"not proven", func(t *testing.T, c *fakeCluster) {
			c.grant(t, rightTarget)
			c.Rules = []fakeRule{{On: "auth can-i", Do: "fail"}}
		}, true, 1},
		{"unreadable", func(_ *testing.T, c *fakeCluster) { c.Dead = true }, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := installedCluster(t, false)
			c.others = optionStub
			if tc.spoil != nil {
				tc.spoil(t, c)
			}
			args := []string{"--yes", "--force", exampleOverlay(t)}
			if strings.HasSuffix(tc.name, "not forced") {
				args = slices.Delete(args, 1, 2)
			}
			out, code, writes := c.run(t, "uninstall.sh", args...)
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

// TestNoShippedRightOnDaemonSets: no role the product ships gives a right on
// DaemonSets, but the operator's own (its bundle), which may list them: get
// on NVIDIA's one comes from scripts/grant-rights.sh alone.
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
				if (slices.Contains(resources, "daemonsets") || slices.Contains(resources, "*")) && slices.ContainsFunc(verbs, func(verb any) bool { return verb != "list" || !strings.HasSuffix(file, "clusterserviceversion.yaml") }) {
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
