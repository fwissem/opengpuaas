package portal

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/poolguard"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The page of one managed pool (GET /admin/pools/{pool}): what its objects say,
// read at each load. Whoever comes later, another administrator or on another
// day, goes on from here. The running portal need not know the pool.

const (
	// poolVerdictWait is how long the operator may take for its first look.
	poolVerdictWait = 2 * time.Minute
	// maxPoolBlockers bounds the reservations listed that hold a pool.
	maxPoolBlockers = 50
	// maxNodesInLine is how many nodes a line names; a list has them all.
	maxNodesInLine = 10
)

// poolObjects is what was read of one managed pool.
type poolObjects struct {
	name string
	// class says which cards the pool has, settings who may use it; nil: there
	// are none, unless they could not be read.
	class    *v1alpha1.GPUPoolClass
	settings *v1alpha1.GPUPool
	teams    []v1alpha1.GPUTeam
	levels   teams.Levels
	unit     siteUnit
	// used are the technical names that are never given again. Read only when
	// there is no class.
	used pools.UsedPoolNames
	// What could not be read. settingsUnread is about the settings, the teams
	// and the levels, of which only a pool with one asks (needsLevels).
	classUnread, settingsUnread, usedUnread bool
}

// needsLevels tells whether the service levels say anything about the pool.
func needsLevels(settings *v1alpha1.GPUPool) bool {
	return settings != nil && settings.Spec.Level != ""
}

// poolStage is where a managed pool is in its life.
type poolStage int

const (
	// poolIsUnknown: there is no managed pool of the name, and there was none.
	poolIsUnknown poolStage = iota
	// poolIsUnread: that cannot be told now.
	poolIsUnread
	// poolWaits for a verdict, for its preparation, or for an administrator.
	poolWaits
	// poolIsAccepted, and whether it is open cannot be told.
	poolIsAccepted
	poolIsClosed
	poolIsOpen
	// poolGoes: its deletion was asked.
	poolGoes
	poolIsGone
)

// poolStateView is the state of a managed pool in words.
type poolStateView struct {
	Stage      poolStage
	Word, Text string
	// Warning is what the operator says of a pool that it accepts all the same.
	Warning string
	// Missing are the reasons why a pool with settings is closed
	// (pools.WhyClosed).
	Missing []string
}

// poolReasonWords are the operator's reasons for not accepting a pool. Its own
// sentence follows, which says what to do.
var poolReasonWords = map[string]string{
	pools.ReasonPoolPreparing:            "Being prepared",
	pools.ReasonPoolCardsBeingPublished:  "Being prepared",
	pools.ReasonPoolWaitingForInstall:    "Being prepared",
	pools.ReasonPoolBeingRemoved:         "Being removed",
	pools.ReasonPoolAccepted:             "Not accepted", // never given with a refusal
	pools.ReasonPoolUnprotectedWrite:     "Not accepted",
	pools.ReasonPoolModelChanged:         "Not accepted",
	pools.ReasonPoolNameTaken:            "Not accepted",
	pools.ReasonPoolNameUsedBefore:       "Not accepted",
	pools.ReasonPoolNamesExhausted:       "Not accepted",
	pools.ReasonPoolNamesLost:            "Not accepted",
	pools.ReasonPoolTooMany:              "Not accepted",
	pools.ReasonPoolNodesNotSaid:         "Not accepted",
	pools.ReasonPoolNodeTaken:            "Not accepted",
	pools.ReasonPoolCardsInHandMade:      "Not accepted",
	pools.ReasonPoolInstallUntrusted:     "Not accepted",
	pools.ReasonPoolModelNotPublished:    "Not accepted",
	pools.ReasonPoolModelFromTwoDrivers:  "Not accepted",
	pools.ReasonPoolModelNotSelectable:   "Not accepted",
	pools.ReasonPoolDriverChanged:        "Not accepted",
	pools.ReasonUnprotectedDeviceClasses: "Not accepted",
	"DeviceClassChanged":                 "Not accepted", // the operator's own
}

