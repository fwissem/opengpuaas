package portal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// Routes of My reservations, Assign and their writes.
const (
	routeNamespacesPage = "/namespaces"
	routeAssign         = "/assign"
	routeRelease        = "/namespaces/{namespace}/assignments/{name}/release"
	routeRenew          = "/namespaces/{namespace}/assignments/{name}/renew"
	routeExtend         = "/namespaces/{namespace}/assignments/{name}/extend"
	routeLifetime       = "/namespaces/{namespace}/assignments/{name}/lifetime"
	routeAPIAssignments = "/api/v1/namespaces/{namespace}/assignments"
)

// What the portal writes on the GPUReservations it creates, and what it reads.
const (
	// LabelManagedBy and ManagedByValue mark the assignments the portal
	// created.
	LabelManagedBy = "app.kubernetes.io/managed-by"
	ManagedByValue = "opengpuaas"
	// AnnotationRequestedBy names the user the portal created the assignment
	// for, beside spec.requester.
	AnnotationRequestedBy = "opengpuaas.io/requested-by"
	// expiringWithin is when the API flags a Reserved assignment
	// "expiring".
	expiringWithin = time.Hour
	// endsInWithin is when a Reserved assignment shows its "Ends in" chip.
	endsInWithin = 3 * day
	// maxMessageLength bounds a status or API message shown on a page.
	maxMessageLength = 1024
)

// The words of the status chip, for every page that shows a reservation's
// state (the wording proposal, section 3). They are display words: the phase
// in the API keeps its names.
const (
	statusWaiting = "Waiting"
	statusReady   = "Ready"
	statusEnding  = "Ending"
	statusFreeing = "Releasing"
	// statusRefused is a request the controller refused (owner's rule, F9
	// wording: "Refused" only for a denied request); statusFailed a real
	// failure (a name conflict) or a reason the portal does not know.
	statusRefused = "Refused"
	statusFailed  = "Failed"
	// chipAwaitingApproval is the chip of a Lifetime request nobody decided
	// yet; the note beside it says the end date.
	chipAwaitingApproval = "Lifetime approval pending"
)

// ConsumerPod is a pod that uses a reservation, and its node.
type ConsumerPod struct {
	Name string `json:"name"`
	Node string `json:"node,omitempty"`
}

// AssignmentView is one GPUReservation as the pages and the API show it.
type AssignmentView struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Pool      string `json:"pool"`
	Memory    string `json:"memory"`
	// Cards is the number of whole cards of a request on a whole-card
	// pool, where Memory is empty.
	Cards    int    `json:"cards,omitempty"`
	Duration string `json:"duration"`
	Phase    string `json:"phase,omitempty"`
	// Reason and Message are those of the condition that explains the
	// phase: Expired when expired, else Reserved.
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	Device  string `json:"device,omitempty"`
	// ReadableDevice names the device as the inventory page does (card
	// number and size), from the pool's current catalog, else from
	// status.readableDevice.
	ReadableDevice string `json:"readableDevice,omitempty"`
	Card           string `json:"card,omitempty"`
	Model          string `json:"model,omitempty"`
	// Node is the node of the device (status.node, decision 38).
	Node      string `json:"node,omitempty"`
	Consumers int    `json:"consumers"`
	// ConsumerPods are the pods using the reservation, each on the device's
	// node: a pod is a consumer only once the scheduler placed it there, so
	// no pod is read (the portal has no right to).
	ConsumerPods []ConsumerPod `json:"consumerPods,omitempty"`
	Requester    string        `json:"requester,omitempty"`
	CreatedAt    time.Time     `json:"createdAt"`
	ExpiresAt    *time.Time    `json:"expiresAt,omitempty"`
	// DeleteAfter is status.deleteAfter: for an expired assignment its
	// deletion date, when the controller stops the pods that still use the
	// claim and deletes the assignment; for one being released while pods
	// use its claim, when the controller stops those pods; for one refused
	// for good (Failed), when the controller deletes it.
	DeleteAfter *time.Time `json:"deleteAfter,omitempty"`
	// PodsStopAt is status.podsStopAt (decision 65): when the controller
	// stops the pods that still use the claim, after a release or an
	// expiry; for a release stored by an older controller, deleteAfter.
	// StopEarly tells that an expired assignment's pods stop before its
	// deletion date, while it stays renewable and counted.
	PodsStopAt *time.Time `json:"podsStopAt,omitempty"`
	StopEarly  bool       `json:"-"`
	// StopPassed tells that an expired assignment's stop date has passed:
	// its pods were stopped, and one that takes the claim again is too.
	StopPassed bool   `json:"-"`
	Expiring   bool   `json:"expiring"`
	Expired    bool   `json:"expired"`
	Deleting   bool   `json:"deleting"`
	ClaimName  string `json:"claimName,omitempty"`
	// Notice says, while the assignment has lost its team access (condition
	// TeamAccess False), why, until when it runs and that it cannot be
	// renewed.
	Notice string `json:"notice,omitempty"`
	// Holds are the banners of a renewal held back by the pool's access or
	// the team's quota (conditions PoolAccess and WithinQuota), a slice no
	// longer published (DevicePublished) or an unhealthy card (CardHealthy).
	Holds []string `json:"holds,omitempty"`
	// CardUnhealthy tells that the driver reports the reservation's card
	// unhealthy or no longer publishes its device (CardHealthy False).
	CardUnhealthy bool `json:"cardUnhealthy,omitempty"`
	// Maintenance is the chip of a reservation still running on a card in
	// maintenance past its date (condition Maintenance True): "Maintenance
	// <date>" before the date, "In maintenance" from it; MaintenanceClass
	// its colour; "Card unhealthy" wins on the page. MaintenanceFrom is the
	// date the reservation's card goes into maintenance, for the facts.
	Maintenance      string `json:"-"`
	MaintenanceClass string `json:"-"`
	MaintenanceFrom  string `json:"-"`
	// AccessWithdrawn is why the assignment lost its team access, in a few
	// words, and Team the team it was admitted in (status.team).
	AccessWithdrawn string `json:"accessWithdrawn,omitempty"`
	Team            string `json:"team,omitempty"`
	// AccessReason is the reason of TeamAccess False, for the Admin view's
	// hint.
	AccessReason string `json:"-"`
	// Reclaimed tells that Notice is the controller's Reclaimed message.
	Reclaimed bool `json:"-"`
	// UID and Generation are the object and the spec shown: Release
	// applies to that object only, Renew to that object and spec only.
	UID        string `json:"uid"`
	Generation int64  `json:"generation"`
	// Usage is the GPU use the controller published; nil without figures.
	Usage *UsageView `json:"usage,omitempty"`
	// Waiting is the reservation's place in the waiting list of its pool
	// and size while it waits for capacity (status.waiting), best effort.
	Waiting *WaitingView `json:"waiting,omitempty"`

	// For the page only. ResourcePool names the node for a node-local
	// driver: the Admin page shows it, My reservations does not.
	PoolTitle    string `json:"-"`
	ResourcePool string `json:"-"`
	Anchor       string `json:"-"`
	// OpenShiftAI says where a marked reservation stands with OpenShift AI;
	// nil when it is not marked.
	OpenShiftAI *aiLine `json:"-"`
	ExpiresText string  `json:"-"`
	// EndsIn is the time left of a Reserved assignment, not being
	// released, ending within 3 days, for its "Ends in" chip; EndsSoon turns the chip gold when less
	// than a quarter of its own span is left.
	EndsIn   string `json:"-"`
	EndsSoon bool   `json:"-"`
	// Status is the word of the reservation's status chip, StatusClass its
	// label colour and StatusIcon the name of its pficon (in-progress, ok,
	// error-circle-o, warning-triangle), the suffix of its status- class.
	Status      string `json:"-"`
	StatusClass string `json:"-"`
	StatusIcon  string `json:"-"`
	// Freeing tells that the chip says so (the GPU is being freed); the
	// pages show no end and no usage for it.
	Freeing bool `json:"-"`
	// RequestAgain is the link of a Failed reservation's "Request again":
	// the request form filled from it; "" for any other state.
	RequestAgain string `json:"-"`
	DeleteText   string `json:"-"`
	StopText     string `json:"-"`
	StopNow      bool   `json:"-"` // the pods' stop date has come: they are being stopped now (round 6)
	Manifest     string `json:"-"`
	CanRenew     bool   `json:"-"`
	CanRelease   bool   `json:"-"`
	RenewDefault string `json:"-"`
	// CanMakeLifetime offers the Admin view's direct switch: a Timed
	// reservation that is not being released.
	CanMakeLifetime bool `json:"-"`

	// Kind is Timed or Lifetime (spec.kind); Lifetime tells an active one,
	// which never expires. Chip is the state of a Lifetime request in a few
	// words, ChipClass its colour, ChipNote what it means; EndsSaid tells
	// that the note says the end date, so the Ends chip stays away.
	// LifetimeText is how an active Lifetime came to be ("approved by
	// <user> on <date>"), for the administrator's panel; a user's page
	// never names the administrator.
	Kind         string `json:"-"`
	Lifetime     bool   `json:"-"`
	Chip         string `json:"-"`
	ChipClass    string `json:"-"`
	ChipNote     string `json:"-"`
	EndsSaid     bool   `json:"-"`
	LifetimeText string `json:"-"`
	// CanExtend offers Extend: ExtendMin to ExtendMax whole days, proposing
	// ExtendDefault, with two chips: ExtendBound ("Up to 4 more days") and
	// ExtendTotal ("30 days maximum in total").
	CanExtend bool `json:"-"`
	// AdminCanExtend tells that days can still be added, by the user or, when
	// he may only read the reservation, by an administrator: the same limits
	// bind both.
	AdminCanExtend                      bool   `json:"-"`
	ExtendMin, ExtendMax, ExtendDefault int    `json:"-"`
	ExtendBound, ExtendTotal            string `json:"-"`
	// CanLifetime offers Request Lifetime on a Timed reservation, for the
	// spec the page shows (Generation).
	CanLifetime bool `json:"-"`
	// StatusText is the status line of My reservations (decision 42): the
	// portal's sentence for a known state, never a reason code; empty for a
	// Reserved one. Placed tells that it holds its GPU; Placing that it is
	// being placed or released, a change of seconds; InFlight that it is
	// placing or on a waiting list (the page then refreshes itself).
	StatusText string `json:"-"`
	Placed     bool   `json:"-"`
	Placing    bool   `json:"-"`
	InFlight   bool   `json:"-"`
	// ExtendAtMax says why no days can be added: the duration is at the
	// level's maximum, or even that maximum is over.
	ExtendAtMax string `json:"-"`
	// MaintenanceHold is the sentence of a card in maintenance, one of Holds.
	MaintenanceHold string `json:"-"`
	// LifetimeNote says what a Lifetime request meets when the team's
	// lifetime limit in the pool is 0 or full (lifetimeZeroText,
	// lifetimeFullText); "" when the limit has room.
	LifetimeNote string `json:"-"`
	// WholeCard tells that the device is a whole card by the catalog's rule
	// (wholeCardOf): "1 card", not "80 GB slice".
	WholeCard bool `json:"-"`
	// ReservedFigures are the figures ("Reserved <size>", "No GPU use yet.")
	// of a placed reservation whose usage the controller has not published
	// yet.
	ReservedFigures *UsageView `json:"-"`
	// Charts are the usage charts of My reservations and Spark the sparkline
	// of its row (usage_history.go); nil and empty when not read.
	Charts *UsageCharts  `json:"-"`
	Spark  template.HTML `json:"-"`
	// Timeline is the status timeline of My reservations (timelineOf).
	Timeline []TimelineStep `json:"-"`
	// HeldSince is when the controller last said that it holds its GPU
	// (condition Reserved True); nil when it did not say.
	HeldSince *time.Time `json:"-"`
	// durationFrom is where its duration counts from (durationFromOf), set
	// by the page that shows it; "" when not known. When and WaitingTime
	// read it.
	durationFrom string
	// everHeld tells that it held a GPU before (status.reservedAt, a hold
	// that ended, or a close not yet billed): its end is fixed and its time
	// runs whatever durationFrom says (review M1). reservedAt is
	// status.reservedAt, nil when not set.
	everHeld   bool
	reservedAt *time.Time
	// CardLine is line 2 of its card on My reservations (reservationLine).
	CardLine string `json:"-"`
	// RefusedNote is the grey note of a refused Lifetime request (F15 b): it
	// stays a normal reservation, until when, and why.
	RefusedNote string `json:"-"`
}

