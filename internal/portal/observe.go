package portal

import (
	"cmp"
	"context"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// Observe (F3): the GPU fleet at a glance for the administrators, drawn from
// what the cluster already publishes: the cached inventory (cards, slices,
// reservations), the GPUPools' nodes outside OpenGPUaaS and the usage history
// the controller writes per card. The portal makes no monitoring query
// (decision 38), needs no right of its own for these pages and writes
// nothing. This file holds the fleet, its filters and the readings;
// observe_cards.go the cards.
const (
	routeObserve      = "/admin/observe"
	routeObserveCards = "/admin/observe/cards"
	// {card} is the name of the card's usage history: opaque and bounded,
	// so an address holds neither a node nor a DeviceClass.
	routeObserveCard = "/admin/observe/cards/{card}"

	// The filters beside pool and team (admin_past.go), and the page of cards.
	queryNode    = "node"
	queryModel   = "model"
	queryPageNum = "page"
	// maxModelChars bounds a model filter: a device attribute's string value
	// is at most 64 characters, a node label's 63.
	maxModelChars = 64

	// The GPU Operator's node labels that say what a node outside OpenGPUaaS
	// has once the driver publishes no slice for it.
	labelGPUCount   = "nvidia.com/gpu.count"
	labelGPUProduct = "nvidia.com/gpu.product"
)

// The reasons beside "no data".
const (
	whySourceOff    = "activity source is off"
	whyNotYet       = "no measurement yet"
	whyUnread       = "the usage history cannot be read now"
	whyNoHistory    = "the portal reads no usage history"
	whyNotInLast    = "not in the last reading"
	whyNoSensor     = "the source gives none"
	whyNotNow       = "not measured now"
	whyNoHolder     = "no reservation, nothing to measure"
	whyNotCollected = "not collected (the exporter does not publish DCGM_FI_DEV_ECC_DBE_AGG_TOTAL)"
)

// whyPastLimit is the reason of a card past those whose usage history the
// controller keeps.
var whyPastLimit = "past the " + strconv.Itoa(controller.MaxCardHistories) + " cards that have a usage history"

// reading is a figure as a page shows it: its value and unit, or why there is
// none. A missing figure is never written as 0.
type reading struct{ Value, Why string }

// figures are a card's or a slice's latest readings, all of one slot of its
// history, closed at At (Age ago). Why says why there is no current reading
// at all; the four readings are then empty.
type figures struct {
	Why                                 string
	At                                  time.Time
	Age                                 string
	Compute, Memory, Temperature, Power reading
}

// readingsOf are the readings of the newest slot of the history spec (nil:
// none yet) that has any, while it is current. off tells that nothing on the
// cluster is measured.
//
// A slot reaches the history up to the controller's activity interval and its
// write after it closes, and the next one a step later, so on a healthy
// cluster the newest is never older than the three together (6 min 30 s with
// the defaults; the portal does not know the interval, so its longest
// counts). Past that the source has stopped: no figure is shown, only when
// the last one was read.
func readingsOf(spec *v1alpha1.GPUUsageHistorySpec, off bool, now time.Time) figures {
	i, closed := -1, time.Time{}
	if spec != nil {
		i, closed = lastReading(spec.Fine)
		if i < 0 {
			_, closed = lastReading(spec.Coarse)
		}
	}
	switch {
	case closed.IsZero() && off:
		return figures{Why: whySourceOff}
	case closed.IsZero():
		return figures{Why: whyNotYet}
	case i < 0 || now.Sub(closed) > staleAfter(spec.Fine):
		why := "last read " + agoText(now, closed)
		if off {
			why = whySourceOff + ", " + why
		}
		return figures{Why: why}
	}
	at := func(v []int32, words func(int32) string) reading {
		switch {
		case len(v) == 0:
			return reading{Why: whyNoSensor}
		case i >= len(v) || v[i] == v1alpha1.NoReading:
			return reading{Why: whyNotInLast}
		}
		return reading{Value: words(v[i])}
	}
	unit := func(u string) func(int32) string {
		return func(n int32) string { return strconv.Itoa(int(n)) + nbsp + u }
	}
	return figures{At: closed, Age: agoText(now, closed), Compute: at(spec.Fine.UtilizationPercent, unit("%")), Memory: at(spec.Fine.MemoryMiB, memoryText),
		Temperature: at(spec.Fine.TemperatureCelsius, unit("°C")), Power: at(spec.Fine.PowerWatts, unit("W"))}
}

// staleAfter is how long after it closed the newest slot of s is current
// (readingsOf).
func staleAfter(s *v1alpha1.UsageSeries) time.Duration {
	return time.Duration(s.StepSeconds)*time.Second + maxActivityInterval + historyWriteLag
}

// lastReading is the newest slot of s with a reading of any kind and when it
// closed; -1 and the zero time without one. A slot with a state alone (a card
// out of service that nobody reads) is not a reading.
func lastReading(s *v1alpha1.UsageSeries) (int, time.Time) {
	if s == nil || s.StepSeconds <= 0 {
		return -1, time.Time{}
	}
	start, step := seriesStart(s)
	for i := len(s.MemoryMiB) - 1; i >= 0; i-- {
		for _, v := range [][]int32{s.MemoryMiB, s.UtilizationPercent, s.TemperatureCelsius, s.PowerWatts} {
			if i < len(v) && v[i] != v1alpha1.NoReading {
				return i, start.Add(time.Duration(i+1) * step)
			}
		}
	}
	return -1, time.Time{}
}

// errorColumns are the error columns of a card's fine slots, the first
// starting at Start: Xid the last code the source gave, ECC the uncorrected
// memory errors new in the slot.
type errorColumns struct {
	Xid, ECC, Memory []int32
	Start            time.Time
	Step             time.Duration
}

// lastSlot is the newest slot with an error reading or a memory reading, -1
// without one. A card off the bus gives its errors alone.
func (c errorColumns) lastSlot() int {
	i := max(len(c.Memory), len(c.Xid), len(c.ECC)) - 1
	for i >= 0 && slotAt(c.Memory, i) == v1alpha1.NoReading && slotAt(c.Xid, i) == v1alpha1.NoReading && slotAt(c.ECC, i) == v1alpha1.NoReading {
		i--
	}
	return i
}

// slotAt is slot i of a column that may be shorter, or absent.
func slotAt(v []int32, i int) int32 {
	if i < 0 || i >= len(v) {
		return v1alpha1.NoReading
	}
	return v[i]
}

// errorWords are a card's errors in words; Code is the last Xid while it is
// shown, 0 without one, and Seen when it was first seen.
type errorWords struct {
	Code int32
	Xid  reading
	Seen string
	ECC  reading
}

const (
	// maxSlotErrors is the most ECC errors a slot holds: it then means "at least".
	maxSlotErrors = 9999
	noXid         = "no Xid reported"
)

// cardErrors is the one place that words a card's errors, always the card's
// and never a slice's. The source's Xid is the code of the last error, kept
// after it happened: it gives no number of errors, so the words name the code
// (owner, 21 Dec 2026), and equal codes in a row are one report still shown.
// A healthy card has no Xid series: with its other figures there, that is "no
// Xid reported" and nothing is missing. Some exporters write 0 for no error.
func cardErrors(c errorColumns, now time.Time) errorWords {
	// The ECC counter says nothing of the code: a slot with it alone is passed
	// over, as on Problems, but not for longer than a figure is current.
	last := errorColumns{Xid: c.Xid, Memory: c.Memory}.lastSlot()
	old := now.Sub(c.Start.Add(time.Duration(last+1)*c.Step)) > c.Step+maxActivityInterval+historyWriteLag
	var out errorWords
	switch code := slotAt(c.Xid, last); {
	case old:
		out.Xid.Why = whyNotInLast
	case code > 0:
		out.Code, out.Xid.Value = code, "last error: "+strconv.Itoa(int(code))
		first := last
		for first > 0 && c.Xid[first-1] == code {
			first--
		}
		if age := now.Sub(c.Start.Add(time.Duration(first) * c.Step)); first == 0 {
			out.Seen = "first seen more than " + spanText(age) + " ago" // the run may begin before the history
		} else {
			out.Seen = "first seen " + agoText(now, now.Add(-age))
		}
	case code == v1alpha1.NoReading && slotAt(c.Memory, last) == v1alpha1.NoReading:
		out.Xid.Why = whyNotInLast
	default:
		out.Xid.Value = noXid
	}
	sum, seen, atLeast := 0, false, ""
	for _, n := range c.ECC {
		if n == v1alpha1.NoReading {
			continue
		}
		seen, sum = true, sum+int(n)
		if n >= maxSlotErrors {
			atLeast = "at least "
		}
	}
	switch {
	case seen:
		out.ECC.Value = atLeast + plural(sum, "uncorrected memory error") + " in " + spanText(time.Duration(len(c.ECC))*c.Step)
	case out.Xid.Why != "":
		out.ECC.Why = out.Xid.Why
	case len(c.ECC) == 0:
		out.ECC.Why = whyNotCollected
	default:
		out.ECC.Why = whyNotInLast
	}
	return out
}

// agoText is how long before now at was: "3 min ago", "just now" under a
// minute (and for a clock a little ahead).
func agoText(now, at time.Time) string {
	if now.Sub(at) < time.Minute {
		return "just now"
	}
	return spanText(now.Sub(at)) + " ago"
}

// memoryText is a memory reading in GB, to one decimal; a little is never
// rounded to 0.
func memoryText(mib int32) string {
	gb := math.Round(float64(mib)/1024*10) / 10
	if mib > 0 && gb == 0 {
		return "under 0.1" + nbsp + "GB"
	}
	return strconv.FormatFloat(gb, 'f', -1, 64) + nbsp + "GB"
}

// fleetSlice is a device of a card: a slice, or the whole card. Held tells
// that a claim holds it, by the reservation by (nil: not known which).
type fleetSlice struct {
	device *inventory.Device
	held   bool
	by     *v1alpha1.GPUReservation
}

// fleetCard is a card of a listed pool. The view's cards are shared and stay
// as they are.
type fleetCard struct {
	CardView
	// Key is the name of the card's usage history, its address.
	Key string
	// Pool is the DeviceClass name, for the filter's value and the reads;
	// Title is what the page says.
	Pool, Title, Model string
	pool               *PoolView
	mode               inventory.Mode
	slices             []fleetSlice
	// pastLimit tells that the controller keeps no usage history of it: more
	// than controller.MaxCardHistories cards come before it, by the same order.
	pastLimit bool
}

// Path is the address of the card's page.
func (c *fleetCard) Path() string { return routeObserveCards + "/" + c.Key }

// onDemand tells that the driver cuts the card's slices on demand (Dynamic
// MIG): its devices overlap, so the free ones cannot be counted.
func (c *fleetCard) onDemand() bool {
	return c.mode == inventory.ModeDynamic || c.mode == inventory.ModeMixed
}

// sliced tells that the card's figures are its slices': a card cut on demand
// is one unless it is held whole, though the driver could still give it whole.
// Where the pool's class leaves out the whole GPU, the card's full size is only
// its largest slice and the card is never held whole.
func (c *fleetCard) sliced() bool {
	if !c.onDemand() {
		return !c.card.Whole()
	}
	return !c.card.Whole() || !slices.ContainsFunc(c.slices, func(d fleetSlice) bool { return d.held && c.card.IsFullSize(d.device.Memory) })
}

// outsideNode is a node outside OpenGPUaaS, leaving it or coming back: in no
// count of the fleet.
type outsideNode struct {
	nodeRow
	// GPUs is what the node has, "" when neither the driver nor the node's
	// labels say it.
	GPUs, Model string
	// Counted tells that cards of a node coming back are published again and in
	// the figures of the page; LeftOut that the filters leave all of them out.
	Counted, LeftOut bool
	// Left are the reservations still on it.
	Left  []string
	teams []string
}

// FiguresText says where its cards are in the figures of the page.
func (n *outsideNode) FiguresText() string {
	switch {
	case n.Counted:
		return "its cards are in the figures"
	case n.LeftOut:
		return "not in the figures: the filters leave its cards out"
	}
	return "not measured outside OpenGPUaaS"
}

// fleet is what the Observe pages show, as of the inventory build at.
type fleet struct {
	at      time.Time
	cards   []fleetCard
	outside []outsideNode
	// notes say what is missing from the figures, or what they do not mean.
	notes []fleetNote
	// limitNote says how many cards get no usage history, "" when all do. It is
	// about figures of cards: the pools over time count every card.
	limitNote string
	// off tells that nothing on the cluster is measured.
	off    bool
	titles poolTitler
	// inv is the inventory it is drawn from, shared and never changed; pools
	// the GPUPools as they are now, poolsUnread that they could not be read.
	inv         *InventoryView
	pools       []v1alpha1.GPUPool
	poolsUnread bool
}

// fleetNote is a note on the figures: of a pool, or of every pool ("").
type fleetNote struct{ pool, text string }

// note adds a note of pool ("" for every pool).
func (f *fleet) note(pool, text string) { f.notes = append(f.notes, fleetNote{pool: pool, text: text}) }

// notesOf are the notes on the figures of pool, every note without one.
func (f *fleet) notesOf(pool string) []string {
	var out []string
	for _, n := range f.notes {
		if pool == "" || n.pool == "" || n.pool == pool {
			out = append(out, n.text)
		}
	}
	return out
}

// readFleet is the fleet of inv, with the nodes outside OpenGPUaaS.
func (s *Server) readFleet(ctx context.Context, inv *InventoryView) *fleet {
	f := &fleet{at: inv.GeneratedAt, inv: inv, titles: poolTitles(inv.catalog),
		off: notMeasured(&namespaceReads{reservations: map[string][]v1alpha1.GPUReservation{"": inv.reservations}}, s.now())}
	if !inv.poolsKnown {
		f.note("", "The settings of the pools cannot be read now: maintenance and cards kept for whole-card use are not in these figures.")
	}
	holders := holdersOf(inv.reservations)
	shown, found := map[string]bool{}, map[*v1alpha1.GPUReservation]int{}
	measurable := 0 // as the controller counts them (historyWriter.sample)
	for i := range inv.Pools {
		pv := &inv.Pools[i]
		title := readableName(pv.ReadableName)
		if pv.Problem != "" {
			problem := strings.TrimPrefix(strings.TrimPrefix(pv.Problem, "The pool's "), "The ")
			f.note(pv.Name, title+" is not in these figures: its "+problem)
			continue
		}
		shown[pv.Name] = true
		if cp, ok := inv.catalog.Pool(pv.Name); ok && !cp.Enabled {
			what := " is switched off"
			if reason, _ := closedPool(cp); reason != v1alpha1.ReasonPoolDisabled {
				what = " is closed (" + strings.ToLower(poolClosedWords[reason].user) + ")"
			}
			f.note(pv.Name, title+what+": its free slices take no new reservation.")
		} else if pv.migMismatch != "" {
			f.note(pv.Name, title+" is closed to new reservations: its driver is not in the MIG mode set for it.")
		}
		for _, c := range pv.Cards {
			fc := fleetCard{CardView: c, Key: cardKeyOf(pv.Name, c.card), Pool: pv.Name, Title: title, Model: pv.Model, pool: pv, mode: pv.migMode}
			for j := range c.card.Members {
				d := &c.card.Members[j]
				by := holders.of(pv.Name, c.Attribute, d)
				found[by]++
				fc.slices = append(fc.slices, fleetSlice{device: d, by: by, held: by != nil || inv.allocated[pv.Name][[2]string{d.Pool, d.Name}]})
			}
			if len(fc.slices) > 0 {
				measurable++
				fc.pastLimit = measurable > controller.MaxCardHistories
			}
			f.cards = append(f.cards, fc)
		}
	}
	if n := measurable - controller.MaxCardHistories; n > 0 && !f.off && s.cfg.PolicyParams.Namespace != "" {
		others := "the other one gets"
		if n > 1 {
			others = "the other " + strconv.Itoa(n) + " get"
		}
		f.limitNote = "The pools have " + plural(measurable, "card") + ". The controller keeps the usage history of " +
			strconv.Itoa(controller.MaxCardHistories) + " at most: " + others + " no new figures or errors."
	}
	if n := lostHolders(inv, shown, found); n > 0 {
		f.note("", "In the whole cluster, "+plural(n, "reservation")+" "+map[bool]string{true: "holds", false: "hold"}[n == 1]+
			" a GPU the driver no longer publishes: it is not in these figures.")
	}
	var objs v1alpha1.GPUPoolList
	if err := s.kube.List(ctx, &objs); err != nil {
		s.log.Error("listing the GPUPools failed; where the nodes outside OpenGPUaaS stand is not shown", "error", err)
		f.poolsUnread = true
		f.note("", "Where the nodes outside OpenGPUaaS stand cannot be read now.")
	}
	f.pools = objs.Items
	f.outside = s.outsideNodes(ctx, inv, f.pools)
	return f
}

// lostHolders counts the reservations holding a device of a pool shown that no
// card there has, one of several cards included (found counts the devices seen
// of each): the driver no longer publishes it. One on a node outside
// OpenGPUaaS is on that node's line, and one that records no resource pool
// cannot be told.
func lostHolders(inv *InventoryView, shown map[string]bool, found map[*v1alpha1.GPUReservation]int) int {
	n := 0
	for i := range inv.reservations {
		a := &inv.reservations[i]
		if holdsDevice(a) && shown[a.Spec.Pool] && found[a] < max(len(a.Status.Devices), 1) && a.Status.ResourcePool != "" &&
			!inv.outside[a.Status.Node] && !inv.outside[a.Status.ResourcePool] {
			n++
		}
	}
	return n
}

// holderIndex finds the reservation that holds a device, by pool, resource
// pool and device name; one reserved before status.resourcePool existed, by
// pool, card and name (sliceHolder's rule, read once for the whole fleet).
type holderIndex struct {
	byPool, byCard map[[3]string]*v1alpha1.GPUReservation
}

func holdersOf(reservations []v1alpha1.GPUReservation) holderIndex {
	x := holderIndex{byPool: map[[3]string]*v1alpha1.GPUReservation{}, byCard: map[[3]string]*v1alpha1.GPUReservation{}}
	for i := range reservations {
		a := &reservations[i]
		if !holdsDevice(a) {
			continue
		}
		index, where := x.byPool, a.Status.ResourcePool
		if where == "" {
			index, where = x.byCard, a.Status.Card
		}
		for _, d := range append([]string{a.Status.Device}, a.Status.Devices...) {
			if key := [3]string{a.Spec.Pool, where, d}; where != "" && index[key] == nil {
				index[key] = a
			}
		}
	}
	return x
}

func (x holderIndex) of(pool, card string, d *inventory.Device) *v1alpha1.GPUReservation {
	if a := x.byPool[[3]string{pool, d.Pool, d.Name}]; a != nil {
		return a
	}
	return x.byCard[[3]string{pool, card, d.Name}]
}

// outsideNodes are the GPU nodes outside OpenGPUaaS, those leaving it and
// those coming back, with what the driver or the node's labels say they have.
// Without such a node nothing is read.
func (s *Server) outsideNodes(ctx context.Context, inv *InventoryView, pools []v1alpha1.GPUPool) (out []outsideNode) {
	published := slices.ContainsFunc(pools, func(p v1alpha1.GPUPool) bool {
		return slices.Contains(s.cfg.Pools, p.Name) && len(p.Status.UnmanagedNodes) > 0
	})
	if len(inv.outside) == 0 && !published {
		return nil
	}
	labels := s.nodeLabels(ctx)
	seen := map[string]string{} // node: the model of its cards the driver still publishes
	for i := range inv.Pools {
		for _, c := range inv.Pools[i].Cards {
			seen[c.node] = inv.Pools[i].Model
		}
		if cp, ok := inv.catalog.Pool(inv.Pools[i].Name); ok && cp.Inventory != nil {
			for _, c := range cp.Inventory.Unmanaged {
				seen[c.Node] = inv.Pools[i].Model
			}
		}
	}
	for _, r := range gpuNodes(inv, pools, s.cfg.Pools, inv.reservations, s.now(), s.gpuStackSetting(ctx)) {
		if r.Phase == "" {
			continue
		}
		r.Outside = strings.TrimPrefix(r.Outside, r.Phase+" - ") // the chip says the phase
		n := outsideNode{nodeRow: r, Model: cmp.Or(seen[r.Name], labels[r.Name][labelGPUProduct])}
		count := r.outsideCards + r.Cards // one or the other: a node is outside or not
		if count == 0 {
			count, _ = strconv.Atoi(labels[r.Name][labelGPUCount]) // 0 when it is not a number: not known
		}
		if count > 0 {
			n.GPUs = plural(count, "GPU")
		}
		for _, a := range nodeHolders(r.Name, inv.reservations) {
			n.Left, n.teams = append(n.Left, a.Namespace+"/"+a.Name), append(n.teams, a.Status.Team)
		}
		slices.Sort(n.Left)
		out = append(out, n)
	}
	return out
}

// nodeLabels are the labels of the nodes that carry opengpuaas.io/managed, by
// name: their metadata only, by the selector of the inventory's own read of
// them (F13), with the same right. Nil when they cannot be read.
func (s *Server) nodeLabels(ctx context.Context) map[string]map[string]string {
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("NodeList"))
	if err := s.kube.List(ctx, list, client.HasLabels{v1alpha1.LabelManaged}); err != nil {
		s.log.Warn("the labels of the nodes outside OpenGPUaaS cannot be read; the GPUs of a node without slices are not known", "error", err)
		return nil
	}
	out := make(map[string]map[string]string, len(list.Items))
	for _, n := range list.Items {
		out[n.Name] = n.Labels
	}
	return out
}

