package pools

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// awkProgram returns the awk program that follows the line start in
// scripts/preflight.sh (checks 14 and 16).
func awkProgram(t *testing.T, start string) string {
	t.Helper()
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatalf("read the preflight script: %v", err)
	}
	_, rest, ok := strings.Cut(strings.ReplaceAll(string(script), "\r\n", "\n"), start+"\n")
	if !ok {
		t.Fatalf("scripts/preflight.sh has no line %q", start)
	}
	program, _, ok := strings.Cut(rest, "\nAWK\n")
	if !ok {
		t.Fatalf("the awk program after %q does not end with a line AWK", start)
	}
	return program
}

// runAwk runs program on stdin with the -v assignments and returns the
// output. awk is part of the CI runner and of Git Bash: a missing awk fails.
func runAwk(t *testing.T, program, stdin string, assign ...string) string {
	t.Helper()
	awk, err := exec.LookPath("awk")
	if err != nil {
		t.Fatalf("awk is needed to test scripts/preflight.sh: %v", err)
	}
	// Through a file: a command line would carry the backslashes through the
	// Windows quoting rules of Git Bash's awk.
	file := filepath.Join(t.TempDir(), "check.awk")
	if err := os.WriteFile(file, []byte(program), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{}
	for _, a := range assign {
		args = append(args, "-v", a)
	}
	cmd := exec.CommandContext(t.Context(), awk, append(args, "-f", file)...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("awk: %v: %s", err, stderr.String())
	}
	return strings.ReplaceAll(string(out), "\r\n", "\n")
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "namespace_writers", name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

// TestNamespaceWritersFilter runs the subject filter of check 16 on the
// fixtures: name.in is what the script feeds it (its first line "# ack=" is
// PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS; an optional second line
// "# expect=" is the expected rights check 12b passes), name.want what it
// must print.
func TestNamespaceWritersFilter(t *testing.T) {
	program := awkProgram(t, "IFS= read -r -d '' nw_filter_awk <<'AWK' || true")
	files, err := filepath.Glob(filepath.Join("testdata", "namespace_writers", "*.in"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no fixtures: %v", err)
	}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".in")
		t.Run(name, func(t *testing.T) {
			in := readFixture(t, name+".in")
			lines := strings.SplitN(in, "\n", 3)
			ack := strings.TrimSpace(strings.TrimPrefix(lines[0], "# ack="))
			expect := ""
			if len(lines) > 1 && strings.HasPrefix(lines[1], "# expect=") {
				expect = strings.TrimSpace(strings.TrimPrefix(lines[1], "# expect="))
			}
			if got, want := runAwk(t, program, in, "ack="+ack, "expect="+expect), readFixture(t, name+".want"); got != want {
				t.Errorf("awk printed\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// TestNamespaceWritersWhoCanJSON checks the reader of the JSON that oc adm
// policy who-can -o json prints.
func TestNamespaceWritersWhoCanJSON(t *testing.T) {
	program := awkProgram(t, "IFS= read -r -d '' nw_json_awk <<'AWK' || true")
	got := runAwk(t, program, readFixture(t, "whocan.json"), "verb=patch", "scope=team-a")
	if want := readFixture(t, "whocan.want"); got != want {
		t.Errorf("awk printed\n%s\nwant\n%s", got, want)
	}
}

// stubOC writes an executable oc into a new directory and returns the
// environment that puts it first on PATH: the script under test then talks
// to the stub, never to a cluster.
func stubOC(t *testing.T, script string) []string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "oc"), []byte("#!/bin/bash\n"+script), 0o700); err != nil { //nolint:gosec // an executable stub of the test
		t.Fatal(err)
	}
	return append(os.Environ(), "LC_ALL=C", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestNamespaceWritersHintQuoted runs check 16 alone against a stub oc
// whose who-can answers name the GPU Operator's ServiceAccount and a user
// whose name is a shell command substitution (security review M3): the
// FAIL line offers only the safe name, single-quoted with the earlier
// acknowledgment (a quote in it escaped), and names the other as not
// offered. Nothing runs the substitution.
func TestNamespaceWritersHintQuoted(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/preflight.sh: %v", err)
	}
	env := stubOC(t, `case "$1 $2" in
"whoami "*) echo admin ;;
"get namespaces") echo team-a ;;
"adm policy")
  if [ "$4" = escalate ]; then echo '{"users": [], "groups": ["system:masters"]}'
  else echo '{"users": ["system:serviceaccount:nvidia-gpu-operator:gpu-operator", "x$(touch pwned)"], "groups": []}'; fi ;;
*) exit 1 ;;
esac
`)
	work := t.TempDir()
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bash, filepath.ToSlash(script), "--check", "namespace-writers")
	cmd.Dir = work
	cmd.Env = append(env, "PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS=user:o'brien")
	b, _ := cmd.CombinedOutput() // check 16 fails here by design
	out := strings.ReplaceAll(string(b), "\r\n", "\n")
	for _, want := range []string{
		`PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS='user:o'\''brien,serviceaccount:nvidia-gpu-operator/gpu-operator'`,
		"Not offered for acknowledgment, their names have unusual characters: user x$(touch pwned)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if _, err := os.Stat(filepath.Join(work, "pwned")); err == nil {
		t.Error("the subject name was run as a command")
	}
}
