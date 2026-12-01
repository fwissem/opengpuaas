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
// PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS), name.want what it must print.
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
			ack := strings.TrimSpace(strings.TrimPrefix(strings.SplitN(in, "\n", 2)[0], "# ack="))
			if got, want := runAwk(t, program, in, "ack="+ack), readFixture(t, name+".want"); got != want {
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
