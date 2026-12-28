package pools

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// TestPoolNamesText: what is written is read back, and one bad entry makes
// the whole list unreadable.
func TestPoolNamesText(t *testing.T) {
	for _, names := range [][]UsedPoolName{nil, {{Name: "hand"}, {Name: "a", UID: "u", Model: "NVIDIA A100-SXM4-80GB", Driver: "gpu.nvidia.com"}, {Name: "b", UID: "v", Model: "m"}}} {
		text, err := UsedPoolNamesText(names)
		if err != nil {
			t.Fatal(err)
		}
		if len(names) == 0 && text != "[]" {
			t.Errorf("no names are written as %q, want an explicit empty list", text)
		}
		got, err := ParseUsedPoolNames(text)
		if err != nil || len(got) != len(names) {
			t.Errorf("%q: %+v, %v, want %+v", text, got, err, names)
		}
		for _, n := range names {
			if !slices.Contains(got, n) {
				t.Errorf("%q lost %+v", text, n)
			}
		}
	}
	for _, text := range []string{
		"", " ", "x", "null", "{}", `["a"]`, "[", "[]x", "[][]", `[{}]`, `[null]`, `[{"name":""}]`, `[{"name":"a"},{"uid":"u"}]`,
		`[{"name":"a","new":1}]`, `[{"name":"a","driver":1}]`, `[{"name":1}]`, `[{"name":"a"},`, `[{"name":"` + strings.Repeat("a", 254) + `"}]`,
	} {
		if got, err := ParseUsedPoolNames(text); err == nil || got != nil {
			t.Errorf("%q is read as %+v, %v", text, got, err)
		}
	}
	// The limit of all annotations of an object is 256 KiB.
	var longest []UsedPoolName
	for i := range MaxUsedPoolNames {
		longest = append(longest, UsedPoolName{Name: fmt.Sprintf("%03d", i) + strings.Repeat("a", 250), UID: types.UID(strings.Repeat("u", 36)), Model: strings.Repeat("m", 64), Driver: strings.Repeat("d", 63)})
	}
	if text, err := UsedPoolNamesText(longest); err != nil || len(text) > 128<<10 || len(text) < 90<<10 {
		t.Errorf("%d bytes, %v: want less than half the room of an object", len(text), err)
	}
}

// TestUsedNamesJoined: the two copies are joined by name and UID. What only
// one of two entries knows is kept; what they say differently stays as two
// entries, for the reader to see.
func TestUsedNamesJoined(t *testing.T) {
	entry := func(uid, model, driver string) UsedPoolName {
		return UsedPoolName{Name: "a", UID: types.UID(uid), Model: model, Driver: driver}
	}
	type list = []UsedPoolName
	for _, tc := range []struct {
		name                  string
		policy, binding, want list
	}{
		{"the same", list{entry("1", "m", "d")}, list{entry("1", "m", "d")}, list{entry("1", "m", "d")}},
		{"the driver only on the binding", list{entry("1", "m", "")}, list{entry("1", "m", "d")}, list{entry("1", "m", "d")}},
		{"the driver only on the policy", list{entry("1", "m", "d")}, list{entry("1", "m", "")}, list{entry("1", "m", "d")}},
		{"no driver at all", list{entry("1", "m", "")}, list{entry("1", "m", "")}, list{entry("1", "m", "")}},
		{"two drivers", list{entry("1", "m", "d")}, list{entry("1", "m", "e")}, list{entry("1", "m", "d"), entry("1", "m", "e")}},
		{"two drivers and none", list{entry("1", "m", "d"), entry("1", "m", "e")}, list{entry("1", "m", "")}, list{entry("1", "m", "d"), entry("1", "m", "e")}},
		{"two models", list{entry("1", "m", "d")}, list{entry("1", "n", "")}, list{entry("1", "m", "d"), entry("1", "n", "")}},
		{"two UIDs", list{entry("1", "m", "d")}, list{entry("2", "m", "")}, list{entry("1", "m", "d"), entry("2", "m", "")}},
		{"a hand-made entry beside", list{{Name: "a"}}, list{entry("1", "m", "d")}, list{{Name: "a"}, entry("1", "m", "d")}},
		{"another name with the same UID", list{{Name: "b", UID: "1"}}, list{entry("1", "m", "d")}, list{{Name: "b", UID: "1"}, entry("1", "m", "d")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			carrier := func(names list) *unstructured.Unstructured {
				text, err := UsedPoolNamesText(names)
				if err != nil {
					t.Fatal(err)
				}
				u := &unstructured.Unstructured{Object: map[string]any{}}
				u.SetAnnotations(map[string]string{AnnotationUsedPoolNames: text})
				return u
			}
			got := ReadUsedPoolNames(carrier(tc.policy), carrier(tc.binding))
			if !got.Found || got.Garbled || !slices.Equal(got.Used, tc.want) {
				t.Errorf("%+v, want %+v", got, tc.want)
			}
		})
	}
}
