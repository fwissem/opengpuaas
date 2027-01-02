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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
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
	// names the one cluster it may use.
	clusterUIDEnv = "E2E_CLUSTER_UID"

	// The ServiceAccount, as namespace/name, and its uid, that reads the
	// platform's and the controller's metrics, in every group. The session makes it,
	// gives it its rights and takes it away; the suite makes no right for it.
	exporterReaderEnv    = "E2E_EXPORTER_READER"
	exporterReaderUIDEnv = "E2E_EXPORTER_READER_UID"

	// The one right to change the cluster's own settings on a real card: the name of
	// the group that runs, settingsGroup or idleGroup for policy parameters, or
	// outageGroup for the exporter of the node and the controller, which it stops and
	// starts. hack/e2e-real-card.sh refuses it with any other group, and these three
	// without it. The session saves what they change before, and restores and compares
	// it after, also after a run that was killed; each scenario puts its own change
	// back too.
	changeSettingsEnv = "E2E_CHANGE_SETTINGS"
	settingsGroup     = "settings"
	idleGroup         = "idle"
	outageGroup       = "outage"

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
	productAttribute, cardAttribute string     // --product-attribute and --card-attribute of the install
	recutCommand, recutSizes        string     // what re-cuts a real card, and the sizes it then has
	cluster                         string     // real: the uid of the cluster the run is for
	idle                            idleParams // real: the idle settings the cluster must have
	reader, readerUID               string     // real: who reads the metrics
	changes                         string     // real: the group that may change parameters, a key of changeable; "" for none
}

// idleParams are the idle settings as the policy parameters have them. Only the
// threshold has an effect. The release and its delay are stored and do nothing, and
// that is what the scenarios of use and idle show with them set.
type idleParams struct {
	threshold, delay time.Duration
	release          bool
}

// ownIdle are the idle settings of an install that sets none.
func ownIdle() idleParams {
	return idleParams{threshold: usage.DefaultThreshold, delay: usage.DefaultReleaseDelay}
}

// readIdleParams reads the three values of the policy parameters; an empty one is
// the install's own.
func readIdleParams(threshold, delay, release string) (idleParams, error) {
	p := ownIdle()
	var errs [3]error
	p.threshold, errs[0] = usage.ParseThreshold(threshold)
	if delay != "" {
		if p.delay, errs[1] = time.ParseDuration(delay); errs[1] == nil && p.delay < usage.MinReleaseDelay {
			errs[1] = fmt.Errorf("%s is %s, want at least %s", usage.ParamIdleReleaseDelay, delay, usage.MinReleaseDelay)
		}
	}
	if p.release = usage.ReleaseAsked(release); !p.release && release != "" && release != usage.ReleaseOff {
		errs[2] = fmt.Errorf("%s is %q, want On or Off", usage.ParamIdleRelease, release)
	}
	return p, errors.Join(errs[:]...)
}

// changeable are the policy parameters that each group with the right to change
// something may change on a real card (outageGroup none), and no other group may
// change any.
var changeable = map[string][]string{
	settingsGroup: {
		"stopGracePeriod", "timedDefault.default", "timedMaximum.default", "teamLabel", "migMode", "migTechnologyPreviewAcknowledged",
		hwprofile.ParamProfiles, "expiryNoticeHours", "notificationEvents",
	},
	idleGroup:   {usage.ParamIdleRelease},
	outageGroup: {},
}

// mayChange reports whether the suite may change a policy parameter: each one
// with the simulated driver, and on a real card those of the group that runs.
func (c cardSettings) mayChange(key string) bool {
	return !c.real || slices.Contains(changeable[c.changes], key)
}

