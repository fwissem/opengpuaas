package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/miglayout"
	"github.com/fwissem/opengpuaas/internal/usage"
)

const (
	layoutDriver  = inventory.NVIDIADriver
	layoutRefresh = time.Minute
)

type layoutNumberReader interface {
	CardNumbers(context.Context, string, time.Time, map[string]string) ([]miglayout.CardNumber, error)
}

// SetupNodeLayoutWithManager starts the status-only layout observer. An
// absent object has no work; absent Prometheus configuration refuses plans.
func SetupNodeLayoutWithManager(mgr ctrl.Manager, cfg Config) error {
	var numbers layoutNumberReader
	if cfg.Activity.Source == ActivityPrometheus {
		source, err := newActivitySource(cfg.Activity, mgr.GetAPIReader(), cfg.PolicyParams)
		if err != nil {
			return err
		}
		numbers, _ = source.(layoutNumberReader)
	}
	r := &gpuNodeLayoutReconciler{reader: mgr.GetAPIReader(), writer: mgr.GetClient(), numbers: numbers}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.GPUNodeLayout{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}

type gpuNodeLayoutReconciler struct {
	reader  client.Reader
	writer  client.Client
	numbers layoutNumberReader
}

func (r *gpuNodeLayoutReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, reconcileTimeout)
	defer cancel()
	var layout v1alpha1.GPUNodeLayout
	if err := r.reader.Get(ctx, req.NamespacedName, &layout); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !layout.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	before := layout.DeepCopy()
	layout.Status = r.observe(ctx, &layout)
	if layout.Status.Phase == "Ready" {
		current := unmanagedNodeMetadata()
		if err := r.reader.Get(ctx, req.NamespacedName, current); err != nil || string(current.UID) != layout.Status.NodeUID || current.Labels[v1alpha1.LabelManaged] == "false" || !current.DeletionTimestamp.IsZero() {
			layout.Status = v1alpha1.GPUNodeLayoutStatus{ObservedGeneration: layout.Generation, Phase: "Refused", Reason: "The node identity or management state changed during observation."}
		} else {
			checkLayoutTransition(&layout.Status, current.Labels, current.Annotations)
		}
	}
	// Leave room for spec and metadata in the API server's object limit.
	// An oversized observation must replace any previously ready status,
	// not leave a truncated or stale usable plan.
	layout.Status = boundedLayoutStatus(layout.Status)
	if !equality.Semantic.DeepEqual(before.Status, layout.Status) {
		// The observed generation and UID must refer to this object. If its
		// spec changed during the reads, repeat rather than publishing a stale plan.
		if err := r.writer.Status().Patch(ctx, &layout, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: conflictRequeue}, nil
			}
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	return ctrl.Result{RequeueAfter: layoutRefresh}, nil
}

func boundedLayoutStatus(status v1alpha1.GPUNodeLayoutStatus) v1alpha1.GPUNodeLayoutStatus {
	if data, err := json.Marshal(status); err != nil || len(data) > mib {
		return v1alpha1.GPUNodeLayoutStatus{ObservedGeneration: status.ObservedGeneration, NodeUID: status.NodeUID, Phase: "Refused", Reason: "The complete observation exceeds the status size limit."}
	}
	return status
}

