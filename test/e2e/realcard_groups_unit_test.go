//go:build !e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io/fs"
	"math"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/portal/ui"
)

const cardHeader = "card,node,compute_percent,memory_used_gb,temperature_celsius,power_watts,read_at,no_data_reason\r\n"

func cardRow(t *testing.T, cells string) map[string]string {
	t.Helper()
	row, err := csvRow(cardHeader+"Card 1,n1,"+cells+"\r\n", "node", "n1")
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func TestCSVRow(t *testing.T) {
	const file = "a,b\r\n1,x\r\n2,y\r\n2,\r\n"
	if row, err := csvRow(file, "a", "1"); err != nil || row["b"] != "x" {
		t.Errorf("%v, %v", row, err)
	}
	for name, ask := range map[string][2]string{"two rows": {"a", "2"}, "no row": {"a", "3"}, "no column": {"c", "1"}} {
		if row, err := csvRow(file, ask[0], ask[1]); err == nil {
			t.Errorf("%s: %v", name, row)
		}
	}
	for _, broken := range []string{"", "a,b\r\n1\r\n"} {
		if row, err := csvRow(broken, "a", "1"); err == nil {
			t.Errorf("%q: %v", broken, row)
		}
	}
	if v, err := most("a,b\r\nx,\r\ny,3\r\nz,12\r\n", "b"); err != nil || v != 12 {
		t.Errorf("most: %v, %v", v, err)
	}
	for _, file := range []string{"a,b\r\nx,\r\n", "a\r\nx\r\n", "a,b\r\nx,many\r\n", "a,b\r\nx,-1\r\n", "a,b\r\nx,Inf\r\ny,1\r\n", "a,b\r\nx,NaN\r\n", "a,b,b\r\nx,1,2\r\n", ""} {
		if v, err := most(file, "b"); err == nil {
			t.Errorf("most of %q is %v", file, v)
		}
	}
	if v, err := most("compute_percent\r\n101\r\n", "compute_percent"); err == nil {
		t.Errorf("a use of %v %%", v)
	}
}

// TestPagesWithoutFigures: the pages are right only when nothing is shown, why, and
// what to do; what could not be read is no proof of that.
func TestPagesWithoutFigures(t *testing.T) {
	const (
		header  = "level,problem,fix,no_data_reason\r\n"
		problem = header + "error,No GPU has a usage reading,Check the exporter,\r\n"
		read    = "2027-01-02T10:00:00Z"
	)
	for _, tt := range []struct {
		name, cells, problems string
		missing, back         bool
	}{
		{"gone", ",,,,,last read 20 minutes ago", problem, true, false},
		{"gone on one node of several", ",,,,,last read 20 minutes ago", header + "warning,DCGM figures are missing,Check,\r\n", true, false},
		{"gone, and no problem yet", ",,,,,last read 12 minutes ago", header, false, false},
		{"gone, and not what to do", ",,,,,last read 20 minutes ago", header + "error,No GPU has a usage reading,,\r\n", false, false},
		{"gone, and not why", ",,,,,", problem, false, false},
		{"the history is not read", ",,,,,compute_percent: the usage history cannot be read now", problem, false, false},
		{"the problems are not read", "0,0.1,30,60," + read + ",", header + ",The usage history of 1 card cannot be read now,,\r\n", false, false},
		{"the old figures", "0,0.1,30,60,2027-01-02T08:00:00Z,", problem, false, false},
		{"back", "0,0.1,30,60," + read + ",", header, false, true},
		{"back, and still a problem", "0,0.1,30,60," + read + ",", problem, false, false},
		{"back, and the problems are an error page", "0,0.1,30,60," + read + ",", "upstream connect error\r\n", false, false},
		{"gone, and a later row is not read", ",,,,,last read 20 minutes ago", problem + ",The events cannot be read,,\r\n", false, false},
		{"gone, and the list is cut", ",,,,,last read 20 minutes ago", problem + ",Only the first 1 of 2 problems are in this file,,\r\n", false, false},
		{"gone, told in two ways", ",,,,,last read 20 minutes ago", problem + "warning,DCGM figures are missing,Check,\r\n", false, false},
		{"back, and no figure", "many,0.1,30,60," + read + ",", header, false, false},
		{"back, and too hot to be", "0,0.1,3000,60," + read + ",", header, false, false},
		{"back, with why there is none", "0,0.1,30,60," + read + ",compute_percent: not known", header, false, false},
		{"only the old ones are back", "0,0.1,30,60,2027-01-02T08:00:00Z,", header, false, false},
	} {
		row := cardRow(t, tt.cells)
		if err := withoutFigures(row, tt.problems); (err == nil) != tt.missing {
			t.Errorf("%s: without figures: %v", tt.name, err)
		}
		if err := withFigures(row, tt.problems, time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)); (err == nil) != tt.back {
			t.Errorf("%s: with figures: %v", tt.name, err)
		}
	}
	if err := withoutFigures(cardRow(t, "0,,,,,why"), problem); !errors.Is(err, errFigureWithoutReading) {
		t.Errorf("a figure without a reading: %v", err)
	}
	if _, _, err := cardFigures(map[string]string{"compute_percent": ""}); err == nil {
		t.Error("a file without the columns passes for one without figures")
	}
}

