package pools

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/version"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/cel/environment"
	"k8s.io/apiserver/pkg/cel/library"
	"sigs.k8s.io/yaml"
)

// TestNodesAreOneChoiceEachNamedOnce: spec.nodes of a GPUPoolClass has one
// owner as a whole (a set would join the lists of two), so the kind itself
// refuses a node named twice. The rule must be known to the oldest API server
// the install lets pass, Kubernetes 1.34, which takes in a new CRD only what
// 1.33 knew, and cost little at the longest list. Comparing each name with
// each costs 1.8 million there, more than the API server allows one rule.
func TestNodesAreOneChoiceEachNamedOnce(t *testing.T) {
	file, err := os.ReadFile(filepath.Join("..", "..", "deploy", "base", "crd", "opengpuaas.io_gpupoolclasses.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd map[string]any
	if err := yaml.Unmarshal(file, &crd); err != nil {
		t.Fatal(err)
	}
	versions, _, _ := unstructured.NestedSlice(crd, "spec", "versions")
	nodes, found, err := unstructured.NestedMap(versions[0].(map[string]any), "schema", "openAPIV3Schema", "properties", "spec", "properties", "nodes")
	if !found || err != nil {
		t.Fatalf("no spec.nodes: %v", err)
	}
	if nodes["x-kubernetes-list-type"] != "atomic" {
		t.Errorf("list type %v, want atomic", nodes["x-kubernetes-list-type"])
	}
	rules, _, _ := unstructured.NestedSlice(nodes, "x-kubernetes-validations")
	if len(rules) != 1 {
		t.Fatalf("%d rules, want one", len(rules))
	}
	rule := rules[0].(map[string]any)
	if !strings.Contains(fmt.Sprint(rule["message"]), "named twice") {
		t.Errorf("message %q", rule["message"])
	}

	set, err := environment.MustBaseEnvSet(version.MajorMinor(1, 33)).Extend(environment.VersionedOptions{
		IntroducedVersion: version.MajorMinor(1, 0), EnvOptions: []cel.EnvOption{cel.Variable("self", cel.ListType(cel.StringType))},
	})
	if err != nil {
		t.Fatal(err)
	}
	env := set.NewExpressionsEnv()
	ast, issues := env.Compile(rule["rule"].(string))
	if issues.Err() != nil {
		t.Fatal(issues.Err())
	}
	program, err := env.Program(ast, cel.EvalOptions(cel.OptTrackCost), cel.CostTracking(&library.CostEstimator{}))
	if err != nil {
		t.Fatal(err)
	}
	longest := make([]string, 256)
	for i := range longest {
		longest[i] = strings.Repeat("a", 250) + fmt.Sprintf("%03d", 255-i)
	}
	lastTwice := slices.Clone(longest)
	lastTwice[255] = longest[254]
	for name, tt := range map[string]struct {
		nodes []string
		ok    bool
	}{
		"one":                        {[]string{"node-a"}, true},
		"not sorted":                 {[]string{"node-b", "node-a"}, true},
		"twice in a row":             {[]string{"node-a", "node-a"}, false},
		"twice, another between":     {[]string{"node-a", "node-b", "node-a"}, false},
		"longest list":               {longest, true},
		"longest list, the last two": {lastTwice, false},
	} {
		// A name found twice ends the rule with an error, which refuses too
		// and says the name.
		out, details, err := program.Eval(map[string]any{"self": tt.nodes})
		if ok := err == nil && out.Value() == true; ok != tt.ok {
			t.Errorf("%s: %v, %v; want passed %v", name, out, err, tt.ok)
		}
		if cost := *details.ActualCost(); cost > celconfig.PerCallLimit/10 {
			t.Errorf("%s: cost %d, want at most a tenth of the %d allowed", name, cost, celconfig.PerCallLimit)
		}
	}
}