func (r *gpuNodeLayoutReconciler) observe(ctx context.Context, layout *v1alpha1.GPUNodeLayout) v1alpha1.GPUNodeLayoutStatus {
	status := v1alpha1.GPUNodeLayoutStatus{ObservedGeneration: layout.Generation, Phase: "Refused"}
	node := unmanagedNodeMetadata()
	if err := r.reader.Get(ctx, client.ObjectKey{Name: layout.Name}, node); err != nil || node.UID == "" {
		status.Reason = "The node cannot be read."
		return status
	}
	status.NodeUID = string(node.UID)
	if node.Labels[v1alpha1.LabelManaged] == "false" || !node.DeletionTimestamp.IsZero() {
		status.Reason = "The node is unmanaged or being removed."
		return status
	}
	if r.numbers == nil {
		status.Reason = "Card numbering requires the configured Prometheus GPU exporter."
		return status
	}
	var published resourcev1.ResourceSliceList
	if err := r.reader.List(ctx, &published); err != nil {
		status.Reason = "The ResourceSlices cannot be read."
		return status
	}
	cards, devices, err := layoutInventory(node.Name, published.Items)
	if err != nil {
		status.Reason = err.Error()
		return status
	}
	addresses := make(map[string]string, len(cards))
	for uuid, card := range cards {
		addresses[uuid] = card.pci
	}
	if raw := node.Labels["nvidia.com/gpu.count"]; raw != "" {
		count, err := strconv.Atoi(raw)
		if err != nil || count != len(cards) || count == 0 {
			status.Reason = fmt.Sprintf("Node %s reports GPU count %q but the driver publishes %d physical cards. Check the driver inventory, including cards with MIG enabled and no slices cut.", node.Name, raw, len(cards))
			if _, queryErr := r.numbers.CardNumbers(ctx, node.Name, node.CreationTimestamp.Time, addresses); queryErr != nil {
				status.Reason += " " + usage.CardNumberReason(queryErr)
			}
			return status
		}
	}
	numbers, err := r.numbers.CardNumbers(ctx, node.Name, node.CreationTimestamp.Time, addresses)
	if err != nil {
		status.Reason = usage.CardNumberReason(err)
		return status
	}
	if len(cards) == 0 || len(numbers) != len(cards) {
		status.Reason = fmt.Sprintf("Card numbering returned %d rows for %d published physical cards. Check the exporter and driver inventory.", len(numbers), len(cards))
		return status
	}
	seenNumbers, seenCards := map[int]bool{}, map[string]bool{}
	for _, number := range numbers {
		card := cards[number.UUID]
		if card == nil || number.Index < 0 || number.Index > 255 || seenNumbers[number.Index] || seenCards[number.UUID] {
			status.Reason = "Card numbering does not match the published physical cards."
			return status
		}
		seenNumbers[number.Index], seenCards[number.UUID] = true, true
		card.Layout.Index = number.Index
	}
	// The manager's claim cache is restricted to our own labelled claims;
	// ask the API server for every allocation, including foreign claims.
	var claims resourcev1.ResourceClaimList
	if err := r.reader.List(ctx, &claims); err != nil {
		status.Reason = "ResourceClaims cannot be read."
		return status
	}
	var reservations v1alpha1.GPUReservationList
	if err := r.reader.List(ctx, &reservations); err != nil {
		status.Reason = "GPUReservations cannot be read."
		return status
	}
	if err := layoutHolders(node.Name, cards, devices, claims.Items, reservations.Items); err != nil {
		status.Reason = err.Error()
		return status
	}
	ordered := make([]*layoutCard, 0, len(cards))
	for _, card := range cards {
		ordered = append(ordered, card)
	}
	slices.SortFunc(ordered, func(a, b *layoutCard) int { return a.Layout.Index - b.Layout.Index })
	observed := make([]miglayout.ObservedCard, 0, len(cards))
	baseline := make([]miglayout.CardLayout, 0, len(cards))
	for _, card := range ordered {
		projected, ok := apiLayoutCard(card.Layout)
		if !ok {
			status.Cards = nil
			status.Reason = "The observed card is outside the reporting limits."
			return status
		}
		status.Cards = append(status.Cards, v1alpha1.GPUNodeLayoutObservedCard{
			GPUNodeLayoutCard: projected, Model: card.model,
			Reservations: card.Holders, Claims: card.Claims,
		})
		observed = append(observed, card.ObservedCard)
		baseline = append(baseline, card.Layout)
	}
	if len(layout.Spec.Cards) == 0 {
		status.Phase, status.Reason = "Ready", "Read-only observation. No layout is being applied."
		return status
	}
	if raw := node.Labels["nvidia.com/gpu.count"]; raw == "" {
		status.Reason = "The physical GPU count is not published; the complete layout cannot be confirmed."
		return status
	}
	desired := make([]miglayout.CardLayout, 0, len(layout.Spec.Cards))
	var modeChange bool
	var requestedChanges []int32
	for _, card := range layout.Spec.Cards {
		request := miglayout.CardLayout{Index: int(card.Index), UUID: card.UUID, Mode: miglayout.Mode(card.Mode)}
		if len(card.Profiles) > 0 {
			request.Profiles = make(map[string]int, len(card.Profiles))
			for profile, count := range card.Profiles {
				request.Profiles[profile] = int(count)
			}
		}
		if current := cards[card.UUID]; current != nil {
			if current.Layout.Mode != request.Mode || !maps.Equal(current.Layout.Profiles, request.Profiles) {
				requestedChanges = append(requestedChanges, card.Index)
			}
			if current.Layout.Mode != request.Mode {
				modeChange = true
			}
		}
		desired = append(desired, request)
	}
	evidence := miglayout.NodeEvidence{
		NodeUID: string(node.UID), NumberSource: miglayout.NodeLocalNVIDIAInventory, NumbersNodeUID: string(node.UID),
		NumbersVerified: true, NumbersFresh: true, Numbers: numbers, HoldsComplete: true,
	}
	if modeChange {
		// A mode switch may restart the node. The owner's refusal rule is
		// based on all card holders on that node, observed above; ordinary
		// pods (including the exporter itself) do not hold a GPU by existing.
		evidence.RestartEvidenceComplete = true
	}
	// There is no saved desired file in this status-only part. This is a
	// simulation from the complete observed layout, never an apply baseline.
	plan, err := miglayout.PlanChanges(baseline, observed, desired, evidence)
	if err != nil {
		status.Reason = err.Error()
		var held *miglayout.HeldCardsError
		if errors.As(err, &held) {
			slices.Sort(requestedChanges)
			status.Changed = requestedChanges
			for _, index := range held.ModeChanges {
				if index < 0 || index > 255 {
					status.Reason = "The plan contains an invalid card number."
					return status
				}
				status.ModeChanges = append(status.ModeChanges, int32(index))
			}
			for _, card := range held.Cards {
				for _, name := range card.Reservations {
					status.Blocked = append(status.Blocked, fmt.Sprintf("Card %d: reservation %s", card.Index, name))
				}
				for _, name := range card.Claims {
					status.Blocked = append(status.Blocked, fmt.Sprintf("Card %d: claim %s", card.Index, name))
				}
			}
			if len(status.Blocked)+len(held.Workloads) > 256 {
				status.Blocked = append(status.Blocked[:min(len(status.Blocked), 255)], "Too many blockers to display together. Check the card holders and node workloads before retrying.")
			} else {
				slices.Sort(held.Workloads)
				for _, workload := range held.Workloads {
					status.Blocked = append(status.Blocked, "Node workload: "+workload)
				}
			}
		}
		return status
	}
	for _, index := range plan.Changed {
		if index < 0 || index > 255 {
			status.Reason = "The plan contains an invalid card number."
			return status
		}
		status.Changed = append(status.Changed, int32(index))
	}
	for _, index := range plan.ModeChanges {
		if index < 0 || index > 255 {
			status.Reason = "The plan contains an invalid card number."
			return status
		}
		status.ModeChanges = append(status.ModeChanges, int32(index))
	}
	for _, card := range plan.Cards {
		projected, ok := apiLayoutCard(card)
		if !ok {
			status.Plan = nil
			status.Reason = "The planned card is outside the reporting limits."
			return status
		}
		status.Plan = append(status.Plan, projected)
	}
	status.Phase, status.Reason = "Ready", "Read-only plan estimate from the observed layout (sizes not checked). No layout is being applied."
	checkLayoutTransition(&status, node.Labels, node.Annotations)
	return status
}

