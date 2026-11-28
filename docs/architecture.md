# DRA GPU Portal — Architecture

Status: design agreed, 27 Nov 2026; milestone 1 built on the development cluster, 28 Nov 2026. Sentences marked *(milestone 2)* describe agreed behaviour that no slice has built yet.

## 1. Goal

A `GPUAssignment` custom resource with its controller, and a small web portal on top, that let an OpenShift user assign a GPU slice to one of their own namespaces using Kubernetes Dynamic Resource Allocation (DRA). A GPU can be requested from the portal or declaratively (YAML, GitOps). The application decides nothing about access itself: OpenShift authenticates the user and OpenShift RBAC says which namespaces they may act on.

Out of scope for the PoC: consumers from other clusters, billing, production hardening of dynamic MIG (alpha in the NVIDIA driver).

## 2. Two target environments

| | Development cluster (single node, no GPU) | GPU cluster (OpenShift 4.21 or later) |
|---|---|---|
| Purpose | Build and test the application end to end | Prove real slicing |
| DRA driver | Simulated GPU driver, no hardware | NVIDIA DRA driver, dynamic MIG enabled |
| GPU Operator | none | GPUCluster mode (replaces ClusterPolicy) |
| Constraint | Small node, no GPU | DRA mode is a cluster-wide switch |

The application is identical in both. It reads devices and capacities from ResourceSlices and hardcodes no vendor profile.

## 3. Components

```mermaid
flowchart LR
  U[User browser] --> R[Route, TLS re-encrypt]
  R --> P[oauth-proxy pod]
  P --> W[Portal, Go]
  P -. login .-> O[OpenShift OAuth]
  G[YAML or GitOps] -- GPUAssignment --> K[Kubernetes API]
  W -- SubjectAccessReview, GPUAssignment --> K
  C[Controller, Go] -- watch GPUAssignment --> K
  C -- ResourceClaim, holder, expiry --> K
  K --> S[Scheduler]
  S --> D[DRA driver on node]
  C -- /metrics --> M[Cluster monitoring]
```

1. **`GPUAssignment` custom resource** — namespaced. The spec states the slice size, the duration and the requester. The status carries the phase (Pending, Reserved, Expired, Releasing, Released, Failed), the expiry date, the claim name, the pods using it, and conditions. It is the single source of truth for an assignment.
2. **Controller** — watches `GPUAssignment` objects and does the work: validates against policy and quota, creates the claim and its reservation, tracks consumers, enforces expiry and deletion, cleans up. It has no network entry point and holds the privileged rights.
3. **Portal** — HTTP server with server-rendered HTML and embedded assets. It reads inventory and assignments, and creates, renews or deletes `GPUAssignment` objects on the user's behalf. It never touches claims or pods.
4. **oauth-proxy** — a separate Deployment with a ServiceAccount that holds no rights; it handles the OpenShift login and forwards the user's access token to the portal over TLS inside the namespace, where a NetworkPolicy admits only the proxy pods; the portal resolves the identity itself with a TokenReview.
5. **DRA layer** — DeviceClass, ResourceClaim, ResourceSlice, scheduler, driver. Nothing custom.
6. **Platform configuration** — namespace opt-in label, per-namespace quota and duration limits, RBAC.

Portal and controller are built from one Go module and ship in one image, run as two Deployments with two ServiceAccounts.

No database. State lives on the `GPUAssignment` objects. A lasting history comes from one structured log line per action, collected by the cluster's log pipeline.

## 4. Authentication and authorisation

**Model: verify the user, then act with narrow service accounts.**

- The proxy uses its own OAuth client, an `OAuthClient` object whose scope restrictions let it mint only identity and access-check tokens, with a client secret the install step generates; the proxy therefore holds no cluster rights at all: it runs in its own pod with a ServiceAccount bound to nothing (the OpenShift provider needs an in-cluster token merely to load its configuration), and only the portal pod carries the privileged ServiceAccount. The user's token can do nothing else if it leaks. The session cookie is Secure, HttpOnly and SameSite; a `__Host-` prefix was tried and rejected, because this proxy sets the cookie's domain to the request host and clients then drop a prefixed cookie, so the login never completes. Cookie planting from another route under the cluster's application domain therefore remains possible in principle (a login CSRF, where a victim's browser acts in the attacker's own session and gains the attacker nothing), and the portal's own defences cover the writes: a CSRF token bound to the identity, and a refusal of state-changing requests whose `Origin` (or, when absent, `Referer`) is not the portal's configured public URL; a request carrying neither is refused. The public URL is configuration, set by the install step from the Route host (a ConfigMap read at start), never taken from the request: behind the proxy the portal sees its own Service name as host, and forwarded host headers can be forged. Without it, writes are disabled with a banner and reads keep working. The portal sends `Referrer-Policy: same-origin`, not `no-referrer`: under `no-referrer` browsers send `Origin: null` on a same-origin form post, which the check must refuse.
- "Which namespaces does this user have?" The portal lists namespaces carrying the opt-in label `gaas/enabled=true`, then asks the API one SubjectAccessReview per namespace: *may this user create pods here?* Anyone who can deploy in a namespace can request a GPU for it; a namespace where the user may only list pods is shown read-only, and one where they may do neither is not shown at all, so the portal never reveals namespace names to users without access. The same check runs again on every write.
- Declarative use follows the same rule: an aggregated ClusterRole adds `GPUAssignment` rights to the standard `edit` and `admin` roles, so whoever can deploy in a namespace can also create a `GPUAssignment` there with `oc` or GitOps. An admission policy keeps this to opted-in namespaces.
- Sign out clears the portal's cookies and the proxy's session cookie, and the next login asks for the password again (the proxy uses `approval_prompt=force`). It does not revoke the OAuth access token at the API: the token stays valid there, for its narrow identity and access-check scopes, until it expires (8 hours). The portal refuses that token after sign-out, but only in the replica that served the sign-out and only until it restarts; real revocation would need the right to delete OAuth access tokens and is planned before the portal runs more than one replica. The sign-out link shown while writes are disabled revokes nothing.
- Users never write GPU claims or holders themselves (see section 9). They can read them and reference the claim in their pods.
- The inventory is cluster-wide and visible to every authenticated user, including users with no opted-in namespace: pool names, card models and identifiers, per-card use and the administrator's whole-card marking, refreshed at most every few seconds. It never shows namespace or assignment names. This is the same information a user sees with `oc get resourceslices`, which the baseline accepts; the refresh floor bounds what the figures reveal about other tenants' activity.