// observeFilter are the filters of the Observe pages; "" is no filter.
type observeFilter struct{ Node, Model, Pool, Team string }

// readObserveFilter reads the filters of q. A value no node, model, pool
// (listed, or one of objs) or team can have is ignored, and problem says so
// without repeating it.
func (s *Server) readObserveFilter(q url.Values, objs []v1alpha1.GPUPool) (f observeFilter, problem string) {
	poolOK := func(v string) bool {
		return slices.Contains(s.cfg.Pools, v) || slices.ContainsFunc(objs, func(p v1alpha1.GPUPool) bool { return p.Name == v })
	}
	modelOK := func(v string) bool {
		return utf8.ValidString(v) && utf8.RuneCountInString(v) <= maxModelChars && !strings.ContainsFunc(v, invisibleRune)
	}
	for _, x := range []struct {
		name string
		to   *string
		ok   func(string) bool
	}{
		{queryNode, &f.Node, func(v string) bool { return len(validation.IsDNS1123Subdomain(v)) == 0 }},
		{queryModel, &f.Model, modelOK},
		{queryPool, &f.Pool, poolOK},
		{queryTeam, &f.Team, func(v string) bool { return len(validation.IsValidLabelValue(v)) == 0 }},
	} {
		switch v := q.Get(x.name); {
		case v == "":
		case x.ok(v):
			*x.to = v
		default:
			problem += "The " + x.name + " filter is not valid and is ignored. "
		}
	}
	return f, strings.TrimSpace(problem)
}

