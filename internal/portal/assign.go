package portal

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Form fields of Assign, Renew and Release.
const (
	fieldNamespace = "namespace"
	fieldPool      = "pool"
	fieldSize      = "size"
	fieldCards     = "cards"
	fieldDuration  = "duration"
	fieldName      = "name"
	// fieldDays is a number of whole days: the duration of Assign, the days
	// Extend adds.
	fieldDays = "days"
	// fieldLifetime, set to yes, requests a Lifetime on Assign.
	fieldLifetime = "lifetime"
	// fieldOpenShiftAI, set to yes, marks the reservation for OpenShift AI.
	fieldOpenShiftAI = "openshiftai"
	// fieldReserved is the query parameter that names the reservation a
	// request just made, for the page it returns to (never a form field).
	fieldReserved = "reserved"
	// fieldPick is the size-first form's size: one option per pool and size,
	// pool/size.
	fieldPick = "pick"
	// fieldJoined, set to yes beside fieldReserved, tells that the request
	// joined a waiting list: it only chooses a sentence of the alert.
	fieldJoined = "joined"
	// fieldUID and fieldGeneration carry the assignment the page showed: a
	// release applies to that object (UID) only, a renewal to that object
	// with the spec the page showed (metadata.generation, which the
	// controller's status writes do not change).
	fieldUID        = "uid"
	fieldGeneration = "generation"
	// fieldConfirm confirms the release of an assignment pods use.
	fieldConfirm = "confirm"
	confirmYes   = "yes"
)

// The exact rights the writes check, fresh, beside create pods in the
// namespace: the portal makes no write the user could not make.
const (
	resourceAssignments = "gpureservations"
	verbCreate          = "create"
	verbPatch           = "patch"
	verbDelete          = "delete"
	verbList            = "list"
	verbGet             = "get"
)

var (
	// uidPattern is the form of an object UID (a UUID as the API server
	// generates them).
	uidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// sizePattern is the only form a requested size may take before it is
	// parsed: digits, a short fraction, a suffix. An exponent (1e-2000000000)
	// makes the quantity parser allocate gigabytes (F1).
	sizePattern = regexp.MustCompile(`^[0-9]{1,15}(\.[0-9]{1,6})?(Ki|Mi|Gi|Ti|Pi|Ei|k|M|G|T|P|E)?$`)
	// generationPattern is the form of metadata.generation: digits.
	generationPattern = regexp.MustCompile(`^[0-9]{1,19}$`)
)

// changedMessage answers a write on a version the user did not see.
const changedMessage = "The reservation changed since you opened the page. Nothing was done. Look at it again."

// generatedNameChars are the characters of a generated name's suffix.
const generatedNameChars = "abcdefghijklmnopqrstuvwxyz0123456789"

// reasonWord is the label of a closed GPU type on the form, in place of the
// reason code of the condition.
func reasonWord(reason string) string {
	if w := poolClosedWords[reason].user; w != "" {
		return w
	}
	switch reason {
	case v1alpha1.ReasonTeamDisabled:
		return "Team switched off"
	case v1alpha1.ReasonSwitchedOff:
		return "Switched off for your team"
	case v1alpha1.ReasonNoLevel:
		return "No access level yet"
	case v1alpha1.ReasonBelowLevel:
		return "Needs a higher access level"
	case v1alpha1.ReasonNotGranted:
		return "Not available to your team"
	case v1alpha1.ReasonMIGModeMismatch:
		return "Closed for now"
	}
	return reason
}

// PoolOption is a pool on the Assign form.
type PoolOption struct {
	Name string
	// Title is the readable name, shown for Name.
	Title    string
	Access   bool
	Selected bool
	// Access false: the pool cannot be chosen, because it is closed to the
	// team or switched off. Reason and Message say which.
	Reason  string
	Message string
}

// SizeOption is a size on the Assign form: one the pool's published sizes
// list, with the free count of the inventory when it has the size.
type SizeOption struct {
	Memory string
	// Free counts every free device, FreeNow those not on a card in
	// maintenance; Until words the others ("1 free until <date>").
	Free, FreeNow int
	Until         string
	Total         int
	Known         bool
	Selected      bool
	// Over, when set, says why the team may not take the size: it is
	// disabled.
	Over string
	// WholeCard tells that a device of the size is a whole card: the option
	// reads "1 card" (decision 42).
	WholeCard bool
	// refusal is the refusal of the request of this size, set with Over;
	// refusalNoSize the same without the size, for a page where none was
	// chosen (quotaRefusal).
	refusal, refusalNoSize string
	// fullWords replace the counts of a full size the team may take: "full -
	// nobody waiting", "full - 3 waiting" (F9 wording R9).
	fullWords string
	quantity  resource.Quantity
	published bool
	// On the one list of the form (F9 PR 3) each row is one pool's size or
	// card count: Pick is its value (pool/size, or pool/cards:N), Label its
	// words ("A100 - 20 GB slice - 3 of 7 free - Pool: Training"), PoolTitle
	// the pool. Offline marks a greyed row that cannot be chosen: a pool with
	// no card online, or closed to the team. pool and cards are the pool and
	// the card count (0 for a size) the row stands for.
	Pick, Label string
	PoolTitle   string
	Offline     bool
	pool        string
	cards       int
}

// takeable tells whether the row may be chosen.
func (o SizeOption) takeable() bool { return o.Over == "" && !o.Offline }

// CardsOption is a number of whole cards on the Assign form of a whole-card
// pool.
type CardsOption struct {
	Count    int
	Selected bool
	// Over and refusal: as for SizeOption, the count times the card memory
	// being over the team's quota.
	Over                   string
	refusal, refusalNoSize string
	// memory is what the count takes of the team's quota.
	memory resource.Quantity
}

// assignPage is the data of the Assign form.
type assignPage struct {
	// Namespaces are the writable namespaces offered.
	Namespaces []string
	Namespace  string
	// NoPool: this installation has no pool at all (Config.Pools).
	NoPool    bool
	Pools     []PoolOption
	Pool      string
	PoolTitle string
	// MaintenanceNote says how many cards of the pool are in maintenance and
	// from when (Part B): the card is not known before placement.
	MaintenanceNote string
	Sizes           []SizeOption
	// SizesPublished is false when the controller has not published the
	// pool's sizes: the inventory's sizes are offered and the controller
	// decides.
	SizesPublished bool
	// UnpublishedNote names, on the one list, the pools whose sizes are not
	// published yet.
	UnpublishedNote string
	// WholeCard tells that the pool hands out whole cards: Cards replaces
	// Sizes, and FreeTogether is the most free whole cards on one node.
	WholeCard    bool
	Cards        []CardsOption
	FreeTogether int
	// Joins say, once, that a request of a full size (or of more whole cards
	// than are free) waits in line; CardsWaiting is the length of the list
	// of a whole-card pool. WaitTime says whether a reservation's time runs
	// while it waits, as the setting reservationDurationFrom has it (F9
	// wording, Q3); "" when the setting is not known.
	Joins           []string
	CardsWaiting    int
	WaitTime        string
	Size            string
	Duration        string
	MaxDuration     string
	DefaultDuration string
	Name            string
	// level and timed are the namespace's service level and its Timed
	// durations read for the form, so a write does not read the namespace and
	// the parameters again; judged is nsLevel.judged.
	level  string
	judged bool
	timed  reservation.Timed
	// from is nsLevel.from: where the durations count from.
	from string
	// ByDays asks the duration in whole days (Days, at most DaysMax): the
	// level's maximum is a day or more; otherwise Duration is asked.
	// DefaultDays and MaxDays say the level's default and maximum.
	ByDays               bool
	Days                 string
	DaysMax              int
	DefaultDays, MaxDays string
	// Lifetime is the Request Lifetime box, checked; LifetimeNote says what
	// it means and the team's lifetime limit in the chosen pool.
	Lifetime     bool
	LifetimeNote string
	// LifetimeLines is LifetimeNote said per GPU type on the size-first form.
	LifetimeLines []string
	// OpenShiftAI is the box Use with OpenShift AI, checked. OpenShiftAIPools
	// are the pools it works with, by title, that the team can take now: none,
	// or the option off, and the page has no word of it.
	OpenShiftAI      bool
	OpenShiftAIPools []string
	// Ready tells that a namespace and a pool it has access to are chosen:
	// the request form is shown.
	Ready bool
	// Reserved is the reservation the user just requested, read back for the
	// top of the page; nil when none is named or the user may not read it.
	Reserved *AssignmentView
	// On the page shown, Sizes is the one list of the form (F9 PR 3, Q4
	// answer A): every size or card count of every pool, each row carrying
	// its pool. TeamChips say the team's limit left in each open pool,
	// ClosedNotes why a pool cannot be chosen (closed to the team, or over
	// its limit).
	TeamChips, ClosedNotes []string
	// Joined tells that Reserved joined a waiting list when it was requested.
	Joined bool
	// Error is shown above the form, escaped.
	Error string
	// SizeError is the refusal of the size chosen, shown under the size
	// field as well (aria-invalid, .field-error).
	SizeError string
	// NameError marks the Name field: the name is taken.
	NameError string
	// team is the namespace's team and standing the team's standing in the
	// chosen pool, for the courtesy check of a write.
	team     string
	standing *poolStanding
	// refused tells that Error is the quota check's refusal (409), not a
	// form mistake (422).
	refused bool
}

// request is a request for memory in the chosen pool, as the controller's
// quota check takes it.
func (p *assignPage) request(ns string, memory resource.Quantity) quota.Request {
	return quota.Request{Team: p.team, Pool: p.Pool, Namespace: ns, Memory: memory}
}

// joinFits tells whether a request of memory in ns may join the waiting list
// of whole cards (cards) or of size: what the team holds in the pool, plus
// its requests already waiting in that list, plus this one, stays within its
// quota. A waiting request holds nothing in the controller, so without this
// bound the list would grow up to the churn limit (decision of 11e).
func (p *assignPage) joinFits(ns string, memory resource.Quantity, cards bool, size resource.Quantity) bool {
	held := append(slices.Clone(p.standing.Held), waitingHoldings(p.standing.waiting, cards, size)...)
	return quota.Check(p.request(ns, memory), p.standing.limits(), held).Allowed
}

// quotaRefusal says why a request is over the quota, in the portal's words
// (decision 42, F9 wording R32 and R33): what the team or the namespace uses
// of its limit in the pool (by its display name), then that this request
// (withSize) or any size (no size implied) does not fit, and what to do.
// Another reason keeps the controller's message. The controller refuses when
// what is used plus the request passes the limit, so "has reached its limit"
// would not always be true.
func quotaRefusal(d quota.Decision, req quota.Request, poolTitle string, withSize bool) string {
	used := d.Used.String() + " of " + d.Limit.String() + " used in " + poolTitle + ". "
	switch d.Reason {
	case v1alpha1.ReasonOverQuota:
		fits := "No size fits in what is left of your team's limit."
		if withSize {
			fits = "This request (" + req.Memory.String() + ") would go over your team's limit."
		}
		return "Your team: " + used + fits + " Release a reservation or ask an administrator for more."
	case v1alpha1.ReasonOverNamespaceCap:
		fits := "No size fits in what is left of this namespace's limit."
		if withSize {
			fits = "This request (" + req.Memory.String() + ") would go over this namespace's limit."
		}
		return "This namespace: " + used + fits + " Release a reservation or ask an administrator for more."
	}
	return d.Message(req)
}