// NamespaceView is one of the user's namespaces on My reservations.
type NamespaceView struct {
	Name     string `json:"name"`
	Writable bool   `json:"writable"`
	// NoTeamYet tells that the namespace has no team: My reservations shows
	// it as one quiet row, nothing read about it (decision 44).
	NoTeamYet bool `json:"noTeam,omitempty"`
	// Problem is set when the namespace's assignments could not be read.
	Problem string `json:"problem,omitempty"`
	// AssignmentsHidden tells that the user may not list the namespace's
	// GPUReservations.
	AssignmentsHidden bool             `json:"assignmentsHidden"`
	Assignments       []AssignmentView `json:"assignments"`
	MaxDuration       string           `json:"maxDuration"`

	// Team and Organisation are the namespace's, for My reservations only (not
	// in the API): the organisation only when the organisation key is set.
	// NoTeam is the text for a namespace that has none.
	Team, Organisation, NoTeam string `json:"-"`
	// Pools is the team's standing in each listed pool (teamquota.go), set
	// for a namespace the user may write; PoolsAsOf is when the figures were
	// read, PoolsProblem says why there are none.
	Pools        []TeamPoolView `json:"-"`
	PoolsAsOf    string         `json:"-"`
	PoolsProblem string         `json:"-"`
	// Level is the namespace's service level, for the badge; NoLevel is the
	// sentence of a namespace of a team without one, which has no Assign
	// link; LevelsProblem says that the service levels cannot be read now.
	// lvl is how levelSettings judged it.
	Level, NoLevel, LevelsProblem string `json:"-"`
	lvl                           nsLevel
	// Past is the reservations that ended (history.go), for My reservations
	// only; nil when not shown.
	Past *namespacePast `json:"-"`
}

// catalog is the names of the pools and devices as the cached inventory last
// built them; nil when it cannot be built now, and the pages then show the
// raw names.
func (s *Server) catalog(ctx context.Context) *pools.Catalog {
	v, err := s.inventory.View(ctx, false)
	if err != nil {
		s.log.Warn("inventory unavailable; pools and devices are shown by their raw names", "error", err)
		return nil
	}
	return v.catalog
}

// poolTitle is the readable name of a pool, its own name when unknown.
func poolTitle(cat *pools.Catalog, pool string) string {
	if p, ok := cat.Pool(pool); ok {
		return readableName(p.Title)
	}
	return pool
}

// plainPoolTitle is poolTitle with plain spaces, for the trail and the
// events.
func plainPoolTitle(cat *pools.Catalog, pool string) string {
	return strings.ReplaceAll(poolTitle(cat, pool), nbsp, " ")
}

// readParams reads the data of the policy parameters: nil, and no error,
// when they are not configured.
func (s *Server) readParams(ctx context.Context) (map[string]string, error) {
	cm, err := s.readPolicyMap(ctx)
	return cm.Data, err
}

func (s *Server) readPolicyMap(ctx context.Context) (corev1.ConfigMap, error) {
	var cm corev1.ConfigMap
	if s.cfg.PolicyParams.Name == "" {
		return cm, nil
	}
	if err := s.kube.Get(ctx, s.cfg.PolicyParams, &cm); err != nil {
		return corev1.ConfigMap{}, err
	}
	return cm, nil
}

// paramsOrNil is the data readParams returned, nil on an error, which it
// logs unless the ConfigMap does not exist.
func (s *Server) paramsOrNil(data map[string]string, err error) map[string]string {
	if err != nil {
		if !apierrors.IsNotFound(err) {
			s.log.Warn("the policy parameters cannot be read; the levels' durations are not known", "error", err)
		}
		return nil
	}
	return data
}

// levelSettings are the service level settings of the policy parameters,
// parsed once per request and consulted per namespace (of): the label keys,
// as keysOf reads them, the levels and their Timed durations. err says why
// they cannot be read, key the parameter at fault. off is set when the portal
// reads no parameters (--policy-params empty): it then judges no level, and
// the controller and admission decide.
type levelSettings struct {
	keys   teams.Keys
	levels teams.Levels
	timed  reservation.Settings
	off    bool
	key    string
	err    error
	// from is where the durations count from (reservationDurationFrom,
	// decision 85): reservation.DurationFromCreation or DurationFromReserved,
	// "" when it cannot be read (the controller then keeps its last valid
	// value, which the portal cannot see).
	from string
}

// levelSettingsOf parses the policy parameters data, read with err, and logs
// once, naming the key, when the service levels cannot be read.
func (s *Server) levelSettingsOf(data map[string]string, err error) levelSettings {
	if s.cfg.PolicyParams.Name == "" {
		return levelSettings{off: true}
	}
	from := ""
	if err == nil {
		from = durationFromOf(data)
	}
	fail := func(key string, err error) levelSettings {
		s.log.Warn("the service levels cannot be read; the user's GPU writes are refused until they can", "key", key, "error", err)
		return levelSettings{key: key, err: err, from: from}
	}
	if err != nil {
		return fail(s.cfg.PolicyParams.Name, err)
	}
	l := levelSettings{from: from}
	if l.keys, err = s.keysOf(data, nil); err != nil {
		return fail(teams.ParamLevelLabel, err)
	}
	if l.keys.Level == "" {
		return fail(teams.ParamLevelLabel, errors.New("the level label key is not set"))
	}
	if l.levels, err = teams.ParseLevels(data[teams.ParamLevels]); err != nil {
		return fail(teams.ParamLevels, err)
	}
	if l.timed, err = reservation.ParseSettings(data, l.levels); err != nil {
		key, _, _ := strings.Cut(err.Error(), " ") // its errors begin with the key
		return fail(key, err)
	}
	return l
}

// nsLevel is a namespace's service level as levelSettings judge it.
type nsLevel struct {
	// name is the level, "" for none; rank its teams.Levels.Rank, NoRank for
	// none, pools.AnyLevel when not judged; timed its Timed durations.
	name  string
	rank  int
	timed reservation.Timed
	// judged is false when the settings are off or the namespace was not
	// read; unreadable when the settings cannot be read.
	judged, unreadable bool
	// from is levelSettings.from: where the durations count from.
	from string
}

// of judges the namespace obj already read (nil when it cannot be read).
func (l levelSettings) of(obj *corev1.Namespace) nsLevel {
	switch {
	case l.err != nil:
		return nsLevel{rank: pools.AnyLevel, unreadable: true, from: l.from}
	case l.off || obj == nil:
		return nsLevel{rank: pools.AnyLevel, from: l.from}
	}
	name := l.keys.LevelOf(obj.Labels)
	rank := l.levels.Rank(name)
	if rank < 0 {
		return nsLevel{rank: teams.NoRank, judged: true, from: l.from}
	}
	return nsLevel{name: name, rank: rank, timed: l.timed.Timed[name], judged: true, from: l.from}
}

// durationFromOf is the setting reservationDurationFrom of the policy
// parameters data: reservation.DurationFromCreation or DurationFromReserved,
// "" when its value is not valid (the controller keeps its last valid one,
// which the portal cannot see).
func durationFromOf(data map[string]string) string {
	fromReserved, err := reservation.ParseDurationFrom(data[reservation.ParamDurationFrom])
	switch {
	case err != nil:
		return ""
	case fromReserved:
		return reservation.DurationFromReserved
	}
	return reservation.DurationFromCreation
}

// waitingTimeText says whether a reservation's time runs while it waits,
// as the setting from (durationFromOf) has it (F9 wording, Q3); "" when the
// setting is not known, so the page never states a rule it cannot see.
func waitingTimeText(from string) string {
	switch from {
	case reservation.DurationFromReserved:
		return "Your reserved time starts when it gets a GPU."
	case reservation.DurationFromCreation:
		return "Waiting counts towards your reserved time."
	}
	return ""
}