// has tells that f chooses the card c; a team, the cards it holds a slice of.
func (f observeFilter) has(c *fleetCard) bool {
	return (f.Node == "" || c.node == f.Node) && (f.Model == "" || sameModel(c.Model, f.Model)) && (f.Pool == "" || c.Pool == f.Pool) &&
		(f.Team == "" || slices.ContainsFunc(c.slices, func(d fleetSlice) bool { return d.by != nil && d.by.Status.Team == f.Team }))
}

// hasOutside tells that f chooses the node n, which is in no pool.
func (f observeFilter) hasOutside(n *outsideNode) bool {
	return (f.Node == "" || n.Name == f.Node) && (f.Model == "" || sameModel(n.Model, f.Model)) && f.Pool == "" &&
		(f.Team == "" || slices.Contains(n.teams, f.Team))
}

// sameModel tells that a and b name one model: a node label writes a product
// name with dashes for its spaces.
func sameModel(a, b string) bool {
	return strings.ReplaceAll(a, " ", "-") == strings.ReplaceAll(b, " ", "-")
}

// address is path with the filters, and the page when it is not the first.
func (f observeFilter) address(path string, page int) string {
	q := url.Values{}
	for k, v := range map[string]string{queryNode: f.Node, queryModel: f.Model, queryPool: f.Pool, queryTeam: f.Team} {
		if v != "" {
			q.Set(k, v)
		}
	}
	if page > 1 {
		q.Set(queryPageNum, strconv.Itoa(page))
	}
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}

