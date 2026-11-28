# Administrator guide

This guide is for the people who run DRA GPU Portal and decide who gets which GPUs: pools, sizes, quotas, whole-card marking, packing, moving unused reservations, duration limits, the Admin pages, metrics, events and logs, the security model, and the flags of the two binaries. For installation see [install.md](install.md); for the design see [architecture.md](architecture.md).

Settings live in three places that must agree: the controller's arguments, the portal's arguments, and the admission policies (a ConfigMap and literal CEL variables). An overlay patches them together; see the install guide.

## Pools

A pool groups every card of one model in the cluster, whatever node it is on. A pool is a `DeviceClass` that selects one product name. Cards with the same model but different memory are different pools.

- Create one DeviceClass per card model in the DRA driver's installation. The scheduler picks the card inside the pool; the driver's shared counters, not this project, prevent a card from being over-sliced.
- List the pool names in `--pools` on both the controller and the portal (comma-separated DeviceClass names, in the same order), in the ConfigMap key `pools`, and in the policy variables that carry pools (see the install guide). The controller accepts only these pools and never an arbitrary class named in a request. A `GPUAssignment` naming another pool gets reason `UnknownPool`.
- The allowlist is a flag, so adding a pool needs a rollout of the controller and the portal and the matching policy patches.
- Every DeviceClass of the GPU driver must be a pool, or be disabled in the driver's installation. The write protection covers only the pools in the list, so a broad driver class such as `gpu.nvidia.com` that is not a pool would let a user claim a GPU outside the rules. The controller logs a warning at start for any class that selects a pool driver's devices without being a pool.
- Device attributes: `--product-attribute` (default `productName`, recorded in `status.model`) and `--card-attribute` (default `parentUUID`, identifies the parent card, recorded in `status.card`). The attribute names are written into claim selectors, so each must be a valid DRA attribute name (an optional DNS subdomain and `/`, then a C identifier of at most 32 characters). The shipped base sets `model` and `uuid` for the simulated driver. Every device of a card must carry the card attribute: the selectors guard on its presence, and a card can be marked whole-card only if all its devices carry it.

## Sizes

Sizes are never configured. The controller reads each pool's devices, capacities and counters from the driver's `ResourceSlice` objects and publishes the offered sizes into the policy parameter ConfigMap (`dra-gpu-portal/dra-gpu-portal-policy-params`), under the keys `sizes.<pool>`, as comma-separated canonical quantities, smallest first (for example `20Gi,40Gi,80Gi`). It refreshes on slice changes (debounced to two seconds) and at least every ten minutes, and removes keys of pools no longer listed.

- Admission compares a request's `spec.memory`, as a quantity, against the published sizes and refuses a size the pool does not offer, naming the sizes and the nearest larger one. When no sizes are published for a pool, admission lets the request through and the controller decides.
- The controller checks again and sets reason `UnknownSize` for a size no device has. A size that exists but is not free waits with reason `NoCapacity`.
- Fit is read from counters and placement rules, never from free memory alone, because MIG placement makes free memory misleading.
- Do not edit `sizes.*` keys by hand; the controller overwrites them, and the policy lets only the controller's ServiceAccount change them. Re-applying the ConfigMap with `oc apply` keeps them.

## Quotas and pool access

Pool access is the quota. A namespace may use a pool only if it has a `ResourceQuota` (without scopes) whose `hard` limits name the pool's resource:

```
<pool>.deviceclass.resource.k8s.io/devices
```

The quota counts devices per pool, whatever their size, and is charged when the claim is created, before allocation. No quota for a pool means reason `NoPoolAccess`; a used-up quota means `QuotaExceeded` (the assignment waits for a release). The portal's My namespaces page shows the quota and usage read-only. Today an administrator creates and edits the quotas with `oc`; the Admin pages are designed to do it (below). Namespaces also carry their own CPU and memory quota: the short-lived allocation pod (a few MB, deleted within seconds) counts against it, and the controller reports `PodRejected` if the namespace refuses it.

Opt-in is the label `gaas/enabled=true` (key set by `--opt-in-label`). Cluster administrators and `gaas-admin` holders may add or remove it; no policy locks a cluster administrator out. Removing the label stops nothing by itself: new assignments are refused, and existing ones keep running until they expire and cannot be renewed (condition `NamespaceEnabled` false, reason `NamespaceDisabled`, event `NamespaceDisabled`). "Reclaim now" is designed for a later milestone and not implemented.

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

Off by default. When on, the controller may re-point a reservation that no pod uses to a fuller card, so that a whole card becomes free for large requests.

Configuration, in the controller arguments `--move-unused-reservations` and `--move-interval` (default 5m), overridden without a rollout by two keys of the policy parameter ConfigMap, which the controller reads and never writes:

```yaml
data:
  moveUnusedReservations: "true"
  moveInterval: 10m
```