// none tells a namespace judged without a level the levels name.
func (n nsLevel) none() bool { return n.judged && n.rank < 0 }

// levelOf reads the policy parameters and the namespace ns now and judges
// its level.
func (s *Server) levelOf(ctx context.Context, ns string) nsLevel {
	l := s.levelSettingsOf(s.readParams(ctx))
	var obj corev1.Namespace
	if err := s.kube.Get(ctx, client.ObjectKey{Name: ns}, &obj); err != nil {
		return l.of(nil)
	}
	return l.of(&obj)
}

// overMaximum is the refusal of a duration d above the maximum of level, in
// reservation.Admit's words (the policy's); "" within it, or while the
// maximum is not known (admission then decides).
func overMaximum(level string, t reservation.Timed, d time.Duration) string {
	if t.Maximum <= 0 || d <= t.Maximum {
		return ""
	}
	if err := (reservation.Settings{Timed: map[string]reservation.Timed{level: t}}).Admit(level, &d); err != nil {
		return err.Error()
	}
	return ""
}

// limitText writes a level's maximum for a page: "" when it is not known.
func limitText(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	return formatDuration(d)
}

// inDays is a duration kept as text ("168h") as a person reads it, in days
// when it is whole days ("7 days", decision 37); the text itself otherwise.
// The pages' "days" function: the forms and the API keep "168h".
func inDays(s string) string {
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return s
	}
	return daysText(d)
}

// formatDuration writes a duration as a user types it: 24h, 45m, 1h30m.
func formatDuration(d time.Duration) string { return reservation.Format(d) }

// extendAtMax says why no day can be added to a duration of current under
// the level's maximum: at the maximum, or less than a whole day under it
// (the rounding of the days still addable); "" when a day can be added.
func extendAtMax(current, maximum time.Duration) string {
	switch {
	case current >= maximum:
		return "At the maximum: " + daysText(maximum) + "."
	case (maximum-current)/day < 1:
		return lessThanADayText(maximum)
	}
	return ""
}

func lessThanADayText(maximum time.Duration) string {
	return "Less than a day left to add (maximum " + daysText(maximum) + ")."
}

// daysTyped matches a duration typed in days, as the forms propose it.
var daysTyped = regexp.MustCompile(`^(\d{1,4}) days?$`)

// parseDuration reads a duration typed in a form: days ("5 days") or a Go
// duration ("24h", "90m"), positive, whole seconds.
func parseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 32 {
		return 0, fmt.Errorf("enter a duration such as 5 days or 24h")
	}
	if m := daysTyped.FindStringSubmatch(s); m != nil {
		s = m[1] + "h"
		if n, err := strconv.Atoi(m[1]); err == nil {
			s = strconv.Itoa(n*24) + "h"
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("enter a positive duration such as 5 days or 24h")
	}
	if d%time.Second != 0 {
		return 0, fmt.Errorf("enter a duration in whole seconds")
	}
	return d, nil
}

func truncateMessage(s string) string { return truncateText(s, maxMessageLength) }

// truncateText is s cut to limit bytes.
func truncateText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	// Cut on a rune boundary.
	cut := limit
	for cut > 0 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// sliceText is spec.memory as text, "" on a request of whole cards.
func sliceText(a *v1alpha1.GPUReservation) string {
	if a.Spec.Memory == nil {
		return ""
	}
	return a.Spec.Memory.String()
}

// assignmentView builds the view of a; writable tells whether the user may
// act on the namespace's assignments; timed are the Timed durations of its
// namespace's service level.
func (s *Server) assignmentView(a *v1alpha1.GPUReservation, writable bool, timed reservation.Timed, now time.Time, cat *pools.Catalog) AssignmentView {
	st := &a.Status
	v := AssignmentView{
		Name:           a.Name,
		Namespace:      a.Namespace,
		Pool:           a.Spec.Pool,
		Memory:         sliceText(a),
		Phase:          string(st.Phase),
		Device:         st.Device,
		PoolTitle:      poolTitle(cat, a.Spec.Pool),
		ResourcePool:   st.ResourcePool,
		ReadableDevice: st.ReadableDevice,
		Card:           st.Card,
		Model:          st.Model,
		Node:           st.Node,
		Consumers:      len(st.Consumers),
		Requester:      a.Spec.Requester,
		CreatedAt:      a.CreationTimestamp.UTC(),
		Deleting:       !a.DeletionTimestamp.IsZero(),
		ClaimName:      st.ClaimName,
		Anchor:         a.Namespace + "/" + a.Name,
		UID:            string(a.UID),

		Generation: a.Generation,
	}
	for _, pod := range st.Consumers {
		v.ConsumerPods = append(v.ConsumerPods, ConsumerPod{Name: pod, Node: st.Node})
	}
	if a.Spec.Duration != nil {
		v.Duration = formatDuration(a.Spec.Duration.Duration)
	}
	if n, whole := a.Spec.WholeCards(); whole {
		v.Cards = int(n)
	}
	v.OpenShiftAI = openShiftAILine(a, v.PoolTitle)
	v.everHeld = everHeld(st)
	if st.ReservedAt != nil {
		at := st.ReservedAt.UTC()
		v.reservedAt = &at
	}
	devices := st.Devices
	if len(devices) == 0 {
		devices = []string{st.Device}
	}
	if name, ok := cat.DevicesName(a.Spec.Pool, st.ResourcePool, devices); ok {
		v.ReadableDevice = name
	}
	cond := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionReserved)
	if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionExpired); c != nil && c.Status == "True" {
		cond = c
	}
	if cond != nil {
		v.Reason, v.Message = cond.Reason, truncateMessage(cond.Message)
	}
	if st.ExpiresAt != nil {
		t := st.ExpiresAt.UTC()
		v.ExpiresAt = &t
		v.ExpiresText = t.Format("2006-01-02 15:04 UTC")
		v.Expired = !now.Before(t)
		left := t.Sub(now)
		reserved := st.Phase == v1alpha1.PhaseReserved
		v.Expiring = reserved && !v.Expired && left < expiringWithin
		if reserved && !v.Expired && !v.Deleting && left < endsInWithin {
			v.EndsIn = leftText(left)
			v.EndsSoon = 4*left < t.Sub(v.CreatedAt)
		}
	}
	if st.Phase == v1alpha1.PhaseExpired {
		v.Expired, v.Expiring = true, false
	}
	v.Status, v.StatusClass, v.StatusIcon = statusChip(st.Phase, v.Reason, v.Expired, v.Deleting)
	// A Failed reservation with a date was refused for good: the controller
	// deletes it then (F3).
	if st.DeleteAfter != nil && (v.Expired || v.Deleting || st.Phase == v1alpha1.PhaseFailed) {
		t := st.DeleteAfter.UTC()
		v.DeleteAfter = &t
		if v.Deleting {
			// Released: when the pods still using the claim are stopped,
			// published as podsStopAt (deleteAfter by an older controller).
			stop := t
			if st.PodsStopAt != nil {
				stop = st.PodsStopAt.UTC()
			}
			v.PodsStopAt = &stop
			v.StopText, v.StopNow = stop.Format("2006-01-02 15:04 UTC"), !now.Before(stop)
		} else {
			v.DeleteText = t.Format("2006-01-02 15:04 UTC")
			if st.PodsStopAt != nil && v.Expired {
				stop := st.PodsStopAt.UTC()
				v.PodsStopAt, v.StopEarly, v.StopPassed = &stop, stop.Before(t), !now.Before(stop)
			}
		}
	}
	if v.ClaimName != "" {
		v.Manifest = podManifest(a.Namespace, v.ClaimName)
	}
	v.Team = st.Team
	if v.AccessWithdrawn = accessWithdrawn(a, ""); v.AccessWithdrawn != "" {
		v.Notice = "GPU access withdrawn: " + v.AccessWithdrawn + ". It ends " + cmp.Or(v.ExpiresText, "at its expiry") + "; you cannot add days."
	} else if c := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionTeamAccess); c != nil && c.Status == "Unknown" {
		// renewableByTeam hides Renew; say why.
		v.Notice = "Team access cannot be checked now. You cannot add days until it can."
	}
	if notice := reclaimedNotice(a); notice != "" {
		v.Notice, v.Reclaimed = notice, true
	}
	v.Holds = renewalHolds(a, v.ExpiresText, func(pool string) string { return poolTitle(cat, pool) })
	v.CardUnhealthy = meta.IsStatusConditionFalse(a.Status.Conditions, v1alpha1.ConditionCardHealthy)
	var current time.Duration
	if a.Spec.Duration != nil {
		current = a.Spec.Duration.Duration
	}
	v.CanRelease = writable && !v.Deleting
	// A refused assignment is never admitted, so a renewal changes nothing;
	// an expired one may be renewed (the flag is cleared). The duration holds
	// below come after: the Admin view's Renew may still shorten (decision 20).
	renewable := !v.Deleting && st.Phase != v1alpha1.PhaseFailed && renewableByTeam(a) && len(v.Holds) == 0
	v.CanRenew = writable && renewable
	durationHeld := durationNotAllowedText(a, timed)
	if durationHeld != "" {
		v.Holds = append(v.Holds, durationHeld)
	}
	// A card in maintenance (Part B) bounds Extend at its date, never holds
	// the renewal: its words come after CanRenew.
	maintenanceFrom, inMaintenance := cardMaintenance(cat, a)
	if inMaintenance {
		v.MaintenanceFrom = maintenanceFrom.UTC().Format(maintenanceText)
	}
	if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionMaintenance); c != nil && c.Status == metav1.ConditionTrue {
		// The chip carries no date: the sentence says it once (decision 42).
		v.Maintenance, v.MaintenanceClass = "Maintenance scheduled", "label-yellow"
		if c.Reason == v1alpha1.ReasonMaintenanceInProgress {
			v.Maintenance, v.MaintenanceClass = "In maintenance", "label-red"
		}
		v.MaintenanceHold = maintenanceHold(a, &v, c, maintenanceFrom, inMaintenance)
		v.Holds = append(v.Holds, v.MaintenanceHold)
	}
	// The proposal: the level's default duration from now, as a duration
	// counted from the anchor (the creation, or the first reservation:
	// decision 85), rounded up to the day (the form reads in days,
	// decision 42), never below the current duration (submitted as it is,
	// the form never shortens), within the maximum when it is known.
	anchor := reservation.DurationAnchor(a)
	proposal := now.Sub(anchor) + timed.Default
	if r := proposal % day; r != 0 {
		proposal += day - r
	}
	proposal = max(proposal, time.Hour, current)
	if timed.Maximum > 0 {
		proposal = min(proposal, max(timed.Maximum, current))
	}
	v.RenewDefault = daysText(proposal)
	v.lifetimeChip(a)
	if v.Lifetime {
		v.CanRenew = false // it never ends (decision 42)
	}
	// Extend (My reservations): whole days, up to the creation plus the level's
	// maximum; none for an active Lifetime, which never expires. An expired
	// one needs the days that bring its end past now (ExtendMin) and proposes
	// those plus the level's default; none when the maximum cannot.
	if renewable && durationHeld == "" && !v.Lifetime && timed.Maximum > 0 && current > 0 {
		v.ExtendMax = int((timed.Maximum - current) / day)
		// The days still addable, in days (decision 42).
		v.ExtendBound = fmt.Sprintf("Up to %d more %s", v.ExtendMax, dayWord(v.ExtendMax))
		v.ExtendTotal = daysText(timed.Maximum) + " maximum in total"
		v.ExtendAtMax = extendAtMax(current, timed.Maximum)
		need := daysToReach(anchor.Add(current), now)
		switch {
		case v.ExtendAtMax != "" || need <= v.ExtendMax:
		case anchor.Add(timed.Maximum).After(now):
			v.ExtendAtMax = lessThanADayText(timed.Maximum)
		default:
			v.ExtendAtMax = "The maximum of " + daysText(timed.Maximum) + " is over."
		}
		// The card's maintenance date, when it comes first: the controller
		// ends any renewal there.
		if inMaintenance {
			if d := maintenanceFrom.Sub(anchor.Add(current)); d < time.Duration(v.ExtendMax)*day {
				v.ExtendMax = int(d / day)
				v.ExtendBound = fmt.Sprintf("Up to %d more %s (maintenance %s)", v.ExtendMax, dayWord(v.ExtendMax), v.MaintenanceFrom)
			}
		}
		v.ExtendMin, v.ExtendDefault = max(need, 1), 1
		if need > 0 {
			v.ExtendDefault = min(need+max(int(timed.Default/day), 1), v.ExtendMax)
		}
		v.AdminCanExtend = v.ExtendMin <= v.ExtendMax
		v.CanExtend = writable && v.AdminCanExtend
	}
	// Request Lifetime: a Timed reservation at a configured level, whose
	// slice the driver still publishes (O8) and whose pool stays.
	v.CanLifetime = writable && !v.Deleting && !v.Expired && st.Phase != v1alpha1.PhaseFailed && renewableByTeam(a) &&
		v.AccessWithdrawn == "" && a.Spec.Kind != v1alpha1.KindLifetime && a.Spec.Approval == nil && timed.Maximum > 0 &&
		deviceGoneText(a) == "" && poolRemovedHold(a) == ""
	v.Usage = usageOf(a, &v, now)
	if a.Spec.Memory != nil {
		v.WholeCard = wholeCardOf(cat, a.Spec.Pool, *a.Spec.Memory)
	}
	if v.Waiting = waitingOf(a); v.Waiting != nil && !v.Expired {
		// One word for the wait on every page (decision 42), in the
		// neutral colour of a request in progress.
		v.Status, v.StatusClass, v.StatusIcon = statusWaiting, "label-blue", "in-progress"
	}
	v.Freeing = v.Status == statusFreeing
	v.RequestAgain = requestAgainLink(a, writable)
	// The state in the portal's words (decision 42): a reservation in flight
	// offers neither the pod snippet nor Extend nor Request Lifetime. A
	// Pending request held for an administrator (an unknown size, a mode
	// mismatch, a pool nobody opened) is not being placed: no refresh. One
	// waiting for its pool's driver to publish again (decision 50) recovers
	// by itself: in flight, refreshed every 30 s like a waiting list, since a
	// node can stay down for hours.
	v.Placed = st.Phase == v1alpha1.PhaseReserved && !v.Deleting
	releasing := v.Deleting || st.Phase == v1alpha1.PhaseReleasing || v.Reason == v1alpha1.ReasonWaitingForClaimDeletion
	placing := st.Phase == "" || (st.Phase == v1alpha1.PhasePending &&
		(v.Reason == "" || v.Reason == v1alpha1.ReasonWaitingForAllocation || v.Reason == v1alpha1.ReasonQueued || v.Reason == v1alpha1.ReasonNoCapacity))
	noDevice := st.Phase == v1alpha1.PhasePending && v.Reason == v1alpha1.ReasonNoDevicePublished
	v.Placing = releasing || (v.Waiting == nil && placing)
	v.InFlight = v.Placing || v.Waiting != nil || noDevice
	v.StatusText = statusText(&v, releasing)
	if v.Placed && v.Usage == nil {
		// The reserved size is known before any usage is published (round
		// 5): the same line the figures open with.
		v.ReservedFigures = &UsageView{}
		v.ReservedFigures.figures(a, &v1alpha1.GPUReservationUsage{})
	}
	if releasing || v.Waiting != nil {
		v.CanExtend, v.CanLifetime = false, false
	}
	// F15 c: the controller's words name pools by their class; every
	// sentence built from them says the title. Last, so that the matching
	// above reads the controller's own words. Message stays raw: the API
	// keeps the controller's text, and the Admin page titles it where it
	// shows it (decision 92).
	titles := poolTitles(cat)
	v.ReadableDevice, v.StatusText = titles.of(v.ReadableDevice), titles.of(v.StatusText)
	v.ChipNote, v.MaintenanceHold = titles.of(v.ChipNote), titles.of(v.MaintenanceHold)
	for i := range v.Holds {
		v.Holds[i] = titles.of(v.Holds[i])
	}
	var heldSince time.Time
	if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionReserved); c != nil && c.Status == metav1.ConditionTrue {
		heldSince = c.LastTransitionTime.UTC()
	}
	if !heldSince.IsZero() {
		v.HeldSince = &heldSince
	}
	v.Timeline = timelineOf(&v, heldSince)
	v.CardLine = reservationLine(&v, cat)
	return v
}

