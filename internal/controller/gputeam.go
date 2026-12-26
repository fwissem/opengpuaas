package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// TeamPublisher writes the status of every existing GPUTeam: the namespaces
// of the team, their true count, the organisations and the conditions. It
// runs on the leader only, with the debounce and the resync of the sizes
// publisher (runDebounced is shared), and is triggered by Namespace, GPUTeam
// and parameter ConfigMap events. It creates no GPUTeam and never writes a
// spec.
//
// It also owns the settings read live from the parameter ConfigMap through
// the manager's cache (CacheOptions holds that one object; the controller's
// Role allows list and watch on that name only): the team, organisation and
// level keys, newPoolsDefault, the service levels with their Timed durations,
// and idleThreshold. A value that is not valid keeps the last valid
// one. With --policy-params set there are no default keys: until valid ones
// have been read, Keys reports false and nothing is published.
type TeamPublisher struct {
	reader client.Reader // the manager's cache: Namespaces, GPUTeams and the parameter ConfigMap
	writer client.Client
	cache  cache.Cache // the manager's cache, for the event handlers
	// params is the parameter ConfigMap; the zero name (no --policy-params)
	// keeps the default keys.
	params types.NamespacedName
	// pools are the listed pools (--pools), whose usage the status gives.
	pools []string
	// managed are those of pools with a GPUPoolClass (--managed-pools).
	managed []string
	// noReservationQuota, tests only, keeps no reservation quota (decision
	// 70): envtest runs no quota controller, and the API server refuses
	// every create that a quota without a status counts.
	noReservationQuota bool
	// measuresIdle is true when an activity source reads idleThreshold;
	// without one a bad value is not worth an error in the log.
	measuresIdle bool

	// settings is nil until valid keys have been read (never with no ConfigMap).
	settings atomic.Pointer[Settings]
	// refusedTTLOverride, in nanoseconds, replaces RefusedTTL in Settings
	// when not zero: tests only, below the setting's minimum of one minute.
	refusedTTLOverride atomic.Int64
	// limit and orgLimit are how many namespaces and organisations the status
	// lists; variables so that a test need not create 1024 namespaces.
	limit, orgLimit atomic.Int32
	// readMu serialises readSettings, which the team publisher and, through
	// NewPoolsDefault, the sizes publisher both call; it guards badKeys,
	// badDefault, badLevelKey, badLevels, badIdle, badRelease,
	// badReleaseDelay, badRetention, badMIG, badCreations, badStock,
	// badRefusedTTL, badStopGrace, badWaiting, badPause, badDurationFrom,
	// badNoticeEvents, badNoticeHours, badSwitch and badProfiles (the last invalid values logged, so each is
	// logged once) and the keys-changed notification.
	readMu                                               sync.Mutex
	badKeys, badDefault, badLevelKey, badLevels, badIdle string
	badRelease, badReleaseDelay, badRetention, badMIG    string
	badCreations, badStock, badRefusedTTL, badStopGrace  string
	badWaiting, badPause, badDurationFrom, badSwitch     string
	badNoticeEvents, badNoticeHours                      string
	badProfiles                                          string
	// currency is billingCurrency as last read, valid or not: prices can wait
	// for its next value (liveCurrency).
	currency string
	// prices is the publisher of the pools' prices, whose lock and guards the
	// applied discounts share (writeTeamStatus).
	prices *SizesPublisher
	// settingChanged, when set, is called after a change of a setting the
	// sizes publisher reads is stored: the MIG setting (it rewrites the
	// GPUPool conditions) and the GPU stack switch (decision 90).
	settingChanged func()
	// recorder emits the Warning about an old whole-card key; nil: no event.
	// oldKeysLogged is the last set of such keys warned of (under readMu).
	recorder      record.EventRecorder
	oldKeysLogged string
	// presence reports whether the parameter ConfigMap exists (under readMu).
	presence paramsPresence

	debounce, resync, retryMax time.Duration
	trigger                    chan struct{}
	// keysChanged receives an event when the keys change (the first valid
	// read included); the reconciler maps it to every GPUReservation. One
	// pending event stands for any number of changes.
	keysChanged chan event.GenericEvent
	// ready is closed once the first read of the keys has been attempted;
	// until then the reconciler leaves every GPUReservation as it is.
	ready chan struct{}
}

