package e2e

// No build tag, as settle_test.go: make test-unit checks the settings without
// a cluster (realcard_unit_test.go); the e2e build asks the cluster for them.
//
// The card the suite runs on. With nothing set it is the simulated driver's
// three pools, as always. E2E_REAL_CARD=1 says that the cluster has one real
// card instead: one pool, which then plays the part of all three, cut as
// E2E_CARD_LAYOUT says. Every other setting is then required, so that no value
// of the simulated driver is left by mistake. A size request is matched
// exactly with a size the driver publishes (gpureservation-pool-policy), so the
// sizes are the published ones: 9728Mi, 19968Mi and 40192Mi on an A100 80GB,
// never 10Gi, 20Gi or 40Gi.

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/internal/usage"
)

const (
	realCardEnv      = "E2E_REAL_CARD"      // 1: one real card; 0 or unset: the simulated driver
	sliceSizeEnv     = "E2E_SLICE_SIZE"     // the size the scenarios ask for (20Gi)
	cardLayoutEnv    = "E2E_CARD_LAYOUT"    // the slices of one card of the first pool, comma-separated; the whole memory for a card that is not cut
	gpuPoolEnv       = "E2E_GPU_POOL"       // the pool, a DeviceClass
	gpuDriverEnv     = "E2E_GPU_DRIVER"     // the DRA driver that publishes its devices
	gpuModelEnv      = "E2E_GPU_MODEL"      // the product name the driver publishes
	driverVersionEnv = "E2E_DRIVER_VERSION" // as the GPUPool's status has it
	cudaVersionEnv   = "E2E_CUDA_VERSION"   // as the GPUPool's status has it
	// clusterUIDEnv is the uid of the cluster's Namespace kube-system: the run
	// changes what the whole cluster shares, so it names the one it may change.
	clusterUIDEnv = "E2E_CLUSTER_UID"

	// Only TestStaticLayoutChangeFlagsReservation needs these two. The suite
	// cannot cut a real card: the command does, as bash <command> away, then
	// bash <command> back. It cuts the card, restarts the driver's plugin and
	// fails when it could not.
	recutCommandEnv = "E2E_RECUT_COMMAND"
	recutLayoutEnv  = "E2E_RECUT_LAYOUT" // the card after "away", without a slice of the asked size
)

// testPool is what the suite expects of one pool.
type testPool struct {
	name, driver, model        string
	driverVersion, cudaVersion string
	cards                      int
	slice                      string // the size the scenarios ask for there
	slices                     int    // how many of that size the pool has
	sizes                      string // every size of the pool, comma-separated, as its GPUPool publishes them
	layout                     string // the slices of one card of the first pool, smallest first, comma-separated
	cardMemory                 string // one card's memory, as its GPUPool publishes it
}

// cardSettings are the pools of the run. On a real card the three are one.
type cardSettings struct {
	real                            bool
	first, second, third            testPool
	productAttribute, cardAttribute string // --product-attribute and --card-attribute of the install
	recutCommand, recutSizes        string // what re-cuts a real card, and the sizes it then has
	cluster                         string // real: the uid of the cluster the run is for
}