// reservationLine is line 2 of a reservation's card on My reservations (F15 a):
// the GPU type, the size and "Pool: <display name>" when the pool has one; a
// pool without one is named by its GPU type already, so the line says it once.
func reservationLine(v *AssignmentView, cat *pools.Catalog) string {
	size := gbOf(v.Memory) + " slice"
	switch {
	case v.Cards > 0:
		size = cardsWords(v.Cards)
	case v.WholeCard:
		size = cardsWords(1)
	}
	gpu, named := gpuWords(cat, v.Pool, v.PoolTitle, v.Model)
	return dashed(gpu, size, named)
}

// cardsWords is a number of whole cards in words: "1 whole card", "2 whole
// cards".
func cardsWords(n int) string {
	if n == 1 {
		return "1 whole card"
	}
	return strconv.Itoa(n) + " whole cards"
}

// gpuWords names a pool as line 2 of a reservation and the rows of the
// Reserve list say it (F15 a, d): gpu is the pool's title when it has no
// display name (the title then is the GPU type), else the model (the
// reservation's own, else the pool's); named is "Pool: <display name>", or ""
// when the title already is the GPU type.
func gpuWords(cat *pools.Catalog, pool, title, model string) (gpu, named string) {
	p, ok := cat.Pool(pool)
	if !ok || p.Numbered || p.Title == pools.Title("", p.Name, p.Model, &p.CardMemory) {
		return title, ""
	}
	return cmp.Or(model, p.Model), "Pool: " + title
}

// dashed joins the parts that are not empty with " - ".
func dashed(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " - ")
}

// StatusWord is the one status word of line 1 of the card: the status chip's
// word, with its place while it waits in a list (F15 a).
func (v *AssignmentView) StatusWord() string {
	if v.Status == statusWaiting && v.Waiting != nil && v.Waiting.Position > 0 {
		return fmt.Sprintf("%s, place %d", v.Status, v.Waiting.Position)
	}
	return v.Status
}

// When is line 3 of the card (F15 a, f): from when to when it holds its GPU,
// the time left in amber for the last quarter of its span; while it is not
// placed, when it was requested and how its end is set. The end of one not
// placed follows reservationDurationFrom (F9 wording, Q3): counted from the
// creation, it is the end set already; counted from the first hold, the end
// the status holds until then is provisional, so the line says how it is set;
// while the setting is not known, no end.
func (v *AssignmentView) When() template.HTML {
	// From the current hold, else the first one (a reservation waiting again,
	// whose end counts from it), else the creation.
	start := v.CreatedAt
	switch {
	case v.HeldSince != nil:
		start = *v.HeldSince
	case v.reservedAt != nil:
		start = *v.reservedAt
	}
	requested := "Requested " + string(localTime(v.CreatedAt))
	switch {
	case v.failedPhase(), v.Freeing && v.HeldSince == nil:
		// Never held: "From" would say it held a GPU (review L1).
		return template.HTML(requested) //nolint:gosec // fixed words and the portal's own <time> markup.
	case v.endPending() && v.durationFrom == reservation.DurationFromReserved:
		return template.HTML(requested + ". Ends " + template.HTMLEscapeString(inDays(v.Duration)) + " after it starts.") //nolint:gosec // escaped.
	case v.endPending():
		return template.HTML(requested + ".") //nolint:gosec // fixed words and the portal's own <time> markup.
	case v.Freeing:
		return "From " + localTime(start)
	case v.Lifetime:
		return "From " + localTime(start) + ", no end date"
	case v.ExpiresAt != nil:
		s := string(localTime(start)) + " to " + string(localTime(*v.ExpiresAt))
		if v.EndsIn != "" {
			class := "ends-in"
			if v.EndsSoon {
				class += " ends-soon"
			}
			s += ` <span class="` + class + `">in ` + template.HTMLEscapeString(v.EndsIn) + `</span>`
		}
		return template.HTML(s) //nolint:gosec // the time left is escaped; the rest is the portal's own markup.
	}
	return template.HTML(requested) //nolint:gosec // fixed words and the portal's own <time> markup.
}