// overText says why a size is over the team's quota.
func overText(reason string) string {
	if reason == v1alpha1.ReasonOverNamespaceCap {
		return "over the namespace limit"
	}
	return "over your team's limit"
}

// assignInput is what a request names.
type assignInput struct {
	namespace, pool, size, cards, duration, name string
	// pick is the size-first form's choice, pool/size; handleAssign splits it
	// into pool and size before anything is checked.
	pick string
	// days is the duration in whole days, used when duration is empty;
	// lifetime requests a Lifetime.
	days     string
	lifetime bool
	// openshiftAI marks the reservation for OpenShift AI.
	openshiftAI bool
	// checkPool builds the form of the chosen pool alone, the one a write
	// checks; the page shown is always the one list.
	checkPool bool
	// facts are what the fresh team check of a write already read, so that
	// the form shown again or the request does not read it twice.
	facts *teamFacts
}

// teamFacts is what checkTeam reads about a namespace's team: the policy
// parameters and the team label key, the namespace and the GPUTeams.
type teamFacts struct {
	data     map[string]string
	dataErr  error
	keys     teams.Keys
	ns       corev1.Namespace
	gpuTeams []v1alpha1.GPUTeam
	// levels are the service level settings parsed from data, once.
	levels levelSettings
}

// buildAssignPage fills the form for in. namespaces are the writable
// namespaces to offer; in.namespace must be one of them to go further.
func (s *Server) buildAssignPage(ctx context.Context, namespaces []string, in assignInput) (*assignPage, error) {
	p := &assignPage{Namespaces: namespaces, Pools: []PoolOption{}, Sizes: []SizeOption{}, Name: in.name, Duration: in.duration, Size: in.size,
		Days: in.days, Lifetime: in.lifetime, OpenShiftAI: in.openshiftAI, NoPool: len(s.cfg.Pools) == 0}
	if in.namespace == "" && len(namespaces) == 1 {
		in.namespace = namespaces[0]
	}
	if !slices.Contains(namespaces, in.namespace) {
		if in.namespace != "" {
			p.Error = "Choose one of your namespaces."
		}
		// No namespace, so no level: the default comes with the namespace.
		return p, nil
	}
	p.Namespace = in.namespace
	reads := teamReads{ctx: ctx, s: s}
	// The parameters are read once: the maximum duration and the team label
	// key come from them. A write has them from its fresh team check.
	var data map[string]string
	var perr error
	var obj corev1.Namespace
	var levels levelSettings
	nsObj := &obj
	if f := in.facts; f != nil {
		data, perr, obj, levels = f.data, f.dataErr, f.ns, f.levels
		reads.gpuTeams, reads.teamsLoaded = f.gpuTeams, true
	} else {
		data, perr = s.readParams(ctx)
		if err := s.kube.Get(ctx, client.ObjectKey{Name: in.namespace}, &obj); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, fmt.Errorf("read namespace %s: %w", in.namespace, err)
			}
			nsObj = nil
		}
	}
	keys, err := s.keysOf(data, perr)
	if err != nil {
		return nil, err
	}
	if in.facts == nil {
		levels = s.levelSettingsOf(data, perr)
	}
	lv := levels.of(nsObj)
	p.level, p.judged, p.timed, p.from = lv.name, lv.judged, lv.timed, lv.from
	p.WaitTime = waitingTimeText(lv.from)
	p.MaxDuration = limitText(p.timed.Maximum)
	p.DefaultDuration = limitText(p.timed.Default)
	if p.Duration == "" {
		p.Duration = p.DefaultDuration
	}
	// Whole days (7k5) when the level's maximum allows one.
	if p.DaysMax = int(p.timed.Maximum / day); p.DaysMax >= 1 {
		def := min(max(int(p.timed.Default/day), 1), p.DaysMax)
		p.ByDays, p.DefaultDays, p.MaxDays = true, daysText(time.Duration(def)*day), daysText(time.Duration(p.DaysMax)*day)
		if p.Days == "" {
			p.Days = strconv.Itoa(def)
		}
	}
	if nsObj != nil {
		p.team = keys.TeamOf(nsObj.Labels)
	}
	if p.team == "" {
		p.Error = textNoTeam(in.namespace)
		return p, nil
	}
	switch {
	case lv.unreadable:
		p.Error = textLevelsUnreadable
		return p, nil
	case lv.none():
		p.Error = textNoLevel
		return p, nil
	}
	rank := lv.rank
	// The team's standing in every listed pool, from the inventory's cached
	// snapshot and the GPUTeams (teamquota.go). Unreadable, no pool is
	// offered on a guess.
	metas, err := s.namespaces.TeamNamespaces(ctx, keys)
	if err != nil {
		return nil, fmt.Errorf("list the namespaces of team %s: %w", p.team, err)
	}
	standings, _, err := reads.standings(p.team, teams.Resolve(keys, metas), rank)
	if err != nil {
		return nil, err
	}
	// The pools the inventory last saw: the sizes the controller published.
	// Unavailable (the standings above would have failed too): none.
	poolViews := map[string]PoolView{}
	inv, _ := reads.inventory() // read by the standings above
	for _, pv := range inv.Pools {
		poolViews[pv.Name] = pv
	}
	// The page shown is the one list of every pool (F9 PR 3); the pool and
	// size a link names select its row.
	if !in.checkPool {
		p.oneList(in, standings, poolViews, s.catalog(ctx))
		if openShiftAIOn(data, perr) {
			for _, o := range p.Sizes {
				if o.takeable() && poolViews[o.pool].openshiftAI && !slices.Contains(p.OpenShiftAIPools, o.PoolTitle) {
					p.OpenShiftAIPools = append(p.OpenShiftAIPools, o.PoolTitle)
				}
			}
		}
		return p, nil
	}
	// A write checks the chosen pool alone. With exactly one open pool it is
	// the default; the pools are listed open first, then the closed ones,
	// each in list order.
	var open []string
	for i := range standings {
		if standings[i].open() {
			open = append(open, standings[i].Access.Pool)
		}
	}
	if in.pool == "" && len(open) == 1 {
		in.pool = open[0]
	}
	for _, pass := range []bool{true, false} {
		for i := range standings {
			st := &standings[i]
			if st.open() != pass {
				continue
			}
			p.Pools = append(p.Pools, PoolOption{Name: st.Access.Pool, Title: st.Title, Access: st.open(), Reason: reasonWord(st.Reason), Message: st.Message})
			if st.Access.Pool == in.pool {
				p.standing = st
			}
		}
	}
	for i := range p.Pools {
		if p.Pools[i].Name != in.pool {
			continue
		}
		p.Pools[i].Selected = true
		p.Pool, p.PoolTitle = in.pool, p.Pools[i].Title
		if !p.Pools[i].Access {
			// "<pool>: <why>", as the form's closed notes say it.
			p.Error = p.Pools[i].Title + ": " + p.Pools[i].Message
			return p, nil
		}
		p.Ready = true
	}
	if in.pool != "" && p.Pool == "" {
		p.Error = "Choose a size from the list."
	}
	if !p.Ready {
		return p, nil
	}
	p.poolTail(in, poolViews[p.Pool])
	return p, nil
}

// poolTail fills what depends on the chosen pool (p.Pool, p.standing): its
// lifetime note, the sizes or cards it offers with the team's quota applied,
// and which size is selected. It is the whole of the pool-dependent part of
// the form, so that the size-first form can run it once per open pool.
func (p *assignPage) poolTail(in assignInput, pv PoolView) {
	// The meaning is said once on the form (assign.html); per pool, the
	// team's Lifetime use of its limit, or why a request would wait.
	p.LifetimeNote = "Lifetime: " + p.standing.lifetimeText()
	switch {
	case p.standing.Access.LifetimeLimit.IsZero():
		// A limit of 0: what happens to the request (decision 42), never "0 of 0".
		p.LifetimeNote = lifetimeZeroText
	case p.standing.lifetimeFull():
		p.LifetimeNote = lifetimeFullText
	}
	p.MaintenanceNote = maintenanceNote(pv.Cards)
	if pv.wholeCard {
		p.wholeCards(in, pv)
		p.CardsWaiting = countWaiting(pv.waiters, true, resource.Quantity{})
		return
	}
	p.Sizes, p.SizesPublished = poolSizes(pv)
	// A pool that publishes no size has no card online (a node down or being
	// re-cut): no form, one sentence, never a Size list with nothing in it.
	if len(p.Sizes) == 0 {
		p.Ready, p.Error = false, fmt.Sprintf("Pool %s has no card online. Choose another pool.", p.PoolTitle)
		return
	}
	for i := range p.Sizes {
		req := p.request(in.namespace, p.Sizes[i].quantity)
		if d := quota.Check(req, p.standing.limits(), p.standing.Held); !d.Allowed {
			p.Sizes[i].Over = overText(d.Reason)
			p.Sizes[i].refusal, p.Sizes[i].refusalNoSize = p.refusal(d, req, true), p.refusal(d, req, false)
		}
		if o := p.Sizes[i]; o.Over == "" && o.Known && o.Free == 0 {
			// Who waits ahead (decision 42), on the row (F9 wording R9):
			// never "0 waiting" beside "position 1 of 1". The pool may
			// serve in strict order or not, which this page does not know:
			// no promise of an order.
			p.Sizes[i].fullWords = "full - nobody waiting"
			if n := countWaiting(pv.waiters, false, o.quantity); n > 0 {
				p.Sizes[i].fullWords = fmt.Sprintf("full - %d waiting", n)
			}
			p.Joins = []string{"Your reservation will wait for a free slice."}
		}
	}
	// No size the team may take: no request form, and the page says why:
	// the chosen size's refusal, else the first size's without a size.
	if len(p.Sizes) > 0 && !slices.ContainsFunc(p.Sizes, func(o SizeOption) bool { return o.Over == "" }) {
		refusal := p.Sizes[0].refusalNoSize
		if i := slices.IndexFunc(p.Sizes, func(o SizeOption) bool { return o.offers(strings.TrimSpace(in.size)) }); i >= 0 {
			refusal = p.Sizes[i].refusal
		}
		p.Ready, p.refused, p.Error = false, true, refusal
		return
	}
	p.selectSize(func(o SizeOption) bool { return o.offers(strings.TrimSpace(in.size)) })
}