| ServiceAccount | Rights |
|---|---|
| Portal | Read ResourceSlices, DeviceClasses, namespaces, quotas, and (through a Role scoped to that one object) the policy parameter ConfigMap, for the whole-card marking. Get OAuthAccessToken records by name, to check which client a token was minted for. Create TokenReviews (to resolve the forwarded access token into user and groups) and SubjectAccessReviews. Create, update, patch and delete `GPUAssignment` objects (the admission policies and the portal's own per-write checks of the user's rights decide where). Create, patch and delete ResourceQuota objects, fenced by an admission policy to the portal-managed GPU quotas. Patch namespaces (no update, create or delete), fenced by an admission policy to the opt-in label and the `gaas.dra-gpu-portal.io/max-duration` annotation, never a system namespace. List and create events cluster-wide, for the administrator history and the audit events; this is the widest read the portal holds and a stolen portal token could read every namespace's events. Nothing on claims or pods. |
| Controller | Everything on `GPUAssignment` status. Read ResourceSlices and DeviceClasses (cluster-scoped, read only). Get and patch the policy parameter ConfigMap in its own namespace, for the `sizes.<pool>` keys only; it reads the administrator's `fullCardOnly.<pool>` keys there. Create and delete ResourceClaims and patch their status (the reservation; on Kubernetes 1.36 this also needs `patch` on the virtual subresource `resourceclaims/binding`), create and delete the short-lived allocation pods, manage GPU ResourceQuotas, and (from milestone 2) delete pods that use an expired claim, in opted-in namespaces only. RBAC cannot scope these rights to labelled namespaces, so the controller's own writes are constrained by an admission policy bound to its ServiceAccount (section 9). |

Trade-off: when the portal acts, the API audit log shows its ServiceAccount as author. The requester is recorded in the `GPUAssignment` spec and in the action log.

## 5. What "Assign GPU to my namespace" does

1. The user picks a namespace (from the filtered list), a slice size (from what ResourceSlices advertise) and a duration. Or they write the same request as a `GPUAssignment` manifest.
2. The portal re-checks access and creates the `GPUAssignment`. An admission policy rejects it if the namespace is not opted in or the request exceeds the namespace's limits.
3. The controller checks the quota, creates a named **ResourceClaim** in that namespace and reserves it. The `GPUAssignment` status shows the claim name and the expiry.
4. Pods in the namespace use the slice by referencing the claim by name. The page shows the snippet to copy.
5. Release, or deletion after expiry, removes the `GPUAssignment`; the controller removes the holder and the claim. With dynamic MIG the driver destroys the slice and the capacity returns.

**User story (decided 27 Nov).** The client claims a slice, for example 10 GB, then adds the claim name to their own pod manifests. The application never deploys the client's workloads, with one exception: the notebook example below.

**Reservation (decided 27 Nov 2026: the `GPUAssignment` holds the claim; no holder pod).** In DRA a claim is allocated when the first pod that uses it is scheduled, not when it is created, and it is released again when `status.reservedFor` becomes empty. Phase 0 (check 12) showed that a non-pod entry in `status.reservedFor` keeps the claim allocated with no pod at all, so the assignment itself is the consumer:

- The controller creates the claim and a short-lived allocation pod in the namespace (a sleep on UBI micro, a few MB, requests set, deleted within seconds). As soon as the scheduler has allocated the claim, the controller adds a `reservedFor` entry for the `GPUAssignment` and deletes the pod. The API refuses the entry before allocation, which is why the pod is needed once.
- The claim then stays allocated for the life of the assignment. Client pods reference it by name and come and go; the slice never returns to the pool between them.
- On release or expiry the controller stops the pods using the claim, removes its own entry, clears `status.allocation` (the resourceclaim controller does not do it for non-pod entries) and deletes the claim.
- No long-lived pod in the user's namespace: nothing counts against the namespace's CPU and memory quota, and there is no holder for a user to delete. The write-protection policy still covers the transient allocation pod.
- Users cannot create GPU claims or templates themselves (section 9). A claim made outside a `GPUAssignment` would have no expiry.
- Consequence to know: two client pods referencing the same claim share the same slice.
- Fallback: if a future Kubernetes release changes how non-pod entries are treated, the earlier design with a one-replica holder Deployment owned by the `GPUAssignment` remains valid (check 8 and check 11 verified it).

**Notebook example ("Run notebook").** Not built in milestone 1: the portal shows the Pod manifest snippet only. As designed, each assignment has a button that starts a Jupyter notebook pod wired to the claim, plus a Route to open it, as a working example of the manifest snippet. The image is a Red Hat workbench image. One notebook per assignment, deleted on release. On a development cluster without a GPU the notebook starts but sees no device, so it is tested there only for the flow.

**Fair sharing (decided: quota).** Each opted-in namespace gets a ResourceQuota per GPU pool, managed by the admin from the portal. The portal shows remaining quota, and the controller refuses a request that exceeds it with a clear status message.

**Pools, sizes and card packing (decided 27 Nov 2026).** MIG offers a fixed menu of slice sizes per card model and at most seven slices per card, so sizes are not free text, admins control which card models a namespace may use, and cards are filled so that whole cards stay free for large requests.

