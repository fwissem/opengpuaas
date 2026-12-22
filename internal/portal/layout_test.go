package portal

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
)

// The layout of the portal is measured in a browser (TestJourneyLayout, part
// of make journeys) and held to layoutFile here. A page is as high as
// layoutScreens at most, in screens of 1366 x 768, or as high as the file
// allows it by name; a fault of a page is one the file names. Both lists may
// only shrink: a page well under its limit, or a fault that is gone, fails
// until the file says so.
const (
	layoutFile    = "testdata/layout.json"
	layoutScreens = 2.0
	// layoutSlack is what fonts and form fields of another system may add.
	layoutSlack = 0.03
	// layoutStale is how far under its limit a page may stay.
	layoutStale = 0.1
)

// layoutReport is what test/workflows/layout.mjs measured, and the form of
// layoutFile: there, the limits and the known faults.
type layoutReport struct {
	Screens map[string]float64 `json:"screens"`
	Faults  []string           `json:"faults"`
}

func readLayout(path string) (layoutReport, error) {
	var r layoutReport
	raw, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(raw, &r)
}

// layoutProblems holds the measured pages to the known limits and faults.
func layoutProblems(got, known layoutReport) []string {
	var out []string
	say := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	if len(got.Screens) == 0 {
		say("no page was measured")
	}
	for _, page := range slices.Sorted(maps.Keys(got.Screens)) {
		height := got.Screens[page]
		limit, named := known.Screens[page]
		switch {
		case !named && height > layoutScreens:
			say("%s is %.1f screens high, above %.1f", page, height, layoutScreens)
		case named && height > limit*(1+layoutSlack):
			say("%s is %.1f screens high, above its limit %.1f", page, height, limit)
		case named && height <= layoutScreens:
			say("%s is %.1f screens high: take its limit %.1f out of %s", page, height, limit, layoutFile)
		case named && height < limit*(1-layoutStale):
			say("%s is %.1f screens high: lower its limit %.1f in %s", page, height, limit, layoutFile)
		}
	}
	for _, page := range slices.Sorted(maps.Keys(known.Screens)) {
		if _, ok := got.Screens[page]; !ok {
			say("%s has a limit and was not measured", page)
		}
	}
	for _, fault := range linesMissing(got.Faults, known.Faults) {
		say("a new fault: %s", fault)
	}
	for _, fault := range linesMissing(known.Faults, got.Faults) {
		say("no longer a fault, take it out of %s: %s", layoutFile, fault)
	}
	return out
}

func TestLayoutProblems(t *testing.T) {
	t.Parallel()
	known := layoutReport{Screens: map[string]float64{"pools": 100}, Faults: []string{"home, 1366: a broken word: Ready"}}
	for _, tt := range []struct {
		name    string
		screens map[string]float64
		faults  []string
		want    string // "" for a pass
	}{
		{"as known", map[string]float64{"pools": 100, "home": 2}, known.Faults, ""},
		{"another system's fonts", map[string]float64{"pools": 102.9}, known.Faults, ""},
		{"nothing measured", nil, known.Faults, "no page was measured"},
		{"a page grew over two screens", map[string]float64{"pools": 100, "home": 2.1}, known.Faults, "home is 2.1 screens high, above 2.0"},
		{"a page grew over its limit", map[string]float64{"pools": 104}, known.Faults, "above its limit 100.0"},
		{"a page got shorter", map[string]float64{"pools": 50}, known.Faults, "lower its limit"},
		{"a page got short", map[string]float64{"pools": 1.5}, known.Faults, "take its limit 100.0 out"},
		{"a page is gone", map[string]float64{"home": 1}, known.Faults, "pools has a limit and was not measured"},
		{"a new fault", map[string]float64{"pools": 100}, append(slices.Clone(known.Faults), "pools, 910: scrolls sideways"), "a new fault: pools, 910"},
		{"a fault gone", map[string]float64{"pools": 100}, nil, "no longer a fault"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := strings.Join(layoutProblems(layoutReport{Screens: tt.screens, Faults: tt.faults}, known), "\n")
			if tt.want == "" && got != "" || !strings.Contains(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// TestLayoutFile: the limits are above what every page may have, and name
// pages that exist.
func TestLayoutFile(t *testing.T) {
	t.Parallel()
	known, err := readLayout(layoutFile)
	if err != nil {
		t.Fatal(err)
	}
	for page, limit := range known.Screens {
		if limit <= layoutScreens {
			t.Errorf("%s: a limit of %.1f is no exception to %.1f", page, limit, layoutScreens)
		}
	}
	if !slices.IsSorted(known.Faults) {
		t.Error("the faults are not sorted")
	}
}