// wholeCards fills the card count of a whole-card pool: 1 to the most cards
// one node holds (at most MaxWholeCards), each checked against the team's
// quota as cards times the card memory, as the controller counts them. The
// requested count is chosen when the team may take it, else the smallest
// that fits on one node now, else the smallest it may take.
func (p *assignPage) wholeCards(in assignInput, pv PoolView) {
	p.WholeCard, p.FreeTogether = true, pv.freeTogether
	switch {
	case pv.cardMemory == nil:
		p.Ready, p.Error = false, fmt.Sprintf("Pool %s: its cards differ in memory, so no whole card can be reserved.", p.PoolTitle)
		return
	case pv.perNode == 0:
		p.Ready, p.Error = false, fmt.Sprintf("Pool %s has no whole card online.", p.PoolTitle)
		return
	}
	for n := 1; n <= min(v1alpha1.MaxWholeCards, pv.perNode); n++ {
		memory := pv.cardMemory.DeepCopy()
		memory.Mul(int64(n))
		o := CardsOption{Count: n, memory: memory}
		req := p.request(in.namespace, memory)
		if d := quota.Check(req, p.standing.limits(), p.standing.Held); !d.Allowed {
			o.Over = overText(d.Reason)
			o.refusal, o.refusalNoSize = p.refusal(d, req, true), p.refusal(d, req, false)
		}
		p.Cards = append(p.Cards, o)
	}
	want, _ := strconv.Atoi(in.cards)
	if !slices.ContainsFunc(p.Cards, func(o CardsOption) bool { return o.Over == "" }) {
		refusal := p.Cards[0].refusalNoSize
		if i := slices.IndexFunc(p.Cards, func(o CardsOption) bool { return o.Count == want }); i >= 0 {
			refusal = p.Cards[i].refusal
		}
		p.Ready, p.refused, p.Error = false, true, refusal
		return
	}
	for _, ok := range []func(o CardsOption) bool{
		func(o CardsOption) bool { return o.Count == want },
		func(o CardsOption) bool { return o.Count <= pv.freeTogether },
		func(CardsOption) bool { return true },
	} {
		if i := slices.IndexFunc(p.Cards, func(o CardsOption) bool { return o.Over == "" && ok(o) }); i >= 0 {
			p.Cards[i].Selected = true
			return
		}
	}
}

// poolSizes returns the sizes a request may name in the pool: those the
// controller published in its GPUPool status (what admission accepts), or,
// when none are published, the inventory's. Free counts come from the
// inventory.
func poolSizes(pv PoolView) ([]SizeOption, bool) {
	var out []SizeOption
	for _, q := range pv.published {
		if q.Sign() > 0 && !slices.ContainsFunc(out, func(o SizeOption) bool { return o.quantity.Cmp(q) == 0 }) {
			out = append(out, SizeOption{Memory: q.String(), quantity: q, published: true})
		}
	}
	published := len(out) > 0
	if !published {
		for _, sv := range pv.Sizes {
			if q, err := resource.ParseQuantity(sv.Memory); err == nil {
				out = append(out, SizeOption{Memory: q.String(), quantity: q})
			}
		}
	}
	for i := range out {
		for _, sv := range pv.Sizes {
			if q, err := resource.ParseQuantity(sv.Memory); err == nil && q.Cmp(out[i].quantity) == 0 {
				out[i].Free, out[i].Total, out[i].Known = sv.Free, sv.Total, true
				// A device on a card in maintenance is free until its date
				// (round 5): counted apart in the option, free all the same.
				held, until := maintenanceFree(pv.Cards, sv.Memory, "%d free until %s")
				out[i].FreeNow, out[i].Until = sv.Free-held, strings.Join(until, ", ")
			}
		}
		// A device of a card's full size on a card that can be taken whole
		// is a whole card (decision 42), as the catalog labels it.
		out[i].WholeCard = slices.ContainsFunc(pv.Cards, func(c CardView) bool {
			return c.card != nil && c.card.Whole() && out[i].quantity.Cmp(c.card.FullSize) == 0
		})
	}
	return out, published
}

// offers tells whether s, a requested size, names o: o's own text as the form
// sends it, or a size of the same value in the form of sizePattern (20480Mi
// for 20Gi). Nothing else is parsed (F1), and a size is never taken as it is
// (Rule 2).
func (o SizeOption) offers(s string) bool {
	if s == o.Memory {
		return true
	}
	q, ok := sizeInput(s)
	return ok && o.quantity.Cmp(q) == 0
}

// sizeInput parses a requested size that has the form of sizePattern; any
// other string is refused unparsed.
func sizeInput(s string) (resource.Quantity, bool) {
	if !sizePattern.MatchString(s) {
		return resource.Quantity{}, false
	}
	q, err := resource.ParseQuantity(s)
	return q, err == nil
}

// writableNamespaces returns the names of the writable namespaces of list
// that have a team: the form offers no namespace that cannot get a GPU.
func writableNamespaces(list []Namespace) []string {
	var out []string
	for _, n := range list {
		if n.Writable && !n.NoTeam {
			out = append(out, n.Name)
		}
	}
	return out
}

