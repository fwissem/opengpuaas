package pools

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"
)

// driverCards are cards of cardA, one entry for each "driver/node".
func driverCards(where ...string) []PublishedCards {
	var out []PublishedCards
	for _, w := range where {
		driver, node, _ := strings.Cut(w, "/")
		out = append(out, PublishedCards{Model: cardA, Node: node, Driver: driver})
	}
	return out
}

func wantMessage(t *testing.T, when string, v PoolClassVerdict, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(v.Message, part) {
			t.Errorf("%s: message %q does not say %q", when, v.Message, part)
		}
	}
}

// TestJudgePoolClassesDriver: a new pool needs one driver for its model, and
// keeps it: afterwards only its cards count (scenarios 14 and 15 of part 4c).
func TestJudgePoolClassesDriver(t *testing.T) {
	const yes, waits = ReasonPoolAccepted + " n1", ReasonPoolModelNotPublished + " n1 accepted=true"
	t.Run("first acceptance", func(t *testing.T) {
		for name, nodes := range map[string]string{"every node": every, "chosen nodes of one driver": "n1"} {
			t.Run(name, func(t *testing.T) {
				w := newPoolWorld()
				w.in.Published = driverCards("d/n1", "e/n2")
				w.create("a", cardA, nodes)
				j := w.judge()
				checkOutcome(t, "two drivers", outcome(j), map[string]string{"a": "ModelFromTwoDrivers nothing"})
				wantMessage(t, "two drivers", verdictOf(t, j, "a"), "Two GPU drivers publish this card model. Remove one of them first.")
				if len(j.Note) != 0 {
					t.Errorf("noted %v", j.Note)
				}
				w.in.Published = driverCards("e/n2")
				j = w.judge()
				checkOutcome(t, "one of them left", outcome(j), map[string]string{"a": ReasonPoolAccepted + " " + nodes})
				if len(j.Note) != 1 || j.Note[0].Driver != "e" {
					t.Errorf("noted %+v, want driver e", j.Note)
				}
			})
		}
	})
	t.Run("a selector that does not work", func(t *testing.T) {
		w := newPoolWorld()
		w.in.Published = driverCards("d/n1", "d/n2")
		w.in.Published[1].NoSelector = "device gpu-0: a number"
		w.create("a", cardA, "n1")
		j := w.judge()
		checkOutcome(t, "new", outcome(j), map[string]string{"a": "ModelNotSelectable nothing"})
		wantMessage(t, "new", verdictOf(t, j, "a"), "driver d", "device gpu-0: a number")
		if len(j.Note) != 0 {
			t.Errorf("noted %v", j.Note)
		}
		w.in.Published[1].NoSelector = ""
		checkOutcome(t, "corrected", outcome(w.judge()), map[string]string{"a": yes})
		w.in.Published[0].NoSelector = "device gpu-1: a number"
		checkOutcome(t, "in use: it is only tried once", outcome(w.judge()), map[string]string{"a": yes})
	})
	t.Run("in use", func(t *testing.T) {
		w := newPoolWorld()
		w.in.Published = driverCards("d/n1")
		w.create("a", cardA, "n1")
		w.judge()
		second := driverCards("d/n1", "e/n1")
		second[1].HandMadePools = []string{"hand"}
		for _, step := range []struct {
			name      string
			published []PublishedCards
			want      string
		}{
			{"a second driver comes, with cards of a hand-made pool", second, yes},
			{"only the second driver is left", driverCards("e/n1"), "DriverChanged n1"},
			{"on another node too", driverCards("e/n9"), "DriverChanged n1"},
			{"nobody publishes the model", nil, waits},
			{"the driver is back", driverCards("d/n1"), yes},
		} {
			w.in.Published = step.published
			j := w.judge()
			checkOutcome(t, step.name, outcome(j), map[string]string{"a": step.want})
			if strings.HasPrefix(step.want, "DriverChanged") {
				wantMessage(t, step.name, verdictOf(t, j, "a"), "The cards of this pool are now published by driver e, not d. The pool gives nothing new. "+
					"Bring d back, or remove the pool and make a new one.")
			}
		}
		w.in.Published = driverCards("e/n1", "e/n2")
		w.edit("a", "n1", "n2")
		checkOutcome(t, "edited meanwhile", outcome(w.judge()), map[string]string{"a": "DriverChanged n1"})
		w.create("b", cardA, "n1")
		checkOutcome(t, "its nodes stay its own", outcome(w.judge()), map[string]string{"a": "DriverChanged n1", "b": ReasonPoolNodeTaken + " nothing"})
	})
	t.Run("stopped between the name and the verdict, then a second driver comes", func(t *testing.T) {
		w := newPoolWorld()
		w.in.Published = driverCards("d/n1")
		w.create("a", cardA, "n1")
		w.write(JudgePoolClasses(w.in), 1)
		w.in.Published = driverCards("d/n1", "e/n1")
		w.in.Published[0].NoSelector = "x"
		checkOutcome(t, "the noted driver counts", outcome(w.judge()), map[string]string{"a": yes})
	})
	t.Run("the driver is not known", func(t *testing.T) {
		for name, used := range map[string][]UsedPoolName{
			"not noted":     {{Name: "a", UID: "uid-1", Model: cardA}},
			"two different": {{Name: "a", UID: "uid-1", Model: cardA, Driver: "d"}, {Name: "a", UID: "uid-1", Model: cardA, Driver: "x"}},
		} {
			w := newPoolWorld()
			w.in.Published = driverCards("d/n1", "e/n1")
			w.create("a", cardA, "n1")
			w.in.Used = used
			checkOutcome(t, name, outcome(w.judge()), map[string]string{"a": yes})
			w.in.Published = driverCards("e/n1")
			checkOutcome(t, name+", one driver left", outcome(w.judge()), map[string]string{"a": yes})
		}
	})
}

