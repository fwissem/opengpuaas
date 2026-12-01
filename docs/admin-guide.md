# Administrator guide

This guide is for the people who run DRA GPU Portal and decide who gets which GPUs: pools, sizes, quotas, enabling namespaces, whole-card marking, packing, moving unused reservations, duration limits, deletion after expiry, the Admin pages, metrics and the example dashboard, events and logs, the security model, and the flags of the two binaries. For installation see [install.md](install.md); for the design see [architecture.md](architecture.md).

Settings live in three places that must agree: the controller's arguments, the portal's arguments, and the admission policies (a ConfigMap and literal CEL variables). An overlay patches them together; see the install guide.

## Pools

A pool groups every card of one model in the cluster, whatever node it is on. A pool is a `DeviceClass` that selects one product name. Cards with the same model but different memory are different pools.

- Create one DeviceClass per card model in the DRA driver's installation. The scheduler picks the card inside the pool; the driver's shared counters, not this project, prevent a card from being over-sliced.
- List the pool names in `--pools` on both the controller and the portal (comma-separated DeviceClass names, in the same order), in the ConfigMap key `pools`, and in the policy variables that carry pools (see the install guide). The controller accepts only these pools and never an arbitrary class named in a request. A `GPUAssignment` naming another pool gets reason `UnknownPool`.
- The allowlist is a flag, so adding a pool needs a rollout of the controller and the portal and the matching policy patches.
- Every DeviceClass of the GPU driver must be a pool, or be disabled in the driver's installation. The write protection covers only the pools in the list, so a broad driver class such as `gpu.nvidia.com` that is not a pool would let a user claim a GPU outside the rules. The controller logs a warning at start for any class that selects a pool driver's devices without being a pool.
- **Removing a pool.** In this order: (1) release the pool's assignments, or let them expire. Once `gpu-claim-write-protection` no longer lists the pool, a namespace editor may edit or delete the pool's existing claims, so none may be left. (2) Prepare the overlay with the pool removed from the controller's and the portal's `--pools`, the pool lists of the policies and the ConfigMap key `pools`. (3) Delete or disable the pool's DeviceClass in the driver and apply the overlay back to back. Between the two, a request for the pool gets `Pending` with reason `DeviceClassNotFound` (its `sizes.<pool>` key is dropped at once), then `UnknownPool` once the new flags are in force. Run preflight after both: check 14 fails while the class still exists and is pinned to a pool driver, check 15 while the lists disagree. The operator holds the change until the class is gone (`docs/olm-packaging.md`).
- Device attributes: `--product-attribute` (default `productName`, recorded in `status.model`) and `--card-attribute` (default `parentUUID`, identifies the parent card, recorded in `status.card`). The attribute names are written into claim selectors, so each must be a valid DRA attribute name (an optional DNS subdomain and `/`, then a C identifier of at most 32 characters). The shipped base sets `model` and `uuid` for the simulated driver. Every device of a card must carry the card attribute: the selectors guard on its presence, and a card can be marked whole-card only if all its devices carry it.

## Sizes

Sizes are never configured. The controller reads each pool's devices, capacities and counters from the driver's `ResourceSlice` objects and publishes the offered sizes into the policy parameter ConfigMap (`dra-gpu-portal/dra-gpu-portal-policy-params`), under the keys `sizes.<pool>`, as comma-separated canonical quantities, smallest first (for example `20Gi,40Gi,80Gi`). It refreshes on slice changes (debounced to two seconds) and at least every ten minutes, and removes keys of pools no longer listed.

- Admission compares a request's `spec.memory`, as a quantity, against the published sizes and refuses a size the pool does not offer, naming the sizes and the nearest larger one. When no sizes are published for a pool, admission lets the request through and the controller decides.
- The controller checks again and sets reason `UnknownSize` for a size no device has. A size that exists but is not free waits with reason `NoCapacity`.
- Fit is read from counters and placement rules, never from free memory alone, because MIG placement makes free memory misleading.
- After a controller restart, a configured pool's `sizes.<pool>` key and its metrics are kept until the controller has seen the pool offer a size, or until 2 minutes after the first publication, so a slow driver does not empty the allowlist. A pool whose DeviceClass is missing, or that is no longer in `--pools`, loses its key at once.
- Do not edit `sizes.*` keys by hand; the controller overwrites them, and the policy lets only the controller's ServiceAccount change them. Re-applying the ConfigMap with `oc apply` keeps them.

## Quotas and pool access

Pool access is the quota. A namespace may use a pool only if it has a `ResourceQuota` (without scopes) whose `hard` limits name the pool's resource:

```
<pool>.deviceclass.resource.k8s.io/devices
```

The quota counts devices per pool, whatever their size, and is charged when the claim is created, before allocation. No quota for a pool means reason `NoPoolAccess`; a used-up quota means `QuotaExceeded` (the assignment waits for a release). The portal's My namespaces page shows the quota and usage read-only. You create and edit quotas with `oc`, or on the Admin page `/admin/quotas` (below), which manages the quotas named `gpu-<pool>` that carry the portal's label and shows every other quota read-only. Namespaces also carry their own CPU and memory quota: the short-lived allocation pod (a few MB, deleted within seconds) counts against it, and the controller reports `PodRejected` if the namespace refuses it.

Opt-in is the label `gaas/enabled=true` (key set by `--opt-in-label`). Cluster administrators and `gaas-admin` holders may add or remove it: a cluster administrator with `oc label namespace <namespace> gaas/enabled=true` (remove it with `oc label namespace <namespace> gaas/enabled-`), a `gaas-admin` holder with Enable namespace and Disable namespace on the Admin page `/admin/quotas` (below). The `gaas-admin` role grants no right on namespaces, so with `oc` only a cluster administrator can label or annotate a namespace; a portal administrator acts only through the portal, which checks, logs and records every write. No policy locks a cluster administrator out. Removing the label stops nothing by itself: new assignments are refused, and existing ones keep their GPUs until they are released, or deleted (by an administrator, or by the controller at their deletion date after expiry), and cannot be renewed (condition `NamespaceEnabled` false, reason `NamespaceDisabled`, event `NamespaceDisabled`). "Reclaim now" and a list of disabled namespaces that still hold GPUs are designed for a later milestone and not built.

## Whole-card marking

An administrator can reserve cards for whole-card use. In the policy parameter ConfigMap, set a key per pool:

```yaml
data:
  fullCardOnly.gpu-b.example.com: GPU-B-1,GPU-B-2   # values of the card attribute
```

A marked card offers only its full-card size. It is excluded from the inventory's free counts for smaller sizes, is never a candidate for them, and the `any` alternative of a claim excludes it explicitly so that the scheduler cannot fall back onto it. A request of the full-card size prefers marked cards. Identities that match no card are ignored.