func (s *Server) handleAssignPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	list, ok := s.userNamespaces(w, r, id)
	if !ok {
		return
	}
	q := r.URL.Query()
	page, err := s.buildAssignPage(r.Context(), writableNamespaces(list), assignInput{
		namespace: q.Get(fieldNamespace), pool: q.Get(fieldPool), size: q.Get(fieldSize), cards: q.Get(fieldCards),
		duration: q.Get(fieldDuration), name: q.Get(fieldName), pick: q.Get(fieldPick),
		days: q.Get(fieldDays), lifetime: q.Get(fieldLifetime) == confirmYes, openshiftAI: q.Get(fieldOpenShiftAI) == confirmYes,
	})
	if err != nil {
		s.log.Error("building the Assign form failed", "user", id.User, "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	data := s.basePage(r, id, "assign")
	if data.CSRF, err = s.csrf.Token(w, r, id); err != nil {
		s.log.Error("issuing a CSRF token failed", "error", err)
		s.refuseInternal(w, r)
		return
	}
	data.Assign = page
	page.Reserved = s.reservedView(r, id, page.Namespaces, q.Get(fieldNamespace), q.Get(fieldReserved))
	page.Joined = q.Get(fieldJoined) == confirmYes
	s.render(w, r, "assign", data)
}

// allowWrite applies the per-identity rate limit, writing 429 when it is
// exceeded. It takes the token before the handler goes on, so a burst cannot
// pass the limit; mutating gives the token back to a request refused before
// it wrote anything (F8, writeMark).
func (s *Server) allowWrite(w http.ResponseWriter, r *http.Request, id auth.Identity) bool {
	if s.limiter.allow(id.Key()) {
		if m, ok := r.Context().Value(writeMarkKey{}).(*writeMark); ok {
			m.key = id.Key()
		}
		return true
	}
	s.log.Info("write rate limit exceeded", "path", r.URL.Path, "user", id.User)
	w.Header().Set("Retry-After", strconv.Itoa(int(WriteRateWindow/WriteRateLimit/time.Second)))
	s.refuseTooMany(w, r)
	return false
}

// checkNamespace is the fresh check of every write: ns is a namespace name,
// with a team that is switched on, the user may create pods there (the design's "may request a GPU
// here") and may do verb on the GPUReservation name (empty: any) there, the
// exact right the write uses. It writes the refusal and returns false
// otherwise. The rights are checked first: a user who may not use ns is
// told only that, whether ns exists or not. A namespace the user may use
// without a team label, or with an empty one, or that does not exist, has
// "no team" (true of all three). requireTeam is false for a release, which
// stays possible after the namespace lost its team or the team was switched
// off.
func (s *Server) checkNamespace(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker, ns, verb, name string, requireTeam bool) bool {
	_, ok := s.checkNamespaceFacts(w, r, id, fresh, ns, verb, name, requireTeam)
	return ok
}

// checkNamespaceFacts is checkNamespace that also returns what the team check
// read (nil when requireTeam is false).
func (s *Server) checkNamespaceFacts(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker, ns, verb, name string, requireTeam bool) (*teamFacts, bool) {
	if len(validation.IsDNS1123Label(ns)) > 0 {
		s.refuseNotAllowed(w, r, ns)
		return nil, false
	}
	ok, err := fresh.CanCreatePodsFresh(r.Context(), id, ns)
	if err == nil && ok {
		ok, err = fresh.CanFresh(r.Context(), id, verb, auth.APIGroup, resourceAssignments, ns, name)
	}
	if err != nil {
		s.log.Error("access review failed", "user", id.User, "namespace", ns, "error", err)
		s.refuseUnavailable(w, r)
		return nil, false
	}
	if !ok {
		s.log.Info("write refused: the user lacks create pods or "+verb+" gpureservations in the namespace", "path", r.URL.Path, "user", id.User, "namespace", ns)
		s.refuseNotAllowed(w, r, ns)
		return nil, false
	}
	if !requireTeam {
		return nil, true
	}
	f, ok := s.checkTeamFacts(w, r, id, ns, verb == verbCreate)
	if !ok {
		return nil, false
	}
	// A user's write needs a service level the levels name (rule a3), and
	// settings the portal can read: unreadable is not "no level".
	f.levels = s.levelSettingsOf(f.data, f.dataErr)
	switch lv := f.levels.of(&f.ns); {
	case lv.unreadable:
		s.refuseLevelsUnreadable(w, r)
		return nil, false
	case lv.none():
		team := f.keys.TeamOf(f.ns.Labels)
		s.log.Info("write refused: the namespace has no service level", "path", r.URL.Path, "user", id.User, "namespace", ns, "team", team)
		s.refuseNoLevel(w, r)
		return nil, false
	}
	return f, true
}

// checkTeam answers, and returns false, when ns may not take a new
// assignment or a renewal: no team (or no namespace) 403, its team switched
// off 403, the key, the namespace or the GPUTeams unreadable 503. A user's
// write (checkNamespace) and the Admin view's Renew refuse alike.
func (s *Server) checkTeam(w http.ResponseWriter, r *http.Request, id auth.Identity, ns string) bool {
	_, ok := s.checkTeamFacts(w, r, id, ns, false)
	return ok
}

// checkTeamFacts is checkTeam that also returns what it read. A request for
// a new reservation (requesting) in a namespace without a team is refused
// with the sentence of its row on My reservations, 422 (decision 44).
func (s *Server) checkTeamFacts(w http.ResponseWriter, r *http.Request, id auth.Identity, ns string, requesting bool) (*teamFacts, bool) {
	f := &teamFacts{}
	f.data, f.dataErr = s.readParams(r.Context())
	var err error
	if f.keys, err = s.keysOf(f.data, f.dataErr); err != nil {
		s.log.Error("the team label key cannot be read", "error", err)
		s.refuseUnavailable(w, r)
		return nil, false
	}
	if err := s.kube.Get(r.Context(), client.ObjectKey{Name: ns}, &f.ns); err != nil {
		if apierrors.IsNotFound(err) {
			s.refuseNoTeam(w, r, ns)
			return nil, false
		}
		s.log.Error("reading a namespace failed", "namespace", ns, "error", err)
		s.refuseUnavailable(w, r)
		return nil, false
	}
	team := f.keys.TeamOf(f.ns.Labels)
	if team == "" {
		s.log.Info("write refused: the namespace has no team", "path", r.URL.Path, "user", id.User, "namespace", ns, "key", f.keys.Team)
		if requesting {
			s.refuseNoTeamYet(w, r)
		} else {
			s.refuseNoTeam(w, r, ns)
		}
		return nil, false
	}
	if f.gpuTeams, err = s.gpuTeams(r.Context()); err != nil {
		s.log.Error("reading the GPUTeams failed", "team", team, "error", err)
		s.refuseUnavailable(w, r)
		return nil, false
	}
	if !teams.Lookup(f.gpuTeams, team).Enabled {
		s.log.Info("write refused: the team is switched off", "path", r.URL.Path, "user", id.User, "namespace", ns, "team", team)
		s.refuseTeamDisabled(w, r, team)
		return nil, false
	}
	return f, true
}

// apiRefusal maps an API refusal of a write to the status and message to
// show: 403 (an admission policy or RBAC), 422 (validation), 409 (a name
// taken or a conflict). ok is false for any other error.
func apiRefusal(err error) (code int, msg string, ok bool) {
	var st apierrors.APIStatus
	if !errors.As(err, &st) {
		return 0, "", false
	}
	switch {
	case apierrors.IsForbidden(err):
		code = http.StatusForbidden
	case apierrors.IsInvalid(err):
		code = http.StatusUnprocessableEntity
	case apierrors.IsAlreadyExists(err), apierrors.IsConflict(err):
		code = http.StatusConflict
	default:
		return 0, "", false
	}
	msg = st.Status().Message
	if readable, ok := reservationQuotaRefusal(msg); ok {
		return code, readable, true
	}
	// An admission policy's message follows this prefix; the rest names
	// the policy and its binding.
	if _, after, found := strings.Cut(msg, "denied request: "); found {
		msg = after
	}
	return code, truncateMessage(msg), true
}

// quotaLimited is the bound in the API server's "exceeded quota" refusal
// of a GPUReservation create.
var quotaLimited = regexp.MustCompile(`limited: [^,]*count/gpureservations\.opengpuaas\.io=(\d+)`)

// reservationQuotaRefusal rewrites the API server's refusals of a
// reservation create by a quota on the number of GPUReservations (the
// controller's reservation quota, decision 70, or an administrator's own) as
// a sentence; false for any other message, shown as it is.
func reservationQuotaRefusal(msg string) (string, bool) {
	if !strings.Contains(msg, "count/gpureservations.opengpuaas.io") {
		return "", false
	}
	switch {
	case strings.Contains(msg, "exceeded quota: "):
		bound := ""
		if m := quotaLimited.FindStringSubmatch(msg); m != nil {
			bound = " (" + m[1] + ")"
		}
		return "This namespace holds the most reservations it may" + bound +
			". Release one, then try again. Refused ones go by themselves later; delete them to make room now.", true
	case strings.Contains(msg, "status unknown for quota: "):
		return "The reservation limit of this namespace is being set up; try again in a few seconds.", true
	}
	return "", false
}

func (s *Server) handleAssign(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	if !s.allowWrite(w, r, id) {
		return
	}
	in := assignInput{
		namespace: strings.TrimSpace(r.PostFormValue(fieldNamespace)),
		pool:      strings.TrimSpace(r.PostFormValue(fieldPool)),
		size:      strings.TrimSpace(r.PostFormValue(fieldSize)),
		cards:     strings.TrimSpace(r.PostFormValue(fieldCards)),
		duration:  strings.TrimSpace(r.PostFormValue(fieldDuration)),
		name:      strings.TrimSpace(r.PostFormValue(fieldName)),
		pick:      strings.TrimSpace(r.PostFormValue(fieldPick)),
		days:      strings.TrimSpace(r.PostFormValue(fieldDays)),
		lifetime:  r.PostFormValue(fieldLifetime) == confirmYes,

		openshiftAI: r.PostFormValue(fieldOpenShiftAI) == confirmYes,
	}
	facts, ok := s.checkNamespaceFacts(w, r, id, fresh, in.namespace, verbCreate, "", true)
	if !ok {
		return
	}
	in.facts = facts
	ctx := r.Context()
	// The form shown again on a refusal offers only the namespace just
	// checked: a write handler reads no cached right.
	page, err := s.buildAssignPage(ctx, []string{in.namespace}, in)
	if err != nil {
		s.log.Error("building the Assign form failed", "user", id.User, "namespace", in.namespace, "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	// A refusal shows the one list again (the page as built above), with the
	// error msg above it ("" when the error is under its field).
	list := page
	show := func(code int, msg string) {
		list.NameError, list.SizeError, list.Error = page.NameError, page.SizeError, msg
		s.renderAssignForm(w, r, id, code, list)
	}
	fail := show
	// The pick names the pool and the size or card count. The checks below
	// then run on that pool alone as if it had been posted, so a stale or
	// forged pick (another team's pool, an offline pool, a size the pool does
	// not publish) is refused exactly as a forged pool and size are.
	if in.pool == "" {
		pool, rest, ok := strings.Cut(in.pick, "/")
		if !ok || pool == "" || rest == "" || strings.Contains(rest, "/") {
			fail(http.StatusUnprocessableEntity, "Choose a size from the list.")
			return
		}
		in.pool = pool
		if n, whole := strings.CutPrefix(rest, "cards:"); whole {
			in.cards = n
		} else {
			in.size = rest
		}
	}
	in.checkPool = true
	if page, err = s.buildAssignPage(ctx, []string{in.namespace}, in); err != nil {
		s.log.Error("building the Assign form failed", "user", id.User, "namespace", in.namespace, "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	if !page.Ready {
		if page.Error == "" {
			page.Error = "Choose a size from the list."
		}
		code := http.StatusUnprocessableEntity
		if page.refused {
			code = http.StatusConflict
			// The list's row is the field refused.
			page.SizeError = "Over your team's limit."
		}
		fail(code, page.Error)
		return
	}
	if in.openshiftAI {
		why, err := s.notOpenToAI(ctx, facts, page, list.OpenShiftAIPools)
		if err != nil {
			s.log.Error("reading a pool failed", "user", id.User, "pool", page.Pool, "error", err)
			s.refuseUnavailable(w, r)
			return
		}
		if why != "" {
			fail(http.StatusUnprocessableEntity, why)
			return
		}
	}
	// The shape the pool's mode takes: whole cards (spec.cards) or a size
	// (spec.memory), each one the form offered and the quota allows.
	var shape v1alpha1.GPUReservationSpec
	what, held := "", ""         // for the log, and in the page's words
	joins, waits := false, false // waits: it may, for its cost (requestCost)
	if page.WholeCard {
		cards, _ := strconv.ParseInt(in.cards, 10, 32) // 0 or the limit when wrong: never offered
		n := int(cards)
		i := slices.IndexFunc(page.Cards, func(o CardsOption) bool { return o.Count == n })
		if i < 0 {
			fail(http.StatusUnprocessableEntity, fmt.Sprintf("Choose 1 to %d whole cards in pool %s.", len(page.Cards), page.PoolTitle))
			return
		}
		if page.Cards[i].Over != "" {
			fail(http.StatusConflict, page.Cards[i].refusal)
			return
		}
		// Not that many whole cards free on one node now: the request joins
		// the pool's waiting list (Part B; O14 answered 409 before).
		joins = n > page.FreeTogether
		waits = joins || page.CardsWaiting > 0 // an older one may go first (decision 83)
		if joins && !page.joinFits(in.namespace, page.Cards[i].memory, true, resource.Quantity{}) {
			fail(http.StatusUnprocessableEntity, waitingQuotaMessage)
			return
		}
		shape.Cards, what = ptr.To(int32(cards)), fmt.Sprintf("%d whole cards", n)
		if n == 1 {
			what = "1 whole card"
		}
		held = cardsWords(n)
	} else {
		var size *SizeOption
		for i := range page.Sizes {
			if page.Sizes[i].offers(in.size) {
				size = &page.Sizes[i]
			}
		}
		if size == nil {
			var names []string
			for _, o := range page.Sizes {
				names = append(names, gbOf(o.Memory))
			}
			fail(http.StatusUnprocessableEntity, fmt.Sprintf("Pool %s offers only: %s.", page.PoolTitle, strings.Join(names, ", ")))
			return
		}
		if size.Over != "" {
			// The refused size is marked on its field too, in one line
			// (decision 37); the alert above gives the figures.
			page.SizeError = gbOf(size.Memory) + " is " + size.Over + "."
			fail(http.StatusConflict, size.refusal)
			return
		}
		// No free device of the size in the inventory's snapshot: the
		// request joins the size's waiting list (Part B; O14 answered 409
		// before).
		joins = size.Known && size.Free == 0
		waits = joins || !size.Known // no device of it now: it waits for one
		if joins && !page.joinFits(in.namespace, size.quantity, false, size.quantity) {
			fail(http.StatusUnprocessableEntity, waitingQuotaMessage)
			return
		}
		shape.Memory, what = ptr.To(size.quantity.DeepCopy()), size.Memory
		held = gb(size.quantity) + " slice"
		if size.WholeCard {
			held = cardsWords(1)
		}
	}
	d, err := requestedDuration(in, page.DaysMax)
	if err != nil {
		fail(http.StatusUnprocessableEntity, "Duration: "+err.Error()+".")
		return
	}
	// The minimum duration (decision 66), the policy's and the controller's.
	if d < page.timed.Minimum {
		fail(http.StatusUnprocessableEntity, fmt.Sprintf("Too short: at least %s.", daysText(page.timed.Minimum)))
		return
	}
	if overMaximum(page.level, page.timed, d) != "" {
		fail(http.StatusUnprocessableEntity, fmt.Sprintf("Too long: your level allows at most %s.", daysText(page.timed.Maximum)))
		return
	}
	name := in.name
	if name == "" {
		if name, err = generatedName(); err != nil {
			s.log.Error("generating a name failed", "error", err)
			s.refuseInternal(w, r)
			return
		}
	} else if bad := validation.IsDNS1123Label(name); len(bad) > 0 {
		page.NameError = "Use lowercase letters, digits or hyphens. Start and end with a letter or digit. 63 characters maximum."
		show(http.StatusUnprocessableEntity, "")
		return
	}
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   in.namespace,
			Labels:      map[string]string{LabelManagedBy: ManagedByValue},
			Annotations: map[string]string{AnnotationRequestedBy: id.User},
		},
		Spec: v1alpha1.GPUReservationSpec{
			Pool:      page.Pool,
			Memory:    shape.Memory,
			Cards:     shape.Cards,
			Duration:  &metav1.Duration{Duration: d},
			Requester: id.User,

			OpenShiftAI: in.openshiftAI,
		},
	}
	// A Lifetime request runs as Timed with its duration until an
	// administrator approves it; the portal never sets spec.approval.
	if in.lifetime {
		ga.Spec.Kind = v1alpha1.KindLifetime
	}
	if !s.confirmCost(w, r, id, requestCost(in, page, facts, ga, held, waits)) {
		return
	}
	if err := s.kube.Create(ctx, ga); err != nil {
		if apierrors.IsAlreadyExists(err) {
			page.NameError = fmt.Sprintf("You already have a reservation named %s in %s; choose another name.", name, in.namespace)
			show(http.StatusConflict, "")
			return
		}
		if code, msg, ok := apiRefusal(err); ok {
			s.log.Info("assignment refused by the API", "user", id.User, "namespace", in.namespace, "name", name, "status", code)
			fail(code, msg)
			return
		}
		s.log.Error("creating an assignment failed", "user", id.User, "namespace", in.namespace, "name", name, "error", err)
		s.refuseWriteFailed(w, r, "the reservation could not be created", err)
		return
	}
	s.log.Info("assignment created", "user", id.User, "namespace", in.namespace, "name", name, "pool", page.Pool, "request", what,
		"duration", d.String(), "waitingList", joins)
	// Back to the request page, which shows the new reservation in one alert
	// (post, redirect, get); no flash, so it is announced once.
	back := url.Values{fieldNamespace: {in.namespace}, fieldReserved: {name}}
	if joins {
		back.Set(fieldJoined, confirmYes)
	}
	http.Redirect(w, r, routeAssign+"?"+back.Encode(), http.StatusSeeOther)
}

// reservedView reads back the reservation a request named, for the top of
// the request page: only in a namespace the user may deploy to and only when
// she may get that object (the check the release page makes); nil otherwise.
func (s *Server) reservedView(r *http.Request, id auth.Identity, writable []string, ns, name string) *AssignmentView {
	if name == "" || !slices.Contains(writable, ns) || len(validation.IsDNS1123Subdomain(name)) > 0 {
		return nil
	}
	ctx := r.Context()
	if ok, err := s.checker.Can(ctx, id, verbGet, auth.APIGroup, resourceAssignments, ns, name); err != nil || !ok {
		if err != nil {
			s.log.Warn("access review failed; the new reservation is not shown", "user", id.User, "namespace", ns, "error", err)
		}
		return nil
	}
	var ga v1alpha1.GPUReservation
	if err := s.kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &ga); err != nil {
		if !apierrors.IsNotFound(err) {
			s.log.Warn("reading the new reservation failed", "user", id.User, "namespace", ns, "name", name, "error", err)
		}
		return nil
	}
	lv := s.levelOf(ctx, ns)
	v := s.assignmentView(&ga, true, lv.timed, s.now(), s.catalog(ctx))
	v.setDurationFrom(lv.from)
	return &v
}

// requestedDuration is the duration a request names: its duration typed (the
// form of a level whose maximum is under a day, and API clients), else its
// whole days.
func requestedDuration(in assignInput, daysMax int) (time.Duration, error) {
	// A form that asks in days (daysMax > 0) is answered in days, even when
	// the field is empty.
	if in.duration != "" || (in.days == "" && daysMax == 0) {
		return parseDuration(in.duration)
	}
	n, err := parseDays(in.days, daysMax)
	if err != nil {
		return 0, err
	}
	return time.Duration(n) * day, nil
}

// dayWord is "day" for one, else "days".
func dayWord(n int) string {
	if n == 1 {
		return "day"
	}
	return "days"
}

// parseDays reads a whole number of days typed in a form (Assign, Extend):
// 1 to 9999. With a daysMax the refusal names the bounds; a number within
// 9999 but above daysMax is left to the caller's maximum check.
func parseDays(s string, daysMax int) (int, error) {
	n, err := strconv.Atoi(s)
	if !daysPattern.MatchString(s) || err != nil || n < 1 {
		switch {
		case daysMax == 1:
			return 0, errors.New("enter 1 day")
		case daysMax > 1:
			return 0, fmt.Errorf("enter a whole number of days from 1 to %d", daysMax)
		}
		return 0, errors.New("enter a whole number of days, at least 1")
	}
	return n, nil
}

// renderAssignForm shows the Assign form again with its error.
func (s *Server) renderAssignForm(w http.ResponseWriter, r *http.Request, id auth.Identity, code int, page *assignPage) {
	tok, err := s.csrf.Token(w, r, id)
	if err != nil {
		s.log.Error("issuing a CSRF token failed", "error", err)
		s.refuseInternal(w, r)
		return
	}
	// The same shell as the GET page: an administrator keeps the Admin label
	// and the Administration group. The cached admin check is enough on this
	// write path: it draws navigation only, and every Admin route checks
	// afresh; a withdrawn role shows the group until the cache expires.
	data := s.basePage(r, id, "assign")
	data.CSRF, data.Assign = tok, page
	s.renderStatus(w, r, code, "assign", data)
}

// generatedName returns gpu- and eight random characters.
func generatedName() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = generatedNameChars[int(b[i])%len(generatedNameChars)]
	}
	return "gpu-" + string(b), nil
}