// observeForm is the filter form of a page: what is chosen and what can be.
type observeForm struct {
	observeFilter
	Action               string
	Nodes, Models, Teams []string
	Pools                []billingOption
	Problem              string
}

// offer adds more to what can be chosen, each once and in order.
func (f *observeForm) offer(more problemPlaces) {
	f.Nodes, f.Teams = filterOptions(append(f.Nodes, more.Nodes...), f.Node), filterOptions(append(f.Teams, more.Teams...), f.Team)
	for _, model := range more.Models {
		if !slices.ContainsFunc(f.Models, func(m string) bool { return sameModel(m, model) }) {
			f.Models = append(f.Models, model)
		}
	}
	f.Models = filterOptions(f.Models, f.Model)
	for name, title := range more.Pools {
		if i := slices.IndexFunc(f.Pools, func(o billingOption) bool { return o.Value == name }); i < 0 {
			f.Pools = append(f.Pools, billingOption{Value: name, Text: title})
		} else if f.Pools[i].Text == untitledPool {
			f.Pools[i].Text = title // the pool's object may know better
		}
	}
	slices.SortFunc(f.Pools, func(a, b billingOption) int { return cmp.Compare(a.Value, b.Value) })
}

// Chosen tells that a filter is set.
func (f *observeForm) Chosen() bool { return f.observeFilter != observeFilter{} }