var uidText = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// readCardSettings reads the settings; a wrong one, or one that another
// contradicts, is an error and never a default.
func readCardSettings(getenv func(string) string) (cardSettings, error) {
	var zero cardSettings
	set := cardSettings{
		first:            testPool{name: "gpu-a.example.com", driver: "gpu-a.example.com", model: "SIM-A-80GB", driverVersion: "580.65.6", cudaVersion: "13.0.0", cards: 2},
		second:           testPool{name: "gpu-b.example.com", driver: "gpu-b.example.com", model: "SIM-B-80GB", driverVersion: "580.65.6", cudaVersion: "13.0.0", cards: 2, slice: "40Gi", slices: 2, sizes: "40Gi,80Gi", cardMemory: "80Gi"},
		third:            testPool{name: "gpu-c.example.com", driver: "gpu-c.example.com", model: "SIM-C-80GB", driverVersion: "570.172.8", cudaVersion: "12.8.0", cards: 2, slice: "80Gi", slices: 2, sizes: "80Gi", cardMemory: "80Gi"},
		productAttribute: "model", cardAttribute: "uuid",
	}
	size, layout := cmp.Or(getenv(sliceSizeEnv), "20Gi"), cmp.Or(getenv(cardLayoutEnv), "20Gi,20Gi,20Gi,20Gi")
	names := []struct {
		env  string
		into *string
	}{
		{gpuPoolEnv, &set.first.name}, {gpuDriverEnv, &set.first.driver}, {gpuModelEnv, &set.first.model},
		{driverVersionEnv, &set.first.driverVersion}, {cudaVersionEnv, &set.first.cudaVersion}, {clusterUIDEnv, &set.cluster},
	}

	switch v := getenv(realCardEnv); v {
	case "", "0":
		for _, n := range names {
			if getenv(n.env) != "" {
				return zero, fmt.Errorf("%s is set but %s is not 1: it names a real card", n.env, realCardEnv)
			}
		}
	case "1":
		set.real = true
		var errs []error
		for _, env := range []string{sliceSizeEnv, cardLayoutEnv} {
			if getenv(env) == "" {
				errs = append(errs, fmt.Errorf("%s is not set: %s=1 needs it", env, realCardEnv))
			}
		}
		for _, n := range names {
			*n.into = getenv(n.env)
			switch {
			case *n.into == "":
				errs = append(errs, fmt.Errorf("%s is not set: %s=1 needs it", n.env, realCardEnv))
			case strings.HasSuffix(*n.into, ".example.com"), strings.HasPrefix(*n.into, "SIM-"):
				errs = append(errs, fmt.Errorf("%s=%s is of the simulated driver, and %s=1 says the card is real", n.env, *n.into, realCardEnv))
			}
		}
		if set.cluster != "" && !uidText.MatchString(set.cluster) {
			errs = append(errs, fmt.Errorf("%s=%q is no uid of a Namespace", clusterUIDEnv, set.cluster))
		}
		if len(errs) > 0 {
			return zero, errors.Join(errs...)
		}
		set.first.cards = 1
		// The attributes of the NVIDIA driver (deploy/overlays/nvidia-example).
		set.productAttribute, set.cardAttribute = "productName", "parentUUID"
	default:
		return zero, fmt.Errorf("%s=%q is neither 0 nor 1", realCardEnv, v)
	}

	if err := set.first.cut(size, layout); err != nil {
		return zero, err
	}
	if set.real {
		set.second, set.third = set.first, set.first
	}
	if err := set.recut(getenv(recutCommandEnv), getenv(recutLayoutEnv)); err != nil {
		return zero, err
	}
	return set, nil
}

// recut reads the two settings of the re-cut. With a slice of the asked size
// left, the reserved one could still be published and the scenario would wait
// for nothing.
func (c *cardSettings) recut(command, layout string) error {
	switch {
	case command == "" && layout == "":
		return nil
	case !c.real:
		return fmt.Errorf("%s or %s is set but %s is not 1: the suite re-cuts the simulated card itself", recutCommandEnv, recutLayoutEnv, realCardEnv)
	case command == "" || layout == "":
		return fmt.Errorf("%s=%q and %s=%q: a re-cut needs both", recutCommandEnv, command, recutLayoutEnv, layout)
	}
	var all []resource.Quantity
	for s := range strings.SplitSeq(layout, ",") {
		q, err := positiveQuantity(recutLayoutEnv, s)
		if err != nil {
			return err
		}
		if q.String() == c.first.slice {
			return fmt.Errorf("%s=%s keeps a slice of the asked size %s: the reserved one may stay", recutLayoutEnv, layout, c.first.slice)
		}
		all = append(all, q)
	}
	c.recutCommand, c.recutSizes = command, sizesText(all)
	return nil
}