// Settings are the live settings of the parameter ConfigMap the controller
// uses.
type Settings struct {
	// Keys are the team, organisation and level label keys. The level key
	// is read apart from the other two (parseLevelKey), so that an invalid
	// one stops only what depends on the level.
	Keys teams.Keys
	// NewPoolsDefault is the default of a GPUPool the controller creates.
	NewPoolsDefault bool
	// Levels are the service levels, lowest first, and Reservation their
	// Timed durations; nil until valid ones are read. The levels open the
	// pools (pools.ForTeam); the maximum of a level bounds admission and
	// every extension (7k2).
	Levels      teams.Levels
	Reservation reservation.Settings
	// Idle are the idle settings: the threshold that flags a reservation
	// idle (the key idleThreshold) and its release (idleRelease,
	// idleReleaseDelay).
	Idle usage.Settings
	// RetentionMonths is how many months after the month of its last
	// interval an ended billing record is kept (the key
	// billingRetentionMonths).
	RetentionMonths int
	// CreationsPerHour is how many reservations a namespace may create per
	// rolling hour, 0 no limit (the key reservationCreationsPerHour).
	CreationsPerHour int
	// ReservationsPerNamespace is how many reservations a namespace may
	// hold, 0 no limit (the key reservationsPerNamespace), and RefusedTTL
	// how long after its refusal a reservation refused for good is deleted
	// (refusedReservationTTL): the stock of reservations (F3).
	ReservationsPerNamespace int
	RefusedTTL               time.Duration
	// WaitingPerTeam is how many requests of one team may wait on the
	// waiting lists of one pool, 0 no count limit (the key waitingPerTeam,
	// decision 80).
	WaitingPerTeam int
	// MIGMode is the cluster's MIG setting, Static or Dynamic (the keys
	// migMode and migTechnologyPreviewAcknowledged): it only holds new
	// placements on pools whose driver disagrees (migGate).
	MIGMode inventory.Mode
	// StopGracePeriod caps the grace period of a pod stopped at a stop date
	// (the key stopGracePeriod, F4).
	StopGracePeriod time.Duration
	// PauseWhileCardUnhealthy pauses the billing of a hold while its card is
	// unhealthy (the key billingPauseWhileCardUnhealthy), and
	// DurationFromReserved counts the duration from the first hold
	// (reservationDurationFrom Reserved): decision 85, both off until the first settings read.
	PauseWhileCardUnhealthy, DurationFromReserved bool
	// NotificationEvents is the immutable set of opted-in reservation
	// notices. ExpiryNoticeHours is the lead before the reservation expires.
	NotificationEvents []string
	// notificationPolicyUID pins test notices to this settings snapshot.
	notificationPolicyUID string
	ExpiryNoticeHours     int
	// SwitchGPUStack lets the sizes publisher switch the GPU stack of the
	// nodes outside OpenGPUaaS (the key switchGPUStack, decision 90); off by
	// default.
	SwitchGPUStack bool
	// OpenShiftAIProfiles lets the controller keep an OpenShift AI hardware
	// profile per marked reservation (the key openShiftAIProfiles, decision
	// 102); switched off, every profile is disabled. Off by default.
	OpenShiftAIProfiles bool
}

// levelOf is the service level of a namespace with these labels under the
// level key in force: "" when it has none or no level key is set.
func (s Settings) levelOf(labels map[string]string) string {
	return s.Keys.LevelOf(labels)
}

// NewTeamPublisher builds the publisher. c must cache the parameter ConfigMap
// (CacheOptions with the same params).
func NewTeamPublisher(c cache.Cache, writer client.Client, params types.NamespacedName) *TeamPublisher {
	p := &TeamPublisher{
		reader:   c,
		cache:    c,
		writer:   writer,
		params:   params,
		debounce: sizesDebounce,
		resync:   sizesResync,
		retryMax: sizesRetryMax,
		trigger:  make(chan struct{}, 1),
		presence: paramsPresence{gauge: policyParamsPresent},
		prices:   &SizesPublisher{now: time.Now}, // the controller's own replaces it (SetupWithManager)

		keysChanged: make(chan event.GenericEvent, 1),
		ready:       make(chan struct{}),
	}
	p.limit.Store(v1alpha1.MaxTeamNamespaces)
	p.orgLimit.Store(v1alpha1.MaxTeamOrganisations)
	if params.Name == "" {
		p.settings.Store(&Settings{
			Keys:            teams.Keys{Team: teams.DefaultTeamKey, Level: teams.DefaultLevelKey},
			NewPoolsDefault: true, Levels: teams.DefaultLevels(),
			Idle: usage.DefaultSettings(), RetentionMonths: billing.DefaultRetentionMonths, MIGMode: inventory.ModeStatic,
			CreationsPerHour:         reservation.DefaultCreationsPerHour,
			ReservationsPerNamespace: reservation.DefaultReservationsPerNamespace,
			RefusedTTL:               reservation.DefaultRefusedReservationTTL,
			StopGracePeriod:          DefaultStopGracePeriod,
			ExpiryNoticeHours:        defaultExpiryNoticeHours,
		})
	}
	return p
}

// Keys returns the keys in force: the last valid ones read from the
// parameter ConfigMap. False: none has been read yet, or none was ever valid.
func (p *TeamPublisher) Keys() (teams.Keys, bool) {
	s, ok := p.inForce()
	return s.Keys, ok
}

// inForce returns the settings in force in one read, so that the keys and
// the levels come from one version; false as Keys.
func (p *TeamPublisher) inForce() (Settings, bool) {
	if p == nil {
		return Settings{}, false // no publisher: no keys, so nothing is admitted or renewed
	}
	if s := p.settings.Load(); s != nil {
		return *s, true
	}
	return Settings{}, false
}

// Settings returns the settings in force without reading the ConfigMap
// again: the last valid ones, or the defaults (newPoolsDefault true) before
// any was read, with the idle release off: nothing is released until a
// valid idleRelease (or none, which means On) has been read.
func (p *TeamPublisher) Settings() Settings {
	s := Settings{NewPoolsDefault: true, Idle: idleBeforeRead(), RetentionMonths: billing.DefaultRetentionMonths,
		MIGMode: inventory.ModeStatic, CreationsPerHour: reservation.DefaultCreationsPerHour,
		ReservationsPerNamespace: reservation.DefaultReservationsPerNamespace, RefusedTTL: reservation.DefaultRefusedReservationTTL,
		StopGracePeriod: DefaultStopGracePeriod, ExpiryNoticeHours: defaultExpiryNoticeHours}
	if p == nil {
		return s
	}
	if stored := p.settings.Load(); stored != nil {
		s = *stored
	}
	if d := p.refusedTTLOverride.Load(); d > 0 {
		s.RefusedTTL = time.Duration(d)
	}
	return s
}