// TimelineStep is one step of a reservation's status timeline on My
// namespaces. At is the date the page knows (nil when it does not), Text what
// follows the date on the same line, Detail a line of its own.
type TimelineStep struct {
	Name         string
	At           *time.Time
	Text, Detail string
	Done, Now    bool
	// Warn turns the step amber: little time left, or no GPU activity.
	Warn bool
}

// Class is the step's CSS classes.
func (s TimelineStep) Class() string {
	switch {
	case s.Now && s.Warn:
		return "timeline-step timeline-current timeline-warn"
	case s.Now:
		return "timeline-step timeline-current"
	case s.Warn:
		return "timeline-step timeline-warn"
	case s.Done:
		return "timeline-step timeline-done"
	}
	return "timeline-step"
}

// timelineOf is the status timeline of v, in the History fold of its card:
// Requested, Waiting, GPU held, Ends, the Waiting step only while it waits or
// when it waited a minute or more (F15 a). The status word picks the current
// step; the facts the old chips gave (the place in the waiting list, the time
// left, Lifetime never ends, idle) sit in the steps. heldSince is the zero
// time when the controller did not say.
func timelineOf(v *AssignmentView, heldSince time.Time) []TimelineStep {
	created := v.CreatedAt
	steps := []TimelineStep{{Name: "Requested", At: &created}, {Name: "Waiting"}, {Name: "GPU held"}, {Name: "Ends"}}
	cur := 2
	switch v.Status {
	case statusFailed, statusRefused:
		cur = 0
	case statusWaiting:
		cur = 1
	case statusReady:
	case statusEnding, statusFreeing:
		cur = 3
	default:
		cur = 1
	}
	for i := range steps {
		steps[i].Done, steps[i].Now = i < cur, i == cur
	}
	if w := v.Waiting; w != nil && cur == 1 {
		steps[1].Text = fmt.Sprintf("place %d of %d", w.Position, max(w.Length, w.Position))
	} else if cur == 1 && v.Placing {
		steps[1].Text = "being placed"
	}
	waited := false
	if cur >= 2 && !heldSince.IsZero() {
		steps[2].At = &heldSince
		if wait := heldSince.Sub(v.CreatedAt); wait >= time.Minute {
			steps[1].Text, waited = "Waited "+leftText(wait)+", started "+heldSince.Format(timeFormat), true
		}
	}
	if u := v.Usage; u != nil && u.Label != "" && cur >= 2 {
		steps[2].Detail, steps[2].Warn = u.Label, u.LabelClass != ""
	}
	end := &steps[3]
	switch {
	case v.failedPhase():
	case v.Freeing:
		end.Text = "releasing"
	case v.Lifetime:
		end.Text = "never (Lifetime)"
	case v.ExpiresAt != nil:
		end.At = v.ExpiresAt
		switch {
		case v.Expired:
			end.Text = "time is over"
		case v.EndsIn != "":
			end.Text, end.Warn = "in "+v.EndsIn, v.EndsSoon
		}
	case v.InFlight:
		end.Text = "set once it gets a GPU"
	}
	// "Waiting" only while it waits or when it really waited (F15 a).
	if cur != 1 && !waited {
		steps = slices.Delete(steps, 1, 2)
	}
	return steps
}

// statusText is the status line of My reservations: nothing for a Reserved
// one (the chips and the device say it), why a waiting one waits, with the
// pool's display name (its place is in the status word, F15 a; whether its
// time runs is WaitingTime), when the GPU is free for a releasing one,
// nothing for one not placed yet, else the controller's message without its
// reason code. The raw names stay under "Technical details".
func statusText(v *AssignmentView, releasing bool) string {
	switch {
	case releasing:
		if len(v.ConsumerPods) == 0 {
			return "The GPU is free for others in a moment."
		}
		pods := make([]string, len(v.ConsumerPods))
		for i, p := range v.ConsumerPods {
			pods[i] = p.Name
		}
		return "The GPU is free once these pods stop: " + strings.Join(pods, ", ") + "."
	case v.Reason == v1alpha1.ReasonNoCapacity:
		// Only the size asked for is taken, and the pool may have free
		// slices of other sizes: never "the pool is full".
		// Nor "in use": a free slice can be on a card in maintenance or
		// unhealthy, be held back for whole cards, or fit shorter dates.
		dates := " for your dates"
		if v.Lifetime {
			dates = "" // it lost its GPU and has no end date
		}
		s := "No slice is free" + dates + ". Your reservation is waiting."
		switch {
		case strings.HasPrefix(v.Message, fmt.Sprintf(pools.NoDeviceNowMessage, v.Pool)):
			// Its GPU node down or its cards re-cut (decision 57): other
			// sizes of the pool may be online, so never "no card".
			s = "Nothing of this size is online in pool " + v.PoolTitle + ". It keeps its place in line."
		case strings.HasPrefix(v.Message, fmt.Sprintf(pools.StrictOrderMessage, v.Pool)),
			strings.Contains(v.Message, pools.OlderTurnSuffix):
			// Room may be free: an older request goes first (docs/user-guide.md).
			// "No ... is free" would be false, so keep the controller's words.
			s, _, _ = strings.Cut(v.Message, ": position ")
			if v.PoolTitle != "" {
				s = replaceName(s, v.Pool, v.PoolTitle)
			}
			s += "."
		case v.Cards == 1:
			s = "No whole card is free" + dates + ". Your reservation is waiting."
		case v.Cards > 1:
			s = fmt.Sprintf("No node has %d whole cards free%s. Your reservation is waiting.", v.Cards, dates)
		case v.Memory != "":
			s = "No " + gbOf(v.Memory) + " slice is free" + dates + ". Your reservation is waiting."
		}
		return s
	case v.Reason == v1alpha1.ReasonNoDevicePublished:
		// Its GPU nodes are down or outside OpenGPUaaS: the controller names
		// the class or a node label, for administrators.
		return "No GPU of pool " + v.PoolTitle + " is available now. Your reservation is waiting."
	case v.Reason == v1alpha1.ReasonPoolNotOpen && v.Message != "":
		// The controller's words name the pool, the levels and the label;
		// a shape the portal does not know stays as it is.
		return accessHoldText(v.Message, func(pool string) string {
			if pool == v.Pool {
				return v.PoolTitle
			}
			return pool
		})
	case v.Reason == "" || v.Reason == v1alpha1.ReasonReserved || v.Reason == v1alpha1.ReasonWaitingForAllocation:
		// The chip says Ready or Waiting.
		return ""
	}
	// The controller's words name the pool by its object name: say the GPU type.
	if v.PoolTitle != "" && v.Pool != "" {
		return replaceName(v.Message, v.Pool, v.PoolTitle)
	}
	return v.Message
}

// everHeld tells a reservation that had a GPU, whether or not it still has.
func everHeld(st *v1alpha1.GPUReservationStatus) bool {
	//nolint:staticcheck // SA1019: holdEndedAt is still written for one release (decision 86); a hold it dates is a hold.
	return st.ReservedAt != nil || st.HoldEndedAt != nil || len(st.PendingCloses) > 0
}

// failedPhase tells a reservation the controller failed (Refused or Failed):
// it never held a GPU.
func (v *AssignmentView) failedPhase() bool {
	return v.Phase == string(v1alpha1.PhaseFailed)
}

// endPending tells a reservation not placed yet whose end the status cannot
// say yet: its duration counts from the first hold (reservationDurationFrom
// Reserved), or the setting is not known; status.expiresAt then holds a
// provisional end that moves at the first hold (decision 85).
func (v *AssignmentView) endPending() bool {
	return v.InFlight && v.HeldSince == nil && !v.everHeld && !v.Freeing && !v.Lifetime && v.Duration != "" &&
		v.durationFrom != reservation.DurationFromCreation
}

// setDurationFrom records where the durations count from (durationFromOf),
// which the page that shows v knows, and takes the provisional end off its
// timeline (endPending).
func (v *AssignmentView) setDurationFrom(from string) {
	v.durationFrom = from
	if !v.endPending() {
		return
	}
	for i := range v.Timeline {
		if v.Timeline[i].Name != "Ends" {
			continue
		}
		v.Timeline[i].At, v.Timeline[i].Text, v.Timeline[i].Warn = nil, "", false
		if from == reservation.DurationFromReserved {
			v.Timeline[i].Text = "set once it gets a GPU"
		}
	}
}

// WaitingTime says, after the note of a reservation that waits for room,
// whether its time runs meanwhile, as the setting reservationDurationFrom
// has it (F9 wording Q3); "" for any other reservation, an active Lifetime
// (it has no reserved time), or while the setting is not known.
func (v *AssignmentView) WaitingTime() string {
	if v.Reason != v1alpha1.ReasonNoCapacity && v.Reason != v1alpha1.ReasonNoDevicePublished || v.Freeing || v.Deleting || v.Lifetime {
		return ""
	}
	if v.everHeld {
		// Its end was fixed at its first hold: the time runs (review M1).
		return waitingTimeText(reservation.DurationFromCreation)
	}
	return waitingTimeText(v.durationFrom)
}

// maintenanceHold is the sentence of a reservation whose card goes into
// maintenance (decision 42): the card by its display name and the date,
// said once; the controller's words when the card is not known.
func maintenanceHold(a *v1alpha1.GPUReservation, v *AssignmentView, c *metav1.Condition, from time.Time, known bool) string {
	if !known || v.ReadableDevice == "" {
		return strings.TrimSuffix(truncateMessage(c.Message), ".") + "."
	}
	// Its end is on line 3 of the card (F9 wording M51-M53).
	card := "Card " + strings.SplitN(v.ReadableDevice, ",", 2)[0]
	switch {
	case c.Reason == v1alpha1.ReasonMaintenanceInProgress:
		return card + " is in maintenance since " + v.MaintenanceFrom + ". Release it and reserve again to get another card."
	case reservation.HoldsPast(a, from):
		return card + " goes into maintenance on " + v.MaintenanceFrom + ". Release it before then."
	}
	return card + " goes into maintenance on " + v.MaintenanceFrom + ". Days cannot go past that date."
}