// poolStateOf is the state of the pool of o at now. It judges nothing: the
// operator says whether the cards are accepted, and WhyClosed, with which the
// controller decides, whether the pool is open.
func poolStateOf(o poolObjects, now time.Time) poolStateView {
	c := o.class
	if o.classUnread {
		return poolUnreadState
	}
	if c == nil {
		return poolWithoutClass(o)
	}
	verdict := meta.FindStatusCondition(c.Status.Conditions, poolguard.ConditionAccepted)
	switch {
	case !c.DeletionTimestamp.IsZero() && verdict != nil && verdict.Reason == pools.ReasonPoolBeingRemoved:
		return poolStateView{Stage: poolGoes, Word: poolReasonWords[verdict.Reason], Text: verdict.Message}
	case !c.DeletionTimestamp.IsZero():
		return poolStateView{Stage: poolGoes, Word: "Deletion asked", Text: "A new request can still join the waiting list for a moment. It gets no GPU."}
	case verdict == nil || verdict.ObservedGeneration != c.Generation || c.Status.ObservedGeneration != c.Generation:
		st := poolStateView{Stage: poolWaits, Word: "Being checked"}
		if now.Sub(poolWrittenAt(c)) > poolVerdictWait {
			st.Text = "OpenGPUaaS has not looked at this pool yet. Check that its operator runs."
		}
		return st
	case !pools.PoolOpen(c):
		return poolStateView{Stage: poolWaits, Word: cmp.Or(poolReasonWords[verdict.Reason], "Not known"), Text: verdict.Message}
	}
	st := acceptedPoolState(o, now)
	if verdict.Reason != pools.ReasonPoolAccepted {
		st.Warning = verdict.Message
	}
	return st
}

var poolUnreadState = poolStateView{Stage: poolIsUnread, Word: "Not known now", Text: "The state cannot be read now."}

// poolWithoutClass: a name that a managed pool had is never free again, so it
// tells that the pool was removed. A list that is not whole proves only what is
// in it. The operator writes the list also when it is empty.
func poolWithoutClass(o poolObjects) poolStateView {
	switch {
	case slices.Contains(pools.ManagedNames(o.used.Used), o.name):
		return poolStateView{Stage: poolIsGone, Word: "Removed", Text: "Prices, bills and history stay. The technical name is retired."}
	case o.usedUnread || o.used.Garbled || !o.used.Found:
		return poolUnreadState
	}
	return poolStateView{}
}

// acceptedPoolState is the state of a pool whose cards are accepted.
func acceptedPoolState(o poolObjects, now time.Time) poolStateView {
	closed := poolStateView{Stage: poolIsClosed, Word: "Ready and closed", Text: "Nobody can reserve until you open it."}
	switch {
	case o.settingsUnread:
		return poolStateView{Stage: poolIsAccepted, Word: "Accepted", Text: "Whether it is open cannot be read now. Load this page again."}
	case o.settings == nil:
		return closed
	}
	reasons, price := pools.PoolClosed(o.settings, o.teams, pools.ClassState{Ready: true}, o.levels, now)
	switch {
	case len(reasons) == 0:
		return poolStateView{Stage: poolIsOpen, Word: "Open"}
	case !slices.Contains(reasons, v1alpha1.ReasonPoolDisabled):
		closed.Word, closed.Text = "Switched on, not open yet", pools.ClosedText(reasons, price)
	}
	closed.Missing = reasons
	return closed
}

// poolWrittenAt is when the class was made, or changed last by anybody but the
// operator's word on it.
func poolWrittenAt(c *v1alpha1.GPUPoolClass) time.Time {
	at := c.CreationTimestamp.Time
	for _, f := range c.ManagedFields {
		if f.Subresource == "" && f.Time != nil && f.Time.After(at) {
			at = f.Time.Time
		}
	}
	return at
}

// poolHold is how a reservation holds its pool.
type poolHold int

const (
	holdEndless poolHold = iota
	holdRunning
	holdWaiting
	holdReleasing
)

// poolBlocker is a reservation that a pool being removed waits for: what it
// does now, and what ends it.
type poolBlocker struct {
	Namespace, Name, Now, Do string

	kind poolHold
	end  time.Time
}

