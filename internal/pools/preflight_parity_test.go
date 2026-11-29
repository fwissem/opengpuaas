package pools

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
)

// preflightProgram returns the awk program of check 14 of
// scripts/preflight.sh, the port of Bypassing.
func preflightProgram(t *testing.T) string {
	t.Helper()
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatalf("read the preflight script: %v", err)
	}
	const start = "IFS= read -r -d '' pc_awk <<'AWK' || true\n"
	text := strings.ReplaceAll(string(script), "\r\n", "\n")
	// The drivers are sorted bytewise, as in Go, only in the C locale.
	if !strings.Contains(text, `| LC_ALL=C awk -v pools="$pc_pools" -v ack="$pc_ack" "$pc_awk"`) {
		t.Fatal("scripts/preflight.sh no longer runs the check 14 program with LC_ALL=C")
	}
	_, rest, ok := strings.Cut(text, start)
	if !ok {
		t.Fatalf("scripts/preflight.sh has no line %q", strings.TrimSpace(start))
	}
	program, _, ok := strings.Cut(rest, "\nAWK\n")
	if !ok {
		t.Fatal("the awk program of check 14 does not end with a line AWK")
	}
	return program
}

// preflightInput is what check 14 reads from oc get deviceclasses with its
// jsonpath: a selector without CEL prints an empty expression.
func preflightInput(classes []resourcev1.DeviceClass) string {
	var b strings.Builder
	for _, c := range classes {
		b.WriteString("@@class " + c.Name + "\n")
		for _, s := range c.Spec.Selectors {
			b.WriteString("@@sel\n")
			if s.CEL != nil {
				b.WriteString(s.CEL.Expression)
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}

// goPreflight is what check 14 must print for a fixture, from the Go rule.
func goPreflight(f fixture) []string {
	drivers, unknown := PoolDrivers(f.classes, f.pools)
	var out []string
	for _, u := range unknown {
		out = append(out, "@@unknown "+u)
	}
	for _, p := range f.pools {
		if !slices.ContainsFunc(f.classes, func(c resourcev1.DeviceClass) bool { return c.Name == p }) {
			out = append(out, "@@missing "+p)
		}
	}
	out = append(out, "@@drivers "+strings.Join(drivers, ","), fmt.Sprintf("@@outside %d", len(Outside(f.classes, f.pools, f.acknowledged))))
	all := Bypassing(f.classes, f.pools, drivers)
	_, acked, _ := Partition(all, f.acknowledged)
	for _, b := range all {
		if slices.Contains(acked, b.Class) {
			out = append(out, "@@acknowledged "+b.Class)
			continue
		}
		d := b.Driver
		if d == "" {
			d = "-"
		}
		out = append(out, "@@bypass "+b.Class+" "+d)
	}
	return out
}

// TestPreflightParity runs the awk program of scripts/preflight.sh, check
// 14, on the fixtures and requires the results of the Go rule. awk is part
// of the CI runner and of Git Bash: a missing awk fails the test.
func TestPreflightParity(t *testing.T) {
	awk, err := exec.LookPath("awk")
	if err != nil {
		t.Fatalf("awk is needed to compare scripts/preflight.sh with internal/pools: %v", err)
	}
	// The program goes through a file: a command line would carry its
	// backslashes through the Windows quoting rules of Git Bash's awk.
	program := filepath.Join(t.TempDir(), "check14.awk")
	if err := os.WriteFile(program, []byte(preflightProgram(t)), 0o600); err != nil {
		t.Fatalf("write the awk program: %v", err)
	}
	for _, f := range fixtures() {
		t.Run(f.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), awk, "-v", "pools="+strings.Join(f.pools, ","), "-v", "ack="+strings.Join(f.acknowledged, ","), "-f", program)
			cmd.Env = append(os.Environ(), "LC_ALL=C")
			cmd.Stdin = strings.NewReader(preflightInput(f.classes))
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			stdout, err := cmd.Output()
			if err != nil {
				t.Fatalf("awk: %v: %s", err, stderr.String())
			}
			got := strings.Split(strings.TrimRight(strings.ReplaceAll(string(stdout), "\r\n", "\n"), "\n"), "\n")
			if want := goPreflight(f); !slices.Equal(got, want) {
				t.Errorf("awk printed\n%s\nthe Go rule gives\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}
