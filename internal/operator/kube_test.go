package operator

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// bindingServer is an API server with one binding whose validationActions
// somebody else wrote. As the real one, it joins them with what is applied, and
// refuses Deny beside Warn. The real one is asked in the envtest suite
// (TestForeignBindingActionsTakenOut).
type bindingServer struct {
	client.Client
	actions  []any // nil: there is no binding
	patchErr error
	patches  int
}

func (s *bindingServer) Patch(_ context.Context, obj client.Object, patch client.Patch, _ ...client.PatchOption) error {
	s.patches++
	if s.patchErr != nil {
		return s.patchErr
	}
	if s.actions == nil {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "validatingadmissionpolicybindings"}, obj.GetName())
	}
	body, err := patch.Data(obj)
	if err != nil {
		return err
	}
	var ops []struct {
		Op, Path string
		Value    map[string]any
	}
	if patch.Type() != types.JSONPatchType || json.Unmarshal(body, &ops) != nil || len(ops) != 1 || ops[0].Op != "replace" || ops[0].Path != "/spec" {
		return errors.New("not one replacement of the spec: " + string(body))
	}
	s.actions, _, _ = unstructured.NestedSlice(ops[0].Value, "validationActions")
	return nil
}

func (s *bindingServer) Apply(_ context.Context, obj runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
	body, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	var u unstructured.Unstructured
	if err := json.Unmarshal(body, &u.Object); err != nil {
		return err
	}
	joined := slices.Clone(s.actions)
	applied, _, _ := unstructured.NestedSlice(u.Object, "spec", "validationActions")
	for _, a := range applied {
		if !slices.Contains(joined, a) {
			joined = append(joined, a)
		}
	}
	if slices.Contains(joined, any("Deny")) && slices.Contains(joined, any("Warn")) {
		return apierrors.NewInvalid(schema.GroupKind{Kind: u.GetKind()}, u.GetName(), nil)
	}
	s.actions = joined
	return nil
}

func TestApplyTakesForeignActionsOutOfABinding(t *testing.T) {
	binding := WriteProtection(Identity{User: "operator", UID: "uid"}, nil)[1]
	for name, live := range map[string][]any{
		"Warn":           {"Warn"},
		"Audit":          {"Audit"},
		"Warn and Audit": {"Warn", "Audit"},
		"Warn, Deny":     {"Warn", "Deny"},
		"Audit, Deny":    {"Audit", "Deny"},
		"Deny":           {"Deny"},
		"no binding":     nil,
	} {
		t.Run(name, func(t *testing.T) {
			server := &bindingServer{actions: live}
			if err := NewKube(server, server).Apply(t.Context(), binding); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(server.actions, []any{"Deny"}) {
				t.Errorf("validationActions %v, want [Deny]", server.actions)
			}
		})
	}
	t.Run("a failed patch is said", func(t *testing.T) {
		failed := errors.New("no answer")
		server := &bindingServer{actions: []any{"Audit"}, patchErr: failed}
		if err := NewKube(server, server).Apply(t.Context(), binding); !errors.Is(err, failed) {
			t.Errorf("%v, want %v", err, failed)
		}
	})
	t.Run("another kind is only applied, and so is the policy of the OpenGPUaaS", func(t *testing.T) {
		other := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "x"}}}
		for _, u := range []*unstructured.Unstructured{other, WriteProtection(Identity{}, nil)[0]} {
			server := &bindingServer{}
			if err := NewKube(server, server).Apply(t.Context(), u); err != nil || server.patches != 0 {
				t.Errorf("%s: %v, %d patches", u.GetKind(), err, server.patches)
			}
		}
	})
}

// policyServer is an API server with one policy. As the real one, it keeps the
// conditions that somebody else wrote through an apply, refuses a write on
// another version than its own, and gives a new one for each change. The real
// one is asked in the envtest suite (testForeignConditions).
type policyServer struct {
	client.Client
	version    int
	conditions []any
}

func (s *policyServer) stale(name, version string) error {
	if version == "" || version == strconv.Itoa(s.version) {
		return nil
	}
	return apierrors.NewConflict(schema.GroupResource{Resource: "validatingadmissionpolicies"}, name, errors.New("changed"))
}

func (s *policyServer) Patch(_ context.Context, obj client.Object, patch client.Patch, _ ...client.PatchOption) error {
	body, err := patch.Data(obj)
	if err != nil {
		return err
	}
	var ops []struct {
		Op, Path string
		Value    any
	}
	if err := json.Unmarshal(body, &ops); err != nil {
		return err
	}
	for _, op := range ops {
		switch op.Path {
		case "/metadata/resourceVersion":
			if err := s.stale(obj.GetName(), op.Value.(string)); err != nil {
				return err
			}
		case "/spec":
			conditions, _, _ := unstructured.NestedSlice(op.Value.(map[string]any), "matchConditions")
			if !reflect.DeepEqual(conditions, s.conditions) {
				s.version, s.conditions = s.version+1, conditions
			}
		}
	}
	obj.SetResourceVersion(strconv.Itoa(s.version))
	return nil
}

func (s *policyServer) Apply(_ context.Context, obj runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
	body, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	var u unstructured.Unstructured
	if err := json.Unmarshal(body, &u.Object); err != nil {
		return err
	}
	return s.stale(u.GetName(), u.GetResourceVersion())
}

func TestApplyTakesForeignConditionsOutOfAPolicy(t *testing.T) {
	never := []any{map[string]any{"name": "never", "expression": "false"}}
	policy := func(version string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": vapGVK.GroupVersion().String(), "kind": vapGVK.Kind,
			"metadata": map[string]any{"name": "a-policy", "resourceVersion": version}, "spec": map[string]any{"failurePolicy": "Fail"},
		}}
	}
	for _, version := range []string{"", "7"} {
		server := &policyServer{version: 7, conditions: never}
		u := policy(version)
		if err := NewKube(server, server).Apply(t.Context(), u); err != nil || len(server.conditions) > 0 {
			t.Errorf("on the version %q: %v, the conditions %v", version, err, server.conditions)
		}
		if u.GetResourceVersion() != version {
			t.Errorf("the rendered policy has the version %q now, had %q", u.GetResourceVersion(), version)
		}
	}
	// A policy that holds pool names was changed since they were read.
	server := &policyServer{version: 8, conditions: never}
	if err := NewKube(server, server).Apply(t.Context(), policy("7")); !apierrors.IsConflict(err) || len(server.conditions) == 0 {
		t.Errorf("on an old version: %v, the conditions %v; want a conflict and nothing written", err, server.conditions)
	}
}