// checkLayoutTransition only restricts a read-only estimate. A missing
// state or an old success never proves the requested layout was applied.
func checkLayoutTransition(status *v1alpha1.GPUNodeLayoutStatus, labels, annotations map[string]string) {
	if status.Phase != "Ready" || len(status.Changed) == 0 {
		return
	}
	state := labels[v1alpha1.LabelMIGConfigState]
	_, saved := annotations[v1alpha1.AnnotationSavedMIGConfig]
	switch {
	case state == v1alpha1.MIGConfigStateFailed:
		status.Reason = "MIG Manager failed to apply the previous layout. Resolve the failure before requesting a new layout."
	case saved:
		status.Reason = "The GPU stack has a pending restore. Wait for the switch back to finish before requesting a new layout."
	case migBusy(state):
		status.Reason = "MIG Manager has not finished the previous change. Wait for it to finish before requesting a new layout."
	default:
		return
	}
	status.Phase = "Refused"
	status.Plan = nil
}

func apiLayoutCard(card miglayout.CardLayout) (v1alpha1.GPUNodeLayoutCard, bool) {
	if card.Index < 0 || card.Index > 255 {
		return v1alpha1.GPUNodeLayoutCard{}, false
	}
	out := v1alpha1.GPUNodeLayoutCard{Index: int32(card.Index), UUID: card.UUID, Mode: string(card.Mode)}
	if len(card.Profiles) > 0 {
		out.Profiles = make(map[string]int32, len(card.Profiles))
		for profile, count := range card.Profiles {
			if count < 1 || count > 128 {
				return v1alpha1.GPUNodeLayoutCard{}, false
			}
			out.Profiles[profile] = int32(count)
		}
	}
	return out, true
}

