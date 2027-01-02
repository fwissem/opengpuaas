//go:build !e2e || realcard

package e2e

// Without the tag e2e for realcard_groups_unit_test.go, as realcard_test.go; the
// suite of the simulated labs has no use for it.
//
// How zcard_test.go judges what it reads beside the product: the files of the
// Observe pages, the card's own tool, the cluster's monitoring and the node. What
// cannot be read is an error, never a zero or a missing figure.

import (
	"encoding/csv"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// near reports whether a is at most the share of b, or least, away from b.
func near(a, b, share, least float64) bool { return math.Abs(a-b) <= max(share*b, least) }

// csvRows are the rows of a file of the Observe pages, by column.
func csvRows(file string) ([]map[string]string, error) {
	lines, err := csv.NewReader(strings.NewReader(file)).ReadAll()
	if err != nil || len(lines) == 0 {
		return nil, fmt.Errorf("a file of %d lines: %w", len(lines), errors.Join(err, errNoRow))
	}
	var rows []map[string]string
	for _, line := range lines[1:] {
		row := map[string]string{}
		for i, column := range lines[0] {
			row[column] = line[i]
		}
		rows = append(rows, row)
	}
	return rows, nil
}

var errNoRow = errors.New("the file has not what it should have")

// csvRow is the one row with the value in the column.
func csvRow(file, column, value string) (map[string]string, error) {
	rows, err := csvRows(file)
	if err != nil {
		return nil, err
	}
	rows = slices.DeleteFunc(rows, func(r map[string]string) bool { return r[column] != value })
	if len(rows) != 1 {
		return nil, fmt.Errorf("%d rows with the %s %q, want one: %w", len(rows), column, value, errNoRow)
	}
	return rows[0], nil
}

// figure is the figure in a cell; one that is empty or not there is an error.
func figure(row map[string]string, column string) (float64, error) {
	v, err := strconv.ParseFloat(row[column], 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", column, err)
	}
	return v, nil
}

// most is the highest figure of a column; empty cells have none.
func most(file, column string) (float64, error) {
	rows, err := csvRows(file)
	if err != nil {
		return 0, err
	}
	highest, found := math.Inf(-1), false
	for _, row := range rows {
		if row[column] == "" {
			continue
		}
		v, err := figure(row, column)
		if err != nil {
			return 0, err
		}
		highest, found = max(highest, v), true
	}
	if !found {
		return 0, fmt.Errorf("no figure in the column %s: %w", column, errNoRow)
	}
	return highest, nil
}

// errFigureWithoutReading is a figure that the page shows and no reading stands for.
var errFigureWithoutReading = errors.New("the page shows a figure without the time it was read")

// cardFigures are the figures that the row of a card in cards.csv has, and when they
// were read (zero: never).
func cardFigures(row map[string]string) (figures map[string]string, read time.Time, err error) {
	figures = map[string]string{}
	for _, column := range []string{"compute_percent", "memory_used_gb", "temperature_celsius", "power_watts", "read_at"} {
		v, ok := row[column]
		switch {
		case !ok:
			return nil, read, fmt.Errorf("no column %s: %w", column, errNoRow)
		case v == "":
		case column != "read_at":
			figures[column] = v
		default:
			if read, err = time.Parse(time.RFC3339, v); err != nil {
				return nil, read, err
			}
		}
	}
	if len(figures) > 0 && read.IsZero() {
		return nil, read, fmt.Errorf("%w: %v", errFigureWithoutReading, figures)
	}
	return figures, read, nil
}

// withoutFigures is an error unless the files show that there are no figures: none of
// the card, why, and what to do about it.
func withoutFigures(card map[string]string, problems string) error {
	figures, read, err := cardFigures(card)
	if err != nil {
		return err
	}
	what, found, err := figuresProblem(problems)
	if err != nil {
		return err
	}
	if why := card["no_data_reason"]; len(figures) > 0 || !read.IsZero() || why == "" || strings.Contains(why, "cannot be read") || !found || what == "" {
		return fmt.Errorf("the card has %v read at %v, why none %q, a problem of it %v, what to do %q", figures, read, card["no_data_reason"], found, what)
	}
	return nil
}

// withFigures is an error unless the files show figures of the card read after a time
// and no problem about them.
func withFigures(card map[string]string, problems string, after time.Time) error {
	figures, read, err := cardFigures(card)
	if err != nil {
		return err
	}
	_, found, err := figuresProblem(problems)
	if err != nil {
		return err
	}
	if figures["compute_percent"] == "" || figures["temperature_celsius"] == "" || !read.After(after) || found {
		return fmt.Errorf("the card has %v read at %v, a problem of them %v; want them read after %v", figures, read, found, after)
	}
	return nil
}

// figuresProblem reports whether problems.csv says that figures are missing, and what
// to do. Without the figures of any card, as on a cluster with one, the product says
// it once for all.
func figuresProblem(file string) (what string, found bool, err error) {
	rows, err := csvRows(file)
	if err != nil {
		return "", false, err
	}
	for _, row := range rows {
		p, ok := row["problem"]
		if !ok {
			return "", false, fmt.Errorf("no column problem: %w", errNoRow)
		}
		if strings.Contains(p, "cannot be read") {
			return "", false, fmt.Errorf("the problems may not be all: %s", p)
		}
		if p == "No GPU has a usage reading" || p == "DCGM figures are missing" {
			return row["fix"], true, nil
		}
	}
	return "", false, nil
}

// pageAgrees is an error unless a row of the Observe pages has, from a reading after a
// time, what the exporter saw at most since then: the use within 15 % or 5 points, the
// memory within 25 % or gb (the pages show 2^30 bytes as a GB).
func pageAgrees(row map[string]string, read exporterRead, after time.Time, gb float64) error {
	at, err := time.Parse(time.RFC3339, row["read_at"])
	if err != nil {
		return fmt.Errorf("read_at: %w", err)
	}
	percent, err := figure(row, "compute_percent")
	if err != nil {
		return err
	}
	memory, err := figure(row, "memory_used_gb")
	if err != nil {
		return err
	}
	if !at.After(after) || percent <= 0 || !near(percent, read.percent, 0.15, 5) || !near(memory, float64(read.bytes)/(1<<30), 0.25, gb) {
		return fmt.Errorf("the page has %v %% and %v GB of %v, want it after %v and as the exporter: %s", percent, memory, at, after, read)
	}
	return nil
}

// toolCard is what nvidia-smi says of the one card of the node.
type toolCard struct {
	uuid     string
	programs int              // that compute on it
	used     map[string]int64 // the memory in MiB, by GPU instance; "": the card
}

// readTool reads the answer of nvidia-smi -q -x.
func readTool(answer string) (toolCard, error) {
	type memory struct {
		Used string `xml:"used"`
	}
	var log struct {
		GPUs []struct {
			UUID   string `xml:"uuid"`
			Memory memory `xml:"fb_memory_usage"`
			Slices []struct {
				Instance string `xml:"gpu_instance_id"`
				Memory   memory `xml:"fb_memory_usage"`
			} `xml:"mig_devices>mig_device"`
			Processes *struct {
				Programs []struct {
					Type string `xml:"type"`
				} `xml:"process_info"`
			} `xml:"processes"`
		} `xml:"gpu"`
	}
	if err := xml.Unmarshal([]byte(answer), &log); err != nil {
		return toolCard{}, fmt.Errorf("the card's own tool: %w", err)
	}
	if len(log.GPUs) != 1 || log.GPUs[0].UUID == "" || log.GPUs[0].Processes == nil {
		return toolCard{}, fmt.Errorf("the card's own tool names %d cards, or not its uuid or programs", len(log.GPUs))
	}
	gpu := log.GPUs[0]
	used := map[string]string{"": gpu.Memory.Used}
	for _, s := range gpu.Slices {
		if used[s.Instance] != "" || s.Instance == "" {
			return toolCard{}, fmt.Errorf("the card's own tool names the instance %q twice", s.Instance)
		}
		used[s.Instance] = s.Memory.Used
	}
	card := toolCard{uuid: gpu.UUID, used: map[string]int64{}}
	for instance, text := range used {
		number, ok := strings.CutSuffix(text, " MiB")
		mib, err := strconv.ParseInt(number, 10, 64)
		if !ok || err != nil {
			return toolCard{}, fmt.Errorf("the card's own tool has the memory %q of the instance %q", text, instance)
		}
		card.used[instance] = mib
	}
	for _, p := range gpu.Processes.Programs {
		if p.Type == "" || strings.Contains(p.Type, "C") {
			card.programs++
		}
	}
	return card, nil
}

// toolSlice is a row of nvidia-smi mig -lgi, as: 0  MIG 2g.20gb  14  3  0:2.
var toolSlice = regexp.MustCompile(`(?m)^[| ]*\d+ +MIG +(\S+) +\d+ +(\d+) +\d+:\d+[| \r]*$`)

// toolInstance is the one GPU instance of the profile in that answer.
func toolInstance(answer, profile string) (string, error) {
	var found []string
	for _, m := range toolSlice.FindAllStringSubmatch(answer, -1) {
		if m[1] == profile {
			found = append(found, m[2])
		}
	}
	if len(found) != 1 {
		return "", fmt.Errorf("the card's own tool names the instances %v of %s, want one", found, profile)
	}
	return found[0], nil
}

// toolAgrees is an error unless the exporter read one device, the card's own tool
// names the same card and instance with a program on it, and both have the same memory
// within 10 % or 64 MiB.
func toolAgrees(read map[exporterDevice]exporterRead, tool toolCard, instance string) error {
	r, err := oneDevice(read)
	if err != nil {
		return err
	}
	for d := range read {
		used, ok := tool.used[instance]
		if d.uuid != tool.uuid || d.instance != instance || !ok || tool.programs == 0 || !near(float64(used), float64(r.bytes)/(1<<20), 0.1, 64) {
			return fmt.Errorf("the exporter has %+v %s, the card's own tool %+v with the instance %q", d, r, tool, instance)
		}
	}
	return nil
}

// slicesAtZero is an error unless the exporter read so many devices, each twice or more
// and always without use.
func slicesAtZero(read map[exporterDevice]exporterRead, number int) error {
	for d, r := range read {
		if r.samples < 2 || r.percent != 0 {
			return fmt.Errorf("%+v is not at zero in two readings: %s", d, r)
		}
	}
	if len(read) != number {
		return fmt.Errorf("the exporter reads %d devices, want %d: %v", len(read), number, read)
	}
	return nil
}

// userStackReads is an error unless the answer to up{namespace=...} says that the user
// workload stack, and no other one, reads each of the jobs, and all that it reads is up.
func userStackReads(r thanosResult, jobs []string) error {
	if r.Status != "success" {
		return fmt.Errorf("the querier answers %q", r.Status)
	}
	up := map[string]bool{}
	for _, s := range r.Data.Result {
		if stack, _, _ := strings.Cut(s.Metric["prometheus"], "/"); stack != "openshift-user-workload-monitoring" {
			return fmt.Errorf("%s is read by the stack %q", s.Metric["job"], s.Metric["prometheus"])
		}
		if len(s.Value) != 2 || s.Value[1] != "1" {
			return fmt.Errorf("%s is not up: %v", s.Metric["job"], s.Value)
		}
		up[s.Metric["job"]] = true
	}
	for _, j := range jobs {
		if !up[j] {
			return fmt.Errorf("the user workload stack reads %v, not %s", slices.Sorted(maps.Keys(up)), j)
		}
	}
	return nil
}

// cutOf is how many slices of each profile the driver publishes; nil for a whole card.
func cutOf(devices []publishedDevice, driver string) map[string]int32 {
	var cut map[string]int32
	for _, d := range devices {
		if p := deviceText(d.Device, driver, "profile"); p != "" {
			if cut == nil {
				cut = map[string]int32{}
			}
			cut[p]++
		}
	}
	return cut
}

// nodeAsIs is what a change of the card's cut would change: the node's labels and
// annotations about it, and the devices of the driver.
func nodeAsIs(node *corev1.Node, devices []publishedDevice, driver string) string {
	var out []string
	for _, of := range []map[string]string{node.Labels, node.Annotations} {
		for k, v := range of {
			if strings.HasPrefix(k, "nvidia.com/mig") || strings.Contains(k, "opengpuaas.io/") {
				out = append(out, k+"="+v)
			}
		}
	}
	for _, d := range devices {
		out = append(out, strings.Join([]string{d.pool, d.Name, deviceText(d.Device, driver, "profile"), deviceText(d.Device, driver, "uuid")}, " "))
	}
	slices.Sort(out)
	return string(node.UID) + "\n" + strings.Join(out, "\n")
}