// day is the unit of Extend and of the Assign form's duration.
const day = 24 * time.Hour

// daysToReach is the fewest whole days that bring end past now; 0 when it
// is already later.
func daysToReach(end, now time.Time) int {
	if end.After(now) {
		return 0
	}
	return int(now.Sub(end)/day) + 1
}

// durationNotAllowedText says why the duration of ga may not grow: its
// level's maximum is now below it (decision 20: it keeps its end date), or
// the controller's DurationAllowed is False; "" when it may, and always for
// an active Lifetime, which never expires.
func durationNotAllowedText(ga *v1alpha1.GPUReservation, timed reservation.Timed) string {
	if reservation.LifetimeActive(ga) {
		return ""
	}
	if timeStored(ga) {
		text := "More time is stored, not granted: the GPU is on a node that is no longer in the pool. The end date stays"
		if poolRemovedHold(ga) != "" {
			return text + "."
		}
		return text + "; the time is granted if the node comes back."
	}
	if ga.Spec.Duration != nil && timed.Maximum > 0 && ga.Spec.Duration.Duration > timed.Maximum {
		return "Your level's maximum was lowered. It keeps its end date; you cannot add days."
	}
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionDurationAllowed); c != nil && c.Status == metav1.ConditionFalse {
		// The controller's verdict when the portal cannot see it.
		return "You cannot add days: " + strings.TrimSuffix(truncateMessage(c.Message), ".") + "."
	}
	return ""
}

// timeStored tells that the controller holds more time than the end date
// shows, because the GPU's node left the pool.
func timeStored(ga *v1alpha1.GPUReservation) bool {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionDurationAllowed)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonNodeLeftPool && ga.Status.ExpiresAt != nil
}

// requestAgainLink is the request form filled from a Failed reservation of a
// user who may deploy in its namespace, by the query parameters the form
// reads: namespace, pool, size or cards, and the duration in whole days when
// it is one. "" for every other state. The form still checks everything: a
// link grants nothing.
func requestAgainLink(a *v1alpha1.GPUReservation, writable bool) string {
	if !writable || a.Status.Phase != v1alpha1.PhaseFailed || !a.DeletionTimestamp.IsZero() {
		return ""
	}
	q := url.Values{fieldNamespace: {a.Namespace}, fieldPool: {a.Spec.Pool}}
	if n, whole := a.Spec.WholeCards(); whole {
		q.Set(fieldCards, strconv.Itoa(int(n)))
	} else {
		q.Set(fieldSize, a.Spec.Memory.String())
	}
	if d := a.Spec.Duration; d != nil && d.Duration >= day && d.Duration%day == 0 {
		q.Set(fieldDays, strconv.Itoa(int(d.Duration/day)))
	}
	return routeAssign + "?" + q.Encode()
}

// statusChip is the word, label colour and pficon glyph of a reservation's
// status chip (design direction A): releasing (deleted, or phase Releasing)
// first, then failed, expired, new or pending (queued too), reserved. The
// words are the page's, mapped here from the phase at render time; the API's
// phases are unchanged (the wording proposal, section 3).
//
// A Failed phase reads Refused when the controller refused the request
// (reject: every reason but a name conflict, event "Reservation refused"),
// Failed for a name conflict or when the reason is not known ("": the
// Admin view's phase filter).
func statusChip(phase v1alpha1.GPUReservationPhase, reason string, expired, deleting bool) (word, class, icon string) {
	switch {
	case deleting || phase == v1alpha1.PhaseReleasing:
		return statusFreeing, "", "in-progress"
	case phase == v1alpha1.PhaseFailed && reason != "" && reason != v1alpha1.ReasonNameConflict:
		return statusRefused, "label-red", "warning-triangle"
	case phase == v1alpha1.PhaseFailed:
		return statusFailed, "label-red", "warning-triangle"
	case expired:
		// The red label of 10a, capitalised here like every status word
		// (decision 37: the stylesheet no longer does it).
		return statusEnding, "label-red", "error-circle-o"
	case phase == "" || phase == v1alpha1.PhasePending:
		// Not placed yet, or queued: one word for the wait.
		return statusWaiting, "label-blue", "in-progress"
	case phase == v1alpha1.PhaseReserved:
		return statusReady, "label-green", "ok"
	}
	// A phase this portal does not know yet: its own word.
	return string(phase), "label-blue", "in-progress"
}

// leftText writes the time left on an "Ends in" chip: "2 d 4 h",
// "1 h 59 min", "6 min", a zero second unit left out.
func leftText(d time.Duration) string {
	unit := func(n time.Duration, name string) string {
		if n == 0 {
			return ""
		}
		return " " + strconv.Itoa(int(n)) + " " + name
	}
	switch {
	case d >= day:
		return strconv.Itoa(int(d/day)) + " d" + unit(d%day/time.Hour, "h")
	case d >= time.Hour:
		return strconv.Itoa(int(d/time.Hour)) + " h" + unit(d%time.Hour/time.Minute, "min")
	case d >= time.Minute:
		return strconv.Itoa(int(d/time.Minute)) + " min"
	}
	return "< 1 min"
}

// daysText writes a duration in days when it is whole days ("30 days",
// "1 day"), else as a duration.
func daysText(d time.Duration) string {
	switch {
	case d == day:
		return "1 day"
	case d > 0 && d%day == 0:
		return strconv.Itoa(int(d/day)) + " days"
	}
	return formatDuration(d)
}

// lifetimeChip sets the kind of a and, for a Lifetime request, the chip of
// its state (design section 5): requested, active, refused (with the
// requester's reason) or approved and waiting. Until active it runs as Timed
// to its expiry.
func (v *AssignmentView) lifetimeChip(a *v1alpha1.GPUReservation) {
	v.Kind = string(v1alpha1.KindTimed)
	if a.Spec.Kind != v1alpha1.KindLifetime {
		return
	}
	v.Kind = string(v1alpha1.KindLifetime)
	until := cmp.Or(v.ExpiresText, "its expiry")
	ap := a.Spec.Approval
	switch {
	case reservation.LifetimeActive(a):
		// A kind, not a state: the Kind chip says it, and no second chip
		// (decision 42). The administrator's panel says who approved it.
		v.Lifetime, v.LifetimeText = true, "approved"
		if ap.By != "" {
			v.LifetimeText += " by " + ap.By
		}
		if c := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionLifetime); c != nil && !c.LastTransitionTime.IsZero() {
			v.LifetimeText += " on " + c.LastTransitionTime.UTC().Format(timeFormat)
		}
	case ap == nil:
		v.Chip, v.ChipClass = chipAwaitingApproval, "label-blue"
		v.ChipNote, v.EndsSaid = "Your timed reservation ends "+until+" unless an administrator approves.", true
	case ap.Decision == v1alpha1.DecisionRefused:
		// Refused, it is a Timed reservation: the administrator's chip
		// carries the reason, in no alarm colour; a decision is final
		// (decision 25), so the note says how to ask again. The user's card
		// says it in one grey note, never a red "refused" (F15 b).
		v.Kind = string(v1alpha1.KindTimed)
		reason := strings.TrimSuffix(ap.Reason, ".")
		v.Chip, v.ChipClass = "Lifetime refused: "+reason, ""
		v.ChipNote = "A refusal is final for this reservation: to ask again, make a new reservation."
		v.RefusedNote = refusedNote(a.Spec.Duration, v.ExpiresText, reason)
	default:
		v.Chip, v.ChipClass = "Lifetime approved: waiting for room", "label-orange"
		v.ChipNote, v.EndsSaid = "Ends "+until+" unless the team's Lifetime limit frees room first.", true
		if c := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionLifetime); c != nil && c.Reason != v1alpha1.ReasonOverLifetimeLimit {
			// Approved but held by another rule: the controller's words.
			v.Chip = "Lifetime approved: not active yet"
			v.ChipNote = "Ends " + until + " for now: " + truncateMessage(c.Message)
		}
	}
	if why := poolRemovedHold(a); why != "" && !v.Lifetime && v.Kind == string(v1alpha1.KindLifetime) {
		if ap != nil {
			v.Chip = "Lifetime approved: not possible"
		}
		v.ChipNote = "Ends " + until + ": it cannot become a Lifetime, " + why + "."
	}
}

// refusedNote is the grey note of a refused Lifetime request on the user's
// card (F15 b): "Kept as a normal 3-day reservation (ends <date>). Reason:
// <the administrator's words>. To ask again, make a new reservation." The
// days only when the duration is whole days, the end only when it is set.
func refusedNote(d *metav1.Duration, ends, reason string) string {
	kept := "Kept as a normal reservation"
	if d != nil && d.Duration >= day && d.Duration%day == 0 {
		kept = fmt.Sprintf("Kept as a normal %d-day reservation", d.Duration/day)
	}
	if ends != "" {
		kept += " (ends " + ends + ")"
	}
	kept += "."
	if reason != "" {
		kept += " Reason: " + reason + "."
	}
	return kept + " To ask again, make a new reservation."
}

// podManifest is the snippet of a Pod that uses the claim: the claim is
// referenced by name, as every consumer must.
func podManifest(ns, claim string) string {
	return `apiVersion: v1
kind: Pod
metadata:
  name: gpu-workload
  namespace: ` + ns + `
spec:
  resourceClaims:
    - name: gpu
      resourceClaimName: ` + claim + `
  containers:
    - name: main
      image: <your image>
      resources:
        claims:
          - name: gpu
`
}

// namespaceReads is what My reservations reads for the namespaces of one
// request, keyed by namespace name.
type namespaceReads struct {
	namespaces      map[string]*corev1.Namespace
	reservations    map[string][]v1alpha1.GPUReservation
	reservationsErr map[string]error
	// idle are the idle settings of the policy parameters, idleKnown
	// whether they could be read (round 8: the expected release).
	idle      usage.Settings
	idleKnown bool
}