type layoutCard struct {
	miglayout.ObservedCard
	model string
	pci   string
}

type layoutDeviceKey struct{ driver, pool, name string }
type layoutDevice struct{ node, card string }

// layoutInventory uses the same complete latest-generation driver inventory
// as availability, but reads physical identity attributes without inferring
// card numbers from device names or publication order.
func layoutInventory(node string, published []resourcev1.ResourceSlice) (map[string]*layoutCard, map[layoutDeviceKey]layoutDevice, error) {
	cards := map[string]*layoutCard{}
	devices := map[layoutDeviceKey]layoutDevice{}
	// A pool may span device-selected nodes. Require complete evidence for
	// every pool that could publish here, including an older generation which
	// did so. Other pools are only used to locate allocated devices elsewhere.
	pools := map[string][]resourcev1.ResourceSlice{}
	for _, sl := range published {
		if sl.Spec.Driver == layoutDriver {
			pools[sl.Spec.Pool.Name] = append(pools[sl.Spec.Pool.Name], sl)
		}
	}
	var current []*resourcev1.ResourceSlice
	for _, pool := range slices.Sorted(maps.Keys(pools)) {
		group := pools[pool]
		relevant := false
		latest := group[0].Spec.Pool.Generation
		for _, sl := range group {
			latest = max(latest, sl.Spec.Pool.Generation)
			if sl.Spec.PerDeviceNodeSelection != nil && *sl.Spec.PerDeviceNodeSelection {
				for _, dev := range sl.Spec.Devices {
					relevant = relevant || dev.NodeName == nil || *dev.NodeName == "" || *dev.NodeName == node
				}
			} else {
				relevant = relevant || sl.Spec.NodeName == nil || *sl.Spec.NodeName == "" || *sl.Spec.NodeName == node
			}
		}
		if relevant {
			slicesForPool, err := inventory.NewestSlices(group, layoutDriver)
			if err != nil {
				return nil, nil, fmt.Errorf("resource pool %s has an incomplete current ResourceSlice generation", pool)
			}
			current = append(current, slicesForPool...)
			continue
		}
		// Do not use prior generation locations or guess missing allocations.
		// A duplicated key is ambiguous and must be resolved from claim evidence.
		ambiguous := map[layoutDeviceKey]bool{}
		for _, sl := range group {
			if sl.Spec.Pool.Generation != latest {
				continue
			}
			for _, dev := range sl.Spec.Devices {
				nodeName := sl.Spec.NodeName
				if sl.Spec.PerDeviceNodeSelection != nil && *sl.Spec.PerDeviceNodeSelection {
					nodeName = dev.NodeName
				}
				if nodeName == nil || *nodeName == "" {
					continue
				}
				key := layoutDeviceKey{layoutDriver, pool, dev.Name}
				if _, exists := devices[key]; exists {
					delete(devices, key)
					ambiguous[key] = true
				}
				if !ambiguous[key] {
					devices[key] = layoutDevice{node: *nodeName}
				}
			}
		}
	}
	deviceUUIDs := map[string]bool{}
	for _, sl := range current {
		for _, device := range sl.Spec.Devices {
			nodeName := sl.Spec.NodeName
			if sl.Spec.PerDeviceNodeSelection != nil && *sl.Spec.PerDeviceNodeSelection {
				nodeName = device.NodeName
			}
			if nodeName == nil || *nodeName == "" {
				return nil, nil, errors.New("an NVIDIA device has no unambiguous node identity")
			}
			key := layoutDeviceKey{sl.Spec.Driver, sl.Spec.Pool.Name, device.Name}
			if _, exists := devices[key]; exists {
				return nil, nil, errors.New("a driver device is published more than once")
			}
			if *nodeName != node {
				devices[key] = layoutDevice{node: *nodeName}
				continue
			}
			uuid, ok := layoutString(device, "uuid")
			if !ok || uuid == "" || deviceUUIDs[uuid] {
				return nil, nil, errors.New("a device UUID is missing, duplicated or ambiguous")
			}
			deviceUUIDs[uuid] = true
			parent, parentOK := layoutString(device, "parentUUID")
			if !parentOK {
				return nil, nil, errors.New("a card UUID is ambiguous")
			}
			profile, profileOK := layoutString(device, "profile")
			kind, kindOK := layoutString(device, "type")
			pci, pciOK := layoutString(device, "pciBusID")
			model, modelOK := layoutString(device, "productName")
			if !profileOK || !kindOK || !pciOK || pci == "" || !modelOK || model == "" || len(model) > 128 {
				return nil, nil, errors.New("a card has missing or ambiguous PCI, model or layout attributes")
			}
			mode, physical := miglayout.Whole, uuid
			if parent != "" {
				mode, physical = miglayout.Mig, parent
				if profile == "" || len(profile) > 64 || (kind != "" && kind != "mig") || parent == uuid {
					return nil, nil, errors.New("a MIG device has an invalid physical identity or profile")
				}
			} else if profile != "" || (kind != "" && kind != "gpu") {
				return nil, nil, errors.New("a whole-card device has contradictory layout attributes")
			}
			if len(physical) > 128 || !strings.HasPrefix(physical, "GPU-") {
				return nil, nil, errors.New("a physical GPU UUID is invalid")
			}
			card := cards[physical]
			if card == nil {
				card = &layoutCard{ObservedCard: miglayout.ObservedCard{Layout: miglayout.CardLayout{UUID: physical, Mode: mode}}, model: model, pci: pci}
				cards[physical] = card
			} else if card.Layout.Mode != mode || card.pci != pci || card.model != model || mode == miglayout.Whole {
				return nil, nil, errors.New("a physical card has contradictory or overlapping device publications")
			}
			if mode == miglayout.Mig {
				if card.Layout.Profiles == nil {
					card.Layout.Profiles = make(map[string]int)
				}
				card.Layout.Profiles[profile]++
				if len(card.Layout.Profiles) > 32 || card.Layout.Profiles[profile] > 128 {
					return nil, nil, errors.New("a card has more MIG profiles or instances than can be reported")
				}
			}
			devices[key] = layoutDevice{node: node, card: physical}
		}
	}
	if len(cards) > 64 {
		return nil, nil, errors.New("no complete physical card inventory is available within the layout reporting limit")
	}
	return cards, devices, nil
}

