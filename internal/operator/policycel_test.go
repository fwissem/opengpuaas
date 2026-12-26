package operator

import (
	"context"
	"fmt"
	"regexp"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/cel/environment"
	"k8s.io/apiserver/pkg/cel/library"
)

// policyJudge evaluates a policy of the embedded base without an API server,
// in the Kubernetes CEL environment and with its costs; the caller has no
// right that a rule asks for. What the API server adds (type checking,
// matching, the binding) has its tests in internal/controller/operatorenvtest.
type policyJudge struct {
	conditions, variables, validations []judgedExpression
}

type judgedExpression struct {
	name    string // the name of a variable, the message of a validation
	program cel.Program
}

type policyResult struct {
	refusals []string
	highest  uint64 // the cost of the most expensive expression
	total    uint64
}

// embeddedPolicy is a copy of the policy of that name in the embedded base,
// with these lists in its variables.
func embeddedPolicy(t *testing.T, name string, lists map[string][]string) *unstructured.Unstructured {
	t.Helper()
	objs, err := baseObjects()
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range objs {
		if u.GetKind() != vapGVK.Kind || u.GetName() != name {
			continue
		}
		vars, _, err := unstructured.NestedSlice(u.Object, "spec", "variables")
		if err != nil {
			t.Fatal(err)
		}
		set := 0
		for _, v := range vars {
			m := v.(map[string]any)
			if list, ok := lists[m["name"].(string)]; ok {
				m["expression"] = celList(list)
				set++
			}
		}
		if set != len(lists) {
			t.Fatalf("%s has %d of the %d lists", name, set, len(lists))
		}
		if err := unstructured.SetNestedSlice(u.Object, vars, "spec", "variables"); err != nil {
			t.Fatal(err)
		}
		return u
	}
	t.Fatalf("no policy %s", name)
	return nil
}

var variableName = regexp.MustCompile(`\bvariables\.(\w+)`)

func newPolicyJudge(t *testing.T, policy *unstructured.Unstructured) policyJudge {
	t.Helper()
	// The oldest version that serves the kinds the policies judge.
	set, err := environment.MustBaseEnvSet(version.MajorMinor(1, 34)).Extend(environment.VersionedOptions{
		IntroducedVersion: version.MajorMinor(1, 0),
		EnvOptions: []cel.EnvOption{
			cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType),
			cel.Variable("request", cel.DynType), cel.Variable("namespaceObject", cel.DynType),
			cel.Variable("authorizer", library.AuthorizerType),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	env := set.StoredExpressionsEnv()
	// As with the API server, a variable has the type of its expression. With
	// no type a look through a list would cost as little as one comparison.
	compile := func(field, label string) []judgedExpression {
		list, _, err := unstructured.NestedSlice(policy.Object, "spec", field)
		if err != nil {
			t.Fatal(err)
		}
		var out []judgedExpression
		for _, item := range list {
			m := item.(map[string]any)
			ast, issues := env.Compile(variableName.ReplaceAllString(m["expression"].(string), "variables_$1"))
			if issues.Err() != nil {
				t.Fatalf("%s: %v", m[label], issues.Err())
			}
			program, err := env.Program(ast, cel.EvalOptions(cel.OptTrackCost), cel.CostTracking(&library.CostEstimator{}))
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, judgedExpression{fmt.Sprint(m[label]), program})
			if field == "variables" {
				if env, err = env.Extend(cel.Variable("variables_"+m["name"].(string), ast.OutputType())); err != nil {
					t.Fatal(err)
				}
			}
		}
		return out
	}
	return policyJudge{compile("matchConditions", "name"), compile("variables", "name"), compile("validations", "message")}
}

func (p policyJudge) judge(input map[string]any) policyResult {
	var r policyResult
	eval := func(e judgedExpression) (any, error) {
		v, details, err := e.program.Eval(input)
		if details != nil && details.ActualCost() != nil {
			r.highest = max(r.highest, *details.ActualCost())
			r.total += *details.ActualCost()
		}
		return v, err
	}
	for _, name := range []string{"object", "oldObject", "namespaceObject"} {
		if _, ok := input[name]; !ok {
			input[name] = nil
		}
	}
	input["authorizer"] = library.NewAuthorizerVal(&user.DefaultInfo{Name: "somebody"}, authorizer.AuthorizerFunc(
		func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
			return authorizer.DecisionNoOpinion, "", nil
		}))
	for _, c := range p.conditions {
		switch v, err := eval(c); {
		case err != nil:
			r.refusals = append(r.refusals, c.name+" ("+err.Error()+")")
			return r
		case v != types.True:
			return policyResult{} // not judged
		}
	}
	for _, v := range p.variables {
		// One that fails is missing and fails what reads it, as with the API
		// server, which evaluates it only then.
		if value, err := eval(v); err == nil {
			input["variables_"+v.name] = value
		}
	}
	for _, v := range p.validations {
		switch value, err := eval(v); {
		case err != nil:
			r.refusals = append(r.refusals, v.name+" ("+err.Error()+")")
		case value != types.True:
			r.refusals = append(r.refusals, v.name)
		}
	}
	return r
}
