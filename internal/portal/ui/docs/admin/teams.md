# Teams

<!-- part 21 -->
### Teams and the team label

- A **team** is every namespace with the same value of the team label (by default `opengpuaas.io/team`). The label is set by cluster administrators or by the cluster's provisioning, never by users.
- A namespace without a team label gets no GPU.
- An optional organisation label groups teams for the billing report.
- A team's settings are its `GPUTeam` object, which the Teams page writes. A cluster administrator may also write it with `oc apply`, the scripted path; it is admitted as the page's change is.

### Service levels and the level label

- A namespace's **service level** is the value of a second label, the level label (by default `opengpuaas.io/level`), set like the team label.
- The levels are an ordered list, lowest first: by default `default`, `gold`, `premium`. A level opens the default pools, the pools of its own level and those of every lower level.
- Each level has a default and a maximum duration for Timed reservations (by default 3 days and 30 days). A request asks for at least the minimum duration, the same for every level (`OpenGPUaaS` `spec.reservations.minimumDuration`, from 1s to 24h and at most every level's maximum, written into the policy parameter `minimumDuration`; unset, or the parameter absent as in the Kustomize base, it is 10 minutes, or the smallest level maximum when that is shorter). A request or an extension below it is refused, by admission and by the controller, with a message naming the minimum. The minimum binds requests and extensions, not shortenings: a user may shorten a reservation below it, as Release ends one early anyway.
- A namespace with a team but no level, or a level that is not configured, gets no GPU.

### Team quota per pool

- Each team has a **quota** per pool, in GB of GPU memory, shared by all its namespaces. A whole card counts for its full memory.
- The quota is the pool's quota per team unless the team has its own. A team may also have a lifetime limit: the part of the quota its Lifetime reservations may hold. The limit is the team's own, else the pool's, else 0: until one is set, no Lifetime reservation becomes active.
- A request that would take the team over its quota is refused at once with the figures, per namespace. Nothing is queued for quota.
- The Teams pages draw each team's use of a pool as a bar against the limit: plain below 80 %, amber from 80 %, red at 100 % with the words "Quota reached: no new reservation in this pool until the team frees some", and the chip **Over quota** when the team holds more than its limit; a pool without a limit has no bar.

### Timed and Lifetime reservations

- A **Timed** reservation runs to its end date. Its users may extend it up to the maximum of the namespace's level. At its end date it expires; its pods keep running until its pod stop date (1 day later by default), and the reservation itself stays, renewable and counted in the team's quota, until its deletion date (3 days later by default), when the GPU goes back to the pool.
- A **Lifetime** reservation never expires. Users request it; until an administrator approves it, and while it does not fit the team's lifetime limit, it runs as Timed.

<!-- part 64 -->
### What is billed, and to whom

- What is **reserved** is billed, not what is used: GB-hours for slices (a GB held for an hour), and also card-hours for reservations in a whole-card pool (a slice the size of a card counts in GB-hours only). A card is normally not billed while it is unhealthy (see [Billing while a card is unhealthy](../admin-guide.md#billing-while-a-card-is-unhealthy)).
- The hours are priced with the pool's price weight in force at the time: in the currency of that price, or in cost units, which are not money, when it has none.
- The bill goes to the namespace's team, and to its organisation when the organisation label is set. The GPU activity is shown beside it and never billed.

<!-- part 82 -->
### Give a namespace GPU access

1. Open **Namespaces** in the Administration menu.
2. Find the namespace and set its **Team** and its **Level**, then press **Save**. The save changes the namespace's labels with your own cluster rights: it needs the right to patch namespaces, which a cluster administrator has. Without it, the page shows the labels read-only.
3. Without the portal, a cluster administrator runs `oc label namespace <namespace> opengpuaas.io/team=<team> opengpuaas.io/level=<level>` (with the label keys in force, shown on the **Settings** page).
4. Open **Teams**: the team appears with its namespaces and the pools it may use.

### Raise a namespace's level

1. Open **Namespaces** in the Administration menu.
2. Choose the new **Level** of the namespace and press **Save** (or run `oc label namespace <namespace> opengpuaas.io/level=<level> --overwrite`).
3. The namespace may now use the pools of the new level. Its running reservations keep their end dates; its users may extend them up to the new maximum.

### Mark pools default, open a pool to a team, set quotas

1. Open **Pools** in the Administration menu. Every pool of the installation is listed. A card model that no pool selects is listed under **Card models without a pool**. A cluster administrator makes its pool: with **Create a pool** where the operator installed the application, else by hand (see "Pools and sizes" below).
2. For a pool, set its **Display name**, its **Service level** (**Default pool (every level)**, which every team may use; **Level X and above**; or **Grant only**, for the teams it is granted to), its **Quota per team** and its **Lifetime limit per team**, then press **Save**. While that limit is 0, the pool says "Lifetime requests can be made but none can become active: limit 0", or names the teams whose own override lets them activate one.
3. To change one team only, open **Teams** and choose the team.
4. Under **Pools for this team**, switch a pool on or off for the team, or give it a non-default pool, and set a **Quota override** or a **Lifetime limit override**; press **Save**. **Use the pool defaults** removes the overrides.
5. **GPU for team** switches the whole team on or off. A team switched off keeps its running reservations to their end; new requests and extensions are refused.
6. A change that takes something away asks you to confirm first: switching a team or a pool off (also **Switch every pool off**), removing a grant, disabling a pool, lowering a quota, a lifetime limit or a namespace cap, whatever is held (a limit set where there was none asks only when it lands below what is held; clearing a lifetime limit lowers it to 0), or **Use the pool defaults** when the pool's values are lower. The page says what will happen and that nothing running is stopped; press the button again there, or **Cancel**. A change that only raises or opens goes through at once, except a save on the Pools page that opens a pool made with **Create a pool**: that asks first, and says which teams have access and at what price.

### Approve, refuse or switch a Lifetime request

1. Open **Reservations**: while requests wait, the oldest five head it under **Waiting for you**, with the same buttons as below. **Approvals** lists them all; the bell in the top bar opens it and shows their number on every page, and Home counts them.
2. For each request, read the team, the pool and size, and the team's lifetime limit.
3. Press **Approve**, or write a reason (the requester reads it) and press **Refuse**. A decision is final: to undo it, delete the reservation. A decided reservation cannot be created again as it was, from a backup or on another cluster: take `spec.approval` out of its manifest, and an administrator decides again. Nobody decides his own request, neither to approve nor to refuse it: another administrator does. The portal refuses it, and so does the cluster with `oc` or from Git, for a cluster administrator too. A reservation that names no requester is decided by nobody: make it again in the portal, or with `spec.requester` set to the user name of who creates it. The name cannot be changed or added after the creation. A Git tool cannot approve what its own account created. A request sent through a Git tool carries the tool's account as requester, so the cluster cannot see who wrote it: review such requests in Git. The rule compares user names: it does not see that two accounts belong to one person, and a cluster administrator can still act as someone else or change the policies; the Kubernetes audit log shows both.
4. When **Approve** is disabled because the team's lifetime limit in the pool is 0, press **Set a lifetime limit** beside it: it opens the team's form on that pool (the pool's own form when the team has no GPUTeam, since the pool's limit then applies to every team) with the request's size proposed; **Save** brings you back to Approvals.
5. To make a Timed reservation Lifetime without a request, use **Make Lifetime** on the **Reservations** page.

<!-- part 314 -->
## Durations

- Each service level has a **Timed default**, which the Assign page proposes, and a **Timed maximum**. The defaults are 72h and 720h for every level. In 0.3, the duration and maximum count by default from the first GPU hold (`Reserved`). While a request waits, its deadline is creation time plus duration. With `Creation` selected, or if the policy parameter map lacks `reservationDurationFrom`, waiting counts toward the duration and maximum. Changing the setting keeps the end dates of reservations that already held a GPU. The Settings page shows the level limits from the `OpenGPUaaS` object and the command a cluster administrator runs to change them.
- Admission refuses a request or an extension beyond the maximum of the namespace's level. A namespace without a configured level gets no GPU.
- Lowering a maximum keeps the end date of every running reservation; it applies to new requests and extensions. A reservation whose end date is now beyond the maximum keeps it and cannot be extended.
- A Lifetime reservation, once active, has no end date.

## Reservation churn limit

A namespace may create at most N new reservations per rolling hour, however they are created (the portal or `oc`); the controller counts them, and deleting reservations does not lower the count. N is `spec.reservations.creationsPerHour` on the `OpenGPUaaS` object (0 to 1000, default 30, 0 = no limit), for example `oc patch opengpuaas cluster --type merge -p '{"spec":{"reservations":{"creationsPerHour":30}}}'`; the operator writes it into the policy parameter `reservationCreationsPerHour`, which the controller reads live, and the Settings page shows it. A reservation over the limit is refused for good (phase `Failed`, reason `OverCreationLimit`, a Warning event `Rejected`) with the message "namespace X created M reservations in the last hour; the limit set by the administrator is N per hour; try again after YYYY-MM-DD HH:MM UTC"; it holds no GPU and leaves no billing record. Refused reservations count too. Extensions, renewals, Lifetime requests, approvals and deletions never count; a reservation an administrator creates in a namespace counts against it.

## Reservations a namespace may hold

The churn limit bounds how fast a namespace creates reservations, not how many it keeps. A namespace may hold at most N reservations at once, however they are created; N is the policy parameter `reservationsPerNamespace` (0 to 10000, default 100, 0 = no limit). The reservation over it is refused for good (phase `Failed`, reason `OverStock`, a Warning event `Rejected`) with the message "namespace X holds N GPU reservations, the most the administrator allows (N); delete the ones it no longer needs, then create this one again". Every reservation still stored counts, one being deleted included, a refused one that an administrator can still mend (`NoTeamLabel`, `NoLevel`) included; only a reservation refused for good and not deleted yet does not. Reservations created in the same second may overshoot the cap by at most the churn limit. A lower value refuses new reservations only: nothing that holds a GPU is touched.

A reservation refused for good at admission (`OverCreationLimit` or `OverStock`) is deleted `refusedReservationTTL` after its refusal (a duration from `1m` to `168h`, default `15m`): the controller publishes the date in its status (`deleteAfter`), deletes it once that date has passed, and records a Normal event `DeletedAfterRefusal` once it is gone. It never held a GPU and leaves no billing record. A reservation refused for another reason stays until someone deletes it. Only the controller and cluster administrators may add a finalizer to a reservation (a delete with `--cascade` still works), so nobody else can keep one Terminating after this deletion.

Both values are read live from the policy parameter ConfigMap; absent means the default, and an invalid value keeps the last valid one (logged once). Set them with, for example, `oc patch configmap opengpuaas-policy-params -n opengpuaas --type merge -p '{"data":{"reservationsPerNamespace":"50","refusedReservationTTL":"30m"}}'`; the operator leaves keys it does not own as they are.

These settings are the controller's and judge a reservation after it is stored. What a namespace can store is bounded before storage by the **reservation quota**: in every namespace with a team the controller keeps a ResourceQuota named `opengpuaas-reservations` whose one limit, `count/gpureservations.opengpuaas.io`, is `reservationsPerNamespace` plus `reservationCreationsPerHour` (130 by default: room for the reservations a namespace keeps and for an hour of refused ones waiting for their deletion). The API server refuses the create over it before anything is stored ("exceeded quota"; the portal says "This namespace already holds as many GPU reservations as its quota allows (130)…"). It follows both settings live, is written back if someone edits or deletes it, and goes when the namespace loses its team; `reservationsPerNamespace` 0 removes it everywhere (and the stock limit with it). It counts creates only: updates, releases and deletions, yours included, never meet it. For a few seconds after it is created (a namespace just given a team), until the cluster's quota controller has counted the namespace, reservation creates there are refused with "status unknown for quota"; the portal says to try again in a few seconds. The bound assumes refused reservations go within about an hour; with a long `refusedReservationTTL` (up to `168h`) a burst of refused creates stays stored until that time and can fill the bound, so the namespace's creates are refused until the refused reservations are deleted (by hand, or by raising `reservationCreationsPerHour`); keep `refusedReservationTTL` short unless bursts are not expected. The name `opengpuaas-reservations` is the controller's: give your own quota another name. Your own quotas still apply, the stricter refusing: `deploy/overlays/example/tenant-resourcequota.yaml` is an example that also bounds the claims (`count/resourceclaims.resource.k8s.io`), with how to choose the numbers.

## A team's requests on a waiting list

A request joins its pool's waiting list (no free device of its size, or not enough whole cards) only within its team's quota: what the team holds in the pool, plus its requests already waiting in the same list (the same size, or whole cards), plus this one, must stay within the team's quota in the pool and the namespace's cap there. The portal applies this rule when it offers to wait; the controller applies it to every request, so one made with `oc` cannot queue past the quota either. The policy parameter `waitingPerTeam` also bounds the count: the most requests of one team on the waiting lists of one pool, every size together (0 to 10000, default 0 = no count limit; useful for teams without a quota). A request over either is refused for good (phase `Failed`, reason `OverWaitingLimit`, a Warning event `Rejected`) with a message that gives the figures (the quota and what the team uses, or how many requests the team has waiting and the most it may have); the portal shows it on the reservation. Only a request joining for the first time is judged: the members keep their places when a quota or the setting is lowered, and a reservation that ever had a place (its status records when, `joinedWaitingListAt`) is not judged again when it comes back to the list after a pool, team or level was switched off and on. The portal's form does not check `waitingPerTeam` yet: a request over it is refused after it is created. The value is read live like `reservationsPerNamespace`, for example `oc patch configmap opengpuaas-policy-params -n opengpuaas --type merge -p '{"data":{"waitingPerTeam":"20"}}'`.

**Strict first come, first served (whole-card pools).** By default the oldest request of a whole-card pool's waiting list that fits goes first, so 1-card requests can keep passing an older 4-card one, which may wait for a long time. Admin > Pools offers, on a whole-card pool only, the box **Strict first come, first served** (`GPUPool.spec.strictOrder`, default off): the oldest request goes first and younger ones wait even when they fit, with the message "Pool X serves its waiting list in strict order: an older request for N whole cards goes first". A request larger than the usable cards of any one node (published, healthy, not in maintenance, on a node whose Ready condition is True) never holds the others back, and a request that had its turn a minute ago and did not take it stops holding them. Switching it on goes through a confirmation; switch it off to undo (it applies at the next look of each request, within 30 s). Switching the pool to Sliced switches it off. If the small requests stay stuck behind a head anyway, switch strict off or delete the head. The cost is idle cards: with two nodes of 4 cards, 2 cards free on one node and 1 on the other, and a 4-card request at the head, three 1-card requests behind it wait; if the 2 held cards take 6 hours to free, 3 cards x 6 h = 18 card-hours of the pool's 48 (37.5 %) stay idle and the three small requests wait 6 hours instead of none. Rule of thumb: free cards while the head waits, times the wait. Turn it on only for pools whose large jobs must not starve. One team's large request then holds the free cards of every team; an administrator can delete it or switch the option off. Waiting is never billed.

## Limits that protect the platform

Version 0.2.0 fixes the findings of a security scan (see [architecture.md](../architecture.md), section 9, "Security scan of 4 December 2026"). This is what an administrator sees of those fixes.

- **Reservations a namespace may hold.** `reservationsPerNamespace` and `refusedReservationTTL`, and the reservation quota `opengpuaas-reservations` they set, above.
- **How long a stopped pod keeps the GPU.** At most the stop grace period, `stopGracePeriod` (default `10m`): see "Deletion after expiry". Only the controller's own allocation pod, which carries the label `opengpuaas.io/role=allocation`, is left out of the stop; a pod that only names the reservation as its owner is stopped like any other.
- **Sizes are quantities.** `spec.memory` of a reservation must be a Kubernetes quantity of at most 64 characters, such as `40Gi`: the CRD and `gpureservation-policy` refuse anything else ("spec.memory is not a quantity, for example 40Gi"). The quotas, lifetime limits and caps of `GPUPool` and `GPUTeam` take the same rule. A reservation stored with a bad value before the upgrade stops every list of reservations: find it with `oc get gpureservations.opengpuaas.io -A -o custom-columns=NS:.metadata.namespace,NAME:.metadata.name,MEMORY:.spec.memory` and delete it with `oc delete` as a cluster administrator.
- **The allocation pod's name is reserved.** A pod named `gpur-*-alloc` must carry the label `opengpuaas.io/role=allocation`, which only the controller may set; nobody else can create a pod with that name, so nobody can make a pod that cannot be evicted. A pod so named from before the upgrade keeps the old protection until deleted; the install guide's "Upgrade" lists them.
- **Claims that ask for no device.** The claim policies let a ResourceClaim or ResourceClaimTemplate that requests no device through: it names no GPU pool. Before, they refused it with an evaluation error, in every namespace.
- **The portal's rate limits**, counted by each replica on its own: 10 writes a minute per person; before the fresh token check of a write, 60 a minute per person and 300 a minute in all for tokens the portal has not seen yet; 60 billing pages and files a minute per person. Past a limit the portal answers 429.
- **The portal's input bounds.** A form or query value longer than 1 KiB is refused with 400, a multipart write with 415, and a path longer than 2 KiB matches no page. The size of the Reserve a GPU form is matched against the sizes the pool offers before it is parsed.
- **Sign-out.** A signed-out token stays refused until five minutes past its expiry. A person may hold 256 such sign-outs at once, and a replica 100,000 in all. Past either, the sign-out is refused with 503 and the page says the person is still signed in; at the second, every sign-out is refused until entries expire. The portal logs and counts each refusal.
- **The billing report** computes a month's figures once while its records are cached, and says when it computed them.