An invalid value is logged and ignored.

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
- The portal's Assign form proposes `--default-duration` (default 24h) capped at the namespace's maximum.
- The controller recomputes the expiry on every reconcile from the creation time and the current `spec.duration`, bounded by the namespace maximum and the cluster maximum. Renewing takes effect (events `Renewed`, `Shortened`); lowering a maximum shortens running assignments and raising it re-extends those it had capped. While the namespace is opted out, a later expiry is deferred and the condition says so.

## Admin pages (as designed)

These pages are being built and are not on this branch; the description follows the architecture (section 6) and the build brief. Only holders of the `gaas-admin` role see them. The check is fresh on every request (never the cached `/api/v1/me` answer), and non-admins get "not found" on every `/admin` route, so the surface is not advertised. Every write goes through the portal's hardened write path (fresh identity, CSRF token, Origin check, body limit, rate limit) and produces one structured log line (admin user, verb, object, namespace).

- `/admin`: all assignments across namespaces (namespace, name, requester, pool, size, phase, device, card, expiry) with Renew and Delete, filters by namespace and phase, and a history of the last 50 events of the `GPUAssignment` kind (reason, message, time). Delete removes the `GPUAssignment`; the controller releases it.
- `/admin/quotas`: namespaces, opted in or not, with their GPU quota per pool; create, edit and delete a `ResourceQuota` carrying the pool's device-count resource name. Only quotas the portal manages (name `gpu-<pool as a DNS label>`, label `app.kubernetes.io/managed-by: dra-gpu-portal`) are edited or deleted; others are read-only. Per-namespace duration limits are shown if admission reads them from the annotation or the ConfigMap; otherwise the cluster maximum is shown read-only and per-namespace limits wait for milestone 2.
- `/admin/fragmentation`: per pool and card, used devices, remaining shapes, and which assignments keep a card from being whole, with a move-candidate hint when moves are on and the rule is available.
- `/admin/pools`: card models present in the slices that no pool selects, with an action "Create pool" that creates a DeviceClass for that product name. The page then states the exact `--pools` argument to add, since the allowlist is a flag. A catch-all pool is not part of milestone 1.
- RBAC additions as designed: `list` on events, create/update/delete on `resourcequotas`, and `create` on `deviceclasses` for the portal's ClusterRole. These are reviewed changes; they are not in this branch's `deploy/base`.

## Metrics

The controller serves `/metrics` on `--metrics-bind-address` (default `:8080`). Besides the standard controller-runtime and Go metrics:

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `gpuportal_pool_devices` | gauge | `pool`, `size`, `state` | Devices of a pool per size: `total`; `free` (could be allocated now, each counted on its own); `held` (would be free but held back on whole-card cards). |
| `gpuportal_card_remaining_ratio` | gauge | `pool`, `card` | What remains of a card, 0 (full) to 1 (unused). Names the card. |
| `gpuportal_placements_total` | counter | `pool`, `result` | `position`, `preferred`, `fallback` or `none`. |
| `gpuportal_requests_rejected_total` | counter | `reason` | Refused or held back, by reason (`UnknownPool`, `UnknownSize`, `NoCapacity`, `NoPoolAccess`, `QuotaExceeded`, `Rejected`, `MarkingTooLarge`), counted when first reported. |
| `gpuportal_queue_length` | gauge | `pool` | Assignments queued (reason `Queued`). |
| `gpuportal_full_card_only_cards` | gauge | `pool` | Cards reserved for whole-card use that the pool has. |
| `gpuportal_reservation_moves_total` | counter | `pool`, `result` | `moved`, `abandoned` or `failed`. |

The portal serves `/metrics` on `--metrics-bind-address` (default `127.0.0.1:8082`, never on the user listener):

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `portal_http_requests_total` | counter | `route`, `code` | Requests on the user listener. |
| `portal_sar_total` | counter | `result` | SubjectAccessReviews sent (`allowed`, `denied`, `error`); cached answers are not counted. |

The metrics carry node-level detail (card names), so keep the endpoint private. Two gaps today: no `ServiceMonitor` is shipped, and the default-deny network policy blocks scraping until you add one that admits your monitoring; the portal's loopback metrics listener is not reachable from outside the pod. An expiry-date metric for alerting is planned for milestone 2.

## Events and log lines

Both binaries log JSON to stderr (`log/slog`). Collect it with the cluster's log pipeline for a lasting history; the application keeps no database.

Controller events on the `GPUAssignment` (Normal unless noted): `Reserved`, `Released`, `Expired`, `Renewed`, `Shortened`, `Queued`, `NamespaceEnabled`, `ClaimRecreated`, `ReservationMoving`, `ReservationMoved`, `MoveAbandoned`, `PlacementFallback`, `PositionFallback`; Warning: `Rejected`, `QuotaExceeded`, `NoCapacity`, `MarkingTooLarge`, `Unschedulable`, `PodRejected`, `NameConflict`, `ClaimInUse`, `NamespaceDisabled`, `MoveFailed`, `AllocationLost`, `ClaimDeleted`.