// observePage is the data of the Overview and Cards pages, and the common
// part of a card's.
type observePage struct {
	Form observeForm
	// Read is how long ago the layout, the holders and the health were read.
	Read  string
	Drawn time.Time
	Notes []string
	// The Overview: the numbers, the models; the nodes outside, on both.
	Tiles   []tile
	Models  []fleetModel
	Outside []outsideNode
	// Matching are the cards of the filters. Rows are those of this page,
	// From to To, with the pages around it.
	Matching, From, To int
	Rows               []cardRow
	Previous, Next     string
	// File is the address of these rows as a file.
	File string
	// Card is the card of its own page.
	Card *cardDetail
	// Problems is the list of the Problems page.
	Problems *problemsPage
}

// ModelsFile, OutsideFile and ProblemsFile are the addresses of those tables
// as files, with the filters of this page.
func (p *observePage) ModelsFile() string   { return p.Form.address(routeObserveModelsCSV, 1) }
func (p *observePage) OutsideFile() string  { return p.Form.address(routeObserveOutsideCSV, 1) }
func (p *observePage) ProblemsFile() string { return p.Form.address(routeObserveProblemsCSV, 1) }

// observeTab is a page of Observe in the row of links under the title.
type observeTab struct {
	Text, Href string
	Current    bool
}