// listedNamespace is a namespace of the user with whether the user may list
// its GPUReservations.
type listedNamespace struct {
	Namespace
	canList bool
}

// readNamespaces reads the namespace and, where canList (the user may list
// them), the GPUReservations of each of list: per namespace when they are
// few, else one list of each kind for all of them (as the Admin view does, namespaceGetMax), so the API calls of the
// page do not grow with the namespaces. A failure is logged here and shown on
// each namespace it concerns through the error maps. An unreadable namespace
// shows no known maximum duration.
func (s *Server) readNamespaces(ctx context.Context, list []listedNamespace) *namespaceReads {
	r := &namespaceReads{
		namespaces:      map[string]*corev1.Namespace{},
		reservations:    map[string][]v1alpha1.GPUReservation{},
		reservationsErr: map[string]error{},
	}
	if len(list) <= namespaceGetMax {
		for _, n := range list {
			s.readNamespace(ctx, r, n.Name, n.canList)
		}
		return r
	}
	// Many: the lists cover every namespace; keep the user's.
	listed := map[string]bool{}
	reserved := map[string]bool{}
	for _, n := range list {
		listed[n.Name], reserved[n.Name] = true, n.canList
	}
	all := s.clusterListings(ctx)
	for i := range all.namespaces {
		if listed[all.namespaces[i].Name] {
			r.namespaces[all.namespaces[i].Name] = &all.namespaces[i]
		}
	}
	for i := range all.reservations {
		if ns := all.reservations[i].Namespace; reserved[ns] {
			r.reservations[ns] = append(r.reservations[ns], all.reservations[i])
		}
	}
	gErr := all.reservationsErr
	for _, n := range list {
		r.reservationsErr[n.Name] = gErr
	}
	return r
}

// clusterListings are the cluster-wide lists the namespace pages share above
// namespaceGetMax namespaces. Read only: every page filters them for its user.
type clusterListings struct {
	namespaces      []corev1.Namespace
	reservations    []v1alpha1.GPUReservation
	reservationsErr error
}

// listingCache holds the last cluster-wide lists, as historyCache holds the
// history: one entry, reused for the SAR cache TTL by every page, the mutex
// held across the read so that concurrent pages share one read. The trade is
// bytes for calls: the cache holds every namespace's assignments
// for that long. A failed read is not kept; a write drops it (mutating).
type listingCache struct {
	mu    sync.Mutex
	at    time.Time
	valid bool
	lists clusterListings
}

// dropListings forgets the cached lists, after a write, so that the next page
// shows it.
func (s *Server) dropListings() {
	s.listings.mu.Lock()
	s.listings.valid = false
	s.listings.mu.Unlock()
}

// clusterListings lists the namespaces and the
// GPUReservations of the cluster, reused for the SAR cache TTL. A failure is
// logged and returned in the error fields; an unreadable namespace list
// leaves the maximum durations unknown.
func (s *Server) clusterListings(ctx context.Context) clusterListings {
	c := &s.listings
	c.mu.Lock()
	defer c.mu.Unlock()
	if now := s.now(); c.valid && !now.Before(c.at) && now.Sub(c.at) < s.cfg.SARCacheTTL {
		return c.lists
	}
	var l clusterListings
	var nss corev1.NamespaceList
	failed := false
	if err := s.kube.List(ctx, &nss); err != nil {
		s.log.Warn("listing the namespaces failed; the default maximum duration is shown", "error", err)
		failed = true
	}
	l.namespaces = nss.Items
	var gs v1alpha1.GPUReservationList
	if l.reservationsErr = s.kube.List(ctx, &gs); l.reservationsErr != nil {
		s.log.Error("listing the namespaces' assignments failed", "error", l.reservationsErr)
		failed = true
	}
	l.reservations = gs.Items
	if !failed {
		c.at, c.valid, c.lists = s.now(), true, l
	}
	return l
}

// readNamespace reads one namespace into r: the object and, when
// wantReservations, its assignments, each by its own call.
func (s *Server) readNamespace(ctx context.Context, r *namespaceReads, name string, wantReservations bool) {
	in := client.InNamespace(name)
	var obj corev1.Namespace
	if err := s.kube.Get(ctx, client.ObjectKey{Name: name}, &obj); err != nil {
		s.log.Warn("reading a namespace failed; the default maximum duration is shown", "namespace", name, "error", err)
	} else {
		r.namespaces[name] = &obj
	}
	if !wantReservations {
		return
	}
	var gs v1alpha1.GPUReservationList
	if err := s.kube.List(ctx, &gs, in); err != nil {
		s.log.Error("listing a namespace's assignments failed", "namespace", name, "error", err)
		r.reservationsErr[name] = err
	}
	for i := range gs.Items {
		// A reader that ignores the namespace.
		if gs.Items[i].Namespace == name {
			r.reservations[name] = append(r.reservations[name], gs.Items[i])
		}
	}
}

// namespaceView shows one of the user's namespaces (one UserNamespaces
// lists, so the user may at least list pods there): its assignments when
// canList (the user may list GPUReservations there), as
// reads holds them. cat names the pools and devices; the caller builds it
// once per request.
func (s *Server) namespaceView(n listedNamespace, levels levelSettings, cat *pools.Catalog, reads *namespaceReads) NamespaceView {
	lv := levels.of(reads.namespaces[n.Name])
	level, timed := lv.name, lv.timed
	v := NamespaceView{Name: n.Name, Writable: n.Writable, Assignments: []AssignmentView{}, MaxDuration: limitText(timed.Maximum), Level: level, lvl: lv}
	if lv.unreadable {
		v.LevelsProblem = textLevelsUnreadable
	}
	if !n.canList {
		v.AssignmentsHidden = true
		return v
	}
	if reads.reservationsErr[n.Name] != nil {
		v.Problem = "The reservations of this namespace cannot be read now."
		return v
	}
	now := s.now()
	list := reads.reservations[n.Name]
	for i := range list {
		a := s.assignmentView(&list[i], n.Writable, timed, now, cat)
		a.setDurationFrom(lv.from)
		expectedRelease(&a, reads.idle, reads.idleKnown)
		v.Assignments = append(v.Assignments, a)
	}
	slices.SortFunc(v.Assignments, func(a, b AssignmentView) int { return strings.Compare(a.Name, b.Name) })
	return v
}

// userNamespaces returns the user's namespaces for a read page, or writes
// the error response.
func (s *Server) userNamespaces(w http.ResponseWriter, r *http.Request, id auth.Identity) ([]Namespace, bool) {
	l, ok := s.userListing(w, r, id)
	return l.Namespaces, ok
}

// userListing is userNamespaces with the cap and the team label keys of the
// listing.
func (s *Server) userListing(w http.ResponseWriter, r *http.Request, id auth.Identity) (Listing, bool) {
	l, err := s.namespaces.UserListing(r.Context(), id)
	if err != nil {
		s.log.Error("namespace listing failed", "user", id.User, "error", err)
		s.refuseUnavailable(w, r)
		return Listing{}, false
	}
	return l, true
}

// namespacesPage is the data of My reservations.
type namespacesPage struct {
	Notices []reservationNotice
	// OlderNotices is how many more there are than shown.
	OlderNotices int
	Namespaces   []NamespaceView
	// AnyWritable tells whether the user may request a GPU somewhere.
	AnyWritable bool
	// Releases are the reservations with a release for inactivity
	// scheduled, warned again at the top of the page.
	Releases []AssignmentView
	// NoTeamFound names, in the empty state, the namespaces found without
	// a team ("explore-x, explore-y"); "" when none.
	NoTeamFound string
	// ReviewCap is the cap of the listing when it was hit, else 0: the page
	// says that only that many namespaces were checked (decision 44).
	ReviewCap int
	// Placing tells that a reservation is being placed or released: the page
	// refreshes itself every 5 s and says so. Waiting tells that one is on
	// a waiting list, for hours or days: every 30 s then. The refresh names
	// a URL that differs each time (Live, the seconds now) with the first
	// such row's anchor (LiveAnchor): a refresh on the page's own URL with
	// a fragment only jumps to the anchor and never asks the server.
	Placing, Waiting bool
	Live             int64
	LiveAnchor       string
	// FiguresAsOf is when the quota figures were read, said once per page.
	FiguresAsOf string
}

type reservationNotice struct {
	Namespace, Name, Text string
	at                    time.Time
}

// maxNotices is how many notices My reservations shows: they stand above the
// reservations.
const maxNotices = 10

// Use only the namespace reads authorized for this page. Markers describe
// past events, not current state or the outcome of a webhook delivery.
func (page *namespacesPage) addReservationNotices(n listedNamespace, reads *namespaceReads, now time.Time) {
	if !n.canList || reads.reservationsErr[n.Name] != nil {
		return
	}
	for i := range reads.reservations[n.Name] {
		r := &reads.reservations[n.Name][i]
		if r.Namespace != n.Name {
			continue
		}
		for _, marker := range r.Status.Notified {
			if text, at := reservationNoticeText(marker, &r.Status, now); text != "" {
				page.Notices = append(page.Notices, reservationNotice{Namespace: n.Name, Name: r.Name, Text: text, at: at})
			}
		}
	}
}

// limitNotices keeps the newest notices, the newest date first.
func (page *namespacesPage) limitNotices() {
	slices.SortStableFunc(page.Notices, func(a, b reservationNotice) int { return b.at.Compare(a.at) })
	if more := len(page.Notices) - maxNotices; more > 0 {
		page.Notices, page.OlderNotices = page.Notices[:maxNotices], more
	}
}

