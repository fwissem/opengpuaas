package portal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The team's standing in the pools, for My namespaces and Assign. One place
// computes it: pools.Catalog.TeamPools over teams.Lookup of the GPUTeams for the
// access and the limits, quota.Usage over the reservations of the inventory's
// cached snapshot that hold memory (quota.HeldByStatus), filtered to the
// namespaces of the team. The portal has no right on claims, so the figures
// can trail the controller's by one status write; the controller decides.

// poolStanding is a team's standing in one listed pool.
type poolStanding struct {
	Access pools.Access
	Title  string
	// PoolLevel is the level that opens the pool; "" for none.
	PoolLevel string
	// Reason and Message say why the team cannot take a new reservation in
	// the pool now (team or pool switched off, the team's access, the
	// namespace's level); Reason is empty when it can.
	Reason, Message string
	// Held are the team's holdings in the pool, Used their sum, Over
	// whether they pass the limit, By the figures per namespace.
	Held []quota.Holding
	Used resource.Quantity
	Over bool
	By   []quota.NamespaceUse
	// waiting are the team's reservations on the pool's waiting lists, which
	// hold nothing yet (Assign bounds a join with them).
	waiting []waiter
}

// open tells that the team may take a new reservation in the pool.
func (p poolStanding) open() bool { return p.Reason == "" }

func (p poolStanding) limits() quota.Limits {
	return quota.Limits{Team: p.Access.Limit, Caps: p.Access.Caps}
}

// remaining is what is left of the team's limit, zero when it is passed;
// ok is false without a limit.
func (p poolStanding) remaining() (left resource.Quantity, ok bool) {
	if p.Access.Limit == nil {
		return left, false
	}
	left = p.Access.Limit.DeepCopy()
	left.Sub(p.Used)
	if left.Sign() < 0 {
		left = resource.Quantity{}
	}
	return left, true
}

// standings returns the standing of the team in every listed pool, in list
// order, for a namespace of level rank (rankOf). nss are the namespaces of the
// team.
func (v *InventoryView) standings(team string, pol teams.Policy, nss []string, rank int) []poolStanding {
	member := make(map[string]bool, len(nss))
	for _, ns := range nss {
		member[ns] = true
	}
	var out []poolStanding
	for _, a := range v.catalog.TeamPools(pol, rank) {
		pool, _ := v.catalog.Pool(a.Pool)
		p := poolStanding{Access: a, Title: readableName(pool.Title), PoolLevel: pool.Level}
		for _, h := range v.quotaHeld[a.Pool] {
			if member[h.Namespace] {
				p.Held = append(p.Held, h)
			}
		}
		for _, w := range v.waiters[a.Pool] {
			if member[w.holding.Namespace] {
				p.waiting = append(p.waiting, w)
			}
		}
		p.Used, p.Over, p.By = quota.Usage(p.limits(), p.Held)
		// The sentences are the page's own, in the user's words: the GPU
		// type by its display name, who to ask and what to change.
		gpuType := cmp.Or(p.Title, a.Pool)
		switch {
		case !pol.Enabled:
			p.Reason, p.Message = v1alpha1.ReasonTeamDisabled, fmt.Sprintf(v1alpha1.TeamDisabledMessage, team)
		case !pool.Enabled:
			p.Reason, p.Message = v1alpha1.ReasonPoolDisabled, "GPU type "+gpuType+" is switched off by an administrator"
		case a.Why == v1alpha1.UsageAccessSwitchedOff:
			p.Reason, p.Message = v1alpha1.ReasonSwitchedOff, "GPU type "+gpuType+" is switched off for team "+team+": ask your portal administrator to switch it on"
		case a.Why == v1alpha1.UsageAccessNoLevel:
			p.Reason, p.Message = v1alpha1.ReasonNoLevel, "this namespace has no access level yet: ask your portal administrator to set it"
		case a.Why == v1alpha1.UsageAccessBelowLevel:
			p.Reason = v1alpha1.ReasonBelowLevel
			p.Message = "GPU type " + gpuType + " needs access level " + pool.Level + " or higher, which this namespace does not have: ask your portal administrator to raise it"
		case !a.Open:
			p.Reason = v1alpha1.ReasonNotGranted
			p.Message = "Team " + team + " has no access to GPU type " + gpuType + ": ask your portal administrator to give the team access, or to make it a default type"
		case v.poolMismatch(a.Pool) != "":
			// The controller holds new placements on it (decision 26).
			p.Reason, p.Message = v1alpha1.ReasonMIGModeMismatch, "GPU type "+gpuType+" takes no new reservation until an administrator fixes its setup; reservations already running are not affected"
		}
		out = append(out, p)
	}
	return out
}

