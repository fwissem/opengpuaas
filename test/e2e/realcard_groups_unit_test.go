//go:build !e2e

package e2e

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const cardHeader = "card,node,compute_percent,memory_used_gb,temperature_celsius,power_watts,read_at,no_data_reason\r\n"

func cardRow(t *testing.T, cells string) map[string]string {
	t.Helper()
	row, err := csvRow(cardHeader+"Card 0,n1,"+cells+"\r\n", "node", "n1")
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
	for _, file := range []string{"a,b\r\nx,\r\n", "a\r\nx\r\n", "a,b\r\nx,many\r\n", ""} {
		if v, err := most(file, "b"); err == nil {
			t.Errorf("most of %q is %v", file, v)
		}
	}
}

// TestPagesWithoutFigures: the pages are right only when nothing is shown, why, and
// what to do; what could not be read is no proof of that.
func TestPagesWithoutFigures(t *testing.T) {
	const (
		header  = "level,problem,fix\r\n"
		problem = header + "error,No GPU has a usage reading,Check the exporter\r\n"
		read    = "2027-01-02T10:00:00Z"
	)
	for _, tt := range []struct {
		name, cells, problems string
		missing, back         bool
	}{
		{"gone", ",,,,,last read 20 minutes ago", problem, true, false},
		{"gone on one node of several", ",,,,,last read 20 minutes ago", header + "warning,DCGM figures are missing,Check\r\n", true, false},
		{"gone, and no problem yet", ",,,,,last read 12 minutes ago", header, false, false},
		{"gone, and not what to do", ",,,,,last read 20 minutes ago", header + "error,No GPU has a usage reading,\r\n", false, false},
		{"gone, and not why", ",,,,,", problem, false, false},
		{"the history is not read", ",,,,,compute_percent: the usage history cannot be read now", problem, false, false},
		{"the problems are not read", "0,0.1,30,60," + read + ",", header + ",The usage history of 1 card cannot be read now,\r\n", false, false},
		{"the old figures", "0,0.1,30,60,2027-01-02T08:00:00Z,", problem, false, false},
		{"back", "0,0.1,30,60," + read + ",", header, false, true},
		{"back, and still a problem", "0,0.1,30,60," + read + ",", problem, false, false},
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
<processes><process_info><gpu_instance_id>2</gpu_instance_id><type>C</type></process_info><process_info><type>G</type></process_info></processes></gpu></nvidia_smi_log>`

func TestCardTool(t *testing.T) {
	tool, err := readTool(toolAnswer)
	if err != nil || tool.uuid != "GPU-1" || tool.programs != 1 || len(tool.used) != 3 || tool.used["2"] != 4000 || tool.used[""] != 4100 {
		t.Fatalf("%+v, %v", tool, err)
	}
	for name, edit := range map[string][2]string{
		"no programs at all":  {"processes", "other"},
		"no uuid":             {"<uuid>GPU-1</uuid>", ""},
		"no memory":           {"37 MiB", "[N/A]"},
		"one instance twice":  {"<gpu_instance_id>3<", "<gpu_instance_id>2<"},
		"an answer cut short": {"</gpu></nvidia_smi_log>", ""},
		"two cards":           {"</gpu></nvidia_smi_log>", "</gpu><gpu><uuid>GPU-2</uuid><processes></processes></gpu></nvidia_smi_log>"},
	} {
		if got, err := readTool(strings.ReplaceAll(toolAnswer, edit[0], edit[1])); err == nil {
			t.Errorf("%s: %+v", name, got)
		}
	}

	const table = "| GPU   Name             Profile  Instance   Placement  |\r\n|   0  MIG 1g.10gb         19        7          4:1     |\r\n" +
		"|   0  MIG 1g.10gb         19        9          6:1     |\r\n|   0  MIG 3g.40gb          9        2          0:4     |\r\n"
	if got, err := toolInstance(table, "3g.40gb"); err != nil || got != "2" {
		t.Errorf("the instance of 3g.40gb: %q, %v", got, err)
	}
	for _, profile := range []string{"1g.10gb", "2g.20gb", ""} {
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
	empty := tool
	empty.programs = 0
	for name, err := range map[string]error{
		"another card":       toolAgrees(device("GPU-2", "2", 4000), tool, "2"),
		"another instance":   toolAgrees(device("GPU-1", "3", 4000), tool, "2"),
		"no such instance":   toolAgrees(device("GPU-1", "7", 0), tool, "7"),
		"another memory":     toolAgrees(device("GPU-1", "2", 4600), tool, "2"),
		"two devices":        toolAgrees(two, tool, "2"),
		"no program is seen": toolAgrees(device("GPU-1", "2", 4000), empty, "2"),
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
	type series struct{ stack, job, value string }
	answer := func(all ...series) thanosResult {
		r := thanosResult{Status: "success"}
		for _, s := range all {
			r.Data.Result = append(r.Data.Result, struct {
				Metric map[string]string `json:"metric"`
				Value  []any             `json:"value"`
			}{map[string]string{"prometheus": s.stack, "job": s.job}, []any{1.0, s.value}})
		}
		return r
	}
	const user, platform = "openshift-user-workload-monitoring/user-workload", "openshift-monitoring/k8s"
	both := []series{{user, "c", "1"}, {user, "p", "1"}}
	for _, tt := range []struct {
		name   string
		answer thanosResult
		right  bool
	}{
		{"both", answer(both...), true},
		{"one missing", answer(both[0]), false},
		{"one down", answer(both[0], series{user, "p", "0"}), false},
		{"the platform too", answer(append(both, series{platform, "c", "1"})...), false},
		{"a stack without a name", answer(append(both, series{"", "c", "1"})...), false},
		{"nothing", answer(), false},
		{"no answer", thanosResult{}, false},
	} {
		if err := userStackReads(tt.answer, []string{"c", "p"}); (err == nil) != tt.right {
			t.Errorf("%s: %v", tt.name, err)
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
	saved := node("a")
	saved.Annotations = map[string]string{v1alpha1.AnnotationSavedMIGConfig: "a"}
	for name, now := range map[string]string{
		"another cut asked for": nodeAsIs(node("b"), devices, driver), "a saved cut": nodeAsIs(saved, devices, driver), "a slice gone": nodeAsIs(node("a"), devices[:1], driver),
	} {
		if now == before {
			t.Errorf("%s is not seen: %s", name, now)
		}
	}
}