// idleBeforeRead are the idle settings before the parameters have been read:
// the defaults with the release off (fail safe).
func idleBeforeRead() usage.Settings {
	s := usage.DefaultSettings()
	s.Release = false
	return s
}

// Ready reports whether the first read of the keys has been attempted (Start).
// No publisher has nothing to wait for.
func (p *TeamPublisher) Ready() bool {
	if p == nil {
		return true
	}
	select {
	case <-p.ready:
		return true
	default:
		return false
	}
}

// NewPoolsDefault returns the setting newPoolsDefault after reading it again,
// so that a pool created now follows the ConfigMap as it is: the last valid
// value, true when the key is absent. False as the second result: no valid
// settings have been stored yet, so the caller must not create a pool (its
// default would never be rewritten).
func (p *TeamPublisher) NewPoolsDefault(ctx context.Context) (value, ok bool) {
	p.readSettings(ctx)
	if s := p.settings.Load(); s != nil {
		return s.NewPoolsDefault, true
	}
	return false, false
}

// Notify asks for a publication; requests made while one is pending merge.
func (p *TeamPublisher) Notify() {
	select {
	case p.trigger <- struct{}{}:
	default:
	}
}

// watch makes the changes that can change a status trigger a publication: a
// namespace's labels, a GPUTeam's spec (not its status, which this publisher
// writes) and the parameter ConfigMap.
func (p *TeamPublisher) watch(ctx context.Context) {
	notify := func(any) { p.Notify() }
	w := informerWatch{cache: p.cache, timeout: informerTimeout, resync: p.resync}
	add := func(obj client.Object, role string, h toolscache.ResourceEventHandler) {
		_ = w.add(ctx, obj, role, h) // logged by add
	}
	add(&corev1.Namespace{}, "ClusterRole opengpuaas-controller", toolscache.ResourceEventHandlerFuncs{
		AddFunc: notify, DeleteFunc: notify,
		UpdateFunc: func(o, n any) {
			if !equality.Semantic.DeepEqual(o.(*corev1.Namespace).Labels, n.(*corev1.Namespace).Labels) {
				p.Notify()
			}
		},
	})
	add(&v1alpha1.GPUTeam{}, "ClusterRole opengpuaas-controller", toolscache.ResourceEventHandlerFuncs{
		AddFunc: notify, DeleteFunc: notify,
		UpdateFunc: func(o, n any) {
			if o.(*v1alpha1.GPUTeam).Generation != n.(*v1alpha1.GPUTeam).Generation {
				p.Notify()
			}
		},
	})
	// The usage: claims coming and going (a holding starts and ends with its
	// claim), a pool's default or teamQuota changing.
	add(&resourcev1.ResourceClaim{}, "ClusterRole opengpuaas-controller",
		toolscache.ResourceEventHandlerFuncs{AddFunc: notify, DeleteFunc: notify})
	add(&v1alpha1.GPUPool{}, "ClusterRole opengpuaas-controller", toolscache.ResourceEventHandlerFuncs{
		AddFunc: notify, DeleteFunc: notify,
		UpdateFunc: func(o, n any) {
			op, ook := o.(*v1alpha1.GPUPool)
			np, nok := n.(*v1alpha1.GPUPool)
			if !ook || !nok || op.Generation != np.Generation {
				p.Notify()
			}
		},
	})
	if !p.noReservationQuota {
		// The reservation quotas (decision 70): one deleted or edited by
		// someone else is written again. Not their status, which the API
		// server rewrites on every reservation create.
		add(&corev1.ResourceQuota{}, "ClusterRole opengpuaas-controller", toolscache.ResourceEventHandlerFuncs{
			DeleteFunc: notify,
			UpdateFunc: func(o, n any) {
				oq, ook := o.(*corev1.ResourceQuota)
				nq, nok := n.(*corev1.ResourceQuota)
				if !ook || !nok || !equality.Semantic.DeepEqual(oq.Spec, nq.Spec) || !maps.Equal(oq.Labels, nq.Labels) {
					p.Notify()
				}
			},
		})
	}
	if p.params.Name == "" {
		return
	}
	add(&corev1.ConfigMap{}, "Role opengpuaas-controller-policy-params", toolscache.ResourceEventHandlerFuncs{
		AddFunc: notify, DeleteFunc: notify,
		UpdateFunc: func(o, n any) {
			if !equality.Semantic.DeepEqual(o.(*corev1.ConfigMap).Data, n.(*corev1.ConfigMap).Data) {
				p.Notify()
			}
		},
	})
}

// Start runs until ctx ends. It is a manager Runnable with leader election
// (the default), so only the active replica writes.
func (p *TeamPublisher) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("team-publisher")
	ctx = logf.IntoContext(ctx, log)
	// The keys are read before the watches start and before the first
	// publication: no default stands in, and the reconciler waits for this
	// read (Ready) instead of judging assignments without keys.
	rctx, cancel := context.WithTimeout(ctx, sizesTimeout)
	if p.readSettings(rctx) {
		k, _ := p.Keys()
		log.Info("publishing the status of GPUTeams", "keys", k)
	}
	cancel()
	close(p.ready)
	p.watch(ctx)
	p.Notify()
	resync := time.NewTicker(p.resync)
	defer resync.Stop()
	runDebounced(ctx, "GPUTeam statuses", p.trigger, resync.C, p.debounce, p.retryMax, p.publish)
	return nil
}