var (
	uidText     = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	accountText = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*/[a-z0-9][a-z0-9.-]*$`)
)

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
	changes := getenv(changeSettingsEnv)

	switch v := getenv(realCardEnv); v {
	case "", "0":
		for _, n := range names {
			if getenv(n.env) != "" {
				return zero, fmt.Errorf("%s is set but %s is not 1: it names a real card", n.env, realCardEnv)
			}
		}
		if changes != "" {
			return zero, fmt.Errorf("%s is set but %s is not 1: it is for a real card", changeSettingsEnv, realCardEnv)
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
		if set.changes = changes; changes != "" && changeable[changes] == nil {
			errs = append(errs, fmt.Errorf("%s=%q: want %s, %s or %s", changeSettingsEnv, changes, settingsGroup, idleGroup, outageGroup))
		}
		errs = append(errs, set.ofSession(getenv)...)
		if err := errors.Join(errs...); err != nil {
			return zero, err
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

// ofSession reads what the session made and set: the reader of the metrics for every
// run, and for one with use and idle both idle times, with the release On: it must
// do nothing. The group idle starts with it Off and sets it On on the way. Without
// the times the cluster must have the install's own idle settings.
func (c *cardSettings) ofSession(getenv func(string) string) (errs []error) {
	c.idle = ownIdle()
	c.reader, c.readerUID = getenv(exporterReaderEnv), getenv(exporterReaderUIDEnv)
	if !accountText.MatchString(c.reader) || !uidText.MatchString(c.readerUID) {
		errs = append(errs, fmt.Errorf("%s=%q and %s=%q: want namespace/name of a ServiceAccount and its uid", exporterReaderEnv, c.reader, exporterReaderUIDEnv, c.readerUID))
	}
	times := []string{idleThresholdEnv, idleReleaseDelayEnv}
	var missing []error
	for _, env := range times {
		if getenv(env) == "" {
			missing = append(missing, fmt.Errorf("%s is not set: a run with use and idle needs both of %v, another one none", env, times))
		}
	}
	if len(missing) == len(times) && c.changes != idleGroup {
		return errs
	}
	if len(missing) > 0 {
		return append(errs, missing...)
	}
	var err error
	if c.idle, err = readIdleParams(getenv(idleThresholdEnv), getenv(idleReleaseDelayEnv), ""); err != nil {
		errs = append(errs, fmt.Errorf("%v: %w", times, err))
	}
	c.idle.release = c.changes != idleGroup
	return errs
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

// publishedDevice is a device and the pool of the driver that it is in.
type publishedDevice struct {
	pool string
	resourcev1.Device
}

// currentDevices is what the driver publishes now. It is an error while a pool is
// not one whole generation, or when a device is there twice: what is added up or
// looked up would then not be the card.
func currentDevices(published []resourcev1.ResourceSlice, driver string) ([]publishedDevice, error) {
	var out []publishedDevice
	pools, seen, parts := map[string]resourcev1.ResourcePool{}, map[string]bool{}, map[string]int64{}
	for _, s := range published {
		p := s.Spec.Pool
		if s.Spec.Driver != driver {
			continue
		}
		if first, ok := pools[p.Name]; ok && p != first {
			return nil, fmt.Errorf("the pool %s of %s has the generations %d and %d, want one: the driver is still changing it", p.Name, driver, first.Generation, p.Generation)
		}
		pools[p.Name] = p
		parts[p.Name]++
		for _, d := range s.Spec.Devices {
			for _, key := range []string{p.Name + "/" + d.Name, deviceText(d, driver, "uuid")} {
				if key != "" && seen[key] {
					return nil, fmt.Errorf("the driver %s publishes the device %s twice", driver, key)
				}
				seen[key] = true
			}
			out = append(out, publishedDevice{p.Name, d})
		}
	}
	for name, p := range pools {
		if parts[name] != p.ResourceSliceCount {
			return nil, fmt.Errorf("the pool %s of %s has %d of its %d slices", name, driver, parts[name], p.ResourceSliceCount)
		}
	}
	return out, nil
}

// onCard is what the driver publishes, and its node: an error unless every device is of
// the card with the uuid, on one node.
func onCard(published []resourcev1.ResourceSlice, driver, uuid string) (node string, devices []publishedDevice, err error) {
	if devices, err = currentDevices(published, driver); err != nil {
		return "", nil, err
	}
	right := uuid != "" && len(devices) > 0
	for _, s := range published {
		if n := ptr.Deref(s.Spec.NodeName, ""); s.Spec.Driver == driver {
			right, node = right && n != "" && (node == "" || n == node), n
		}
	}
	for _, d := range devices {
		right = right && cmp.Or(deviceText(d.Device, driver, "parentUUID"), deviceText(d.Device, driver, "uuid")) == uuid
	}
	if !right {
		return "", nil, fmt.Errorf("the %d devices of %s are not all of the card %q on one node, as %s", len(devices), driver, uuid, node)
	}
	return node, devices, nil
}

// checkPublished compares a real card's settings with the cluster: the pools
// of the policies, and what the driver publishes. Everything of the driver
// must be of the one physical card, on one node: parts of two cards can add up to its
// cut. It returns the card's uuid and its node.
func (c cardSettings) checkPublished(pools string, published []resourcev1.ResourceSlice) (parent, node string, err error) {
	p := c.first
	if strings.TrimSpace(pools) != p.name {
		return "", "", fmt.Errorf("the policies offer the pools %q, want only %s=%s", pools, gpuPoolEnv, p.name)
	}
	devices, err := currentDevices(published, p.driver)
	if err != nil {
		return "", "", err
	}
	var memories []resource.Quantity
	for _, d := range devices {
		if model := deviceText(d.Device, p.driver, c.productAttribute); model != p.model {
			return "", "", fmt.Errorf("device %s of %s has the %s %q, want %s=%s", d.Name, p.driver, c.productAttribute, model, gpuModelEnv, p.model)
		}
		of := deviceText(d.Device, p.driver, "parentUUID")
		if of == "" && deviceText(d.Device, p.driver, "profile") == "" {
			of = deviceText(d.Device, p.driver, "uuid") // a card that is not cut
		}
		if of == "" {
			return "", "", fmt.Errorf("device %s of %s does not say which card it is of", d.Name, p.driver)
		}
		if parent != "" && of != parent {
			return "", "", fmt.Errorf("the driver %s publishes devices of the cards %s and %s, want one card", p.driver, parent, of)
		}
		parent = of
		memory, ok := deviceMemory(d.Device, p.driver)
		if !ok {
			return "", "", fmt.Errorf("device %s of %s publishes no memory", d.Name, p.driver)
		}
		memories = append(memories, memory)
	}
	if len(memories) == 0 {
		return "", "", fmt.Errorf("the driver %s=%s publishes no device", gpuDriverEnv, p.driver)
	}
	if got := layoutText(memories); got != p.layout {
		return "", "", fmt.Errorf("the driver %s publishes the slices %s, want %s=%s", p.driver, got, cardLayoutEnv, p.layout)
	}
	node, _, err = onCard(published, p.driver, parent)
	return parent, node, err
}

// cardState is what a run on a real card reads of the cluster before it writes
// anything, and again at its end.
type cardState struct {
	cluster      string            // the uid of the Namespace kube-system
	reader       string            // the uid of the ServiceAccount that reads the metrics
	params       map[string]string // the policy parameters
	published    []resourcev1.ResourceSlice
	parent, node string               // the uuid of the card and its node, set by ready
	nodes        map[string]types.UID // the nodes that are not being deleted
	controller   types.UID            // the Deployment of the controller; "" when it is being deleted
	claims       []resourcev1.ResourceClaim
	reservations []string             // every GPUReservation, as namespace/name
	pools        map[string]string    // the uid and the spec of each GPUPool, by its name
	teams        map[string]string    // the uid of each GPUTeam, by its name
	admins       []string             // the subjects of the portal's administrators, sorted
	leftovers    []string             // what an interrupted run left
	uids         map[string]types.UID // what the suite changes and did not make, by sharedKey
}

func sharedKey(obj client.Object) string {
	return fmt.Sprintf("%T %s", obj, client.ObjectKeyFromObject(obj))
}

// keep notes which object it is: no uid for one that is being deleted.
func (s *cardState) keep(obj client.Object) {
	if s.uids == nil {
		s.uids = map[string]types.UID{}
	}
	uid := obj.GetUID()
	if obj.GetDeletionTimestamp() != nil {
		uid = ""
	}
	s.uids[sharedKey(obj)] = uid
}

// had reports whether obj was there at the start of the run, also when it was being deleted.
func (s *cardState) had(obj client.Object) bool {
	_, ok := s.uids[sharedKey(obj)]
	return ok
}

// identify gives obj, which the suite did not make, the uid that it had at the start of
// the run, so that no other one of its name is changed (shared). One without is an error.
// s is nil with the simulated driver: obj then stays as it is.
func (s *cardState) identify(obj client.Object) error {
	if s == nil {
		return nil
	}
	uid := s.uids[sharedKey(obj)]
	if uid == "" {
		return fmt.Errorf("%s was not there when the run began, or was being deleted: %w", sharedKey(obj), errNotOurs)
	}
	obj.SetUID(uid)
	return nil
}

// ready is an error unless the cluster is the one named, set as the session has
// to set it, and its card the one of the settings with nothing on it. The suite
// repairs and changes nothing there.
func (c cardSettings) ready(s *cardState) error {
	if c.cluster == "" || s.cluster != c.cluster {
		return fmt.Errorf("the cluster is %q, want %s=%s", s.cluster, clusterUIDEnv, c.cluster)
	}
	if s.reader != c.readerUID {
		return fmt.Errorf("the ServiceAccount %s has the uid %q, want %s=%s", c.reader, s.reader, exporterReaderUIDEnv, c.readerUID)
	}
	if err := c.sessionSettings(s.params); err != nil {
		return err
	}
	var err error
	if s.parent, s.node, err = c.checkPublished(s.params["pools"], s.published); err != nil {
		return err
	}
	if s.nodes[s.node] == "" || s.controller == "" {
		return fmt.Errorf("the node %s has the uid %q and the controller's Deployment %q: one of them is not there or is being deleted", s.node, s.nodes[s.node], s.controller)
	}
	if _, ok := s.pools[c.first.name]; !ok || len(s.pools) != 1 {
		return fmt.Errorf("the cluster has the GPUPools %v, want only %s", s.pools, c.first.name)
	}
	if len(s.reservations) > 0 {
		return fmt.Errorf("the cluster has the reservations %v, want none", s.reservations)
	}
	for _, claim := range s.claims {
		if claim.Status.Allocation == nil {
			return fmt.Errorf("the claim %s/%s waits for a device and may get the card: want no claim that waits", claim.Namespace, claim.Name)
		}
		for _, r := range claim.Status.Allocation.Devices.Results {
			if r.Driver == c.first.driver {
				return fmt.Errorf("the claim %s/%s holds the device %s, want the card free", claim.Namespace, claim.Name, r.Device)
			}
		}
	}
	if s.params["switchGPUStack"] == "true" || len(s.leftovers) > 0 {
		return fmt.Errorf("the GPU stack switch is %q and an interrupted run left %v: take it away first", s.params["switchGPUStack"], s.leftovers)
	}
	return nil
}

// sessionSettings is an error, with the command that sets them, unless the
// settings of the whole cluster are those of the run: a minimum duration of a
// second, and the idle times of the run. The session owns them, and puts them
// back after the run, also after one that was killed.
func (c cardSettings) sessionSettings(params map[string]string) error {
	got, err := readIdleParams(params[usage.ParamIdleThreshold], params[usage.ParamIdleReleaseDelay], params[usage.ParamIdleRelease])
	if err == nil && got == c.idle && params["minimumDuration"] == suiteMinimum {
		return nil
	}
	release := usage.ReleaseOff
	if c.idle.release {
		release = "On"
	}
	return errors.Join(err, fmt.Errorf("the idle settings are %+v and the minimum duration is %q, want %+v and %q: the session sets them before the run and puts them back after it: %s",
		got, params["minimumDuration"], c.idle, suiteMinimum, paramsCommand(map[string]string{
			"minimumDuration": suiteMinimum, usage.ParamIdleThreshold: c.idle.threshold.String(),
			usage.ParamIdleRelease: release, usage.ParamIdleReleaseDelay: c.idle.delay.String(),
		})))
}

// paramsCommand is what sets policy parameters as the cluster administrator.
func paramsCommand(data map[string]string) string {
	body, _ := json.Marshal(map[string]any{"data": data})
	return "oc -n opengpuaas patch configmap opengpuaas-policy-params --type=merge -p '" + string(body) + "'"
}

// sameSetting reports whether two values of a policy parameter say the same: 2m
// is 2m0s.
func sameSetting(a, b string) bool {
	da, erra := time.ParseDuration(a)
	db, errb := time.ParseDuration(b)
	return a == b || erra == nil && errb == nil && da == db
}

// suiteMinimum is the minimum duration of a reservation during a run.
const suiteMinimum = "1s"

// asBefore is an error when the cluster is not as it was at the start: another
// policy parameter, GPUPool, GPUTeam, administrator, card, node of the card or controller.
func (s cardState) asBefore(before cardState) error {
	err := restored(before.params, s.params)
	if s.parent != before.parent {
		err = errors.Join(err, fmt.Errorf("the card was %s and is %s", before.parent, s.parent))
	}
	if was, is := before.nodes[before.node], s.nodes[s.node]; s.node != before.node || is != was {
		err = errors.Join(err, fmt.Errorf("the node of the card was %s, uid %s, and is %s, uid %s", before.node, was, s.node, is))
	}
	if s.controller != before.controller {
		err = errors.Join(err, fmt.Errorf("the controller's Deployment was %s and is %s", before.controller, s.controller))
	}
	if !maps.Equal(s.pools, before.pools) {
		err = errors.Join(err, fmt.Errorf("the GPUPools were %v and are %v", before.pools, s.pools))
	}
	if !maps.Equal(s.teams, before.teams) {
		err = errors.Join(err, fmt.Errorf("the GPUTeams were %v and are %v", before.teams, s.teams))
	}
	if !slices.Equal(s.admins, before.admins) {
		err = errors.Join(err, fmt.Errorf("the portal's administrators were %v and are %v", before.admins, s.admins))
	}
	return err
}

// candidateKeyPrefix starts the candidate team label key TestTeamLabelKeyChange
// writes (the suffix is the run's).
const candidateKeyPrefix = "e2e.example.com/squad-"

// teamLabelLeft is where a run that was interrupted left its team label key, or
// left one place with another key than the rest: param is the policy parameter,
// literals the expression of the variable teamLabel of each policy. A key of the
// cluster's own, the same in every place, is nothing left.
func teamLabelLeft(param string, literals map[string]string) []string {
	var left []string
	if strings.HasPrefix(param, candidateKeyPrefix) {
		left = append(left, "the team label key "+param+" in the policy parameters")
	}
	for _, name := range slices.Sorted(maps.Keys(literals)) {
		switch key := strings.Trim(literals[name], `"'`); {
		case strings.HasPrefix(key, candidateKeyPrefix):
			left = append(left, "the team label key "+key+" in the policy "+name)
		case key != param:
			left = append(left, fmt.Sprintf("the team label key %q in the policy %s, where the policy parameters have %q", key, name, param))
		}
	}
	return left
}

