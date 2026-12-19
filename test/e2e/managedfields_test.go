package e2e

// No build tag: make test-unit runs these pure helpers' test without a
// cluster; the e2e build uses them to read the cluster's own clock.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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

// serverDate is the Date header of a GET of url, whatever the answer: the
// server's clock, to the second. For the API server it is the clock of
// managedFields and object timestamps, unlike this machine's (E74).
func serverDate(ctx context.Context, c *http.Client, url string) (time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return time.Time{}, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return time.Time{}, err
	}
	defer resp.Body.Close()
	date, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return time.Time{}, fmt.Errorf("the date of %s: %w", url, err)
	}
	return date.UTC(), nil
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

func TestServerDate(t *testing.T) {
	dated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Date", "Fri, 18 Dec 2026 18:06:47 GMT")
		w.WriteHeader(http.StatusUnauthorized) // the date counts whatever the answer
	}))
	defer dated.Close()
	got, err := serverDate(t.Context(), dated.Client(), dated.URL+"/version")
	if want := time.Date(2026, 12, 18, 18, 6, 47, 0, time.UTC); err != nil || !got.Equal(want) {
		t.Errorf("serverDate = %s, %v; want %s", got, err, want)
	}

	undated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header()["Date"] = nil // net/http then sends none
	}))
	defer undated.Close()
	if got, err := serverDate(t.Context(), undated.Client(), undated.URL); err == nil {
		t.Errorf("serverDate without a Date header = %s, want an error", got)
	}

	if got, err := serverDate(t.Context(), dated.Client(), "http://127.0.0.1:1/version"); err == nil {
		t.Errorf("serverDate of a closed port = %s, want an error", got)
	}
}