// readSettings refreshes the settings from the parameter ConfigMap and reports
// whether valid keys are in force. Absent or invalid, the last valid keys
// stay (none at first) and the problem is logged once; an invalid
// newPoolsDefault keeps the last valid value and never touches the keys.
func (p *TeamPublisher) readSettings(ctx context.Context) bool {
	if p.params.Name == "" {
		return true
	}
	p.readMu.Lock()
	defer p.readMu.Unlock()
	var cm corev1.ConfigMap
	err := p.reader.Get(ctx, p.params, &cm)
	p.presence.observe(ctx, p.params, err)
	if err != nil {
		if !apierrors.IsNotFound(err) { // a missing ConfigMap is logged once by observe
			p.logBadKeys(ctx, "policy parameters: "+err.Error(), err)
		}
		return p.settings.Load() != nil
	}
	p.warnOldWholeCardKeys(ctx, cm.Data)
	currencyChanged := p.currency != cm.Data[billing.ParamCurrency]
	p.currency = cm.Data[billing.ParamCurrency]
	newDefault := p.parseNewPoolsDefault(ctx, cm.Data[teams.ParamNewPoolsDefault])
	idle := p.parseIdle(ctx, cm.Data)
	retention := parseKept(ctx, cm.Data[billing.ParamRetentionMonths], parseRetentionMonths,
		p.Settings().RetentionMonths, &p.badRetention, "billing retention")
	creations := parseKept(ctx, cm.Data[reservation.ParamCreationsPerHour], reservation.ParseCreationsPerHour,
		p.Settings().CreationsPerHour, &p.badCreations, "limit on new reservations")
	stock := parseKept(ctx, cm.Data[reservation.ParamReservationsPerNamespace], reservation.ParseReservationsPerNamespace,
		p.Settings().ReservationsPerNamespace, &p.badStock, "limit on the reservations a namespace holds")
	refusedTTL := parseKept(ctx, cm.Data[reservation.ParamRefusedReservationTTL], reservation.ParseRefusedReservationTTL,
		p.Settings().RefusedTTL, &p.badRefusedTTL, "delay before a reservation refused for good is deleted")
	stopGrace := parseKept(ctx, cm.Data[ParamStopGracePeriod], ParseStopGracePeriod,
		p.Settings().StopGracePeriod, &p.badStopGrace, "stop grace period")
	waiting := parseKept(ctx, cm.Data[reservation.ParamWaitingPerTeam], reservation.ParseWaitingPerTeam,
		p.Settings().WaitingPerTeam, &p.badWaiting, "limit on a team's requests on a waiting list")
	pause := parseKept(ctx, cm.Data[billing.ParamPauseWhileCardUnhealthy], billing.ParsePauseWhileCardUnhealthy,
		p.Settings().PauseWhileCardUnhealthy, &p.badPause, "billing pause while a card is unhealthy")
	fromReserved := parseKept(ctx, cm.Data[reservation.ParamDurationFrom], reservation.ParseDurationFrom,
		p.Settings().DurationFromReserved, &p.badDurationFrom, "start of the durations (true: from Reserved)")
	events := parseKept(ctx, cm.Data["notificationEvents"], parseNotificationEvents,
		p.Settings().NotificationEvents, &p.badNoticeEvents, "reservation notification events")
	hours := parseKept(ctx, cm.Data["expiryNoticeHours"], parseExpiryNoticeHours,
		p.Settings().ExpiryNoticeHours, &p.badNoticeHours, "expiry notice lead time")
	switchStack := parseKept(ctx, cm.Data[pools.ParamSwitchGPUStack], pools.ParseSwitchGPUStack,
		p.Settings().SwitchGPUStack, &p.badSwitch, "GPU stack switch of the nodes outside OpenGPUaaS")
	profiles := parseKept(ctx, cm.Data[hwprofile.ParamProfiles], hwprofile.ParseProfiles,
		p.Settings().OpenShiftAIProfiles, &p.badProfiles, "switch of the OpenShift AI hardware profiles")
	team, org := cm.Data[teams.ParamTeamLabel], cm.Data[teams.ParamOrgLabel]
	k, err := teams.ParseKeys(team, org, "")
	if err != nil {
		p.logBadKeys(ctx, team+"|"+org, err)
		s := p.settings.Load()
		if s == nil {
			// shortcut: no valid keys yet, so no settings are stored and
			// NewPoolsDefault reports not ok (no pool is created); upgrade
			// if the setting must be usable while the keys are invalid.
			if currencyChanged && p.settingChanged != nil {
				p.settingChanged()
			}
			return false
		}
		k = s.Keys
	} else {
		p.badKeys = ""
	}
	old := p.settings.Load()
	var prev Settings
	if old != nil {
		prev = *old
	}
	k.Level = p.parseLevelKey(ctx, k, cm.Data[teams.ParamLevelLabel], prev.Keys.Level)
	levels, timed := p.parseLevels(ctx, cm.Data)
	mig := p.parseMIGMode(ctx, cm.Data)
	// Store first: the reconcile the event triggers must read the new keys.
	p.settings.Store(&Settings{Keys: k, NewPoolsDefault: newDefault, Levels: levels, Reservation: timed, Idle: idle,
		RetentionMonths: retention, CreationsPerHour: creations, MIGMode: mig,
		ReservationsPerNamespace: stock, RefusedTTL: refusedTTL, StopGracePeriod: stopGrace, WaitingPerTeam: waiting,
		NotificationEvents: events, notificationPolicyUID: string(cm.UID), ExpiryNoticeHours: hours,
		PauseWhileCardUnhealthy: pause, DurationFromReserved: fromReserved, SwitchGPUStack: switchStack,
		OpenShiftAIProfiles: profiles})
	if (old == nil || old.MIGMode != mig || old.SwitchGPUStack != switchStack || currencyChanged) && p.settingChanged != nil {
		// The GPUPools' MIGModeMismatch condition and the GPU stack switch
		// follow the settings (the sizes publisher may have run before this
		// first read), and new prices can wait for a valid currency.
		p.settingChanged()
	}
	keysChanged := old == nil || old.Keys != k || !slices.Equal(old.Levels, levels) ||
		!maps.Equal(old.Reservation.Timed, timed.Timed)
	// A changed idle setting schedules or withdraws releases: switched Off,
	// every scheduled release is withdrawn at once.
	idleChanged := old != nil && old.Idle != idle
	// A changed MIG setting holds or releases new placements (migGate).
	migChanged := old != nil && old.MIGMode != mig
	// Enabling notices inside a lead window must revisit existing reservations.
	noticesChanged := old != nil && (old.ExpiryNoticeHours != hours || !slices.Equal(old.NotificationEvents, events))
	// The OpenShift AI option enables or disables every marked reservation's
	// hardware profile.
	profilesChanged := old != nil && old.OpenShiftAIProfiles != profiles
	if keysChanged || idleChanged || migChanged || profilesChanged || noticesChanged {
		// Every GPUReservation is judged again under the new keys and levels:
		// the level opens the pools and its maximum bounds every extension.
		select {
		case p.keysChanged <- event.GenericEvent{Object: &v1alpha1.GPUReservation{}}:
		default:
		}
	}
	if keysChanged {
		logf.FromContext(ctx).Info("team label keys or service levels changed", "team", k.Team, "organisation", k.Org,
			"level", k.Level, "levels", levels, "previousTeam", prev.Keys.Team, "previousOrganisation", prev.Keys.Org,
			"previousLevel", prev.Keys.Level, "previousLevels", prev.Levels)
	}
	if migChanged || old == nil {
		logf.FromContext(ctx).Info("MIG mode setting", "migMode", mig, "previousMIGMode", prev.MIGMode)
	}
	if profilesChanged {
		logf.FromContext(ctx).Info("OpenShift AI hardware profiles switched", "on", profiles)
	}
	if idleChanged {
		logf.FromContext(ctx).Info("idle settings changed", "idleThreshold", idle.Threshold.String(),
			"idleRelease", usage.FormatRelease(idle.Release), "idleReleaseDelay", idle.ReleaseDelay.String())
	}
	return true
}

