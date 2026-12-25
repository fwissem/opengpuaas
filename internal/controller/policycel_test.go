package controller

import (
	"path/filepath"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apiserver/pkg/cel/environment"
	"k8s.io/apiserver/pkg/cel/library"
)

// celPolicy evaluates a ValidatingAdmissionPolicy without an API server: the
// Kubernetes CEL environment, its match conditions, variables and validations,
// and the cost of each. What the API server adds (type checking, the object
// selector, the binding) needs its own test there.
type celPolicy struct {
	conditions  []cel.Program
	names       []string
	variables   []cel.Program
	validations []cel.Program
	messages    []string
}

func newCELPolicy(t *testing.T, spec *admissionregistrationv1.ValidatingAdmissionPolicySpec) *celPolicy {
	t.Helper()
	// The oldest version that serves the kinds the policies judge.
	set, err := environment.MustBaseEnvSet(version.MajorMinor(1, 34)).Extend(environment.VersionedOptions{
		IntroducedVersion: version.MajorMinor(1, 0),
		EnvOptions: []cel.EnvOption{
			cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType), cel.Variable("params", cel.DynType),
			cel.Variable("request", cel.DynType), cel.Variable("namespaceObject", cel.DynType), cel.Variable("variables", cel.DynType),
			cel.Variable("authorizer", library.AuthorizerType),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	env := set.StoredExpressionsEnv()
	compile := func(expression string) cel.Program {
		t.Helper()
		ast, issues := env.Compile(expression)
		if issues.Err() != nil {
			t.Fatalf("%s\n%v", expression, issues.Err())
		}
		p, err := env.Program(ast, cel.EvalOptions(cel.OptTrackCost), cel.CostTracking(&library.CostEstimator{}))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := &celPolicy{}
	for _, c := range spec.MatchConditions {
		p.conditions = append(p.conditions, compile(c.Expression))
	}
	for _, v := range spec.Variables {
		p.names, p.variables = append(p.names, v.Name), append(p.variables, compile(v.Expression))
	}
	for _, v := range spec.Validations {
		p.validations, p.messages = append(p.validations, compile(v.Expression)), append(p.messages, v.Message)
	}
	return p
}

// basePolicy is the policy of that name in deploy/base/policies.
func basePolicy(t *testing.T, name string) *admissionregistrationv1.ValidatingAdmissionPolicySpec {
	t.Helper()
	objs, err := decodeManifests(filepath.Join("..", "..", "deploy", "base", "policies", name+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		if p, ok := o.(*admissionregistrationv1.ValidatingAdmissionPolicy); ok && p.Name == name {
			return &p.Spec
		}
	}
	t.Fatalf("no policy %s", name)
	return nil
}

// judge tells whether the policy looks at the request (judged), and the
// messages of what refuses it, an expression that cannot be evaluated included:
// every policy tested here fails closed. cost is the highest of one expression.
func (p *celPolicy) judge(t *testing.T, input map[string]any) (judged bool, refusals []string, cost uint64) {
	t.Helper()
	eval := func(prg cel.Program) (any, error) {
		v, det, err := prg.Eval(input)
		if det != nil && det.ActualCost() != nil {
			cost = max(cost, *det.ActualCost())
		}
		return v, err
	}
	for _, name := range []string{"object", "oldObject", "params", "request", "namespaceObject"} {
		if _, ok := input[name]; !ok {
			input[name] = nil
		}
	}
	input["authorizer"], input["variables"] = types.NullValue, map[string]any{}
	for _, c := range p.conditions {
		switch v, err := eval(c); {
		case err != nil:
			return true, []string{"match condition: " + err.Error()}, cost
		case v != types.True:
			return false, nil, cost
		}
	}
	values := map[string]any{}
	input["variables"] = values
	for i, prg := range p.variables {
		// One that fails is missing, and fails what reads it, as with the API
		// server, which evaluates it only then.
		if v, err := eval(prg); err == nil {
			values[p.names[i]] = v
		}
	}
	for i, prg := range p.validations {
		switch v, err := eval(prg); {
		case err != nil:
			refusals = append(refusals, p.messages[i]+" ("+err.Error()+")")
		case v != types.True:
			refusals = append(refusals, p.messages[i])
		}
	}
	return true, refusals, cost
}

// celObject is the object as an expression reads it.
func celObject(t *testing.T, obj any) map[string]any {
	t.Helper()
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		t.Fatal(err)
	}
	return m
}