// suiteUser is one of the test users that the scenarios and the journeys sign in
// as: no run starts while one is an administrator.
var suiteUser = regexp.MustCompile(`^(alice|gpu-admin)(-[0-9]+)?$`)

// suiteTeam is a GPUTeam that TestPortalAdminTeamsAndPools had the portal make: it
// has no mark (runLabel), as each one that the suite makes itself.
var suiteTeam = regexp.MustCompile(`^e2e-ptp-[0-9a-f]{8}$`)

// poolLeft is what a pool has that only a scenario, or an administrator, sets and a
// run on a real card does not start with. checkPoolsAtDefaults has the rest.
func poolLeft(name string, s v1alpha1.GPUPoolSpec) []string {
	var left []string
	for what, has := range map[string]bool{
		"maintenance": len(s.Maintenance) > 0, "a price": len(s.Pricing) > 0, "a name of its own": s.DisplayName != "",
		"strict order": s.StrictOrder, "cards for whole use": len(s.WholeCardOnlyCards) > 0, "OpenShift AI": s.OpenShiftAI,
		"the mode " + string(s.Mode): s.Mode != "" && s.Mode != v1alpha1.PoolModeSliced,
	} {
		if has {
			left = append(left, what+" on the pool "+name)
		}
	}
	slices.Sort(left)
	return left
}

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

// deviceMemory is the memory of a device, and whether it publishes one.
func deviceMemory(d resourcev1.Device, driver string) (resource.Quantity, bool) {
	for _, key := range []string{"memory", driver + "/memory"} {
		if c, ok := d.Capacity[resourcev1.QualifiedName(key)]; ok {
			return c.Value, true
		}
	}
	return resource.Quantity{}, false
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
