package operatorenvtest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// gitSync runs the kubectl of the test's API server on files, as a Git tool
// whose account is a cluster administrator does.
type gitSync struct{ kubectl, config, home string }

func newGitSync(t *testing.T) gitSync {
	t.Helper()
	name := "kubectl"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	home := t.TempDir()
	g := gitSync{kubectl: filepath.Join(os.Getenv("KUBEBUILDER_ASSETS"), name), config: filepath.Join(home, "config"), home: home}
	server, _, err := rest.DefaultServerUrlFor(restCfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["c"] = &clientcmdapi.Cluster{Server: server.String(), CertificateAuthorityData: restCfg.CAData}
	cfg.AuthInfos["git"] = &clientcmdapi.AuthInfo{
		ClientCertificateData: restCfg.CertData, ClientKeyData: restCfg.KeyData,
		Impersonate: "system:serviceaccount:gitops:sync-cluster", ImpersonateGroups: []string{"system:authenticated"},
	}
	cfg.Contexts["x"] = &clientcmdapi.Context{Cluster: "c", AuthInfo: "git"}
	cfg.CurrentContext = "x"
	if err := clientcmd.WriteToFile(*cfg, g.config); err != nil {
		t.Fatal(err)
	}
	return g
}

// apply applies the files as one directory and returns what kubectl said when
// it failed, "" when it did not.
func (g gitSync) apply(t *testing.T, args []string, files ...string) string {
	t.Helper()
	dir := t.TempDir()
	for i, f := range files {
		if err := os.WriteFile(filepath.Join(dir, string(rune('a'+i))+".yaml"), []byte(f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(run, g.kubectl, append([]string{"--kubeconfig", g.config, "--cache-dir", filepath.Join(g.home, "cache"), "apply", "-f", "."}, args...)...)
	// Not as an argument: kubectl cuts a path at a comma, and the names of the subtests have some.
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+g.home, "USERPROFILE="+g.home, "KUBECONFIG="+g.config)
	out, err := cmd.CombinedOutput()
	t.Logf("apply %v: %v\n%s", args, err, out)
	if err != nil {
		return "failed: " + string(out)
	}
	return ""
}

// gitFile is the text the portal shows for Git, with the nodes in the order
// given, as somebody may write them.
func gitFile(t *testing.T, name, model string, on v1alpha1.PoolClassNodes) string {
	t.Helper()
	pc := pools.NewPoolClass(name, model, on)
	pc.Spec.Nodes = on.Nodes
	text, err := pools.PoolClassYAML(pc)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

func withGitLabel(file string) string {
	return strings.Replace(file, "metadata:\n", "metadata:\n  labels:\n    example.com/from: git\n", 1)
}

var (
	plainApply  []string
	serverApply = []string{"--server-side", "--field-manager=git"}
	forcedApply = []string{"--server-side", "--field-manager=git", "--force-conflicts"}
)

// TestPoolClassGitAndPortal writes down what happens to one pool that both a
// Git tool and the portal change; the guide's table comes from here. Nothing
// in it is a promise of the portal: the results are those of kubectl's apply.
//
// The one that matters: a file and a portal change that name the nodes in
// different ways (every node, a list) leave a file that no longer applies,
// also with force. Two different lists are never joined.
func TestPoolClassGitAndPortal(t *testing.T) {
	_, w := portalPools(t)
	git := newGitSync(t)

	// What nothing in this test may change.
	other := freshPool(t, w, "bystander.example.com", theNodes("node-y"))
	settings := settingsOf("bystander.example.com")
	team := &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: "bystanders"}, Spec: v1alpha1.GPUTeamSpec{
		Team: "bystanders", Enabled: true, Pools: []v1alpha1.TeamPool{{Pool: "bystander.example.com", Access: v1alpha1.PoolAccessOn}},
	}}
	for _, obj := range []client.Object{settings, team} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Delete(context.Background(), obj) })
	}
	defer func() {
		for _, before := range []client.Object{other, settings, team} {
			now := before.DeepCopyObject().(client.Object)
			if err := admin.Get(ctx, client.ObjectKeyFromObject(before), now); err != nil || now.GetResourceVersion() != before.GetResourceVersion() {
				t.Errorf("%T %s was written, or is gone: %v", before, before.GetName(), err)
			}
		}
	}()

	const (
		bothFields = "either allNodes: true, or nodes"
		fixedModel = "model is fixed"
		otherOwner = "conflict"
	)
	// A step is a change in the portal, or an apply of the file with these
	// nodes; fails is a part of what the failed apply says.
	type step struct {
		portal bool
		args   []string
		model  string
		on     v1alpha1.PoolClassNodes
		fails  string
		left   string
	}
	byPortal := func(on v1alpha1.PoolClassNodes, left string) step { return step{portal: true, on: on, left: left} }
	byGit := func(args []string, on v1alpha1.PoolClassNodes, fails, left string) step {
		return step{args: args, model: realModel, on: on, fails: fails, left: left}
	}
	a, ab, bc := theNodes("node-a"), theNodes("node-a", "node-b"), theNodes("node-b", "node-c")
	for name, tt := range map[string]struct {
		// made is how the portal makes the pool; nil: the first apply does.
		made  *v1alpha1.PoolClassNodes
		steps []step
	}{
		"plain: Git takes over the same pool, the portal goes on": {&everyNode, []step{
			byGit(plainApply, everyNode, "", "every node"),
			byPortal(ab, "node-a node-b"),
		}},
		"plain: the first file names the nodes otherwise": {&everyNode, []step{
			byGit(plainApply, a, bothFields, "every node"),
		}},
		"plain: the portal's list is put back to the file's": {nil, []step{
			byGit(plainApply, ab, "", "node-a node-b"),
			byPortal(bc, "node-b node-c"),
			byGit(plainApply, ab, "", "node-a node-b"),
		}},
		"plain: file every node, portal a list": {nil, []step{
			byGit(plainApply, everyNode, "", "every node"),
			byPortal(a, "node-a"),
			byGit(plainApply, everyNode, bothFields, "node-a"),
			byPortal(everyNode, "every node"),
			byGit(plainApply, everyNode, "", "every node"),
		}},
		"plain: file a list, portal every node": {nil, []step{
			byGit(plainApply, a, "", "node-a"),
			byPortal(everyNode, "every node"),
			byGit(plainApply, a, bothFields, "every node"),
		}},
		"plain: the file itself changes": {nil, []step{
			byGit(plainApply, everyNode, "", "every node"),
			byGit(plainApply, ab, "", "node-a node-b"),
			byGit(plainApply, a, "", "node-a"),
			byGit(plainApply, everyNode, "", "every node"),
		}},
		"plain: another card model": {&everyNode, []step{
			{model: "NVIDIA L4", on: everyNode, fails: fixedModel, left: "every node"},
		}},
		"server-side: Git takes over the same pool, the portal goes on": {&everyNode, []step{
			byGit(serverApply, everyNode, "", "every node"),
			byPortal(ab, "node-a node-b"),
		}},
		"server-side: file every node, portal a list": {nil, []step{
			byGit(serverApply, everyNode, "", "every node"),
			byPortal(a, "node-a"),
			byGit(serverApply, everyNode, bothFields, "node-a"),
			byGit(forcedApply, everyNode, bothFields, "node-a"),
		}},
		"server-side: file a list, portal every node": {nil, []step{
			byGit(serverApply, a, "", "node-a"),
			byPortal(everyNode, "every node"),
			byGit(serverApply, a, bothFields, "every node"),
			byGit(forcedApply, a, bothFields, "every node"),
		}},
		"server-side: two different lists conflict, force replaces the whole list": {nil, []step{
			byGit(serverApply, ab, "", "node-a node-b"),
			byPortal(bc, "node-b node-c"),
			byGit(serverApply, ab, otherOwner, "node-b node-c"),
			byGit(forcedApply, ab, "", "node-a node-b"),
			byPortal(bc, "node-b node-c"),
			byGit(serverApply, bc, "", "node-b node-c"),
		}},
		"server-side: an equal list is shared, a node leaves the file of a pool made in the portal by force": {&ab, []step{
			byGit(serverApply, ab, "", "node-a node-b"),
			byGit(serverApply, a, otherOwner, "node-a node-b"),
			byGit(forcedApply, a, "", "node-a"),
			byGit(serverApply, ab, "", "node-a node-b"),
		}},
		"the same nodes in another order": {&ab, []step{
			byGit(serverApply, theNodes("node-b", "node-a"), otherOwner, "node-a node-b"),
			byGit(plainApply, theNodes("node-b", "node-a"), "", "node-a node-b"),
			byGit(plainApply, theNodes("node-b", "node-a", "node-b"), "named twice", "node-a node-b"),
		}},
		"server-side: the file itself changes": {nil, []step{
			byGit(serverApply, everyNode, "", "every node"),
			byGit(serverApply, ab, "", "node-a node-b"),
			byGit(serverApply, a, "", "node-a"),
			byGit(serverApply, everyNode, "", "every node"),
		}},
		"server-side: the file of a pool made in the portal goes from every node to a list": {&everyNode, []step{
			byGit(serverApply, everyNode, "", "every node"),
			byGit(serverApply, a, bothFields, "every node"),
			byGit(forcedApply, a, bothFields, "every node"),
		}},
		"server-side: another card model": {&everyNode, []step{
			{args: serverApply, model: "NVIDIA L4", on: everyNode, fails: "conflict", left: "every node"},
			{args: forcedApply, model: "NVIDIA L4", on: everyNode, fails: fixedModel, left: "every node"},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			const pool = "shared.example.com"
			dropPoolAtEnd(t, pool)
			if tt.made != nil {
				freshPool(t, w, pool, *tt.made)
			}
			for i, s := range tt.steps {
				if s.portal {
					if err := w.ChangeNodes(ctx, tokenAdmin, confirmedPool(classNow(t, pool)), s.on, changedNote, noCheck); err != nil {
						t.Errorf("step %d, the portal: %v", i+1, err)
					}
				} else if said := git.apply(t, s.args, gitFile(t, pool, s.model, s.on)); (said == "") != (s.fails == "") || !strings.Contains(said, s.fails) {
					t.Errorf("step %d, Git %v: %q, want a failure with %q (empty: none)", i+1, s.args, said, s.fails)
				}
				if got := poolNodesNow(t, pool); got != s.left {
					t.Errorf("step %d: %s, want %s", i+1, got, s.left)
				}
			}
			if tt.made != nil && !strings.Contains(classNow(t, pool).Annotations[portalTrail], "Pool created") {
				t.Error("the trail of the portal is lost")
			}
		})
	}

	t.Run("the shown file on an empty cluster gives the same pool", func(t *testing.T) {
		const pool = "same.example.com"
		made := freshPool(t, w, pool, ab)
		file, err := pools.PoolClassYAML(made)
		if err != nil {
			t.Fatal(err)
		}
		for how, args := range map[string][]string{"plain": plainApply, "server-side": serverApply} {
			if err := admin.Delete(ctx, newPoolClass(pool)); err != nil {
				t.Fatal(err)
			}
			if said := git.apply(t, args, file); said != "" {
				t.Fatalf("%s: %s", how, said)
			}
			now := classNow(t, pool)
			if now.UID == made.UID || now.Spec.Model != made.Spec.Model || now.Spec.Reviewed != made.Spec.Reviewed || poolNodesNow(t, pool) != "node-a node-b" {
				t.Errorf("%s: %+v, want %+v", how, now.Spec, made.Spec)
			}
		}
	})

	// kubectl prunes what carries the label and was applied before: a pool Git
	// took over, never one that only the portal made.
	t.Run("prune", func(t *testing.T) {
		const mine, shared, kept = "prune-portal.example.com", "prune-shared.example.com", "prune-kept.example.com"
		freshPool(t, w, mine, everyNode)
		freshPool(t, w, shared, everyNode)
		dropPoolAtEnd(t, kept)
		if said := git.apply(t, plainApply, withGitLabel(gitFile(t, shared, realModel, everyNode)), withGitLabel(gitFile(t, kept, realModel, everyNode))); said != "" {
			t.Fatal(said)
		}
		for _, on := range []v1alpha1.PoolClassNodes{a, everyNode} {
			if err := w.ChangeNodes(ctx, tokenAdmin, confirmedPool(classNow(t, kept)), on, changedNote, noCheck); err != nil {
				t.Errorf("the portal changes a pool with Git's label to %+v: %v", on, err)
			}
		}
		prune := []string{"--prune", "-l", "example.com/from=git", "--prune-allowlist=" + v1alpha1.GroupVersion.String() + "/GPUPoolClass"}
		if said := git.apply(t, prune, withGitLabel(gitFile(t, kept, realModel, everyNode))); said != "" {
			t.Fatal(said)
		}
		for name, want := range map[string]string{mine: "every node", shared: "gone", kept: "every node"} {
			if got := poolNodesNow(t, name); got != want {
				t.Errorf("%s: %s, want %s", name, got, want)
			}
		}
	})

	// The file does not cancel a deletion asked in the portal, and once the
	// pool is gone the next sync makes a new one of the name (which the
	// operator then judges).
	t.Run("deleted in the portal, the file stays", func(t *testing.T) {
		const pool = "stays.example.com"
		first := freshPool(t, w, pool, everyNode)
		file := gitFile(t, pool, realModel, everyNode)
		if said := git.apply(t, plainApply, file); said != "" {
			t.Fatal(said)
		}
		holdPool(t, pool)
		if err := w.Delete(ctx, tokenAdmin, confirmedPool(classNow(t, pool)), noCheck); err != nil {
			t.Fatal(err)
		}
		if said := git.apply(t, plainApply, file); said != "" {
			t.Errorf("a sync during the deletion: %s", said)
		}
		if classNow(t, pool).DeletionTimestamp == nil {
			t.Error("the sync cancelled the deletion")
		}
		if err := mergePatch(opClient, pool, `{"metadata":{"finalizers":null}}`); err != nil {
			t.Fatal(err)
		}
		if got := poolNodesNow(t, pool); got != "gone" {
			t.Fatalf("after the operator let go: %s", got)
		}
		if said := git.apply(t, plainApply, file); said != "" {
			t.Errorf("the next sync: %s", said)
		}
		if now := classNow(t, pool); now.UID == first.UID || now.Status.Accepted != nil {
			t.Errorf("the next sync: UID %s (first %s), accepted %+v; want a new pool that nobody accepted", now.UID, first.UID, now.Status.Accepted)
		}
	})
}