// checkPublished compares a real card's settings with the cluster: the pools
// of the policies, and what the driver publishes. Everything of the driver
// must be of the one physical card: parts of two cards can add up to its cut.
func (c cardSettings) checkPublished(pools string, published []resourcev1.ResourceSlice) error {
	p := c.first
	if strings.TrimSpace(pools) != p.name {
		return fmt.Errorf("the policies offer the pools %q, want only %s=%s", pools, gpuPoolEnv, p.name)
	}
	var memories []resource.Quantity
	parent := ""
	for _, s := range published {
		if s.Spec.Driver != p.driver {
			continue
		}
		for _, d := range s.Spec.Devices {
			if model := deviceText(d, p.driver, c.productAttribute); model != p.model {
				return fmt.Errorf("device %s of %s has the %s %q, want %s=%s", d.Name, p.driver, c.productAttribute, model, gpuModelEnv, p.model)
			}
			of := deviceText(d, p.driver, "parentUUID")
			if of == "" && deviceText(d, p.driver, "profile") == "" {
				of = deviceText(d, p.driver, "uuid") // a card that is not cut
			}
			if of == "" {
				return fmt.Errorf("device %s of %s does not say which card it is of", d.Name, p.driver)
			}
			if parent != "" && of != parent {
				return fmt.Errorf("the driver %s publishes devices of the cards %s and %s, want one card", p.driver, parent, of)
			}
			parent = of
			memory, ok := d.Capacity["memory"]
			if !ok {
				memory, ok = d.Capacity[resourcev1.QualifiedName(p.driver+"/memory")]
			}
			if !ok {
				return fmt.Errorf("device %s of %s publishes no memory", d.Name, p.driver)
			}
			memories = append(memories, memory.Value)
		}
	}
	if len(memories) == 0 {
		return fmt.Errorf("the driver %s=%s publishes no device", gpuDriverEnv, p.driver)
	}
	if got := layoutText(memories); got != p.layout {
		return fmt.Errorf("the driver %s publishes the slices %s, want %s=%s", p.driver, got, cardLayoutEnv, p.layout)
	}
	return nil
}

// cardState is what a run on a real card reads of the cluster before it changes
// anything, and again at its end.
type cardState struct {
	cluster      string            // the uid of the Namespace kube-system
	params       map[string]string // the policy parameters
	published    []resourcev1.ResourceSlice
	claims       []resourcev1.ResourceClaim
	reservations []string // every GPUReservation, as namespace/name
	leftovers    []string // what an interrupted GPU stack switch scenario left
}

// ready is an error unless the cluster is the one named, its card the one of the
// settings with nothing on it, and every setting that a scenario changes at the
// product's own value: a run that could not put one back leaves another, and the
// next run would keep it for good. Nothing is repaired here.
func (c cardSettings) ready(s cardState) error {
	if c.cluster == "" || s.cluster != c.cluster {
		return fmt.Errorf("the cluster is %q, want %s=%s", s.cluster, clusterUIDEnv, c.cluster)
	}
	if err := defaultTimes(s.params); err != nil {
		return err
	}
	if err := c.checkPublished(s.params["pools"], s.published); err != nil {
		return err
	}
	if len(s.reservations) > 0 {
		return fmt.Errorf("the cluster has the reservations %v, want none", s.reservations)
	}
	for _, claim := range s.claims {
		if claim.Status.Allocation == nil {
			continue
		}
		for _, r := range claim.Status.Allocation.Devices.Results {
			if r.Driver == c.first.driver {
				return fmt.Errorf("the claim %s/%s holds the device %s, want the card free", claim.Namespace, claim.Name, r.Device)
			}
		}
	}
	if s.params["switchGPUStack"] == "true" || len(s.leftovers) > 0 {
		return fmt.Errorf("the GPU stack switch is %q and its scenario left %v: take it away first", s.params["switchGPUStack"], s.leftovers)
	}
	return nil
}