// Names of the old whole-card keys: before step 7f the cards reserved for
// whole-card use were listed in the keys fullCardOnly.<pool> of the parameter
// ConfigMap, which nothing reads any more.
const (
	oldWholeCardKeyPrefix = "fullCardOnly."
	eventOldWholeCardKey  = "OldWholeCardKey"
)

// warnOldWholeCardKeys says, once per set of keys, that the parameter
// ConfigMap still holds fullCardOnly.<pool> keys, which are ignored since
// step 7f: a site upgraded from 0.1 would otherwise lose its reservations
// silently. One error log line, and a Warning event on the GPUPool of each
// pool that exists. The caller holds readMu.
func (p *TeamPublisher) warnOldWholeCardKeys(ctx context.Context, data map[string]string) {
	var keys []string
	for k := range data {
		if strings.HasPrefix(k, oldWholeCardKeyPrefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	joined := strings.Join(keys, ",")
	if joined == p.oldKeysLogged {
		return
	}
	p.oldKeysLogged = joined
	if len(keys) == 0 {
		return
	}
	logf.FromContext(ctx).Error(errors.New("the keys are ignored: the cards they list are no longer reserved"),
		"the policy parameters hold fullCardOnly.<pool> keys; copy each list into spec.wholeCardOnlyCards of the pool's GPUPool and remove the key",
		"keys", truncatedList(keys, maxLoggedIDs))
	if p.recorder == nil {
		return
	}
	for _, k := range keys {
		var gp v1alpha1.GPUPool
		if err := p.reader.Get(ctx, client.ObjectKey{Name: strings.TrimPrefix(k, oldWholeCardKeyPrefix)}, &gp); err != nil {
			continue
		}
		p.recorder.Eventf(&gp, corev1.EventTypeWarning, eventOldWholeCardKey,
			"the policy parameters still hold %s, which is ignored: copy its list into spec.wholeCardOnlyCards of this GPUPool and remove the key", k)
	}
}

// parseLevelKey reads the level label key on its own, checked against the
// team keys k. An invalid one keeps last, the last valid one, logged once,
// so a typo stops only what depends on the level; a removed one keeps it
// too, since "" would switch the levels off (no level, no GPU, for all).
func (p *TeamPublisher) parseLevelKey(ctx context.Context, k teams.Keys, v, last string) string {
	if v == "" {
		p.badLevelKey = ""
		return last
	}
	if _, err := teams.ParseKeys(k.Team, k.Org, v); err != nil {
		if p.badLevelKey != v {
			p.badLevelKey = v
			logf.FromContext(ctx).Error(err, "keeping the last valid level label key", "levelLabel", v, "inForce", last)
		}
		return last
	}
	p.badLevelKey = ""
	return v
}

// parseMIGMode reads the MIG setting (inventory.ParseSetting): Static unless
// migMode is Dynamic with migTechnologyPreviewAcknowledged "true". Anything
// else is Static, logged once: it fails safe, a setting only holds new
// reservations.
func (p *TeamPublisher) parseMIGMode(ctx context.Context, data map[string]string) inventory.Mode {
	mode, ack := data[inventory.ParamMIGMode], data[inventory.ParamMIGTechnologyPreviewAcknowledged]
	m, err := inventory.ParseSetting(mode, ack)
	if err == nil {
		p.badMIG = ""
		return m
	}
	if v := mode + "|" + ack; p.badMIG != v {
		p.badMIG = v
		logf.FromContext(ctx).Error(err, "the MIG mode setting is not valid; Static applies")
	}
	return m
}

// parseNewPoolsDefault reads the value of newPoolsDefault: absent or empty
// ("" means absent) is true; a value that is not true or false keeps the last valid one, logged once.
func (p *TeamPublisher) parseNewPoolsDefault(ctx context.Context, v string) bool {
	switch v {
	case "", "true":
		p.badDefault = ""
		return true
	case "false":
		p.badDefault = ""
		return false
	}
	if p.badDefault != v {
		p.badDefault = v
		err := fmt.Errorf("%s is %q, want true or false", teams.ParamNewPoolsDefault, v)
		logf.FromContext(ctx).Error(err, "keeping the last valid value of newPoolsDefault")
	}
	if s := p.settings.Load(); s != nil {
		return s.NewPoolsDefault
	}
	return true
}

// parseIdle reads the idle settings, each key on its own: idleThreshold
// (4h when absent or empty), idleRelease (On) and idleReleaseDelay (48h). A
// value the usage package refuses keeps the last valid one (the default
// before any).
func (p *TeamPublisher) parseIdle(ctx context.Context, data map[string]string) usage.Settings {
	keep := p.Settings().Idle
	return usage.Settings{
		Threshold: idleValue(ctx, p, usage.ParamIdleThreshold, data[usage.ParamIdleThreshold], usage.ParseThreshold,
			keep.Threshold, &p.badIdle),
		Release: idleValue(ctx, p, usage.ParamIdleRelease, data[usage.ParamIdleRelease], usage.ParseRelease,
			keep.Release, &p.badRelease),
		ReleaseDelay: idleValue(ctx, p, usage.ParamIdleReleaseDelay, data[usage.ParamIdleReleaseDelay], usage.ParseReleaseDelay,
			keep.ReleaseDelay, &p.badReleaseDelay),
	}
}

// idleValue parses one idle setting; an invalid value keeps keep, logged once
// (bad holds the last one logged): as an error with an activity source, at
// debug level without one, which reads nothing.
func idleValue[T any](ctx context.Context, p *TeamPublisher, key, v string, parse func(string) (T, error), keep T, bad *string) T {
	got, err := parse(v)
	if err == nil {
		*bad = ""
		return got
	}
	if *bad != v {
		*bad = v
		log := logf.FromContext(ctx)
		value := fmt.Sprint(keep)
		if on, ok := any(keep).(bool); ok {
			value = usage.FormatRelease(on) // idleRelease reads On or Off
		}
		switch {
		case !p.measuresIdle:
			log.V(1).Info("an idle setting is not valid; no activity source reads it", "key", key, "error", err.Error())
		case p.settings.Load() == nil:
			log.Error(err, "using the default of an idle setting (for idleRelease: Off, until a valid value is read)", "key", key, "value", value)
		default:
			log.Error(err, "keeping the last valid value of an idle setting", "key", key, "value", value)
		}
	}
	return keep
}

// parseRetentionMonths reads billingRetentionMonths: absent or empty is the
// default; else a number of months from billing.MinRetentionMonths to
// billing.MaxRetentionMonths.
func parseRetentionMonths(v string) (int, error) {
	if v == "" {
		return billing.DefaultRetentionMonths, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < billing.MinRetentionMonths || n > billing.MaxRetentionMonths {
		return 0, fmt.Errorf("%s is %q, want a number of months from %d to %d", billing.ParamRetentionMonths, v,
			billing.MinRetentionMonths, billing.MaxRetentionMonths)
	}
	return n, nil
}

// parseKept reads one setting with parse, which gives the default for an
// absent or empty value; an invalid value keeps keep, the last valid one,
// logged once per value in bad. The caller holds readMu.
func parseKept[T any](ctx context.Context, v string, parse func(string) (T, error), keep T, bad *string, what string) T {
	n, err := parse(v)
	if err == nil {
		*bad = ""
		return n
	}
	if *bad != v {
		*bad = v
		logf.FromContext(ctx).Error(err, "keeping the last valid "+what, "kept", keep)
	}
	return keep
}

// parseLevels reads the levels and their Timed durations as one setting: when
// either is invalid both keep their last valid value (none at first), so they
// never come from two versions of the ConfigMap. Logged once; it never holds
// back the keys.
func (p *TeamPublisher) parseLevels(ctx context.Context, data map[string]string) (teams.Levels, reservation.Settings) {
	levels, err := teams.ParseLevels(data[teams.ParamLevels])
	var timed reservation.Settings
	if err == nil {
		timed, err = reservation.ParseSettings(data, levels)
	}
	if err == nil {
		p.badLevels = ""
		return levels, timed
	}
	var last Settings
	if s := p.settings.Load(); s != nil {
		last = *s
	}
	if p.badLevels != err.Error() {
		p.badLevels = err.Error()
		logf.FromContext(ctx).Error(err, "keeping the last valid service levels and their Timed durations", "levels", last.Levels)
	}
	return last.Levels, last.Reservation
}

func (p *TeamPublisher) logBadKeys(ctx context.Context, what string, err error) {
	if p.badKeys == what {
		return
	}
	p.badKeys = what
	k, had := p.Keys()
	if !had {
		logf.FromContext(ctx).Error(err, "the team label keys cannot be read and none was ever valid; no GPUTeam status is written until they are")
		return
	}
	logf.FromContext(ctx).Error(err, "the team label keys cannot be read; keeping the last valid ones", "keys", k)
}

// publish resolves the teams from the cached namespaces and writes the status
// of every GPUTeam that differs.
func (p *TeamPublisher) publish(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, sizesTimeout)
	defer cancel()
	if !p.readSettings(ctx) {
		return nil // no valid keys yet: a status computed without them would be wrong; the next event or resync retries
	}
	keys, _ := p.Keys()

	var nss corev1.NamespaceList
	if err := p.reader.List(ctx, &nss); err != nil {
		return fmt.Errorf("list namespaces: %w", err)
	}
	metas := make([]metav1.ObjectMeta, len(nss.Items))
	for i := range nss.Items {
		metas[i] = nss.Items[i].ObjectMeta
	}
	resolved := teams.Resolve(keys, metas)

	// The reservation quotas first: a failed GPUTeam read must not hold
	// back the bound of a namespace that just got a team.
	var errs []error
	if !p.noReservationQuota {
		hard := reservationQuotaHard(p.Settings())
		if err := p.syncReservationQuotas(ctx, hard, teamedNamespaces(resolved, nss.Items)); err != nil {
			errs = append(errs, err)
		}
	}

	var objs v1alpha1.GPUTeamList
	if err := p.reader.List(ctx, &objs); err != nil {
		return errors.Join(append(errs, fmt.Errorf("list GPUTeams: %w", err))...)
	}
	u, err := p.readUsage(ctx, resolved)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for i := range objs.Items {
		gt := &objs.Items[i]
		if err := p.writeTeamStatus(ctx, gt, p.status(gt, resolved, objs.Items, u)); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("write the status of GPUTeam %s: %w", gt.Name, err))
		}
	}
	return errors.Join(errs...)
}