- *Pools.* A pool groups every card of one model in the cluster, whatever node it is on; variants with different memory are different pools. A pool is a DeviceClass that selects one product name. The scheduler picks the card inside the pool; the driver's shared counters, not this project, prevent a card from being over-sliced. A `GPUAssignment` names a pool (`spec.pool`) and a size (`spec.memory`). The controller accepts an explicit allowlist of pools (`--pools`), never an arbitrary class from the request. The product name and the parent-card identity are read from device attributes whose names are settings (`--product-attribute`, default `productName` as the NVIDIA DRA driver publishes it; `--card-attribute`, default `parentUUID`); the simulated driver uses `model` and `uuid`. The status records the allocated device, its model and its card.
- *Sizes come from the driver.* What a pool offers, and whether a request fits on a card, is read from the ResourceSlices the driver publishes (device capacities, counters and counter sets). Fit is never computed from free memory alone: MIG placement rules make that wrong. An unknown pool or a size the pool does not offer is refused at once, at admission and again by the controller, with the pools and sizes that exist and the nearest larger size; a size that exists but is not free waits with reason `NoCapacity` until ResourceSlices or claims change.
- *Pool access is the quota.* A namespace may use a pool only if it has a GPU quota for that pool; no quota means no access, with a clear condition. This replaces "no quota object means allowed".
- *Packing.* Among the pool's cards that can take the request, prefer the one with the least remaining capacity, expressed in the claim as an ordered list of alternatives (`firstAvailable`: the preferred card, then any card). Requests for the same pool are placed one at a time so two cannot race for the same slot; different pools are independent. Admins can mark cards as full-card only. Position inside a card prefers the placement that leaves the most large shapes available: among the free devices of the requested size on the chosen card, the one after which the most devices of each larger size remain allocatable under the driver's counters, the lowest position on ties; it is expressed as a first alternative `position` naming the card and the device's position attribute (`--position-attribute`, `partition` on the simulated driver), ahead of the card and the pool. The simulated driver's partitions do not overlap, so only the ordering and the fallback are observable there; the rule itself is proven on a synthetic overlapping model in unit tests and must be verified on real GPUs before `--position-preference` is turned on in production. An assignment with no running consumer may be re-pointed to a fuller card to free a whole card; this is off by default, never touches an assignment with a consumer, and re-checks for consumers immediately before moving. A running slice is never moved. Because a claim's allocation is immutable and user manifests reference the claim by name, a move releases the reservation and deletes the claim under preconditions on its UID and resource version, then creates it again under the same name through the normal placement path; a consumer appearing in between makes the precondition fail and the move is abandoned with the assignment unchanged. A move is attempted only where the new claim can certainly be made: the namespace still opted in, the pool quota leaving room for one device once the old claim is gone, and one placement at a time per pool turned on, which the move relies on and the settings enforce. The assignment keeps its name, phase and expiry and shows a `Moving` condition while the claim is remade; the event `ReservationMoved` records the old and the new card. A move is made only if it strictly reduces the number of partly used cards (so a lone reservation is never shuffled onto an empty card), at most one at a time per pool through the placement gate, and at most one per pool per `--move-interval` (default five minutes); a move whose new placement cannot be reserved after the release ends with the condition reason `MoveFailed` and a warning event, and the assignment then follows the normal pending path. The outcome is judged only on evidence that belongs to the new claim, using the API server's timestamps, and within a bounded time from the move's start; the placement gate holds the pool for a moving assignment only up to that bound plus its own timeout, so a pool can never be held for good even if the move's logic never runs again. The assignment status also records the driver's resource pool of the device, because node-local drivers reuse device names on every node. The setting can also be switched from the policy parameter ConfigMap (`moveUnusedReservations`, `moveInterval`), so an administrator can enable it without a rollout; the controller reads those keys and never writes them.
- *Settings.* Every behaviour that could surprise an operator is behind a setting with a safe default: `--packing` (least remaining, or none), `--position-preference` (on only when `--position-attribute` is set; keep it off on real GPUs until verified there), `--move-unused-reservations` (off), `--serialize-per-pool` (on), and whole-card marking per pool. Cards reserved for whole-card use: the administrator lists card identities (values of the card attribute) under `fullCardOnly.<pool>` in the policy parameter ConfigMap, which only the policy editors may write; the controller reads them and never writes them. A marked card offers only its full-card size: it is excluded from the inventory's free counts for smaller sizes, is never a candidate for them, and the `any` alternative excludes it explicitly so the scheduler cannot fall back onto it; a request of the full-card size prefers marked cards. A claim already allocated is never recreated because the marking changed afterwards; a claim still waiting for the scheduler that could now land on a newly marked card is recreated with the current exclusion. A marking that names too many cards for one claim selector is refused with a clear condition rather than retried. One placement at a time per pool: an assignment whose claim exists but is not yet reserved holds the pool, later requests wait with reason `Queued` and their position, in creation order; a request whose allocation pod is unschedulable or refused, or that has held the pool longer than `--serialize-timeout` (default five minutes), stops holding it, so a pool is never blocked for good.
- *Observability.* Metrics for pool capacity, used and free slices per size, fragmentation per card (which names the node and the card) and rejected requests by reason; one structured log line per placement decision with the pool, the chosen card, the reason and any fallback. The metrics endpoint therefore carries node and card names, one more reason for the TLS and network-policy hardening of the metrics endpoint listed in section 9.
- *Every class of the GPU driver must be a pool.* The write protection covers the pools in the list, so a DeviceClass outside the list that selects the same driver's devices (the NVIDIA driver ships broad default classes such as `gpu.nvidia.com` and `mig.nvidia.com`) would let a user claim a GPU outside the rules. On a real cluster those classes are either listed as pools or disabled in the driver's installation; the controller warns at start about any class that selects a pool driver's devices without being a pool.
- *Verified on the simulated driver only.* To re-check on real GPUs: the product-name and parent-card attributes (and that every device of a card carries the card attribute, since the selectors guard on its presence and a card can be marked whole-card only if its devices all carry it); the driver's default DeviceClasses; the real MIG shapes and counters, including whether a device lists each counter set once, which the position ranking assumes; the position attribute and whether the "leaves the most large shapes" rule holds on overlapping MIG placements before `--position-preference` is turned on; the selector forms with a real scheduler (presence guards, per-type exclusion lists, the three-alternative shape); and how the NVIDIA driver behaves when a reservation is released and the claim made again under the same name.

**Duration, expiry and renewal (decided).**

- The user chooses a duration when requesting, up to the maximum the admin sets for the namespace. The expiry date is stored in the `GPUAssignment` status.
- On the expiry date the assignment is flagged "expired": a banner and a badge in the portal say it will be deleted in 3 days unless renewed, and an event is recorded *(the deletion is milestone 2; today the banner says the workload keeps running)*. The workload keeps running during these 3 days.
- The user can renew an assignment in a namespace where they may change it, before expiry or during the 3 days, within the admin's limits. Renewing clears the flag. Through the portal, requesting needs the right to create pods and GPUAssignment objects in the namespace, renewing the right to patch that object and releasing the right to delete it, each checked afresh on the write, so the portal never lets a user do what `oc` would refuse them; a release of an assignment with running consumers asks for confirmation; a page that is out of date cannot act on an object made again under the same name.
- 3 days after expiry the controller deletes the assignment. Kubernetes does not free a claim that a pod still uses, so the controller first stops the pods using it, then removes the holder and the claim *(milestone 2: today the controller flags expiry, deletes nothing, and a released assignment whose claim is still in use waits with `ClaimInUse`)*.
- Each assignment's expiry is exposed as a metric, so existing alerting can notify by email or chat. The application itself sends no email.
- The 3-day period is a setting.

**Administration (decided).**