// assignmentTarget reads the assignment a release (verb delete) or a
// renewal (verb patch) names, after the fresh checks of the exact right on
// that object. It writes the response and returns nil when it cannot go on.
func (s *Server) assignmentTarget(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker, verb string, requireTeam bool) *v1alpha1.GPUReservation {
	if !s.allowWrite(w, r, id) {
		return nil
	}
	ns, name := r.PathValue("namespace"), r.PathValue("name")
	if len(validation.IsDNS1123Subdomain(name)) > 0 {
		s.refuseNotFound(w, r)
		return nil
	}
	if !s.checkNamespace(w, r, id, fresh, ns, verb, name, requireTeam) {
		return nil
	}
	return s.getAssignment(w, r, ns, name)
}

// getAssignment reads ns/name, or writes 404 or 503.
func (s *Server) getAssignment(w http.ResponseWriter, r *http.Request, ns, name string) *v1alpha1.GPUReservation {
	var ga v1alpha1.GPUReservation
	if err := s.kube.Get(r.Context(), client.ObjectKey{Namespace: ns, Name: name}, &ga); err != nil {
		if apierrors.IsNotFound(err) {
			// A page that named the reservation by uid was opened while it
			// existed: it is gone since (decision 60). A request that names
			// none gets the 404 page every missing object gets.
			if uidPattern.MatchString(cmp.Or(r.URL.Query().Get(fieldUID), r.PostFormValue(fieldUID))) {
				s.refuseReleased(w, r)
			} else {
				s.refuseNotFound(w, r)
			}
			return nil
		}
		s.log.Error("reading an assignment failed", "namespace", ns, "name", name, "error", err)
		s.refuseUnavailable(w, r)
		return nil
	}
	return &ga
}

// assignmentFlow is where a release (or an administrator's delete) and a
// renewal come from, and so where their pages lead back to.
type assignmentFlow struct {
	// back is the page to return to, backText its link's text.
	back, backText string
	// action is the route the confirmation page's form posts to, verb its
	// button's verb (Release or Delete).
	action, verb string
	// active is the navigation entry of the pages shown; section the Admin
	// view's section when active is "admin" (round 6: a refused write keeps
	// its page's section current).
	active, section string
	// admin is set for the Admin view: each write is audited (adminAudit)
	// and the pages show the administrator.
	admin bool
}

// userFlow is the flow of My reservations for ga.
func userFlow(ga *v1alpha1.GPUReservation) assignmentFlow {
	return assignmentFlow{
		back: routeNamespacesPage + "#" + ga.Namespace + "/" + ga.Name, backText: "Back to My reservations",
		action: "/namespaces/" + ga.Namespace + "/assignments/" + ga.Name + "/release", verb: "Release",
		active: "namespaces",
	}
}

// writeRefused shows the message of a refused release or renewal.
func (s *Server) writeRefused(w http.ResponseWriter, r *http.Request, id auth.Identity, code int, title, msg string, ga *v1alpha1.GPUReservation) {
	s.writeRefusedIn(w, r, id, userFlow(ga), code, title, msg)
}

// writeRefusedIn shows the message of a refused write of flow f.
func (s *Server) writeRefusedIn(w http.ResponseWriter, r *http.Request, id auth.Identity, f assignmentFlow, code int, title, msg string) {
	data := pageData{User: id.User, Admin: f.admin, Active: f.active, AdminSection: f.section, Message: &messagePage{
		Title: title, Text: msg, Back: f.back, BackText: f.backText,
	}}
	s.renderStatus(w, r, code, "message", data)
}

// confirmPage is the data of the page that confirms the release of an
// assignment pods use.
type confirmPage struct {
	Namespace, Name, UID string
	Consumers            []string
	Device               string
	// StopAt is, while pods use the claim, when the controller stops them
	// after a release confirmed now (controller.ReleaseStopAt, decision
	// 65); StopSet tells that it is a date already set (an expiry's stop
	// date, a deletion date), not the release delay from now.
	StopAt  *time.Time
	StopSet bool
	// Delay is the release stop delay in words (the controller's
	// --release-stop-delay), "" for none.
	Delay string
	// Action is the route the confirmed form posts to, Back the page to
	// return to, Verb the button's verb.
	Action, Back, Verb string
	// Reclaim is set for the Admin view's Reclaim now: the pods are stopped
	// now, and the form asks a reason.
	Reclaim bool
	// PoolSlice is the pool and the size in readable words (decision 45:
	// the page names what is released).
	PoolSlice string
	// Version is the resourceVersion the page shows, the delete's
	// precondition; Pods the digest of the pods it lists, so that a status
	// write that changed no pod does not bring the page back.
	Version string
	Pods    string
}

// fieldPods is the form field that carries the digest of the pods the
// confirmation page listed.
const fieldPods = "pods"

// podsDigest identifies which pods use a reservation (not only how many): a
// pod that ended and another that started leave the count as it was.
func podsDigest(consumers []string) string {
	sorted := slices.Sorted(slices.Values(consumers))
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	return hex.EncodeToString(sum[:8])
}

// renderConfirm shows the confirmation of a release: a form with the same
// hidden fields and confirm=yes.
func (s *Server) renderConfirm(w http.ResponseWriter, r *http.Request, id auth.Identity, admin bool, ga *v1alpha1.GPUReservation) {
	f := userFlow(ga)
	f.admin = admin
	s.renderConfirmIn(w, r, id, f, ga)
}

// renderConfirmIn is renderConfirm for flow f.
func (s *Server) renderConfirmIn(w http.ResponseWriter, r *http.Request, id auth.Identity, f assignmentFlow, ga *v1alpha1.GPUReservation) {
	tok, err := s.csrf.Token(w, r, id)
	if err != nil {
		s.log.Error("issuing a CSRF token failed", "error", err)
		s.refuseInternal(w, r)
		return
	}
	cat := s.catalog(r.Context())
	whole := false
	if ga.Spec.Memory != nil {
		whole = wholeCardOf(cat, ga.Spec.Pool, *ga.Spec.Memory)
	}
	data := pageData{User: id.User, Admin: f.admin, Active: f.active, AdminSection: f.section, CSRF: tok, Confirm: &confirmPage{
		Namespace: ga.Namespace, Name: ga.Name, UID: string(ga.UID), Consumers: ga.Status.Consumers, Device: ga.Status.Device,
		Action: f.action, Back: f.back, Verb: f.verb, Reclaim: f.verb == verbReclaim,
		PoolSlice: poolSlice(ga, poolTitle(cat, ga.Spec.Pool), whole),
		Version:   ga.ResourceVersion, Pods: podsDigest(ga.Status.Consumers), Delay: delayText(s.cfg.ReleaseStopDelay),
	}}
	// A refused reservation's date is when it is deleted, not when pods stop
	// (F3): it never had pods.
	if len(ga.Status.Consumers) > 0 && ga.Status.Phase != v1alpha1.PhaseFailed {
		// What the controller sets when the release starts waiting, with
		// the delay the portal was given as the controller's
		// --release-stop-delay.
		now := s.now()
		stop := controller.ReleaseStopAt(ga, s.cfg.ReleaseStopDelay, now).UTC()
		fresh := controller.ReleaseStopAt(&v1alpha1.GPUReservation{}, s.cfg.ReleaseStopDelay, now)
		data.Confirm.StopAt, data.Confirm.StopSet = &stop, stop.Before(fresh)
	}
	s.render(w, r, "confirm", data)
}