// defaultTimes is an error unless the three idle settings are the product's own
// (a value of its own counts, so does none), and the minimum duration is not the
// one the suite sets for its run.
func defaultTimes(params map[string]string) error {
	var got usage.Settings
	var errs [3]error
	got.Threshold, errs[0] = usage.ParseThreshold(params[usage.ParamIdleThreshold])
	got.Release, errs[1] = usage.ParseRelease(params[usage.ParamIdleRelease])
	got.ReleaseDelay, errs[2] = usage.ParseReleaseDelay(params[usage.ParamIdleReleaseDelay])
	if err := errors.Join(errs[:]...); err != nil {
		return err
	}
	if want := usage.DefaultSettings(); got != want {
		return fmt.Errorf("the idle settings are %+v, want the product's %+v: an interrupted run left them, or the site has others: put %s, %s and %s of the policy parameters back first",
			got, want, usage.ParamIdleThreshold, usage.ParamIdleRelease, usage.ParamIdleReleaseDelay)
	}
	if params["minimumDuration"] == suiteMinimum {
		return fmt.Errorf("minimumDuration is %s, left by an interrupted run: put it back first", suiteMinimum)
	}
	return nil
}

// suiteMinimum is the minimum duration of a reservation during a run.
const suiteMinimum = "1s"

