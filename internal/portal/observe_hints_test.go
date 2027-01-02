package portal

import (
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// controllerReasons are the values of every reason constant of the
// controller's code: those of the api package and its own events.
func controllerReasons(t *testing.T) []string {
	t.Helper()
	hasPrefix := func(prefixes ...string) func(string) bool {
		return func(name string) bool {
			return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(name, p) })
		}
	}
	found := map[string]bool{}
	for _, v := range stringConsts(t, "../../api/v1alpha1", hasPrefix("Reason", "PoolReason", "MIGReason", "Event")) {
		found[v] = true
	}
	for _, v := range stringConsts(t, "../controller", hasPrefix("event", "Event", "reason", "Reason")) {
		found[v] = true
	}
	if len(found) < 100 {
		t.Fatalf("found only %d reasons in the source: the scan is broken", len(found))
	}
	return slices.Sorted(maps.Keys(found))
}

// observeReasons are the problems the portal finds itself.
func observeReasons(t *testing.T) []string {
	t.Helper()
	consts := stringConsts(t, ".", func(n string) bool { return strings.HasPrefix(n, "problem") })
	// The sentences of the inventory (problem...) are no reasons.
	maps.DeleteFunc(consts, func(_, v string) bool { return strings.Contains(v, " ") })
	if len(consts) < 8 {
		t.Fatalf("found only %d of the portal's own reasons: the scan is broken", len(consts))
	}
	return slices.Sorted(maps.Values(consts))
}

// TestProblemHintsCoverEveryReason: a reason added to the controller without
// a hint, or without the mark that it is no problem, fails here; so does a
// hint for a reason nobody writes any more.
func TestProblemHintsCoverEveryReason(t *testing.T) {
	t.Parallel()
	theirs, ours := controllerReasons(t), observeReasons(t)
	for _, r := range theirs {
		if _, ok := problemHints[r]; !ok {
			t.Errorf("the controller's reason %q has neither a hint nor the mark notProblem in problemHints", r)
		}
		if slices.Contains(ours, r) {
			t.Errorf("the portal's own reason %q is also one of the controller's", r)
		}
	}
	for _, r := range ours {
		if h, ok := problemHints[r]; !ok || h == notProblem {
			t.Errorf("the portal's own reason %q has no hint", r)
		}
	}
	for r := range problemHints {
		if !slices.Contains(theirs, r) && !slices.Contains(ours, r) {
			t.Errorf("problemHints has %q, which nothing in the source writes", r)
		}
	}
}

// TestProblemHintsArePlain: each problem says what and what to do, in short
// plain sentences without a class or an API name, and repeats no sentence of
// the History.
func TestProblemHintsArePlain(t *testing.T) {
	t.Parallel()
	jargon := []string{"DeviceClass", "ResourceSlice", "ResourceClaim", "GPUPool", "GPUReservation", "nvidia.com", "opengpuaas.io",
		"kubelet", "finalizer", "status.", "spec.", "`", "—"}
	checked := 0
	for reason := range problemHints {
		if problemHints[reason] == notProblem {
			continue
		}
		checked++
		h := hintFor(reason)
		if h.What == "" || h.What == reason || strings.HasSuffix(h.What, ".") {
			t.Errorf("%s: What = %q: no plain sentence", reason, h.What)
		}
		if !strings.HasSuffix(h.Fix, ".") || len(h.Fix) > 220 {
			t.Errorf("%s: Fix = %q (%d characters): want one or two short sentences", reason, h.Fix, len(h.Fix))
		}
		if h.Level != levelWarning && h.Level != levelError {
			t.Errorf("%s: no level", reason)
		}
		for _, j := range jargon {
			if strings.Contains(h.What+h.Fix, j) {
				t.Errorf("%s: %q is in its words: %s / %s", reason, j, h.What, h.Fix)
			}
		}
		if own := problemHints[reason].What; own != "" && own == eventSentences[reason] {
			t.Errorf("%s: What copies the History's sentence: leave it empty", reason)
		}
	}
	if checked < 40 {
		t.Errorf("only %d problems have a hint", checked)
	}
}

