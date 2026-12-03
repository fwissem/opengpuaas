package portal

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTrailKeepsTheLastTwentyEntries(t *testing.T) {
	t.Parallel()
	obj := &metav1.ObjectMeta{}
	for i := range 25 {
		addTrail(obj, trailEntry{At: "2026-12-01T10:00:00Z", By: "root", What: "change " + strings.Repeat("x", i), Generation: int64(i + 1)})
	}
	got := trailOf(obj)
	if len(got) != trailKeep {
		t.Fatalf("%d entries, want %d", len(got), trailKeep)
	}
	if got[0].Generation != 6 || got[len(got)-1].Generation != 25 {
		t.Errorf("generations %d..%d, want 6..25 (the oldest dropped)", got[0].Generation, got[len(got)-1].Generation)
	}
	if n := len(obj.Annotations[annotationTrail]); n >= trailMaxBytes {
		t.Errorf("the annotation is %d bytes, want under %d", n, trailMaxBytes)
	}
}

func TestTrailShortensWhatAndBy(t *testing.T) {
	t.Parallel()
	obj := &metav1.ObjectMeta{}
	addTrail(obj, trailEntry{At: "2026-12-01T10:00:00Z", By: strings.Repeat("b", 500), What: strings.Repeat("é", 500), Generation: 1})
	got := trailOf(obj)
	if len(got) != 1 || len([]rune(got[0].What)) != trailWhatMax || len([]rune(got[0].By)) > trailByMax {
		t.Fatalf("entry %+v: what must be %d characters at most, by %d", got, trailWhatMax, trailByMax)
	}
}

func TestTrailBytesStayUnderTheBoundWithTheLongestEntries(t *testing.T) {
	t.Parallel()
	obj := &metav1.ObjectMeta{}
	for range 40 {
		// A character that JSON writes as six bytes (<) is the worst case.
		addTrail(obj, trailEntry{At: "2026-12-01T10:00:00Z", By: strings.Repeat("<", 500), What: strings.Repeat("<", 500), Generation: 1 << 40})
	}
	if n := len(obj.Annotations[annotationTrail]); n >= trailMaxBytes || len(trailOf(obj)) == 0 {
		t.Fatalf("annotation of %d bytes holding %d entries, want under %d and not empty", n, len(trailOf(obj)), trailMaxBytes)
	}
}

func TestTrailIgnoresAGarbledAnnotation(t *testing.T) {
	t.Parallel()
	obj := &metav1.ObjectMeta{Annotations: map[string]string{annotationTrail: "{not json"}}
	if got := trailOf(obj); len(got) != 0 {
		t.Fatalf("trailOf of garbage: %+v", got)
	}
	addTrail(obj, trailEntry{At: "2026-12-01T10:00:00Z", By: "root", What: "x", Generation: 2})
	if got := trailOf(obj); len(got) != 1 {
		t.Fatalf("after an append: %+v", got)
	}
}

func TestTrailShowsAnEditMadeOutsideThePortal(t *testing.T) {
	t.Parallel()
	obj := &metav1.ObjectMeta{Generation: 3}
	if since, changed := changedOutside(obj); changed || since != "" {
		t.Errorf("a never edited object (generation 3 without a trail) reads as %q, %v; the controller's own writes are not the portal's business", since, changed)
	}
	addTrail(obj, trailEntry{At: "2026-12-01T10:00:00Z", By: "root", What: "x", Generation: 3})
	if _, changed := changedOutside(obj); changed {
		t.Error("generation equal to the last entry's reads as changed outside")
	}
	obj.Generation = 4 // an oc edit moved it
	since, changed := changedOutside(obj)
	if !changed || since != "2026-12-01T10:00:00Z" { // a <time> on the page, to the second
		t.Errorf("changedOutside = %q, %v; want the time of the last entry", since, changed)
	}
}
