# Administrator guide

This guide is for the administrators of OpenGPUaaS: the people who decide who gets which GPUs. It is written for someone who has never seen the product. The first part explains how the platform works; the second gives each task as steps, with the page of the portal to open. The reference sections after them hold the details. The portal shows this same text on the Guide tab of its Admin view. For installation see [install.md](install.md); for the design see [architecture.md](architecture.md); what users read is [the user guide](user-guide.md).

## How the platform works

### Pools, cards and slices

- A **card** is one GPU in a node of the cluster.
- A **pool** groups every card of one model, whatever node it is on. Users choose a pool, never a node or a card.
- A **slice** is a part of a card with its own memory, cut by the card's MIG feature (for example 10 GB or 20 GB). Users reserve a slice of a size the pool offers, or, in a pool of cards without MIG, one or more whole cards on one node.
- The sizes come only from what the GPU driver publishes for the cards. The platform never computes a size or a fit from free memory.

### Static MIG and Dynamic MIG

- **Static MIG** is the default. Each card is cut into a fixed layout of slices outside the product (MIG Manager or `nvidia-smi`, then a restart of the driver's GPU plugin). A pool offers exactly the sizes that are cut. A slice is free when no reservation holds it. When no slice of the size asked for is free, the user reads "Pool X is full, contact the administrator."
- **Dynamic MIG**, where the driver cuts slices on demand, is a Technology Preview, not for production.
- The Pools page shows each pool's detected mode and each card's fixed layout, slice by slice. When the cards publish another mode than the one set, the pool shows a mode mismatch and new reservations there wait; nothing running is touched.

### Teams and the team label

- A **team** is every namespace with the same value of the team label (by default `opengpuaas.io/team`). The label is set by cluster administrators or by the cluster's provisioning, never by users.
- A namespace without a team label gets no GPU.
- An optional organisation label groups teams for the billing report.

### Service levels and the level label

- A namespace's **service level** is the value of a second label, the level label (by default `opengpuaas.io/level`), set like the team label.
- The levels are an ordered list, lowest first: by default `default`, `gold`, `premium`. A level opens the default pools, the pools of its own level and those of every lower level.
- Each level has a default and a maximum duration for Timed reservations (by default 3 days and 30 days).
- A namespace with a team but no level, or a level that is not configured, gets no GPU.

### Team quota per pool

- Each team has a **quota** per pool, in GB of GPU memory, shared by all its namespaces. A whole card counts for its full memory.
- The quota is the pool's quota per team unless the team has its own. A team may also have a lifetime limit: the part of the quota its Lifetime reservations may hold.
- A request that would take the team over its quota is refused at once with the figures, per namespace. Nothing is queued for quota.

### Timed and Lifetime reservations

- A **Timed** reservation runs to its end date. Its users may extend it up to the maximum of the namespace's level. At its end date it expires; it keeps running until its deletion date (3 days later by default), when its pods are stopped and the GPU goes back to the pool.
- A **Lifetime** reservation never expires. Users request it; until an administrator approves it, and while it does not fit the team's lifetime limit, it runs as Timed.

### Idle release of Timed reservations

- A reservation whose GPU shows no activity for the idle threshold (4 hours by default) is flagged **Idle**, for its team and for the administrators.
- With idle release on (the default), an idle Timed reservation is released after the release delay (48 hours by default). Its users are warned before (the shorter of a day and half the delay). Using the GPU withdraws the release.
- Lifetime reservations are never released for being idle. While the activity cannot be measured, nothing is flagged or released.

### What is billed, and to whom

- What is **reserved** is billed, not what is used: GB-hours for slices (a GB held for an hour), card-hours for whole cards.
- The hours are priced with the pool's price weight in force at the time, in cost units, which are not money.
- The bill goes to the namespace's team, and to its organisation when the organisation label is set. The GPU activity is shown beside it and never billed.

### What the platform never does

- It never writes to nodes and, in this release, never cuts a card: the slice layout is changed outside the product.
- It never stops a running reservation because a rule changed. A lowered quota, level or maximum, a team switched off or a namespace that lost its team applies to new requests and extensions; what runs keeps running to its end date.
- It never deploys the users' workloads, and never sets the team or level labels by itself.

## How to work with it

### Give a namespace GPU access

1. Open the Admin view, tab **Namespaces**.
2. Find the namespace and set its **Team** and its **Level**, then press **Save**. The save changes the namespace's labels with your own cluster rights: it needs the right to patch namespaces, which a cluster administrator has. Without it, the page shows the labels read-only.
3. Without the portal, a cluster administrator runs `oc label namespace <namespace> opengpuaas.io/team=<team> opengpuaas.io/level=<level>` (with the label keys in force, shown on the **Settings** tab).
4. Open the **Teams** tab: the team appears with its namespaces and the pools it may use.

### Raise a namespace's level

1. Open the Admin view, tab **Namespaces**.
2. Choose the new **Level** of the namespace and press **Save** (or run `oc label namespace <namespace> opengpuaas.io/level=<level> --overwrite`).
3. The namespace may now use the pools of the new level. Its running reservations keep their end dates; its users may extend them up to the new maximum.

### Mark pools default, open a pool to a team, set quotas

1. Open the Admin view, tab **Pools**. A pool appears on its own for each card model the driver publishes.
2. For a pool, set its **Display name**, its **Service level** (empty for a default pool, which every team may use), its **Quota per team** and its **Lifetime limit per team**, then press **Save**.
3. To change one team only, open the **Teams** tab and choose the team.
4. Under **Pools for this team**, switch a pool on or off for the team, or give it a non-default pool, and set a **Quota override** or a **Lifetime limit override**; press **Save**. **Use the pool defaults** removes the overrides.
5. **GPU for team** switches the whole team on or off. A team switched off keeps its running reservations to their end; new requests and extensions are refused.

### Approve, refuse or switch a Lifetime request

1. Open the Admin view, tab **Approvals**. The tab shows the number of requests waiting.
2. For each request, read the team, the pool and size, and the team's lifetime limit.
3. Press **Approve**, or write a reason (the requester reads it) and press **Refuse**. A decision is final: to undo it, delete the reservation.
4. To make a Timed reservation Lifetime without a request, use **Make Lifetime** on the **Reservations** tab.

### Delete or renew any reservation

1. Open the Admin view, tab **Reservations**. Filter by namespace, pool or status if needed.
2. Open a row's detail panel for its device, pods, usage and dates.
3. Choose **Renew** to set a new duration, counted from the reservation's creation, or **Delete** to give its GPU back. Each asks for confirmation.
4. A deleted reservation whose pods still run waits until the date shown as "pods stopped on"; then its pods are stopped and the GPU goes back to the pool.

### Turn idle release on or off and set its delay

1. Open the Admin view, tab **Settings**, card **Idle reservations**. It shows the idle threshold, whether idle release is on, and its delay.
2. The portal never changes these settings. Copy the command shown under the value to change and have a cluster administrator run it.
3. The controller reads the new value at once. Turning idle release off withdraws every release already scheduled.

### Read the usage and the billing report, and export it

1. Open the Admin view, tab **Reservations**. The usage of each reservation (active, idle since, release at) and its peak over the reserved size are in its row and its detail panel. The page queries no monitoring system: the figures are those the platform publishes on each reservation, at most every 5 minutes.
2. Open the **Billing** tab. Choose the month and how to group (team, organisation, pool), then press **Show report**.
3. Press **Export CSV** or **Export JSON** for every billable interval of the month, for a billing system. A month still running shows "As of" and its figures grow; a closed month no longer changes.
4. Hours without a price weight are shown as unpriced, never as zero: set a price weight on the **Pools** tab so that later hours are priced.

### Read the trail

1. Open the Admin view, tab **Teams**, and choose a team. Its **Trail** card lists the administrators' changes to its settings: when, who and what.
2. The **Pools** tab shows the same for each pool.
3. The **Reservations** tab ends with the **History** of renewals, deletions and other events. Events expire, so the history is best effort; the cluster's audit log is the complete record.

### What each alert means and what to do

- **Mode mismatch** (Pools): the cards of the pool publish another MIG mode than the one set. New reservations in the pool wait. Align the setting with the cards, or the cards with the setting.
- **Pool full** (users read "Pool X is full, contact the administrator."): no slice of a size is free. See the **Fragmentation** tab for what holds the cards; free or add capacity, or ask users to release what they do not use.
- **Quota exceeded** (Teams): the team holds more than its quota in a pool, usually after the quota was lowered. Nothing running is stopped; new requests and extensions of the team are refused until its use is under the limit. Raise the quota or let reservations end.
- **No level** (Namespaces, and the user's My namespaces): the namespace has a team but no configured level, so it gets no GPU. Set its level.
- **Sharing not safe** (Pools): slices of the pool could be shared between teams on a card that is not cut by MIG. Only MIG slices may be shared; fix the cards or the pool, see the install guide's preflight checks.

### Where the settings live and who applies them

- **Pools and teams** (quotas, levels of pools, access, price weights) live in the `GPUPool` and `GPUTeam` objects. Administrators change them from the **Pools** and **Teams** tabs; each change is recorded in the trail.
- **Namespace labels** (team, level, organisation) live on the namespaces. Cluster administrators set them, from the **Namespaces** tab with their own rights or with `oc`.
- **Cluster settings** (label keys, service levels and their durations, idle threshold and release, MIG mode) live in the `OpenGPUaaS` object named `cluster`. The **Settings** tab shows them and previews a change of label keys; a cluster administrator applies the command it shows. The portal never writes its own configuration.

## Reference

The sections below give the details behind the tasks above.

## Pools

A pool groups every card of one model in the cluster, whatever node it is on. A pool is a `DeviceClass` that selects one product name. Cards with the same model but different memory are different pools.

- Create one DeviceClass per card model in the DRA driver's installation. The scheduler picks the card inside the pool; the driver's shared counters, not this project, prevent a card from being over-sliced.
- List the pool names in `--pools` on both the controller and the portal (comma-separated DeviceClass names, in the same order), in the ConfigMap key `pools`, and in the policy variables that carry pools (see the install guide). The controller accepts only these pools and never an arbitrary class named in a request. A `GPUReservation` naming another pool gets reason `UnknownPool`.
- The allowlist is a flag, so adding a pool needs a rollout of the controller and the portal and the matching policy patches.
- Every DeviceClass of the GPU driver must be a pool, or be disabled in the driver's installation. The write protection covers only the pools in the list, so a broad driver class such as `gpu.nvidia.com` that is not a pool would let a user claim a GPU outside the rules. The controller logs a warning at start for any class that selects a pool driver's devices without being a pool.
- **Removing a pool.** In this order: (1) release the pool's assignments, or let them expire. Once `gpu-claim-write-protection` no longer lists the pool, a namespace editor may edit or delete the pool's existing claims, so none may be left. (2) Prepare the overlay with the pool removed from the controller's and the portal's `--pools`, the pool lists of the policies and the ConfigMap key `pools`. (3) Delete or disable the pool's DeviceClass in the driver and apply the overlay back to back. Between the two, a request for the pool gets `Pending` with reason `DeviceClassNotFound` (its `sizes.<pool>` key is dropped at once), then `UnknownPool` once the new flags are in force. Run preflight after both: check 14 fails while the class still exists and is pinned to a pool driver, check 15 while the lists disagree. The operator holds the change until the class is gone (`docs/olm-packaging.md`).
- Device attributes: `--product-attribute` (default `productName`, recorded in `status.model`) and `--card-attribute` (default `parentUUID`, identifies the parent card, recorded in `status.card`). The attribute names are written into claim selectors, so each must be a valid DRA attribute name (an optional DNS subdomain and `/`, then a C identifier of at most 32 characters). The shipped base sets `model` and `uuid` for the simulated driver. Every device of a card must carry the card attribute: the selectors guard on its presence, and a card can be marked whole-card only if all its devices carry it.

## Sizes

Sizes are never configured. The controller reads each pool's devices, capacities and counters from the driver's `ResourceSlice` objects and publishes the offered sizes into the policy parameter ConfigMap (`opengpuaas/opengpuaas-policy-params`), under the keys `sizes.<pool>`, as comma-separated canonical quantities, smallest first (for example `20Gi,40Gi,80Gi`). It refreshes on slice changes (debounced to two seconds) and at least every ten minutes, and removes keys of pools no longer listed.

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

A namespace gets GPUs only with a team: the team label (key `teamLabel` of the policy parameters, default `opengpuaas.io/team`) set and not empty. Only a cluster administrator sets or removes it, with `oc label namespace <namespace> opengpuaas.io/team=<team>` (remove it with `oc label namespace <namespace> opengpuaas.io/team-`): the portal writes no namespace and the `opengpuaas-admin` role grants no right on namespaces. No policy locks a cluster administrator out. Removing the label stops nothing by itself: new assignments are refused, and existing ones keep their GPUs until they are released, or deleted (by an administrator, or by the controller at their deletion date after expiry), and cannot be renewed (condition `TeamAccess` false, reason and event `NoTeamLabel`, `TeamChanged` or `TeamDisabled`). "Reclaim now" and a list of disabled namespaces that still hold GPUs are designed for a later milestone and not built.

## Whole-card marking

An administrator can reserve cards of a Sliced pool for whole-card use: on the Admin Pools page, tick the cards under "Cards reserved for whole-card use" and save. The page writes the pool's `GPUPool`; with `oc` it is the same field:

```yaml
spec:
  wholeCardOnlyCards: [GPU-B-1, GPU-B-2]   # values of the card attribute, at most 64
```

A marked card offers only its full-card size. It is excluded from the inventory's free counts for smaller sizes, is never a candidate for them, and the `any` alternative of a claim excludes it explicitly so that the scheduler cannot fall back onto it. A request of the full-card size prefers marked cards. Values that match no card are ignored (the page shows them as "not found in the pool" so that they can be unticked).

- Portal administrators and cluster administrators write the field; the change is in the pool's trail. The controller and the portal read it. The controller reads it at once (the `GPUPool` change requeues the pool's reservations); no rollout is needed. A pool in whole-card mode holds none. **Upgrading from 0.1:** the `fullCardOnly.<pool>` keys of the policy parameters are no longer read, so the cards they list stop being reserved. Before upgrading, copy each list into the `wholeCardOnlyCards` of the pool's `GPUPool` (the card values are the same), then remove the key. A controller that finds such a key logs an error and records the event `OldWholeCardKey` on the pool's `GPUPool`.
- A claim that is already allocated is never recreated because the marking changed. A claim still waiting for the scheduler that could now land on a newly marked card is deleted and made again with the current exclusion (event `ClaimRecreated`).
- A marking that names too many cards for one claim selector is refused: reason `MarkingTooLarge`, event `MarkingTooLarge`, retried every 60 seconds. Shorten the list.
- The metric `opengpuaas_full_card_only_cards` shows how many marked cards each pool has.

## Packing and position preference

The position preference is **experimental**: off in the base, and its effect on placement cannot be observed on the simulated driver (only the ordering and the fallback are; see the caveat below). Packing itself is on by default and verified end to end.

Settings (controller arguments; defaults in the flag table):

| Setting | Default | Effect |
|---|---|---|
| `--packing` | `least-remaining` | Among the cards that can take a request, the claim prefers the one with the least remaining capacity, then any card. `none` leaves the card to the scheduler. |
| `--position-attribute` | empty (the base sets `partition`) | The device attribute giving a device's position on its card. Empty: no position preference. |
| `--position-preference` | on when `--position-attribute` is set, otherwise off (the base sets `false`) | A packed claim first prefers, on its preferred card, the free device that leaves the most larger shapes available, then the lowest position. |

Packing is expressed in the claim as an ordered list of alternatives (`position`, `preferred`, `any`). An allocation result names the one used, such as `gpu/preferred`; a result on another card than preferred records the Normal event `PlacementFallback`, and a miss of the position records `PositionFallback`.

Caveat for real GPUs: the position rule is proven on a synthetic overlapping model in unit tests and verified on the simulated driver, whose partitions do not overlap, so only the ordering and the fallback are observable there. Keep `--position-preference` off on real GPUs until the NVIDIA driver's position attribute and the rule have been verified on overlapping MIG placements (see [Re-check on real GPUs](real-gpu-test.md#7-re-check-on-real-gpus)).

## One placement at a time per pool

`--serialize-per-pool` (default true): an assignment whose claim exists but is not yet reserved holds its pool; later requests of the same pool wait with reason `Queued` (and event `Queued`, with their position) in creation order, so each placement sees the previous one. Different pools are independent. An assignment stops holding the pool when its allocation pod is unschedulable or refused, or after `--serialize-timeout` (default 5m), so a pool is never blocked for good. With the setting off, requests are placed at once and may spread across cards through the scheduler's fallback.

## Duration limits

An assignment's duration may not exceed, in order of precedence: the namespace's limit, then the cluster maximum.

- Cluster maximum: `--max-duration` (default 168h) on the controller and the portal, and `maxDuration` in the policy ConfigMap (the default limit of admission). Keep the three equal.
- Per namespace: the annotation `opengpuaas.io/max-duration` on the namespace (a duration such as `48h`). Without it, the ConfigMap's `maxDuration` applies. An annotation that is not a valid duration is refused at admission with a message naming it.
- The portal's Assign form proposes `--default-duration` (default 24h) capped at the namespace's maximum. A portal administrator sets a namespace's limit on `/admin/quotas`; a cluster administrator may also set it with `oc annotate namespace <namespace> opengpuaas.io/max-duration=48h`. The default of all namespaces is the `maxDuration` key of the policy parameters.
- The controller recomputes the expiry on every reconcile from the creation time and the current `spec.duration`, bounded by the namespace maximum and the cluster maximum. Renewing takes effect (events `Renewed`, `Shortened`); lowering a maximum shortens running assignments and raising it re-extends those it had capped. While the assignment has no team access (condition `TeamAccess` not `True`) or its pool is switched off, a later expiry is deferred and the condition says so.

## Deletion after expiry

`--expiry-grace` on the controller (default `72h`, from `0` to `720h`; the base does not set it) is the time between an assignment's expiry and its deletion date. The controller refuses to start with a value outside these bounds.

- **At expiry** the assignment turns `Expired`; `status.deleteAfter` holds the deletion date and the `Expired` condition and event say when it will be deleted. My namespaces shows "Will be deleted on", the Admin view's column "Deleted on / pods stopped on". Renewing before the deletion date clears both.
- **The published date is authoritative and only moves later.** It is the latest of the date already published, the expiry plus the grace, and the first publication plus the minimum notice, which is the grace itself (none for a grace of 0). The controller acts on a date only after a reconcile has read it back from the API server, never in the reconcile that set or moved it. So raising `--expiry-grace` moves the dates of expired assignments later at their next reconcile, and lowering it moves none earlier; lowering a namespace's or the cluster's maximum duration, which expires running assignments at their next renewal, gives them their full grace from then; and the first rollout of this version gives assignments that expired long ago (and have no date) now plus the grace, instead of deleting them at once. A grace of 0 (tests and development clusters) publishes the expiry itself, and the assignment is deleted on the next reconcile.
- **At the deletion date** the controller deletes the `GPUReservation` (Normal event `DeletedAfterExpiry`; the delete carries the object's UID and version, so a renewal made at that moment wins). The release then stops the pods that use the claim, as listed in the claim's `status.reservedFor`: each such pod whose UID matches the entry and whose `spec.resourceClaims` names the claim is deleted once, without a grace period of its own, so its `terminationGracePeriodSeconds` applies; a pod already terminating is left to finish. Before that the claim is deleted when it carries the scheduler's `resource.kubernetes.io/delete-protection` finalizer (as a claim the scheduler allocated does), so the scheduler gives it to no new pod while it stays allocated for the pods still stopping. Without that finalizer the controller does not delete the claim before its pods are gone and logs a warning ("the claim has no delete-protection finalizer"): a replacement made by a stopped pod's owner may then be given the claim and is stopped in turn, until no pod uses it. Each stopped pod gets a Normal event `PodStopped` on itself (in the user's namespace) and on the assignment (in the Admin view's history), naming the pod and, when it has one, its owner. The assignment is `Releasing` with reason `StoppingPods` and is looked at again every 5 seconds to 1 minute (and whenever the claim changes) until no pod uses the claim; then the usual release removes the reservation and the claim, and the assignment goes. The pods are deleted, not evicted: PodDisruptionBudgets are not consulted.
- **Owners of controller-managed pods** (Deployments, ReplicaSets, StatefulSets, Jobs, DaemonSets) are not touched. Their controller makes a replacement pod at once, which stays `Pending` (the scheduler reports that the claim is being deleted, then that it does not exist). The `PodStopped` event names the owner; tell the namespace's users to scale such workloads down or move them to a new assignment before the deletion date.
- **Released assignments** whose pods still use the claim wait with `ClaimInUse`; when the release starts waiting, the controller stores a stop date in `status.deleteAfter` (an expired assignment keeps its deletion date; any other gets the later of its expiry plus the grace and now plus the grace), names it in the `ClaimInUse` message, looks again at that date, and then stops those pods too. The date does not change afterwards, whatever is done to the spec of the terminating assignment. My namespaces shows it as "Pods stopped on", the Admin view as "pods stopped on". Removing a namespace's team label changes none of this: its assignments expire and are deleted like any other.
- Pods that do not use the claim, pods that reference it but are not in `reservedFor` (not started with it), pods listed in `reservedFor` that do not reference it, and pods outside the assignment's namespace are never stopped.
- **System namespaces.** If a namespace in a system range (`openshift-*`, `kube-*`, `default`, `openshift`) had the team label and lost it while an assignment still has pods there, the policy `controller-restrictions-pods` refuses the stop: the controller retries with errors in its log and the assignment stays `Releasing` with reason `StoppingPods` until a cluster administrator stops those pods.
- **Who can move the date.** Only the controller and cluster administrators can write `GPUReservation` status (the `edit`, `admin` and `opengpuaas-admin` roles grant no right on `gpureservations/status`), so the published deletion date in `status.deleteAfter` can be overridden only by a cluster administrator.
- **The policy `controller-restrictions-assignments`** (no parameters; its first variable is the controller's identity) narrows the controller's `delete` on `GPUReservation`, which RBAC cannot: the controller may delete an assignment only when the stored object is in phase `Expired`, its `Expired` condition is true and it has `status.deleteAfter`. Admission has no clock, so the policy does not check that the date has passed; the controller does. The ClusterRole grants no `deletecollection`. The controller's updates of an assignment (it only adds and removes its finalizer) may change neither the spec nor the owner references, so a stolen controller token cannot hand a live assignment to the garbage collector through a dangling owner. Other identities are not affected.

## How deleting and expiry work

This is what the Reservations page of the Admin view refers to under its table.

- **Deleting a reservation** gives its GPU back to the pool. While no pod uses it, it goes at once. While pods still use it, the reservation waits until a stop date, shown in its detail panel as "pods stopped on": the reservation's own deletion date if it had one, otherwise the later of its end date plus the grace period and the moment of the delete plus that grace period. The grace period is three days unless it was set to another length at install time (from none to 30 days). On that date the platform stops those pods, each within its own termination grace period, and then gives the GPU back.
- **An expired reservation** is deleted on the date shown in its detail panel under "Deleted on". The date is set when it expires and is never moved earlier. On that date the platform first stops the pods that still use the reservation, then gives the GPU back.
- **Renewing** sets the duration counted from the creation of the reservation, within its namespace's maximum.
- **A reservation that lost its team access** (its namespace has no team label any more, moved to another team, or its team is switched off) cannot be renewed and runs until its end date. Nothing is stopped. Its detail panel says what gives access back.
- **The usage figures** are what the platform publishes on each reservation, at most every 5 minutes; the portal queries no monitoring system. The Usage header sorts the table by the peak over the reserved size (again to reverse); reservations without the figure come last. The table can also be sorted by GPU use, last activity, usage state (Active, Idle with the longest first, Release at with the soonest first, Unknown) or suggested size with the `sort` parameter of the page's address (`use`, `activity`, `state`, `suggested`; a leading `-` reverses).

## The Admin view

Only holders of the `opengpuaas-admin` role see these pages. A fresh install has none unless `scripts/install.sh` was given `--admin-user` or `--admin-group`; it warns at the end when nobody holds the role, and `scripts/preflight.sh` warns too. Add or remove administrators with `scripts/grant-admin.sh --user <name>` (or `--group <name>`, `--remove` to withdraw), which keeps them in one ClusterRoleBinding, `opengpuaas-admins`, keeps the subjects already there, and refuses `system:` names such as `system:authenticated`, which would make every logged-in user an administrator. It never changes another binding to `opengpuaas-admin`, and uninstall deletes only `opengpuaas-admins` (see the install guide, "Portal administrators"). The portal asks the API server, fresh on every request and never from the cached `/api/v1/me` answer, whether the user holds the marker permission (verb `administer` on `gpureservations/admin`). Non-admins get "not found" on every `/admin` route, so the surface is not advertised; a failed review answers 503. Every write goes through the portal's hardened write path (fresh identity, CSRF token bound to the identity, Origin check, body limit, 10 writes per minute per identity) and produces one structured log line (`admin write`: admin, verb, resource, object, namespace).

### `/admin`: assignments and history

- A table of all assignments of all namespaces (namespace and name, requester, pool and size, phase with the "expired", "expiring" or "being released" badge and the reason, device and card, number of pods using it, expiry and duration, and the deletion date of an expired assignment or the date the pods of a released one are stopped). Filters by namespace and by phase. The table shows at most the first 200 matching assignments, by namespace and name, and says how many it shows of how many (filter to see the others).
- **Renew**: a duration counted from creation, within the namespace's maximum. Refused when the assignment lost its team access or its namespace has no team (the button is then absent), when its team is switched off, when the assignment is being released or has `Failed`.
- **Delete**: removes the `GPUReservation`; the controller releases its reservation and claim. When pods use the assignment the button is "Delete..." and leads to a confirmation page that lists the pods; the delete goes through only on that confirmation. A claim in use is kept (reason `ClaimInUse`) until the pods are gone, or until the stop date the release stores (the expired assignment's deletion date, else the later of its expiry plus `--expiry-grace` and the deletion plus the grace), when the controller stops them; the confirmation page says which, and the table shows it as "pods stopped on" (see "Deletion after expiry").
- Both writes carry the identity (UID) of the assignment the page showed, and Renew its generation; if the assignment changed or was made again under the same name, the portal answers "Changed since you looked" and writes nothing. Each needs the exact right on that object (patch or delete), checked fresh, which `opengpuaas-admin` grants everywhere. Each leaves a Normal event on the assignment, `AdminRenewed` or `AdminDeleted`, naming the administrator, visible to the namespace's users.
- **History**: the 50 most recent events about `GPUReservation` objects in every namespace, newest first, with time, assignment, reason (warnings highlighted), message, count and source. Source is what the event says it comes from: its reporting controller, else its source component. A row whose claimed source is neither the controller nor the portal carries the mark "other source". The history is best effort: events expire (the cluster decides when), anyone who may create events in a namespace may write one and name any source, so an unmarked row is not proof of origin either. The portal reads at most 500 events in one call and reuses that read for 10 seconds (an event the portal records refreshes it); if more events exist, the page says that some may be missing. The audit record is the portal's log.

### `/admin/quotas`: namespaces and GPU quotas

- One card per namespace, by default the opted-in ones and those holding a GPU quota (a link shows every namespace; use it to see a namespace that is not listed). Each card says whether the namespace is enabled and its longest duration, and, for a namespace that is not enabled, the `oc label` command a cluster administrator runs to enable it. For each configured pool: the quota the portal manages, and any other quota that names the pool, read-only (a scoped quota is marked "gives no access", because the controller ignores it).
- The portal writes no namespace: a cluster administrator gives one a team, moves it or removes its team with `oc label`, and sets its maximum duration with the annotation `opengpuaas.io/max-duration`. Removing or changing the team refuses new assignments (in the old team) and renewals and stops nothing: the assignments the controller has admitted keep their GPUs until they are released or deleted, their condition `TeamAccess` turns false (`NoTeamLabel` or `TeamChanged`), and the namespace keeps its GPU quotas. A `GPUTeam` with `enabled: false` switches a whole team off the same way (`TeamDisabled`).
- The portal manages one quota per namespace and pool, named `gpu-<pool>` (dots become dashes; shortened with a hash if too long), labelled `app.kubernetes.io/managed-by: opengpuaas`, annotated with its pool, without scopes, holding only `<pool>.deviceclass.resource.k8s.io/devices`. You can create it (only in an opted-in namespace), change the device count (0 to 10000) or delete it. Each write is conditioned on the version of the quota the page showed (UID and resource version); a quota changed meanwhile gives "Changed since you looked". A quota with another name or label is never written, and a create is refused if the name `gpu-<pool>` is already taken. Each write leaves an event on the quota (`AdminQuotaCreated`, `AdminQuotaUpdated`, `AdminQuotaDeleted`). Deleting a quota withdraws the namespace's access to the pool: new requests are refused with `NoPoolAccess`. Assignments that already hold a device are not touched.

### `/admin/fragmentation`

Per pool and card: whether the card is whole, partly used or full, devices and memory in use, the remaining shapes with their free devices (and the devices held back on whole-card cards), and the assignments that hold devices of the card, each with its pods; a holder that no pod uses on a partly used card is marked. The inventory behind it is at most a few seconds old; the assignments are read at once.

### `/admin/pools`: models without a pool

- Lists the card models of the drivers of your pools that the ResourceSlices show and that no configured pool selects, with the number of devices in no pool. **The portal creates no DeviceClass.** A new pool must be protected from its first second, so a cluster administrator applies the pieces together. For each model the page writes, ready to copy: (1) the `DeviceClass` manifest (a selector on the driver and the product name, proposed name `<model as a label>.<driver>`); (2) the new `--pools=` argument, the current pools plus the new one, for the controller and the portal; (3) the overlay patches that set the list at once in the policy parameters (`pools`), in the four write-protection policies and in the two Deployments. Apply them in your private overlay and run the install again. The indices are those of `deploy/base`; check them against your overlay.
- No manifest is written, with the reason, when the model has no product name, when a DeviceClass that is not a pool already selects it (add that class to the pools or remove it), when a pool selects only some of its devices, when the name or driver holds characters the page does not write into a selector, or when the proposed name is taken.
- **Allowlist mismatch.** If the portal's `--pools` differ from the controller's (the `pools` key of the policy parameters), or that ConfigMap cannot be read, the page shows a red notice and no `--pools` and no patches, because a list built from the portal's pools would replace the controller's by another. Align them first.
- A catch-all pool for every card is out of scope: each pool selects one model.

### `/admin/billing`: billing report and exports

The Admin view's **Billing** tab shows every team's and organisation's monthly consumption and cost units, with the CSV and JSON exports of the month's intervals; each pool's price weights are set on the Pools page, and the retention of the billing records is shown on the Settings page.

## Metrics

The platform Prometheus (`prometheus-k8s` in `openshift-monitoring`) scrapes both components every 30 seconds; the metrics are in the console under Observe, Metrics, and in the Thanos querier, for example `up{namespace="opengpuaas"}`. How it is wired is in [Scraping and access](#scraping-and-access) below.

The controller serves `/metrics` over HTTPS on `--metrics-bind-address` (`:8443`; the Service `opengpuaas-controller-metrics`). Besides the standard controller-runtime and Go metrics:

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `opengpuaas_pool_devices` | gauge | `pool`, `size`, `state` | Devices of a pool per size: `total`; `free` (could be allocated now, each counted on its own); `held` (would be free but held back on whole-card cards). |
| `opengpuaas_card_remaining_ratio` | gauge | `pool`, `card` | What remains of a card, 0 (full) to 1 (unused). Names the card. |
| `opengpuaas_placements_total` | counter | `pool`, `result` | `position`, `preferred`, `fallback` or `none`. |
| `opengpuaas_requests_rejected_total` | counter | `reason` | Refused or held back, by reason (`UnknownPool`, `UnknownSize`, `NoCapacity`, `NoPoolAccess`, `QuotaExceeded`, `Rejected`, `MarkingTooLarge`), counted when first reported. |
| `opengpuaas_queue_length` | gauge | `pool` | Assignments queued (reason `Queued`). |
| `opengpuaas_full_card_only_cards` | gauge | `pool` | Cards reserved for whole-card use that the pool has. |
| `opengpuaas_assignments` | gauge | `phase`, `pool`, `size`, `namespace` | GPUReservations by phase (`Pending`, `Reserved`, `Expired`, `Releasing`, `Failed`, or `None` before the first reconcile), pool, size and namespace. `size` is the size as the pool publishes it in `sizes.<pool>` (`20Gi`, whatever the assignment wrote, for example `20480Mi`); a size the pool does not publish, and a pool not in `--pools`, are `unknown`. |
| `opengpuaas_assignments_expiring` | gauge | `pool`, `namespace` | Assignments that end within 3 days: `status.expiresAt` is later than now and at most 72 hours away. Failed and deleted assignments are not counted. |
| `opengpuaas_assignments_expired` | gauge | `pool`, `namespace` | Assignments whose `status.expiresAt` has passed and that are not deleted yet. Failed assignments are not counted. |
| `opengpuaas_quota_hard_devices` | gauge | `namespace`, `pool` | The namespace's device limit for the pool: the smallest hard limit of `<pool>.deviceclass.resource.k8s.io/devices` among its ResourceQuotas without scopes. No series: no access to the pool. |
| `opengpuaas_quota_used_devices` | gauge | `namespace`, `pool` | The devices of the pool the namespace uses, as that quota counts them; absent until the quota's usage is computed. |
| `opengpuaas_expiry_pods_stopped_total` | counter | `pool` | Pods the controller deleted because they still used the claim of an assignment past its deletion date. |
| `opengpuaas_expiry_assignments_deleted_total` | counter | `pool` | Assignments the controller deleted at their deletion date. |
| `opengpuaas_time_to_reserved_seconds` | histogram | `pool` | Time from the creation of an assignment to its `Reserved` condition becoming true (the condition's `lastTransitionTime` minus `creationTimestamp`). Buckets from 1 second to 1 day. |

The assignment, expiry and quota gauges are computed when `/metrics` is read, from the controller's cache; nothing is counted per reconcile, so they cannot drift. They name no user, assignment, claim, device or card. `namespace` is limited to the opted-in namespaces and those that still hold an admitted assignment after an opt-out: an assignment refused outside them is not counted (`opengpuaas_requests_rejected_total` counts it). A pool or a namespace with no assignment has no series, rather than a zero. The 3-day window is the constant `ExpiringWindow` of `internal/controller/state_metrics.go`. The platform Prometheus keeps the target's own `namespace` label (`opengpuaas`) and stores the metric's `namespace` label as `exported_namespace`, so query that label there: for example `sum by (exported_namespace) (opengpuaas_assignments_expiring) > 0` lists the namespaces to remind. The number of series is bounded by phases (6) × pools × sizes × enabled namespaces for `opengpuaas_assignments`, pools × enabled namespaces for the others, and pools for the histogram.

`opengpuaas_time_to_reserved_seconds` is observed by the reconcile that writes the transition to `Reserved`, once its status is stored: a later reconcile, or a controller restarted after the reservation, finds the condition already true and observes nothing. A reservation that is lost and made again (the claim deleted, or a failed move) is observed again, measured from creation, so the slow end of the histogram includes such repairs. Like the other gauges, these series are served by the leading replica only.

The portal serves `/metrics` over HTTPS on `--metrics-bind-address` (`:8444` in the base; the Service `opengpuaas-portal-metrics`), never on the user listener:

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

`deploy/monitoring/grafana/opengpuaas-dashboard.json` is an example Grafana dashboard built only on these metrics and on `up` of the two scrape jobs (`opengpuaas-controller-metrics`, `opengpuaas-portal-metrics`). It shows assignments by phase, pool and namespace, expiring and expired assignments, quota hard and used, pool devices and card use, placements, rejections, the queue, time to reserved (p50, p90, p99), whole-card cards, expiry actions and the portal's requests. It is not installed: OpenShift's console has no Grafana. Import it into a Grafana of your own, with the Thanos querier as data source and a token of a ServiceAccount bound to `cluster-monitoring-view`; see `deploy/monitoring/grafana/README.md`. A test checks that its queries use only metric names the code registers.

### Scraping and access

The metrics carry node-level detail (card names), so the endpoints are private:

- **TLS.** Each endpoint serves TLS 1.2 or later (HTTP/1.1 only) with a service-serving certificate: the service CA writes it into `opengpuaas-controller-metrics-tls` and `opengpuaas-portal-metrics-tls` from the annotation on each metrics Service, and the pods reload it when it is renewed. Plain HTTP to these ports gets `400`.
- **Token.** Every request needs `Authorization: Bearer <token>`. The component checks it with a TokenReview, then a SubjectAccessReview for `get` on the non-resource URL `/metrics`: no or bad token `401`, a token without the right `403`, the API unreachable `503`. Answers are cached for one minute, so a revoked right stops working within a minute. Both ServiceAccounts hold `create` on `tokenreviews` and `subjectaccessreviews` for this.
- **Who may read.** The ClusterRole `opengpuaas-metrics-reader` grants exactly `get` on `/metrics`; the ClusterRoleBinding of the same name gives it to `openshift-monitoring/prometheus-k8s`. To let another scraper or a person read the metrics, bind the role to them:

  ```sh
  oc create clusterrolebinding my-metrics-reader \
    --clusterrole=opengpuaas-metrics-reader --serviceaccount=my-namespace:my-scraper
  ```

  Note that `get` on `/metrics` is a cluster-wide non-resource right: it also lets the subject read the API server's own `/metrics`. The platform Prometheus already holds it.
- **Network.** The NetworkPolicies `opengpuaas-controller-metrics` and `opengpuaas-portal-metrics` admit the metrics ports (8443 on the controller, 8444 on the portal) only from the `prometheus-k8s` pods of `openshift-monitoring` (labels `app.kubernetes.io/name=prometheus` and `app.kubernetes.io/instance=k8s`). The portal's user listener stays reachable from the proxy alone. `oc port-forward` (the `pods/portforward` right, held by `admin` and `edit`) reaches a pod without passing the NetworkPolicies, so for anyone holding it in the namespace the token check is the only barrier.
- **What scrapes.** The ServiceMonitors `opengpuaas-controller` and `opengpuaas-portal` (in the application namespace) tell the platform Prometheus to scrape the two Services over HTTPS, verifying the certificate against the service CA (ConfigMap `openshift-service-ca.crt`) for the Service's DNS name, with its own ServiceAccount token. The platform Prometheus reads them because the namespace carries `openshift.io/cluster-monitoring=true` (the install step labels whatever namespace the overlay names), and finds their targets through the Role `prometheus-k8s` in the namespace (`get`, `list`, `watch` on `services`, `endpoints`, `pods` and `endpointslices.discovery.k8s.io`) bound to `openshift-monitoring/prometheus-k8s`, Red Hat's documented pattern for such a namespace; the install does not rely on cluster-wide reads that some clusters grant `prometheus-k8s`. The objects specific to the platform stack are in `deploy/base/monitoring`; an overlay that scrapes with another stack replaces them (see [install.md](install.md#monitoring)).
- **Who may write in the namespace.** The label also makes the platform Prometheus load every other ServiceMonitor, PodMonitor and PrometheusRule in the namespace. Anyone who can create those there (the standard `admin` and `edit` roles may) can point one at a target they control and make the platform Prometheus send its own ServiceAccount token to it. The namespace must therefore be dedicated to OpenGPUaaS, and only cluster administrators may hold `admin` or `edit` in it; the preflight warns about RoleBindings that grant either. Check with `oc -n opengpuaas get rolebindings -o wide`.
- **Local runs.** `--metrics-secure=false` (controller) or no `--metrics-tls-cert-file` (portal) serves plain HTTP without a token, and only on a loopback address such as `127.0.0.1:8080`; a non-loopback address is refused at start.

To read the metrics by hand as a cluster administrator (who holds `get` on `/metrics`); the token goes to curl through a pipe, never on a command line:

```sh
oc -n opengpuaas port-forward service/opengpuaas-portal-metrics 8444 &
oc -n opengpuaas get configmap openshift-service-ca.crt -o jsonpath='{.data.service-ca\.crt}' > service-ca.crt
oc whoami -t | sed 's/^/Authorization: Bearer /' |
  curl --cacert service-ca.crt -H @- \
    --resolve opengpuaas-portal-metrics.opengpuaas.svc:8444:127.0.0.1 \
    https://opengpuaas-portal-metrics.opengpuaas.svc:8444/metrics
```

## Events and log lines

Both binaries log JSON to stderr (`log/slog`). Collect it with the cluster's log pipeline for a lasting history; the application keeps no database.

Portal events (Normal; source component `opengpuaas-portal`): on a `GPUReservation`, `PortalRenewed` and `PortalReleased` for a user's action, `AdminRenewed` and `AdminDeleted` for an administrator's; on a ResourceQuota, `AdminQuotaCreated`, `AdminQuotaUpdated` and `AdminQuotaDeleted`; on a Namespace, `AdminNamespaceEnabled`, `AdminNamespaceDisabled` and `AdminMaxDurationSet`. The message names the person. A failed event is logged and the write stands.

Controller events on the `GPUReservation` (Normal unless noted): `Reserved`, `Released`, `Expired`, `DeletedAfterExpiry`, `PodStopped` (also recorded on the stopped pod), `Renewed`, `Shortened`, `Queued`, `TeamMember`, `ClaimRecreated`, `PlacementFallback`, `PositionFallback`; Warning: `NoTeamLabel`, `TeamChanged`, `TeamDisabled`, `Rejected`, `QuotaExceeded`, `NoCapacity`, `MarkingTooLarge`, `Unschedulable`, `PodRejected`, `NameConflict`, `ClaimInUse`, `AllocationLost`, `ClaimDeleted`.

Controller log lines per placement: `placement decision` (with pool, size, the chosen `card` and `cardID`, `reason`, `candidates`, `excludedCards`, and, with position preference, `position` and `positionReason`), `placement result` (`position`, `preferred`, `fallback`), `created claim`, `created allocation pod`, `reserved claim`, `removed reservation`, `deleted claim`, `assignment state changed` (assignment, namespace, phase, claim, device, requester), `deleted expired assignment`, `deleted claim before stopping its pods`, `stopped pod using the claim of a deleted assignment past its stop date` (pod, namespace, claim, assignment, deleteAfter, owner) and `assignment released`. Portal log lines per action: `assignment created` (user, namespace, name, pool, memory, duration), `assignment renewed`, `assignment released`, `admin write` (administrator, verb, resource, object, namespace), a warning when the quota writes are disabled and an info line when they are enabled again, refusals (`write refused: ...`, `assignment refused by the API`, `write rate limit exceeded`) and one `request` line per HTTP request.

When the portal refuses a state-changing request (a cross-origin POST, a public-URL refusal or a failed authentication), the log line names who sent it. On administrator routes it carries `user`. On user routes it carries `claimedUser`, the proxy's user header, which is never trusted, only logged, cut to 64 bytes with control and invisible characters replaced by `?`; `claimedUserCount` when the header was given more than once; and `tokenHash`, the first 8 hex characters of the SHA-256 of the access token, which is the prefix of the key of the revocation set. The token itself is never logged.

## Security model

- **Identity.** The proxy handles the OpenShift login with its own scope-restricted `OAuthClient` (`user:info`, `user:check-access`) and holds no cluster rights. It forwards the user's access token to the portal over TLS, and a NetworkPolicy admits only the proxy pods to the portal. The portal turns the token into the user with a TokenReview, accepts only tokens minted for its OAuth client (checked against the token's `OAuthAccessToken` record by hash), requires exactly the proxy's scopes on a scoped token, and trusts no header (the user header, when present, must equal the reviewed user). Bearer tokens are refused unless a test flag is set.
- **Sign out.** Sign out clears the portal's cookies, ends the proxy's session and sends the browser to the OpenShift login, which asks for the password again. The portal refuses the signed-out access token until it expires (8 hours at most), from a list in memory: each replica keeps its own and a restart empties it. The token itself is not revoked at the API; that needs the right to delete OAuth access tokens, which RBAC cannot narrow to the user's own. A browser session the portal cannot use (expired, revoked, or from an earlier install) is sent through sign-out to a fresh login, once within two minutes; after that a page explains it.
- **Authorisation of users.** The portal lists the namespaces with a team (the team label set, not empty) and asks one SubjectAccessReview per namespace: may this user create pods here? Every write re-checks without the cache: create pods in the namespace plus the exact right on the object, which is `create` on `gpureservations` to request, `patch` on that assignment to renew and `delete` on it to release; request and renew also need the namespace to have a team that is switched on. A write names the assignment version the page showed (hidden UID, and generation for a renewal), and a release of an assignment that pods use needs a confirmation. A request is also protected by a CSRF token bound to the identity, an Origin check and a per-identity write rate limit.
- **The portal's rights** (ClusterRole `opengpuaas-portal`): read ResourceSlices, DeviceClasses, namespaces and ResourceQuotas; create TokenReviews and SubjectAccessReviews; get OAuthAccessTokens; the policy parameter ConfigMap through a Role scoped to it; everything but status and finalizers on `GPUReservation`; **list and create on events, cluster-wide**; **create, patch and delete on ResourceQuotas, cluster-wide**. Nothing on claims, pods or secrets. The event right is the widest read the portal holds: a stolen portal token could read every namespace's events (it cannot update or delete them). The quota right is wider than the portal needs, which RBAC cannot narrow, so admission policies do.
- **What administrators may do on the strength of the marker.** The portal acts with its own ServiceAccount for any user whose fresh review says `administer` on `gpureservations/admin`. On that strength an administrator may renew or delete any assignment (the portal also checks that the administrator holds patch or delete on that object, which `opengpuaas-admin` does), create, change and delete the portal-managed GPU quotas, and read the assignments, events, quotas, cards and card models of all namespaces. Enabling a namespace is a cluster administrator's `oc label` ("oc label --overwrite namespace <ns> <label>=true"); the portal writes no namespace. An administrator cannot, through the portal, write another quota, any other label or annotation of a namespace, a system namespace, create or delete a namespace, create a DeviceClass or change a policy. The `opengpuaas-admin` role grants nothing on namespaces or quotas, so outside the portal a portal administrator can change neither. Every such write is logged (`admin write`) and recorded as an event on the object, naming the administrator.
- **Admission policies** (ValidatingAdmissionPolicy, installed with the application): reject GPU `ResourceClaim` and `ResourceClaimTemplate` writes for pools, and allocation pod writes (including exec, attach, ephemeral containers, eviction), from anyone but the controller's ServiceAccount (with exact exemptions for the scheduler, the kube-system controllers and nodes); reject pods that request a pool as an extended resource; guard the policy ConfigMap so the controller may change only `sizes.*` keys; and validate `GPUReservation` objects (team label, renewal in the admitted team, duration limit, offered pool and size, requester, controller-only finalizer removal).
- **Controller restrictions.** Two further policies bound to the controller's ServiceAccount limit its own writes: allocation pods only in namespaces with a team and only in the pinned shape; pod deletes only of allocation pods and of pods whose `spec.resourceClaims` names a `gpur-*` claim, outside `default`, `openshift`, `openshift-*` and `kube-*` unless the namespace has a team, never with a grace period shorter than the pod's own; claims only in the allowed shapes for one device of a pool and owned by a `GPUReservation`, status writes only on the assignment's `reservedFor` entry and allocation. A compromised controller token is of little use outside the GPU namespaces; it can stop (gracefully) pods that use a GPU claim, and since the controller may delete `GPUReservation` objects at their deletion date, it can delete any assignment, which also releases its GPU. Its updates of an assignment may change neither the spec nor the owner references (only its finalizer), and only the controller and cluster administrators can write `GPUReservation` status, so the published deletion date can be overridden only by a cluster administrator.
- **What users can never do:** create or edit GPU claims, templates or allocation pods; act through the portal in a namespace where they may not create pods; see the Admin view; request a GPU as an extended resource; write `GPUReservation` status; remove the controller's finalizer; use a pool without quota; exceed the namespace's duration limit; see namespace or assignment names of others in the inventory.
- **Metrics.** `/metrics` of both components over TLS, readable only with a token allowed to get `/metrics` (role `opengpuaas-metrics-reader`, bound to the platform Prometheus), and reachable only from the platform Prometheus pods; see [Scraping and access](#scraping-and-access).
- **Pod security.** Restricted SCC for every pod, read-only root filesystem, no added capabilities, TLS inside the cluster, default-deny ingress, no secret in the repository.
- Full details, including the threat decisions behind them: [architecture.md](architecture.md), section 9.

## Operations

Break-glass: a cluster administrator holding `update` on `gpureservations/finalizers` can remove the release finalizer of a stuck assignment. Doing so leaves a claim reserved by nothing; delete the claim and clear its allocation by hand afterwards.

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
| `--allocation-pod-image` | none, required (like `--pools`); the manifests pass the controller's own image | Image of the short-lived allocation pod, which runs `/usr/local/bin/hold`; the policy pins the same value and that command. |
| `--allocation-pod-tolerations` | empty | Comma-separated taint keys the allocation pod tolerates (an `Exists` toleration of every effect each), for tainted GPU nodes such as `nvidia.com/gpu`; `controller-restrictions-pods` lists the same keys (`allocationPodTolerationKeys`) and admits no other toleration. Keys under `node.kubernetes.io/` and `node-role.kubernetes.io/` are refused. |
| `--max-duration` | `168h` | Longest duration an assignment may request. |
| `--policy-params` | `opengpuaas/opengpuaas-policy-params` | Parameter ConfigMap (`namespace/name`); empty publishes nothing and reserves no card. |
| `--packing` | `least-remaining` | `least-remaining` or `none`. |
| `--serialize-per-pool` | `true` | One placement at a time per pool. |
| `--serialize-timeout` | `5m` | Longest a request holds its pool. |
| `--position-attribute` | empty (base: `partition`) | Position-on-card attribute. |
| `--position-preference` | on if the attribute is set (base: `false`) | Prefer the position that keeps larger shapes. |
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
| `--token-header` | `X-Forwarded-Access-Token` in the base | Header with the user's access token. |
| `--required-token-scopes` | the proxy's two scopes | Scopes a scoped token must carry, exactly. |
| `--accept-bearer` | `false` | Accept `Authorization: Bearer` (tests only). |
| `--oauth-client` | `opengpuaas` | Only tokens of this client are accepted. |
| `--user-header` | `X-Forwarded-User` in the base | Must match the token's user when present. |
| `--identity-cache-ttl` | `60s` (max 5m) | How long a token's identity is reused. |
| `--admin-cluster-role` | `opengpuaas-admin` | Role name reported at start; the check is on the marker permission. |
| `--sar-cache-ttl` | `30s` (max 5m) | How long access answers and namespace lists are reused. |
| `--namespace-concurrency` | `8` (1 to 64) | Access reviews run at once. |
| `--request-timeout` | `15s` | Limit of the API calls of one request. |
| `--pools` | none, required | Same as the controller. |
| `--product-attribute`, `--card-attribute` | `productName`, `parentUUID` (base: `model`, `uuid`) | Same as the controller. |
| `--policy-params` | `opengpuaas/opengpuaas-policy-params` | Read for the new-pools default and the namespace default maximum. |
| `--default-duration` | `24h` | Duration the Assign form proposes (capped at the namespace's maximum). |
| `--max-duration` | `168h` | Same as the controller; a namespace's shorter limit applies instead. |
| `--public-url` | empty (base: the `publicURL` key of the ConfigMap `opengpuaas-portal-config`, through the environment variable `PORTAL_PUBLIC_URL`) | The portal's external URL, `https://host[:port]` with no path. Writes are accepted only from this origin. Empty and no environment variable: writes are refused with 503 and a banner; reads keep working. The install step writes it from the Route host. |
| `--docs-url` | empty | https URL of the full user guide (no user information), linked from the Help page as "Full user guide". Empty: the page says the guide ships with the release. |
