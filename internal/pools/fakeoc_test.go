package pools

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/fwissem/opengpuaas/internal/pools/fakeoc"
)

type (
	jsonObj  = fakeoc.Object
	fakeRule = fakeoc.Rule
)

var at, str = fakeoc.At, fakeoc.Str

// fakeCluster is a cluster of package fakeoc and the scripts run on it.
type fakeCluster struct {
	fakeoc.Cluster
	// others is the stub that answers the calls of the other scripts, which
	// run grant-rights.sh with OC=oc.
	others string
}

// fakeOC is the fake oc, built once for the whole run.
var fakeOC = sync.OnceValues(func() (string, error) {
	file := filepath.Join(fakeOCDir, "fakeoc.exe")
	out, err := exec.Command("go", "build", "-o", file, "./fakeoc/cmd").CombinedOutput() //nolint:gosec,noctx // the repository's own program
	if err != nil {
		err = fmt.Errorf("build the fake oc: %w\n%s", err, out)
	}
	return filepath.ToSlash(file), err
})

var fakeOCDir string

func TestMain(m *testing.M) {
	var err error
	if fakeOCDir, err = os.MkdirTemp("", "fakeoc"); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(fakeOCDir)
	os.Exit(code)
}

// run runs scripts/<name> against the cluster and reads it back: the
// output, the exit status and the calls that change the cluster.
func (c *fakeCluster) run(t *testing.T, name string, args ...string) (out string, code int, writes []string) {
	t.Helper()
	oc, err := fakeOC()
	if err != nil {
		t.Fatal(err)
	}
	stub := `FAKE_OC="$STUB_DIR/cluster.json" exec "$FAKE_OC_BIN" "$@"` + "\n"
	if c.others != "" {
		stub = `if [ "${OC:-}" = oc ]; then ` + strings.TrimSpace(stub) + "; fi\n" + c.others
	}
	cmd, dir := scriptCmd(t, name, stub, args...)
	file := filepath.Join(dir, "cluster.json")
	b, err := json.Marshal(c.Cluster)
	if err == nil {
		err = os.WriteFile(file, b, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	cmd.Env = append(cmd.Env, "FAKE_OC_BIN="+oc, "STUB_FAIL=none", "STUB_LIVE=")
	r := runCmd(t, cmd, dir)
	for _, l := range strings.Split(r.log, "\n") {
		if strings.HasPrefix(l, "create ") || strings.HasPrefix(l, "delete ") || strings.HasPrefix(l, "apply ") {
			writes = append(writes, l)
		}
	}
	if b, err = os.ReadFile(file); err == nil { //nolint:gosec // the test's own file
		c.Cluster = fakeoc.Cluster{}
		err = json.Unmarshal(b, &c.Cluster)
	}
	if err != nil {
		t.Fatal(err)
	}
	return r.stdout + r.stderr, r.code, writes
}