// teamUsage is what the status's usage is computed from: the listed pools
// with their GPUPools, the memory each team holds in each pool, and its
// active Lifetimes there (lifetimeHoldings).
type teamUsage struct {
	catalog  *pools.Catalog
	held     map[string]map[string][]quota.Holding
	lifetime map[string]map[string][]quota.Holding
	// levels rank the namespaces' levels.
	levels teams.Levels
}

// readUsage reads the pools and the claim-based holdings of every team from
// the cache, as the reconciler reads them outside the pool's lock.
func (p *TeamPublisher) readUsage(ctx context.Context, resolved *teams.Teams) (teamUsage, error) {
	var gps v1alpha1.GPUPoolList
	if err := p.reader.List(ctx, &gps); err != nil {
		return teamUsage{}, fmt.Errorf("list GPUPools: %w", err)
	}
	var gas v1alpha1.GPUReservationList
	if err := p.reader.List(ctx, &gas); err != nil {
		return teamUsage{}, fmt.Errorf("list GPUReservations: %w", err)
	}
	teamOf := func(ns string) (string, error) { m, _ := resolved.Of(ns); return m.Team, nil }
	cardMemory := pools.ChargedCardMemories(gps.Items)
	held, err := holdings(teamOf, "", gas.Items, "", claimHeld(ctx, p.reader), cardMemory, false)
	if err != nil {
		return teamUsage{}, err
	}
	life, err := lifetimeHoldings(teamOf, gas.Items, cardMemory, false)
	if err != nil {
		return teamUsage{}, err
	}
	s := p.Settings()
	opts := pools.CatalogOptions{NewPoolsDefault: s.NewPoolsDefault, Levels: s.Levels, Managed: p.managed}
	return teamUsage{catalog: pools.NewCatalog(p.pools, gps.Items, nil, opts), held: held, lifetime: life, levels: s.Levels}, nil
}

