package pools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// pullStub is fullRunStub with the image pull check's calls (check 7): the
// application namespace exists and the installer may create pods there; each
// test Pod's manifest is kept as $STUB_DIR/pod.N; and the Pod's container
// state is running, unless $STUB_PULL_FAIL names the Pod, which then waits
// with ErrImagePull.
const pullStub = `case "$*" in
"get namespace opengpuaas") exit 0 ;;
"auth can-i create pods -n opengpuaas") echo yes; exit 0 ;;
"-n opengpuaas create -f -")
  n=$(( $(cat "$STUB_DIR/pods" 2>/dev/null || echo 0) + 1 )); echo "$n" > "$STUB_DIR/pods"
  cat > "$STUB_DIR/pod.$n"; exit 0 ;;
"-n opengpuaas get pod "*)
  if [ "$5" = "$STUB_PULL_FAIL" ]; then
    echo "ErrImagePull|||pull access denied for the image"
  else
    echo "|2026-12-13T10:00:00Z||"
  fi
  exit 0 ;;
"-n opengpuaas delete pods -l opengpuaas/preflight=true --wait=false") echo cleaned >> "$STUB_DIR/cleanup"; exit 0 ;;
esac
` + fullRunStub

// TestPreflightPullCheck runs the whole preflight with its image pull check
// against pullStub: one test Pod per image of the example overlay, each
// pulling with imagePullPolicy Always; a Pod whose container runs proves the
// pull (PASS), one waiting with ErrImagePull fails the check with the
// kubelet's message; the Pods are deleted on exit either way.
func TestPreflightPullCheck(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/preflight.sh: %v", err)
	}
	var kustomize string
	for _, name := range []string{"kubectl", "oc"} {
		if p, err := exec.LookPath(name); err == nil {
			kustomize = p
			break
		}
	}
	if kustomize == "" {
		t.Fatal("neither kubectl nor oc on PATH: the overlay cannot be rendered")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	overlay := exampleOverlay(t)
	// The example overlay's two images, sorted as the check reads them.
	const (
		app   = "registry.example.com/opengpuaas@sha256:0000000000000000000000000000000000000000000000000000000000000000"
		proxy = "registry.redhat.io/openshift4/ose-oauth-proxy-rhel9@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	)
	for _, c := range []struct {
		name, pullFail string
		want, notWant  []string
	}{
		{
			name:    "every image pulled",
			want:    []string{"PASS  cluster pulled " + app, "PASS  cluster pulled " + proxy},
			notWant: []string{"cannot pull"},
		},
		{
			name:     "the proxy image cannot be pulled",
			pullFail: "pf-2",
			want: []string{
				"PASS  cluster pulled " + app,
				"FAIL  cluster cannot pull " + proxy + ": ErrImagePull: pull access denied for the image",
			},
			notWant: []string{"PASS  cluster pulled " + proxy},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range map[string]string{"oc": pullStub, "sleep": "exit 0\n"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body), 0o700); err != nil { //nolint:gosec // an executable stub of the test
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), bash, filepath.ToSlash(script), "--pull-timeout", "5", overlay)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "LC_ALL=C", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"STUB_DIR="+filepath.ToSlash(dir), "STUB_KUSTOMIZE="+filepath.ToSlash(kustomize), "STUB_UNKNOWN=0",
				"PREFLIGHT_MIG_SETTLE_SECONDS=0", "STUB_PULL_FAIL="+c.pullFail)
			b, _ := cmd.CombinedOutput() // other checks fail against the stub by design
			out := strings.ReplaceAll(string(b), "\r\n", "\n")
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("no %q in:\n%s", w, out)
				}
			}
			for _, nw := range c.notWant {
				if strings.Contains(out, nw) {
					t.Errorf("%q in:\n%s", nw, out)
				}
			}
			for i, img := range []string{app, proxy} {
				pod, err := os.ReadFile(filepath.Join(dir, "pod."+strconv.Itoa(i+1)))
				if err != nil {
					t.Fatalf("no test Pod %d was created: %v", i+1, err)
				}
				for _, w := range []string{"image: " + img, "imagePullPolicy: Always", "opengpuaas/preflight: \"true\""} {
					if !strings.Contains(string(pod), w) {
						t.Errorf("test Pod %d has no %q:\n%s", i+1, w, pod)
					}
				}
			}
			if _, err := os.Stat(filepath.Join(dir, "cleanup")); err != nil {
				t.Errorf("the test Pods were not deleted on exit: %v", err)
			}
		})
	}
}