// poolMismatch is the MIGModeMismatch message of the listed pool, "" when
// its driver agrees with the setting.
func (v *InventoryView) poolMismatch(pool string) string {
	for i := range v.Pools {
		if v.Pools[i].Name == pool {
			return v.Pools[i].migMismatch
		}
	}
	return ""
}

// teamReads reads what the standings need at most once per request: the
// inventory's snapshot and the GPUTeams, and keeps the standing of each team
// (or why it cannot be had), so that a page with several namespaces of one
// team computes, and logs a failure, once.
type teamReads struct {
	ctx         context.Context
	s           *Server
	invLoaded   bool
	inv         *InventoryView
	invErr      error
	teamsLoaded bool
	gpuTeams    []v1alpha1.GPUTeam
	teamsErr    error
	memo        map[string]teamStandings
}

// teamStandings is the standing of one team, as of at, or why not.
type teamStandings struct {
	st  []poolStanding
	at  time.Time
	err error
}

func (r *teamReads) teams() ([]v1alpha1.GPUTeam, error) {
	if !r.teamsLoaded {
		r.teamsLoaded = true
		r.gpuTeams, r.teamsErr = r.s.gpuTeams(r.ctx)
	}
	return r.gpuTeams, r.teamsErr
}

func (r *teamReads) inventory() (*InventoryView, error) {
	if !r.invLoaded {
		r.invLoaded = true
		r.inv, r.invErr = r.s.inventory.View(r.ctx, false)
	}
	return r.inv, r.invErr
}

// standings is InventoryView.standings with the reads made here, for a
// namespace of level rank; the error is why the figures cannot be had.
func (r *teamReads) standings(team string, snap *teams.Teams, rank int) ([]poolStanding, time.Time, error) {
	key := team + "/" + strconv.Itoa(rank) // a team value has no "/"
	for _, k := range []string{team, key} {
		if m, ok := r.memo[k]; ok {
			return m.st, m.at, m.err
		}
	}
	m := r.compute(team, snap, rank)
	if m.err != nil {
		// A failure does not depend on the level: kept, and logged, once per team.
		key = team
	}
	if r.memo == nil {
		r.memo = map[string]teamStandings{}
	}
	r.memo[key] = m
	return m.st, m.at, m.err
}

func (r *teamReads) compute(team string, snap *teams.Teams, rank int) teamStandings {
	fail := func(err error) teamStandings {
		r.s.log.Warn("the quota of the team cannot be read", "team", team, "error", err)
		return teamStandings{err: err}
	}
	inv, err := r.inventory()
	if err != nil {
		return fail(fmt.Errorf("read the inventory: %w", err))
	}
	if !inv.poolsKnown {
		return fail(errors.New("the GPUPools cannot be read"))
	}
	items, err := r.teams()
	if err != nil {
		return fail(err)
	}
	return teamStandings{st: inv.standings(team, teams.Lookup(items, team), snap.Namespaces(team), rank), at: inv.GeneratedAt}
}

// TeamPoolView is a team's standing in one pool on a namespace's card.
type TeamPoolView struct {
	Pool, Title string
	Open        bool
	// Access is the access in words; Limit is "no limit" or the limit.
	Access, Limit string
	Used          string
	// Remaining is what is left, "over by X" when the team passed its limit,
	// "-" without a limit.
	Remaining string
	// Bar tells that a bar is drawn (a limit is set); Percent is the share of
	// the limit used, at most 100; Over turns it red. Warn colours it from
	// 80 %, Full at 100 % with the words that no new reservation fits
	// (decision 45).
	Bar        bool
	Percent    int
	Over       bool
	Warn, Full bool
	// Cap says what the namespace holds of its own cap, when it has one.
	Cap string
	// Lifetime is the memory of the team's active Lifetime reservations in
	// the pool and its lifetime limit: "20Gi of 40Gi"; LifetimeZero tells
	// that the limit is 0, LifetimeFull that it has no room left.
	Lifetime     string
	LifetimeZero bool
	LifetimeFull bool
}