- Admins are the users who hold the `gaas-admin` ClusterRole, granted by a cluster admin to people or groups. They need not be cluster admins. The role gives write access to `GPUAssignment` objects in every namespace and nothing else: it carries no right on namespaces, quotas or the policy settings, so a portal administrator enables namespaces, sets their duration limit and edits quotas only through the portal, and the policy settings are changed by a cluster admin; the portal checks it with a SubjectAccessReview on a marker permission that only this role grants, the custom verb `administer` on the virtual subresource `gpuassignments/admin` in the project's API group, so the check names the role's intent and no read-only wildcard role can satisfy it (a wildcard verb, as cluster-admin holds, still does). The portal takes no identity from headers: the proxy forwards the user's access token, the portal asks the API server to review it (user, groups and UID come from that review, cached briefly by the token's hash, the token itself never logged or stored) and refuses any request whose token is missing or invalid, or whose reviewed user differs from the proxy's user header when one is present. A token that carries OAuth scopes must carry exactly the scopes the proxy requests (identity and access checks), and the token must have been issued to the portal's own OAuth client, which the portal checks against the token's record by hash, so a token minted for another client, even one with the same scopes replayed straight at the portal service, cannot act as the user here; the scopes are then left out of the access reviews, because the portal asks what the user may do and acts with its own ServiceAccount. The proxy runs without delegate URLs, without any skip-auth pattern and without client bearer tokens, and the portal does not accept bearer tokens unless a flag meant for tests says so. The portal serves TLS with a service-signed certificate and a NetworkPolicy admits only the proxy pods, which keeps the token path private; because the token itself is verified, no header is trusted on that path. A request without a valid identity is refused with no detail (a browser page request is instead sent through the proxy's sign-out to a fresh login, once within two minutes, so a session the portal cannot use never leaves the user on a bare refusal), every state-changing route re-checks access without the cache, and every response carries a strict Content Security Policy with no inline scripts and no external origin.
- An admin can renew or delete any assignment in any namespace, manage the portal's GPU quotas per namespace and pool, inspect fragmentation per card, and see the card models no pool selects with a ready-to-apply DeviceClass manifest, the allowlist argument and the policy overlay lines for a cluster administrator to apply together, so a new pool is protected from its first second; the portal itself creates no DeviceClass. An admin also enables and disables namespaces for GPU assignments and sets each namespace's maximum duration. The portal performs the quota and namespace writes with its own ServiceAccount on the strength of the administrator marker, checked afresh on every request; admission policies fence those writes. Quotas: only the objects the portal manages (quotas named `gpu-`, labelled as managed by the portal, unscoped, holding only GPU device keys, old and new alike). Namespaces: only the opt-in label (the value `true`, or removed) and the annotation `gaas.dra-gpu-portal.io/max-duration` (a positive duration in the format the `GPUAssignment` policy reads, or removed), every other label and annotation, the spec, finalizers and owner references compared with the stored object and unchanged, never `default`, `openshift`, `openshift-*` or `kube-*`, never a create, delete or subresource. The portal sends a merge patch of the one key with the resourceVersion it read, so a concurrent change by the platform (OpenShift adds its own annotations) makes the write fail and start again from the new version, never overwrite it. The portal checks at start and every ten minutes, with dry runs, that each fence is in place: a quota it must never write and a namespace label it must never write must be refused, a system namespace must be refused, and the opt-in label on its own namespace must be admitted; each kind of write stays disabled until its check passes. The `gaas-admin` role itself grants nothing on namespaces or quotas: a portal administrator changes them only through the portal, where every write is checked, logged and recorded as an event, and with `oc` only a cluster admin can label or annotate a namespace. Administrator actions are recorded as events on the object, naming the administrator, visible to the namespace's users; the history page is best effort, since events expire, and the audit record is the log. Deleting one that is in use asks for confirmation; stopping the pods that use it is *(milestone 2)*, so today the claim waits with `ClaimInUse` until the pods go.
- An admin creates, edits and deletes the GPU quota of each namespace from the portal; the same page enables and disables the namespace and sets its maximum duration, through the portal's fenced namespace writes.
- A user sees the quota and usage of their namespaces, read-only.
- Every request, renewal, release and deletion made through the portal is recorded as an event with who did it and shown to the admin as a best-effort history (events expire; the portal's log is the audit record); writes made with `oc` appear only through the controller's events.

**Opt-in (decided: label).** Only namespaces labelled `gaas/enabled=true` are ever considered: labelled by a cluster admin with `oc`, or by a portal administrator with Enable namespace in the Admin view, which the portal writes for them.

**Opting a namespace out (decided 27 Nov 2026).** Removing the label never stops or deletes anything by itself:

1. New `GPUAssignment`s in that namespace are refused at once (admission policy).
2. Existing assignments keep running, with a status condition saying the namespace is no longer enabled.
3. They cannot be renewed. They end at their normal expiry and are deleted 3 days later, like any other assignment.
4. Portal: the user sees a banner that GPU access for the namespace was withdrawn and that existing assignments end at their expiry date. Admins see the namespace in a "disabled but still holding GPUs" list, with two actions: "Re-enable" (puts the label back) and "Reclaim now" *(milestone 2; today the Admin view shows such assignments in its list with their `NamespaceDisabled` condition, and its namespaces and quotas page enables the namespace again)*.
5. "Reclaim now" is explicit and needs confirmation: it stops the pods in that namespace that use a GPU claim, deletes the assignments and claims, and leaves non-GPU pods alone.
6. Cluster admins (including `kubeadmin`) and `gaas-admin` holders may add or remove the label: a cluster admin with `oc`, a `gaas-admin` holder only through the portal's Admin view (Enable namespace, Disable namespace), since the role grants no right on namespaces. No policy may lock a cluster admin out: the portal's fence applies to the portal's ServiceAccount alone.

Milestone 1 delivers points 1, 2 and 6 with the status condition and end-to-end scenarios; points 3 to 5 come with renewal and the admin functions in milestone 2.

## 6. Web UI

Pages: Inventory (cards, slices, free capacity), My namespaces (assignments, status, quota and usage, expiry and "expiring" or "expired" badges, renew, manifest snippet, Run notebook, release), Assign (the form behind the "Assign GPU to my namespace" button), Admin view (all assignments with renew and delete, quotas and duration limits per namespace, history; shown only to holders of the admin role).

- Screens are drawn first in Claude Design, then implemented as Go `html/template` files.
- Visual language: PatternFly, so it looks native next to the OpenShift console.
- All CSS, JS and fonts are embedded in the binary. No CDN, no call outside the cluster.
- Sign out is a POST through the write guard. It clears the portal's cookies, refuses the same token from then on until it expires (an in-memory list per replica, so a copied proxy cookie no longer reaches the portal), and sends the browser to the proxy's sign-out, which lands on the OpenShift login. The proxy asks the OAuth server with `approval_prompt=force`, so the login is asked for again even while the OAuth server's own session lives; this was verified on the cluster. The portal loads no script.

## 7. Application structure (Go)

```
api/v1alpha1/          GPUAssignment types and generated CRD
cmd/portal/            portal entrypoint
cmd/controller/        controller entrypoint
internal/controller/   reconciler: claim, allocation pod, reservation, expiry and renewal, serialization, moves, metrics
internal/inventory/    ResourceSlice reading, capacity model, whole-card marking
internal/placement/    card and position choice
internal/auth/         identity from the TokenReview of the forwarded token, client binding, SubjectAccessReview checks, CSRF
internal/portal/       handlers, pages, inventory view, write guard; templates and embedded assets under ui/
cmd/portal/            portal entrypoint
scripts/               preflight, install, uninstall
deploy/base/           Kustomize base: CRD, Deployments, Service, Route, RBAC, admission policies
deploy/overlays/       dev, gpu (examples)
docs/                  this file, decisions, runbook
```

Practices applied: `controller-runtime` for the controller, with leader election; informers for reads; context and timeouts on every API call; structured JSON logs (`log/slog`); `/healthz`, `/readyz`, `/metrics`; CSRF token on every form; unit tests against the fake client and controller tests with envtest; `go vet`, `staticcheck`, `govulncheck` in the build.

## 8. Disconnected-ready supply chain

- Build image: Red Hat UBI Go toolset. Runtime image: UBI micro. Proxy: Red Hat's oauth-proxy image.
- Go dependencies vendored in the repository, so a build needs no internet.
- Every image reference goes through one registry prefix variable and is pinned by digest, so pointing at the internal mirror is a one-line change.
- Builds run in-cluster (binary build from the local folder), so no Docker is needed on the workstation.
- Known exception: the simulated driver used on the development cluster is an upstream Kubernetes project, not a Red Hat image. It is rebuilt from source on UBI and is for development only. On a GPU cluster the NVIDIA driver comes through the certified operator.

**Packaging (decided 27 Nov 2026): an OLM operator.** The controller and the portal ship as an Operator Lifecycle Manager bundle: a ClusterServiceVersion that carries the CRD, the RBAC, both Deployments and the admission policies, published in a file-based catalog image. This is the standard way operators are installed, upgraded and mirrored on OpenShift (`oc-mirror` handles catalogs on disconnected sites), and OLM manages the RBAC and ServiceAccounts rather than a hand-applied manifest. The Kustomize base stays as the source the bundle is generated from and as the development install. Details to settle in the first packaging slice: OLM version (the classic Subscription path or the newer ClusterExtension path, both present on OpenShift 5.0), the operator's configuration surface (a cluster-scoped configuration resource versus a ConfigMap), and how the catalog image is built and pinned.

## 9. Security baseline

Runs under the default restricted SCC: non-root, read-only root filesystem, no added capabilities. TLS inside the cluster with service-serving certificates. NetworkPolicies allowing ingress from the router to the proxy only and from the proxy pods to the portal only, on top of a default-deny ingress policy for the namespace (the controller's metrics port is therefore reachable only once a monitoring policy is added). The proxy's session key is a Secret the install step creates from random bytes; the repository ships no secret. Resource requests and limits set. No secret in the repository.

**Write protection for GPU claims and allocation pods.** ValidatingAdmissionPolicies, built into Kubernetes and installed with the application, reject any create, update or delete of a ResourceClaim or ResourceClaimTemplate that references one of the GPU pools, in every namespace, and of an allocation pod (including eviction, exec, attach and ephemeral containers), unless it comes from the controller's ServiceAccount. Exempt by exact identity, because they must keep working: `system:kube-scheduler` for claim updates only (it adds the claim finalizer; it may not create claims, otherwise a pod's extended-resource request would make it create a GPU claim for a user), the kube-system ServiceAccounts of the resourceclaim controller, the garbage collector, the namespace controller, the pod garbage collector and the taint-eviction controller, and nodes for pod deletion only. Pods that request a pool as an extended resource are refused for the same reason. Status writes by the scheduler and the DRA driver use the `status` subresource and are not matched; the default roles grant users only read access to claim status. Templates are covered because a template referenced by a pod makes Kubernetes create a claim on the user's behalf (phase 0, check 10). RBAC alone cannot do this: it has no deny rule, and the default `edit` and `admin` roles already grant these writes (check 4). Together with the per-namespace quota, this is what prevents a user from keeping GPUs outside the rules. Claims for device classes that are not pools are not touched; every class of the GPU driver must therefore be a pool (section 5). A second policy rejects a `GPUAssignment` in a namespace that is not opted in, whose duration exceeds the namespace's limit, or whose size the pool does not offer.

The policies that apply cluster-wide carry their settings (controller identity, pools, allocation image, opt-in label key) as literals that overlays patch, never as a parameter object: a parameterised policy that fails closed would stop every pod and claim write in the cluster the moment its parameter went missing. Only the `GPUAssignment` policy reads a parameter ConfigMap, and that ConfigMap may be changed only by whoever may change the policies themselves, with one exception: the controller publishes each pool's offered sizes into it under `sizes.<pool>` keys, and the guard lets the controller's ServiceAccount change nothing but those keys, on update only, with every other key, `binaryData`, `immutable`, labels, annotations, owner references and finalizers unchanged (a Role on that one ConfigMap grants `get` and `patch`; `managedFields` cannot be compared since the API server rewrites it, which is acceptable because a dropped sizes key fails open to the controller).

**Constraining the portal's own writes (decided 28 Nov 2026).** The portal's ServiceAccount gained the right to write ResourceQuota objects for the administrator pages; because RBAC cannot scope those verbs to the portal's own objects, the policy `portal-quota-protection` does, matching on the portal identity carried as a literal variable like the controller's; the portal verifies the fence at start and every ten minutes with a dry run that must be refused, and keeps quota writes disabled until a check passes. Any other identity is unaffected. The same holds for namespaces: the portal's ServiceAccount may patch them so that portal administrators can enable and disable namespaces and set their maximum duration, and the policy `portal-namespace-protection`, bound the same way, lets that patch change only the opt-in label and the `gaas.dra-gpu-portal.io/max-duration` annotation (all other labels and annotations, added, removed or changed, are compared between the object and the old object), refuses `default`, `openshift`, `openshift-*` and `kube-*` outright, and refuses any create, delete or subresource write; its literal settings are the portal identity and the opt-in label key. `managedFields` and `resourceVersion` are not compared, since the API server rewrites them; the portal's resourceVersion precondition is what keeps a concurrent change from being overwritten. The portal verifies this fence too at start and every ten minutes (three dry runs: a foreign label and a system namespace must be refused, the opt-in label on its own namespace admitted) and keeps namespace writes disabled until a check passes. The `gaas-admin` role is given no right on namespaces or quotas. The portal holds no right to create DeviceClasses: a class created outside the allowlists would put devices beyond the claim protection and the quotas until the next rollout.

**Constraining the controller itself (decided 27 Nov 2026, from the security review of the first controller slice).** The controller's ClusterRole necessarily allows pod and claim writes in every namespace, since RBAC cannot express "only labelled namespaces". Admission policies bound to the controller's ServiceAccount therefore limit what it may do: create pods only in opted-in namespaces and only in the exact shape of the allocation pod (label, a single controller owner reference to a `GPUAssignment`, the configured image and command, no environment, no service account token, no volumes, init or ephemeral containers, host namespaces, node name, priority, tolerations or affinity, fixed requests and limits, the restricted security context); never update, exec into or attach to pods; delete only allocation pods (milestone 2 widens this to pods using an expired claim); create only claims that ask for exactly one device of a pool and are owned by a `GPUAssignment`, in one of three shapes: a single exact request; for packing, two ordered alternatives named `preferred` and `any`; or, with position preference, three named `position`, `preferred` and `any` in that order, all for the same pool, one device each with one CEL selector each (the policy enforces the shape, the names, the order and the pool; the size and the narrowing to the chosen card are the controller's, since quota counts devices per pool regardless of size); delete only labelled claims, never update a claim; and on the status of claims owned by a `GPUAssignment`, only add or remove that assignment's `reservedFor` entry and clear the allocation when none remains (the driver's `status.devices` disappears with the allocation). Deletion and release are allowed in any namespace, so that an assignment whose namespace was opted out can still be released. A compromised controller token is then of little use outside the GPU namespaces. The controller also accepts only the pools in its allowlist, so a user cannot steer it to another class, and recomputes the expiry on every reconcile from the creation time and the current duration, bounded by the cluster maximum, bounded by the namespace maximum and then the cluster maximum, so a renewal through the API or the portal takes effect (events `Renewed` and `Shortened`), an expired assignment renewed within the grace returns to Reserved with its claim untouched, and a later expiry is deferred, with a visible condition, while the namespace is opted out. Because the bound is applied on every reconcile, lowering a maximum shortens running assignments and raising it re-extends those it had capped.

**The `GPUAssignment` policy** refuses, with a message that says what to fix, an assignment in a namespace that is not opted in, a duration above the namespace's maximum (annotation `gaas.dra-gpu-portal.io/max-duration`, else the configured default), a pool that is not offered, a size the pool does not offer (compared as quantities with the sizes the controller published for that pool, naming the sizes and the nearest larger one; when no sizes are published for a pool the request is admitted and the controller decides, so admission is the first line of defence and the controller the second), and a requester other than the writer's own user name unless the portal sets it. It also forbids anyone but the controller, or a cluster administrator holding `update` on `gpuassignments/finalizers` as the break-glass, to remove the controller's release finalizer, since a user who stripped it and deleted the assignment would leave the claim stuck on its delete-protection finalizer with the device still allocated. Spec rules run on create and when the field changes, so the controller's metadata-only updates are never blocked. This policy alone reads its settings (opt-in label key, portal ServiceAccount, pools, default maximum duration) from the guarded ConfigMap parameter; the cluster-wide policies carry theirs as literals. An overlay patches both together with the controller's arguments, and the test suite checks that the literals, the ConfigMap and the Deployment agree.

**The portal's public URL is a security setting.** The ConfigMap `dra-gpu-portal-portal-config` holds the only origin the portal accepts writes from, so it must be writable only by whoever administers the portal's namespace, like the policy parameter ConfigMap; a Route host change requires writing it again, and the portal logs the configured origin at start.

Install and uninstall order matter for the controller's identity: the namespace is created by an administrator before anything else, and on uninstall the policy bindings and the controller's ClusterRoleBinding go before the namespace, so that nobody can recreate the namespace and ServiceAccount and inherit the controller's rights and exemptions. GPU claims that existed before the policies were installed are cleaned up by an administrator, since users can no longer delete them.

**Namespace quotas.** User namespaces carry their own CPU and memory ResourceQuota. Anything the application creates in a user namespace counts against it, and a namespace with a requests quota rejects pods without requests. So the application creates no lasting pod in a user namespace. The two exceptions are the short-lived allocation pod of section 5 (a few MB, deleted within seconds; when the namespace quota rejects it the assignment reports it instead of failing silently) and the optional notebook, which the user starts deliberately and whose requests and limits are a setting that must fit the namespace's quota.

## 10. Delivery with agents

Fable 5.2 orchestrates: it owns this document, splits the work, reviews every result and runs the integration.

| Work | Model |
|---|---|
| Scaffolding, Kustomize manifests, Makefile, docs, running checks and collecting output | Haiku |
| Handlers, templates from the designs, inventory model, tests | Sonnet |
| Auth and access-check logic, assignment and expiry logic, security review | Opus |
| Architecture, task breakdown, final review, cluster integration | Fable 5.2 |

Milestone 1, the proof of concept: `GPUAssignment` resource and controller (claim, reservation, duration, expiry flag); portal with login, namespace list, inventory, assign, release and read-only quota; admission policies and quota.

Milestone 2: renewal, deletion 3 days after expiry, admin quota and duration management, history, notebook example, metrics.

An early half-day test on a GPU cluster, with plain manifests and no portal, checks that the NVIDIA driver creates and removes slices reliably. If it does not, pre-cut MIG slices offered through DRA are the fallback; the portal and controller do not change.

Phases: 0 verify assumptions on the cluster → 1 UI design → 2 skeleton and deployment → 3 auth and namespace filtering → 4 inventory → 5 assign and release → 6 hardening and runbook → 7 run on a GPU cluster with the NVIDIA driver.

## 11. Verified in phase 0

Checked on the development cluster (OpenShift 5.0.1, Kubernetes 1.36.5) on 27 Nov 2026 with the simulated driver and the scripts in `hack/phase0/`. One script per check; the number is the check number.

1. `resource.k8s.io` is served on the development cluster, and at which API version. **Verified: `resource.k8s.io/v1`.**
2. The integrated OAuth server and service-account OAuth clients behave on 5.0 as on 4.x, including the scopes available. **Verified in part.** The OAuth metadata advertises the scopes `user:info`, `user:check-access`, `user:full`, `user:list-projects` and `user:list-scoped-projects`, the `authorization_code` grant and PKCE S256. An htpasswd identity provider works with `oc login`. The oauth-proxy flow itself was checked with the portal deployment slice (28 Nov 2026): the OpenShift provider needs an in-cluster ServiceAccount token to start even without delegate URLs, which is why the proxy runs in its own pod with a rights-less ServiceAccount. Proxy image: `registry.redhat.io/openshift4/ose-oauth-proxy-rhel9`, newest tag `v4.17`, still rebuilt monthly.
3. ResourceQuota per device class works for claims. **Verified.** The quota resource is `<device class>.deviceclass.resource.k8s.io/devices`. With a limit of 2, two one-device claims were admitted and the third was rejected with an exceeded-quota error. The quota is charged when the claim is created, before any allocation.
4. Whether the default `edit`/`admin` roles already include ResourceClaims. **Verified: they do.** `edit` and `admin` grant create, delete, deletecollection, patch and update on ResourceClaims and ResourceClaimTemplates; `view` grants read. The admission policy is therefore required.
5. The simulated driver's kubelet plugin runs under OpenShift's security constraints. **Verified with the `privileged` SCC.** The plugin needs hostPath mounts of the kubelet plugin directories and `/var/run/cdi`, like the NVIDIA driver does. CRI-O reads the CDI specs with no configuration change: a consuming pod sees the `GPU_DEVICE_*` environment.
6. The internal image registry is usable on the single node. **Verified: removed on the development cluster, so images come from an external registry.**
7. Free memory on the node once settled. **Verified: about 2.4 GiB of unrequested memory** (allocatable 14860Mi, requests 12415Mi) after removing an unused GitOps installation. Every pod this project creates sets requests and limits.
8. A claim shared by the holder and a client pod behaves as expected, and the slice is released when the last consumer goes. **Verified.** Both pods ran on one partition; `status.reservedFor` listed both. Deleting the client left the claim allocated; deleting the holder, the last consumer, cleared `status.allocation` within seconds.
9. Which Red Hat workbench image to use for the notebook, and whether it fits on a small development node. **Verified in part.** Image: `registry.redhat.io/rhoai/odh-workbench-jupyter-minimal-cpu-py312-rhel9`, newest published tag `v3.5.4` (a CUDA variant exists for GPU clusters; the digest published in the upstream manifests for 3.6 is not yet in the registry). Size 2.7 GB; pulled and started in 27 seconds on the development node; runs under the restricted SCC as an arbitrary user; about 140Mi of memory idle after a minute, so requests of 256Mi fit. The Jupyter HTTP endpoint did not report ready within three minutes in the scripted check; the notebook feature (milestone 2) will settle the startup arguments and a readiness probe on port 8888.
10. A ValidatingAdmissionPolicy can restrict claim and holder writes to the controller's ServiceAccount without blocking the scheduler, the DRA driver or garbage collection. **Verified.** A policy on ResourceClaims and ResourceClaimTemplates in opted-in namespaces denied a cluster admin's create and delete, allowed the controller's ServiceAccount, and left scheduling, deallocation and garbage collection working. The exemptions needed are: the controller's ServiceAccount, the group `system:serviceaccounts:kube-system` (resourceclaim controller, garbage collector, namespace controller), and `system:kube-scheduler`, which adds the claim finalizer with a normal update. Status writes go through the `status` subresource and are not matched. **Finding:** a ResourceClaimTemplate referenced by a pod makes the resourceclaim controller create a claim on the user's behalf, so the policy must cover templates as well; with templates covered, a user cannot obtain one.
11. The holder can reference the claim without the device being attached to its container. **Verified.** A pod that lists the claim in `spec.resourceClaims` without any container `resources.claims` entry reserves the claim and receives no device environment.
12. Whether a claim can stay reserved by a non-pod consumer (the `GPUAssignment` itself), which would remove the need for holder pods. **Verified: yes.** With a `GPUAssignment` entry in `status.reservedFor`, the claim stayed allocated for two minutes with no pod, a client pod then used the device, and the claim stayed allocated after the client left. Constraints found: the API refuses a `reservedFor` entry before the claim is allocated, so one pod must trigger the first allocation; the resourceclaim controller keeps non-pod entries but clears `status.allocation` only when it removes the last pod entry itself, and the controller must therefore clear the allocation on release (a status patch removing `status.allocation` is accepted); the `delete-protection` finalizer keeps a claim with a remaining entry from being deleted, so the entry is removed before the claim. Holder pods are dropped (section 5). **Addendum from the first controller slice:** on Kubernetes 1.36 the API server authorises any change to `status.allocation` or `status.reservedFor` through the virtual subresource `resourceclaims/binding` (verb `patch` or `update`) in addition to `resourceclaims/status`; phase 0 ran as cluster-admin and did not see this, the controller's ServiceAccount did.

## 12. Fit for enterprise environments

| Situation | How the design handles it |
|---|---|
| OpenShift older than 4.21 | Not supported: DRA is generally available from 4.21. |
| Cluster already uses the GPU Operator's device-plugin mode with static MIG | DRA mode replaces it for the whole cluster. Existing GPU workloads must move from device-plugin requests to claims. Plan it as a migration. |
| Disconnected cluster with a mirror registry | Red Hat images, vendored modules, one registry prefix setting. If in-cluster builds are not allowed, build outside and push to the mirror. |
| Zones or nodes that must not run workloads | Placement rules are a Kustomize patch in the overlay. |
| GitOps | Kustomize base plus overlays, usable from Argo CD as is. |
| Namespaces carry ownership labels | The admin page can group assignments by label keys given in configuration. |
| Card models with different slice sizes | Sizes come from ResourceSlices only. Nothing is hardcoded. |
| Application metrics | Exposed on `/metrics` with a ServiceMonitor. Requires user workload monitoring. |

The opt-in label key defaults to `gaas/enabled` and is configurable.

No external policy engine is required: the write protection in section 9 uses the built-in ValidatingAdmissionPolicy.

## 13. Public repository rules

This repository is public and must be usable by anyone.

- No organisation, team, person, cluster, host, domain, IP address or internal namespace name anywhere: code, manifests, docs, tests, commit messages.
- Examples use `example.com`, `my-namespace` and placeholder registries.
- Everything environment-specific is configuration: registry prefix, label keys, device class name, notebook image, route host.
- Environment overlays that hold real values live outside the repository. The repository ships only `dev` and `gpu` example overlays.
- No secret, kubeconfig or token is ever committed. `.gitignore` and a secret scan in the build enforce it.
- A README explains prerequisites, install, configuration and removal for a reader who knows OpenShift but not this project.
- Licence: Apache 2.0 proposed, to confirm.

## 14. Install on a disconnected site from a plain download

Goal: download the repository on a restricted network, follow the README, and have a working application with no step that needs the internet.

**The repository is self-contained**

- Works from a ZIP download as well as from `git clone`: no submodules, no large-file storage, no symlinks.
- Go dependencies are committed in `vendor/`. The build runs with the module proxy turned off.
- All web assets (CSS, JS, fonts, icons) are in the repository and embedded in the binary.
- Shell scripts are forced to LF line endings by `.gitattributes`, so a file edited on Windows still runs on Linux.

**Only `oc` is needed on the install machine**

No Go, Helm, Make or container tool is required for the default path. Kustomize is the one built into `oc`. Every script is also documented as the plain `oc` commands it runs.

**One settings file**

The installer copies `deploy/overlays/example` to a private overlay and edits one file: full image reference for each image (so any mirror layout works), route host, label key, device class name, notebook image. Nothing else in the repository is edited.

**Two ways to get the application image**

- A. Build in the cluster from the downloaded source, using the Red Hat Go toolset image from the site's mirror. Needs the cluster's internal registry and builds to be enabled.
- B. Use the pre-built image attached to each release as an archive file, and push it to the site's registry with `skopeo` or `podman`. Needs no build and no registry proxying.

The other images (login proxy, holder, notebook) are Red Hat images pulled through the site's mirror.

**Preflight before anything is created**

`scripts/preflight.sh` is read-only and prints one line per check with a clear verdict:

- OpenShift version and the DRA API being served;
- a DRA GPU driver and a DeviceClass present;
- each configured image reachable from the cluster;
- internal registry and builds available (decides path A or B);
- user workload monitoring enabled (optional, for metrics);
- the installer's own permissions.

**Install in two steps, by privilege**

1. Cluster-scoped objects (ClusterRole, bindings), applied once by a cluster admin.
2. Everything else, inside the application's namespace.

A matching uninstall removes exactly what was created.

**Install through OLM (decided 27 Nov 2026).** The release path is the operator bundle in a catalog image (section 8): the site mirrors the catalog and the operator image with `oc-mirror`, adds the catalog source, and installs the operator from OperatorHub or with a Subscription manifest. OLM then owns the CRD, RBAC and Deployments and handles upgrades. The two-step Kustomize install above remains for development and for sites that prefer plain manifests; both come from the same base.

**Proof before release**

Each release is installed on the development cluster from a fresh ZIP download, with outbound access cut during build and deployment, and the smoke test must pass. Anything outside the repository's control stays a documented prerequisite: OpenShift 4.21 or later, the GPU Operator in DRA mode, mirrored Red Hat images.

## 15. Decisions log

| Date | Decision |
|---|---|
| 27 Nov 2026 | Go application, Claude Design for the screens, OpenShift login and RBAC |
| 27 Nov 2026 | Simulated driver on the development cluster only; GPU clusters use the real NVIDIA driver |
| 27 Nov 2026 | Client claims a slice and references it in their own pod manifests |
| 27 Nov 2026 | Holder pod, namespace opt-in label, per-namespace quota, expiry, metrics, admin page, Kustomize overlays: all in |
| 27 Nov 2026 | "Run notebook" example added |
| 27 Nov 2026 | No policy engine in the PoC |
| 27 Nov 2026 | Opt-in label is `gaas/enabled=true`, key configurable |
| 27 Nov 2026 | Public repository: everything anonymised and configurable |
| 27 Nov 2026 | Must install on a disconnected site from a plain download, with a read-only preflight |
| 27 Nov 2026 | Holder kept for the whole assignment |
| 27 Nov 2026 | Only the portal writes GPU claims and holders, enforced by a ValidatingAdmissionPolicy |
| 27 Nov 2026 | Assignments carry a duration; flagged at expiry, deleted 3 days later (pods using them are stopped); users renew their own |
| 27 Nov 2026 | Admins (`gaas-admin` role) renew or delete any assignment and manage quotas from the portal; users see their quota read-only |
| 27 Nov 2026 | Anyone who can create pods in an opted-in namespace can request a GPU for it |
| 27 Nov 2026 | Operator pattern: `GPUAssignment` custom resource and controller; the portal is a front end and requests can also be declarative |
| 27 Nov 2026 | Delivery in two milestones |
| 27 Nov 2026 | Images are built and pushed from the developer workstation; CI only builds and tests |
| 27 Nov 2026 | Phase 0 run on the development cluster; results in section 11 |
| 27 Nov 2026 | The write-protection policy covers ResourceClaimTemplates as well as ResourceClaims; scheduler and kube-system controllers exempt |
| 27 Nov 2026 | No application pod in a user namespace except the notebook; its requests are a setting, since namespaces carry CPU and memory quotas |
| 27 Nov 2026 | Delivered as an OLM operator bundle in a file-based catalog; the Kustomize base remains the source and the development install |
| 27 Nov 2026 | Holder pods dropped: the `GPUAssignment` holds the claim through a `reservedFor` entry; a short-lived pod triggers the first allocation; the controller clears the allocation on release (phase 0, check 12) |
| 27 Nov 2026 | A third admission policy bound to the controller's ServiceAccount constrains the controller's own pod and claim writes; the controller accepts only the configured device class and keeps the expiry computed at admission (security review of the first controller slice) |
| 27 Nov 2026 | Per-namespace duration limit is the namespace annotation `gaas.dra-gpu-portal.io/max-duration`; policy settings come from one ConfigMap parameter; the controller may delete and release in any namespace; only the controller may remove its finalizer |
| 27 Nov 2026 | Cluster-wide policies carry their settings as overlay-patched literals, not parameters, so a missing parameter can never block pods or claims cluster-wide; GPU-class claims are protected in every namespace; the allocation pod shape is pinned; a cluster admin keeps a break-glass on the finalizer (security review of the policies) |
| 27 Nov 2026 | Opting a namespace out stops nothing by itself: new assignments refused, existing ones run to expiry with a status condition and cannot be renewed; admins may re-enable or explicitly "Reclaim now"; cluster admins and `gaas-admin` holders may change the label and no policy locks a cluster admin out. Points 1, 2 and 6 in milestone 1, the rest in milestone 2 |
| 27 Nov 2026 | GPU pools: one pool per card model as a DeviceClass; the controller takes an explicit allowlist of pools; `spec.deviceClassName` becomes `spec.pool`; sizes and fit come from the driver's ResourceSlices, never from free memory; pool access is the per-pool quota (no quota, no access); packing fills already-sliced cards first with ordered alternatives in the claim, one placement at a time per pool; full-card-only cards, position preference and moving unused reservations (off by default) follow; all behind settings |
| 28 Nov 2026 | Whole-card marking lives in the policy parameter ConfigMap (`fullCardOnly.<pool>`, card identities), not in a flag or a node label: the simulated driver puts several cards on one node and publishes no per-card label, the card attribute is the one identity both drivers share, and the ConfigMap is already the administrator-only, policy-guarded place for per-pool settings; the controller reads it and keeps writing only `sizes.*` | A flag needs a rollout per change; a node label cannot single out a card; one mechanism, one guard |
| 28 Nov 2026 | Portal identity comes from a TokenReview of the access token the oauth-proxy forwards, not from user and group headers; the administrator marker is the custom verb `administer` on `gpuassignments/admin` | A forwarded groups header is not provably controlled by the proxy, so a user could have claimed any group; read-only wildcard roles grant `get`, so the marker needs a verb they never contain |
| 28 Nov 2026 | The oauth-proxy authenticates with a dedicated `OAuthClient` (scope-restricted, secret generated at install) instead of the portal ServiceAccount and runs in its own pod with a rights-less ServiceAccount, reaching the portal over TLS behind a NetworkPolicy; bearer tokens stay unsupported (no delegate URLs) | The proxy parses untrusted input from the internet; with the ServiceAccount as OAuth client it held the portal's full rights. Delegate URLs would make the proxy accept any bearer token, full-scope ones included |
| 28 Nov 2026 | Renewal is implemented by recomputing the expiry on every reconcile from creation time plus the current duration, bounded by the cluster maximum; renewing an expired assignment within the grace revives it; lowering or raising the cluster maximum therefore moves existing assignments accordingly | Section 5 promised renewal and revival within the grace; the controller had set the expiry once and ignored later edits |
| 28 Nov 2026 | The administrator pages write quotas with the portal ServiceAccount on the strength of the administrator marker, fenced by an admission policy to the portal-managed objects and verified at start; the portal creates no DeviceClass and instead hands the administrator the manifest and allowlist changes to apply together; the namespace duration limit stays read-only in the portal | Administrators need not hold cluster-wide quota rights, as section 5 decided; RBAC cannot scope the verbs, policies can; a DeviceClass created before the allowlists change leaves its devices unprotected, as the security review showed; patching namespaces could not be limited to one annotation |
| 28 Nov 2026 | The portal's origin check compares the browser's `Origin`, or `Referer` when absent, with a configured public URL set by the install step; a write with neither is refused; writes are disabled when the URL is unset | The first manual test showed every browser write refused: the check compared `Origin` with the request's host, which behind the proxy is the portal's Service name |
| 28 Nov 2026 | Sign out clears the portal's cookies, refuses the signed-out token until it expires, and ends the proxy session; it does not call the OAuth server's logout | On the cluster the proxy's sign-out alone led to a fresh login prompt (`approval_prompt=force`), and a background logout call did not clear the OAuth session anyway; deleting tokens needs a right RBAC cannot scope to the user's own token |
| 28 Nov 2026 | Portal administrators enable and disable namespaces and set each namespace's maximum duration from the Admin view. The portal's ServiceAccount gains `patch` on namespaces, fenced by `portal-namespace-protection` to the opt-in label and the max-duration annotation (every other label and annotation compared with the old object; no system namespace; no create, delete or subresource), verified by dry runs at start and every ten minutes like the quota fence. `gaas-admin` gets no right on namespaces or quotas, so with `oc` only a cluster admin labels or annotates a namespace. This replaces "the namespace duration limit stays read-only in the portal" | A portal administrator could not enable a namespace at all: the role had no right on namespaces and the portal did not write them. Widening the role would have given every portal administrator every label and annotation of every namespace with `oc`, unrecorded; through the portal each write is checked, logged and recorded as an event, and a policy that compares the old and new objects limits the right to two keys, which RBAC cannot |