func TestPageAgrees(t *testing.T) {
	start := time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)
	saw := exporterRead{samples: 4, percent: 40, bytes: 8 << 30}
	for cells, right := range map[string]bool{
		"38,8.1,40,90,2027-01-02T09:02:00Z,": true,
		"35,6.1,40,90,2027-01-02T09:02:00Z,": true,
		"33,8,40,90,2027-01-02T09:02:00Z,":   false, // the use
		"38,5.9,40,90,2027-01-02T09:02:00Z,": false, // the memory
		"38,8,40,90,2027-01-02T09:00:00Z,":   false, // read before the load
		"38,8,40,90,,":                       false,
		",8,40,90,2027-01-02T09:02:00Z,":     false,
		"38,,40,90,2027-01-02T09:02:00Z,":    false,
		"NaN,8,40,90,2027-01-02T09:02:00Z,":  false,
	} {
		if err := pageAgrees(cardRow(t, cells), saw, start, 0.3); (err == nil) != right {
			t.Errorf("%s: %v", cells, err)
		}
	}
	if err := pageAgrees(cardRow(t, "0,0.1,40,90,2027-01-02T09:02:00Z,"), exporterRead{percent: 3, bytes: 1 << 27}, start, 0.3); err == nil {
		t.Error("no use on the page passes for a small load")
	}
	if near(math.NaN(), 1, 1, 100) || near(1, math.NaN(), 1, 100) {
		t.Error("no number is near one")
	}
}

const toolAnswer = `<?xml version="1.0" ?>
<!DOCTYPE nvidia_smi_log SYSTEM "nvsmi_device_v12.dtd">
<nvidia_smi_log><attached_gpus>1</attached_gpus><gpu id="00000000:00:04.0"><uuid>GPU-1</uuid>
<mig_devices><mig_device><index>0</index><gpu_instance_id>3</gpu_instance_id><fb_memory_usage><total>19968 MiB</total><used>37 MiB</used></fb_memory_usage></mig_device>
<mig_device><index>1</index><gpu_instance_id>2</gpu_instance_id><fb_memory_usage><total>40192 MiB</total><used>4000 MiB</used></fb_memory_usage></mig_device></mig_devices>
<fb_memory_usage><total>81920 MiB</total><used>4100 MiB</used></fb_memory_usage>
<processes><process_info><gpu_instance_id>2</gpu_instance_id><type>C</type></process_info><process_info><gpu_instance_id>3</gpu_instance_id><type>G</type></process_info></processes></gpu></nvidia_smi_log>`