// lifetimeNote is what a Lifetime request meets: the limit is 0 or full
// (round 5 of decision 42); "" when it has room.
func (v TeamPoolView) lifetimeNote() string {
	switch {
	case v.LifetimeZero:
		return lifetimeZeroText
	case v.LifetimeFull:
		return lifetimeFullText
	}
	return ""
}

// accessText is the access of the team to the pool in the words of the page.
func (p poolStanding) accessText() string {
	switch {
	case p.Reason == v1alpha1.ReasonTeamDisabled:
		return "team switched off"
	case p.Reason == v1alpha1.ReasonPoolDisabled:
		return "pool disabled"
	case p.Reason == v1alpha1.ReasonMIGModeMismatch:
		return "closed: its driver does not match the cluster's MIG mode"
	}
	switch p.Access.Why {
	case v1alpha1.UsageAccessDefault:
		return "open, default pool"
	case v1alpha1.UsageAccessGranted:
		return "granted"
	case v1alpha1.UsageAccessSwitchedOff:
		return "switched off for your team"
	case v1alpha1.UsageAccessLevel:
		return "open at this namespace's level"
	case v1alpha1.UsageAccessBelowLevel:
		return "opens at level " + p.PoolLevel
	case v1alpha1.UsageAccessNoLevel:
		return "no GPU service level"
	}
	return "not granted to your team"
}

// userAccessText is accessText in the words of My namespaces: no pool, MIG
// or level; the administrator pages keep accessText.
func (p poolStanding) userAccessText() string {
	switch {
	case p.Reason == v1alpha1.ReasonPoolDisabled:
		return "switched off"
	case p.Reason == v1alpha1.ReasonMIGModeMismatch:
		return "closed until an administrator fixes its setup"
	}
	if p.Reason == v1alpha1.ReasonTeamDisabled {
		return p.accessText() // "team switched off": no pool, MIG or level in it
	}
	switch p.Access.Why {
	case v1alpha1.UsageAccessDefault:
		return "open to every team (default)"
	case v1alpha1.UsageAccessLevel:
		return "open at this namespace's access level"
	case v1alpha1.UsageAccessBelowLevel:
		return "opens at access level " + p.PoolLevel
	case v1alpha1.UsageAccessNoLevel:
		return "no access level yet"
	}
	return p.accessText()
}

// view is the standing as the namespace ns shows it.
func (p poolStanding) view(ns string) TeamPoolView {
	v := TeamPoolView{
		Pool: p.Access.Pool, Title: p.Title, Open: p.open(), Access: p.userAccessText(),
		Limit: "no limit", Used: p.Used.String(), Remaining: "no limit", Over: p.Over,
		LifetimeZero: p.Access.LifetimeLimit.IsZero(), LifetimeFull: p.lifetimeFull(),
	}
	if p.Used.IsZero() {
		v.Used = "0Gi" // with its unit on the page (decision 42)
	}
	if p.Reason == v1alpha1.ReasonTeamDisabled {
		// Without a limit of its own, "no limit" would read as open; a limit that is set replaces this below.
		v.Limit, v.Remaining = p.accessText(), p.accessText()
	}
	if left, ok := p.remaining(); ok {
		v.Limit, v.Bar = p.Access.Limit.String(), true
		v.Remaining = left.String()
		if left.IsZero() {
			v.Remaining = "0Gi" // with its unit, as Used (round 5)
		}
		if p.Over {
			over := p.Used.DeepCopy()
			over.Sub(*p.Access.Limit)
			v.Remaining = "over by " + over.String()
		}
		switch {
		case p.Access.Limit.Sign() != 0:
			v.Percent = int(min(100, float64(p.Used.Value())*100/float64(p.Access.Limit.Value())))
		case p.Used.Sign() > 0:
			v.Percent = 100
		}
		v.Full = v.Percent >= 100
		v.Warn = v.Percent >= 80 && !v.Full
	}
	v.Lifetime = p.lifetimeText()
	for _, n := range p.By {
		if n.Namespace == ns && n.Cap != nil {
			v.Cap = fmt.Sprintf("This namespace holds %s of its limit of %s.", n.Used.String(), n.Cap.String())
			v.Over = v.Over || n.Used.Cmp(*n.Cap) > 0
		}
	}
	return v
}