// handleReleaseConfirm is GET on the release route: the confirmation page of
// the release of an assignment pods use, for the version (uid) the page
// showed. It writes nothing; the POST it leads to checks everything again.
func (s *Server) handleReleaseConfirm(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	ns, name := r.PathValue("namespace"), r.PathValue("name")
	list, ok := s.userNamespaces(w, r, id)
	if !ok {
		return
	}
	if !slices.ContainsFunc(list, func(n Namespace) bool { return n.Name == ns && n.Writable }) || len(validation.IsDNS1123Subdomain(name)) > 0 {
		s.refuseNotFound(w, r)
		return
	}
	// The portal reads the object only for a user who may read it.
	if ok, err := s.checker.Can(r.Context(), id, verbGet, auth.APIGroup, resourceAssignments, ns, name); err != nil || !ok {
		if err != nil {
			s.log.Warn("access review failed", "user", id.User, "namespace", ns, "error", err)
		}
		s.refuseNotFound(w, r)
		return
	}
	ga := s.getAssignment(w, r, ns, name)
	if ga == nil {
		return
	}
	// A link without uid opens the current version; a uid that is not the current one is refused.
	if uid := r.URL.Query().Get(fieldUID); uid != "" && uid != string(ga.UID) {
		s.writeRefused(w, r, id, http.StatusConflict, "Changed since you looked", changedMessage, ga)
		return
	}
	s.renderConfirm(w, r, id, s.basePage(r, id, "").Admin, ga)
}

func (s *Server) handleRelease(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	ga := s.assignmentTarget(w, r, id, fresh, verbDelete, false)
	if ga == nil {
		return
	}
	s.releaseAssignment(w, r, id, userFlow(ga), ga)
}

// releaseAssignment deletes ga, read after the checks of the write, as the
// form asks: the object it names (uid), confirmed first when pods use it.
// The controller then releases the claim once no pod uses it; pods that
// still use it at the stop date it stores when the release starts waiting
// (or at an expired assignment's deletion date) it stops.
func (s *Server) releaseAssignment(w http.ResponseWriter, r *http.Request, id auth.Identity, f assignmentFlow, ga *v1alpha1.GPUReservation) {
	uid := r.PostFormValue(fieldUID)
	if !uidPattern.MatchString(uid) {
		s.writeRefusedIn(w, r, id, f, http.StatusUnprocessableEntity, f.verb+" refused",
			"The form does not say which reservation to "+strings.ToLower(f.verb)+"; open the page again.")
		return
	}
	// The assignment the page showed, not one requested again under its
	// name since.
	if types.UID(uid) != ga.UID {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Changed since you looked", changedMessage)
		return
	}
	if !ga.DeletionTimestamp.IsZero() {
		http.Redirect(w, r, f.back, http.StatusSeeOther)
		return
	}
	// Every release is confirmed first (decision 45): the page says what
	// happens, and names the pods that use the GPU.
	if r.PostFormValue(fieldConfirm) != confirmYes {
		s.renderConfirmIn(w, r, id, f, ga)
		return
	}
	// The UID of the form is the precondition: the API refuses the delete
	// if the object under that name is another one by then. The version the
	// page showed (the one just read, for a form without it) is one too: a
	// pod that started to use the GPU since changed the status, and the
	// release is then confirmed again on what is there. A status write that
	// changed no pod (the usage figures) is not worth asking again: the
	// delete is retried once on the current version.
	formUID := types.UID(uid)
	rv := cmp.Or(r.PostFormValue(formVersion), ga.ResourceVersion)
	err := s.kube.Delete(r.Context(), ga, client.Preconditions{UID: &formUID, ResourceVersion: &rv})
	if apierrors.IsConflict(err) {
		var cur v1alpha1.GPUReservation
		if s.kube.Get(r.Context(), client.ObjectKeyFromObject(ga), &cur) != nil || cur.UID != formUID {
			s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Changed since you looked", changedMessage)
			return
		}
		if r.PostFormValue(fieldPods) != podsDigest(cur.Status.Consumers) {
			s.renderConfirmIn(w, r, id, f, &cur)
			return
		}
		rv = cur.ResourceVersion
		err = s.kube.Delete(r.Context(), &cur, client.Preconditions{UID: &formUID, ResourceVersion: &rv})
	}
	switch {
	case err == nil || apierrors.IsNotFound(err):
	case apierrors.IsConflict(err):
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Changed since you looked", changedMessage)
		return
	default:
		if code, msg, ok := apiRefusal(err); ok {
			s.log.Info("release refused by the API", "user", id.User, "namespace", ga.Namespace, "name", ga.Name, "status", code)
			s.writeRefusedIn(w, r, id, f, code, f.verb+" refused", msg)
			return
		}
		s.log.Error("releasing an assignment failed", "user", id.User, "namespace", ga.Namespace, "name", ga.Name, "error", err)
		s.refuseWriteFailed(w, r, "the reservation could not be released", err)
		return
	}
	if f.admin {
		s.adminAudit(r.Context(), id, verbDelete, resourceAssignments, ga.Namespace, ga.Name, assignmentRef(ga),
			reasonAdminDeleted, "Deleted by administrator "+id.User+" through the portal")
	} else {
		s.log.Info("assignment released", "user", id.User, "namespace", ga.Namespace, "name", ga.Name)
		s.userEvent(r.Context(), ga, reasonPortalReleased, "Released by "+id.User+" through the portal")
	}
	redirectDone(w, r, f.back, "released")
}

func (s *Server) handleRenew(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	ga := s.assignmentTarget(w, r, id, fresh, verbPatch, true)
	if ga == nil {
		return
	}
	s.renewAssignment(w, r, id, userFlow(ga), ga)
}

// formOutOfDate refuses a form that does not name the version of the
// reservation it was made for.
const formOutOfDate = "The form is out of date. Open the page again."

// renewal names a change of the duration in a refusal: a Renew (the new
// total duration an administrator sets) or an Extend (days added, the user's
// "Add days"): the title of the refusal, what cannot be done and why there
// is nothing to do for an active Lifetime.
type renewal struct{ title, verb, cannot, nothing string }

var (
	renewWords  = renewal{title: "Renewal refused", verb: "renew", cannot: "It cannot be renewed", nothing: "There is nothing to renew."}
	extendWords = renewal{title: "Days not added", verb: "extend", cannot: "You cannot add days", nothing: "There are no days to add."}
)

// checkChangeable answers, and returns false, when the duration of ga, read
// after the checks of the write, may not change as the form asks: the form
// names another object or spec (uid and generation), ga is being released or
// was refused, lost its team access, or the pool's access or the team's quota
// holds its renewal back.
func (s *Server) checkChangeable(w http.ResponseWriter, r *http.Request, id auth.Identity, f assignmentFlow, ga *v1alpha1.GPUReservation, words renewal) bool {
	uid, gen := r.PostFormValue(fieldUID), r.PostFormValue(fieldGeneration)
	if !uidPattern.MatchString(uid) || !generationPattern.MatchString(gen) {
		s.writeRefusedIn(w, r, id, f, http.StatusUnprocessableEntity, words.title, formOutOfDate)
		return false
	}
	// The object and the spec the page showed; the controller's status
	// writes change neither.
	if types.UID(uid) != ga.UID || gen != strconv.FormatInt(ga.Generation, 10) {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Changed since you looked", changedMessage)
		return false
	}
	switch {
	case !ga.DeletionTimestamp.IsZero():
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, words.title, "The reservation is being released.")
		return false
	case ga.Status.Phase == v1alpha1.PhaseFailed:
		// Refused or failed (a name conflict): it never got a GPU.
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, words.title, "This reservation never got a GPU. Release it and reserve again.")
		return false
	}
	// An assignment that lost its team access cannot be renewed: it ends at
	// its expiry (admission refuses too).
	if why := accessWithdrawn(ga, ""); why != "" {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, words.title,
			ga.Name+" lost its GPU access ("+why+"). "+words.cannot+"; it ends on its date.")
		return false
	}
	// Nor one the pool's access or the team's quota holds back (the
	// controller would defer it, and the page would say it was renewed).
	cat := s.catalog(r.Context())
	if holds := renewalHolds(ga, "", func(pool string) string { return poolTitle(cat, pool) }); len(holds) > 0 {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, words.title, strings.Join(holds, " "))
		return false
	}
	return true
}

// checkExtendable answers, and returns false, when the user may not make the
// duration of ga grow: an active Lifetime never expires (409), the service
// levels cannot be read now (503), or its duration is held
// (durationNotAllowedText, 409). It returns the namespace's level.
func (s *Server) checkExtendable(w http.ResponseWriter, r *http.Request, id auth.Identity, f assignmentFlow, ga *v1alpha1.GPUReservation, words renewal) (nsLevel, bool) {
	if reservation.LifetimeActive(ga) {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, words.title, "A Lifetime reservation never ends. "+words.nothing)
		return nsLevel{}, false
	}
	lv := s.levelOf(r.Context(), ga.Namespace)
	if lv.unreadable {
		s.refuseLevelsUnreadable(w, r)
		return lv, false
	}
	if msg := durationNotAllowedText(ga, lv.timed); msg != "" {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, words.title, poolTitles(s.catalog(r.Context())).of(msg))
		return lv, false
	}
	return lv, true
}

// renewAssignment sets the duration of ga, read after the checks of the
// write, as the form asks: on the object and the spec it names (uid and
// generation), within the namespace's maximum.
func (s *Server) renewAssignment(w http.ResponseWriter, r *http.Request, id auth.Identity, f assignmentFlow, ga *v1alpha1.GPUReservation) {
	if !s.checkChangeable(w, r, id, f, ga, renewWords) {
		return
	}
	// The user's kept renew route refuses what Extend refuses; the Admin
	// view's Renew may shorten above a lowered maximum (decision 20).
	if !f.admin {
		if _, ok := s.checkExtendable(w, r, id, f, ga, renewWords); !ok {
			return
		}
	}
	d, err := parseDuration(r.PostFormValue(fieldDuration))
	if err != nil {
		// Not a dead end: the form comes back with the typed value (F22).
		action := "/namespaces/" + ga.Namespace + "/assignments/" + ga.Name + "/renew"
		if f.admin {
			action = "/admin/assignments/" + ga.Namespace + "/" + ga.Name + "/renew"
		}
		tok, terr := s.csrf.Token(w, r, id)
		if terr != nil {
			s.log.Error("issuing a CSRF token failed", "error", terr)
			s.refuseInternal(w, r)
			return
		}
		data := pageData{User: id.User, Admin: f.admin, Active: f.active, AdminSection: f.section, CSRF: tok, Message: &messagePage{
			Title: "Renewal refused", Text: err.Error() + ".", Back: f.back, BackText: f.backText,
			Retry: &renewRetry{Action: action, UID: string(ga.UID), Generation: strconv.FormatInt(ga.Generation, 10), Value: r.PostFormValue(fieldDuration)},
		}}
		s.renderStatus(w, r, http.StatusUnprocessableEntity, "message", data)
		return
	}
	// An extension only (decision 20): a shortening passes even above a
	// maximum lowered since, as in gpureservation-policy rule (b).
	left, unsure := s.nodeLeft(r.Context(), ga)
	longer := ga.Spec.Duration == nil || d > ga.Spec.Duration.Duration
	if longer {
		lv := s.levelOf(r.Context(), ga.Namespace)
		if msg := overMaximum(lv.name, lv.timed, d); msg != "" {
			s.writeRefusedIn(w, r, id, f, http.StatusUnprocessableEntity, "Renewal refused", msg+".")
			return
		}
		if left {
			s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Renewal refused", nodeLeftText)
			return
		}
	}
	// A shortening ends the reservation earlier, now when d is under the
	// time run: the rule of 5 Dec 2026 asks first (a lengthening does not).
	if ga.Spec.Duration != nil && d < ga.Spec.Duration.Duration {
		anchor := reservation.DurationAnchor(ga) // the creation, or the first reservation (decision 85)
		ends := anchor.Add(d)
		until := anchor.Add(ga.Spec.Duration.Duration)
		if timeStored(ga) {
			until = ga.Status.ExpiresAt.Time // the stored time never moved it
		}
		effect := "Reservation " + ga.Namespace + "/" + ga.Name + " ends " + ends.UTC().Format(timeFormat) + " instead of " + until.UTC().Format(timeFormat) + "."
		switch {
		case !ends.After(s.now()):
			effect = "Reservation " + ga.Namespace + "/" + ga.Name + " has run longer than " + formatDuration(d) + ": it ends now."
		case timeStored(ga) && ends.After(until):
			effect = "Less time is stored: reservation " + ga.Namespace + "/" + ga.Name + " still ends " + until.UTC().Format(timeFormat) + "."
		case timeStored(ga) && ends.Equal(until):
			effect = "The stored time is withdrawn: reservation " + ga.Namespace + "/" + ga.Name + " still ends " + until.UTC().Format(timeFormat) + "."
		}
		undo := "It can be undone until the grace period after its end is over: set a longer duration."
		switch {
		case poolRemovedHold(ga) != "":
			undo = "It cannot be undone: the pool is being removed."
		case left || timeStored(ga):
			undo = "It cannot be undone while the GPU's node is not in the pool: no time can be added."
		}
		undo += " After its end its pods are stopped on the date the reservation then shows, at the latest when the grace period is over, and then its device is freed; neither can be undone."
		if !s.confirmChange(w, r, id, change{title: "Shorten reservation " + ga.Namespace + "/" + ga.Name + "?", verb: "Shorten",
			effects: []string{effect}, undo: undo, back: f.back}) {
			return
		}
	}
	if !s.patchDuration(w, r, id, f, ga, d, renewWords) {
		return
	}
	if f.admin {
		s.adminAudit(r.Context(), id, verbPatch, resourceAssignments, ga.Namespace, ga.Name, assignmentRef(ga),
			reasonAdminRenewed, "Duration set to "+formatDuration(d)+" by administrator "+id.User+" through the portal")
	} else {
		s.log.Info("assignment renewed", "user", id.User, "namespace", ga.Namespace, "name", ga.Name, "duration", d.String())
		s.userEvent(r.Context(), ga, reasonPortalRenewed, "Renewed by "+id.User+" through the portal: duration "+formatDuration(d))
	}
	redirectDone(w, r, f.back, doneOr(longer && unsure, "renewed"))
}