// restored is an error when the policy parameters are not those of the start.
func restored(before, after map[string]string) error {
	var changed []string
	for _, key := range slices.Sorted(maps.Keys(before)) {
		if v, ok := after[key]; !ok || v != before[key] {
			changed = append(changed, fmt.Sprintf("%s was %q and is %q (set %v)", key, before[key], v, ok))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(after)) {
		if _, ok := before[key]; !ok {
			changed = append(changed, fmt.Sprintf("%s was not set and is %q", key, after[key]))
		}
	}
	if len(changed) > 0 {
		return fmt.Errorf("the policy parameters are not as they were: %s", strings.Join(changed, "; "))
	}
	return nil
}

// deviceText is a text attribute of a device, "" for none; a driver may write
// its own attributes with or without its name before them.
func deviceText(d resourcev1.Device, driver, name string) string {
	for _, key := range []string{name, driver + "/" + name} {
		if v := d.Attributes[resourcev1.QualifiedName(key)].StringValue; v != nil {
			return *v
		}
	}
	return ""
}

// cut fills in what follows from the asked size and the layout of each card.
func (p *testPool) cut(size, layout string) error {
	asked, err := positiveQuantity(sliceSizeEnv, size)
	if err != nil {
		return err
	}
	var all []resource.Quantity
	var memory resource.Quantity
	perCard := 0
	for s := range strings.SplitSeq(layout, ",") {
		q, err := positiveQuantity(cardLayoutEnv, s)
		if err != nil {
			return err
		}
		if q.Cmp(asked) == 0 {
			perCard++
		}
		all = append(all, q)
		memory.Add(q)
	}
	if perCard == 0 {
		return fmt.Errorf("%s=%s: no slice of %s=%s has that size, no request could be satisfied", sliceSizeEnv, size, cardLayoutEnv, layout)
	}
	p.slice, p.slices, p.cardMemory = asked.String(), perCard*p.cards, memory.String()
	p.layout, p.sizes = layoutText(all), sizesText(all)
	return nil
}

// layoutText is the slices of a card, smallest first, comma-separated.
func layoutText(qs []resource.Quantity) string {
	qs = slices.SortedFunc(slices.Values(qs), func(a, b resource.Quantity) int { return a.Cmp(b) })
	texts := make([]string, len(qs))
	for i := range qs {
		texts[i] = qs[i].String()
	}
	return strings.Join(texts, ",")
}

func positiveQuantity(env, text string) (resource.Quantity, error) {
	q, err := resource.ParseQuantity(text)
	if err != nil {
		return q, fmt.Errorf("%s: %q is not a memory size: %w", env, text, err)
	}
	if q.Sign() <= 0 {
		return q, fmt.Errorf("%s: %q is not above zero", env, text)
	}
	return q, nil
}

// sizesText is the distinct sizes, smallest first, comma-separated, as a
// GPUPool publishes them.
func sizesText(qs []resource.Quantity) string {
	return strings.Join(slices.Compact(strings.Split(layoutText(qs), ",")), ",")
}

// pools are the different pools of the run: three, or the one of a real card.
func (c cardSettings) pools() []testPool {
	if c.real {
		return []testPool{c.first}
	}
	return []testPool{c.first, c.second, c.third}
}

// parallel is how many scenarios may run at once: each holds at most two
// slices of the first pool (TestMain).
func (c cardSettings) parallel() int { return min(4, max(1, c.first.slices/2)) }

// times is the memory of n slices of the asked size, for a quota.
func (p testPool) times(n int64) string {
	q := resource.MustParse(p.slice)
	q.Mul(n)
	return q.String()
}

// wholeGB is the least whole number of GB that holds n slices of the asked
// size: the portal's forms take whole GB only.
func (p testPool) wholeGB(n int64) int64 {
	q := resource.MustParse(p.times(n))
	return (q.Value() + 1<<30 - 1) / (1 << 30)
}

// sizeList is every size of the pool, smallest first.
func (p testPool) sizeList() []string { return strings.Split(p.sizes, ",") }

// nearestLarger is the smallest size of the pool above the one given, "" for
// none.
func (p testPool) nearestLarger(size string) string {
	q := resource.MustParse(size)
	for _, s := range p.sizeList() {
		if larger := resource.MustParse(s); larger.Cmp(q) > 0 {
			return s
		}
	}
	return ""
}

// respelled is the asked size written in another unit, which means the same:
// 40960Mi for 40Gi.
func (p testPool) respelled() string {
	q := resource.MustParse(p.slice)
	if text := fmt.Sprintf("%dMi", q.Value()>>20); text != p.slice {
		return text
	}
	return fmt.Sprintf("%dKi", q.Value()>>10)
}

// gpuUUID is a GPU or a slice in what nvidia-smi -L prints.
var gpuUUID = regexp.MustCompile(`\(UUID: ((?:GPU|MIG)-[^)\s]+)\)`)

// gpuUUIDs is what a pod may use, from what nvidia-smi -L printed in it: its
// slices, or its whole cards when no line names a slice (the card of a slice is
// always printed above it). Sorted, each once per line that names it, so a pod
// that sees more than its own device shows more than one.
func gpuUUIDs(log string) []string {
	var cards, migs []string
	for _, m := range gpuUUID.FindAllStringSubmatch(log, -1) {
		if strings.HasPrefix(m[1], "MIG-") {
			migs = append(migs, m[1])
		} else {
			cards = append(cards, m[1])
		}
	}
	if len(migs) > 0 {
		cards = migs
	}
	slices.Sort(cards)
	return cards
}

// title is the pool's name as the product computes it: its model and the
// memory of a card.
func (p testPool) title() string { return p.model + " " + gbLabel(p.cardMemory) }

// pageTitle is title as the pages say it: the size once when the model ends in
// it ("SIM-A 80 GB"), and a no-break space before GB.
func (p testPool) pageTitle() string {
	size := gbLabel(p.cardMemory)
	return strings.TrimSuffix(p.model, "-"+strings.ReplaceAll(size, " ", "")) + " " + noBreak(size)
}

// noBreak is a size with the no-break space that the pages put before GB.
func noBreak(size string) string { return strings.ReplaceAll(size, " ", "\u00a0") }

// gbLabel is a size as the portal's pages must say it: GiB written "GB",
// rounded to a whole number, or to one decimal below 10. It is written here
// again on purpose: a test that asked the product for its text would not see a
// wrong one.
func gbLabel(text string) string {
	q := resource.MustParse(text)
	g := q.AsApproximateFloat64() / (1 << 30)
	if tenths := math.Round(g * 10); tenths < 100 {
		return strings.TrimSuffix(fmt.Sprintf("%.1f", tenths/10), ".0") + " GB"
	}
	return fmt.Sprintf("%.0f GB", math.Round(g))
}
