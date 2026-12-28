package inventory

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func modelSlice(driver, pool, node string, count int64, models ...string) resourcev1.ResourceSlice {
	s := resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: pool + "-" + node}}
	s.Spec = resourcev1.ResourceSliceSpec{Driver: driver, Pool: resourcev1.ResourcePool{Name: pool, Generation: 1, ResourceSliceCount: count}}
	if node != "" {
		s.Spec.NodeName = ptr.To(node)
	}
	for i, m := range models {
		d := resourcev1.Device{Name: "gpu-" + string(rune('0'+i))}
		if m != "" {
			d.Attributes = map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"model": {StringValue: ptr.To(m)}, "index": {IntValue: ptr.To(int64(i))}}
		}
		s.Spec.Devices = append(s.Spec.Devices, d)
	}
	return s
}

func classSelecting(name string, cel ...string) resourcev1.DeviceClass {
	c := resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: name}}
	for _, e := range cel {
		c.Spec.Selectors = append(c.Spec.Selectors, resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: e}})
	}
	return c
}

func TestNodeModels(t *testing.T) {
	perDevice := modelSlice("gpu", "shared", "", 1, "A", "A")
	perDevice.Spec.PerDeviceNodeSelection = ptr.To(true)
	perDevice.Spec.Devices[0].NodeName = ptr.To("n7")
	older := modelSlice("gpu", "n1", "n1", 1, "OLD")
	older.Name, older.Spec.Pool.Generation = "older", 0
	for _, tc := range []struct {
		name    string
		classes []resourcev1.DeviceClass
		slices  []resourcev1.ResourceSlice
		want    []NodeModel
		wantErr string
	}{
		{name: "nothing published"},
		{
			name:   "one entry for each node and model, in order",
			slices: []resourcev1.ResourceSlice{modelSlice("gpu", "n2", "n2", 1, "A"), modelSlice("gpu", "n1", "n1", 1, "B", "A", "A")},
			want:   []NodeModel{{Model: "A", Node: "n1", Driver: "gpu"}, {Model: "A", Node: "n2", Driver: "gpu"}, {Model: "B", Node: "n1", Driver: "gpu"}},
		},
		{
			name: "a class that selects one card of the node has cards there",
			classes: []resourcev1.DeviceClass{
				classSelecting("second", `device.driver == "gpu"`, `device.attributes["gpu"].index == 1`),
				classSelecting("all"),
				classSelecting("other-driver", `device.driver == "x"`),
				classSelecting("fails-on-the-device", `device.attributes["gpu"].missing == 1`),
			},
			slices: []resourcev1.ResourceSlice{modelSlice("gpu", "n1", "n1", 1, "A", "A"), modelSlice("gpu", "n2", "n2", 1, "A")},
			want:   []NodeModel{{Model: "A", Node: "n1", Driver: "gpu", Classes: []string{"all", "second"}}, {Model: "A", Node: "n2", Driver: "gpu", Classes: []string{"all"}}},
		},
		{
			name:   "cards for several nodes, and one that names its own",
			slices: []resourcev1.ResourceSlice{perDevice},
			want:   []NodeModel{{Model: "A", Driver: "gpu"}, {Model: "A", Node: "n7", Driver: "gpu"}},
		},
		{
			name:   "only the newest generation",
			slices: []resourcev1.ResourceSlice{older, modelSlice("gpu", "n1", "n1", 1, "A")},
			want:   []NodeModel{{Model: "A", Node: "n1", Driver: "gpu"}},
		},
		{
			name:    "a resource pool still being published",
			slices:  []resourcev1.ResourceSlice{modelSlice("gpu", "n1", "n1", 2, "A")},
			wantErr: "still being published",
		},
		{
			name:   "a driver without card models does not count, complete or not",
			slices: []resourcev1.ResourceSlice{modelSlice("nic", "n1", "n1", 2, ""), modelSlice("gpu", "n1", "n1", 1, "A", "")},
			want:   []NodeModel{{Model: "A", Node: "n1", Driver: "gpu"}},
		},
		{
			name:   "two drivers with card models",
			slices: []resourcev1.ResourceSlice{modelSlice("gpu", "n1", "n1", 1, "A"), modelSlice("other-gpu", "n2", "n2", 1, "B")},
			want:   []NodeModel{{Model: "A", Node: "n1", Driver: "gpu"}, {Model: "B", Node: "n2", Driver: "other-gpu"}},
		},
		{
			name:    "two drivers for one model on one node, each with its own classes",
			classes: []resourcev1.DeviceClass{classSelecting("one", `device.driver == "gpu"`)},
			slices:  []resourcev1.ResourceSlice{modelSlice("other-gpu", "n1", "n1", 1, "A"), modelSlice("gpu", "n1", "n1", 1, "A")},
			want:    []NodeModel{{Model: "A", Node: "n1", Driver: "gpu", Classes: []string{"one"}}, {Model: "A", Node: "n1", Driver: "other-gpu"}},
		},
		{
			name:    "a selector that does not compile",
			classes: []resourcev1.DeviceClass{classSelecting("broken", "device.")},
			wantErr: "device class broken",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NodeModels(t.Context(), tc.classes, tc.slices, "model")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || got != nil {
					t.Fatalf("%v, %v; want an error with %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

// TestNodeModelsCancelled: a look cut short is no answer. A selector that was
// not evaluated is not one that matches nothing.
func TestNodeModelsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err := NodeModels(ctx, []resourcev1.DeviceClass{classSelecting("all")}, []resourcev1.ResourceSlice{modelSlice("gpu", "n1", "n1", 1, "A")}, "model")
	if !errors.Is(err, context.Canceled) || got != nil {
		t.Errorf("%+v, %v; want only the error of the context", got, err)
	}
}

// TestTrySelector: the selector of a pool is tried on every device of its
// driver, as the scheduler meets them all.
func TestTrySelector(t *testing.T) {
	const byModel = `device.driver == "gpu" && "model" in device.attributes["gpu"] && device.attributes["gpu"].model == "A"`
	number := modelSlice("gpu", "n2", "n2", 1, "A")
	number.Spec.Devices[0].Attributes["model"] = resourcev1.DeviceAttribute{IntValue: ptr.To(int64(7))}
	older := number
	older.Name, older.Spec.Pool = "older", resourcev1.ResourcePool{Name: "n1", Generation: 0, ResourceSliceCount: 1}
	good := modelSlice("gpu", "n1", "n1", 1, "A", "")
	for _, tc := range []struct {
		name, cel string
		slices    []resourcev1.ResourceSlice
		wantErr   string
	}{
		{"a card, and a device without the attribute", byModel, []resourcev1.ResourceSlice{good}, ""},
		{"without the test for the attribute", `device.attributes["gpu"].model == "A"`, []resourcev1.ResourceSlice{good}, "device gpu-1 of resource pool n1"},
		{"a number for a name", byModel, []resourcev1.ResourceSlice{number}, "selects none"},
		{"a number for a name beside a good card: no error, not selected", byModel, []resourcev1.ResourceSlice{good, number}, ""},
		{"an older generation and another driver do not count", byModel, []resourcev1.ResourceSlice{good, older, modelSlice("other", "n2", "n2", 2, "A")}, ""},
		{"no card", byModel, []resourcev1.ResourceSlice{modelSlice("gpu", "n1", "n1", 1, "B")}, "selects none"},
		{"still being published", byModel, []resourcev1.ResourceSlice{modelSlice("gpu", "n1", "n1", 2, "A")}, "still being published"},
		{"not a selector", "device.", []resourcev1.ResourceSlice{good}, "device class c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			class := classSelecting("c", tc.cel)
			err := TrySelector(t.Context(), &class, tc.slices, "gpu")
			if (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("%v, want %q", err, tc.wantErr)
			}
		})
	}
}

// TestBeingPublished: who still publishes is told, not only that somebody does.
func TestBeingPublished(t *testing.T) {
	for _, node := range []string{"n1", ""} {
		_, err := NodeModels(t.Context(), nil, []resourcev1.ResourceSlice{modelSlice("gpu", "pool", node, 2, "A")}, "model")
		var being *BeingPublishedError
		if !errors.As(err, &being) || being.Driver != "gpu" || being.Pool != "pool" || being.Node != node {
			t.Errorf("node %q: %v", node, err)
		}
	}
}