- Only whoever may change the policies can write the ConfigMap. The controller and the portal read it and never write the `fullCardOnly.*` keys. The controller reads it on its next reconcile; no rollout is needed.
- A claim that is already allocated is never recreated because the marking changed. A claim still waiting for the scheduler that could now land on a newly marked card is deleted and made again with the current exclusion (event `ClaimRecreated`).
- A marking that names too many cards for one claim selector is refused: reason `MarkingTooLarge`, event `MarkingTooLarge`, retried every 60 seconds. Shorten the list.
- The metric `gpuportal_full_card_only_cards` shows how many marked cards each pool has.

## Packing and position preference

The position preference is **experimental**: off in the base, and its effect on placement cannot be observed on the simulated driver (only the ordering and the fallback are; see the caveat below). Packing itself is on by default and verified end to end.

Settings (controller arguments; defaults in the flag table):

| Setting | Default | Effect |
|---|---|---|
| `--packing` | `least-remaining` | Among the cards that can take a request, the claim prefers the one with the least remaining capacity, then any card. `none` leaves the card to the scheduler. |
| `--position-attribute` | empty (the base sets `partition`) | The device attribute giving a device's position on its card. Empty: no position preference. |
| `--position-preference` | on when `--position-attribute` is set, otherwise off (the base sets `false`) | A packed claim first prefers, on its preferred card, the free device that leaves the most larger shapes available, then the lowest position. |

Packing is expressed in the claim as an ordered list of alternatives (`position`, `preferred`, `any`). An allocation result names the one used, such as `gpu/preferred`; a result on another card than preferred records the Normal event `PlacementFallback`, and a miss of the position records `PositionFallback`.

Caveat for real GPUs: the position rule is proven on a synthetic overlapping model in unit tests and verified on the simulated driver, whose partitions do not overlap, so only the ordering and the fallback are observable there. Keep `--position-preference` off on real GPUs until the NVIDIA driver's position attribute and the rule have been verified on overlapping MIG placements.

## One placement at a time per pool

`--serialize-per-pool` (default true): an assignment whose claim exists but is not yet reserved holds its pool; later requests of the same pool wait with reason `Queued` (and event `Queued`, with their position) in creation order, so each placement sees the previous one. Different pools are independent. An assignment stops holding the pool when its allocation pod is unschedulable or refused, or after `--serialize-timeout` (default 5m), so a pool is never blocked for good. With the setting off, requests are placed at once and may spread across cards through the scheduler's fallback. `--move-unused-reservations` needs it on.

## Moving unused reservations

**Experimental.** Off by default, and verified on the simulated driver only: how the NVIDIA driver behaves when a reservation is released and the claim is made again under the same name is not known yet (README, "Status"). Keep it off on real GPUs until that is verified. When on, the controller may re-point a reservation that no pod uses to a fuller card, so that a whole card becomes free for large requests.

Configuration, in the controller arguments `--move-unused-reservations` and `--move-interval` (default 5m), overridden without a rollout by two keys of the policy parameter ConfigMap, which the controller reads and never writes:

```yaml
data:
  moveUnusedReservations: "true"
  moveInterval: 10m
```

An invalid value is logged and ignored.

Two more settings of moves, `MoveQuotaGrace` (how long a new claim refused by the quota, an allocation pod refused or no capacity counts as waiting rather than as a failed move; default 2 minutes) and `MoveCorrectionWindow` (how long after a `MoveFailed` verdict a reservation found on the target card still corrects it to `ReservationMoved`; default the serialize timeout), are fields of the controller's configuration with defaults and are not command-line flags.

What a move does: it releases the reservation and deletes the claim under preconditions on its UID and resource version, then creates the claim again under the same name through the normal placement path. The assignment keeps its name, phase and expiry and shows the condition `Moving` while the claim is remade; the event `ReservationMoved` records the old and the new card.

What a move never does:
- It never touches an assignment that has a consumer, and re-checks for consumers just before moving; a consumer that appears makes the precondition fail and the move is abandoned with the assignment unchanged.
- It never moves a running slice.
- It never moves unless the move strictly reduces the number of partly used cards (a lone reservation is never shuffled onto an empty card).
- It moves at most one per pool at a time and one per pool per interval.
- It moves only where the new claim can certainly be made: the namespace is still opted in, the pool quota leaves room for one device once the old claim is gone, and serialisation is on.

Outcomes appear as the reasons `ReservationMoving`, `ReservationMoved`, `MoveAbandoned` and `MoveFailed` (a warning event; the assignment then follows the normal pending path) and in the metric `gpuportal_reservation_moves_total`. The decision is bounded in time, and the pool is never held for good. How the NVIDIA driver behaves when a reservation is released and made again under the same name is to be verified on real GPUs.

## Duration limits

An assignment's duration may not exceed, in order of precedence: the namespace's limit, then the cluster maximum.

- Cluster maximum: `--max-duration` (default 168h) on the controller and the portal, and `maxDuration` in the policy ConfigMap (the default limit of admission). Keep the three equal.
- Per namespace: the annotation `gaas.dra-gpu-portal.io/max-duration` on the namespace (a duration such as `48h`). Without it, the ConfigMap's `maxDuration` applies. An annotation that is not a valid duration is refused at admission with a message naming it.
- The portal's Assign form proposes `--default-duration` (default 24h) capped at the namespace's maximum. A portal administrator sets a namespace's limit on `/admin/quotas`; a cluster administrator may also set it with `oc annotate namespace <namespace> gaas.dra-gpu-portal.io/max-duration=48h`. The default of all namespaces is the `maxDuration` key of the policy parameters.
- The controller recomputes the expiry on every reconcile from the creation time and the current `spec.duration`, bounded by the namespace maximum and the cluster maximum. Renewing takes effect (events `Renewed`, `Shortened`); lowering a maximum shortens running assignments and raising it re-extends those it had capped. While the namespace is opted out, a later expiry is deferred and the condition says so.

## Deletion after expiry

`--expiry-grace` on the controller (default `72h`, from `0` to `720h`; the base does not set it) is the time between an assignment's expiry and its deletion date. The controller refuses to start with a value outside these bounds.