// layoutString accepts the actual standard/driver-qualified or bare
// attributes, but conflicting representations cannot establish identity.
func layoutString(device resourcev1.Device, name string) (string, bool) {
	var value string
	var present bool
	for _, key := range []resourcev1.QualifiedName{resourcev1.QualifiedName(name), resourcev1.QualifiedName(layoutDriver + "/" + name), resourcev1.QualifiedName("resource.kubernetes.io/" + name)} {
		if attr, ok := device.Attributes[key]; ok {
			if attr.StringValue == nil || strings.TrimSpace(*attr.StringValue) != *attr.StringValue || (present && value != *attr.StringValue) {
				return "", false
			}
			value, present = *attr.StringValue, true
		}
	}
	return value, true
}

// layoutHolders records claims independently of reservation status; a
// disappeared allocation that cannot be located elsewhere refuses the plan.
func layoutHolders(node string, cards map[string]*layoutCard, devices map[layoutDeviceKey]layoutDevice, claims []resourcev1.ResourceClaim, reservations []v1alpha1.GPUReservation) error {
	nodePools := map[string]bool{}
	for key, loc := range devices {
		if loc.node == node {
			nodePools[key.pool] = true
		}
	}
	reservationByUID := make(map[types.UID]*v1alpha1.GPUReservation, len(reservations))
	for i := range reservations {
		ga := &reservations[i]
		reservationByUID[ga.UID] = ga
	}
	for _, claim := range claims {
		alloc := claim.Status.Allocation
		if alloc == nil {
			continue
		}
		ref := claim.Namespace + "/" + claim.Name
		var owner *v1alpha1.GPUReservation
		for _, o := range claim.OwnerReferences {
			if o.Kind == "GPUReservation" && o.APIVersion == v1alpha1.GroupVersion.String() {
				ga := reservationByUID[o.UID]
				if ga != nil && ga.Namespace == claim.Namespace && assignmentClaimName(ga) == claim.Name {
					owner = ga
				}
			}
		}
		for _, result := range alloc.Devices.Results {
			key := layoutDeviceKey{result.Driver, result.Pool, result.Device}
			if result.Driver != layoutDriver {
				continue
			}
			location, exists := devices[key]
			if !exists {
				other := nodeOf(nil, result, alloc)
				if other == "" || other == node || nodePools[result.Pool] {
					return fmt.Errorf("allocated NVIDIA claim %s has an unresolved card identity (pool %s, device %s)", ref, result.Pool, result.Device)
				}
				continue
			}
			if other := nodeOf(nil, result, alloc); other != "" && other != location.node {
				return fmt.Errorf("allocated NVIDIA claim %s has a conflicting node identity", ref)
			}
			if location.node != node {
				continue
			}
			card := cards[location.card]
			if owner == nil {
				card.Claims = append(card.Claims, ref)
			} else {
				card.Holders = append(card.Holders, owner.Namespace+"/"+owner.Name)
			}
		}
	}
	// If a Reserved status names this node but there is no corresponding
	// allocated claim/physical mapping, the holders snapshot is incomplete.
	// Do not guess its card from a stale or single-card status.
	for _, ga := range reservations {
		if ga.Status.Node != node || !meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionReserved) {
			continue
		}
		ref := ga.Namespace + "/" + ga.Name
		found := false
		for _, card := range cards {
			if slices.Contains(card.Holders, ref) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("reserved GPUReservation %s has an unresolved card allocation", ref)
		}
	}
	for _, card := range cards {
		slices.Sort(card.Holders)
		card.Holders = slices.Compact(card.Holders)
		slices.Sort(card.Claims)
		card.Claims = slices.Compact(card.Claims)
		if len(card.Holders) > 256 || len(card.Claims) > 256 {
			return errors.New("a card has more holders than can be reported")
		}
	}
	return nil
}