// poolBlockers are the reservations that hold the pool, those without an end
// first, and how many more there are. They are the ones that the operator
// counts (pools.CountRemoval), without the claims, which the portal does not
// see: a reservation that failed holds nothing.
func poolBlockers(all []v1alpha1.GPUReservation, pool string) (rows []poolBlocker, more int) {
	for i := range all {
		ga := &all[i]
		if ga.Spec.Pool != pool {
			continue
		}
		b := poolBlocker{Namespace: ga.Namespace, Name: ga.Name, kind: holdWaiting, Now: "waiting", Do: "its user or you withdraw it"}
		switch phase := ga.Status.Phase; {
		case ga.DeletionTimestamp != nil || phase == v1alpha1.PhaseReleasing:
			b.kind, b.Now, b.Do = holdReleasing, "being released", "wait"
		case phase == v1alpha1.PhaseReserved || phase == v1alpha1.PhaseExpired:
			b.kind, b.Now, b.Do = holdEndless, "running, no end date", "its user or you release it"
			if end, endless := reservation.End(ga); !endless {
				b.kind, b.end, b.Now, b.Do = holdRunning, end, "running, ends "+end.UTC().Format(timeFormat), "wait, or release it"
			}
		case phase == v1alpha1.PhaseFailed:
			continue
		}
		rows = append(rows, b)
	}
	slices.SortFunc(rows, func(a, b poolBlocker) int {
		return cmp.Or(cmp.Compare(a.kind, b.kind), a.end.Compare(b.end), strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
	})
	if len(rows) > maxPoolBlockers {
		return rows[:maxPoolBlockers], len(rows) - maxPoolBlockers
	}
	return rows, 0
}

// poolStep is a step to an open pool: whether it is done, in words, and where to
// do it.
type poolStep struct{ What, Now, Href, Link string }

// poolPage is the data of the page of one managed pool.
type poolPage struct {
	Name, Title, Model string
	State              poolStateView
	ReadAt             time.Time
	// Wanted are the nodes asked for, in words, InForce those accepted when
	// they are others. WantedNodes and InForceNodes are all of them when the
	// words leave some out.
	Wanted, InForce           string
	WantedNodes, InForceNodes []string
	YAML                      string
	// Steps to an open pool; StepsWhy says why they have no links yet, StepsEnd
	// what comes when one is left, or none.
	Steps              []poolStep
	StepsWhy, StepsEnd string
	// Blockers hold a pool that is closed or goes.
	Blockers       []poolBlocker
	MoreBlockers   int
	BlockersUnread bool
	// RightsWhy says why the administrator is not offered the nodes and the
	// deletion. Close does not depend on it.
	RightsWhy string
	// Nodes is the form to change the nodes; nil: it is not offered.
	Nodes *poolNodesForm
	// MayDelete: the deletion is offered. Close closes the pool; nil: it is
	// closed, or its settings have no form here.
	MayDelete bool
	Close     *poolCloseForm
	// Problem says why a change that was sent was not made.
	Problem string
}

// poolAnswer is what the page of a pool answers a change that was not made with:
// why, and the form as it was sent.
type poolAnswer struct {
	code    int
	problem string
	form    url.Values
	// held: the pool was to be deleted, and reservations hold it.
	held bool
}

func (s *Server) handleAdminPoolPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	name := r.PathValue("pool")
	if len(validation.IsDNS1123Subdomain(name)) > 0 {
		s.refuseNotFound(w, r)
		return
	}
	s.renderPool(w, r, id, name, poolAnswer{code: http.StatusOK})
}

// renderPool is the page of the pool name, as it is now.
func (s *Server) renderPool(w http.ResponseWriter, r *http.Request, id auth.Identity, name string, answer poolAnswer) {
	ctx, now := r.Context(), s.now()
	o := s.readPool(ctx, name)
	page := &poolPage{Name: name, State: poolStateOf(o, now), ReadAt: now}
	if page.Problem = answer.problem; page.Problem != "" && !strings.Contains(page.Problem, "Nothing was ") {
		page.Problem += " Nothing was changed."
	}
	if page.State.Stage == poolIsUnknown {
		s.adminRefuse(w, r, id, routeAdminPools, "Back to Pools and cards", http.StatusNotFound, "No such pool", "There is no managed pool of this name.")
		return
	}
	page.Model, page.Title = s.poolNames(ctx, o)
	// Before the form of the nodes, whose look at the cluster can use up the time.
	switchedOff := o.settings != nil && !o.settingsUnread && !o.settings.Spec.SwitchedOn(true)
	if page.State.Stage == poolGoes || o.class != nil && (switchedOff || answer.held) {
		var all v1alpha1.GPUReservationList
		if err := s.kube.List(ctx, &all); err != nil {
			s.log.Error("listing the reservations failed", "error", err)
			page.BlockersUnread = true
		}
		page.Blockers, page.MoreBlockers = poolBlockers(all.Items, name)
	}
	if o.class != nil {
		s.fillPoolClass(page, o.class)
		page.RightsWhy = s.poolRightsWhy(ctx, id, "list")
		if page.State.Stage != poolGoes {
			s.fillPoolActions(page, r, id, o, answer)
			s.fillPoolSteps(page, o)
		}
	}
	if answer.held {
		page.Problem = "Pool " + page.Title + " cannot be deleted yet. Nothing was changed."
		if page.Close != nil {
			page.Problem += " Close the pool first: nothing new comes in. Closing does not end what stands below."
		}
	}
	pd, ok := s.adminPage(w, r, id, "pools")
	if !ok {
		return
	}
	pd.AdminPool = page
	s.renderStatus(w, r, answer.code, "admin_pool", pd)
}