- **At expiry** the assignment turns `Expired`; `status.deleteAfter` holds the deletion date and the `Expired` condition and event say when it will be deleted. My namespaces shows "Will be deleted on", the Admin view's column "Deleted on / pods stopped on". Renewing before the deletion date clears both.
- **The published date is authoritative and only moves later.** It is the latest of the date already published, the expiry plus the grace, and the first publication plus the minimum notice, which is the grace itself (none for a grace of 0). The controller acts on a date only after a reconcile has read it back from the API server, never in the reconcile that set or moved it. So raising `--expiry-grace` moves the dates of expired assignments later at their next reconcile, and lowering it moves none earlier; lowering a namespace's or the cluster's maximum duration, which expires running assignments at their next renewal, gives them their full grace from then; and the first rollout of this version gives assignments that expired long ago (and have no date) now plus the grace, instead of deleting them at once. A grace of 0 (tests and development clusters) publishes the expiry itself, and the assignment is deleted on the next reconcile.
- **At the deletion date** the controller deletes the `GPUAssignment` (Normal event `DeletedAfterExpiry`; the delete carries the object's UID and version, so a renewal made at that moment wins). The release then stops the pods that use the claim, as listed in the claim's `status.reservedFor`: each such pod whose UID matches the entry and whose `spec.resourceClaims` names the claim is deleted once, without a grace period of its own, so its `terminationGracePeriodSeconds` applies; a pod already terminating is left to finish. Before that the claim is deleted when it carries the scheduler's `resource.kubernetes.io/delete-protection` finalizer (as a claim the scheduler allocated does), so the scheduler gives it to no new pod while it stays allocated for the pods still stopping. Without that finalizer the controller does not delete the claim before its pods are gone and logs a warning ("the claim has no delete-protection finalizer"): a replacement made by a stopped pod's owner may then be given the claim and is stopped in turn, until no pod uses it. Each stopped pod gets a Normal event `PodStopped` on itself (in the user's namespace) and on the assignment (in the Admin view's history), naming the pod and, when it has one, its owner. The assignment is `Releasing` with reason `StoppingPods` and is looked at again every 5 seconds to 1 minute (and whenever the claim changes) until no pod uses the claim; then the usual release removes the reservation and the claim, and the assignment goes. The pods are deleted, not evicted: PodDisruptionBudgets are not consulted.
- **Owners of controller-managed pods** (Deployments, ReplicaSets, StatefulSets, Jobs, DaemonSets) are not touched. Their controller makes a replacement pod at once, which stays `Pending` (the scheduler reports that the claim is being deleted, then that it does not exist). The `PodStopped` event names the owner; tell the namespace's users to scale such workloads down or move them to a new assignment before the deletion date.
- **Released assignments** whose pods still use the claim wait with `ClaimInUse`; when the release starts waiting, the controller stores a stop date in `status.deleteAfter` (an expired assignment keeps its deletion date; any other gets the later of its expiry plus the grace and now plus the grace), names it in the `ClaimInUse` message, looks again at that date, and then stops those pods too. The date does not change afterwards, whatever is done to the spec of the terminating assignment. My namespaces shows it as "Pods stopped on", the Admin view as "pods stopped on". Opting a namespace out changes none of this: its assignments expire and are deleted like any other.
- Pods that do not use the claim, pods that reference it but are not in `reservedFor` (not started with it), pods listed in `reservedFor` that do not reference it, and pods outside the assignment's namespace are never stopped.
- **System namespaces.** If a namespace in a system range (`openshift-*`, `kube-*`, `default`, `openshift`) was opted in and later opted out while an assignment still has pods there, the policy `controller-restrictions-pods` refuses the stop: the controller retries with errors in its log and the assignment stays `Releasing` with reason `StoppingPods` until a cluster administrator stops those pods.
- **Who can move the date.** Only the controller and cluster administrators can write `GPUAssignment` status (the `edit`, `admin` and `gaas-admin` roles grant no right on `gpuassignments/status`), so the published deletion date in `status.deleteAfter` can be overridden only by a cluster administrator.
- **The policy `controller-restrictions-assignments`** (no parameters; its first variable is the controller's identity) narrows the controller's `delete` on `GPUAssignment`, which RBAC cannot: the controller may delete an assignment only when the stored object is in phase `Expired`, its `Expired` condition is true and it has `status.deleteAfter`. Admission has no clock, so the policy does not check that the date has passed; the controller does. The ClusterRole grants no `deletecollection`. The controller's updates of an assignment (it only adds and removes its finalizer) may change neither the spec nor the owner references, so a stolen controller token cannot hand a live assignment to the garbage collector through a dangling owner. Other identities are not affected.

## The Admin view

Only holders of the `gaas-admin` role see these pages. A fresh install has none unless `scripts/install.sh` was given `--admin-user` or `--admin-group`; it warns at the end when nobody holds the role, and `scripts/preflight.sh` warns too. Add or remove administrators with `scripts/grant-admin.sh --user <name>` (or `--group <name>`, `--remove` to withdraw), which keeps them in one ClusterRoleBinding, `dra-gpu-portal-admins`, keeps the subjects already there, and refuses `system:` names such as `system:authenticated`, which would make every logged-in user an administrator. It never changes another binding to `gaas-admin`, and uninstall deletes only `dra-gpu-portal-admins` (see the install guide, "Portal administrators"). The portal asks the API server, fresh on every request and never from the cached `/api/v1/me` answer, whether the user holds the marker permission (verb `administer` on `gpuassignments/admin`). Non-admins get "not found" on every `/admin` route, so the surface is not advertised; a failed review answers 503. Every write goes through the portal's hardened write path (fresh identity, CSRF token bound to the identity, Origin check, body limit, 10 writes per minute per identity) and produces one structured log line (`admin write`: admin, verb, resource, object, namespace).

### `/admin`: assignments and history

- A table of all assignments of all namespaces (namespace and name, requester, pool and size, phase with the "expired", "expiring" or "being released" badge and the reason, device and card, number of pods using it, expiry and duration, and the deletion date of an expired assignment or the date the pods of a released one are stopped). Filters by namespace and by phase. The table shows at most the first 200 matching assignments, by namespace and name, and says how many it shows of how many (filter to see the others).
- **Renew**: a duration counted from creation, within the namespace's maximum. Refused when the namespace is no longer opted in (the button is then absent), when the assignment is being released or has `Failed`.
- **Delete**: removes the `GPUAssignment`; the controller releases its reservation and claim. When pods use the assignment the button is "Delete..." and leads to a confirmation page that lists the pods; the delete goes through only on that confirmation. A claim in use is kept (reason `ClaimInUse`) until the pods are gone, or until the stop date the release stores (the expired assignment's deletion date, else the later of its expiry plus `--expiry-grace` and the deletion plus the grace), when the controller stops them; the confirmation page says which, and the table shows it as "pods stopped on" (see "Deletion after expiry").
- Both writes carry the identity (UID) of the assignment the page showed, and Renew its generation; if the assignment changed or was made again under the same name, the portal answers "Changed since you looked" and writes nothing. Each needs the exact right on that object (patch or delete), checked fresh, which `gaas-admin` grants everywhere. Each leaves a Normal event on the assignment, `AdminRenewed` or `AdminDeleted`, naming the administrator, visible to the namespace's users.
- **History**: the 50 most recent events about `GPUAssignment` objects in every namespace, newest first, with time, assignment, reason (warnings highlighted), message, count and source. Source is what the event says it comes from: its reporting controller, else its source component. A row whose claimed source is neither the controller nor the portal carries the mark "other source". The history is best effort: events expire (the cluster decides when), anyone who may create events in a namespace may write one and name any source, so an unmarked row is not proof of origin either. The portal reads at most 500 events in one call and reuses that read for 10 seconds (an event the portal records refreshes it); if more events exist, the page says that some may be missing. The audit record is the portal's log.

### `/admin/quotas`: namespaces and GPU quotas

- One card per namespace, by default the opted-in ones and those holding a GPU quota (a link shows every namespace; use it to enable a namespace that is not listed). Each card says whether the namespace is enabled and its longest duration, and offers Enable namespace or Disable namespace and the maximum duration (below). For each configured pool: the quota the portal manages, and any other quota that names the pool, read-only (a scoped quota is marked "gives no access", because the controller ignores it).
- The portal manages one quota per namespace and pool, named `gpu-<pool>` (dots become dashes; shortened with a hash if too long), labelled `app.kubernetes.io/managed-by: dra-gpu-portal`, annotated with its pool, without scopes, holding only `<pool>.deviceclass.resource.k8s.io/devices`. You can create it (only in an opted-in namespace), change the device count (0 to 10000) or delete it. Each write is conditioned on the version of the quota the page showed (UID and resource version); a quota changed meanwhile gives "Changed since you looked". A quota with another name or label is never written, and a create is refused if the name `gpu-<pool>` is already taken. Each write leaves an event on the quota (`AdminQuotaCreated`, `AdminQuotaUpdated`, `AdminQuotaDeleted`). Deleting a quota withdraws the namespace's access to the pool: new requests are refused with `NoPoolAccess`. Assignments that already hold a device are not touched.
- **Enable namespace** sets the opt-in label (`--opt-in-label`) to `true`; **Disable namespace** removes it. Disabling refuses new assignments and renewals in the namespace and stops nothing: the assignments the controller has admitted keep their GPUs until they are released or deleted (on the Assignments page, or by the controller at their deletion date after expiry), their condition `NamespaceEnabled` turns false, and the namespace keeps its GPU quotas and its maximum duration.
- **Maximum duration** sets the annotation `gaas.dra-gpu-portal.io/max-duration`: a positive duration in whole seconds such as `48h` or `90m`, at most the cluster maximum (`--max-duration`); the portal writes it as the page shows it (`1h30m`). An empty field removes the annotation, so the policy parameters' `maxDuration` applies. The page shows the cluster maximum, the default of the policy parameters (`maxDuration`) if set, and for each namespace its longest duration and where it comes from. The form carries the value the page showed; if the annotation changed meanwhile, the portal answers "Changed since you looked" and writes nothing.
- The portal writes nothing else of a namespace, and never `default`, `openshift`, `openshift-*` or `kube-*` (refused by the page and by the admission policy). Each namespace write is a merge patch of that one key, conditioned on the namespace's resource version as the portal just read it: if the platform changed the namespace meanwhile (OpenShift adds annotations such as `openshift.io/sa.scc.*`), the write fails, and the portal reads the namespace again and retries, up to three times, never overwriting the change. Each write is logged (`admin write`, with the key and value) and leaves a Normal event in the namespace itself (`AdminNamespaceEnabled`, `AdminNamespaceDisabled`, `AdminMaxDurationSet`), naming the administrator; `oc get events -n <namespace>` shows it.
- **Namespace fence self-check.** The same for namespaces: the portal's ClusterRole lets it patch any namespace, and the admission policy `portal-namespace-protection` narrows that to the two keys above. At start, then every 10 minutes, the portal makes three server dry runs, which store nothing: a label it must never write (`gaas.dra-gpu-portal.io/fence-check`) on its own namespace and the opt-in label on `default` must be denied by the policy, and the opt-in label on its own namespace must be admitted (which shows that the policy names the portal's opt-in label and that nothing else refuses the write). Until a check sees all three, the page shows a red banner "Namespace writes are disabled" with the reason and no Enable, Disable or Save button, and the namespace write routes answer 503; quota writes are fenced separately. Fix the cause (the first two variables of the policy, see the install guide, or `--namespace`); the next check enables the writes.
- **Quota fence self-check.** The portal's ClusterRole lets it create, patch and delete any ResourceQuota, because RBAC cannot name a label. The admission policy `portal-quota-protection` narrows that for the portal's ServiceAccount (see the security model). The portal does not take it on trust that the policy exists and names its identity: at start, then every 10 minutes, it makes a server dry run of creating a quota with a CPU limit and no label in its own namespace, which the policy must deny, and it enables quota writes only when it sees that denial. Until then, or when the check cannot run (the policy is missing, it names another identity, the portal does not know its namespace, or the call fails), the page shows a red banner "Quota writes are disabled" with the reason, shows no create, save or delete button, and the write routes answer 503. The page still lists quotas. Fix the cause (the first variable of the policy, see the install guide, or `--namespace`); the next check, within 10 minutes or after a restart of the portal, enables the writes, and the portal logs the change.

### `/admin/fragmentation`

Per pool and card: whether the card is whole, partly used or full, devices and memory in use, the remaining shapes with their free devices (and the devices held back on whole-card cards), and the assignments that hold devices of the card, each with its pods; a holder that no pod uses on a partly used card is marked. The inventory behind it is at most a few seconds old; the assignments are read at once. The page marks no move candidate: the controller's move rule is not exported to the portal. With `--move-unused-reservations` on, the controller decides by itself.

### `/admin/pools`: models without a pool

- Lists the card models of the drivers of your pools that the ResourceSlices show and that no configured pool selects, with the number of devices in no pool. **The portal creates no DeviceClass.** A new pool must be protected from its first second, so a cluster administrator applies the pieces together. For each model the page writes, ready to copy: (1) the `DeviceClass` manifest (a selector on the driver and the product name, proposed name `<model as a label>.<driver>`); (2) the new `--pools=` argument, the current pools plus the new one, for the controller and the portal; (3) the overlay patches that set the list at once in the policy parameters (`pools`), in the four write-protection policies and in the two Deployments. Apply them in your private overlay and run the install again. The indices are those of `deploy/base`; check them against your overlay.
- No manifest is written, with the reason, when the model has no product name, when a DeviceClass that is not a pool already selects it (add that class to the pools or remove it), when a pool selects only some of its devices, when the name or driver holds characters the page does not write into a selector, or when the proposed name is taken.
- **Allowlist mismatch.** If the portal's `--pools` differ from the controller's (the `pools` key of the policy parameters), or that ConfigMap cannot be read, the page shows a red notice and no `--pools` and no patches, because a list built from the portal's pools would replace the controller's by another. Align them first.
- A catch-all pool for every card is out of scope: each pool selects one model.

## Metrics

The platform Prometheus (`prometheus-k8s` in `openshift-monitoring`) scrapes both components every 30 seconds; the metrics are in the console under Observe, Metrics, and in the Thanos querier, for example `up{namespace="dra-gpu-portal"}`. How it is wired is in [Scraping and access](#scraping-and-access) below.

The controller serves `/metrics` over HTTPS on `--metrics-bind-address` (`:8443`; the Service `dra-gpu-portal-controller-metrics`). Besides the standard controller-runtime and Go metrics:

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `gpuportal_pool_devices` | gauge | `pool`, `size`, `state` | Devices of a pool per size: `total`; `free` (could be allocated now, each counted on its own); `held` (would be free but held back on whole-card cards). |
| `gpuportal_card_remaining_ratio` | gauge | `pool`, `card` | What remains of a card, 0 (full) to 1 (unused). Names the card. |
| `gpuportal_placements_total` | counter | `pool`, `result` | `position`, `preferred`, `fallback` or `none`. |
| `gpuportal_requests_rejected_total` | counter | `reason` | Refused or held back, by reason (`UnknownPool`, `UnknownSize`, `NoCapacity`, `NoPoolAccess`, `QuotaExceeded`, `Rejected`, `MarkingTooLarge`), counted when first reported. |
| `gpuportal_queue_length` | gauge | `pool` | Assignments queued (reason `Queued`). |
| `gpuportal_full_card_only_cards` | gauge | `pool` | Cards reserved for whole-card use that the pool has. |
| `gpuportal_reservation_moves_total` | counter | `pool`, `result` | `moved`, `abandoned` or `failed`. |
| `gpuportal_assignments` | gauge | `phase`, `pool`, `size`, `namespace` | GPUAssignments by phase (`Pending`, `Reserved`, `Expired`, `Releasing`, `Failed`, or `None` before the first reconcile), pool, size and namespace. `size` is the size as the pool publishes it in `sizes.<pool>` (`20Gi`, whatever the assignment wrote, for example `20480Mi`); a size the pool does not publish, and a pool not in `--pools`, are `unknown`. |
| `gpuportal_assignments_expiring` | gauge | `pool`, `namespace` | Assignments that end within 3 days: `status.expiresAt` is later than now and at most 72 hours away. Failed and deleted assignments are not counted. |
| `gpuportal_assignments_expired` | gauge | `pool`, `namespace` | Assignments whose `status.expiresAt` has passed and that are not deleted yet. Failed assignments are not counted. |
| `gpuportal_quota_hard_devices` | gauge | `namespace`, `pool` | The namespace's device limit for the pool: the smallest hard limit of `<pool>.deviceclass.resource.k8s.io/devices` among its ResourceQuotas without scopes. No series: no access to the pool. |
| `gpuportal_quota_used_devices` | gauge | `namespace`, `pool` | The devices of the pool the namespace uses, as that quota counts them; absent until the quota's usage is computed. |
| `gpuportal_expiry_pods_stopped_total` | counter | `pool` | Pods the controller deleted because they still used the claim of an assignment past its deletion date. |
| `gpuportal_expiry_assignments_deleted_total` | counter | `pool` | Assignments the controller deleted at their deletion date. |
| `gpuportal_time_to_reserved_seconds` | histogram | `pool` | Time from the creation of an assignment to its `Reserved` condition becoming true (the condition's `lastTransitionTime` minus `creationTimestamp`). Buckets from 1 second to 1 day. |

The assignment, expiry and quota gauges are computed when `/metrics` is read, from the controller's cache; nothing is counted per reconcile, so they cannot drift. They name no user, assignment, claim, device or card. `namespace` is limited to the opted-in namespaces and those that still hold an admitted assignment after an opt-out: an assignment refused outside them is not counted (`gpuportal_requests_rejected_total` counts it). A pool or a namespace with no assignment has no series, rather than a zero. The 3-day window is the constant `ExpiringWindow` of `internal/controller/state_metrics.go`. The platform Prometheus keeps the target's own `namespace` label (`dra-gpu-portal`) and stores the metric's `namespace` label as `exported_namespace`, so query that label there: for example `sum by (exported_namespace) (gpuportal_assignments_expiring) > 0` lists the namespaces to remind. The number of series is bounded by phases (6) × pools × sizes × enabled namespaces for `gpuportal_assignments`, pools × enabled namespaces for the others, and pools for the histogram.

`gpuportal_time_to_reserved_seconds` is observed by the reconcile that writes the transition to `Reserved`, once its status is stored: a later reconcile, or a controller restarted after the reservation, finds the condition already true and observes nothing. A reservation that is lost and made again (the claim deleted, or a failed move) is observed again, measured from creation, so the slow end of the histogram includes such repairs. Like the other gauges, these series are served by the leading replica only.

The portal serves `/metrics` over HTTPS on `--metrics-bind-address` (`:8444` in the base; the Service `dra-gpu-portal-portal-metrics`), never on the user listener:

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `portal_http_requests_total` | counter | `route`, `code` | Requests on the user listener. |
| `portal_http_request_duration_seconds` | histogram | `route` | Request duration on the user listener, buckets 5 ms to 10 s. |
| `portal_sar_total` | counter | `result` | SubjectAccessReviews sent (`allowed`, `denied`, `error`); cached answers are not counted. |

The 95th percentile of the Admin view's latency:

```
histogram_quantile(0.95, sum by (le) (rate(portal_http_request_duration_seconds_bucket{route="/admin"}[5m])))
```

An alert worth having: that value above 2 s for 10 minutes.

### Example dashboard

`deploy/monitoring/grafana/dra-gpu-portal-dashboard.json` is an example Grafana dashboard built only on these metrics and on `up` of the two scrape jobs (`dra-gpu-portal-controller-metrics`, `dra-gpu-portal-portal-metrics`). It shows assignments by phase, pool and namespace, expiring and expired assignments, quota hard and used, pool devices and card use, placements, rejections, the queue, time to reserved (p50, p90, p99), moves, whole-card cards, expiry actions and the portal's requests. It is not installed: OpenShift's console has no Grafana. Import it into a Grafana of your own, with the Thanos querier as data source and a token of a ServiceAccount bound to `cluster-monitoring-view`; see `deploy/monitoring/grafana/README.md`. A test checks that its queries use only metric names the code registers.

### Scraping and access

The metrics carry node-level detail (card names), so the endpoints are private:

- **TLS.** Each endpoint serves TLS 1.2 or later (HTTP/1.1 only) with a service-serving certificate: the service CA writes it into `dra-gpu-portal-controller-metrics-tls` and `dra-gpu-portal-portal-metrics-tls` from the annotation on each metrics Service, and the pods reload it when it is renewed. Plain HTTP to these ports gets `400`.
- **Token.** Every request needs `Authorization: Bearer <token>`. The component checks it with a TokenReview, then a SubjectAccessReview for `get` on the non-resource URL `/metrics`: no or bad token `401`, a token without the right `403`, the API unreachable `503`. Answers are cached for one minute, so a revoked right stops working within a minute. Both ServiceAccounts hold `create` on `tokenreviews` and `subjectaccessreviews` for this.
- **Who may read.** The ClusterRole `dra-gpu-portal-metrics-reader` grants exactly `get` on `/metrics`; the ClusterRoleBinding of the same name gives it to `openshift-monitoring/prometheus-k8s`. To let another scraper or a person read the metrics, bind the role to them:

  ```sh
  oc create clusterrolebinding my-metrics-reader \
    --clusterrole=dra-gpu-portal-metrics-reader --serviceaccount=my-namespace:my-scraper
  ```

  Note that `get` on `/metrics` is a cluster-wide non-resource right: it also lets the subject read the API server's own `/metrics`. The platform Prometheus already holds it.
- **Network.** The NetworkPolicies `dra-gpu-portal-controller-metrics` and `dra-gpu-portal-portal-metrics` admit the metrics ports (8443 on the controller, 8444 on the portal) only from the `prometheus-k8s` pods of `openshift-monitoring` (labels `app.kubernetes.io/name=prometheus` and `app.kubernetes.io/instance=k8s`). The portal's user listener stays reachable from the proxy alone. `oc port-forward` (the `pods/portforward` right, held by `admin` and `edit`) reaches a pod without passing the NetworkPolicies, so for anyone holding it in the namespace the token check is the only barrier.
- **What scrapes.** The ServiceMonitors `dra-gpu-portal-controller` and `dra-gpu-portal-portal` (in the application namespace) tell the platform Prometheus to scrape the two Services over HTTPS, verifying the certificate against the service CA (ConfigMap `openshift-service-ca.crt`) for the Service's DNS name, with its own ServiceAccount token. The platform Prometheus reads them because the namespace carries `openshift.io/cluster-monitoring=true` (the install step labels whatever namespace the overlay names), and finds their targets through the Role `prometheus-k8s` in the namespace (`get`, `list`, `watch` on `services`, `endpoints`, `pods` and `endpointslices.discovery.k8s.io`) bound to `openshift-monitoring/prometheus-k8s`, Red Hat's documented pattern for such a namespace; the install does not rely on cluster-wide reads that some clusters grant `prometheus-k8s`. The objects specific to the platform stack are in `deploy/base/monitoring`; an overlay that scrapes with another stack replaces them (see [install.md](install.md#monitoring)).
- **Who may write in the namespace.** The label also makes the platform Prometheus load every other ServiceMonitor, PodMonitor and PrometheusRule in the namespace. Anyone who can create those there (the standard `admin` and `edit` roles may) can point one at a target they control and make the platform Prometheus send its own ServiceAccount token to it. The namespace must therefore be dedicated to DRA GPU Portal, and only cluster administrators may hold `admin` or `edit` in it; the preflight warns about RoleBindings that grant either. Check with `oc -n dra-gpu-portal get rolebindings -o wide`.
- **Local runs.** `--metrics-secure=false` (controller) or no `--metrics-tls-cert-file` (portal) serves plain HTTP without a token, and only on a loopback address such as `127.0.0.1:8080`; a non-loopback address is refused at start.

To read the metrics by hand as a cluster administrator (who holds `get` on `/metrics`); the token goes to curl through a pipe, never on a command line:

```sh
oc -n dra-gpu-portal port-forward service/dra-gpu-portal-portal-metrics 8444 &
oc -n dra-gpu-portal get configmap openshift-service-ca.crt -o jsonpath='{.data.service-ca\.crt}' > service-ca.crt
oc whoami -t | sed 's/^/Authorization: Bearer /' |
  curl --cacert service-ca.crt -H @- \
    --resolve dra-gpu-portal-portal-metrics.dra-gpu-portal.svc:8444:127.0.0.1 \
    https://dra-gpu-portal-portal-metrics.dra-gpu-portal.svc:8444/metrics
```

## Events and log lines

Both binaries log JSON to stderr (`log/slog`). Collect it with the cluster's log pipeline for a lasting history; the application keeps no database.

Portal events (Normal; source component `dra-gpu-portal-portal`): on a `GPUAssignment`, `PortalRenewed` and `PortalReleased` for a user's action, `AdminRenewed` and `AdminDeleted` for an administrator's; on a ResourceQuota, `AdminQuotaCreated`, `AdminQuotaUpdated` and `AdminQuotaDeleted`; on a Namespace, `AdminNamespaceEnabled`, `AdminNamespaceDisabled` and `AdminMaxDurationSet`. The message names the person. A failed event is logged and the write stands.

Controller events on the `GPUAssignment` (Normal unless noted): `Reserved`, `Released`, `Expired`, `DeletedAfterExpiry`, `PodStopped` (also recorded on the stopped pod), `Renewed`, `Shortened`, `Queued`, `NamespaceEnabled`, `ClaimRecreated`, `ReservationMoving`, `ReservationMoved`, `MoveAbandoned`, `PlacementFallback`, `PositionFallback`; Warning: `Rejected`, `QuotaExceeded`, `NoCapacity`, `MarkingTooLarge`, `Unschedulable`, `PodRejected`, `NameConflict`, `ClaimInUse`, `NamespaceDisabled`, `MoveFailed`, `AllocationLost`, `ClaimDeleted`.

Controller log lines per placement: `placement decision` (with pool, size, the chosen `card` and `cardID`, `reason`, `candidates`, `excludedCards`, and, with position preference, `position` and `positionReason`), `placement result` (`position`, `preferred`, `fallback`), `created claim`, `created allocation pod`, `reserved claim`, `removed reservation`, `deleted claim`, `assignment state changed` (assignment, namespace, phase, claim, device, requester), `deleted expired assignment`, `deleted claim before stopping its pods`, `stopped pod using the claim of a deleted assignment past its stop date` (pod, namespace, claim, assignment, deleteAfter, owner), `assignment released`, and the `reservation move ...` lines. Portal log lines per action: `assignment created` (user, namespace, name, pool, memory, duration), `assignment renewed`, `assignment released`, `admin write` (administrator, verb, resource, object, namespace), a warning when the quota or namespace writes are disabled and an info line when they are enabled again, refusals (`write refused: ...`, `assignment refused by the API`, `write rate limit exceeded`) and one `request` line per HTTP request.

When the portal refuses a state-changing request (a cross-origin POST, a public-URL refusal or a failed authentication), the log line names who sent it. On administrator routes it carries `user`. On user routes it carries `claimedUser`, the proxy's user header, which is never trusted, only logged, cut to 64 bytes with control and invisible characters replaced by `?`; `claimedUserCount` when the header was given more than once; and `tokenHash`, the first 8 hex characters of the SHA-256 of the access token, which is the prefix of the key of the revocation set. The token itself is never logged.

## Security model

- **Identity.** The proxy handles the OpenShift login with its own scope-restricted `OAuthClient` (`user:info`, `user:check-access`) and holds no cluster rights. It forwards the user's access token to the portal over TLS, and a NetworkPolicy admits only the proxy pods to the portal. The portal turns the token into the user with a TokenReview, accepts only tokens minted for its OAuth client (checked against the token's `OAuthAccessToken` record by hash), requires exactly the proxy's scopes on a scoped token, and trusts no header (the user header, when present, must equal the reviewed user). Bearer tokens are refused unless a test flag is set.
- **Sign out.** Sign out clears the portal's cookies, ends the proxy's session and sends the browser to the OpenShift login, which asks for the password again. The portal refuses the signed-out access token until it expires (8 hours at most), from a list in memory: each replica keeps its own and a restart empties it. The token itself is not revoked at the API; that needs the right to delete OAuth access tokens, which RBAC cannot narrow to the user's own. A browser session the portal cannot use (expired, revoked, or from an earlier install) is sent through sign-out to a fresh login, once within two minutes; after that a page explains it.
- **Authorisation of users.** The portal lists opted-in namespaces and asks one SubjectAccessReview per namespace: may this user create pods here? Every write re-checks without the cache: create pods in the namespace plus the exact right on the object, which is `create` on `gpuassignments` to request, `patch` on that assignment to renew and `delete` on it to release; request and renew also need the namespace opted in. A write names the assignment version the page showed (hidden UID, and generation for a renewal), and a release of an assignment that pods use needs a confirmation. A request is also protected by a CSRF token bound to the identity, an Origin check and a per-identity write rate limit.
- **The portal's rights** (ClusterRole `dra-gpu-portal-portal`): read ResourceSlices, DeviceClasses, namespaces and ResourceQuotas; create TokenReviews and SubjectAccessReviews; get OAuthAccessTokens; the policy parameter ConfigMap through a Role scoped to it; everything but status and finalizers on `GPUAssignment`; **list and create on events, cluster-wide**; **create, patch and delete on ResourceQuotas, cluster-wide**; **patch on namespaces** (no update, create or delete). Nothing on claims, pods or secrets. The event right is the widest read the portal holds: a stolen portal token could read every namespace's events (it cannot update or delete them). The quota and namespace rights are wider than the portal needs, which RBAC cannot narrow, so admission policies do.
- **The namespace fence.** `portal-namespace-protection` applies to the portal's ServiceAccount only (other identities are unaffected; it takes no parameters; its first variable holds the portal's identity, its second the opt-in label key). A namespace write by the portal must be an update of the namespace itself (no create, delete, `status` or `finalize`), must not touch `default`, `openshift`, `openshift-*` or `kube-*`, may change no label but the opt-in label (value `true` or removed) and no annotation but `gaas.dra-gpu-portal.io/max-duration` (a positive duration in the format the `GPUAssignment` policy reads, at most 32 characters, or removed), and must leave the spec, finalizers and owner references as they were. Labels and annotations are compared key by key between the object and the old object, keys added and removed included. The portal's self-check keeps namespace writes off until it has seen this policy at work, so a missing or mismatched policy fails closed. Do not scope its binding (no `matchResources` selector) in an overlay: the self-check probes only the portal's own namespace and `default`, so a scoped binding would leave other namespaces unfenced without the check noticing.
- **The quota fence.** `portal-quota-protection` applies to the portal's ServiceAccount only (other identities are unaffected; it takes no parameters, and its first variable holds the portal's identity). A quota the portal creates, changes or deletes must be labelled `app.kubernetes.io/managed-by: dra-gpu-portal`, be named `gpu-...`, have no scopes or scope selector and hold only `...deviceclass.resource.k8s.io/devices` keys. On an update the old object must pass as well as the new one, and on a delete the old one, so the portal can neither take over a foreign quota by relabelling it nor touch a namespace's CPU and memory quota. The portal's self-check keeps quota writes off until it has seen this policy deny a probe, so a missing or mismatched policy fails closed.
- **What administrators may do on the strength of the marker.** The portal acts with its own ServiceAccount for any user whose fresh review says `administer` on `gpuassignments/admin`. On that strength an administrator may renew or delete any assignment (the portal also checks that the administrator holds patch or delete on that object, which `gaas-admin` does), create, change and delete the portal-managed GPU quotas, and read the assignments, events, quotas, cards and card models of all namespaces. It may also enable and disable namespaces and set their maximum duration. An administrator cannot, through the portal, write another quota, any other label or annotation of a namespace, a system namespace, create or delete a namespace, create a DeviceClass or change a policy. The `gaas-admin` role grants nothing on namespaces or quotas, so outside the portal a portal administrator can change neither. Every such write is logged (`admin write`) and recorded as an event on the object, naming the administrator.
- **Admission policies** (ValidatingAdmissionPolicy, installed with the application): reject GPU `ResourceClaim` and `ResourceClaimTemplate` writes for pools, and allocation pod writes (including exec, attach, ephemeral containers, eviction), from anyone but the controller's ServiceAccount (with exact exemptions for the scheduler, the kube-system controllers and nodes); reject pods that request a pool as an extended resource; guard the policy ConfigMap so the controller may change only `sizes.*` keys; and validate `GPUAssignment` objects (opt-in, duration limit, offered pool and size, requester, controller-only finalizer removal).
- **Controller restrictions.** Two further policies bound to the controller's ServiceAccount limit its own writes: allocation pods only in opted-in namespaces and only in the pinned shape; pod deletes only of allocation pods and of pods whose `spec.resourceClaims` names a `gpua-*` claim, outside `default`, `openshift`, `openshift-*` and `kube-*` unless opted in, never with a grace period shorter than the pod's own; claims only in the allowed shapes for one device of a pool and owned by a `GPUAssignment`, status writes only on the assignment's `reservedFor` entry and allocation. A compromised controller token is of little use outside the GPU namespaces; it can stop (gracefully) pods that use a GPU claim, and since the controller may delete `GPUAssignment` objects at their deletion date, it can delete any assignment, which also releases its GPU. Its updates of an assignment may change neither the spec nor the owner references (only its finalizer), and only the controller and cluster administrators can write `GPUAssignment` status, so the published deletion date can be overridden only by a cluster administrator.
- **What users can never do:** create or edit GPU claims, templates or allocation pods; act through the portal in a namespace where they may not create pods; see the Admin view; request a GPU as an extended resource; write `GPUAssignment` status; remove the controller's finalizer; use a pool without quota; exceed the namespace's duration limit; see namespace or assignment names of others in the inventory.
- **Metrics.** `/metrics` of both components over TLS, readable only with a token allowed to get `/metrics` (role `dra-gpu-portal-metrics-reader`, bound to the platform Prometheus), and reachable only from the platform Prometheus pods; see [Scraping and access](#scraping-and-access).
- **Pod security.** Restricted SCC for every pod, read-only root filesystem, no added capabilities, TLS inside the cluster, default-deny ingress, no secret in the repository.
- Full details, including the threat decisions behind them: [architecture.md](architecture.md), section 9.

## Operations

Break-glass: a cluster administrator holding `update` on `gpuassignments/finalizers` can remove the release finalizer of a stuck assignment. Doing so leaves a claim reserved by nothing; delete the claim and clear its allocation by hand afterwards.

### Controller flags (`cmd/controller`)

| Flag | Default | Meaning |
|---|---|---|
| `--metrics-bind-address` | `:8443` | Metrics endpoint; `0` turns it off. |
| `--metrics-secure` | `true` | HTTPS and a bearer token allowed to get `/metrics` on every request; `false` serves plain HTTP without a token and only on a loopback address (local runs). |
| `--metrics-cert-dir` | empty (base: `/etc/metrics/tls`) | Directory with `tls.crt` and `tls.key` of the metrics endpoint, reloaded on change; must hold both. Empty: a self-signed certificate (local runs only). |
| `--health-probe-bind-address` | `:8081` | `/healthz` and `/readyz`. |
| `--leader-elect` | `false` (the base sets `true`) | Leader election, so one replica is active. |
| `--leader-election-namespace` | empty (in-cluster namespace) | Namespace of the lease. |
| `--pools` | none, required | DeviceClass names an assignment may name. |
| `--product-attribute` | `productName` (base: `model`) | Product-name device attribute. |
| `--card-attribute` | `parentUUID` (base: `uuid`) | Parent-card device attribute. |
| `--allocation-pod-image` | a UBI micro digest | Image of the short-lived allocation pod; the policy pins the same value. |
| `--allocation-pod-tolerations` | empty | Comma-separated taint keys the allocation pod tolerates (an `Exists` toleration of every effect each), for tainted GPU nodes such as `nvidia.com/gpu`; `controller-restrictions-pods` lists the same keys (`allocationPodTolerationKeys`) and admits no other toleration. Keys under `node.kubernetes.io/` and `node-role.kubernetes.io/` are refused. |
| `--opt-in-label` | `gaas/enabled` | Namespace label that must be `true`. |
| `--max-duration` | `168h` | Longest duration an assignment may request. |
| `--policy-params` | `dra-gpu-portal/dra-gpu-portal-policy-params` | Parameter ConfigMap (`namespace/name`); empty publishes nothing and reserves no card. |
| `--packing` | `least-remaining` | `least-remaining` or `none`. |
| `--serialize-per-pool` | `true` | One placement at a time per pool. |
| `--serialize-timeout` | `5m` | Longest a request holds its pool. |
| `--position-attribute` | empty (base: `partition`) | Position-on-card attribute. |
| `--position-preference` | on if the attribute is set (base: `false`) | Prefer the position that keeps larger shapes. |
| `--move-unused-reservations` | `false` | Move unused reservations to fuller cards; the ConfigMap key overrides it. |
| `--move-interval` | `5m` | Shortest time between two moves of a pool; the ConfigMap key overrides it. |
| `--expiry-grace` | `72h` | Time from an assignment's expiry to its deletion, `0` to `720h`, and the minimum notice between a published date and the date; at that date the pods still using its claim are stopped. Changing it moves published dates only later (see "Deletion after expiry"). |

### Portal flags (`cmd/portal`)

| Flag | Default | Meaning |
|---|---|---|
| `--listen` | `127.0.0.1:8080` (base: `:8443` with TLS) | User listener, for the proxy only; must be loopback unless `--allow-non-loopback` and TLS are set. |
| `--allow-non-loopback` | `false` | Allow a non-loopback listener (needs the TLS files). |
| `--tls-cert-file`, `--tls-key-file` | empty | TLS 1.2+ certificate pair, reloaded on change. |
| `--health-probe-bind-address` | `:8081` | `/healthz` and `/readyz` only. |
| `--metrics-bind-address` | `127.0.0.1:8082` (base: `:8444` with TLS) | `/metrics` only, never the user listener's port; must be loopback unless the metrics TLS files are set. |
| `--metrics-tls-cert-file`, `--metrics-tls-key-file` | empty (base: `/etc/metrics/tls/tls.crt`, `tls.key`) | TLS 1.2+ certificate pair of the metrics listener, reloaded on change; with them every request needs a bearer token allowed to get `/metrics`. Without them: plain HTTP, no token, loopback only. |
| `--opt-in-label` | `gaas/enabled` | Opt-in label key. |
| `--token-header` | `X-Forwarded-Access-Token` in the base | Header with the user's access token. |
| `--required-token-scopes` | the proxy's two scopes | Scopes a scoped token must carry, exactly. |
| `--accept-bearer` | `false` | Accept `Authorization: Bearer` (tests only). |
| `--oauth-client` | `dra-gpu-portal` | Only tokens of this client are accepted. |
| `--user-header` | `X-Forwarded-User` in the base | Must match the token's user when present. |
| `--identity-cache-ttl` | `60s` (max 5m) | How long a token's identity is reused. |
| `--admin-cluster-role` | `gaas-admin` | Role name reported at start; the check is on the marker permission. |
| `--sar-cache-ttl` | `30s` (max 5m) | How long access answers and namespace lists are reused. |
| `--namespace-concurrency` | `8` (1 to 64) | Access reviews run at once. |
| `--request-timeout` | `15s` | Limit of the API calls of one request. |
| `--pools` | none, required | Same as the controller. |
| `--product-attribute`, `--card-attribute` | `productName`, `parentUUID` (base: `model`, `uuid`) | Same as the controller. |
| `--policy-params` | `dra-gpu-portal/dra-gpu-portal-policy-params` | Read for whole-card markings and the namespace default maximum. |
| `--default-duration` | `24h` | Duration the Assign form proposes (capped at the namespace's maximum). |
| `--max-duration` | `168h` | Same as the controller; a namespace's shorter limit applies instead. |
| `--public-url` | empty (base: the `publicURL` key of the ConfigMap `dra-gpu-portal-portal-config`, through the environment variable `PORTAL_PUBLIC_URL`) | The portal's external URL, `https://host[:port]` with no path. Writes are accepted only from this origin. Empty and no environment variable: writes are refused with 503 and a banner; reads keep working. The install step writes it from the Route host. |
| `--docs-url` | empty | https URL of the full user guide (no user information), linked from the Help page as "Full user guide". Empty: the page says the guide ships with the release. |
| `--namespace` | the pod's own namespace (read from its ServiceAccount mount) | Where the quota and namespace fence checks make their dry runs. If it is empty and cannot be read, the Admin view's quota and namespace writes stay disabled. The base does not set it. |