// Tabs are the pages of Observe, with the filters of this one. A card's page
// is none of them.
func (p *observePage) Tabs() []observeTab {
	tabs := []observeTab{{Text: "Overview", Href: routeObserve}, {Text: "Cards", Href: routeObserveCards}, {Text: "Problems", Href: routeObserveProblems},
		{Text: "Over time", Href: routeObserveTime}}
	for i := range tabs {
		t := &tabs[i]
		t.Current = t.Href == p.Form.Action && p.Card == nil
		t.Href = p.Form.address(t.Href, 1)
	}
	return tabs
}

// observed reads the fleet and the filters of the request for the page at
// action, and returns the cards chosen; false when it answered the request.
func (s *Server) observed(w http.ResponseWriter, r *http.Request, action string) (*observePage, *fleet, []fleetCard, bool) {
	inv, ok := s.inventoryView(w, r)
	if !ok {
		return nil, nil, nil, false
	}
	f := s.readFleet(r.Context(), inv)
	p := &observePage{Read: agoText(s.now(), f.at), Drawn: s.now(), Form: observeForm{Action: action}}
	p.Form.observeFilter, p.Form.Problem = s.readObserveFilter(r.URL.Query(), f.pools)
	p.Notes = f.notesOf(p.Form.Pool)
	if f.limitNote != "" && action != routeObserveTime {
		p.Notes = append(p.Notes, f.limitNote)
	}
	titles := map[string]string{}
	for i := range f.cards {
		c := &f.cards[i]
		p.Form.Nodes, p.Form.Models = append(p.Form.Nodes, c.node), append(p.Form.Models, c.Model)
		titles[c.Pool] = c.Title
		for _, d := range c.slices {
			if d.by != nil {
				p.Form.Teams = append(p.Form.Teams, d.by.Status.Team)
			}
		}
	}
	for i := range f.outside {
		n := &f.outside[i]
		p.Form.Nodes, p.Form.Teams = append(p.Form.Nodes, n.Name), append(p.Form.Teams, n.teams...)
		if !slices.ContainsFunc(p.Form.Models, func(m string) bool { return sameModel(m, n.Model) }) {
			p.Form.Models = append(p.Form.Models, n.Model)
		}
		if p.Form.hasOutside(n) {
			p.Outside = append(p.Outside, *n)
		}
	}
	if p.Form.Pool != "" && titles[p.Form.Pool] == "" { // a pool that shows no card
		titles[p.Form.Pool] = untitledPool // never its class
		if cp, ok := inv.catalog.Pool(p.Form.Pool); ok {
			titles[p.Form.Pool] = readableName(cp.Title)
		}
	}
	p.Form.offer(problemPlaces{Pools: titles})
	var chosen []fleetCard
	for i := range f.cards {
		if p.Form.has(&f.cards[i]) {
			chosen = append(chosen, f.cards[i])
		}
	}
	p.Matching = len(chosen)
	for i := range p.Outside {
		n := &p.Outside[i]
		n.Counted = slices.ContainsFunc(chosen, func(c fleetCard) bool { return c.node == n.Name })
		n.LeftOut = n.Managed && n.Cards > 0 && !n.Counted
	}
	return p, f, chosen, true
}