// teamRank is the rank of a team view (its GPUTeam status, the metrics) of
// a team whose namespaces carry these levels: AnyLevel for a team with no
// namespace (the view judges the pools), else the highest level
// (teams.Levels.HighestRank). Never NoLevel: that answer is per namespace.
func teamRank(levels teams.Levels, memberLevels []string) int {
	if len(memberLevels) == 0 {
		return pools.AnyLevel
	}
	return levels.HighestRank(memberLevels...)
}

// memberLevels are the levels of the namespaces, as resolved.
func memberLevels(resolved *teams.Teams, namespaces []string) []string {
	levels := make([]string, 0, len(namespaces))
	for _, ns := range namespaces {
		if m, ok := resolved.Of(ns); ok {
			levels = append(levels, m.Level)
		}
	}
	return levels
}

// poolUsages is a team's usage per listed pool, in list order, and whether
// it holds more than its limit in any of them (strictly). The access is the
// one of a namespace of rank nsRank. Only the team's own namespaces (member)
// are listed: a cap on another namespace is ignored.
func poolUsages(team string, policy teams.Policy, u teamUsage, nsRank int,
	member func(ns string) bool) ([]v1alpha1.PoolUsage, bool) {
	var out []v1alpha1.PoolUsage
	anyOver := false
	for _, a := range u.catalog.TeamPools(policy, nsRank) {
		used, over, by := quota.Usage(quota.Limits{Team: a.Limit, Caps: a.Caps}, u.held[a.Pool][team])
		pu := v1alpha1.PoolUsage{Pool: a.Pool, Open: a.Open, Access: a.Why, Used: used}
		if a.Limit != nil {
			l := a.Limit.DeepCopy()
			pu.Limit = &l
		}
		// The active Lifetimes, within the team quota, against the lifetime limit.
		lifeLimit := a.LifetimeLimit.DeepCopy()
		lifeUsed, lifeOver, _ := quota.Usage(quota.Limits{Team: &lifeLimit}, u.lifetime[a.Pool][team])
		pu.LifetimeLimit, pu.LifetimeUsed = &lifeLimit, &lifeUsed
		over = over || lifeOver
		by = slices.DeleteFunc(by, func(n quota.NamespaceUse) bool { return !member(n.Namespace) })
		for _, n := range by[:min(len(by), v1alpha1.MaxTeamNamespaces)] {
			nu := v1alpha1.NamespaceUsage{Namespace: n.Namespace, Used: n.Used, Cap: n.Cap}
			pu.Namespaces = append(pu.Namespaces, nu)
		}
		out = append(out, pu)
		anyOver = anyOver || over
	}
	return out, anyOver
}