// patchDuration sets spec.duration of ga, read after the checks of the write,
// to d with the optimistic lock on the version read: a change between that
// read and the patch is refused (409), not overwritten. It answers, and
// returns false, when the patch fails.
func (s *Server) patchDuration(w http.ResponseWriter, r *http.Request, id auth.Identity, f assignmentFlow, ga *v1alpha1.GPUReservation, d time.Duration, words renewal) bool {
	before := ga.DeepCopy()
	ga.Spec.Duration = &metav1.Duration{Duration: d}
	err := s.kube.Patch(r.Context(), ga, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	switch {
	case err == nil:
		return true
	case apierrors.IsConflict(err):
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Changed since you looked", changedMessage)
	case apierrors.IsNotFound(err):
		s.refuseNotFound(w, r)
	default:
		if code, msg, ok := apiRefusal(err); ok {
			s.log.Info("duration change refused by the API", "change", words.verb, "user", id.User, "namespace", ga.Namespace, "name", ga.Name, "status", code)
			s.writeRefusedIn(w, r, id, f, code, words.title, msg)
			return false
		}
		s.log.Error("changing the duration of an assignment failed", "change", words.verb, "user", id.User, "namespace", ga.Namespace, "name", ga.Name, "error", err)
		s.refuseWriteFailed(w, r, "the reservation could not be "+words.verb+"ed", err)
	}
	return false
}

func (s *Server) handleExtend(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	ga := s.assignmentTarget(w, r, id, fresh, verbPatch, true)
	if ga == nil {
		return
	}
	s.extendAssignment(w, r, id, userFlow(ga), ga)
}

// reasonPortalExtended and reasonPortalLifetimeRequested record a user's
// extension and Lifetime request on the reservation's events.
const (
	reasonPortalExtended          = "PortalExtended"
	reasonPortalLifetimeRequested = "PortalLifetimeRequested"
)

func (s *Server) handleLifetime(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	ga := s.assignmentTarget(w, r, id, fresh, verbUpdate, true)
	if ga == nil {
		return
	}
	s.requestLifetime(w, r, id, userFlow(ga), ga)
}

// requestLifetime turns the Timed reservation ga, read after the checks of
// the write, into a Lifetime request: on the object and the version the form
// names (uid and resourceVersion), an update that writes spec.kind Lifetime
// and nothing else; spec.approval is an administrator's. Until approved it
// runs as Timed with its duration.
func (s *Server) requestLifetime(w http.ResponseWriter, r *http.Request, id auth.Identity, f assignmentFlow, ga *v1alpha1.GPUReservation) {
	// "Refused" is the administrator's answer to a request (F9 wording M95).
	const title = "Lifetime not requested"
	uid, gen := r.PostFormValue(fieldUID), r.PostFormValue(fieldGeneration)
	if !uidPattern.MatchString(uid) || !generationPattern.MatchString(gen) {
		s.writeRefusedIn(w, r, id, f, http.StatusUnprocessableEntity, title, formOutOfDate)
		return
	}
	// The object and the spec the page showed; the controller's status
	// writes change neither. The update's optimistic lock covers the read.
	if types.UID(uid) != ga.UID || gen != strconv.FormatInt(ga.Generation, 10) {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Changed since you looked", changedMessage)
		return
	}
	switch {
	case !ga.DeletionTimestamp.IsZero():
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, title, "The reservation is being released.")
		return
	case ga.Status.Phase == v1alpha1.PhaseFailed:
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, title, "This reservation never got a GPU. Release it and reserve again.")
		return
	case ga.Spec.Kind == v1alpha1.KindLifetime || ga.Spec.Approval != nil:
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, title, "A Lifetime is already requested for this reservation.")
		return
	}
	if why := accessWithdrawn(ga, ""); why != "" {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, title,
			"Reservation "+ga.Namespace+"/"+ga.Name+" lost its GPU access ("+why+"): it ends at its expiry.")
		return
	}
	if why := poolRemovedHold(ga); why != "" {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, title, "Reservation "+ga.Namespace+"/"+ga.Name+" cannot become a Lifetime: "+why+".")
		return
	}
	// A gone slice made Lifetime would count for ever (O8).
	if why := deviceGoneText(ga); why != "" {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, title, "Reservation "+ga.Namespace+"/"+ga.Name+" cannot become a Lifetime: "+why)
		return
	}
	// The update carries the version read: a change since is refused (409).
	ga.Spec.Kind = v1alpha1.KindLifetime
	if err := s.kube.Update(r.Context(), ga); err != nil {
		switch code, msg, ok := apiRefusal(err); {
		case apierrors.IsConflict(err):
			s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Changed since you looked", changedMessage)
		case apierrors.IsNotFound(err):
			s.refuseNotFound(w, r)
		case ok:
			s.log.Info("Lifetime request refused by the API", "user", id.User, "namespace", ga.Namespace, "name", ga.Name, "status", code)
			s.writeRefusedIn(w, r, id, f, code, title, msg)
		default:
			s.log.Error("requesting a Lifetime failed", "user", id.User, "namespace", ga.Namespace, "name", ga.Name, "error", err)
			s.refuseWriteFailed(w, r, "the Lifetime could not be requested", err)
		}
		return
	}
	s.log.Info("Lifetime requested", "user", id.User, "namespace", ga.Namespace, "name", ga.Name)
	s.userEvent(r.Context(), ga, reasonPortalLifetimeRequested, "Lifetime requested by "+id.User+" through the portal")
	redirectDone(w, r, f.back, "lifetime")
}

// daysPattern is a number of whole days typed in a form.
var daysPattern = regexp.MustCompile(`^[0-9]{1,4}$`)

// extendAssignment adds the form's whole days to the duration of ga, read
// after the checks of the write, on the object and the spec the form names,
// within the maximum of the namespace's level (reservation.Admit, the
// policy's words). An active Lifetime never expires, and one whose
// DurationAllowed is False keeps its end date: neither is extended.
func (s *Server) extendAssignment(w http.ResponseWriter, r *http.Request, id auth.Identity, f assignmentFlow, ga *v1alpha1.GPUReservation) {
	if !s.checkChangeable(w, r, id, f, ga, extendWords) {
		return
	}
	lv, ok := s.checkExtendable(w, r, id, f, ga, extendWords)
	if !ok {
		return
	}
	days, err := parseDays(strings.TrimSpace(r.PostFormValue(fieldDays)), 0)
	if err != nil {
		s.writeRefusedIn(w, r, id, f, http.StatusUnprocessableEntity, extendWords.title, err.Error()+".")
		return
	}
	if ga.Spec.Duration == nil {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, extendWords.title, "This reservation has no end date to move.")
		return
	}
	d := ga.Spec.Duration.Duration + time.Duration(days)*day
	// The level's maximum, in days (decision 42), then in the policy's
	// words as the last resort; not judged (no parameters read, the
	// namespace not read): admission decides.
	if lv.judged && lv.timed.Maximum > 0 && d > lv.timed.Maximum {
		left := int((lv.timed.Maximum - ga.Spec.Duration.Duration) / day)
		msg := fmt.Sprintf("You can add at most %d more %s (%s maximum in total).", left, dayWord(left), daysText(lv.timed.Maximum))
		if atMax := extendAtMax(ga.Spec.Duration.Duration, lv.timed.Maximum); atMax != "" {
			msg = atMax
		}
		s.writeRefusedIn(w, r, id, f, http.StatusUnprocessableEntity, extendWords.title, msg)
		return
	}
	if lv.judged {
		if err := (reservation.Settings{Timed: map[string]reservation.Timed{lv.name: lv.timed}}).Admit(lv.name, &d); err != nil {
			s.writeRefusedIn(w, r, id, f, http.StatusUnprocessableEntity, extendWords.title, err.Error()+".")
			return
		}
	}
	// An expired reservation must end after now, or the page would say it
	// was extended while it stays expired.
	if need := daysToReach(reservation.DurationAnchor(ga).Add(ga.Spec.Duration.Duration), s.now()); days < need {
		s.writeRefusedIn(w, r, id, f, http.StatusUnprocessableEntity, extendWords.title,
			fmt.Sprintf("Adding %d %s is not enough. Add at least %s.", days, dayWord(days), daysText(time.Duration(need)*day)))
		return
	}
	left, unsure := s.nodeLeft(r.Context(), ga)
	if left {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, extendWords.title, nodeLeftText)
		return
	}
	if !s.confirmCost(w, r, id, s.addedCost(r.Context(), f, ga, lv, days)) {
		return
	}
	if !s.patchDuration(w, r, id, f, ga, d, extendWords) {
		return
	}
	s.log.Info("assignment extended", "user", id.User, "namespace", ga.Namespace, "name", ga.Name, "days", days, "duration", d.String())
	s.userEvent(r.Context(), ga, reasonPortalExtended, fmt.Sprintf("Extended by %s through the portal: %d day(s), duration %s", id.User, days, formatDuration(d)))
	redirectDone(w, r, f.back, doneOr(unsure, "extended"))
}

