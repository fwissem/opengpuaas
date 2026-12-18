package e2e

// No build tag: make test-unit runs these pure helpers' test without a
// cluster; the e2e build uses them to read the cluster's own clock.

import (
	"encoding/json"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// fieldSetAt is the API server's time, to the second, of the last change by
// the manager that owns the field at path (managedFields keys such as
// "f:metadata", "f:labels", "f:<label key>") to any field it owns; false
// when no manager owns it. A time the controller stamped compares with it:
// both are cluster clocks, unlike this machine's (gate f13int-3).
func fieldSetAt(obj metav1.Object, path ...string) (time.Time, bool) {
	for _, e := range obj.GetManagedFields() {
		var node any
		if e.Time == nil || e.FieldsV1 == nil || json.Unmarshal(e.FieldsV1.GetRawBytes(), &node) != nil {
			continue
		}
		owns := true
		for _, key := range path {
			m, _ := node.(map[string]any)
			if node, owns = m[key]; !owns {
				break
			}
		}
		if owns {
			return e.Time.UTC(), true
		}
	}
	return time.Time{}, false
}

// lastWriteAt is the API server's time, to the second, of the object's last
// change by any manager; zero without managedFields.
func lastWriteAt(obj metav1.Object) time.Time {
	var last time.Time
	for _, e := range obj.GetManagedFields() {
		if e.Time != nil && e.Time.Time.After(last) {
			last = e.Time.UTC()
		}
	}
	return last
}

func TestFieldSetAt(t *testing.T) {
	at := func(s string) *metav1.Time {
		tm, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return &metav1.Time{Time: tm}
	}
	fields := metav1.NewFieldsV1
	obj := &metav1.ObjectMeta{ManagedFields: []metav1.ManagedFieldsEntry{
		{Manager: "platform", Time: at("2026-12-18T18:06:40Z"), FieldsV1: fields(`{"f:metadata":{"f:labels":{"f:other":{}}}}`)},
		{Manager: "no-time", FieldsV1: fields(`{"f:metadata":{"f:labels":{"f:team":{}}}}`)},
		{Manager: "broken", Time: at("2026-12-18T18:06:50Z"), FieldsV1: fields(`{"f:metadata":`)},
		{Manager: "e2e", Time: at("2026-12-18T18:06:46Z"), FieldsV1: fields(`{"f:metadata":{"f:labels":{".":{},"f:team":{}}}}`)},
		{Manager: "controller", Time: at("2026-12-18T18:06:48Z"), FieldsV1: fields(`{"f:spec":{"f:intervals":{}}}`)},
	}}
	tests := []struct {
		name   string
		path   []string
		want   string
		wantOK bool
	}{
		{name: "owned label", path: []string{"f:metadata", "f:labels", "f:team"}, want: "2026-12-18T18:06:46Z", wantOK: true},
		{name: "other manager's label", path: []string{"f:metadata", "f:labels", "f:other"}, want: "2026-12-18T18:06:40Z", wantOK: true},
		{name: "label nobody owns", path: []string{"f:metadata", "f:labels", "f:level"}},
		{name: "path through a leaf", path: []string{"f:metadata", "f:labels", "f:team", "f:x"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := fieldSetAt(obj, tt.path...)
			if ok != tt.wantOK || (ok && !got.Equal(at(tt.want).Time)) {
				t.Errorf("fieldSetAt(%v) = %s, %v; want %s, %v", tt.path, got, ok, tt.want, tt.wantOK)
			}
		})
	}
	if got, want := lastWriteAt(obj), at("2026-12-18T18:06:50Z").Time; !got.Equal(want) {
		t.Errorf("lastWriteAt = %s, want %s", got, want)
	}
	if got := lastWriteAt(&metav1.ObjectMeta{}); !got.IsZero() {
		t.Errorf("lastWriteAt of an object without managedFields = %s, want zero", got)
	}
}