// readPool reads the objects of the managed pool name with the portal's own
// account, from the API server. What cannot be read is logged, and marked.
func (s *Server) readPool(ctx context.Context, name string) poolObjects {
	o := poolObjects{name: name}
	s.readPoolClass(ctx, &o)
	unread := func(what string, err error) bool { return s.poolUnread(name, what, err) }
	var settings v1alpha1.GPUPool
	switch err := s.kube.Get(ctx, client.ObjectKey{Name: name}, &settings); {
	case err == nil:
		o.settings = &settings
	case !notThere(err, v1alpha1.GroupVersion.WithResource("gpupools").GroupResource(), name):
		o.settingsUnread = unread("GPUPool", err)
	}
	var err error
	if o.teams, err = s.gpuTeams(ctx); err != nil {
		o.settingsUnread = unread("the teams", err)
	}
	params, err := s.readParams(ctx)
	o.unit = siteUnitOf(params, err)
	if err == nil {
		o.levels, err = teams.ParseLevels(params[teams.ParamLevels])
	}
	if err != nil && needsLevels(o.settings) {
		o.settingsUnread = unread("the service levels", err)
	}
	return o
}

// readPoolClass fills o.class and, when there is none, what tells whether there
// was one.
func (s *Server) readPoolClass(ctx context.Context, o *poolObjects) {
	var class v1alpha1.GPUPoolClass
	switch err := s.kube.Get(ctx, client.ObjectKey{Name: o.name}, &class); {
	case err == nil && class.UID != "":
		o.class = &class
	case err == nil:
		o.classUnread = s.poolUnread(o.name, "GPUPoolClass", errNotComplete)
	case !poolGone(err, o.name):
		o.classUnread = s.poolUnread(o.name, "GPUPoolClass", err)
	default:
		if o.used, err = s.usedPoolNames(ctx); err != nil {
			o.usedUnread = s.poolUnread(o.name, "the used names", err)
		}
	}
}

// poolUnread logs that an object of the pool could not be read, and is true.
func (s *Server) poolUnread(pool, what string, err error) bool {
	s.log.Warn("reading an object of a managed pool failed", "pool", pool, "object", what, "error", err)
	return true
}

// usedPoolNames reads the technical names used so far. Without the policy and
// its binding, which the operator keeps, nothing tells which ones those are.
func (s *Server) usedPoolNames(ctx context.Context) (pools.UsedPoolNames, error) {
	policy, err := poolGuard(ctx, s.kube, "ValidatingAdmissionPolicy", "validatingadmissionpolicies")
	if err != nil {
		return pools.UsedPoolNames{}, err
	}
	binding, err := poolGuard(ctx, s.kube, "ValidatingAdmissionPolicyBinding", "validatingadmissionpolicybindings")
	if err != nil {
		return pools.UsedPoolNames{}, err
	}
	used := pools.ReadUsedPoolNames(policy, binding)
	if policy == nil || binding == nil {
		return used, errNotComplete
	}
	return used, nil
}

