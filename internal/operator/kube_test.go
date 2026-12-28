package operator

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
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
	t.Run("another kind is only applied", func(t *testing.T) {
		server := &bindingServer{}
		if err := NewKube(server, server).Apply(t.Context(), WriteProtection(Identity{}, nil)[0]); err != nil || server.patches != 0 {
			t.Errorf("%v, %d patches", err, server.patches)
		}
	})
}