// pools returns the standings of the team for the card of namespace ns, of
// level rank, the time of the figures, or a sentence saying why there are none.
func (r *teamReads) pools(ns, team string, snap *teams.Teams, rank int) (views []TeamPoolView, asOf, problem string) {
	st, at, err := r.standings(team, snap, rank)
	if err != nil {
		return nil, "", "The limit of the team cannot be read now."
	}
	for _, p := range st {
		views = append(views, p.view(ns))
	}
	return views, at.UTC().Format("2006-01-02 15:04:05") + " UTC", ""
}

// gpuTeams lists the GPUTeams; none when the API server does not serve the
// kind.
func (s *Server) gpuTeams(ctx context.Context) ([]v1alpha1.GPUTeam, error) {
	var list v1alpha1.GPUTeamList
	if err := s.kube.List(ctx, &list); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list GPUTeams: %w", err)
	}
	return list.Items, nil
}

var (
	belowLevelWords  = regexp.MustCompile(`^pool (\S+) opens at level (\S+); namespace (\S+) is at level (\S+): ask an administrator to raise the level$`)
	noLevelWords     = regexp.MustCompile(`^namespace (\S+) has team (\S+) but no GPU service level: ask an administrator to set the label (\S+)$`)
	switchedOffWords = regexp.MustCompile(`^pool (\S+) is not open to team (\S+): an administrator switched it off for the team; the request waits until it is switched on again$`)
	notGrantedWords  = regexp.MustCompile(`^pool (\S+) is not open to team (\S+): it is not a default pool and not granted to the team; the request waits until an administrator grants it or marks it default$`)
)

const renewalPendingMark = "; renewal pending: "

var renewalPendingWords = regexp.MustCompile(`^spec\.duration asks for an expiry at (\S+), applied once .*$`)

// plainAccessHold says the controller's message of a request held because its
// GPU type is closed to it (pools.NotOpenMessage) in the user's words, with
// its facts: the GPU type (by title(pool)), the team or namespace and the
// names of the levels, and the renewal the controller holds back (its
// "; renewal pending: ..." suffix). A message of another shape is returned as
// it is, with ok false: never a cause the controller did not state. The
// sentence has no trailing full stop.
func plainAccessHold(msg string, title func(pool string) string) (sentence string, ok bool) {
	base, pending, held := strings.Cut(strings.TrimSuffix(msg, "."), renewalPendingMark)
	switch {
	case belowLevelWords.MatchString(base):
		m := belowLevelWords.FindStringSubmatch(base)
		sentence = "GPU type " + title(m[1]) + " needs access level " + m[2] + " or higher; namespace " + m[3] + " has " + m[4] + ": ask your portal administrator to raise it"
	case noLevelWords.MatchString(base):
		m := noLevelWords.FindStringSubmatch(base)
		sentence = "Namespace " + m[1] + " has team " + m[2] + " but no access level yet: ask your portal administrator to set the namespace label " + m[3]
	case switchedOffWords.MatchString(base):
		m := switchedOffWords.FindStringSubmatch(base)
		sentence = "GPU type " + title(m[1]) + " is switched off for team " + m[2] + "; the request waits until your portal administrator switches it on again"
	case notGrantedWords.MatchString(base):
		m := notGrantedWords.FindStringSubmatch(base)
		sentence = "Team " + m[2] + " has no access to GPU type " + title(m[1]) + "; the request waits until your portal administrator gives the team access or makes it a default type"
	default:
		return msg, false
	}
	if held {
		if m := renewalPendingWords.FindStringSubmatch(pending); m != nil {
			pending = "a renewal to " + m[1] + " is applied once the rule allows it"
		} else {
			pending = "renewal pending: " + pending
		}
		sentence += "; " + pending
	}
	return sentence, true
}

