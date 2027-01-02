//go:build !e2e || realcard

package e2e

// Without the tag e2e for realcard_groups_unit_test.go, as realcard_test.go; the
// suite of the simulated labs has no use for it.
//
// How zcard_test.go judges what it reads beside the product: the files of the
// Observe pages, the card's own tool, the cluster's monitoring and the node. What
// cannot be read is an error, never a zero or a missing figure.

import (
	"context"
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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// csvRows are the rows of a file of the Observe pages, by column. Without each of
// the columns, once, it is another file or an error page, also when it has no row.
func csvRows(file string, columns ...string) ([]map[string]string, error) {
	lines, err := csv.NewReader(strings.NewReader(file)).ReadAll()
	if err != nil || len(lines) == 0 {
		return nil, fmt.Errorf("a file of %d lines: %w", len(lines), errors.Join(err, errNoRow))
	}
	for _, column := range columns {
		if n := len(slices.DeleteFunc(slices.Clone(lines[0]), func(c string) bool { return c != column })); n != 1 {
			return nil, fmt.Errorf("the column %s is there %d times in %q: %w", column, n, lines[0], errNoRow)
		}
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
	rows, err := csvRows(file, column)
	if err != nil {
		return nil, err
	}
	rows = slices.DeleteFunc(rows, func(r map[string]string) bool { return r[column] != value })
	if len(rows) != 1 {
		return nil, fmt.Errorf("%d rows with the %s %q, want one: %w", len(rows), column, value, errNoRow)
	}
	return rows[0], nil
}

// figureLimits are the highest figures that a column can have.
var figureLimits = map[string]float64{"compute_percent": 100, "memory_used_gb": 1024, "temperature_celsius": 150, "power_watts": 2000}

// figure is the figure in a cell; one that is empty, not there or cannot be is an error.
func figure(row map[string]string, column string) (float64, error) {
	v, err := strconv.ParseFloat(row[column], 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", column, err)
	}
	limit, ok := figureLimits[column]
	if !ok {
		limit = math.MaxInt32
	}
	if !(v >= 0 && v <= limit) { // so also NaN
		return 0, fmt.Errorf("%s is %v, want from 0 to %v", column, v, limit)
	}
	return v, nil
}

// most is the highest figure of a column; empty cells have none.
func most(file, column string) (float64, error) {
	rows, err := csvRows(file, column)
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
func cardFigures(row map[string]string) (figures map[string]float64, read time.Time, err error) {
	figures = map[string]float64{}
	for _, column := range []string{"compute_percent", "memory_used_gb", "temperature_celsius", "power_watts", "read_at"} {
		v, ok := row[column]
		switch {
		case !ok:
			return nil, read, fmt.Errorf("no column %s: %w", column, errNoRow)
		case v == "":
		case strings.Contains(row["no_data_reason"], column+": "):
			return nil, read, fmt.Errorf("%s is %s, and there is none because of %q", column, v, row["no_data_reason"])
		case column != "read_at":
			if figures[column], err = figure(row, column); err != nil {
				return nil, read, err
			}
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
	_, use := figures["compute_percent"]
	if _, heat := figures["temperature_celsius"]; !use || !heat || !read.After(after) || found {
		return fmt.Errorf("the card has %v read at %v, a problem of them %v; want them read after %v", figures, read, found, after)
	}
	return nil
}

// figuresProblem reports whether problems.csv says that figures are missing, and what
// to do. Without the figures of any card, as on a cluster with one, the product says
// it once for all. Every row is looked at: a later one may say that the list is not whole.
func figuresProblem(file string) (what string, found bool, err error) {
	rows, err := csvRows(file, "problem", "fix", "no_data_reason")
	if err != nil {
		return "", false, err
	}
	first := ""
	for _, row := range rows {
		p := row["problem"]
		if strings.Contains(p, "cannot be read") || strings.HasPrefix(p, "Only the first ") {
			return "", false, fmt.Errorf("the problems may not be all: %s", p)
		}
		if p == "No GPU has a usage reading" || p == "DCGM figures are missing" {
			if first != "" && p != first {
				return "", false, fmt.Errorf("the problems say both %q and %q", first, p)
			}
			first, what, found = p, row["fix"], true
		}
	}
	return what, found, nil
}

// pageAgrees is an error unless a row of the Observe pages has, from a reading after a
// time, what the exporter saw at most since then: the use within 15 % or 5 points, the
// memory within 25 % or gb (the pages show 2^30 bytes as a GB). With a load of few
// percent that shows a load on the page, not its exact figure.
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

// cardHeading begins the page of the card of the run: the portal counts the cards of a
// pool from 1. What GPUNodeLayout says names it by the index of the hardware, from 0.
const cardHeading = "<h1>Card 1, "

// toolCard is what nvidia-smi says of the one card of the node.
type toolCard struct {
	uuid     string
	programs map[string]string // the types of the programs, C to compute, by GPU instance; "": the card
	used     map[string]int64  // the memory in MiB, by GPU instance; "": the card
}

// readTool reads the answer of nvidia-smi -q -x. What it does not know about the
// programs is an error: only an empty list says that there is none.
// Format not recorded: the names of these elements come from NVIDIA's description,
// not from an answer of a card.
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
				Text     string `xml:",chardata"`
				Programs []struct {
					XMLName  xml.Name
					Instance string `xml:"gpu_instance_id"`
					Type     string `xml:"type"`
				} `xml:",any"`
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
	card := toolCard{uuid: gpu.UUID, programs: map[string]string{}, used: map[string]int64{}}
	for instance, text := range used {
		number, ok := strings.CutSuffix(text, " MiB")
		mib, err := strconv.ParseInt(number, 10, 64)
		if !ok || err != nil {
			return toolCard{}, fmt.Errorf("the card's own tool has the memory %q of the instance %q", text, instance)
		}
		card.used[instance] = mib
	}
	if text := strings.TrimSpace(gpu.Processes.Text); text != "" {
		return toolCard{}, fmt.Errorf("the card's own tool says %q of its programs", text)
	}
	for _, p := range gpu.Processes.Programs {
		instance := p.Instance
		if instance == "N/A" && len(gpu.Slices) == 0 {
			instance = "" // a card that is not cut
		}
		_, there := card.used[instance]
		if p.XMLName.Local != "process_info" || !slices.Contains([]string{"C", "G", "C+G", "M+C"}, p.Type) || !there || instance == "" && len(gpu.Slices) > 0 {
			return toolCard{}, fmt.Errorf("the card's own tool has a %s of the type %q on the instance %q", p.XMLName.Local, p.Type, p.Instance)
		}
		card.programs[instance] += p.Type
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
		return "", fmt.Errorf("the card's own tool names the instances %v of %s, want one: %.300q", found, profile, answer)
	}
	return found[0], nil
}

// toolAgrees is an error unless the exporter read one device, the card's own tool
// names the same card and instance with a program that computes on it, and both have the same memory
// within 10 % or 64 MiB.
func toolAgrees(read map[exporterDevice]exporterRead, tool toolCard, instance string) error {
	r, err := oneDevice(read)
	if err != nil {
		return err
	}
	for d := range read {
		used, ok := tool.used[instance]
		if d.uuid != tool.uuid || d.instance != instance || !ok || !strings.Contains(tool.programs[instance], "C") || !near(float64(used), float64(r.bytes)/(1<<20), 0.1, 64) {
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

// userStackReads is an error unless the whole answer to up{namespace=...}[2m], asked at
// now, says that the user workload stack, and no other one, reads each of the jobs, and
// that all that it reads is up by a sample of the last 90 seconds.
func userStackReads(r thanosResult, jobs []string, now time.Time) error {
	if r.Status != "success" || r.Data.ResultType != "matrix" || len(r.Warnings)+len(r.Infos) > 0 {
		return fmt.Errorf("the querier answers %q with a %q, and the answer may be partial: %q %q", r.Status, r.Data.ResultType, r.Warnings, r.Infos)
	}
	up := map[string]bool{}
	for _, s := range r.Data.Result {
		if stack, _, _ := strings.Cut(s.Metric["prometheus"], "/"); stack != "openshift-user-workload-monitoring" {
			return fmt.Errorf("%s is read by the stack %q", s.Metric["job"], s.Metric["prometheus"])
		}
		if len(s.Values) == 0 {
			return fmt.Errorf("%s has no sample", s.Metric["job"])
		}
		at, value, err := exporterSample(s.Values[len(s.Values)-1])
		if age := now.Sub(at); err != nil || value != 1 || age > 90*time.Second || age < -30*time.Second {
			return fmt.Errorf("%s is %v at %s, and it is %s: %w", s.Metric["job"], value, at, now, errors.Join(err, errNoRow))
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
		memory, _ := deviceMemory(d.Device, driver)
		out = append(out, strings.Join([]string{d.pool, d.Name, deviceText(d.Device, driver, "profile"), deviceText(d.Device, driver, "uuid"), deviceText(d.Device, driver, "parentUUID"), memory.String()}, " "))
	}
	slices.Sort(out)
	return string(node.UID) + "\n" + strings.Join(out, "\n")
}

// inTime is an error when now, at which something was seen, is later than so long after from.
func inTime(now, from time.Time, long time.Duration) error {
	if now.After(from.Add(long)) {
		return fmt.Errorf("seen at %s, want it at most %s after %s", now, long, from)
	}
	return nil
}

// seenObject is an object as one look saw it; without a uid it was not there.
type seenObject struct {
	uid    types.UID
	ending bool
}

// endLook is one look at a reservation, all of it read by the time at.
type endLook struct {
	at                      time.Time
	reservation, pod, claim seenObject
	phase                   v1alpha1.GPUReservationPhase
}

// ownEnd judges the looks at a reservation that must end by its own time. It holds its
// pod and claim until its end. Then it is seen Expired, and at most so long after the
// end its pod and claim are gone; the reservation itself may go too, and is otherwise
// Expired until it is being deleted, then Releasing. Looks further
// apart than apart prove nothing.
type ownEnd struct {
	reservation, pod, claim types.UID
	end                     time.Time
	long, apart             time.Duration

	last          time.Time
	held, expired bool
}

// look reports whether the end is over; the looks come in their order.
func (w *ownEnd) look(l endLook) (bool, error) {
	last, ours := w.last, l.reservation.uid == w.reservation
	w.last = l.at
	switch {
	case !last.IsZero() && l.at.Sub(last) > w.apart:
		return false, fmt.Errorf("nothing was seen from %s to %s", last, l.at)
	case l.at.Before(w.end):
		w.held = l.reservation == seenObject{uid: w.reservation} && l.pod == seenObject{uid: w.pod} && l.claim == seenObject{uid: w.claim} && l.phase == v1alpha1.PhaseReserved
		if !w.held {
			return false, fmt.Errorf("before its end %s: %+v", w.end, l)
		}
		return false, nil
	case !w.held:
		return false, fmt.Errorf("it was not seen before its end %s", w.end)
	case l.reservation.uid != "" && !ours:
		return false, fmt.Errorf("another reservation has its name: %+v", l)
	}
	if err := inTime(l.at, w.end, w.long); err != nil {
		return false, err
	}
	going := l.phase == v1alpha1.PhaseExpired || l.phase == v1alpha1.PhaseReleasing && l.reservation.ending
	if w.expired && ours && !going {
		return false, fmt.Errorf("it was Expired before: %+v", l)
	}
	w.expired = w.expired || ours && l.phase == v1alpha1.PhaseExpired
	return w.expired && l.pod.uid != w.pod && l.claim.uid != w.claim, nil
}

// flaggedAgain is an error unless the reservation is called idle by a reading after back,
// when the source ran again, for an idle time that lies between from, just before the
// source was started, and that reading. The first reading after an outage covers the time
// since the try before it, and by rule (usage.Figures.Fold) the idle time starts there: at
// most one interval between two reads before from.
func flaggedAgain(g *v1alpha1.GPUReservation, from, back time.Time, interval time.Duration) error {
	err := idleAfter(g, back)
	if u := g.Status.Usage; err == nil && (u.UnknownSince != nil || u.IdleSince == nil || u.IdleSince.Time.Before(from.Add(-interval)) || u.IdleSince.After(u.SampledAt.Time)) {
		err = fmt.Errorf("unknown since %v, idle since %v by the reading of %v, want it idle since %s or at most %s before", u.UnknownSince, u.IdleSince, u.SampledAt, from, interval)
	}
	return err
}

// timedWrites notes the cluster's time just before each patch: in the end before the
// one that was made, whatever failed first.
type timedWrites struct {
	ownClient
	clock func(ctx context.Context) (time.Time, error)
	last  time.Time // zero when the clock gave none: the patch is sent all the same
}

func (w *timedWrites) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	w.last = time.Time{}
	for try := 0; try < 3 && w.last.IsZero(); try++ { // one lost answer does not end a long run
		if at, err := w.clock(ctx); err == nil {
			w.last = at
		}
	}
	return w.ownClient.Patch(ctx, obj, patch, opts...)
}

func podReady(p *corev1.Pod) bool {
	return p.DeletionTimestamp.IsZero() && slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// podOf is the one pod of the owner on the node, and how many there are. It is an error
// unless that one is ready and has the container; with a pod of another owner among them
// the number is -1.
func podOf(pods []corev1.Pod, owner types.UID, node, container string) (*corev1.Pod, int, error) {
	pods = slices.DeleteFunc(slices.Clone(pods), func(p corev1.Pod) bool { return p.Spec.NodeName != node })
	for i := range pods {
		if of := metav1.GetControllerOf(&pods[i]); of == nil || of.UID != owner {
			return nil, -1, fmt.Errorf("the pod %s on %s is of another workload", pods[i].Name, node)
		}
	}
	if len(pods) != 1 || !podReady(&pods[0]) || !slices.ContainsFunc(pods[0].Spec.Containers, func(c corev1.Container) bool { return c.Name == container }) {
		return nil, len(pods), fmt.Errorf("%d pods on %s, want one that is ready with the container %s", len(pods), node, container)
	}
	return &pods[0], 1, nil
}

// setOf is the one DaemonSet of the app, which is not being deleted: on OpenShift the
// driver's has the version of the node behind its name.
func setOf(sets []appsv1.DaemonSet, app string) (*appsv1.DaemonSet, error) {
	sets = slices.DeleteFunc(slices.Clone(sets), func(s appsv1.DaemonSet) bool { return s.Name != app && !strings.HasPrefix(s.Name, app+"-") })
	if len(sets) != 1 {
		return nil, fmt.Errorf("%d DaemonSets %s, want one", len(sets), app)
	}
	if sets[0].DeletionTimestamp != nil {
		return nil, fmt.Errorf("the DaemonSet %s is being deleted", sets[0].Name)
	}
	return &sets[0], nil
}