func TestCardTool(t *testing.T) {
	tool, err := readTool(toolAnswer)
	if err != nil || tool.uuid != "GPU-1" || tool.programs["2"] != "C" || tool.programs["3"] != "G" || len(tool.used) != 3 || tool.used["2"] != 4000 || tool.used[""] != 4100 {
		t.Fatalf("%+v, %v", tool, err)
	}
	for name, edit := range map[string][2]string{
		"no programs at all":    {"processes", "other"},
		"a program of no type":  {"<type>C</type>", ""},
		"an unknown type":       {"<type>C</type>", "<type>N/A</type>"},
		"a program of no slice": {"<gpu_instance_id>2</gpu_instance_id><type>", "<gpu_instance_id>N/A</gpu_instance_id><type>"},
		"a slice not there":     {"<gpu_instance_id>2</gpu_instance_id><type>", "<gpu_instance_id>7</gpu_instance_id><type>"},
		"an unknown child":      {"<process_info><gpu_instance_id>3</gpu_instance_id><type>G</type></process_info>", "<program></program>"},
		"no right to see them":  {"<processes>", "<processes>[Insufficient Permissions]"},
		"no uuid":               {"<uuid>GPU-1</uuid>", ""},
		"no memory":             {"37 MiB", "[N/A]"},
		"one instance twice":    {"<gpu_instance_id>3<", "<gpu_instance_id>2<"},
		"an answer cut short":   {"</gpu></nvidia_smi_log>", ""},
		"two cards":             {"</gpu></nvidia_smi_log>", "</gpu><gpu><uuid>GPU-2</uuid><processes></processes></gpu></nvidia_smi_log>"},
	} {
		if got, err := readTool(strings.ReplaceAll(toolAnswer, edit[0], edit[1])); err == nil {
			t.Errorf("%s: %+v", name, got)
		}
	}

	// As recorded on an A100 80GB.
	const table = `+---------------------------------------------------------+
| GPU instances:                                          |
| GPU   Name               Profile  Instance   Placement  |
|                            ID       ID       Start:Size |
|=========================================================|
|   0  MIG 1g.10gb           19        9          2:1     |
+---------------------------------------------------------+
|   0  MIG 1g.10gb           19       10          3:1     |
+---------------------------------------------------------+
|   0  MIG 2g.20gb           14        3          0:2     |
+---------------------------------------------------------+
|   0  MIG 3g.40gb            9        2          4:4     |
+---------------------------------------------------------+
`
	for profile, want := range map[string]string{"3g.40gb": "2", "2g.20gb": "3"} {
		if got, err := toolInstance(table, profile); err != nil || got != want {
			t.Errorf("the instance of %s: %q, %v", profile, got, err)
		}
	}
	for _, profile := range []string{"1g.10gb", "7g.80gb", ""} {
		if got, err := toolInstance(table, profile); err == nil {
			t.Errorf("the instance of %q: %s", profile, got)
		}
	}

	device := func(uuid, instance string, mib int64) map[exporterDevice]exporterRead {
		return map[exporterDevice]exporterRead{{uuid, instance, "3g.40gb"}: {samples: 3, percent: 30, bytes: mib << 20}}
	}
	if err := toolAgrees(device("GPU-1", "2", 4200), tool, "2"); err != nil {
		t.Error(err)
	}
	two := device("GPU-1", "2", 4000)
	two[exporterDevice{"GPU-1", "5", "3g.40gb"}] = exporterRead{}
	empty, other := tool, tool
	empty.programs, other.programs = nil, map[string]string{"3": "C"}
	for name, err := range map[string]error{
		"another card":        toolAgrees(device("GPU-2", "2", 4000), tool, "2"),
		"another instance":    toolAgrees(device("GPU-1", "3", 4000), tool, "2"),
		"no such instance":    toolAgrees(device("GPU-1", "7", 0), tool, "7"),
		"another memory":      toolAgrees(device("GPU-1", "2", 4600), tool, "2"),
		"two devices":         toolAgrees(two, tool, "2"),
		"a program elsewhere": toolAgrees(device("GPU-1", "2", 4000), other, "2"),
		"only a screen on it": toolAgrees(device("GPU-1", "3", 37), tool, "3"),
		"no program is seen":  toolAgrees(device("GPU-1", "2", 4000), empty, "2"),
	} {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestSlicesAtZero(t *testing.T) {
	a, b := exporterDevice{"GPU-1", "7", "1g.10gb"}, exporterDevice{"GPU-1", "9", "1g.10gb"}
	quiet := exporterRead{samples: 2}
	if err := slicesAtZero(map[exporterDevice]exporterRead{a: quiet, b: quiet}, 2); err != nil {
		t.Error(err)
	}
	for name, other := range map[string]exporterRead{"one reading": {samples: 1}, "in use": {samples: 3, percent: 0.5}} {
		if slicesAtZero(map[exporterDevice]exporterRead{a: quiet, b: other}, 2) == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if slicesAtZero(map[exporterDevice]exporterRead{a: quiet}, 2) == nil || slicesAtZero(nil, 2) == nil {
		t.Error("a slice that is not read passes for one at zero")
	}
}

func TestUserStackReads(t *testing.T) {
	const user, platform = "openshift-user-workload-monitoring/user-workload", "openshift-monitoring/k8s"
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	answer := func(edits ...string) thanosResult {
		t.Helper()
		text := `{"status":"success","data":{"resultType":"matrix","result":[` +
			`{"metric":{"prometheus":"` + user + `","job":"c"},"values":[[1798891100,"0"],[1798891170,"1"]]},` +
			`{"metric":{"prometheus":"` + user + `","job":"p"},"values":[[1798891180,"1"]]}]}}`
		for i := 0; i < len(edits); i += 2 {
			if !strings.Contains(text, edits[i]) {
				t.Fatalf("no %q to edit", edits[i])
			}
			text = strings.ReplaceAll(text, edits[i], edits[i+1])
		}
		var r thanosResult
		if err := json.Unmarshal([]byte(text), &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, tt := range []struct {
		name  string
		edits []string
		right bool
	}{
		{"both", nil, true},
		{"one missing", []string{`"job":"p"`, `"job":"c"`}, false},
		{"one down", []string{`1798891180,"1"`, `1798891180,"0"`}, false},
		{"one went down", []string{`1798891170,"1"`, `1798891170,"0"`}, false},
		{"no longer read", []string{"1798891180", "1798891080"}, false},
		{"read later than now", []string{"1798891180", "1798891900"}, false},
		{"no sample", []string{`[1798891180,"1"]`, ""}, false},
		{"the platform too", []string{user + `","job":"p"`, platform + `","job":"p"`}, false},
		{"a stack without a name", []string{user + `","job":"p"`, `","job":"p"`}, false},
		{"a warning", []string{`"success"`, `"success","warnings":["one store did not answer"]`}, false},
		{"a note", []string{`"success"`, `"success","infos":["partial"]`}, false},
		{"another shape", []string{"matrix", "vector"}, false},
		{"no answer", []string{"success", "error"}, false},
	} {
		if err := userStackReads(answer(tt.edits...), []string{"c", "p"}, now); (err == nil) != tt.right {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
}

// TestOwnEnd: an end counts only when the reservation was seen to hold until then,
// to be Expired, and its pod and claim to go in time, without a stretch unseen.
func TestOwnEnd(t *testing.T) {
	end := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	held := endLook{reservation: seenObject{uid: "r"}, pod: seenObject{uid: "p"}, claim: seenObject{uid: "c"}, phase: v1alpha1.PhaseReserved}
	type step struct {
		at     int // seconds after the end
		change func(l *endLook)
	}
	expired := func(l *endLook) { l.phase = v1alpha1.PhaseExpired }
	noPod := func(l *endLook) { expired(l); l.pod = seenObject{} }
	gone := func(l *endLook) { *l = endLook{} }
	before, at := step{-20, nil}, step{5, expired}
	for _, tt := range []struct {
		name  string
		steps []step
		over  bool // without an error at the last step
		red   bool // at the last step
	}{
		{"all gone after Expired", []step{before, at, {30, noPod}, {60, gone}}, true, false},
		{"still there without pod and claim", []step{before, at, {30, func(l *endLook) { noPod(l); l.claim = seenObject{uid: "another"} }}}, true, false},
		{"the claim stays", []step{before, at, {30, noPod}}, false, false},
		{"gone, and never Expired", []step{before, {20, gone}}, false, false},
		{"another reservation of the name", []step{before, at, {30, func(l *endLook) { gone(l); l.reservation.uid = "another" }}}, false, true},
		{"Expired, then being released", []step{before, at, {30, func(l *endLook) { l.phase, l.reservation.ending = v1alpha1.PhaseReleasing, true }}, {60, gone}}, true, false},
		{"Reserved again after Expired", []step{before, at, {30, nil}}, false, true},
		{"Reserved again after Expired, without pod and claim", []step{before, at, {30, func(l *endLook) { l.pod, l.claim = seenObject{}, seenObject{} }}}, false, true},
		{"Releasing after Expired, and not being deleted", []step{before, at, {30, func(l *endLook) { l.phase = v1alpha1.PhaseReleasing }}}, false, true},
		{"Expired before its end", []step{{-20, expired}}, false, true},
		{"being deleted before its end", []step{{-20, func(l *endLook) { l.reservation.ending = true }}}, false, true},
		{"the pod stopped before its end", []step{{-20, func(l *endLook) { l.pod.ending = true }}}, false, true},
		{"another claim before its end", []step{{-20, func(l *endLook) { l.claim.uid = "another" }}}, false, true},
		{"not seen before its end", []step{at}, false, true},
		{"nothing seen over its end", []step{{-40, nil}, {40, gone}}, false, true},
		{"too late", []step{before, at, {40, noPod}, {80, noPod}, {120, noPod}, {160, noPod}, {200, noPod}, {211, gone}}, false, true},
	} {
		w := ownEnd{reservation: "r", pod: "p", claim: "c", end: end, long: 210 * time.Second, apart: 45 * time.Second}
		for i, s := range tt.steps {
			l := held
			if s.change != nil {
				s.change(&l)
			}
			l.at = end.Add(time.Duration(s.at) * time.Second)
			over, err := w.look(l)
			if last := i == len(tt.steps)-1; over != (last && tt.over) || (err != nil) != (last && tt.red) {
				t.Errorf("%s, step %d: over %v, %v", tt.name, i, over, err)
			}
		}
	}
	if inTime(end, end, time.Minute) != nil || inTime(end.Add(61*time.Second), end, time.Minute) == nil {
		t.Error("a success after its time counts, or one in time does not")
	}
}

// TestFlaggedAgain: after an outage only a new idle time, flagged by a reading of
// after it, is the flag again.
func TestFlaggedAgain(t *testing.T) {
	stopped := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	from := stopped.Add(5 * time.Minute)
	back := from.Add(30 * time.Second)
	for _, tt := range []struct {
		name           string
		sampled, since time.Duration // after the stop
		unknown, right bool
	}{
		{"a new idle time", 8 * time.Minute, 5 * time.Minute, false, true},
		{"from the try of the product just before the start", 8 * time.Minute, 4 * time.Minute, false, true},
		{"longer before the start than one reading covers", 8 * time.Minute, 4*time.Minute - time.Second, false, false},
		{"it began while the source was stopped", 8 * time.Minute, time.Minute, false, false},
		{"it began after the reading", 8 * time.Minute, 8*time.Minute + time.Second, false, false},
		{"the reading is of before the source ran", 5*time.Minute + 20*time.Second, 5 * time.Minute, false, false},
		{"the old idle time goes on", 8 * time.Minute, -time.Hour, false, false},
		{"no reading since it is back", 4 * time.Minute, time.Minute, false, false},
		{"still unknown", 8 * time.Minute, 5 * time.Minute, true, false},
	} {
		g, _, _ := idleHeld(stopped.Add(tt.sampled))
		since := metav1.NewTime(stopped.Add(tt.since))
		if g.Status.Usage.IdleSince = &since; tt.unknown {
			g.Status.Usage.UnknownSince = &since
		}
		if err := flaggedAgain(g, from, back, time.Minute); (err == nil) != tt.right {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
}

// TestTimedWrites: the time is that of the patch that was made at last, and a clock that
// does not answer stops no patch.
func TestTimedWrites(t *testing.T) {
	at := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name     string
		clock    error
		lost     int // the first answers of the clock that are lost
		conflict bool
		want     time.Time
	}{
		{"at once", nil, 0, false, at.Add(time.Minute)},
		{"after one that was refused", nil, 0, true, at.Add(2 * time.Minute)},
		{"the clock answers at the second try", errLostAnswer, 1, false, at.Add(2 * time.Minute)},
		{"no clock", errLostAnswer, 3, false, time.Time{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, asked := clusterWith("settings", nil, map[string]any{"a": "old"}), 0
				if tt.conflict {
					c.before = func() {
						c.put(settingsKey, mergeJSON(c.objs[settingsKey], map[string]any{"data": map[string]any{"b": "1"}}))
					}
				}
				w := &timedWrites{ownClient: c, clock: func(context.Context) (time.Time, error) {
					if asked++; asked <= tt.lost {
						return time.Time{}, tt.clock
					}
					return at.Add(time.Duration(asked) * time.Minute), nil
				}}
				err := changeShared(w, func(func() error) {}, configMap("settings", nil), false, func(*unstructured.Unstructured) map[string]any {
					return map[string]any{"data": map[string]any{"a": "new"}}
				})
				if err != nil || !w.last.Equal(tt.want) || len(c.writes) != 1 {
					t.Errorf("%v, at %s, writes %v; want %s", err, w.last, c.writes, tt.want)
				}
			})
		})
	}
}

// TestCardHeading: the page of the only card of a pool begins so, with the product's own
// number of that card in the product's own template.
func TestCardHeading(t *testing.T) {
	page, err := fs.ReadFile(ui.Templates(), "observe_card.html")
	if err != nil {
		t.Fatal(err)
	}
	heading, err := template.New("").Parse(regexp.MustCompile(`<h1>.*?</h1>`).FindString(string(page)))
	if err != nil {
		t.Fatal(err)
	}
	card := inventory.Card{ID: "GPU-1"}
	pool, _ := pools.NewCatalog([]string{"pool"}, nil, map[string]*inventory.Pool{"pool": {Cards: []inventory.Card{card}}}, pools.CatalogOptions{}).Pool("pool")
	var out strings.Builder
	if err := heading.Execute(&out, map[string]any{"Number": pool.CardNumber(&card), "Title": "A100"}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), cardHeading) {
		t.Errorf("the product's heading is %q, the suite looks for %q", out.String(), cardHeading)
	}
}

// TestPodOf: only the one pod of the workload itself on the node is taken.
func TestPodOf(t *testing.T) {
	pod := func(owner types.UID, node string, change func(p *corev1.Pod)) corev1.Pod {
		yes := true
		p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", OwnerReferences: []metav1.OwnerReference{{UID: owner, Controller: &yes}}}}
		p.Spec.NodeName, p.Spec.Containers = node, []corev1.Container{{Name: "tool"}}
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		if change != nil {
			change(&p)
		}
		return p
	}
	ours, now := pod("set", "n", nil), metav1.Now()
	for _, tt := range []struct {
		name   string
		pods   []corev1.Pod
		number int
		right  bool
	}{
		{"ours, and one on another node", []corev1.Pod{pod("set", "m", nil), ours}, 1, true},
		{"none", nil, 0, false},
		{"two", []corev1.Pod{ours, ours}, 2, false},
		{"one of another owner", []corev1.Pod{pod("other", "n", nil)}, -1, false},
		{"one without an owner", []corev1.Pod{pod("set", "n", func(p *corev1.Pod) { p.OwnerReferences = nil })}, -1, false},
		{"being deleted", []corev1.Pod{pod("set", "n", func(p *corev1.Pod) { p.DeletionTimestamp = &now })}, 1, false},
		{"not ready", []corev1.Pod{pod("set", "n", func(p *corev1.Pod) { p.Status.Conditions = nil })}, 1, false},
		{"another container", []corev1.Pod{pod("set", "n", func(p *corev1.Pod) { p.Spec.Containers[0].Name = "shell" })}, 1, false},
	} {
		if p, n, err := podOf(tt.pods, "set", "n", "tool"); n != tt.number || (err == nil) != tt.right || (p != nil) != tt.right {
			t.Errorf("%s: %v, %d, %v", tt.name, p, n, err)
		}
	}
	set := func(name string) appsv1.DaemonSet { return appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: name}} }
	if s, err := setOf([]appsv1.DaemonSet{set("driver-validator"), set("driver-daemonset-9.8")}, "driver-daemonset"); err != nil || s.Name != "driver-daemonset-9.8" {
		t.Errorf("the set: %v, %v", s, err)
	}
	ending := set("driver-daemonset-1")
	ending.DeletionTimestamp = &now
	for _, sets := range [][]appsv1.DaemonSet{nil, {set("driver-daemonset-1"), set("driver-daemonset-2")}, {ending}, {ending, set("driver-daemonset-2")}} {
		if s, err := setOf(sets, "driver-daemonset"); err == nil {
			t.Errorf("%d sets: %s", len(sets), s.Name)
		}
	}
}

func TestNodeAsIs(t *testing.T) {
	const driver = "gpu.nvidia.com"
	devices := []publishedDevice{{"node", cardDevice("A100", "GPU-1", "1g.10gb", "9728Mi")}, {"node", cardDevice("A100", "GPU-1", "2g.20gb", "19968Mi")}}
	if cut := cutOf(devices, driver); len(cut) != 2 || cut["1g.10gb"] != 1 || cut["2g.20gb"] != 1 {
		t.Errorf("the cut is %v", cut)
	}
	if cut := cutOf([]publishedDevice{{"node", cardDevice("A100", "GPU-1", "", "80Gi")}}, driver); cut != nil {
		t.Errorf("the cut of a whole card is %v", cut)
	}
	node := func(config string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", UID: "u", Labels: map[string]string{v1alpha1.LabelMIGConfig: config, "other": config}}}
	}
	before := nodeAsIs(node("a"), devices, driver)
	if again := nodeAsIs(node("a"), devices, driver); again != before {
		t.Errorf("%s\nand again:\n%s", before, again)
	}
	other := func(card, memory string) string {
		return nodeAsIs(node("a"), []publishedDevice{devices[0], {"node", cardDevice("A100", card, "2g.20gb", memory)}}, driver)
	}
	saved := node("a")
	saved.Annotations = map[string]string{v1alpha1.AnnotationSavedMIGConfig: "a"}
	for name, now := range map[string]string{
		"another memory": other("GPU-1", "19456Mi"), "another card": other("GPU-2", "19968Mi"),
		"another cut asked for": nodeAsIs(node("b"), devices, driver), "a saved cut": nodeAsIs(saved, devices, driver), "a slice gone": nodeAsIs(node("a"), devices[:1], driver),
	} {
		if now == before {
			t.Errorf("%s is not seen: %s", name, now)
		}
	}
}