// reservationNoticeText is "" for an expiry warning whose date has passed or
// is no longer the reservation's end.
func reservationNoticeText(marker string, st *v1alpha1.GPUReservationStatus, now time.Time) (string, time.Time) {
	if marker == "served" {
		var at time.Time
		if st.ReservedAt != nil {
			at = st.ReservedAt.Time
		}
		return "The waiting request received a GPU.", at
	}
	kind, stamp, ok := strings.Cut(marker, "@")
	if !ok {
		return "", time.Time{}
	}
	at, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return "", time.Time{}
	}
	when := at.UTC().Format(time.DateTime) + " UTC"
	switch kind {
	case "expiry_soon":
		if st.ExpiresAt == nil || !st.ExpiresAt.Time.Equal(at) || !now.Before(at) {
			return "", time.Time{}
		}
		return "Expiry warning: the reservation ends at " + when + ".", at
	case "stop_time":
		return "The pods still using the GPU were stopped at " + when + ".", at
	case "idle":
		return "Inactivity was detected starting at " + when + ".", at
	default:
		return "", time.Time{}
	}
}

func (s *Server) handleNamespacesPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	if !s.namespacesLimiter.allow(id.Key()) {
		s.log.Info("My reservations rate limit exceeded", "user", id.User)
		retry := strconv.Itoa(namespacesReadRetryAfter)
		w.Header().Set("Retry-After", retry)
		s.refuse(w, r, refusal{code: http.StatusTooManyRequests, plain: "too many requests", title: "Too many requests",
			text: "Too many reloads. Wait " + retry + " seconds and try again."})
		return
	}
	rng, asked, ok := chartRange(r)
	if !ok {
		s.refuseRange(w, r)
		return
	}
	l, ok := s.userListing(w, r, id)
	if !ok {
		return
	}
	keys := l.Keys
	list := l.Namespaces
	// The parameters are parsed once for every namespace of the page.
	params, paramsErr := s.readParams(r.Context())
	levels := s.levelSettingsOf(params, paramsErr)
	// One cached inventory view: the names, and every reservation for the
	// activity source's state.
	var cat *pools.Catalog
	var everyReservation []v1alpha1.GPUReservation
	if inv, err := s.inventory.View(r.Context(), false); err != nil {
		s.log.Warn("inventory unavailable; pools and devices are shown by their raw names", "error", err)
	} else {
		cat, everyReservation = inv.catalog, inv.reservations
	}
	page := &namespacesPage{Namespaces: []NamespaceView{}}
	if l.Capped {
		page.ReviewCap = MaxReviewedNamespaces
	}
	listed := make([]listedNamespace, len(list))
	for i, n := range list {
		listed[i] = listedNamespace{n, s.canListAssignments(r, id, n.Name)}
	}
	reads := s.readNamespaces(r.Context(), listed)
	if params != nil {
		reads.idle, _ = idleSettingsOf(params)
		reads.idleKnown = true
	}
	// A namespace without a team is one quiet row after the others, with
	// the reservations it still holds (its label was removed) and their
	// Release only (decision 44).
	var noTeam []NamespaceView
	teamed := 0
	for _, n := range listed {
		v := s.namespaceView(n, levels, cat, reads)
		page.addReservationNotices(n, reads, s.now())
		if n.NoTeam {
			v.NoTeamYet = true
			noTeam = append(noTeam, v)
			continue
		}
		teamed++
		page.Namespaces = append(page.Namespaces, v)
		page.AnyWritable = page.AnyWritable || n.Writable
		v.proposeDays(r.URL.Query())
		for _, a := range v.Assignments {
			if a.InFlight && page.LiveAnchor == "" {
				page.Live, page.LiveAnchor = s.now().Unix(), a.Anchor
			}
			page.Placing = page.Placing || a.Placing
			page.Waiting = page.Waiting || (a.InFlight && !a.Placing)
			if a.Usage != nil && a.Usage.Banner != "" {
				page.Releases = append(page.Releases, a)
			}
		}
	}
	page.limitNotices()
	if page.AnyWritable {
		s.addTeams(r.Context(), page.Namespaces, keys)
		for _, v := range page.Namespaces {
			if page.FiguresAsOf = v.PoolsAsOf; page.FiguresAsOf != "" {
				break
			}
		}
	}
	sayActivitySourceDown(page.Namespaces, everyReservation)
	s.addCharts(r.Context(), page.Namespaces, reads, rng, asked, params, cat)
	s.addPast(r.Context(), page.Namespaces, cat, keys)
	// Without a namespace with a team, the empty state names the others.
	switch {
	case teamed > 0:
		page.Namespaces = append(page.Namespaces, noTeam...)
	case len(noTeam) > 0:
		names := make([]string, len(noTeam))
		for i, v := range noTeam {
			names[i] = v.Name
		}
		page.NoTeamFound = strings.Join(names, ", ")
	}
	data := s.basePage(r, id, "namespaces")
	if page.AnyWritable {
		tok, err := s.csrf.Token(w, r, id)
		if err != nil {
			s.log.Error("issuing a CSRF token failed", "error", err)
			s.refuseInternal(w, r)
			return
		}
		data.CSRF = tok
	}
	data.NS, data.Live = page, s.pageVersion(r, id)
	s.render(w, r, "namespaces", data)
}

// addTeams sets the team of each namespace the user may write, and the
// team's limit in each pool. Membership is "may write" (the user may act
// there); a read-only namespace gets no team view. The team's other
// namespaces are not shown (F9 wording, Q5: Billing has the team's use per
// namespace). A failure leaves the views without it.
func (s *Server) addTeams(ctx context.Context, views []NamespaceView, keys teams.Keys) {
	// keys are those the user's listing was made under (the namespaces on
	// the page all have a team under them), and the labelled namespaces are
	// the listing's own (cached for the access cache's TTL): nothing is read
	// twice.
	metas, err := s.namespaces.TeamNamespaces(ctx, keys)
	if err != nil {
		s.log.Warn("listing the namespaces failed; the team view is not shown", "error", err)
		return
	}
	snap := teams.Resolve(keys, metas)
	reads := teamReads{ctx: ctx, s: s}
	for i := range views {
		v := &views[i]
		if !v.Writable {
			continue
		}
		m, ok := snap.Of(v.Name)
		if !ok {
			v.NoTeam = textNoTeam(v.Name)
			continue
		}
		v.Team, v.Organisation = m.Team, m.Org
		if v.lvl.none() {
			v.NoLevel = textNoLevel
		}
		v.Pools, v.PoolsAsOf, v.PoolsProblem = reads.pools(v.Name, m.Team, snap, v.lvl.rank)
		for i := range v.Assignments {
			a := &v.Assignments[i]
			if j := slices.IndexFunc(v.Pools, func(p TeamPoolView) bool { return p.Pool == a.Pool }); j >= 0 {
				a.LifetimeNote = v.Pools[j].lifetimeNote()
			}
			if v.NoLevel != "" {
				a.RequestAgain = "" // as "Reserve here": the form takes no request there
			}
		}
	}
}

// assignmentsResponse is GET /api/v1/namespaces/{namespace}/assignments.
type assignmentsResponse = NamespaceView

func (s *Server) handleAssignmentsAPI(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	ns := r.PathValue("namespace")
	list, ok := s.userNamespaces(w, r, id)
	if !ok {
		return
	}
	// A namespace the user has no access to is not found: its name is not
	// confirmed.
	i := slices.IndexFunc(list, func(n Namespace) bool { return n.Name == ns })
	if len(validation.IsDNS1123Label(ns)) > 0 || i < 0 {
		s.refuseNotFound(w, r)
		return
	}
	one := []listedNamespace{{list[i], s.canListAssignments(r, id, ns)}}
	v := s.namespaceView(one[0], s.levelSettingsOf(s.readParams(r.Context())), s.catalog(r.Context()), s.readNamespaces(r.Context(), one))
	v.NoTeamYet = list[i].NoTeam
	writeJSON(w, assignmentsResponse(v))
}

// canListAssignments reports whether the user may list the GPUReservations
// of ns (cached access review: a read page). A failed review counts as no.
func (s *Server) canListAssignments(r *http.Request, id auth.Identity, ns string) bool {
	ok, err := s.checker.Can(r.Context(), id, verbList, auth.APIGroup, resourceAssignments, ns, "")
	if err != nil {
		s.log.Warn("access review failed; the assignments are not shown", "user", id.User, "namespace", ns, "error", err)
		return false
	}
	return ok
}

// basePage is the page data every page shares.
func (s *Server) basePage(r *http.Request, id auth.Identity, active string) pageData {
	admin, err := s.checker.IsAdmin(r.Context(), id)
	if err != nil {
		// Treated as not an administrator.
		s.log.Warn("admin check failed", "user", id.User, "error", err)
	}
	return pageData{User: id.User, Admin: admin, Active: active, CacheSeconds: int(InventoryCacheTTL.Seconds())}
}

// replaceName replaces name in s by title where name stands alone: not part
// of a longer name (a team "ml-a100-lab", a pool "a100-mig"). A name is made
// of lower-case letters, digits, '-' and '.', so a '.' that ends a sentence
// still closes it.
func replaceName(s, name, title string) string {
	isName := func(b byte) bool { return b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '-' || b == '.' }
	var out strings.Builder
	for {
		i := strings.Index(s, name)
		if i < 0 {
			break
		}
		end := i + len(name)
		openOK := i == 0 || !isName(s[i-1])
		closeOK := end == len(s) || !isName(s[end]) ||
			(s[end] == '.' && (end+1 == len(s) || !isName(s[end+1])))
		out.WriteString(s[:i])
		if openOK && closeOK {
			out.WriteString(title)
		} else {
			out.WriteString(name)
		}
		s = s[end:]
	}
	out.WriteString(s)
	return out.String()
}

// poolTitler is the DeviceClass name and the title of every listed pool, read
// once for several sentences (poolTitles).
type poolTitler [][2]string

// poolTitles reads the names and titles of cat's pools; none without a
// catalog.
func poolTitles(cat *pools.Catalog) poolTitler {
	if cat == nil {
		return nil
	}
	ps := cat.Pools()
	t := make(poolTitler, len(ps))
	for i, p := range ps {
		t[i] = [2]string{p.Name, readableName(p.Title)}
	}
	return t
}

// of is s with the DeviceClass name of every listed pool replaced by the
// pool's title (F15 c): the controller's words name a pool by its object
// name.
func (t poolTitler) of(s string) string {
	for _, p := range t {
		s = replaceName(s, p[0], p[1])
	}
	return s
}
