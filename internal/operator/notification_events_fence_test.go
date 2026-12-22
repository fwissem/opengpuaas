package operator

import (
	"context"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/cel/library"
)

// Evaluate the generated policy, including the actual Kubernetes CEL
// authorizer calls. Only the access decisions and admission inputs are fake.
// The API server still needs to check the binding, schema and scoped token.
func notificationFence(t *testing.T) func(*testing.T, map[string]any) bool {
	t.Helper()
	env, err := cel.NewEnv(library.Authz(), cel.Variable("authorizer", library.AuthorizerType),
		cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType),
		cel.Variable("request", cel.DynType), cel.Variable("variables", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	compile := func(expr string) cel.Program {
		ast, issues := env.Compile(expr)
		if issues.Err() != nil {
			t.Fatal(issues.Err())
		}
		program, err := env.Program(ast)
		if err != nil {
			t.Fatal(err)
		}
		return program
	}
	policy := WriteProtection(testID, nil)[0]
	vars, ok, err := unstructured.NestedSlice(policy.Object, "spec", "variables")
	if !ok || err != nil {
		t.Fatal("missing policy variables")
	}
	type variable struct {
		name    string
		program cel.Program
	}
	var steps []variable
	for _, v := range vars {
		m := v.(map[string]any)
		steps = append(steps, variable{m["name"].(string), compile(m["expression"].(string))})
	}
	_, expr := policyVariables(t)
	validation := compile(expr)
	return func(t *testing.T, input map[string]any) bool {
		t.Helper()
		values := map[string]any{}
		input["variables"] = values
		for _, step := range steps {
			v, _, err := step.program.Eval(input)
			if err != nil {
				t.Fatalf("evaluate %s: %v", step.name, err)
			}
			values[step.name] = v
		}
		decision, _, err := validation.Eval(input)
		if err != nil || (decision != types.True && decision != types.False) {
			t.Fatalf("expected a boolean decision, got %v (%v)", decision, err)
		}
		return decision == types.True
	}
}

func TestNotificationEventsFence(t *testing.T) {
	admit := notificationFence(t)
	for _, tc := range []struct {
		name  string
		allow bool
	}{
		{"first opt in", true}, {"replace selection", true}, {"clear all", true},
		{"MIG only with patch", true}, {"unscoped administrator", true},
		{"missing patch", false}, {"missing escalate", false}, {"unscoped patch", false},
		{"operator", false}, {"untrusted", false}, {"status", false},
		{"create", false}, {"delete", false}, {"MIG and events", false},
		{"secret", false}, {"hours", false}, {"remove hours", false}, {"introduce hours", false},
		{"other spec", false}, {"labels", false}, {"annotation", false}, {"remove annotation", false},
		{"finalizer", false}, {"owner", false}, {"budget80", false}, {"budget100", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type obj = map[string]any
			oldNotices := obj{"events": []any{"stop_time"}, "expiryNoticeHours": int64(36)}
			oldSpec := obj{"notifications": oldNotices, "mig": obj{"mode": "Static"},
				"maintenanceWebhook": obj{"secret": "original"}}
			old := &unstructured.Unstructured{Object: obj{
				"metadata": obj{"name": "cluster", "generation": int64(4), "annotations": obj{"example.com/kept": "yes"}},
				"spec":     oldSpec,
			}}
			next := old.DeepCopy()
			spec := next.Object["spec"].(obj)
			notices := spec["notifications"].(obj)
			notices["events"] = []any{"expiry_soon", "request_served", "idle_warning"}
			meta := next.Object["metadata"].(obj)
			annotations := meta["annotations"].(obj)
			annotations["opengpuaas.io/trail"] = "[]"
			identity := &user.DefaultInfo{Name: "synthetic", UID: "fixture"}
			info := obj{"extra": obj{"scopes.authorization.openshift.io": []any{"role:opengpuaas-namespace-labeler:*"}}}
			req := obj{"userInfo": info, "operation": "UPDATE"}
			patch, escalate := true, true
			switch tc.name {
			case "first opt in":
				delete(oldSpec, "notifications")
				delete(notices, "expiryNoticeHours")
			case "clear all":
				notices["events"] = []any{}
			case "MIG only with patch", "MIG and events":
				spec["mig"] = obj{"mode": "Dynamic", "technologyPreviewAcknowledged": true}
				if tc.allow {
					spec["notifications"] = oldNotices
					escalate = false
				}
			case "missing patch":
				patch = false
			case "missing escalate":
				escalate = false
			case "unscoped administrator", "unscoped patch":
				delete(info, "extra")
				escalate = tc.allow
			case "operator":
				delete(info, "extra")
				identity.Name, identity.UID = testID.User, testID.UID
				escalate = false
			case "untrusted":
				old.Object["status"] = obj{"untrustedGeneration": int64(4)}
			case "status":
				req["subResource"] = "status"
			case "create":
				req["operation"] = "CREATE"
			case "delete":
				req["operation"] = "DELETE"
			case "secret":
				spec["maintenanceWebhook"] = obj{"secret": "changed"}
			case "hours":
				notices["expiryNoticeHours"] = int64(48)
			case "remove hours":
				delete(notices, "expiryNoticeHours")
			case "introduce hours":
				delete(oldNotices, "expiryNoticeHours")
			case "other spec":
				spec["teamLabel"] = "example.com/changed"
			case "labels":
				meta["labels"] = obj{"extra": "x"}
			case "annotation":
				annotations["example.com/kept"] = "changed"
			case "remove annotation":
				delete(annotations, "example.com/kept")
			case "finalizer":
				meta["finalizers"] = []any{"example.com/changed"}
			case "owner":
				meta["ownerReferences"] = []any{obj{"name": "changed"}}
			case "budget80", "budget100":
				notices["events"] = []any{"idle_warning", tc.name}
			}
			info["username"], info["uid"] = identity.Name, identity.UID
			auth := authorizer.AuthorizerFunc(func(_ context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
				if a.GetNamespace() == "" && a.GetSubresource() == "" && a.IsResourceRequest() {
					switch {
					case patch && a.GetVerb() == "patch" && a.GetAPIGroup() == "opengpuaas.io" && a.GetResource() == "opengpuaas" && a.GetName() == "cluster":
						return authorizer.DecisionAllow, "", nil
					case escalate && a.GetVerb() == "escalate" && a.GetAPIGroup() == "rbac.authorization.k8s.io" && a.GetResource() == "clusterroles" && a.GetName() == "":
						return authorizer.DecisionAllow, "", nil
					}
				}
				return authorizer.DecisionDeny, "", nil
			})
			if got := admit(t, obj{"request": req, "object": next.Object, "oldObject": old.Object,
				"authorizer": library.NewAuthorizerVal(identity, auth)}); got != tc.allow {
				t.Errorf("admitted=%v, want %v", got, tc.allow)
			}
		})
	}
}