Controller log lines per placement: `placement decision` (with pool, size, the chosen `card` and `cardID`, `reason`, `candidates`, `excludedCards`, and, with position preference, `position` and `positionReason`), `placement result` (`position`, `preferred`, `fallback`), `created claim`, `created allocation pod`, `reserved claim`, `removed reservation`, `deleted claim`, `assignment state changed` (assignment, namespace, phase, claim, device, requester), `assignment released`, and the `reservation move ...` lines. Portal log lines per action: `assignment created` (user, namespace, name, pool, memory, duration), `assignment renewed`, `assignment released`, refusals (`write refused: ...`, `assignment refused by the API`, `write rate limit exceeded`) and one `request` line per HTTP request.

## Security model

- **Identity.** The proxy handles the OpenShift login with its own scope-restricted `OAuthClient` (`user:info`, `user:check-access`) and holds no cluster rights. It forwards the user's access token to the portal over TLS, and a NetworkPolicy admits only the proxy pods to the portal. The portal turns the token into the user with a TokenReview, accepts only tokens minted for its OAuth client (checked against the token's `OAuthAccessToken` record by hash), requires exactly the proxy's scopes on a scoped token, and trusts no header (the user header, when present, must equal the reviewed user). Bearer tokens are refused unless a test flag is set.
- **Authorisation.** The portal lists opted-in namespaces and asks one SubjectAccessReview per namespace: may this user create pods here? Every write re-checks the exact right (create `GPUAssignment` and pods, patch for renewal, delete for release) without the cache. A request is also protected by a CSRF token bound to the identity, an Origin check and a per-identity write rate limit.
- **Admission policies** (ValidatingAdmissionPolicy, installed with the application): reject GPU `ResourceClaim` and `ResourceClaimTemplate` writes for pools, and allocation pod writes (including exec, attach, ephemeral containers, eviction), from anyone but the controller's ServiceAccount (with exact exemptions for the scheduler, the kube-system controllers and nodes); reject pods that request a pool as an extended resource; guard the policy ConfigMap so the controller may change only `sizes.*` keys; and validate `GPUAssignment` objects (opt-in, duration limit, offered pool and size, requester, controller-only finalizer removal).
- **Controller restrictions.** Two further policies bound to the controller's ServiceAccount limit its own writes: allocation pods only in opted-in namespaces and only in the pinned shape, claims only in the allowed shapes for one device of a pool and owned by a `GPUAssignment`, status writes only on the assignment's `reservedFor` entry and allocation. A compromised controller token is of little use outside the GPU namespaces.
- **What users can never do:** create or edit GPU claims, templates or allocation pods; request a GPU as an extended resource; write `GPUAssignment` status; remove the controller's finalizer; use a pool without quota; exceed the namespace's duration limit; see namespace or assignment names of others in the inventory.
- **Pod security.** Restricted SCC for every pod, read-only root filesystem, no added capabilities, TLS inside the cluster, default-deny ingress, no secret in the repository.
- Full details, including the threat decisions behind them: [architecture.md](architecture.md), section 9.

## Operations

Break-glass: a cluster administrator holding `update` on `gpuassignments/finalizers` can remove the release finalizer of a stuck assignment. Doing so leaves a claim reserved by nothing; delete the claim and clear its allocation by hand afterwards.

### Controller flags (`cmd/controller`)

| Flag | Default | Meaning |
|---|---|---|
| `--metrics-bind-address` | `:8080` | Metrics endpoint. |
| `--health-probe-bind-address` | `:8081` | `/healthz` and `/readyz`. |
| `--leader-elect` | `false` (the base sets `true`) | Leader election, so one replica is active. |
| `--leader-election-namespace` | empty (in-cluster namespace) | Namespace of the lease. |
| `--pools` | none, required | DeviceClass names an assignment may name. |
| `--product-attribute` | `productName` (base: `model`) | Product-name device attribute. |
| `--card-attribute` | `parentUUID` (base: `uuid`) | Parent-card device attribute. |
| `--allocation-pod-image` | a UBI micro digest | Image of the short-lived allocation pod; the policy pins the same value. |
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

### Portal flags (`cmd/portal`)

| Flag | Default | Meaning |
|---|---|---|
| `--listen` | `127.0.0.1:8080` (base: `:8443` with TLS) | User listener, for the proxy only; must be loopback unless `--allow-non-loopback` and TLS are set. |
| `--allow-non-loopback` | `false` | Allow a non-loopback listener (needs the TLS files). |
| `--tls-cert-file`, `--tls-key-file` | empty | TLS 1.2+ certificate pair, reloaded on change. |
| `--health-probe-bind-address` | `:8081` | `/healthz` and `/readyz` only. |
| `--metrics-bind-address` | `127.0.0.1:8082` | `/metrics` only. |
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
| `--default-duration` | `24h` | Duration the Assign form proposes. |
| `--max-duration` | `168h` | Same as the controller. |