// renderObserve writes the Observe page name with p.
func (s *Server) renderObserve(w http.ResponseWriter, r *http.Request, name string, p *observePage) {
	id, _ := auth.FromContext(r.Context())
	data, ok := s.adminPage(w, r, id, "observe")
	if !ok {
		return
	}
	data.Observe, data.Live = p, s.pageVersion(r, id)
	s.render(w, r, name, data)
}

// handleObservePage serves the Overview: the numbers, the models and the
// nodes outside OpenGPUaaS.
func (s *Server) handleObservePage(w http.ResponseWriter, r *http.Request) {
	p, f, cards, ok := s.observed(w, r, routeObserve)
	if !ok {
		return
	}
	p.Tiles, p.Models = fleetTiles(cards, f.off, p.Form.Team), fleetModels(cards)
	s.renderObserve(w, r, "observe", p)
}

// The use of a held slice, from its reservation's Idle condition.
const (
	useUnknown = "Reserved"
	useActive  = "In use"
	useIdle    = "Idle"
)

func useOf(a *v1alpha1.GPUReservation) string {
	if a == nil {
		return useUnknown
	}
	c := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionIdle)
	switch {
	case c != nil && c.Status == metav1.ConditionTrue:
		return useIdle
	case c != nil && c.Status == metav1.ConditionFalse:
		return useActive
	}
	return useUnknown
}