// TestXidHints: the code is said, its hint is the code's own, and no hint
// calls the card broken: a Xid can come from the program or the driver.
func TestXidHints(t *testing.T) {
	t.Parallel()
	if len(xidHints) < 10 {
		t.Errorf("only %d codes have a hint", len(xidHints))
	}
	general := xidHint(9998)
	if general.What != "Last GPU error reported: Xid 9998" || general.Level != levelWarning ||
		!strings.Contains(general.Fix, "program") || !strings.Contains(general.Fix, "driver") {
		t.Errorf("an unlisted code: %+v", general)
	}
	for code := range xidHints {
		h := xidHint(code)
		if h.What != "Last GPU error reported: Xid "+strconv.Itoa(int(code)) || h.Fix == "" || h.Fix == general.Fix || h.Level == 0 ||
			!strings.HasSuffix(h.Fix, ".") || strings.Contains(strings.ToLower(h.Fix), "broken") {
			t.Errorf("Xid %d: %+v", code, h)
		}
	}
	if app := xidHint(31); app.Level != levelWarning || !strings.Contains(app.Fix, "program") {
		t.Errorf("Xid 31 comes from the program most often: %+v", app)
	}
	// The codes whose action in NVIDIA's catalog is a reset of the card or a
	// call to support (read 22 Dec 2026), and 154, which announces an action.
	for _, code := range []int32{46, 48, 54, 62, 64, 74, 79, 95, 110, 119, 120, 136, 140, 143, 154, 155, 156, 158, 160, 167, 169, 173, 175, 179, 182, 184} {
		if h := xidHint(code); h.Level != levelError || h.Fix == general.Fix {
			t.Errorf("Xid %d is serious: %+v", code, h)
		}
	}
}

// TestRiskyHintsNameTheReservations: a hint that asks for something that can
// stop a team's work or delete its slice says what of the reservations.
func TestRiskyHintsNameTheReservations(t *testing.T) {
	t.Parallel()
	risky := regexp.MustCompile(`(?i)restart the node|\breset\b|apply the layout|cut a card|change (the driver|a node)|the driver one MIG mode|` +
		`shared devices in|\bdrain\b|\breboot\b|(remove|delete) (it|the pool|the object)\b|\bstop (it|every|the)\b|delete every`)
	found := 0
	check := func(name, fix string) {
		if !risky.MatchString(fix) {
			return
		}
		found++
		if !strings.Contains(fix, "reservation") {
			t.Errorf("%s: %q does not say what of the reservations", name, fix)
		}
	}
	for reason, h := range problemHints {
		check(reason, h.Fix)
	}
	for code, h := range xidHints {
		check("Xid "+strconv.Itoa(int(code)), h.Fix)
	}
	if found < 20 {
		t.Errorf("only %d risky hints found: the pattern no longer fits the words", found)
	}
}

// TestProblemLevels pins the reasons that stop a team or lose its work.
func TestProblemLevels(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"MemoryErrors", "OffBus", "Other", "Gone", "Unhealthy", "SourceUnavailable", "NoDevicesPublished",
		"DeviceClassNotFound", "NoDevices", "SharedDevices", "DriverConfig", "Mixed", "SettingStatic", "SettingDynamic", "NoDevicePublished",
		"Unschedulable", "MarkingTooLarge", "UnmanagedCardUnnamed", "CardMemoryUnknown", "MIGModeMismatch", "SettingsUnreadable",
		"TeamUnreadable", "PoolUnreadable", "AccessUnreadable", "ClaimOrphaned", "PodStopFailed", "BillingHoldNotRecorded",
		problemMemoryErrors, problemMIGLayoutFailed, problemNodeNotReady, problemPoolNotShown} {
		if h := hintFor(reason); h.Level != levelError {
			t.Errorf("%s is %q, want an error", reason, h.Level)
		}
	}
	for _, reason := range []string{"OverQuota", "NoTeamLabel", "DevicePluginGPUs", problemXidReported, problemFiguresMissing, problemPoolEmptied} {
		if h := hintFor(reason); h.Level != levelWarning {
			t.Errorf("%s is %q, want a warning", reason, h.Level)
		}
	}
}

func TestHintFor(t *testing.T) {
	t.Parallel()
	// The History's sentence is reused, not copied.
	if got := hintFor("OverQuota"); got.What != eventSentences["OverQuota"] || got.Fix == "" {
		t.Errorf("OverQuota: %+v", got)
	}
	if got := hintFor("Reserved"); got != notProblem {
		t.Errorf("Reserved: %+v, want no problem", got)
	}
	// An unknown reason still shows, cleaned and bounded, with a general hint.
	got := hintFor("Something\nNew" + rightToLeft + strings.Repeat("x", 500))
	if !strings.Contains(got.What, "Something New") || strings.ContainsAny(got.What, "\n"+rightToLeft) || len(got.What) > 120 ||
		got.Fix == "" || got.Level != levelWarning {
		t.Errorf("unknown reason: %+v", got)
	}
}