// status is the status a GPUTeam must have. Conditions keep their transition
// time while their status does not change.
func (p *TeamPublisher) status(gt *v1alpha1.GPUTeam, resolved *teams.Teams, all []v1alpha1.GPUTeam,
	u teamUsage) v1alpha1.GPUTeamStatus {
	members := resolved.Namespaces(gt.Spec.Team)
	listed := members[:min(len(members), int(p.limit.Load()))]
	st := v1alpha1.GPUTeamStatus{
		NamespaceCount:     int32(len(members)), //nolint:gosec // bounded by the namespaces of one cluster
		ObservedGeneration: gt.Generation,
		Conditions:         slices.Clone(gt.Status.Conditions),
	}
	if len(listed) > 0 {
		st.Namespaces = slices.Clone(listed)
	}
	member := func(ns string) bool { m, ok := resolved.Of(ns); return ok && m.Team == gt.Spec.Team }
	// A team view (O20): the access of the team's highest level, never
	// NoLevel, which the CRD's access enum does not allow.
	st.Usage, st.OverQuota = poolUsages(gt.Spec.Team, teams.Lookup(all, gt.Spec.Team), u,
		teamRank(u.levels, memberLevels(resolved, members)), member)
	orgs := resolved.Orgs(gt.Spec.Team)
	listedOrgs := orgs[:min(len(orgs), int(p.orgLimit.Load()))]
	if len(orgs) > 0 {
		st.Organisations = slices.Clone(listedOrgs)
		st.OrganisationCount = int32(len(orgs)) //nolint:gosec // bounded by the namespaces of one cluster
	}

	set := func(typ string, ok bool, reason, msg string) {
		status := metav1.ConditionFalse
		if ok {
			status = metav1.ConditionTrue
		}
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{
			Type: typ, Status: status, Reason: reason, Message: msg, ObservedGeneration: gt.Generation,
		})
	}
	if len(members) > 0 {
		set(v1alpha1.GPUTeamNamespacesFound, true, "Found", "")
	} else {
		set(v1alpha1.GPUTeamNamespacesFound, false, v1alpha1.ReasonNoNamespaces,
			fmt.Sprintf("no namespace carries the team label with the value %q", gt.Spec.Team))
	}
	var others []string
	for _, name := range teams.Lookup(all, gt.Spec.Team).Objects {
		if name != gt.Name {
			others = append(others, name)
		}
	}
	if len(others) == 0 {
		set(v1alpha1.GPUTeamUnique, true, "Unique", "")
	} else {
		set(v1alpha1.GPUTeamUnique, false, v1alpha1.ReasonDuplicateTeam,
			fmt.Sprintf("GPUTeam %s also holds the team %q; the most restrictive reading applies", strings.Join(others, ", "), gt.Spec.Team))
	}
	if len(members) > len(listed) {
		set(v1alpha1.GPUTeamNamespacesTruncated, true, v1alpha1.ReasonTooManyNamespaces,
			fmt.Sprintf("%d namespaces; status.namespaces lists the first %d", len(members), len(listed)))
	} else {
		set(v1alpha1.GPUTeamNamespacesTruncated, false, "Complete", "")
	}
	if len(orgs) > len(listedOrgs) {
		set(v1alpha1.GPUTeamOrganisationsTruncated, true, v1alpha1.ReasonTooManyOrganisations,
			fmt.Sprintf("%d organisations; status.organisations lists the first %d", len(orgs), len(listedOrgs)))
	} else {
		set(v1alpha1.GPUTeamOrganisationsTruncated, false, "Complete", "")
	}
	return st
}
