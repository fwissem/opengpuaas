package pools

import (
	"fmt"
	"os"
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
	// The drivers are sorted bytewise, as in Go, only in the C locale.
	if !strings.Contains(strings.ReplaceAll(string(script), "\r\n", "\n"), `| LC_ALL=C awk -v pools="$pc_pools" -v protected="$pc_protected,$mn_names" -v ack="$pc_ack" "$pc_awk"`) {
		t.Fatal("scripts/preflight.sh no longer runs the check 14 program with LC_ALL=C")
	}
	return awkProgram(t, "IFS= read -r -d '' pc_awk <<'AWK' || true")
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
	out = append(out, "@@drivers "+strings.Join(drivers, ","), fmt.Sprintf("@@outside %d", len(Outside(f.classes, f.pools, f.protected, f.acknowledged))))
	all := Bypassing(f.classes, f.pools, f.protected, drivers)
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
	program := preflightProgram(t)
	for _, f := range fixtures() {
		t.Run(f.name, func(t *testing.T) {
			stdout := runAwk(t, program, preflightInput(f.classes), "pools="+strings.Join(f.pools, ","), "protected="+strings.Join(f.protected, ","), "ack="+strings.Join(f.acknowledged, ","))
			got := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
			if want := goPreflight(f); !slices.Equal(got, want) {
				t.Errorf("awk printed\n%s\nthe Go rule gives\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}