// TestJudgePoolClassesReadiness: the DeviceClass is one more input of the one
// verdict (scenario 19a). Any other objection wins over it, and it wins over
// cards that are away.
func TestJudgePoolClassesReadiness(t *testing.T) {
	preparing := PoolReadiness{Reason: "Preparing", Message: "being prepared"}
	warned := PoolReadiness{Ready: true, Reason: ReasonUnprotectedDeviceClasses, Message: "class x can give the cards"}
	inUse := func() *poolWorld {
		w := newPoolWorld()
		w.create("a", cardA, "n1")
		w.judge()
		return w
	}
	for _, tc := range []struct {
		name  string
		ready *PoolReadiness // nil: the pool is missing in the answer
		cards bool
		edit  func(*poolWorld)
		want  string
	}{
		{"ready", &PoolReadiness{Ready: true}, true, nil, ReasonPoolAccepted + " n1"},
		{"ready, with a warning", &warned, true, nil, ReasonUnprotectedDeviceClasses + " n1 accepted=true"},
		{"not ready", &preparing, true, nil, "Preparing n1"},
		{"nothing said about it", nil, true, nil, "Preparing n1"},
		{"cards away, ready", &PoolReadiness{Ready: true}, false, nil, ReasonPoolModelNotPublished + " n1 accepted=true"},
		{"cards away, ready with a warning", &warned, false, nil, ReasonPoolModelNotPublished + " n1 accepted=true"},
		{"cards away, not ready", &preparing, false, nil, "Preparing n1"},
		{"refused edit, ready", &PoolReadiness{Ready: true}, true, func(w *poolWorld) { w.class("a").Spec.Model = cardB }, ReasonPoolModelChanged + " n1"},
		{"refused edit, not ready", &preparing, true, func(w *poolWorld) { w.class("a").Spec.Model = cardB }, ReasonPoolModelChanged + " n1"},
		{"cards away and an edit, ready", &PoolReadiness{Ready: true}, false, func(w *poolWorld) { w.edit("a", "n2") }, ReasonPoolModelNotPublished + " n1"},
		{"being deleted, ready", &PoolReadiness{Ready: true}, true, func(w *poolWorld) { w.remove("a") }, ReasonPoolBeingRemoved + " n1"},
		{"written unprotected, ready", &PoolReadiness{Ready: true}, true, func(w *poolWorld) { w.gap() }, ReasonPoolUnprotectedWrite + " n1"},
		{"reviewed, not ready", &preparing, true, func(w *poolWorld) {
			w.gap()
			w.judge()
			w.review("a")
		}, "Preparing n1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := inUse()
			if tc.edit != nil {
				tc.edit(w)
			}
			w.in.Readiness = map[types.UID]PoolReadiness{}
			if tc.ready != nil {
				w.in.Readiness["uid-1"] = *tc.ready
			}
			if !tc.cards {
				w.in.Published = nil
			}
			j := w.judge()
			checkOutcome(t, "", outcome(j), map[string]string{"a": tc.want})
			if verdictOf(t, j, "a").Message == "" {
				t.Error("no message")
			}
		})
	}
	t.Run("a new pool gets its nodes before it is ready", func(t *testing.T) {
		w := newPoolWorld()
		w.in.Readiness = map[types.UID]PoolReadiness{"uid-1": preparing}
		w.create("a", cardA, "n1")
		checkOutcome(t, "first look", outcome(w.judge()), map[string]string{"a": "Preparing n1"})
		w.in.Readiness["uid-1"] = PoolReadiness{Ready: true}
		checkOutcome(t, "ready", outcome(w.judge()), map[string]string{"a": ReasonPoolAccepted + " n1"})
	})
}