// fleetTiles are the five numbers of the Overview over cards: slices and
// whole cards, the unhealthy as cards. In use and Idle are parts of Reserved;
// what is reserved and not measured is said beside them, and when nothing is
// measured there is no number. With a team, cards are those it holds something
// on: Reserved, In use and Idle count its slices alone.
func fleetTiles(cards []fleetCard, off bool, team string) []tile {
	var free, back, lost, reserved, active, idle, unhealthy, maintenance int
	var uncut, kept, dated resource.Quantity // on demand; of it, on cards for whole-card use only, and with a maintenance date
	var fixed []CardView
	for i := range cards {
		c := &cards[i]
		switch {
		case c.Health != "":
			unhealthy++
		case c.card.Withdrawn:
			maintenance++
		case c.onDemand():
			if m, ok := c.card.Memory(); ok {
				uncut.Add(m.Free)
				if c.FullCardOnly {
					kept.Add(m.Free)
				}
				if c.Maintenance != "" {
					dated.Add(m.Free)
				}
			}
		}
		if !c.onDemand() {
			fixed = append(fixed, c.CardView)
			for _, size := range c.Sizes {
				free, back = free+size.Free, back+size.Held
			}
		}
		for _, d := range c.slices {
			if !d.held {
				if !c.onDemand() && (c.Health != "" || c.card.Withdrawn) {
					lost++
				}
				continue
			}
			if team != "" && (d.by == nil || d.by.Status.Team != team) {
				continue
			}
			reserved++
			switch useOf(d.by) {
			case useActive:
				active++
			case useIdle:
				idle++
			}
		}
	}
	// As on Free GPUs, what goes into maintenance is free until its date only.
	soon, until := maintenanceFree(fixed, "", "%d more until %s")
	where, holder := "", "held by a reservation"
	if team != "" {
		where, holder = " on the cards of "+team, "held by "+team
	}
	freeTile := tile{Label: "Free", Figure: strconv.Itoa(free - soon), Note: "slices and whole cards" + where}
	switch {
	case len(fixed) == 0 && len(cards) > 0:
		freeTile.Figure, freeTile.Note = gb(uncut), "to cut on demand"+where
	case uncut.Sign() > 0:
		freeTile.Note += ", and " + gb(uncut) + " to cut on demand"
	}
	for _, note := range until {
		freeTile.Note += "; " + note
	}
	if back > 0 {
		freeTile.Note += "; " + strconv.Itoa(back) + " held back for whole cards"
	}
	if dated.Sign() > 0 {
		freeTile.Note += "; " + gb(dated) + " of it on cards with a maintenance date"
	}
	if kept.Sign() > 0 {
		freeTile.Note += "; " + gb(kept) + " of it on cards kept for whole-card use"
	}
	unmeasured := reserved - active - idle
	use := func(label string, n int, note string) tile {
		switch {
		case reserved > 0 && unmeasured == reserved && off:
			return tile{Label: label, Figure: "no data", Note: whySourceOff}
		case reserved > 0 && unmeasured == reserved:
			return tile{Label: label, Figure: "no data", Note: whyNotNow}
		case unmeasured > 0:
			note += "; " + strconv.Itoa(unmeasured) + " not measured"
		}
		return tile{Label: label, Figure: strconv.Itoa(n), Note: note}
	}
	sick := tile{Label: "Unhealthy", Figure: strconv.Itoa(unhealthy), Note: "of " + plural(len(cards), "card")}
	if maintenance > 0 {
		sick.Note += "; " + strconv.Itoa(maintenance) + " in maintenance"
	}
	if lost > 0 {
		sick.Note += "; " + plural(lost, "free slice") + " not available"
	}
	return []tile{
		freeTile,
		{Label: "Reserved", Figure: strconv.Itoa(reserved), Note: holder},
		use("In use", active, "reserved and at work"),
		use("Idle", idle, "reserved, no GPU activity"),
		sick,
	}
}

// fleetModel is a row of the Overview's models: the cards of a model, whole
// or sliced, and the slices of each size.
type fleetModel struct {
	Model                       string
	Nodes, Cards, Whole, Sliced int
	Slices                      string
}

// fleetModels counts cards by model, sorted by it.
func fleetModels(cards []fleetCard) []fleetModel {
	type count struct {
		fleetModel
		nodes    map[string]bool
		sizes    map[string]int
		onDemand int
	}
	by := map[string]*count{}
	for i := range cards {
		c := &cards[i]
		m := by[c.Model]
		if m == nil {
			m = &count{fleetModel: fleetModel{Model: cmp.Or(c.Model, "Model not published")}, nodes: map[string]bool{}, sizes: map[string]int{}}
			by[c.Model] = m
		}
		m.Cards++
		m.nodes[c.node] = true
		switch {
		case c.onDemand():
			m.onDemand++
		case c.card.Whole():
			m.Whole++
		default:
			m.Sliced++
			for _, d := range c.slices {
				m.sizes[d.device.Memory.String()]++
			}
		}
	}
	out := make([]fleetModel, 0, len(by))
	for _, model := range slices.Sorted(maps.Keys(by)) {
		m := by[model]
		m.Nodes = len(m.nodes)
		var parts []string
		for _, size := range slices.SortedFunc(maps.Keys(m.sizes), func(a, b string) int {
			x, y := resource.MustParse(a), resource.MustParse(b) // written by String above
			return x.Cmp(y)
		}) {
			parts = append(parts, gbOf(size)+" × "+strconv.Itoa(m.sizes[size]))
		}
		if m.onDemand > 0 {
			parts = append(parts, plural(m.onDemand, "card")+" cut on demand")
		}
		m.Slices = cmp.Or(strings.Join(parts, ", "), "none")
		out = append(out, m.fleetModel)
	}
	return out
}