// nodeLeftText refuses more time on a node that left its pool.
const nodeLeftText = "The GPU is on a node that is no longer in the pool, so no time can be added. The end date stays."

// nodeLeft tells whether the GPU of ga is on a node that is not in its managed
// pool any more; unsure when the pool's nodes or the GPU's are not known here,
// and the controller alone decides.
func (s *Server) nodeLeft(ctx context.Context, ga *v1alpha1.GPUReservation) (left, unsure bool) {
	if !slices.Contains(s.cfg.ManagedPools, ga.Spec.Pool) || ga.Status.Device == "" {
		return false, false
	}
	nodes, err := controller.PoolNodes(ctx, s.inventory.reader, ga.Spec.Pool)
	switch {
	case err != nil:
		s.log.Warn("the nodes of the pool are not known: more time is stored, and the controller decides", "pool", ga.Spec.Pool, "error", err)
		return false, true
	case nodes == nil:
		return false, false
	case len(nodes) == 0 || ga.Status.Node == "":
		return false, true
	}
	return !nodes[ga.Status.Node], false
}

// doneOr is the flash of more time: done, or that it is only stored.
func doneOr(unsure bool, done string) string {
	if unsure {
		return "time-stored"
	}
	return done
}

// messagePage is the data of a page that only says something.
type messagePage struct {
	Title, Text, Back string
	// BackText is the text of the link to Back ("Back to My reservations"
	// when empty).
	BackText string
	// Done tells that the page reports a success, not a refusal.
	Done bool
	// Code, when set, is shown as a block to copy.
	Code string
	// Retry, when set, shows the renew form again under the message.
	Retry *renewRetry
}

// renewRetry is the renew form shown again after a refused duration: the
// route, the version the first form was made from, and the typed value.
type renewRetry struct {
	Action, UID, Generation, Value string
}

// lifetimeZeroText is the Lifetime hint of a pool where the team's lifetime
// limit is 0 (decision 42): the request stays allowed and waits;
// lifetimeFullText the hint of a limit without room (round 5). Neither
// names the Approvals page, which a user never sees.
const (
	lifetimeZeroText = "Your team has no Lifetime room in this pool yet. An administrator can add it."
	lifetimeFullText = "Your team's Lifetime limit here is full. Once approved, it waits for room."
)

// delayText is a stop delay in words, "" for none (the controller then
// stops the pods at once): whole days, hours or minutes, else as typed.
func delayText(d time.Duration) string {
	switch {
	case d <= 0:
		return ""
	case d%day == 0:
		return daysText(d)
	case d%time.Hour == 0:
		return plural(int(d/time.Hour), "hour")
	case d < time.Hour && d%time.Minute == 0:
		return plural(int(d/time.Minute), "minute")
	}
	return formatDuration(d)
}

// selectSize marks the size want names when the team may take it, else the
// smallest with a free device that it may take, else the smallest it may take.
func (p *assignPage) selectSize(want func(SizeOption) bool) {
	if i := slices.IndexFunc(p.Sizes, func(o SizeOption) bool { return o.takeable() && want(o) }); i >= 0 {
		p.Sizes[i].Selected = true
		return
	}
	for _, needFree := range []bool{true, false} {
		if i := slices.IndexFunc(p.Sizes, func(o SizeOption) bool { return o.takeable() && (!needFree || o.Free > 0) }); i >= 0 {
			p.Sizes[i].Selected = true
			return
		}
	}
}

// offlineWords is the row of a pool that publishes no device (F15 d): greyed,
// never offered and then refused.
const offlineWords = "offline"

// oneList fills the form's one list (F9 PR 3, F15 d, Q4 answer A): every
// size of every open sliced pool and every card count of every open
// whole-card pool, smallest first, then the greyed rows of the pools that
// cannot be chosen now (no card online, cards that differ, closed to the
// team). The sizes are those the pool publishes (poolSizes, Rule 2). It runs
// the pool-dependent part (poolTail) once per open pool, so every pool's
// access, quota and cap apply as when the pool is chosen alone, and its notes
// (lifetime, maintenance, waiting list, limit) are said per pool. The row a
// pick, or a pool and size or card count, names is selected.
func (p *assignPage) oneList(in assignInput, standings []poolStanding, views map[string]PoolView, cat *pools.Catalog) {
	rows, greyed := []SizeOption{}, []SizeOption{}
	var lifetimes, maintenance, joins, unpublished []string
	for i := range standings {
		st := &standings[i]
		gpu, named := gpuWords(cat, st.Access.Pool, st.Title, "")
		row := func(words ...string) string { return dashed(append(append([]string{gpu}, words...), named)...) }
		// A greyed row names the pool by its title: no size follows it.
		grey := func(words string) string { return dashed(st.Title, words) }
		if !st.open() {
			greyed = append(greyed, SizeOption{Label: grey(reasonWord(st.Reason)), Offline: true, PoolTitle: st.Title, pool: st.Access.Pool})
			if st.Message != "" {
				p.ClosedNotes = append(p.ClosedNotes, st.Title+": "+st.Message)
			}
			continue
		}
		pv := views[st.Access.Pool]
		sub := *p
		sub.Pool, sub.PoolTitle, sub.standing = st.Access.Pool, st.Title, st
		sub.Ready, sub.Error, sub.Sizes, sub.Cards, sub.Joins, sub.MaintenanceNote = true, "", []SizeOption{}, nil, nil, ""
		sub.poolTail(in, pv)
		offline := SizeOption{Label: grey(offlineWords), Offline: true, PoolTitle: st.Title, pool: st.Access.Pool}
		switch {
		case sub.WholeCard && len(sub.Cards) == 0:
			if pv.cardMemory == nil && pv.perNode > 0 {
				offline.Label = grey("cards differ in memory")
			}
			greyed = append(greyed, offline)
			continue
		case !sub.WholeCard && (len(sub.Sizes) == 0 || len(pv.Cards) == 0):
			// No card online now, even if its GPUPool still lists the sizes
			// it published: nothing to offer (F15 d).
			greyed = append(greyed, offline)
			continue
		}
		prefix := st.Title + ": "
		if strings.HasPrefix(sub.LifetimeNote, "Lifetime: ") {
			lifetimes = append(lifetimes, st.Title+" "+sub.LifetimeNote) // "<pool> Lifetime: 0 of 80 GB"
		} else {
			lifetimes = append(lifetimes, prefix+sub.LifetimeNote)
		}
		if sub.MaintenanceNote != "" {
			maintenance = append(maintenance, prefix+sub.MaintenanceNote)
		}
		// The team's limit in the pool, what each number is (F9 wording R21).
		chip := "Your team in " + st.Title + ": no limit"
		if left, ok := st.remaining(); ok {
			chip = "Your team in " + st.Title + ": " + gb(left) + " left of " + gb(*st.Access.Limit)
		}
		p.TeamChips = append(p.TeamChips, chip)
		if sub.refused {
			// Every row of the pool is over the limit: its rows are greyed and
			// the refusal says why and what to do (decision 42).
			p.ClosedNotes = append(p.ClosedNotes, sub.Error)
		}
		if sub.WholeCard {
			free := fmt.Sprintf("%d free on one node", sub.FreeTogether)
			for _, c := range sub.Cards {
				words := free
				switch {
				case c.Over != "":
					words = c.Over
				case c.Count > sub.FreeTogether:
					words += fmt.Sprintf(" - %d waiting", sub.CardsWaiting)
				}
				o := SizeOption{
					Label: row(cardsWords(c.Count), words), Pick: fmt.Sprintf("%s/cards:%d", st.Access.Pool, c.Count),
					PoolTitle: st.Title, Over: c.Over, refusal: c.refusal, refusalNoSize: c.refusalNoSize,
					quantity: c.memory, pool: st.Access.Pool, cards: c.Count, Known: true,
				}
				if c.Count <= sub.FreeTogether {
					o.Free, o.FreeNow = 1, 1
				}
				rows = append(rows, o)
			}
			joins = append(joins, "More cards than are free wait in line.")
			continue
		}
		if !sub.SizesPublished {
			unpublished = append(unpublished, st.Title)
		}
		joins = append(joins, sub.Joins...)
		for _, o := range sub.Sizes {
			size := gbOf(o.Memory) + " slice"
			if o.WholeCard {
				size = cardsWords(1)
			}
			free := ""
			switch {
			case o.Over != "":
				free = o.Over
			case o.fullWords != "":
				free = o.fullWords
			case o.Known:
				free = fmt.Sprintf("%d of %d free", o.FreeNow, o.Total)
				if o.Until != "" {
					free += ", " + o.Until
				}
			}
			o.Selected, o.Pick, o.PoolTitle, o.pool = false, st.Access.Pool+"/"+o.Memory, st.Title, st.Access.Pool
			o.Label = row(size, free)
			rows = append(rows, o)
		}
	}
	// Smallest first, a pool's own order kept within a size; the greyed rows last.
	slices.SortStableFunc(rows, func(a, b SizeOption) int { return a.quantity.Cmp(b.quantity) })
	p.Sizes, p.SizesPublished = append(rows, greyed...), len(unpublished) == 0
	if len(unpublished) > 0 {
		p.UnpublishedNote = "Sizes of " + strings.Join(unpublished, ", ") + " are not known yet. They are checked when you reserve."
	}
	// Each wait said once, then whether the time runs meanwhile (Q3).
	slices.Sort(joins)
	joins = slices.Compact(joins)
	if len(joins) > 0 && p.WaitTime != "" {
		joins = append(joins, p.WaitTime)
	}
	p.LifetimeLines = lifetimes
	p.LifetimeNote, p.MaintenanceNote, p.Joins = strings.Join(lifetimes, " "), strings.Join(maintenance, " "), joins
	if !slices.ContainsFunc(p.Sizes, SizeOption.takeable) {
		return // nothing to choose: the greyed rows and the notes say why
	}
	p.Ready = true
	// The row named (a pick, or a pool with a size or a card count), else a
	// row of the pool named with a free device, else one of that pool, else
	// the default (selectSize).
	inPool := func(o SizeOption) bool { return in.pool != "" && o.pool == in.pool }
	for _, want := range []func(SizeOption) bool{
		func(o SizeOption) bool {
			switch {
			case in.pick != "":
				return o.Pick == in.pick
			case in.cards != "":
				return inPool(o) && strconv.Itoa(o.cards) == in.cards
			case in.size != "":
				return inPool(o) && o.cards == 0 && o.offers(in.size)
			}
			return false
		},
		func(o SizeOption) bool { return inPool(o) && o.Free > 0 },
		inPool,
	} {
		if slices.ContainsFunc(p.Sizes, func(o SizeOption) bool { return o.takeable() && want(o) }) {
			p.selectSize(want)
			return
		}
	}
	p.selectSize(func(SizeOption) bool { return false })
}

// refusal is quotaRefusal for the page's standing. The form still refuses; when
// the request is over only because of reservations flagged DevicePublished
// False (decision 71) it says so, and that deleting them frees the quota.
func (p *assignPage) refusal(d quota.Decision, req quota.Request, withSize bool) string {
	s := quotaRefusal(d, req, p.PoolTitle, withSize)
	if _, flagged := quota.UnpublishedWait(d, req, p.standing.limits(), p.standing.Held); flagged {
		// Their node gone, a re-cut or a card fault: "slice offline" fits all three.
		s += " Some of it is held by reservations whose slice is offline. Delete them to free it."
	}
	return s
}