// accessHoldText is plainAccessHold for a page: the sentence with its full
// stop, or the controller's message as it is.
func accessHoldText(msg string, title func(pool string) string) string {
	if s, ok := plainAccessHold(msg, title); ok {
		return s + "."
	}
	return msg
}

// renewalHolds are the banners of a reservation whose renewal the controller
// holds back, by the conditions PoolAccess and WithinQuota; expires is the
// text of its expiry. A request still waiting for its pool never ran and an
// expired reservation no longer does: the banner says which.
func renewalHolds(ga *v1alpha1.GPUReservation, expires string, title func(pool string) string) []string {
	until := "its expiry"
	if expires != "" {
		until = expires
	}
	lead := "Runs until " + until
	if ga.Status.Phase == v1alpha1.PhaseExpired {
		lead = "Expired on " + until
	}
	waiting := false
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil {
		waiting = ga.Status.Phase == v1alpha1.PhasePending && c.Reason == v1alpha1.ReasonPoolNotOpen
	}
	var out []string
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionPoolAccess); c != nil {
		switch {
		case c.Status == metav1.ConditionUnknown:
			out = append(out, "Renewal held: whether the GPU type is open to the team cannot be checked now.")
		case c.Status == metav1.ConditionFalse && waiting:
			// The controller's words name the levels, the namespace and the
			// label key, which the portal does not read (7k5): said in the
			// user's words, with the same facts; without a message, from
			// the reason.
			switch {
			case c.Message != "":
				out = append(out, accessHoldText(c.Message, title))
			case c.Reason == v1alpha1.ReasonSwitchedOff:
				out = append(out, "GPU type "+title(ga.Spec.Pool)+" is switched off for team "+ga.Status.Team+"; the request waits until your portal administrator switches it on again.")
			default:
				out = append(out, "Team "+ga.Status.Team+" has no access to GPU type "+title(ga.Spec.Pool)+"; the request waits until your portal administrator gives the team access or makes it a default type.")
			}
		case c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonSwitchedOff:
			out = append(out, lead+", cannot be renewed: the GPU type is switched off for the team.")
		case c.Status == metav1.ConditionFalse:
			out = append(out, lead+", cannot be renewed: the team has no access to the GPU type.")
		}
	}
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionWithinQuota); c != nil && c.Status == metav1.ConditionFalse {
		why := "the team is over its limit in the GPU type"
		if c.Reason == v1alpha1.ReasonOverNamespaceCap {
			why = "the namespace is over its limit in the GPU type"
		}
		out = append(out, lead+", cannot be renewed: "+why+".")
	}
	// The slice is gone after a re-cut or a card fault (decision 26, O4).
	if why := deviceGoneText(ga); why != "" {
		out = append(out, lead+", cannot be renewed: "+why)
	}
	// The driver reports the card unhealthy (Part B, card health).
	if why := cardUnhealthyText(ga); why != "" {
		out = append(out, lead+", cannot be renewed: "+why)
	}
	return out
}

// lifetimeText is the memory of the team's active Lifetime reservations in
// the pool and its lifetime limit: "20Gi of 40Gi".
func (p poolStanding) lifetimeText() string {
	used := p.lifetimeUsed()
	return used.String() + " of " + p.Access.LifetimeLimit.String()
}

// lifetimeUsed is the memory of the team's active Lifetime reservations in
// the pool.
func (p poolStanding) lifetimeUsed() resource.Quantity {
	var used resource.Quantity
	for _, h := range p.Held {
		if h.Lifetime {
			used.Add(h.Memory)
		}
	}
	return used
}

// lifetimeFull tells that the team's lifetime limit in the pool exists and
// has no room left.
func (p poolStanding) lifetimeFull() bool {
	limit, used := p.Access.LifetimeLimit, p.lifetimeUsed()
	return !limit.IsZero() && used.Cmp(limit) >= 0
}

// remainingText says what is left of the team's quota in the pool.
func (p poolStanding) remainingText(team string) string {
	left, ok := p.remaining()
	if !ok {
		return "no limit for team " + team
	}
	return "remaining " + left.String() + " of " + p.Access.Limit.String() + " for team " + team
}