// poolNames are the card model of the pool and its name for people, the same as
// on Pools and cards when the running portal shows it there.
func (s *Server) poolNames(ctx context.Context, o poolObjects) (model, title string) {
	if o.class != nil {
		model = o.class.Spec.Model
	}
	for _, u := range o.used.Used {
		if model == "" && u.Name == o.name && u.UID != "" {
			model = u.Model
		}
	}
	display := ""
	if o.settings != nil {
		display = o.settings.Spec.DisplayName
	}
	title = pools.Title(display, o.name, model, nil)
	if display == "" && s.managed(o.name) {
		if v, err := s.inventory.View(ctx, false); err == nil {
			for _, pv := range v.Pools {
				if pv.Name == o.name && pv.Problem == "" {
					title = pv.ReadableName
				}
			}
		}
	}
	return model, readableName(title)
}

// fillPoolClass fills what the class says: the nodes, and the file for Git.
func (s *Server) fillPoolClass(page *poolPage, c *v1alpha1.GPUPoolClass) {
	page.Wanted, page.WantedNodes = nodesInWords(nodesOf(c))
	switch a := c.Status.Accepted; {
	case a == nil || !a.AllNodes && len(a.Nodes) == 0:
		page.InForce = "none"
	case !pools.SameNodes(*a, nodesOf(c)):
		page.InForce, page.InForceNodes = nodesInWords(*a)
	}
	text, err := pools.PoolClassYAML(c)
	if err != nil {
		s.log.Error("writing the file of a managed pool failed", "pool", c.Name, "error", err)
		return
	}
	page.YAML = text
}

// everyNode is the choice of all nodes in words.
const everyNode = "every node with this card, also nodes added later"

// nodesInWords is a choice of nodes in a line; a long one ends with a number,
// and all has every name.
func nodesInWords(on v1alpha1.PoolClassNodes) (line string, all []string) {
	if on.AllNodes {
		return everyNode, nil
	}
	if len(on.Nodes) > maxNodesInLine {
		all = on.Nodes
	}
	return listInWords(on.Nodes, maxNodesInLine), all
}

// listInWords names at most limit of names.
func listInWords(names []string, limit int) string {
	if len(names) <= limit {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:limit], ", ") + " and " + strconv.Itoa(len(names)-limit) + " more"
}

// fillPoolSteps fills the steps to an open pool. Until the running portal has the
// pool and its settings, the pages that they lead to do not know it.
func (s *Server) fillPoolSteps(page *poolPage, o poolObjects) {
	if o.settingsUnread {
		page.StepsWhy = "Its settings cannot be read now. Load this page again."
		return
	}
	missing := []string{v1alpha1.ReasonNoPriceInForce, v1alpha1.PoolReasonNobodyHasAccess, v1alpha1.ReasonPoolDisabled}
	if o.settings != nil {
		missing, _ = pools.PoolClosed(o.settings, o.teams, pools.ClassState{Ready: true}, o.levels, s.now())
	}
	settings, teamPages := routeAdminPools+"#pool-"+o.name, routeAdminTeamsNamespaces+"#teams"
	if !s.managed(o.name) || o.settings == nil {
		settings, teamPages = "", ""
		page.StepsWhy = "The portal does not have the forms of this pool yet. Load this page again in a moment."
	}
	word := func(reason, no, yes string) string {
		if slices.Contains(missing, reason) {
			return no
		}
		return yes
	}
	price := poolStep{"Price", word(v1alpha1.ReasonNoPriceInForce, "Needed; 0 = free. No price is in force yet.", "A price is in force."), settings, "Set a price"}
	if slices.Contains(missing, v1alpha1.ReasonCurrencyUnread) {
		price = poolStep{What: price.What, Now: "The currency of its price is not known yet."}
	}
	page.Steps = []poolStep{
		price,
		{"Access", word(v1alpha1.PoolReasonNobodyHasAccess, "Needed. No team can use it yet.", "A team can use it.") + " A team can have a limit of its own.", teamPages, "Teams"},
		{"Name, quota, level", "Optional.", settings, "Settings"},
		{"Opening", word(v1alpha1.ReasonPoolDisabled, "Closed until you open it.", "Switched on."), settings, "Settings"},
	}
	switch {
	case page.State.Stage == poolIsOpen:
	case len(missing) > 0 && !slices.Contains(missing, v1alpha1.ReasonPoolDisabled):
		page.StepsEnd = "It is switched on: it opens by itself when nothing is missing any more."
	case len(missing) > 0:
		page.StepsEnd = "You can stop here and go on another day: nobody can reserve until the pool is open."
	default:
		page.StepsEnd = "Nothing else is missing: it opens by itself when OpenGPUaaS accepts it."
	}
}