// TestJudgePoolClassesBeingPublished: while cards are still being published a
// new pool says so, one in use keeps what it says, and nothing is noted
// (follow-up "One node that stays half published stops every verdict").
func TestJudgePoolClassesBeingPublished(t *testing.T) {
	const text = "Driver d is publishing the cards of node n2."
	w := newPoolWorld()
	w.in.HandMade = []string{"hand"}
	for i, name := range []string{"used", "edited", "model"} {
		w.create(name, cardA, fmt.Sprintf("n%d", i+1))
	}
	w.judge()
	w.edit("edited", "n2", "n4")
	w.class("model").Spec.Model = cardB
	w.create("new", cardA, "n4")
	w.create("hand", cardA, "n4")
	w.create("taken", cardA, "n1")
	w.in.HandMade = append(w.in.HandMade, "late")
	w.in.BeingPublished = text
	j := w.judge()
	checkOutcome(t, "half published", outcome(j), map[string]string{
		"model": ReasonPoolModelChanged + " n3", "new": "CardsBeingPublished nothing", "hand": ReasonPoolNameTaken + " nothing", "taken": ReasonPoolNodeTaken + " nothing",
	})
	v := verdictOf(t, j, "new")
	wantMessage(t, "half published", v, text)
	if !v.Unknown || verdictOf(t, j, "hand").Unknown {
		t.Errorf("Unknown must be said of new only: %+v", j.Verdicts)
	}
	if len(j.Note) != 0 {
		t.Errorf("noted %v", j.Note)
	}
	w.in.Used = nil
	if j := w.judge(); len(j.Note) != 0 {
		t.Errorf("without the names: noted %v", j.Note)
	}
}

// TestJudgePoolClassesOwnDeviceClass: a DeviceClass is the operator's for the
// pool only with the UID that is noted with the name.
func TestJudgePoolClassesOwnDeviceClass(t *testing.T) {
	const foreign = "A DeviceClass with this name exists and was not made by OpenGPUaaS; a GPU driver or another product may own it. For a new pool choose another name; the name shown to users can stay the same. " +
		"Delete the DeviceClass only when you know that nothing uses it."
	for _, tc := range []struct {
		name string
		uid  types.UID
		used []UsedPoolName
		want string
	}{
		{"made by somebody else, or without a UID", "", nil, ReasonPoolNameTaken},
		{"another UID", "uid-9", nil, ReasonPoolNameTaken},
		{"the right UID, but the name is not noted", "uid-1", nil, ReasonPoolNameTaken},
		{"the right UID", "uid-1", []UsedPoolName{{Name: "a", UID: "uid-1", Model: cardA}}, ReasonPoolAccepted},
		{"of an older pool", "uid-0", []UsedPoolName{{Name: "a", UID: "uid-0", Model: cardA}}, ReasonPoolNameUsedBefore},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPoolWorld()
			w.create("a", cardA, "n1")
			w.in.DeviceClasses, w.in.Used, w.in.UsedListFound = map[string]types.UID{"a": tc.uid}, tc.used, true
			v := verdictOf(t, w.judge(), "a")
			if v.Reason != tc.want {
				t.Fatalf("%s (%s), want %s", v.Reason, v.Message, tc.want)
			}
			if tc.want == ReasonPoolNameTaken {
				wantMessage(t, "", v, foreign)
			}
		})
	}
	t.Run("the names are noted again", func(t *testing.T) {
		w := newPoolWorld()
		w.create("a", cardA, "n1")
		w.judge()
		w.in.Used, w.in.DeviceClasses = nil, map[string]types.UID{"a": "uid-1"}
		checkOutcome(t, "", outcome(w.judge()), map[string]string{"a": ReasonPoolAccepted + " n1"})
	})
	t.Run("in the lists of the install", func(t *testing.T) {
		w := newPoolWorld()
		w.create("used", cardA, "n1")
		w.judge()
		w.create("new", cardA, "n2")
		w.in.Listed = []string{"new", "used"}
		j := w.judge()
		checkOutcome(t, "", outcome(j), map[string]string{"used": ReasonPoolAccepted + " n1", "new": ReasonPoolNameTaken + " nothing"})
		wantMessage(t, "", verdictOf(t, j, "new"), "protected")
	})
}

// TestSwitchOrphanAndNewClass: a new pool class with the name of an orphan
// does not get its DeviceClass, and the list does not contradict itself.
func TestSwitchOrphanAndNewClass(t *testing.T) {
	w := newPoolWorld()
	w.create("a", cardA, "n1")
	w.in.DeviceClasses = map[string]types.UID{"a": "uid-old", "b": "uid-older"}
	w.in.UsedListFound, w.in.NoUsedList = false, false // confirmed
	j := w.judge()
	if v := verdictOf(t, j, "a"); v.Accepted || v.Nodes != nil || v.Reason != ReasonPoolNameUsedBefore {
		t.Errorf("%+v", v)
	}
	if want := []UsedPoolName{{Name: "a", UID: "uid-old"}, {Name: "b", UID: "uid-older"}}; !slices.Equal(j.Note, want) {
		t.Errorf("noted %+v, want %+v", j.Note, want)
	}
	w.in.NoUsedList = true
	if j := w.judge(); !j.NamesLost || len(j.Note) > 0 {
		t.Errorf("not confirmed: %+v", j)
	}
}
