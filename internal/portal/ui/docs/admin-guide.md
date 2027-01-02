# Administrator guide

This guide is for the administrators of OpenGPUaaS: the people who decide who gets which GPUs. It is written for someone who has never seen the product. The first part explains how the platform works; the second gives each task as steps, with the page of the portal to open. The reference sections after them hold the details. The portal shows this same text on its **Administrator guide** page, linked from the Help page. For installation see [install.md](install.md); for the design see [architecture.md](architecture.md); what users read is [the user guide](user-guide.md).

## How the platform works

### Pools, cards and slices

- A **card** is one GPU in a node of the cluster.
- A **pool** groups every card of one model, whatever node it is on. Users choose a pool, never a node or a card.
- A **slice** is a part of a card with its own memory, cut by the card's MIG feature (for example 10 GB or 20 GB). Users reserve a slice of a size the pool offers, or, in a pool of cards without MIG, one or more whole cards on one node.
- The sizes come only from what the GPU driver publishes for the cards. The platform never computes a size or a fit from free memory.

### Static MIG and Dynamic MIG

- **Static MIG** is the default. Each card is cut into a fixed layout of slices outside the product (the administrator's MIG tooling, then a restart of the driver's plugin). A pool offers exactly the sizes that are cut. A slice is free when no reservation holds it. When no slice of the size asked for is free, the user reads "Pool X is full, contact the administrator." with the place on the waiting list
- **Dynamic MIG**, where the driver cuts slices on demand, is a Technology Preview, not for production.
- One mode applies to the whole cluster. A cluster administrator switches it from the **Settings** page and changes the driver to match; see [Change the MIG mode](#change-the-mig-mode).
- The Pools page shows each pool's detected mode and each card's fixed layout, slice by slice. When the cards publish another mode than the one set, the pool shows a mode mismatch and new reservations there wait; nothing running is touched.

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


### Billing and reservation durations

A fresh 0.3 installation defaults to billing pause on and duration from the first GPU hold (`Reserved`). A cluster administrator can choose other settings with `spec.billing.pauseWhileCardUnhealthy: false` or `spec.reservations.durationFrom: Creation`. For a manifest installation, the equivalent policy parameters are `billingPauseWhileCardUnhealthy: "false"` and `reservationDurationFrom: Creation`. If a policy parameter map omits these keys, the fallback is billing pause off and duration from creation.

For a Timed request that has never held a GPU, the deadline while waiting is creation time plus duration. Under Reserved, the first hold starts the duration and level maximum, subject to maintenance limits. A reservation that already held a GPU keeps its end date when the setting changes. Settings shows the parameter values and commands when available; invalid values are flagged and the displayed fallback may differ from the controller's last valid value.

With the billing pause on, a card that becomes unhealthy during a reservation is not billed until it is healthy again. Of a reservation of several whole cards only the unhealthy ones are not billed. Turning the setting off affects reservations whose billing has not paused yet. Turning it on during a fault pauses the card from its fault, or from a later billing split. [Billing while a card is unhealthy](#billing-while-a-card-is-unhealthy) has the details and the exceptions.

### Idle reservations

- A reservation whose GPU shows no activity for the idle threshold (4 hours by default) is flagged **Idle**, for its team and for the administrators, with one Warning event `GPUIdle` per idle period.
- An idle reservation is never released for it, and no setting turns that on. It keeps its normal end date. To free its GPU earlier, ask its team, or delete the reservation.
- The settings `spec.idle.release` and `spec.idle.releaseDelay` (`idleRelease` and `idleReleaseDelay` in the policy parameters) have no effect.
- While the activity cannot be measured, nothing is flagged.

**Without DCGM.** The activity comes from the NVIDIA DCGM exporter. Where it is not running (for example a card in static MIG, where the exporter finds no whole GPU to claim), pools, reservations, quotas, teams, placement, expiry, billing of reserved time and the Administration pages work as usual. What depends on the activity source is everything that measures use:

- the usage figures of a reservation (peak and average use, peak memory, last activity) and the size hint;
- the Idle condition and the Idle chip;
- the usage histories of reservations and cards, and the idle part of the capacity chart of each pool (Observe, Over time) and its idle share.

Without a source none of these is shown. If the source runs but stops answering, the usage is shown as **Unknown** (Idle condition Unknown, reason SourceUnavailable). In the charts of a pool, the memory held meanwhile is **no data**: it has its own band, "Held, no data", and there is no idle share when over half of what was held has none. An empty chart, "no data" or "–" never means that nothing was idle. **0 % is a measurement**: in the hours counted, no memory was found idle, which takes the idle threshold without activity. Hours recorded by an older version do not say what was measured, and the page says so.

**DCGM on MIG cards.** The platform reads the series of dcgm-exporter 4.9 (GPU Operator 26.7.3: `DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO`, `DCGM_FI_DEV_FB_USED_BYTES`) and those of older exporters. NVIDIA's DRA driver does not say which GPU instance a MIG slice is, so the platform finds it by the slice's profile: a reservation on a slice whose profile is the only one of its kind on its card (on an all-balanced A100: the `3g.40gb` and the `2g.20gb`) is measured; one on a slice whose profile repeats on the card (the two `1g.10gb`) shows usage **Unknown** and is never flagged idle. Prefer layouts with each profile once per card where the idle flag matters. The controller logs once, at info, every reservation whose usage turns unknown and why, and `opengpuaas_activity_devices_unmatched` counts their devices ([known-issues.md](known-issues.md#the-exporters-49-series-and-mig-slices-without-a-gpu-instance-id)).

### What is billed, and to whom

- What is **reserved** is billed, not what is used: GB-hours for slices (a GB held for an hour), and also card-hours for reservations in a whole-card pool (a slice the size of a card counts in GB-hours only). A card is normally not billed while it is unhealthy (see [Billing while a card is unhealthy](#billing-while-a-card-is-unhealthy)).
- The hours are priced with the pool's price weight in force at the time: in the currency of that price, or in cost units, which are not money, when it has none. A service level can have [its own price](#give-a-service-level-its-own-price), and a team [a discount](#give-a-team-a-discount).
- The bill goes to the namespace's team, and to its organisation when the organisation label is set. The GPU activity is shown beside it and never billed.

### What the platform never does

- It changes no node by itself. Two things that an administrator starts do change one: the switch **Managed by OpenGPUaaS** writes a label on the node, with the rights of who presses it; and with the setting `spec.unmanagedNodes.switchGPUStack` on (it is off by default) the controller turns MIG off on a node that was taken out, and back on when it returns, which can reboot the node. See [Nodes outside OpenGPUaaS](#nodes-outside-opengpuaas). It cuts no card of a pool in this release: that slice layout is changed outside the product.
- It never stops a running reservation because a rule changed. A lowered quota, level or maximum, a team switched off or a namespace that lost its team applies to new requests and extensions; what runs keeps running to its end date. The one exception is your own confirmed **Reclaim now** (below), never a rule.
- It never deploys the users' workloads, and never sets the team or level labels by itself.

## How to work with it

The portal's pages are in the side menu on its left. Administrators also see the menu's **Administration** group, with the pages named below: Home (what needs your action), Reservations, Teams and namespaces, Pools and cards (the cards with their free slices and holders), Observe (the state of the fleet, its cards and its problems), Usage and billing (the report and the charts) and Settings; the old Teams, Namespaces, Overview, Fragmentation and Billing addresses lead to them. This guide is not in the menu: the Help page links it as **Administrator guide**; nor is Approvals, which Home and the bell open. While Lifetime requests wait for a decision, every page shows their number on a bell in the top bar, which leads to Approvals, and Home lists them; at zero, neither shows. The portal is dark by default; **Switch to light theme** in the top bar switches it, for this browser only. The menu stays in place while a long page scrolls. On a screen narrower than 1,200 pixels the menu folds away; the menu button at the top left opens it.

Usage and billing, Reservations, Pools and cards and Approvals, like Free GPUs and My reservations, update by themselves: when a user reserves or releases a slice, a reservation changes or a Lifetime request arrives, the page reloads on its own within about 10 seconds, keeps your scroll position and the row panels you had open, and the bell's count follows. Nothing reloads while a field has the focus, a row menu is open or a form on the page holds unsaved input: a small bar at the top then says **New figures: reload**, and its link reloads when you choose. A tab in the background waits until you come back to it; a page left alone for 30 minutes stops asking until you reload it. Behind this is one small request every 10 seconds per open page, `GET /api/v1/version`, answered from the portal's caches (no call to the API server while they are fresh), so a hundred open pages cost the cluster nothing more than a hundred readers. Without JavaScript the pages stay as they are until reloaded, as before.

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

1. Open **Pools** in the Administration menu. Every pool of the installation is listed. A card model that no pool selects is listed under **Card models without a pool**. A cluster administrator makes its pool: with **Create a pool** where the operator installed the application, else by hand (see "Pools and sizes" below). Where the operator installed the application, this list shows these card models, and the pools that are still being prepared, only to a cluster administrator.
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

### Delete or renew any reservation

1. Open **Reservations** in the Administration menu. Filter by namespace or phase if needed.
2. Open a row's detail panel for its device, pods, usage and dates.
3. Open the row's **Actions** menu. To renew, enter the **New total duration** and press **Renew**. To give the GPU back, choose **Delete...**: a page names the reservation, its namespace, pool and size, lists the pods that use it and says what happens (the GPU is freed, the pods using the claim lose it, this cannot be undone); press **Delete** there, or **Cancel**.
4. A deleted reservation whose pods still run waits until the date shown as "pods stopped on"; then its pods are stopped and the GPU goes back to the pool.

### Put a card in maintenance and warn its teams

1. Open **Pools** in the Administration menu, and go to the pool's **Maintenance** block.
2. Choose the card, or **Every card of node N in this pool**, and the date and time (UTC, to the minute, in the future) from which it is out of service. Press **Put in maintenance**, and again on the page that opens: it names the cards and the date. A card that has a date already moves to the new one. If it is out of service now, it takes reservations again until the new date: the page says so for each such card. The form proposes a time ten minutes ahead. Choose the date one expiry grace (`--expiry-grace`, 72 hours by default) before the work: a reservation that ends at the date may hold the card through its grace.
3. From then on no reservation that would still run at the date lands on the card; reservations that end before it still may. Renewals of reservations on the card end at the date at the latest, and a Lifetime on it is not activated. Nothing running is stopped.
4. The block lists the reservations on the card, their team and end date, marked "ends after maintenance starts" when they run past it. Press **Copy** under **Teams to warn** and send that text to the teams: the platform sends no mail. With a maintenance webhook set (below) the same warning also goes to your chat or ticket system. The teams also see the chip "Maintenance <date>" (then "In maintenance") on My reservations.
5. When the work is done, press **Clear** on the card's row and confirm on the page that opens. Waiting requests are placed again; renewals are no longer bounded by the date.

### Maintenance warnings by webhook

Off by default. When set, the leader controller posts one JSON to an https address you choose each time a card's maintenance is scheduled (an entry added, or its date moved), starts (its date passes) or is cleared (the entry removed). A card that leaves the inventory (its node drained for the work, the driver republishing) sends nothing. The Pools page stays the source of truth: each change is announced at most once, and a warning still waiting is lost if the controller restarts before sending it. Two repeats carry the same `id`: a try that gets no 2xx answer is posted again (below), and a card out of the inventory when the controller restarts is scheduled again when it comes back.

1. Create a Secret in the application namespace with the key `url` (`https` only, no user name or fragment) and, as you need, `hmac_key` (at least 32 bytes, used as written, a trailing newline included: the body is signed), `bearer_token` (sent as `Authorization: Bearer`) and `ca.crt` (PEM: the CA of the receiver, which then replaces the system roots). Example: `oc -n opengpuaas create secret generic opengpuaas-maintenance-webhook --from-file=url=url.txt --from-file=hmac_key=key.bin`.
2. Name it in `OpenGPUaaS.spec.maintenanceWebhook.secret` (operator), or include `deploy/components/maintenance-webhook` in your overlay (it mounts `opengpuaas-maintenance-webhook`; patch the name for another). The Secret is mounted read-only into the controller and read at each send: a rotation needs no restart, and the controller gets no right on Secrets. While the Secret is missing or invalid nothing is sent and `opengpuaas_maintenance_webhook_configured` is 0.
3. If your site restricts egress, allow the controller pods to reach the receiver's address and port.

The body (`Content-Type: application/json`, version `v1`): `id`, `event` (`scheduled`, `started` or `cleared`), `pool`, `card`, `node`, `from` (RFC 3339 UTC), `reservations` (the count still running past the date), `teams` (at most 16 names) and `text`, one sentence a chat incoming webhook shows as is. No namespace, reservation name, user, price or usage leaves the cluster; the node name does. The header `X-OpenGPUaaS-Delivery` repeats `id`, which is the same for the same change: keep ids 15 minutes and drop a repeat (a retry or a re-send of the same change). With `hmac_key`, check `X-OpenGPUaaS-Signature: t=<unix seconds>,v1=<hex>`: recompute HMAC-SHA256 with the key over `t`, a dot and the raw body, compare in constant time, and refuse a `t` more than 5 minutes away.

Delivery: a 2xx is sent. 408, 429, 5xx or no answer is tried again after 10 s, 30 s and 90 s (each try at most 10 s); any other answer, a redirect included, fails at once. After the last try the GPUPool gets a Warning event `MaintenanceWebhookFailed` (without the address). Targets on loopback, link-local (169.254.0.0/16 with cloud metadata, fe80::/10), 0.0.0.0/8, broadcast or multicast addresses and the metadata addresses `fd00:ec2::254`, `100.100.100.200` and `168.63.129.16` are refused whatever DNS returns, also when written inside a NAT64 (`64:ff9b::/96`), 6to4 or IPv4-compatible IPv6 address; private ranges and cluster Services are allowed. No proxy is used. Logs give only the scheme and host of the address, and for a try with no answer the network error, which can name the address dialed: never the path or query, where many receivers carry a secret. Watch `opengpuaas_maintenance_webhook_deliveries_total{event,result}` (`sent`, `failed`, `dropped` when 256 warnings already wait, `refused` for a configuration or address refused) and `opengpuaas_maintenance_webhook_queue_length`.

Who can change it: whoever may write Secrets in the application namespace (cluster administrators, and holders of a cluster-wide `edit` or `admin` binding) can change the address and read the keys; only cluster administrators and the operator may change `spec.maintenanceWebhook` (a portal token may not). A portal administrator can trigger warnings by setting maintenance, but cannot read or change the address.

### Nodes outside OpenGPUaaS

Every GPU node is in OpenGPUaaS until you take it out. A node outside is in no pool and gets no new reservation: you keep it for other applications. The portal changes the node with your own cluster rights: you need the right to change nodes, which a cluster administrator has.

To take a node out:

1. Open **Pools and cards** in the Administration menu and go to **Nodes**. Each GPU node has the switch **Managed by OpenGPUaaS**. Note the pools that the line of the node names, each with its own name: in the table **Pools** of the same page, open **Raw names** and take the word beside DeviceClass. You need them for the check below: the readable name of a pool can change when the node leaves.
2. Press the switch. Nothing changes yet: the page that opens names the reservations still on the node, when each ends, and what happens to the GPU setup of the node.
3. Reservations on the node run to their end. Their users can still renew them, which keeps the node longer. One without an end date holds the node until it is deleted: use **Delete now** beside it.
4. Press **Take out of OpenGPUaaS**. The node says "Leaving OpenGPUaaS" with the number of reservations left, then "Not managed". **"Not managed" alone does not prove that the node is free**: see the check below.

What you can do with the node then depends on the setting `spec.unmanagedNodes.switchGPUStack` of the `OpenGPUaaS`:

- **Off (the default)**: OpenGPUaaS changes nothing on the node. Its GPU setup stays as it is, MIG slices included. A cluster administrator prepares it for the other applications, after the check below.
- **On**: once the last reservation has ended, OpenGPUaaS turns MIG off and offers the whole GPUs of the node. On some clouds this needs one reboot of the node. Wait until the node says, for example, "Not managed - 4 whole GPUs for other applications". Before you turn the setting on, prepare the cluster as the [install guide](install.md) says under "Nodes outside OpenGPUaaS: the GPU stack switch". **Turning it on also changes the nodes that are already outside. The reboot stops every pod on the node, also those without a GPU.**

**Before you change anything on the node by hand, check that nobody uses its GPUs.** If the line under the name of the node begins with "GPU setup", OpenGPUaaS has started a change there: change nothing by hand, and follow the steps further below. The page says "Not managed" also when OpenGPUaaS has not looked at the node yet, or cannot, and loading it again does not tell the difference. A cluster administrator checks all three:

1. **At least one pool says `Unmanaged` for the node, each pool that you noted says it, and no pool says anything else for it.** If you noted none, because the node was outside already or was taken out by its label, the first and the last of these still hold. The controller must be running, since it writes this: `oc get deployment opengpuaas-controller -n opengpuaas` (or your own application namespace) shows as many ready as wanted under READY, for example `1/1`.

   ```sh
   oc get gpupools -o jsonpath='{range .items[*]}{.metadata.name} ({.status.readableName}):{range .status.unmanagedNodes[?(@.node=="<node>")]} {.phase} {.reservations}{end}{"\n"}{end}'
   ```

   `Draining` with a number means that somebody still holds a GPU there. Nothing after the name of a pool means that OpenGPUaaS has confirmed nothing for it.
2. **No claim holds a GPU of the node**, also when its reservation is gone:

   ```sh
   oc get resourceclaims -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{range .status.allocation.devices.results[*]} {.driver}={.pool}{end}{"\n"}{end}'
   ```

   After the `=` stands the driver's name for the group of devices: with NVIDIA's driver it is the name of the node. No line may have the name of this node there. If you cannot tell which node a line belongs to, count it as this one. A line with nothing after the name holds no GPU.
3. **No pod has a GPU of the node without a claim**: `oc describe node <node>` must have the part "Allocated resources". There, each line that begins with `nvidia.com/` shows 0, or there is no such line. If the part itself is missing, the check has failed.

If a check fails, gives an error, or does not agree with another, change nothing on the node. Wait some minutes and do all three again; if it stays so, find the reason first.

**When all three pass, look whether the node is still open:** `oc get node <node>` must not say `SchedulingDisabled`. If it does, the node was closed before: stop, and first find out who closed it and why. **If it is open, close it for new pods: `oc adm cordon <node>`. Then do the three checks once more, and start only if they pass again.** Without this a new pod can take a GPU while you work. Do not close the node earlier: pods of reservations that still run could then not start again. When the GPU setup is ready, or when you give up before you changed anything, open the node again with `oc adm uncordon <node>`, but only if all of this is true: it was open before, you closed it yourself in this step, nobody else does maintenance on it, and there is no doubt about the state of its GPUs. Otherwise leave it closed and clear that up first.

A pod gets a whole GPU of the node by asking for `nvidia.com/gpu`. In a namespace with a team it is refused. Any namespace without a team can take these GPUs, with no reservation, limit or end date: limit it yourself, for example with a ResourceQuota on `requests.nvidia.com/gpu`.

While OpenGPUaaS changes the GPU setup, the node shows the step:

- "GPU setup switch **stopped** while ..." gives the reason. Do what it says. After a restart of the controller that can be: bring the node back, then take it out again.
- "GPU setup switch **paused** while ..." means that the setting was turned off meanwhile. Nothing changes on the node until it is on again.
- **If a pod stays `Terminating`, do not force its deletion**: the switch would go on while the GPU may still be in use. There is no proven way on today. The install guide says what to collect before you ask for help, under "A pod that stays `Terminating` during that hold".

To bring a node back:

1. Stop the pods that use the GPUs of the node. While there is one, the portal refuses and lists them. It also refuses when it cannot read the pods with your rights.
2. If somebody changed the GPU setup of the node by hand, put it back first: the device plugin off (label `nvidia.com/gpu.deploy.device-plugin=false`), then the MIG layout of the pool, then the DRA driver on. OpenGPUaaS undoes only its own changes. **With the device plugin still on, one GPU can be given out twice.**
3. Press the switch, read the page, and press **Bring back to OpenGPUaaS**.
4. If OpenGPUaaS had changed the GPU setup, it puts the MIG layout back first, which can need one more reboot. The setting must be on for this: while it is off, the cards do not return to their pools. The node says "Coming back" until it is done.

Without the portal it is a label of the node: see [The same from the portal, the API and Git](#the-same-from-the-portal-the-api-and-git), also for the checks that you then make yourself.

### Observe the fleet and solve its problems

Open **Observe** in the Administration menu. Its pages only read: nothing on them changes a card or a reservation. Choose a node, a model, a pool or a team and press **Filter** to narrow any of them.

- **Overview**: how many slices and whole cards are free, reserved, in use and idle, how many cards are unhealthy, then the cards of each model.
- **Cards**: one row per card, 64 a page: who holds it, its compute, memory, temperature and power with their age, its errors and its health. Press the card's name for its slices, its driver and the recent events of its reservations.
- **Problems**: what is wrong now, the worst first, each with its place, since when, and what to do. A team's filter keeps its reservations, the cards it holds something on and their nodes.
- **Over time**: for each pool, the last 30 UTC days with today: the memory held and found idle, the requests refused and the wait, and the teams that reserved the most GB-hours. Four pools a page. A line above them adds up the demand of all pools in the last 24 hours; over 30 days it is per pool only. The filters choose the pools; the figures are always those of the whole pool, and a team's filter shows that team alone among the consumers. A card's last 24 hours and 14 days are on the card's own page.

To solve a problem:

1. Open **Problems** and start with the first row.
2. Read **What to do**. Before a step that stops work on a card, press the card's name and warn the teams that hold it.
3. Load the page again after the repair. A problem read from the state of the cluster leaves the list when that state is good again. One marked "from an event" leaves it when the cluster drops the event, after some hours.

How to read the figures:

- "no data" is never zero: the reason stands beside it. A card whose last reading is older than about 15 minutes shows only when it was last read. A card that fell off the bus still reports its last error: the page then shows the error alone.
- "last error: 79" is the code of the last Xid error the card reported, not a number of errors. The code can stay after the repair, until the card is reset or the node restarts.
- Uncorrected memory errors need the counter `DCGM_FI_DEV_ECC_DBE_AGG_TOTAL` in the metrics of the DCGM exporter. Without it the card's own page says "not collected", and the Cards page leaves them out.
- A cluster with more than 512 cards: only the first 512 get new figures, errors and charts, in the order of the pool list and, in a pool, of the cards' identity. The others show "past the 512 cards that have a usage history", and a line above says how many they are. When cards before them come or go, the choice can move by as many cards. A card that loses its place keeps its history for about 24 hours, and **Problems** still shows the errors read before.
- Nodes outside OpenGPUaaS have their own table. They are not in the figures, unless their line says so.
- Over time, "Found idle" is memory whose reservation showed no GPU activity for the whole idle threshold. The real idle share can be higher, and "Held, not found idle" is no proof of use. 0 % is a measurement; "no data", "–" or a gap in a chart is not.
- "Idle share (estimate)" is a range: the low end was found idle, the rest had no data. There is no share when over half of the memory held had no data. "At least" and "at most" mean that older hours do not say what was measured.
- Use by the hour, over 14 days and sometimes in the last 24 hours, is a mean: it can hide a few minutes of work, and the page says so.
- A line above the table names what could not be read. The list is then not complete.

**Download CSV** above a table gives its rows with the same filters: the cards of the page shown, and at most 2,000 problems. **Over time** has three files for the pools of the page shown: the capacity by the hour, the idle share and demand by the day, and the top consumers; a card's page has its use over the window chosen. An empty cell is no data, never 0, and the last column says why. The last lines of the file say what is missing from it. The portal's log keeps who downloaded which table, with the filters.
### Reclaim a reservation now

Use it when a GPU must come back at once, for example from a namespace that lost its GPU access. It is the only way an administrator stops running pods.

1. Open **Reservations** in the Administration menu, and the row's **Actions** menu. **Reclaim now...** is offered on every reservation that pods use, also one already deleted and waiting for its "pods stopped on" date; with no pod, Delete gives the GPU back at once.
2. The page lists the pods and warns that they are stopped now. Write a reason (one line, at most 200 characters): the namespace's users read it. Press **Reclaim now**.
3. The portal checks that you may patch and delete that reservation, marks it with the annotation `opengpuaas.io/reclaim`, deletes it, and records the event `AdminReclaimed` with your name and the reason. If the delete fails, the portal removes the mark again and the page says "Nothing was stopped; the mark was removed; try again."
4. The controller stops the pods that use the reservation's claim at once, each within its own termination grace period but never longer than the stop grace period (`stopGracePeriod`, 10 minutes by default; see "Deletion after expiry") (condition `Reclaimed`, event `Reclaimed`, then `PodStopped` for each pod, and `ForcedStop` for a pod whose own grace period was longer), deletes the claim, and gives the GPU back. Pods that do not use the claim are not touched. Until it is gone the users see the reservation as **Releasing** with "Reclaimed now: <reason>". Its billing record ends with the reason `Reclaimed`, at the time the pods are gone. A reservation whose pods are already gone when the controller acts ends `Deleted`, as any delete.
5. Without the portal: `oc annotate gpureservation <name> -n <namespace> opengpuaas.io/reclaim='{"at":"<now, RFC 3339>","reason":"<reason>"}'`, then `oc delete gpureservation <name> -n <namespace>` within 10 minutes. The mark counts only when its `at` is at most 10 minutes before the deletion (or after it, for a reservation already deleted): a mark left on a reservation does not stop the pods of a later deletion. A value that does not parse, a stale one, or one whose `at` is more than 2 minutes in the future, is ignored (the controller logs it) and the usual stop date applies; the controller checks again while the reservation waits for its stop date, so a mark dated ahead counts once its `at` is within 2 minutes of now. Only a cluster administrator may set this annotation with `oc` (`gpureservation-policy` refuses it from anyone else but the portal), and only a cluster administrator or the portal may remove it. Re-applying a reservation manifest exported with `oc get -o yaml` that carries `metadata.finalizers` is refused for anyone without `update` on `gpureservations/finalizers`: strip `metadata.finalizers` first.

### Change the idle threshold

1. Open **Settings** in the Administration menu, card **Idle reservations**. It shows the idle threshold.
2. The portal never changes it. Copy the command shown under the value and have a cluster administrator run it.
3. The controller reads the new value at once.

### Change the MIG mode

One MIG mode applies to the whole cluster: **Static** (the default) or **Dynamic**. A switch has two halves: the setting, which you change in the portal, and the NVIDIA driver's own `DynamicMIG` gate, which a cluster administrator changes outside OpenGPUaaS. Until both agree, a pool whose driver publishes the other mode takes no new reservation. Nothing running is stopped.

1. **Before.** Only a cluster administrator who may patch the `OpenGPUaaS` changes the mode in the portal: the portal checks, fresh, that you may patch the `OpenGPUaaS` named `cluster` and escalate ClusterRoles, and writes with your own token. Other administrators see the **MIG mode** card read-only, with the command a cluster administrator runs. On an install without the operator (Kustomize), set `migMode` (and `migTechnologyPreviewAcknowledged`) in the policy parameters of your overlay and apply it instead of step 3. Choose a quiet time: from step 3 to step 5, new reservations on the pools whose driver publishes the other mode wait; reservations already running keep their slices.
2. **Check the version (Dynamic only).** "Dynamic MIG: Technology Preview, not for production; needs OpenShift 5.0 or Kubernetes 1.36 or later and the driver's alpha DynamicMIG gate". The portal reads the cluster's Kubernetes version (`/version`) and refuses Dynamic below Kubernetes 1.36, or when the version cannot be read. OpenShift 5.0 ships Kubernetes 1.36 and OpenShift 4.22 ships Kubernetes 1.35, so this gives the preflight's answer (check 18). `oc version` shows both.
3. **Set the mode in the portal.** Open **Settings** in the Administration menu, card **MIG mode**, and press **Switch to Dynamic…** (or **Switch to Static…**), shown with your own rights, when they allow it (patch on the OpenGPUaaS object; otherwise the card gives the command for a cluster administrator). The confirmation page shows the mode set now, what each pool's driver publishes, the active and waiting reservations of each pool, and how many pools will take no new reservations. For Dynamic, tick **I understand Dynamic MIG is a Technology Preview, not for production**. Going back to Static clears the Technology Preview acknowledgment. Press **Switch to Dynamic** (or **Switch to Static**); **Keep Static** (or **Keep Dynamic**) changes nothing.
   - The portal writes only `spec.mig.mode` and `spec.mig.technologyPreviewAcknowledged` of the `OpenGPUaaS`, and in the same write a trail entry (annotation `opengpuaas.io/trail`: who, when, from, to). It also records the event `AdminMIGModeChanged` and the log line `admin write`.
   - The operator applies the new mode within seconds. Until it does, the card's headline reads "MIG mode: Static in force (detected: Static); set on the install object (what the operator reads): Dynamic, not applied yet", and its button already follows the install object. If that line stays, the operator is stopped or reports the spec untrusted: read its conditions (`oc get opengpuaas cluster`).
   - Then each pool whose driver publishes the other mode shows **Mode mismatch** (condition `MIGModeMismatch`), and the card warns "Set and detected differ: …" with the pools that take no new reservation.
   - The portal refuses the switch while the operator reports the spec untrusted (a cluster administrator reviews it with `oc` first, see the install guide, "Check an existing `OpenGPUaaS`"), and answers "Changed since you looked" when the `OpenGPUaaS` changed after the confirmation page was drawn.
4. **Change the driver, outside OpenGPUaaS.** A cluster administrator sets the NVIDIA DRA driver's `DynamicMIG` feature gate (on for Dynamic, off for Static) in the driver's own installation (its Helm values, or the GPU Operator's ClusterPolicy, as the driver documents), then restarts the driver's GPU kubelet plugin. With the gate on, the driver deletes the static partitions it did not create. Going back to Static, cut the layout again (install guide, "Cut a static MIG layout") and restart the plugin.
5. **Check.** Every pool shows the new mode (or `None`, a pool of cards without MIG) and `MISMATCH` `False`:

   ```sh
   oc get gpupools -o custom-columns='POOL:.metadata.name,MODE:.status.migMode,MISMATCH:.status.conditions[?(@.type=="MIGModeMismatch")].status'
   ```

   The **MIG mode** card shows no warning, and its list "Switches, newest first" names the last ten switches, who made each and when; the History on Reservations lists them too, as "Install".
6. **Undo.** The same steps the other way. Going back to Static clears the Technology Preview acknowledgment.

### Plan a slice layout for a node (Technology Preview)

Technology Preview, not for production. It only estimates: nothing is cut, no label is written, no node restarts. This version cannot apply a layout. There is no portal page for it; a cluster administrator uses `oc`.

It needs the activity source `prometheus` (`--activity-source=prometheus`), which reads the numbers of the cards from the GPU exporter. The node must be managed by OpenGPUaaS.

1. Ask for the cards of the node. The name is the name of the node:

   ```sh
   oc apply -f - <<'EOF'
   apiVersion: opengpuaas.io/v1alpha1
   kind: GPUNodeLayout
   metadata:
     name: <node>
   EOF
   oc get gpunodelayout <node> -o yaml
   ```

   `status.cards` lists each card with its number, UUID, slices, and the reservations and claims that hold it. The controller reads them again every minute.

2. Add the cards you want to change to `spec.cards` (`oc edit gpunodelayout <node>`). A card you leave out does not change. The node must carry the label `nvidia.com/gpu.count`, which GPU Feature Discovery sets:

   ```yaml
   spec:
     cards:
     - index: 0
       uuid: <the UUID from status.cards>
       mode: Mig            # or Whole, then without profiles
       profiles:
         1g.10gb: 2
         3g.40gb: 1
   ```

3. Read the status again, once `status.observedGeneration` equals `metadata.generation`:
   - `phase: Ready`: `changed` lists the cards that would change, `modeChanges` those where MIG goes on or off, `plan` the whole layout after it.
   - `phase: Refused`: `reason` says why. When something holds a card that must change, `blocked` lists it.

   A plan is also refused while MIG Manager is applying another layout or has failed, and while a node that came back to OpenGPUaaS is still being switched.

`Ready` does not say that the card accepts this mix of slices: sizes and combinations are not checked. Compare them with NVIDIA's list for your card.

Delete the request when you are done: `oc delete gpunodelayout <node>`. The cards stay as they are.

### Read the usage and the billing report, and export it

1. Open **Reservations** in the Administration menu. The usage of each reservation (active, or idle since when) and its peak over the reserved size are in its row and its detail panel. The page queries no monitoring system: the figures are those the platform publishes on each reservation, at most every 5 minutes.
2. Open **Usage and billing** in the Administration menu (the **Billing** above it is your own teams' report); the report is at the top of the page. Choose the month and how to group (team, namespace, pool, card model or kind; organisation too when an organisation key is set), then press **Show report**.
3. Press **Export CSV** or **Export JSON** for every billable interval of the month, for a billing system. Each interval names the node of its GPU (column `node`, last). The node of a reservation is also in `oc get gpureservation -A` (column Node), and on the Free GPUs and Pools pages each card reads "Card 1 on node" and the node, for administrators only. A month still running shows "As of" and its figures grow; a closed month no longer changes. For a reservation of several whole cards the columns for cards and memory show what was billed in that interval: 7 of 8 cards while one is not billed (see [Billing while a card is unhealthy](#billing-while-a-card-is-unhealthy)).
4. Hours without a price weight are shown as unpriced, never as zero: set a price weight on the **Pools** page so that later hours are priced.

### Set the currency of the prices

Prices are in **cost units**, which are not money, until the installation has a currency. A price keeps for good the currency that is set when the product first sees it, also a price dated ahead. So the order matters, above all when a Git tool applies everything at once:

1. Set the currency, three capital letters, in the `OpenGPUaaS` object: `oc patch opengpuaas cluster --type merge -p '{"spec":{"billing":{"currency":"EUR"}}}'`.
2. Wait until the change has arrived: `oc get configmap opengpuaas-policy-params -n <application namespace> -o jsonpath='{.data.billingCurrency}'` shows it, and the `OpenGPUaaS` object is Ready.
3. Only then add the prices, in a second change. Check the currency of each: `oc get gpupool <pool> -o jsonpath='{range .status.appliedPricing[*]}{.from} {.costPerGBHour} {.costPerCardHour} {.currency}{"\n"}{end}'`. No currency means cost units.

To correct a price with the wrong currency:

- **Its date is still to come**: remove it, wait until the command above no longer shows it, and add it again. Setting the currency again, or writing the same price again, changes nothing.
- **It is in force**: add a new price from now on. The hours before keep the wrong currency in the product; correct them in your own billing system, from the export.

While the currency cannot be read, or is not valid, a price that you add or edit has no currency yet: the pool has the condition `PricingApplied` False with reason `CurrencyUnread`. If its date comes meanwhile, an hour costs the lower of the price before and the new one, both in the currency of the price before, so nobody pays more than with a valid currency. Hours without a price before stay without one. Once the currency is valid the new price counts in full, from then on, in that currency; the hours before keep what they cost. A change from a currency of small units to one of large units, for example from JPY to EUR, makes those hours very cheap: set the currency first, then the prices.

### Give a service level its own price

A price of a pool can have a **factor** for a service level. An hour of a namespace of that level costs the price times the factor: 0.5 is half the price, 2 is double, 0 is free. A level without a factor pays the price as it is.

No page sets a factor. A price that you add on **Pools and cards** has none: from its date every level pays the same.

1. Run `oc edit gpupool <pool>`. This takes the right to write `gpupools` (see [The same from the portal, the API and Git](#the-same-from-the-portal-the-api-and-git), note 1).
2. In `spec.pricing`, add an entry with its date `from`, its costs (`costPerGBHour`, `costPerCardHour`), and `levelFactors`: at most 8 levels, each with its `level` and its `factor`, from 0 to 999.999999. `from` is a full time such as `"2027-02-01T00:00:00Z"`. Costs and factors stand in quotes too.
3. Check what counts, and from when (`effectiveFrom`): `oc get gpupool <pool> -o jsonpath='{range .status.appliedPricing[*]}{.effectiveFrom} GB={.costPerGBHour} card={.costPerCardHour} currency={.currency} {.levelFactors}{"\n"}{end}'`.
   This is the list by the clock of the controller's node. It is the whole answer only when `oc get gpupool <pool> -o jsonpath='{.status.pricingByServerClock}'` shows nothing. If that shows anything, also `{}`, there is a second list, by the clock of the API server, and an hour costs the lower of the two: see [Rare cases where a price can be wrong or late](#rare-cases-where-a-price-can-be-wrong-or-late). What was charged is in the files of **Usage and billing**.

- The factors belong to their price and start with it. Once the price is in force they stay: an edit is ignored, and the condition `PricingApplied` of the pool is False with reason `AppliedWeightChanged`. Add a new entry with a later date instead.
- A factor for a level that is not configured does nothing. The condition then has the reason `PriceOfUnknownLevel`.
- When the level of a namespace changes during a reservation, the factor of the new level counts from when the controller sees the change.

### Give a team a discount

A discount takes a percentage off every price for one team, from a date on. It comes after the factor: with a price of 2, a factor of 0.5 and 10 % off, an hour costs 0.9.

No page sets or shows a discount. A change saved on the page of the team keeps it.

1. Find the object of the team: `oc get gputeams`. Look for the name of the team in the column **TEAM**, exactly as written, capitals and dots included, and take the word in the column **NAME** of that line. The two can differ, and the name of one team can be the object of another. No line: the team gets its object with the first change saved on its page. More than one line: find out first why there are two; until then the smaller discount counts.
2. Run `oc edit gputeam <object>`, with that NAME. This takes the right to write `gputeams` (note 1, as above). Check that `spec.team` is the team you mean before you change anything.
3. In `spec.discounts`, add an entry with its date `from`, a full time as above, and its `percent`: 0 to 100, at most 2 decimals, in quotes and without the sign %. A team can have 12 entries. When the list is full, take out those that a later one in force has replaced: past hours keep their discount.
4. Check what counts, and from when (`effectiveFrom`): `oc get gputeam <object> -o jsonpath='{.spec.team}{"\n"}{range .status.appliedDiscounts[*]}{.effectiveFrom} {.percent}{"\n"}{end}'`.
   The first line is the name of the team: it must be the one you mean. The list is the one by the clock of the controller's node. It is the whole answer only when `oc get gputeam <object> -o jsonpath='{.status.discountsByServerClock}'` shows nothing. If that shows anything, also `{}`, there is a second list, by the clock of the API server, and at each moment the larger discount of the two counts: a discount that has ended in one list can still count. What was charged is in the files of **Usage and billing**.

- A discount never changes hours that are past: with a date in the past it counts from when the controller first sees it.
- Discounts are not added up: from its date on, an entry replaces the one before.
- Once in force it stays: an edit is ignored, as is the removal of the entry in force, and the condition `DiscountsApplied` of the team is False with reason `AppliedDiscountChanged`. Add an entry with a later date instead. **To end a discount, add an entry of 0.**
- When a namespace moves to another team, its hours have the discount of the new team from when the controller sees the move.
- When the discounts are changed while the clock of the controller's node and that of the API server differ by more than a minute, the team has the larger of the discounts by the two clocks.

**A Git tool that deletes the `GPUTeam` and makes it again interrupts the discount.** From when the controller sees the deletion until it has read the new object, the team pays the price without a discount, also when the date in the file is in the past. The product does not correct these hours later: do it in your own billing system. Let the tool update the object, not replace it.

**Without its `GPUTeam` a team also loses its other settings**, even for the short time until the object is made again: a team that was switched off is on again, and it has the access and limits of the pools instead of its own access, quotas, lifetime limits and namespace caps.

**Before you delete a `GPUTeam`, end its discount** with an entry of 0. Delete the object after that date, while the controller runs. If it is deleted while no controller runs, a date shortly before can be lost: the hours after it are then billed as if it had not come.

Who can see a discount:

- **Users** do not see it as such. Their bill and their files have what an hour costs, all included, and `price_from` says since when. Whoever knows the price of the pool can work the discount out.
- **Administrators** see it in the files of **Usage and billing**: beside the price of the pool, each interval has `level_factor`, `discount_percent` and `discount_from`.
- **Whoever may read the `GPUTeam` objects or the billing records** (`GPUUsageRecord`) with `oc` sees it too. The role `opengpuaas-admin` may. Where OLM installed the product, so may whoever has the role `view`, `edit` or `admin` over the whole cluster, because OLM adds the objects of the product to these roles. With `edit` or `admin` they can also change the discounts, the prices and the factors. One of these roles in the application namespace alone is enough to read the billing records. On OpenShift, `cluster-reader` normally includes the rights of `view`: `oc get clusterrole cluster-reader -o yaml | grep gputeams` shows a line if it does. Give these roles only to people who may know the discounts.

### Billing while a card is unhealthy

With `spec.billing.pauseWhileCardUnhealthy` on (the 0.3 default) a card that turns unhealthy during a reservation is not billed until it is healthy again.

- **Only that card pauses.** When one card of a reservation of 8 whole cards fails, the other 7 are billed. The reservation keeps its 8 cards and its end date, and all 8 still count against the team's quota.
- **A card that was already unhealthy when the reservation got it is billed** until it has recovered once; a later fault then pauses it.
- **`NoExecute`.** Kubernetes evicts the pods, which use all the cards, but the healthy cards are still billed. Tell the team to release the reservation and reserve again.
- **A card that fails again and again.** Each fault and each recovery adds a line to the billing record, which holds 128. After about 63 faults in one reservation the record is full, and nothing of that reservation is billed any more, the healthy cards included. The event `BillingSplitsExhausted` says so. Have the card repaired, and ask the team to reserve again.
- **The setting changed during a fault.** Switched on, it pauses the card from its fault, or from the last change of price, team, organisation or level if that is later. Switched off, a card that is not billed stays so until it is healthy again, and a reservation that paused once still pauses at each later fault.

### A bill with more hours than possible

One wrong clock never makes a bill too high. The controller compares the clock of its node with the API server's each time a reservation starts or stops holding a GPU. When they differ by more than a minute, a start gets the later time and an end the earlier; when a namespace changes its team, organisation or level during a hold, that is the end for the old one and the start for the new one: **hours can then be missing, by the difference, and are never added**. As a second check, the product compares each interval with other times that come from the API server: a reservation held nothing before it was created and had its GPU claim, nor after its bill was closed. The part of a month that is more than 5 minutes outside is **not charged**: its hours and cost are 0 in every figure, chart, metric and file. While a hold goes on, its hours count up to now and nothing is set aside for a price or label change dated too late. A hold that ended is checked at once, also when the reservation already has a GPU again.

A hold is also not charged, with the same warning, when the controller could not know the time as it began or ended: the API server's answer had no date, or was slow while the two clocks differed. The GPUs are given and released as usual; only when the API server does not answer at all does a release wait for it, and it is retried. If every new bill is marked, look for a proxy in front of the API server that removes the `Date` header.

The opposite can happen too: an end, or the pause of the billing for an unhealthy card, dated before its start. Such a hold ends at its start with 0 hours, and its real hours are **missing** from the bill. It has the same warning, with "Hours missing", in every month it can have been held in.

1. The alert `OpenGPUaaSBillingClockWrong` warns when the two clocks differ by more than a minute. Correct the time of the controller's node, or of the API server, at once: while they differ, each hold that starts or ends can lose that difference on its bill, without a warning of its own, also in a month you have already billed. Expiry dates follow the node's clock. Changed prices count at once by either clock, and an hour costs the lower of the prices by the two. It is measured each time a bill is written, so it also clears at the next one.
2. **Usage and billing** shows a warning with each interval set aside, the hours recorded and the most hours possible. The alert `OpenGPUaaSBillNotCharged` fires for a day after each new one; the metric `opengpuaas_billing_not_charged_intervals` counts them. The team sees only how many hours are set aside.
3. In the files, the column `flag` says `impossible_hours`, or `wrong_dates` when hours are missing, and `recorded_hours` and `possible_hours` give both numbers; `hours`, `gb_hours` and `card_hours` are 0, and so is `cost_units` (empty without a price). A team's report has `not_charged_gb_hours` and `not_charged_card_hours`.
4. Bill the right hours in your own billing system: `possible_hours` is the most each interval can be in that month, not the most of the reservation: another hold of it can be missing (look for the Warning `BillingHoldNotRecorded`). **Do not add up the `possible_hours` of several intervals of one reservation**: when a hold was split by a price or a label, the same hours can count in more than one, and the product sets no limit on their sum. One example: a hold of 3 hours, split once, can show 3 possible hours twice. The hours of one hold together are at most the time from its GPU claim to its end; the pods' own logs or your monitoring tell more. The record itself stays as it is, and so does the warning in the report of that month. An interval dated wholly in another month is shown there and in the month it was held in; bill it once, in the second. **Past reservations** marks the reservation "Wrong dates".

The other months and intervals of the reservation are charged as usual. What the check does not see:

- A clock less than a minute wrong: up to a minute too many or too few can be charged on each side of an interval.
- Two clocks wrong at the same time, the node's and that of the API server that answers: hours can then be added, up to the smaller error. OpenShift's own alerts `NodeClockSkewDetected` and `NodeClockNotSynchronising` warn of a node whose clock is wrong, the control plane's included, but not of a wrong time server (and they are silent on a cluster that monitors its clocks with the PTP Operator): correct it at once.
- A node that stands still (a paused or restored virtual machine) at the moment the controller writes a start or an end: up to that time can be missing from the bill, without a warning. Hours are never added.
- Bills restored from a backup: the time they were closed is lost. The page counts them and the column `flag` says `not_checked`; they are charged as recorded. A bill stays set aside only when the finding was kept in the record (`spec.overruns`), which happens at the first write after the wrong end. A warning on the page alone, for a bill closed in its last write, does not survive a restore: export the month before you restore. "Hours missing" does survive, but its possible hours can then be 0, which means not known.
- The metrics use the controller's own clock: while it is ahead they can miss what the page shows.

### Rare cases where a price can be wrong or late

Each held hour is billed at the price in force at that hour, also after an outage. Four rare cases are not covered. An interval that has ended is never changed by the product, so a wrong amount is corrected in your own billing system: the export gives the price of each interval and since when it applied (`cost_per_gb_hour`, `cost_per_card_hour`, `price_from`). Keep the clocks of the cluster's nodes synchronised: that prevents the first.

When the clock of the controller's node and that of the API server differ by more than a minute, one of them is wrong and nobody knows which. Prices that you add, edit or remove then are applied by both, and **an hour costs the lower of the two**, for each reservation, until the prices are the same again. So no hour costs more than with right clocks; some can cost less. The condition `PricingApplied` of the pool says so, and `oc get gpupool <pool> -o jsonpath='{.status.pricingByServerClock}'` shows the second list. 0 is lower than any other amount, in any currency. Two other amounts in two currencies cannot be compared: the older price stays. While the API server does not say its time at all, the second list is the one from before the change.

| What can happen | What you see | What to do |
|---|---|---|
| **Both clocks, of the controller's node and of the API server, are wrong by the same time** when a price is added, edited or removed. Ahead: the price starts only at the later, wrong time, and so do the prices added after it. Behind: a price dated in the past also counts for that long before you added it, and a scheduled price can still be changed for that long after its date. | Ahead: on **Pools and cards** the new price stays "Not yet effective" after its date. Behind: `price_from` in the export is earlier than the time you added the price. No alert: the two clocks agree. | Correct the clocks. Ahead: a cluster administrator runs `oc edit gpupool <pool> --subresource=status` and sets the right `effectiveFrom` of that price under `appliedPricing`, and of each price added before the wrong time. Do not remove the entry: it can get the wrong time again. This does not repair the intervals already written: correct their amounts in your billing system. |
| **The controller restarts while a new price is being written and the answer was lost**: the write may still arrive. A reservation that ends in between can keep the old price for its last hours. | In the export the interval has the old price, although it ended after the new price started. Nothing else shows it. | Correct the amount in your billing system. |
| **A pool has had more than 64 prices**, those removed included. The oldest removed ones are forgotten. | Hours of a forgotten price that are billed late, after an outage, are unpriced or keep the price before it. | Correct the amounts in your billing system. |
| **The answer to the write of a new price was lost, and nothing changes the pool afterwards**, because a DeviceClass is broken. Billing of that pool then waits, so that no wrong amount is written. | The GPUs are given back, but ended reservations of the pool stay **Releasing**, and a namespace being deleted waits for them. `opengpuaas_billing_update_errors_total` grows, and the controller's log says "the prices cannot be read" with the name of the pool and "until the pool changes". A reservation that starts and ends meanwhile gives its GPU back after at most 5 more minutes, with the Warning `BillingHoldNotRecorded`; it is not billed. | Repair the DeviceClass first: the new price starts then at the earliest, and the waiting reservations are billed. If the repair takes long, change the pool, for example `oc annotate gpupool <pool> checked="$(date)" --overwrite`: the waiting reservations are then billed at the prices the pool already shows, not at the new one. |

### Read the charts of the pools

**Observe**, **Over time** shows the last 30 days of each pool; **Usage and billing** has two more charts under its report. The old Overview address leads to **Over time**. The portal draws each chart itself: no JavaScript, no monitoring system. Days and hours are UTC. Each chart has a **Show … as table** with the same figures.

On **Over time**, for each pool:

1. **Capacity** and the **idle share**. A stacked area of the memory held, not found idle; held and idle; held, no data (nobody measured its use); unavailable (the free memory of unhealthy cards and cards in maintenance) and free, hour by hour. "Not found idle" is no proof of use: memory is found idle only after the idle threshold without activity. Beside it, the share of the held memory found idle per day, and a sentence for the last 24 hours. Where a part had no data, a dashed line adds that part, and the sentence gives an estimate with the part that was found idle. "–" is a day without a share, not 0 %. Source: the pool's history. The cards are on the **Pools and cards** page.
2. **Demand**. The requests refused per day, by reason (the two most frequent by name, the others together), and the median wait from request to reserved per day. The tables say how many hours of each day were counted: a 0 speaks of those hours alone, and a day without one reads "not counted". Source: the pool's daily counts. Its last 24 hours are on **Pools**.
3. **Top consumers**. The teams by the GB-hours they reserved in these 30 days, from the billing records. Bills with more hours than possible are not in them, and the page and its file say so with their months: choose that month in **Usage and billing** to see them.

On **Usage and billing**, under the report:

1. **GB-hours this month**, per pool. A bar per team, with a mark at the team's quota times the hours since the month began. The figures are those of the report at the top of the page, from the billing records; at most 12 teams by name, the others together.
2. **Reservations started and ended** per day, from the billing records: a reservation starts when it first holds a GPU and ends when its record is closed. The reservations themselves are on **Reservations**.

A chart with nothing to show says why, for example "No history yet. The first hourly point is expected at" and a time, "No request was refused in the 696 h counted of the last 30 days.", "Billing is off on this cluster: there is no record to chart." or "The history of this pool cannot be read now."

On the **Pools** page each card also has its own charts over the last 24 hours: GPU memory used against the card's memory, GPU use (on a MIG card, its busiest slice), and power draw and temperature where the cluster's monitoring gives them. Hours when the card was unhealthy or in maintenance are shaded, and a maintenance date is marked. A page draws at most 64 cards; the others show no chart. A card with no history yet says when the first reading is expected.

### Demand figures

They answer "do we need more cards, and in which pool".

1. Open **Pools** in the Administration menu. Each pool's card has a line **Demand, last 24 h**: the requests refused, by reason (for example `OverQuota`, `PoolNotOpen`); the requests waiting for a free device now; the most devices held at one time; how long the pool had no free device of any size it offers. Devices of every size count one each, and "full" means no size at all is free: requests for a large size can wait while small slices are free, which the waiting count shows.
2. Read them together. A pool often full with requests waiting needs more cards or shorter reservations. Many `OverQuota` refusals with free devices mean the team quotas are too low, not the cards too few. `PoolNotOpen`, `NoLevel` and `BelowLevel` are access questions.
3. For longer periods and alerts use the metrics (see [Metrics](#metrics)): `opengpuaas_requests_rejected_by_pool_total`, `opengpuaas_requests_waited_total`, `opengpuaas_requests_waiting`, `opengpuaas_pool_devices_in_use_peak` (windows 1h, 24h, 7d), `opengpuaas_pool_full_seconds_total` and the waiting time `opengpuaas_time_to_reserved_seconds`. For example, the hours pool A was full over the last day: `increase(opengpuaas_pool_full_seconds_total{pool="A"}[1d]) / 3600`.
4. The controller keeps these figures in memory: after a restart or a change of leader they start again from nothing (the Pools line and the peaks and full time; the counters restart at zero, which Prometheus handles). For the first day after that, the line reads **Demand, since** and the time they start. The page follows a change of the requests or the devices within about a minute (at most one refresh a minute); the time full is counted in whole minutes, up to the controller's last look at the pool, which comes with every change of the pool and at least every 10 minutes, so on a pool that stays full it grows in steps of up to 10 minutes.

### Read the trail

1. Open **Teams** in the Administration menu, and choose a team. Its **Trail** card lists the administrators' changes to its settings: when, who and what.
2. The **Pools** page shows the same for each pool.
3. The **Reservations** page ends with the **History** of renewals, deletions and other events. Events expire, so the history is best effort; the cluster's audit log is the complete record.

### See the reservations that ended

1. Open **Reservations** in the Administration menu, and follow **Past reservations** under the table (`/admin/past`).
2. Choose the month and, if needed, a namespace, a team or a pool, then press **Filter**. The rows are the reservations with a billing record in that month that have ended, newest end first, at most 200 ("Showing 200 of N": filter to see the others). **From** sorts by start. The team shown, and matched by the team filter, is the one billed when the reservation ended.
3. Each row says how the reservation ended: **Released** (deleted by a user or an administrator), **Expired**, **Idle** (released for inactivity; only in old records), **Reclaimed** ("Reclaim now") or **Deleted** (gone without the controller's release; the end time is an estimate).

The view reads the billing records, so it reaches back exactly as far as the billing retention (13 months unless changed on the `OpenGPUaaS`) and lists only reservations that held a GPU; a reservation refused or never placed leaves no record. The record does not name who requested or deleted a reservation: the History and the portal's log do. For every interval of a month, use the exports of the Administration menu's **Usage and billing**. Users see the rows of their own namespaces under **Past reservations** on My reservations (this month and the last, at most 20 per namespace), under the rule of the billing exports: only a namespace whose reservations they may list and that has a team, and only the reservations billed to that team.

### What each alert means and what to do

- **Mode mismatch** (Pools): the cards of the pool publish another MIG mode than the one set. New reservations in the pool wait. Align the setting with the cards, or the cards with the setting: see [Change the MIG mode](#change-the-mig-mode).
- **Waiting** (Reservations, the user's My reservations; the chip "Waiting" and the place, for example "position 3", best effort): a reservation found no free device of its size and is on the waiting list of its pool and size. The oldest reservation of the list that fits is placed first; nothing is evicted and nothing has a priority. With the 0.3 default (`reservationDurationFrom: Reserved`), the duration of a reservation counts from its first GPU, but a request still waiting expires at its creation plus its duration. With `Creation`, the time it waits counts too. A reservation that held a GPU before keeps the end date it had. The metrics `opengpuaas_waiting_list_length` and `opengpuaas_waiting_list_oldest_seconds` show the lists. A list that does not move needs capacity (see Pool full).
- **Pool full** (users read "Pool X is full, contact the administrator."): no slice of a size is free. See **Pools and cards** (each pool's cards, free slices and holders) for what holds the cards; free or add capacity, or ask users to release what they do not use.
- **Over quota** (Teams): the team holds more than its quota in a pool, usually after the quota was lowered. Nothing running is stopped; new requests and extensions of the team are refused until its use is under the limit. Raise the quota or let reservations end.
- **No level** (Namespaces, and the user's My reservations): the namespace has a team but no configured level, so it gets no GPU. Set its level.
- **Card unhealthy** (Reservations, the user's My reservations; "Unhealthy: <reason>" on the card in Free GPUs and Pools and cards): the driver reports the card faulty (memory errors, off the bus, another fault), or publishes no device of the card at all any more. The card takes no new reservation; the reservations on it keep running (unless the driver's taint has effect `NoExecute`: Kubernetes then evicts their pods), are counted until deleted, and cannot be renewed. The unhealthy card is normally not billed (see [Billing while a card is unhealthy](#billing-while-a-card-is-unhealthy)). Ask the team to reserve again for a healthy card and delete the old reservation; have the card repaired. When the driver reports it healthy again the alert clears by itself (see "Card health" below). A slice that disappears while its card stays published (a re-cut) is not this alert: its reservation says only that the slice is no longer published.
- **Maintenance scheduled / In maintenance** (Reservations, the user's My reservations; "Maintenance from <date>" on the card in Free GPUs and Pools and cards): the reservation holds a card you put in maintenance and runs past the date. It keeps running; ask the team to release it before the date or reserve again on another card (the Pools page's text to copy). "In maintenance" means the date has passed and it still runs: the metric `opengpuaas_reservations_on_maintenance_cards{state="started"}` counts these (not those being deleted). A reservation that ended exactly at the date is Expired and still holds its card during the expiry grace: it shows "In maintenance" and counts as started until it is deleted, which is why the date is best set one grace before the work.
- **Sharing not safe** (Pools): slices of the pool could be shared between teams on a card that is not cut by MIG. Only MIG slices may be shared; fix the cards or the pool, see the install guide's preflight checks.

### Where the settings live and who applies them

- **Pools and teams** (quotas, levels of pools, access, price weights) live in the `GPUPool` and `GPUTeam` objects. Administrators change them from the **Pools** and **Teams** pages; each change is recorded in the trail.
- **Namespace labels** (team, level, organisation) live on the namespaces. Cluster administrators set them, from the **Namespaces** page with their own rights or with `oc`.
- **Cluster settings** (label keys, service levels and their durations, idle threshold, MIG mode) live in the `OpenGPUaaS` object named `cluster`. The **Settings** page shows them and previews a change of label keys; a cluster administrator applies the command it shows. The portal never writes its own configuration, except the MIG mode, which a cluster administrator may also switch from **Settings** with his own rights ([Change the MIG mode](#change-the-mig-mode)).
- **The stop grace period** (`stopGracePeriod`) lives only in the policy parameter ConfigMap; see "Deletion after expiry".

## Reference

The sections below give the details behind the tasks above.
## Pools and sizes

A pool groups cards of one model, on every node or on the nodes you choose. For Kubernetes it is a `DeviceClass` that selects one product name. Cards with the same model but different memory are different pools.

There are two kinds. A **managed pool** has a `GPUPoolClass`: a cluster administrator creates it in the portal or from Git, and the operator makes its `DeviceClass` and its protection. It needs an installation with the operator. A **pool made by hand** has a `DeviceClass` that a cluster administrator applied; both kinds of installation can have one.

- The pools are listed in `--pools` of the controller and of the portal (the same comma-separated DeviceClass names) and in the allowlists of the write-protection policies. The operator writes these lists itself. A `GPUReservation` naming another pool is refused with "pool X is not offered" and the list of pools.
- The controller creates the `GPUPool` object, the settings, of each pool. The portal changes them on the Pools page.
- **Adding a pool, with the operator.** See "Create, change and delete a pool in the portal" below.
- **Adding a pool, with Kustomize.** The Pools page lists, under "Card models without a pool", the card models the driver publishes that no pool selects, with the manifests to apply. A cluster administrator applies the DeviceClass, the `--pools` of the controller and the portal and the allowlists of the write-protection policies together, so that the new pool is protected from its first second (see the install guide).
- **Removing a pool made by hand.** First disable the pool on the **Pools** page: it then takes no new reservation and no renewal. Release its reservations, or let them end. Check that no reservation of the pool and no `ResourceClaim` of its DeviceClass is left in any namespace. Then delete its DeviceClass or, if the GPU driver's installation makes it, switch it off there. Check that `oc get deviceclass <name>` no longer finds it. A class that must stay becomes a protected class in the same change (see "Protected classes"). Only then take the pool out of the lists above. Last, run the preflight. The claims that the controller made for a removed pool stay protected, but the pool is no longer on the pages.
- Every DeviceClass of the GPU driver must be a pool, a protected class (see "Protected classes"), or be disabled in the driver's installation: the write protection covers only the pools and the protected classes. The controller logs a warning at start for a class that selects a pool driver's devices without being either.
- Device attributes: `--product-attribute` (default `productName`, recorded in `status.model`), `--card-attribute` (default `parentUUID`, recorded in `status.card`), and for static MIG `--type-attribute` (default `type`: `gpu` for a whole card, `mig` for a slice) and `--parent-attribute` (default `parentUUID`, the card of a slice). The controller and the portal take the same values.
- **Driver and CUDA versions come from the driver.** Each device's `--driver-version-attribute` (default `driverVersion`) and `--cuda-version-attribute` (default `cudaDriverVersion`), the NVIDIA DRA driver's names, give one value per pool, or "mixed" with the list, in `status.driverVersion` and `status.cudaVersion` of its `GPUPool` and on Free GPUs and Pools; never typed by hand, never used for placement. The controller and the portal take the same values; on an operator install set them in `OpenGPUaaS.spec.attributes.driverVersion` and `.cudaVersion`.
- **Sizes are never configured.** The controller reads each pool's devices from the driver's `ResourceSlice` objects and writes the sizes the pool offers, smallest first, into the status of its `GPUPool`. It refreshes them when the slices change (at most every 2 seconds) and at least every 10 minutes. Admission refuses a size the pool does not offer, naming the sizes and the nearest larger one.

## Create, change and delete a pool in the portal

This needs an installation with the operator. Creating a pool, changing its nodes and deleting it need a cluster administrator: the portal writes with that person's own rights. Every portal administrator can set prices, open and close: the portal writes these settings with its own account. If the page says "Sign out and sign in again to create a pool, change its nodes or delete it", do that once: your session does not carry the right for pools.

### Create a pool

1. On **Pools and cards**, choose **Create a pool** and pick the card model. **Advanced** holds the nodes (every node with the card, or only those you tick) and the technical name. The technical name is fixed. Once the operator has accepted the pool, no other pool can ever have this name, also after the pool is deleted.
2. Press **Check**. The next page says what will happen. It also shows the pool as a file for Git: use the file or the button, not both.
3. Press **Create pool**. The preparation takes about five minutes. New requests and changes in every pool wait a moment meanwhile; what runs is not touched.
4. The pool starts closed: nobody can reserve. The exception is a pool whose name has settings already, from Git or from an earlier try: it can open by itself as soon as it is ready. The page before **Create pool** says so. The page of the pool lists what is missing: a price (0 for free use), a team with access, and the switch. You can stop here and go on another day.

### Set the first price

A pool that never had a price can take its first one **From now**: it starts when you save it, never before, and it stays. Or choose a later day: it then starts at 00:00 UTC of that day, as each later price does. A pool with slices needs a cost per GB-hour; a cost per card-hour alone prices nothing there, and is refused. If the pool is switched on and nothing else is missing, the first price opens it, and the portal does not ask first.

A pool of whole cards takes a cost per card-hour alone, unless slices reserved before still run in it: they would have no price, and an hour without a price is never billed later. Enter a cost per GB-hour too. Whole cards still pay by the card.

### Add a price where service levels pay their own

A price of the pool can give a service level its own price, for example half (`levelFactors`, set with `oc`). A price that you add on the page is the same for every level. If the price before it gives a level its own, the portal asks first: from the new day on that level can pay more. The page names the levels and the price before and after. To keep their prices, add the entry with `oc` and its `levelFactors`.

### Remove a planned price

**Remove** beside a price that has not started asks first. The page says the day, the amount, what an hour costs from that day on without it, and whether the pool closes or stays closed by it. The page also says whether the price can be planned again. A price that has started stays: add a later one instead.

While slices run in the pool, the portal looks at their hours too:

- If a planned price without a cost per GB-hour would go on after the removal, it is refused. Remove that price first, then this one.
- If such a price is in force already, or no price is left, the portal asks, and says from which day the hours of slices have no price. This way a typing error in the price that corrects it can be removed. Plan the right price the same day: hours without a price are never billed later.

### Open a pool

Tick **Pool enabled** on Pools and cards and press **Save**. When the pool was off, the portal asks first. It asks too when the pool is switched on but closed, and access for every team, the level or the mode in the same form takes away a reason why it is closed. The page says what users will see, the teams with access and their limits, the price now and each planned one, whether the pool opens at once, and each day on which a planned price closes it again. If something is missing, it says "The pool stays closed for now" and names it; the pool then opens by itself as soon as nothing is missing any more. The price is the one the bill charges, before a team's discount. While two clocks differ, or the currency of a price is not known yet, the page says so and shows the prices it can be. Press **Open the pool**, or **Cancel**. When a team gets access on its own page, a pool that lacks only that opens too; that page does not say so.

The field for the display name of a pool without one is filled in with the card model in short. Only a save stores it.

### Change the nodes

Use **Change the nodes** on the page of the pool. The page shows the nodes wanted and those in force: until the operator accepts the change, the old nodes stay in force. A reservation on a node that you take out keeps its GPU until it ends. It gets no more time while the node is out of the pool.

### Close or delete a pool

- **Close the pool** stops new reservations and renewals. What runs goes on, and the pool can be opened again.
- **Delete the pool** cannot be undone. While a reservation holds the pool, nothing is deleted: the page names each reservation and what to do. After the deletion was asked, the pool stays until nothing holds it any more. "Remove a pool that has a GPUPoolClass" below says what happens meanwhile.

### What closes a pool without a switch

A managed pool is open only while it has a price in force, is accepted by the operator, and at least one team has access. So another change can close it: a team that loses its access or is switched off, another service level, or another mode (slices or whole cards) without a price for it. The page that asks before such a change says "Pool X closes" with the reason, or "Pool X stays closed" when something else keeps it closed already. What runs goes on.

The page looks at the planned prices too. A pool of whole cards with a cost per card-hour planned for tomorrow, changed to slices today, "closes on" that day: from then on there is no new reservation and no renewal, slices that run go on, and their hours are not billed. To avoid it, remove that price first and plan it again with a cost per GB-hour too (0 for free use).

### Change the mode of a pool

The mode (**Sliced** or **Whole cards**) decides what a new request must ask for. Press **Save**: the portal always asks before it changes the mode, for every pool. What runs keeps its devices. A request that waits for the other kind fails; it is tried again only if you change the mode back.

- A managed pool: the page also says whether the pool opens or closes by it, now and on the day of each planned price (above).
- A pool made by hand does not close. The page says from which day slices have no price: their hours are not billed.
- While slices run and a price, in force or planned, has no cost per GB-hour, the change is refused and the page names that price. Correct it first, so that these slices keep a price.

### Change not confirmed

"Change not confirmed" means that the answer of the cluster was lost, and that the portal could not find the change. It may have been made. Open the page of the pool after a minute and look before you try again.

### The portal and Git on one pool

Change a pool in one place. When both changed it:

| What happened | What you see | What to do |
|---|---|---|
| The file says the same as the portal | Nothing changes | Nothing |
| The file says every node and the portal has a list, or the other way round | The file does not apply: "either allNodes: true, or nodes". The portal's choice stays | Correct the file; force does not help |
| Two different lists, plain apply | The list of the file is back | Correct the file |
| Two different lists, server-side apply | A conflict. The portal's list stays | Correct the file, or use force: the whole list of the file then counts |
| The same nodes in another order, server-side apply | A conflict | Copy **YAML of the pool** from its page: it has the stored order |
| Git deletes what is no longer in its files, and the pool's file is gone | The pool is being deleted, as with **Delete the pool** | Before you take a file out, tell Git to keep the object |

## Remove a pool that has a GPUPoolClass

This section is for a pool that the operator manages, one with a `GPUPoolClass`. For a pool whose `DeviceClass` was made by hand, see "Removing a pool made by hand" above.

1. If Git keeps the pool, take its file out of Git first. Otherwise Git makes the `GPUPoolClass` again, and a pool that was accepted before is then refused, because its name is used up.
2. Delete it: **Delete the pool** on its page in the portal, or `oc delete gpupoolclass <name>`. **This cannot be cancelled.** The technical name of a pool that was accepted can never be used again, not even for the same cards. The name shown to users can be the same. The portal refuses the deletion while a reservation holds the pool. `oc` does not: the deletion is asked at once and waits for the reservations.
3. Wait. The page of the pool, or `oc get gpupoolclass <name> -o yaml` in the condition `Accepted`, says what the pool still has: running reservations, those being released, waiting requests and claims outside a reservation. The object goes by itself once nothing is left, usually within 5 minutes.

What happens meanwhile:

- **Nothing is stopped.** Running work keeps its GPU to the end of its reservation. Nobody can make a new reservation there, a longer one, or one without an end date.
- A reservation **without an end date** (Lifetime) holds the pool until its user or an administrator deletes it. A waiting request does too: it can never get a GPU there.
- A claim outside a reservation holds the pool as well. The preflight lists it (check 20); how to delete it is under "Removing a stuck claim" below.
- Prices, bills, history and the pool's settings (`GPUPool`) stay. Team grants remain recorded but no longer give access to this pool.
- An operator that restarts again and again, always within about 3 minutes, never ends a removal: it counts the time from its start. Look at the operator first when an empty pool stays.

**OpenGPUaaS cannot be uninstalled while such a pool exists.** The condition `Deleting` of the `OpenGPUaaS` says `PoolsExist` and how many are left. Delete the pools first.

**The remaining risk.** Before the last count the operator waits until every control server of the cluster should know that the pool is closed: two minutes, and a little more than one minute for requests already accepted. Kubernetes gives no way to check this. If one of the control servers still follows an old rule after two minutes, or finishes an already accepted request later than the time we wait, a GPU could be used without a reservation, a quota or a bill until an administrator steps in. To check, run the preflight after a removal: check 20 lists such a claim. Then delete the pod that uses it and the claim.

**Rules to keep:**

- `oc replace` with a file that lacks the finalizer `opengpuaas.io/pool` is refused. Use `oc apply` or `oc edit`.
- Never delete the policy `gpupoolclass-write-protection`. It and its binding hold the names of all pools there ever were. If both are deleted and no `GPUPoolClass` is left, nor a `DeviceClass` of such a pool, the list starts empty without a message, and an old name could be used again.
- Once a pool with a `GPUPoolClass` has existed, never put back an operator older than 0.3, also after the last `GPUPoolClass` is gone: the retired names stay protected only by an operator that knows them.
- A name that is wrongly in a list of closed or managed names is taken out by hand, by a cluster administrator, in the variable `closedNames` or `managedNames` of the policy. The operator never takes a name out; it puts one back only when the name belongs there.
- Before the first install, take `metadata.finalizers` out of every `GPUPoolClass` file that comes from a backup or an export. With the finalizer the operator takes the list of used names for lost, and accepts no pool until you confirm a new list.

**A pool says that the list of used names has its name for two pools, or with two card models** (reason `NameUsedBefore`). The list is the annotation `opengpuaas.io/used-pool-names`, on the policy and on its binding. The operator joins the two each time it looks, so an entry that is corrected on one of them only comes back.

1. Read both: `oc get validatingadmissionpolicy,validatingadmissionpolicybinding gpupoolclass-write-protection -o yaml`.
2. Find the wrong entry. The right one has the `metadata.uid` of the `GPUPoolClass` and the card model that its reservations really have (`status.model` of a reservation). Do not change `spec.model` to match the list.
3. Write the whole list without that entry, all other entries unchanged, on both in one command:

   ```bash
   oc annotate --overwrite validatingadmissionpolicy/gpupoolclass-write-protection \
     validatingadmissionpolicybinding/gpupoolclass-write-protection \
     opengpuaas.io/used-pool-names='<the whole corrected list>'
   ```

4. Read both again. When the entry is back, the operator looked in between: repeat step 3.

**The operator is gone and a pool does not go away (break-glass).** A cluster administrator does this, in this order:

1. Make sure that no reservation and no claim of the pool is left: `oc get gpureservations.opengpuaas.io -A` and `oc get resourceclaims -A`.
2. Delete the **binding**, never the policy: `oc delete validatingadmissionpolicybinding gpupoolclass-write-protection`.
3. Take the finalizer `opengpuaas.io/pool` off the `GPUPoolClass`: `oc edit gpupoolclass <name>`.
4. Install the operator again. It puts the binding back and removes what is left of the pool. Until then nothing protects the pool classes.

## The DeviceClass of a pool that has a GPUPoolClass

The operator alone may make or delete the `DeviceClass` of such a pool. The policy `managed-deviceclass-protection` refuses everybody else, cluster administrators and Git tools too. It judges only the names of these pools, past ones included; every other `DeviceClass` is as free as before.

A new pool is ready about five minutes after its `GPUPoolClass` was made. The condition `Accepted` of the class says what it waits for (`oc describe gpupoolclass <name>`). When something must be done by a person, it says so: a claim that already names the pool, or another `DeviceClass` that gives its cards without a reservation. If the `DeviceClass` is changed or deleted all the same, the pool takes no new request until the operator has made it again; what runs goes on.

- **Never put this `DeviceClass` in Git.** Keep the `GPUPoolClass` there, and nothing else is needed. If a Git tool reports "This DeviceClass belongs to a pool that OpenGPUaaS manages", take the file of the `DeviceClass` out of Git.
- To remove the pool, delete its `GPUPoolClass` (see above), never the `DeviceClass`.
- A `DeviceClass` made by hand that has the name of such a pool, now or in the past, can be deleted by whoever may delete a `DeviceClass`: `oc delete deviceclass <name>`.

**To change one by hand all the same (break-glass).** A cluster administrator deletes the **binding**, never the policy, and does the work at once:

```bash
oc delete validatingadmissionpolicybinding managed-deviceclass-protection
```

- This opens the names of **all** these pools together, not of one.
- The operator puts the binding back by itself, maybe before the work is done. Then delete it again.
- For a little more than 3 minutes after the binding is back, the operator makes no `DeviceClass` again.
- **After an uninstall nobody puts it back.** The policy and its binding stay on purpose; to take them away for good, see "Remove the operator" in the installation guide.

**The remaining risk.** Whoever steals the access of the OpenGPUaaS operator can switch off this protection and delete card classes, also those of other products. The same access can already change every protection of OpenGPUaaS. Let only cluster administrators into its namespace. A separate owner for the protections is planned for a later version.

## Protected classes

Some DeviceClasses belong to the driver or its operator and come back when deleted: the GPU Operator's `gpu.nvidia.com`, `mig.nvidia.com` and `vfio.gpu.nvidia.com`. Each selects every device of one type, all card models together, so none can be a pool (a pool selects one product name). List them as **protected**:

- `OpenGPUaaS.spec.protectedDeviceClasses` with the operator; with Kustomize, the parameter ConfigMap's `protectedDeviceClasses` key and the `protectedDeviceClasses` literal of `gpu-claim-write-protection`, `gpu-claim-template-write-protection` and `gpu-extended-resource-protection` (`deploy/overlays/nvidia-example`). The preflight compares the four (check 15).
- No user can claim through a protected class: a claim, a claim template or a pod asking it as an extended resource is refused as for a pool. The controller cannot claim through it either, and no page offers it: the Pools page proposes the per-model class instead. A class cannot be both a pool and protected.
- One exception: a claim or template whose every request asks admin access (`adminAccess: true`), with no device configuration and no constraint, passes for a protected class, so that the GPU Operator's DCGM exporter and validator keep their claims. A pool never has this exception. The GPU Operator re-applies its templates `nvidia-dcgm-exporter-admin` and `nvidia-dra-validator-gpu` (admin access on `gpu.nvidia.com`) at every reconcile: their shape was confirmed on a real cluster, their admission with the class protected is shown by the tests, and the lab re-check with the class protected is pending (real-gpu-test.md, "The GPU Operator's templates after the install").
- **`gpu.nvidia.com` must be protected, never a pool.** As a pool, every re-apply of those templates is refused and the GPU Operator's `GPUCluster` stops reconciling (`ReconcileFailed`). Listing `mig.nvidia.com` as a pool with `gpu.nvidia.com` and `vfio.gpu.nvidia.com` protected works as an interim shape; one pool per card model is the target (below).
- Admin-access claims take no device: the DCGM exporter's claim on every GPU does not make a pool look full.
- **What admin access gives.** Kubernetes allows it only in namespaces labelled `resource.kubernetes.io/admin-access`. There, whoever may create claims, claim templates or pods can claim admin access to every device of a protected class, the GPUs other teams hold included, with no reservation: run work on them, fill their memory so that the holder's job runs out of it, and see the other team's processes, memory and utilisation. Keep the label to the GPU Operator's namespace, and the right to create pods and claims there to cluster administrators. The preflight lists the labelled namespaces (check 21), fails on a project request template that sets the label (check 16), and an identity you acknowledge as a namespace writer (`PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS`) is thereby trusted with admin access too.
- **Pods from old claim templates now wait.** A pod that takes a GPU of a pool or protected class through a ResourceClaimTemplate, without a reservation, no longer starts, also when the template is older than the install or the pool. It stays pending and its events say that GPU claims are managed by the GPU portal controller. Tell its owner to delete it and to ask for a GPU with a reservation. Pods that already run keep their GPU, and every other template works as before.
- What it does not cover: a claim made before the install, or before its class was listed. It holds or gets a GPU without a reservation. The preflight lists every template and claim of a pool or protected class that is not OpenGPUaaS's (check 20): run it again after you add a pool, and delete those no platform component needs. With the operator, the condition `PoolClaimsReserved` of the `OpenGPUaaS` also names such claims for the pools you made by hand (`oc get opengpuaas cluster -o yaml`). While a change of the pools is held or rolls out, the pools still in use count too. It is refreshed about every 10 minutes and changes nothing by itself. While the `OpenGPUaaS` is being removed it is not refreshed: it can still name claims that are gone, and can still be true when the policies are already gone. When it is false and names no claim, the operator cannot tell: it could not read everything (`Unreadable`), does not know all pools (`PoolsUnknown`), or the policies for these pools have not been in force for about three minutes yet (`NotProtectedYet`), as after a change of the pools or a restart of the operator, and for as long as a change of the pools is held (see `PoolsAvailable`). When the operator does not run, the last answer stays and can be older than it says. A claim in this list has no confirmed reservation, which does not prove that it belongs to nobody: when another pod has the name of a reservation's allocation pod, the reservation fails with a name conflict and its own claim is named here. A user can cause that on purpose, with a pod of that name for his own reservation. So look at each claim before you delete it. If its owner is a `GPUReservation` that still exists and the claim is called `gpur-<reservation>` (a long name is shortened), it can be that reservation's own claim and in use, also when it has lost the label `app.kubernetes.io/part-of=opengpuaas` or is being deleted: look at that reservation first. Its condition `Reserved` says whether the pod or the claim is the conflict. Before you delete a claim that is nobody's, stop the pods in its `status.reservedFor`. A class the driver adds in a later version is reported (preflight, the operator's `PoolsAvailable` condition, the controller's start-up warning) but not covered until you list it.
- **After a time without protection.** When `PoolClaimsReserved` is true (`NoOutsideClaimFound`), the last look found no claim without a reservation for the pools you made by hand, by the label, owner, name and pool of each claim. This is no proof. A claim that somebody made with false marks while the policies or their bindings were missing or did not refuse is not found by it, and not by preflight check 20. So after such a time a cluster administrator compares the claims with their reservations. `oc get resourceclaims.resource.k8s.io -A --sort-by=.metadata.creationTimestamp` shows which claims were made in that time; look at all of them when you do not know when it began. An older claim can have been changed in that time. `--show-managed-fields` can show when, but whoever changed the claim can also have changed that: when in doubt, look at all claims of these pools. `oc -n <namespace> get resourceclaim <name> -o yaml` shows one. It may ask only for what its reservation asks: one slice of that size, or that number of whole cards, in that pool (`allocationMode: All` is never right). A slice claim can list two or three alternatives (`position`, `preferred`, `any`, see "Packing"), each for one slice of that size in that pool: that is right, it gets only one of them. More than one request, another class or another count is not, and admin access, a device configuration, constraints or tolerations are never right. If it asks for something else, tell its users, then delete the reservation: the controller stops the pods that use the claim at the pod stop date of the release, and deletes the claim. For a claim with no reservation, do as above.
- **Removing a stuck claim, template or allocation pod (break-glass).** A claim that the controller made, also of a removed pool, a claim or template of a pool or protected class, and the controller's allocation pod, are refused to everyone but the controller, cluster administrators included. Whoever may `update` the policy that guards it (`gpu-claim-write-protection` for claims, `gpu-claim-template-write-protection` for templates, `allocation-pod-write-protection` for allocation pods; for example `oc auth can-i update validatingadmissionpolicies.admissionregistration.k8s.io/gpu-claim-write-protection`), which the `cluster-admin` role may (a restricted administrator role may not), can delete a claim or template and remove its finalizers, and delete an allocation pod (`oc -n <namespace> delete pod <name> --force` for one stuck on a dead node). Prefer `oc -n <namespace> delete resourceclaim <name>` (or `resourceclaimtemplate`): the resource-claim controller removes the claim's finalizer once no pod uses it. Remove a stuck finalizer by hand (`oc -n <namespace> patch resourceclaim <name> --type merge -p '{"metadata":{"finalizers":null}}'`) only when the claim's `status.reservedFor` is empty; otherwise delete the pods that use it first. The patch also removes Kubernetes' delete protection: on a claim a running pod still uses, the claim disappears while the pod holds the device, the scheduler sees the device free and may give it to another team. Creating a claim, a template or an allocation pod stays refused, and so does any other change to a claim or template (a label, an annotation or an owner reference, by `oc label`, `oc apply` or a GitOps sync): without its owner reference or project label the controller could no longer release it. A claim that has already lost them (a sync made before this rule, or while a binding was off) is not repaired in place: delete it, delete the pods it lists in `status.reservedFor`, then remove its finalizer as above (only the reservation's own entry is left then, which nobody else removes); or, as the holder of the break-glass, relax the policy for the time of the repair. That right, `update` on these admission policies, is now the break-glass: keep it with cluster administrators, as preflight check 16 assumes (it does not report who holds it; whoever does could disable the policies anyway).
- **Removing a protected class.** Delete or disable its DeviceClass first. While it exists and could select a pool driver's devices, the operator keeps it in the policies and holds the change (`PoolsAvailable` false, "the protected classes X are being removed"); a class pinned to another driver leaves the policies once the change completes. A newly listed class is applied at once, even while the install is held for another reason.

**From the NVIDIA classes as pools to per-model pools.** An install that made the GPU Operator's classes its pools (one pool `mig.nvidia.com` mixes the slices of every model) moves to one pool per model:

1. Release the reservations on the old pools (`mig.nvidia.com`), or let them end.
2. Create one DeviceClass per card model: Admin > Pools hands out the manifest under "Card models without a pool".
3. In one apply, set the pools to the per-model classes and the protected classes to `gpu.nvidia.com,mig.nvidia.com,vfio.gpu.nvidia.com` (operator: `spec.pools` and `spec.protectedDeviceClasses`; Kustomize: every place of both lists), then run the preflight.

The old `GPUPool` objects stay, with `Listed` false; billing records keep the old pool name.

## Whole-card marking

An administrator can reserve cards of a Sliced pool for whole-card use: on the Admin Pools page, tick the cards under "Cards reserved for whole-card use" and save. The page writes the pool's `GPUPool`; with `oc` it is the same field:

```yaml
spec:
  wholeCardOnlyCards: [GPU-B-1, GPU-B-2]   # values of the card attribute, at most 64
```

A marked card offers only its full-card size. It is excluded from the inventory's free counts for smaller sizes, is never a candidate for them, and the `any` alternative of a claim excludes it explicitly so that the scheduler cannot fall back onto it. A request of the full-card size prefers marked cards. Values that match no card are ignored (the page shows them as "not found in the pool" so that they can be unticked). The page asks before it marks a card, since smaller requests then have the other cards only; it does not ask when a mark is taken off.

- Portal administrators and cluster administrators write the field; the change is in the pool's trail. The controller and the portal read it. The controller reads it at once (the `GPUPool` change requeues the pool's reservations); no rollout is needed. A pool in whole-card mode holds none. The old `fullCardOnly.<pool>` keys of the policy parameters are no longer read: a controller that finds one logs an error and records the event `OldWholeCardKey` on the pool's `GPUPool`.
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

In Static MIG nothing is packed: a slice is a fixed device, and the claim asks for exactly one free slice of the size.

## One placement at a time per pool

`--serialize-per-pool` (default true): a reservation whose claim exists but is not yet reserved holds its pool; later requests of the same pool wait with reason `Queued` (and event `Queued`, with their position; the message names the reservation ahead only when it is in the reader's own namespace; one in another namespace of the same team is "a reservation of namespace <ns> of your team", any other "a reservation of another team", so a team never reads another team's namespace or reservation names; you see the reservation ahead with `oc get gpureservations -A` or on the Admin Reservations page, and the controller log names one that holds the pool too long) in creation order, so each placement sees the previous one. Different pools are independent. A reservation stops holding the pool when its allocation pod is unschedulable or refused, or after `--serialize-timeout` (default 5m), so a pool is never blocked for good. With the setting off, requests are placed at once.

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

These limits come from the fixes of a security scan (see [architecture.md](architecture.md), section 9, "Security scan of 4 December 2026").

- **Reservations a namespace may hold.** `reservationsPerNamespace` and `refusedReservationTTL`, and the reservation quota `opengpuaas-reservations` they set, above.
- **How long a stopped pod keeps the GPU.** At most the stop grace period, `stopGracePeriod` (default `10m`): see "Deletion after expiry". Only the controller's own allocation pod, which carries the label `opengpuaas.io/role=allocation`, is left out of the stop; a pod that only names the reservation as its owner is stopped like any other.
- **Sizes are quantities.** `spec.memory` of a reservation must be a Kubernetes quantity of at most 64 characters, such as `40Gi`: the CRD and `gpureservation-policy` refuse anything else ("spec.memory is not a quantity, for example 40Gi"). The quotas, lifetime limits and caps of `GPUPool` and `GPUTeam` take the same rule.
- **The allocation pod's name is reserved.** A pod named `gpur-*-alloc` must carry the label `opengpuaas.io/role=allocation`, which only the controller may set; nobody else can create a pod with that name, so nobody can make a pod that cannot be evicted. A pod so named from before the install cannot be evicted until it is deleted.
- **Claims that ask for no device.** The claim policies let a ResourceClaim or ResourceClaimTemplate that requests no device through: it names no GPU pool. Before, they refused it with an evaluation error, in every namespace.
- **The portal's rate limits**, counted by each replica on its own: 10 writes a minute per person; before the fresh token check of a write, 60 a minute per person and 300 a minute in all for tokens the portal has not seen yet; 60 billing pages and files a minute per person. Past a limit the portal answers 429.
- **The portal's input bounds.** A form or query value longer than 1 KiB is refused with 400, a multipart write with 415, and a path longer than 2 KiB matches no page. The size of the Reserve a GPU form is matched against the sizes the pool offers before it is parsed.
- **Sign-out.** A signed-out token stays refused until five minutes past its expiry. A person may hold 256 such sign-outs at once, and a replica 100,000 in all. Past either, the sign-out is refused with 503 and the page says the person is still signed in; at the second, every sign-out is refused until entries expire. The portal logs and counts each refusal.
- **The billing report** computes a month's figures once while its records are cached, and says when it computed them.

## Card health

The DRA driver reports a faulty card with a taint of effect `NoSchedule` or `NoExecute` on a device in its ResourceSlice; the platform only reads it and never taints, drains or deletes anything. One tainted device makes the whole card unhealthy, with the reason from the taint (`memoryErrors`: "memory errors", `offBus`: "off the bus", anything else: "a fault the driver reports"). The taint is kept by the API server only with the `DRADeviceTaints` feature gate on; without it a faulty card is seen only when the driver stops publishing it.

- **The card leaves its pool.** No new reservation lands on any of its slices, whole-card reservations included: the claims rule the card out when its devices carry the card attribute. A request that only that card could take waits with "Pool X is full, contact the administrator.", followed by the figures, for example `(1 of 4 in use, 2 on unhealthy cards)`, and that it waits for a release or a repair. The Free GPUs and Pools and cards pages show "Unhealthy: <reason>" on the card. `GPUPool.status.unhealthyCards` counts such cards and the condition `CardsHealthy` names up to five.
- **The alert "Card unhealthy".** A reservation holding a slice of the card is told: My reservations and the Reservations page show the chip "Card unhealthy" and the message (condition `CardHealthy=False`, reason `MemoryErrors`, `OffBus`, `Other`, with the Warning event `CardUnhealthy`; or `Gone` when the driver publishes no device of the card any more, as for a card off the bus, without a second event). It keeps running and is counted until it is deleted, and it cannot be renewed or extended while the card is unhealthy. With the billing pause on (the 0.3 default) the unhealthy card is normally not billed until it is healthy again: see [Billing while a card is unhealthy](#billing-while-a-card-is-unhealthy). For a reservation of several whole cards the message names each unhealthy card and says how many are billed, with one event each time their number changes. Tell the team to reserve again for a healthy card and delete the old reservation: while the pause lasts the unhealthy card is not billed, even if its pods still run. When the driver drops the taint and the reservation's slice is published, the condition turns `True` (`Recovered`, Normal event `CardRecovered`) and renewals are allowed again.
- **`NoExecute`.** With that effect Kubernetes itself evicts the pods that use the card; the platform cannot prevent it, says so in the reservation's message, and keeps the reservation with its condition until deleted.
- **A slice no longer published while its card stays** ("a re-cut or a card fault"): `DevicePublished=False` alone, as after a re-cut, never "Card unhealthy".
- **Not a guard on its own.** The driver keeps no health state across a restart of its kubelet plugin: a faulty GPU is announced healthy again until its next XID error, so a restart clears "Card unhealthy" too early. Back it with your own monitoring of XID errors, and recheck the cards after any plugin restart ([known-issues.md](known-issues.md#a-faulty-gpu-is-announced-healthy-after-a-plugin-restart)).

## Deletion after expiry

`--expiry-grace` on the controller (default `72h`, from `0` to `720h`) is the time between a reservation's end date and its deletion date. Two stop delays (decision 65) say when the pods that still use a reservation's claim are stopped: `--expiry-stop-delay` (default `24h`) after the end date, at the latest at the deletion date, and `--release-stop-delay` (default `15m`) after a release. Both go from `0` to `720h`. With the operator they are the `OpenGPUaaS` fields `expiryGrace`, `expiryStopDelay` and `releaseStopDelay`. The controller refuses to start with a value outside these bounds.

- **At the end date** the reservation turns `Expired`; `status.deleteAfter` holds the deletion date and `status.podsStopAt` the date its pods are stopped, and the `Expired` condition and event say both. My reservations shows "Pods stopped on" and "Will be deleted on"; the Administration menu's Reservations page shows the dates in the reservation's detail panel. Renewing before the deletion date clears both.
- **At the pod stop date** (`status.podsStopAt`, the end date plus the expiry stop delay) the controller stops the pods that use the claim, the same way as at the deletion date (below), but keeps the reservation and its claim: the reservation stays `Expired`, renewable and counted in the team's quota until its deletion date, and a pod that takes the claim again before then is stopped in turn: a pod made after the pod stop date is stopped once it is as old as the controller's re-check interval (5 seconds at the stop date, growing to a minute four minutes after it), not as soon as it takes the claim. A renewal cancels the stop. The stop acts only on the version of the reservation the controller read, checked against the API server, so a renewal written before the stop wins. When the expiry stop delay is at least the grace, the pods are stopped at the deletion date. The stop date only moves later once published, like the deletion date, and it is never later than the deletion date.
- **A warning before the stop.** Half the stop delay before the pod stop date (at most a day before), while pods still use the claim, the reservation gets the condition `PodsStopWarning` and one Warning event `PodsStopSoon` saying when its pods are stopped. It is given once, not at every reconcile; a renewal removes the condition. A delay of 0 has no warning. The condition stays after the stop, so a pod that takes the claim again after the pod stop date is stopped without a new warning.
- **The published date only moves later.** It is the latest of the date already published, the end date plus the grace, and the first publication plus the grace. The controller acts on a date only after reading it back from the API server, never in the reconcile that set or moved it. Raising `--expiry-grace` moves the dates of expired reservations later; lowering it moves none earlier. A grace of 0 (tests and development clusters) deletes at the end date. The one exception is **Reclaim now**: it moves the stop date of the deleted reservation to now (condition `Released=False`, reason `Reclaimed`).
- **At the deletion date** the controller deletes the `GPUReservation` (event `DeletedAfterExpiry`) and stops the pods that use its claim, as listed in the claim's `status.reservedFor`. Each such pod is deleted with its own `terminationGracePeriodSeconds`, at most the stop grace period (below), and gets the event `PodStopped`, also recorded on the reservation. When the claim carries the scheduler's delete-protection finalizer, the claim is deleted first, so the scheduler gives it to no new pod. The reservation is `Releasing` with reason `StoppingPods` until no pod uses the claim; then the claim goes and the GPU goes back to the pool. The pods are deleted, not evicted: PodDisruptionBudgets are not consulted.
- **The stop grace period** bounds how long a stopped pod keeps the GPU, whatever grace period the pod asks for: a pod whose own `terminationGracePeriodSeconds` is longer is deleted with the stop grace period instead, and a pod its users already deleted with a longer one is deleted again with it. The cap counts from when the pod's termination began: a pod its users stopped long before gets what is left of the cap, at least one second. A pod on no node, or already finished, is deleted at once and is not a forced stop. Each forced stop gets the Warning event `ForcedStop` on the reservation and on the pod, naming the cap ("at most") and the pod's own period. Every deletion of such a pod, a re-deletion with the cap included, counts once in `opengpuaas_expiry_pods_stopped_total`; those made with the cap also count in `opengpuaas_expiry_pods_force_stopped_total`, a subset of it. It is the key `stopGracePeriod` of the policy parameter ConfigMap `opengpuaas-policy-params` (a duration from `1m` to `720h`, default `10m` when the key is absent), read live by the controller; an invalid value keeps the last valid one (logged). It is not an `OpenGPUaaS` field: set it with `oc patch configmap opengpuaas-policy-params -n opengpuaas --type merge -p '{"data":{"stopGracePeriod":"5m"}}'` (the operator leaves the key alone). The policy `controller-restrictions-pods` lets the controller shorten a pod's grace period down to 60 seconds, the lowest valid setting, and no further.
- **No new pod on an ended reservation's claim** (decision 68). Once a reservation is released, reclaimed or `Expired`, the policy `gpureservation-ended-claim` refuses a new pod that names its claim: "reservation <name> has ended; create a new reservation". The pods already running keep the GPU until the pod stop date. A Deployment, StatefulSet, Job or ReplicaSet shows `FailedCreate` events with that message (on its ReplicaSet for a Deployment: `oc get events -n <namespace> --field-selector reason=FailedCreate`) and makes no new pod. So a pod deleted, evicted or drained off its node before the pod stop date is not made again on that claim. A renewal of an expired reservation lets new pods in again, a few seconds after it, once the reservation is `Reserved` again; an owner refused in between retries by itself. The policy fails open (`failurePolicy: Ignore`): if it cannot read the reservations, pods are let through and the controller's stop below takes over.
- **Pods made by a controller** (Deployments, StatefulSets, Jobs and the like) are stopped the same way; their owner is left alone. Its replacement is refused (above), so the owner shows `FailedCreate` and makes no pod. Without the policy (not installed, or failing open), at the deletion date or after a release the replacement stays `Pending`, since the claim is being deleted; at an expiry's pod stop date the claim stays (the reservation can still be renewed), so the replacement takes the claim, starts and is stopped in turn when it is 5 seconds to a minute old (above), about once a minute, until the reservation is renewed or deleted; each stop counts in `opengpuaas_expiry_pods_stopped_total` and gets a `PodStopped` event on the stopped pod. The reservation gets `PodStopped` (and `ForcedStop`) only for the pods stopped at the stop date, not for replacements made after it, so a workload stopped again and again does not crowd out its other events (the event recorder drops an object's events of one type beyond 25 in a burst). The `PodStopped` event names the owner and says it shows `FailedCreate`. Tell the namespace's users to create a new reservation and point the workload at its claim, to extend an expired reservation, or to scale the workload down.
- **A released reservation whose pods still use the claim** waits with `ClaimInUse` until a stop date stored in `status.deleteAfter` and published in `status.podsStopAt`: the release plus the release stop delay (15 minutes by default), or an earlier stop date the reservation already had (an expired one's pod stop date or deletion date). Its slice stays counted in the team's quota until then, and the warning above comes half the delay before. Then its pods are stopped the same way. Once the release has published its date, the date does not change, even if the release stop delay is lowered later; only Reclaim now moves it, to now. A release that was already waiting before this version (a date without `status.podsStopAt`) takes the release delay from the upgrade when that is sooner.
- Pods that do not use the claim, and pods outside the reservation's namespace, are never stopped. In a system namespace (`openshift-*`, `kube-*`, `default`, `openshift`) that lost its team label, the policy `controller-restrictions-pods` refuses the stop; a cluster administrator stops those pods.
- Only the controller and cluster administrators can write `GPUReservation` status, so only a cluster administrator can override the published date. The policy `controller-restrictions-assignments` lets the controller delete a reservation only when it is `Expired` with a stored deletion date.

## How deleting and expiry work

This is what the Reservations page of the Administration menu refers to under its table.

- **Deleting a reservation** gives its GPU back to the pool. While no pod uses it, it goes at once. While pods still use it, the reservation waits until a stop date, shown in its detail panel as "pods stopped on": the moment of the delete plus the release stop delay (15 minutes unless it was set to another length at install time, from none to 30 days), or an earlier stop date the reservation already had. Its slice stays counted in the team's quota until then. On that date the platform stops those pods, each within its own termination grace period, and then gives the GPU back.
- **An expired reservation** is deleted on the date shown in its detail panel under "Deleted on". The pods that still use it are stopped earlier, on the "pods stopped on" date shown there too (a day after its end date unless set otherwise, at the latest the deletion date); until its deletion date it stays renewable and counted in the team's quota. Both dates are set when it expires and are never moved earlier. On the deletion date the platform gives the GPU back.
- **Renewing** sets a new total duration within the namespace's maximum. Count from the first GPU hold if the reservation recorded one as its duration start, otherwise from creation. Renewal does not restart the clock.
- **A reservation that lost its team access** (its namespace has no team label any more, moved to another team, or its team is switched off) cannot be renewed and runs until its end date. Nothing is stopped. Its detail panel says what gives access back.
- **The usage figures** are what the platform publishes on each reservation, at most every 5 minutes; the portal queries no monitoring system. The Usage header sorts the table by the peak over the reserved size (again to reverse); reservations without the figure come last. The table can also be sorted by GPU use, last activity, usage state (Active, Idle with the longest first, Unknown) or suggested size with the `sort` parameter of the page's address (`use`, `activity`, `state`, `suggested`; a leading `-` reverses).

## Usage histories

The charts read histories that the controller keeps. The portal queries no monitoring system. Two kinds, both written only by the controller:

- **`GPUUsageHistory`** (short name `gpuuh`). One per reservation, in its namespace and with its name, deleted with the reservation. One per card, in the application namespace, named `card-` and a hash: at most 512, each deleted after 24 hours without its card. It holds GPU memory used and GPU use, and power draw and temperature where the source gives them (on a reservation's history only for whole cards; a card's history has them for a MIG card too), in two windows: 24 hours in 288 slots of 5 minutes, and 14 days in 336 hourly slots. A card's history also marks when the card was unhealthy or in maintenance.
- **`GPUPoolHistory`** (short name `gpuph`, cluster-scoped). One per pool, with its name, deleted with its `GPUPool`. It holds the capacity, held, idle and unavailable memory by the hour over 30 days, and the refusals by reason and the waits before reserved by UTC day over 30 days.

How they behave:

- **Bounded.** The CRDs bound every array and every value: at worst about 17 KiB per usage history and 42 KiB per pool history.
- **One write per step.** Only the leader controller writes, at most once per step and history, and not at all when nothing changed. A restart loses the step in progress and the time the controller was down, shown as gaps; nothing is counted twice. The controller never caches these objects.
- **Who may read them.** Whoever may read a reservation may read its history (the `view` role). `opengpuaas-admin` reads every history. The portal reads by name only the histories of the reservations it already shows a user (at most 32 a page), of the cards on the Pools and cards page (at most 64) and of each pool on Usage and billing; it never lists them. Under OLM, cluster-wide `view` holders also read the card and pool histories, which name no team, namespace or reservation.
- **Who may write them.** The policy `gpuusagehistory-write-protection` admits a create, update or delete of either kind only from the controller and cluster administrators.
- **The step.** `--usage-history-step` of the controller sets the step of the 24-hour window: default `5m`, from `30s` to `5m`, dividing an hour; a pool history steps by 12 of them. Keep `5m` in production. Only the development component `sim-activity` sets `30s`, so that the end-to-end suites see points quickly.
- **Metrics.** `opengpuaas_usage_history_writes_total{kind,result}` counts the writes by kind (`reservation`, `card`, `pool`) and result: `written`, `skipped` (nothing changed), `conflict`, `failed`, `dropped` (slots lost because a history had more than two waiting, for example while the API server did not answer) and `capped` (cards past the 512). Alert on `failed`. `opengpuaas_usage_history_bytes{kind}` is their size as the leader last wrote them.

## The Administration pages

Only holders of the `opengpuaas-admin` role see these pages. A fresh install has none unless `scripts/install.sh` was given `--admin-user` or `--admin-group`. Add or remove administrators with `scripts/grant-admin.sh --user <name>` (or `--group <name>`, `--remove` to withdraw), which keeps them in one ClusterRoleBinding, `opengpuaas-admins`, and refuses `system:` names such as `system:authenticated`. The portal asks the API server, fresh on every request, whether the user holds the marker permission (verb `administer` on `gpureservations/admin`). Anyone else gets "not found" on every `/admin` route, so the surface is not advertised; a failed review answers 503. Every write goes through the portal's write path (fresh identity, CSRF token bound to the identity, Origin check, body limit, 10 writes per minute per identity) and produces one structured log line.

The pages, in the Administration group of the side menu (the bell in the top bar shows the number of requests waiting on every page; Approvals is opened from Home, the bell and Reservations):

- **Usage and billing**: each team's and organisation's monthly consumption and costs (in the currency of the prices, or in cost units) with the exports, and under them two charts: GB-hours per team this month, and reservations started and ended over the last 30 days (see "Read the charts of the pools").
- **Reservations**: on top, while Lifetime requests wait, **Waiting for you** lists the oldest five with Approvals' buttons (Approve, Refuse, Set a lifetime limit) and leads to Approvals for the others. Below, every reservation of every namespace, at most the first 200 matching the filters, with a detail panel per row and an Actions menu (Renew, Make Lifetime, Approve or Refuse a waiting request, Delete, Reclaim now). Each write carries the identity of the reservation the page showed; if it changed meanwhile, the portal answers "Changed since you looked" and writes nothing. The **History** below the table shows the 50 most recent events about reservations, newest first; it is best effort (events expire, and whoever may create events in a namespace may write one), and a row whose source is neither the controller nor the portal is marked. A link under the table opens **Past reservations** (`/admin/past`), the reservations that ended, from the billing records.
- **Requester**: the Reservations, Approvals and My reservations pages show who asked for a reservation. The portal records the requester only for reservations made through the portal; a reservation created with `oc apply` or another API client has none unless its author wrote his own user name in `spec.requester`, and the pages show "(created with oc)" in its place. This is not a fault. The portal does not infer the requester from the API request, because that would need an admission webhook or policy of its own. For such a reservation the Kubernetes audit log names who created it, and the decisions of an administrator (Approve, Refuse) are not offered on a reservation with no requester. Make Lifetime is not offered on it either: it grants a Lifetime, so it is a decision too, and with no requester nobody can tell that you did not request the reservation yourself. The policies refuse such a decision with `oc` too: to have it decided, make the reservation again with a requester.
- **Teams and namespaces**: every team with its use per pool and its warnings, and under it its namespaces with their organisation and level; a save changes the labels with the administrator's own token, so it needs the right to patch namespaces.
- **Team page** (opened from a team's row on Teams and namespaces): it sets its access, quota and lifetime overrides per pool, switches the team on or off, and shows its trail.
- **Pools and cards**: each pool's mode, cards (each with its node, its charts of the last 24 hours, its free slices and the reservations that hold it), service level, quota and lifetime limit per team, price weights, whole-card marking and trail, and the card models without a pool.
- **Observe**: the fleet overview, one row per card with its figures and errors, each card's own page, the problems with what to do, and each pool over the last 30 days (capacity, idle memory, demand, top consumers); read only, with filters and a CSV file per table (see "Observe the fleet and solve its problems").
- **Settings**: the label keys, service levels, idle settings, MIG mode and billing retention in force, read only, with a preview of other label keys and the commands a cluster administrator runs; a cluster administrator may switch the MIG mode there with his own token.
- **Approvals**: the Lifetime requests waiting for a decision; a request the team's lifetime limit of 0 blocks offers **Set a lifetime limit**, the form of the team or of the pool with the request's size proposed.
- **Guide**: this guide.

### The same from the portal, the API and Git

Every action of the portal but signing out writes one Kubernetes object, once (**Reclaim now** marks it, then deletes it), so `oc`, another client of the API or a Git tool can make the same write. The same admission policies and the same controller judge it. Without the portal you do not have:

- its confirmation pages, and its event and log line for each action;
- its own checks: it refuses some writes that the policies accept. The last column names those to make yourself;
- the marks it sets by itself: the trail `opengpuaas.io/trail` (after a change made otherwise the page says "Settings changed after the last portal edit"), the label `app.kubernetes.io/managed-by`, the annotation `opengpuaas.io/requested-by` and the field `spec.requester`, which you may set to your own name.

With a Git tool that keeps the cluster in step with its files:

- What the tool applies, change in Git: it can undo a change made in the portal.
- To delete, remove the object's file, with pruning on.
- **A reservation whose file stays in Git does not end for good.** The controller deletes it at the end, and the tool makes it again with a new full duration. The same follows **Release**, **Delete** and **Reclaim now** in the portal. Remove the file first.
- When an administrator makes a reservation Lifetime in the portal, change `spec.kind` in its file too: the kind is final after the decision, and the API refuses to set it back.

| In the portal | With `oc` or from Git | What is not the same |
|---|---|---|
| Add days | `GPUReservation`: `spec.duration` | The field is the whole duration since the start, not the days added. |
| Add or remove a price entry | `GPUPool`: `spec.pricing` | (1) |
| Approve a Lifetime request | `GPUReservation`: `spec.approval` | (2) |
| Change the nodes of a pool | `GPUPoolClass`: `spec.allNodes` or `spec.nodes` | It takes a cluster administrator, in the portal too. The portal says what runs on a node that is taken out; a file does not. |
| Create a pool | `GPUPoolClass`: create it with `spec.model`, `spec.allNodes` or `spec.nodes` | It takes a cluster administrator, in the portal too. The portal looks first whether the operator would accept the pool; a file is written all the same, and the condition `Accepted` then says why not. Only where the operator installs the application. |
| Delete a pool | `GPUPoolClass`: delete it | It takes a cluster administrator, in the portal too. The portal deletes nothing while a reservation holds the pool; with `oc`, or from Git, the deletion is taken and waits. It cannot be undone. |
| Delete a reservation | `GPUReservation`: delete it | - |
| Make a reservation Lifetime | `GPUReservation`: `spec.kind`, `spec.approval` | (2) |
| Put a card in maintenance, or clear it | `GPUPool`: `spec.maintenance` | (1) |
| Reclaim now | `GPUReservation`: `metadata.annotations[opengpuaas.io/reclaim]`, then delete it | Not possible from Git: the annotation counts for 10 minutes only and the deletion must follow it. With `oc`, a cluster administrator only (see "Reclaim a reservation now"). |
| Refuse a Lifetime request | `GPUReservation`: `spec.approval` | (2) |
| Release a reservation | `GPUReservation`: delete it | - |
| Renew a reservation from an old link | `GPUReservation`: `spec.duration` | - |
| Renew or shorten a reservation | `GPUReservation`: `spec.duration` | - |
| Request Lifetime | `GPUReservation`: `spec.kind` | - |
| Reserve a GPU | `GPUReservation`: create it with `spec.pool`, `spec.memory` or `spec.cards`, `spec.duration`, `spec.kind` | While its file is in Git, the tool makes the reservation again, for a new full duration, each time it has ended or was released, deleted or reclaimed: remove the file first. `spec.requester` must be the name of who writes it, or be left out: the portal then shows "(created with oc)", and nobody can decide its Lifetime request. |
| Review the changes of the reservation notices | none | Shows the confirmation page. It changes no object: "Turn reservation notices on or off" does. |
| Save a pool's settings | `GPUPool`: `spec.displayName`, `spec.enabled`, `spec.default`, `spec.level`, `spec.teamQuota`, `spec.lifetimeLimit`, `spec.mode`, `spec.strictOrder`, `spec.wholeCardOnlyCards` | (1) |
| Set a namespace's team and level | `Namespace`: `metadata.labels[opengpuaas.io/team]`, `metadata.labels[opengpuaas.io/level]` | The label keys are those of Settings. Without the portal nobody is shown the reservations that a move to another team touches. |
| Set a team's access, quota, lifetime limit and namespace caps in a pool | `GPUTeam`: `spec.pools[].pool`, `spec.pools[].access`, `spec.pools[].quota`, `spec.pools[].lifetimeLimit`, `spec.pools[].namespaceCaps` | (1) |
| Sign out | none | Ends the browser's session in the portal. It changes no object, so there is nothing to do in its place. |
| Switch a team on or off | `GPUTeam`: `spec.enabled` | (1) |
| Switch every pool off for a team | `GPUTeam`: `spec.pools[].pool`, `spec.pools[].access` | (1) One entry for each pool there is now: a pool added later is not in it. |
| Switch the MIG mode | `OpenGPUaaS`: `spec.mig.mode`, `spec.mig.technologyPreviewAcknowledged` | The portal refuses Dynamic before Kubernetes 1.36: without it, check the version first. Only where the operator installs the application. An install with Kustomize has no such object: there the mode is a value of the overlay, and the portal cannot switch it. |
| Switch the pools back on for a team | `GPUTeam`: `spec.pools[].access` | (1) |
| Take a node out of OpenGPUaaS, or bring it back | `Node`: `metadata.labels[opengpuaas.io/managed]` | The portal does not bring a node back while pods use its GPUs, or when it cannot read them. No policy checks that: look for such pods first. A ServiceAccount is refused, so a Git tool that applies with one cannot do it until a cluster administrator lists that account in the policy `managed-label-protection`; the operator has no setting for that. |
| The first save of a team | `GPUTeam`: create it with `spec.team`, `spec.enabled` | (1) The object has the team's name; when that is no valid object name, a name of your choice with a dot in it. |
| Turn reservation notices on or off | `OpenGPUaaS`: `spec.notifications.events` | The field is the whole list of the events that are on. Only where the operator installs the application. An install with Kustomize has no such object: there the list is the value `notificationEvents` of the overlay, and the portal cannot change it. |
| Use the pool's own settings for a team | `GPUTeam`: `spec.pools` | (1) The team's entry of the pool is removed. |

1. The portal writes it for a portal administrator. With `oc` or from Git it takes the right to write `gpupools` or `gputeams`, which the role `opengpuaas-admin` does not hold. A cluster administrator can give that right, and no more, to the Git tool's account.
2. With `oc` or from Git it takes a cluster administrator, and `spec.approval.by` must be the name of who writes it: a decision from Git carries the name of the Git tool's account. Nobody decides his own request, or one that names no requester: the policy refuses it as the portal does. The portal also refuses one that cannot take effect now (no room in the lifetime limit, a card in maintenance); no policy does.

The other way round, the portal does not create or delete a pool made by hand, does not delete a team's settings, and shows most settings of the application without changing them (**Settings** gives the commands).

## Metrics

The platform Prometheus (`prometheus-k8s` in `openshift-monitoring`) scrapes both components every 30 seconds; the metrics are in the console under Observe, Metrics. How it is wired is in [Scraping and access](#scraping-and-access) below. Every metric carries its meaning in its `# HELP` line on `/metrics`. The alerts named below (among them label fence missing, history writes failed, sign-out list full, oldest waiting reservation, card unhealthy, and [the controller, the portal or the login stopped](#when-the-controller-the-portal-or-the-login-stops)) ship as two `PrometheusRule`s, the optional component `deploy/components/alerts`: include it from your overlay, and patch a threshold there (its `kustomization.yaml` shows how). The operator does not install it.

The controller serves `/metrics` over HTTPS on `--metrics-bind-address` (`:8443`; the Service `opengpuaas-controller-metrics`). Besides the standard controller-runtime and Go metrics, all of the controller's own:

| Metric | Meaning |
|---|---|
| `opengpuaas_pool_devices` | Devices of a pool per size: total, free, held back on whole-card cards, unhealthy (would be free but the card is unhealthy). |
| `opengpuaas_cards_unhealthy` | Cards the driver reports unhealthy, per pool, by reason (`memory_errors`, `off_bus`, `other`). |
| `opengpuaas_card_health_transitions_total` | Cards that turned unhealthy or healthy again, per pool. |
| `opengpuaas_reservations_card_unhealthy` | Reservations whose card is unhealthy or whose slice is no longer published, per pool. |
| `opengpuaas_card_remaining_ratio` | What remains of a card, 0 (full) to 1 (unused). Names the card. |
| `opengpuaas_pool_mig_mode_mismatch` | Pools whose cards publish another MIG mode than the one set. |
| `opengpuaas_assignments` | Reservations by phase, pool, size and namespace. |
| `opengpuaas_assignments_by_kind` | Reservations by kind (Timed, Lifetime requested, Lifetime), pool and phase. |
| `opengpuaas_assignments_expiring` | Reservations that end within 3 days, per pool and namespace. |
| `opengpuaas_assignments_expired` | Expired reservations not deleted yet. |
| `opengpuaas_lifetime_awaiting_approval` | Lifetime requests waiting for a decision, per pool. |
| `opengpuaas_team_quota_limit_bytes` | Each team's quota per pool. |
| `opengpuaas_team_quota_used_bytes` | What each team holds per pool. |
| `opengpuaas_namespaces_by_level` | Namespaces with a team, by level, including those with no level. |
| `opengpuaas_reservations_idle` | Idle reservations. |
| `opengpuaas_requests_rejected_total` | Requests refused or held back, by reason. |
| `opengpuaas_queue_length` | Reservations queued for their pool. |
| `opengpuaas_waiting_list_length` | Reservations on the waiting list of a full pool, per pool and size (`cards` for whole cards); 0 when none wait. |
| `opengpuaas_waiting_list_oldest_seconds` | Age of the first reservation of each waiting list, per pool and size; alert on it to see a list that does not move. |
| `opengpuaas_expiry_pods_stopped_total` | Deletions of pods that still used the claim of a reservation past its stop date, one per deletion (a re-deletion with the stop grace period included). |
| `opengpuaas_expiry_pods_force_stopped_total` | The deletions of `opengpuaas_expiry_pods_stopped_total` made with the stop grace period (`stopGracePeriod`), shorter than the pod's own (event `ForcedStop`), by pool: a subset, not to be added. |
| `opengpuaas_expiry_assignments_deleted_total` | Reservations deleted at their deletion date. |
| `opengpuaas_refused_reservations_deleted_total` | Reservations refused for good (`OverCreationLimit`, `OverStock`) deleted `refusedReservationTTL` after their refusal, by reason. The reservations a namespace holds: `sum by (namespace) (opengpuaas_assignments)`. |
| `opengpuaas_reclaims_total` | Reservations reclaimed now (Reclaim now), by pool; their pods count in `opengpuaas_expiry_pods_stopped_total`. |
| `opengpuaas_time_to_reserved_seconds` | Time from a reservation's creation to `Reserved`, per pool: the waiting time. |
| `opengpuaas_requests_rejected_by_pool_total` | Requests refused or held back for another reason than capacity, by pool and reason. |
| `opengpuaas_requests_waited_total` | Requests that started to wait for capacity (`NoCapacity`), per pool. |
| `opengpuaas_requests_waiting` | Requests waiting for capacity now (`NoCapacity` or `Queued`), per pool. |
| `opengpuaas_pool_devices_in_use_peak` | The most devices held at one time, per pool, over the window `1h`, `24h` or `7d`. |
| `opengpuaas_pool_full_seconds_total` | Seconds a pool had no free device of any size it offers. |
| `opengpuaas_placements_total` | Placements of claims by result: `position`, `preferred`, `fallback` or `none` (see Packing and position preference). |
| `opengpuaas_pool_info` | One series per pool, always 1, with its readable name and model, for joins with the metrics labelled by pool. |
| `opengpuaas_pool_mig_mode` | How the driver of a pool publishes capacity: 1 for its mode, 0 for the others. |
| `opengpuaas_full_card_only_cards` | Cards of a pool reserved for whole-card use. |
| `opengpuaas_cards_in_maintenance` | Cards in maintenance (`spec.maintenance` of the pool) by state: `scheduled` before the date, `started` from it. |
| `opengpuaas_reservations_on_maintenance_cards` | Reservations still on a card in maintenance past its date, by pool and state; `started` above 0 means a reservation still runs on such a card. |
| `opengpuaas_maintenance_webhook_deliveries_total` | Messages to the webhook by event and result: maintenance warnings (`scheduled`, `started`, `cleared`), reservation notices (`expiry_soon`, `stop_time`, `request_served`, `idle_warning`) and tests (`test`). Results: `sent`, `failed`, `dropped` (no place in the queue, or the settings or the reservation could not be read), `refused` (configuration, address or a name) and, for reservation notices, `withdrawn` (no longer true, replaced by a newer one or switched off). Alert on `failed`, `refused` or `dropped` rising. |
| `opengpuaas_maintenance_webhook_configured` | 1 when the maintenance webhook Secret holds a valid configuration. |
| `opengpuaas_maintenance_webhook_queue_length` | Maintenance warnings and reservation notices waiting to be sent (at most 256, of which at most 192 reservation notices). |
| `opengpuaas_reservations_device_not_published` | Reservations whose device the driver no longer publishes. |
| `opengpuaas_reservations_usage_unknown` | Reservations whose usage cannot be measured now. |
| `opengpuaas_reservations_oversized` | Reservations for which a smaller size would hold the peak memory used, by pool and size. |
| `opengpuaas_team_pool_open` | 1 when a pool is open to a team, else 0 (the team and pool switches are not folded in). |
| `opengpuaas_team_lifetime_limit_bytes` | What a team's active Lifetime reservations may hold per pool. |
| `opengpuaas_team_lifetime_used_bytes` | What a team's active Lifetime reservations hold per pool. |
| `opengpuaas_namespace_quota_used_bytes` | What a namespace with a team holds per pool. |
| `opengpuaas_namespace_cap_bytes` | The cap a team's `GPUTeam` sets on one of its namespaces in a pool; only caps that are set. |
| `opengpuaas_activity_source_up` | 1 after a successful read of the activity source, 0 after a failed one. No series without a source. |
| `opengpuaas_activity_source_info` | Always 1, labelled with the activity source in force. |
| `opengpuaas_activity_polls_total` | Polls of the activity source, by result: `ok`, `error` or `signal_error`. |
| `opengpuaas_activity_poll_duration_seconds` | Duration of one poll of the activity source. |
| `opengpuaas_activity_devices_unmatched` | Allocated devices whose usage was unknown in the last poll: a device the attributes cannot name (a MIG slice whose profile repeats on its card), or one the source does not report. |
| `opengpuaas_nodes_without_devices` | Nodes the GPU Operator labels as holding GPUs whose slices of a pool's driver publish no device, by driver. Above 0 for 10 minutes: restart the driver's kubelet plugin pod on the node named by the Warning event `NoDevicesPublished`. |
| `opengpuaas_pool_nodes_with_device_plugin_gpus` | Nodes with a ResourceSlice of a pool's driver that also advertise device-plugin GPUs (`nvidia.com/gpu`, `nvidia.com/gpu.shared`, `nvidia.com/mig-*`), by driver. Above 0 (alert `OpenGPUaaSDevicePluginGPUsOnPoolNode`): a pod of a namespace with no team can take a card there outside any reservation; switch the device plugin off on the node named by the Warning event `DevicePluginGPUs`. |
| `opengpuaas_billing_reserved_gb_hours` | GiB-hours reserved in the month, by team, pool, model, kind and month (the series carry `organisation` when the organisation key is set). Month-to-date: read by value, never with `rate()`. |
| `opengpuaas_billing_reserved_card_hours` | Card-hours of whole-card reservations in the month. |
| `opengpuaas_billing_cost_units` | Cost units of the month (never money), over the intervals that had a price without a currency. |
| `opengpuaas_billing_amount` | Money of the month, in the currency of the label `currency`, over the intervals that had a price in it. Never add two currencies. No series while no price has a currency. |
| `opengpuaas_billing_unpriced_gb_hours` | GiB-hours of the month that had no price. |
| `opengpuaas_billing_used_gpu_hours` | GPU-hours of activity of the month's closed intervals, best effort; only with an activity source. |
| `opengpuaas_billing_namespace_reserved_gb_hours` | GiB-hours of the month by namespace (a namespace that has a team now). |
| `opengpuaas_billing_namespace_cost_units` | Cost units of the month by namespace. Prices in a currency have no series by namespace: this one ends when they replace the cost units; the report has the amounts. |
| `opengpuaas_billing_open_intervals` | Billing records with an open interval, per pool. |
| `opengpuaas_billing_not_charged_intervals` | Billed intervals of the month with more hours than the reservation can have held, or with their hours missing (an end before the start): not charged, in no other figure. The alert `OpenGPUaaSBillNotCharged` fires for a day after each new one; see "A bill with more hours than possible". |
| `opengpuaas_billing_clock_difference_seconds` | How far the controller's clock was ahead of the API server's at the last write of a billing record (negative: behind). The alert `OpenGPUaaSBillingClockWrong` fires above 60 either way; from 300 bills are set aside. No series before the first write. |
| `opengpuaas_billing_records` | `GPUUsageRecord` objects by state (`open`, `ended`); counted at most every 30 s. |
| `opengpuaas_billing_record_writes_total` | Writes of a billing record by result: `ok`, `conflict`, `error`. |
| `opengpuaas_billing_store_write_failures_total` | Failed writes of a billing record by operation (`create`, `update`, `delete`). |
| `opengpuaas_billing_store_unwritable` | 1 after a failed write or read of a billing record: the records are not being kept up to date. |
| `opengpuaas_billing_update_errors_total` | Reconciles whose billing record could not be brought up to date. |
| `opengpuaas_billing_ledger_ready` | 1 once the leader's billing ledger is rebuilt from the store. |
| `opengpuaas_billing_hold_not_recorded_total` | Holds released without being in their billing record, by reason. `pending_full`: more than 16 holds of one reservation ended while the billing store refused writes; the ends of the first 16 are kept on the reservation and billed once it answers, the later ones are not. A release does not wait for a store that refuses writes when the reservation's record can be read: its end is kept the same way and the GPU is released at once. |
| `opengpuaas_billing_records_retired_total` | Ended billing records deleted past the retention. |
| `opengpuaas_billing_orphans_closed_total` | Billing records closed as Orphaned, with an estimated end. |
| `opengpuaas_usage_history_writes_total` | Writes of the usage histories by `kind` (`reservation`, `card`, `pool`) and `result` (`written`, `skipped`, `conflict`, `failed`; `dropped`: slots lost past the two kept per history; `capped`: cards past the 512 kept). Alert on `sum by (kind) (rate(opengpuaas_usage_history_writes_total{result="failed"}[15m])) > 0`. |
| `opengpuaas_usage_history_bytes` | Size in bytes of the usage histories as the leader last wrote them, by `kind`; at most about 18 KiB per reservation or card and 44 KiB per pool. |
| `opengpuaas_billing_splits_exhausted_total` | Billing records that ran out of intervals. |
| `opengpuaas_new_requests_held` | 1 while a controller that has started does not see the whole cluster yet: no new reservation is placed, everything else goes on. The alerts component fires `OpenGPUaaSRequestsHeld` on 1 for 2 minutes. |
| `opengpuaas_pool_requests_held{pool}` | 1 while a pool with a `GPUPoolClass` places no new reservation, because the answer to a request for a GPU is not known, or the pool cannot be read or written, or its write protection is not in place; looked at every 30 seconds. No series for other pools. The alerts component fires `OpenGPUaaSPoolRequestsHeld` on 1 for 5 minutes. |
| `opengpuaas_pool_being_removed{pool}` | 1 while a pool with a `GPUPoolClass` is being removed. A reservation without an end date can keep it so for as long as it runs. No series otherwise, nor once the pool is gone. |
| `opengpuaas_policy_params_present` | 1 while the parameter ConfigMap `opengpuaas-policy-params` exists, 0 while it is missing (every reservation create is then refused); served by the leader only, once it has read it. The alerts component fires `OpenGPUaaSPolicyParamsMissing` on 0 for 5 minutes and `OpenGPUaaSPolicyParamsUnknown` when no series is served for 15 minutes; see [The policy parameters](#the-policy-parameters). |

The gauges are computed when `/metrics` is read, from the controller's cache, so they cannot drift, and they name no user or reservation. The platform Prometheus stores the metric's `namespace` label as `exported_namespace`: for example `sum by (exported_namespace) (opengpuaas_assignments_expiring) > 0` lists the namespaces to remind. These series are served by the leading replica only.

The portal serves `/metrics` over HTTPS on `--metrics-bind-address` (`:8444` in the base; the Service `opengpuaas-portal-metrics`), never on the user listener:

| Metric | Meaning |
|---|---|
| `portal_http_requests_total` | Requests on the user listener, by route and status code. |
| `portal_http_request_duration_seconds` | Request duration on the user listener, by route. |
| `portal_sar_total` | SubjectAccessReviews sent, by result; cached answers are not counted. |
| `opengpuaas_namespace_label_fence_present` | 1 when `namespace-label-fence` and its binding were found at the portal's last read of them, 0 when either was missing: alert on 0 for 5 minutes. |
| `opengpuaas_portal_signouts_refused_total` | Sign-outs the portal could not record (the user stays signed in and is told so), by reason: `user`, one user holds 256 sign-outs whose tokens are still valid; `list`, the replica's sign-out list holds 100,000, and then every sign-out is refused until entries expire (logged at most once a minute): alert on any increase with `reason="list"`. |

The 95th percentile of the Administration pages' latency:

```
histogram_quantile(0.95, sum by (le) (rate(portal_http_request_duration_seconds_bucket{route="/admin"}[5m])))
```

### Example dashboards

`deploy/monitoring/grafana/` holds two example Grafana dashboards built only on these metrics: `opengpuaas-dashboard.json` (reservations, pools, quotas, placements, expiry, the portal) and `opengpuaas-billing-dashboard.json`. They are not installed: import them into a Grafana of your own, with the Thanos querier as data source; see the README there.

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
- **What scrapes.** The ServiceMonitors `opengpuaas-controller` and `opengpuaas-portal` (in the application namespace) tell the platform Prometheus to scrape the two Services over HTTPS, verifying the certificate against the service CA (ConfigMap `openshift-service-ca.crt`) for the Service's DNS name, with its own ServiceAccount token. The platform Prometheus reads them because the namespace carries `openshift.io/cluster-monitoring=true` (the install step labels whatever namespace the overlay names), and finds their targets through the Role `prometheus-k8s` in the namespace (`get`, `list`, `watch` on `services`, `endpoints`, `pods` and `endpointslices.discovery.k8s.io`) bound to `openshift-monitoring/prometheus-k8s`, Red Hat's documented pattern for such a namespace; the install does not rely on cluster-wide reads that some clusters grant `prometheus-k8s`. The objects specific to the platform stack are in `deploy/base/monitoring`; an overlay that scrapes with another stack replaces them (see [install.md](install.md#monitoring)). With the install option `user-workload-monitoring` (operator: `spec.monitoring.mode: UserWorkload`, decision 84) the user-workload Prometheus scrapes instead: the namespace carries no platform label, and the ServiceMonitors send the token of the Secret `opengpuaas-metrics-scraper-token`, of the ServiceAccount `opengpuaas-metrics-scraper`, whose only right is `get` on `/metrics` (of any endpoint that authorizes it with a SubjectAccessReview, the API server's included). The token does not expire; rotate it by deleting the Secret and running the install again (the operator re-creates it). With the operator, `MonitoringReady` is False with reason `UserWorkloadMonitoringDisabled` while user workload monitoring is not enabled.
- **Who may write in the namespace.** The label also makes the platform Prometheus load every other ServiceMonitor, PodMonitor and PrometheusRule in the namespace. Anyone who can create those there (the standard `admin` and `edit` roles may) can point one at a target they control and make the platform Prometheus send its own ServiceAccount token to it. With user workload monitoring that token is out of reach, but the same roles read the scraper's token Secret. The namespace must therefore be dedicated to OpenGPUaaS, and only cluster administrators may hold `admin` or `edit` in it; the preflight warns about RoleBindings that grant either. Check with `oc -n opengpuaas get rolebindings -o wide`.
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

### When the controller, the portal or the login stops

The optional alerts component (`deploy/components/alerts`) has one critical alert for each:

- **`OpenGPUaaSControllerDown`.** New reservations wait, and releases, renewals and expiry are not carried out. Running pods keep their GPU.
- **`OpenGPUaaSPortalDown`.** Users cannot open the portal. Reservations and running pods are not affected.
- **`OpenGPUaaSLoginDown`.** Users cannot sign in: the login proxy, the only way into the portal, has no ready pod. Reservations and running pods are not affected.
- **`OpenGPUaaSOpenShiftAIHelperDown`.** Only with the OpenShift AI option: a new workbench or model server with the hardware profile of a reservation is refused. Running ones keep their GPU and can be stopped.

What to do first, here for the controller (for the portal write `portal`, for the login `proxy`, for the OpenShift AI helper `openshift-ai`):

```sh
oc -n opengpuaas get pods -l app.kubernetes.io/component=controller
oc -n opengpuaas logs deployment/opengpuaas-controller --previous
```

No pod: check the Deployment's replicas and events. A pod that restarts: the second command shows why it stopped. A pod of the controller or the portal that is ready: monitoring cannot read it; see Observe, Targets in the console and [Scraping and access](#scraping-and-access).

When they fire and clear:

- They fire after 5 minutes without an answer: stopped, scaled to 0, never started, or a refused scrape. A shorter interruption, such as a normal rollout or a leader change, does not fire them. A longer one does, planned or not: a slow rollout, a node that is down, an uninstall that takes over 5 minutes.
- A crash loop that answers for a while after each restart fires later, 10 minutes or more, and may clear and return. If the process runs for several minutes between two crashes, the alert may not fire at all.
- After the repair they clear within about a minute when a new pod answers, and within about 5 minutes when the same pod recovered. The login alert takes up to 5 minutes in both cases.

What they do not see:

- A stopped monitoring stack. If Prometheus or Alertmanager is down, no alert arrives; watch the monitoring stack with the cluster's own alerts.
- An application without the alerts component, or a cluster where monitoring does not evaluate its rules. Use the commands above.
- A deleted Deployment of the login proxy. Its alert counts ready pods with the platform's kube-state-metrics and is silent without them.

If you remove the ServiceMonitors, remove the component's two PrometheusRules too, or the controller and portal alerts fire. If the application namespace is renamed, include `alerts-namespace.yaml` of the example overlay, or the controller and portal alerts fire although all is well and the login alert never fires.

### New sign-ins are refused after a change of the OAuth client

The portal's login uses a cluster object, the `OAuthClient` named `opengpuaas`. If somebody or a tool changes it, OpenShift can refuse new sign-ins, for example with the error `access_denied` when a scope that the login asks for is no longer allowed. This is one possible cause, not the only one.

- **What the operator checks.** At each complete pass it writes its own values into the object: the scopes, the redirect URI and the client secret. It does not watch the object, so a change stays until such a pass, usually within 10 minutes, longer if something holds the operator back. After an install with Kustomize there is no operator, and nothing repairs the object by itself.
- **What to do.** If a tool or a file of yours made the change, correct it there first, or the change comes back. Then, if the operator installed OpenGPUaaS, wait for its next pass and sign in again.
- **What to read.** The conditions `Ready`, `OAuthClientReady` and `PoolLoginReady` of the `OpenGPUaaS`:

  ```sh
  oc get opengpuaas cluster -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
  ```

  They can be old: they tell what the operator found at its last pass, not what the object holds now. Do not print the `OAuthClient` itself: it holds the client secret.
- **If `SpecUntrusted` is true, or the condition `Deleting` is there,** change nothing to repair the login. Follow the [install guide](install.md), "Check an existing `OpenGPUaaS`".

## Events and log lines

Both binaries log JSON to stderr. Collect it with the cluster's log pipeline for a lasting history; the application keeps no database of its own besides the billing records.

Portal events (Normal; source component `opengpuaas-portal`), each naming the person: on a `GPUReservation`, `PortalRenewed`, `PortalExtended`, `PortalReleased` and `PortalLifetimeRequested` for a user's action, and `AdminRenewed`, `AdminDeleted`, `AdminReclaimed` (with the reason), `AdminLifetimeApproved`, `AdminLifetimeRefused` and `AdminLifetimeSet` for an administrator's; `AdminPoolSaved` on a `GPUPool`, `AdminPoolCreated`, `AdminPoolNodesChanged` and `AdminPoolDeleted` (its deletion was asked) on a `GPUPoolClass`, `AdminTeamSaved` on a `GPUTeam`, `AdminNamespaceLabelled` on a namespace, and `AdminMIGModeChanged` and `AdminNotificationEventsChanged` on the `OpenGPUaaS`. A failed event is logged and the write stands.

Controller events on the `GPUReservation`: Normal `Reserved`, `Released`, `Expired`, `DeletedAfterExpiry`, `DeletedAfterRefusal` (a reservation refused for good, deleted after `refusedReservationTTL`), `PodStopped` (also on the stopped pod; a pod made after an expiry's pod stop date gets it on the pod only), `Queued`, `ClaimRecreated`, `PlacementFallback`, `PositionFallback`, `LifetimeApproved`, `LifetimeActive` (an approved Lifetime request became active), `RequestClosed` (a Lifetime request not active was closed: its expiry grace ended), `CardRecovered`, `MaintenanceCleared`, `StoredTimeGranted` (more time that was stored while the GPU's node was out of its pool is granted: the node is back), `StaleConsumerPruned` (one per prune of the claim's `status.reservedFor`, naming the claim and the pods that are gone, the first five and the count; each entry counted by `opengpuaas_claim_stale_consumers_pruned_total`); Warning `PoolNotOpen` (the pool is not open to the team, so the request waits), `NamespaceResourceQuota` (the namespace's ResourceQuota blocks the claim), `QuotaHeldByUnpublished` (the request is over its team's quota only because of reservations whose device is no longer published, so it waits until they are deleted or expire), `RenewalCapped` (a renewal was cut short by a maintenance date), `RenewalHeld` (a renewal is not applied because the slice is no longer published, its card is unhealthy or its node is not in the pool; once per edit and cause), `DeviceNotPublished` (the driver no longer publishes the reserved device), `MIGModeMismatch` (the pool's MIG mode differs from the setting), `CardMemoryUnknown` (the card's memory is not published, so a whole-card request cannot be sized), `MaintenanceScheduled`, `MaintenanceStarted`, `BillingSplitsExhausted`, `Rejected`, `NoCapacity`, `Unschedulable`, `PodRejected`, `NameConflict`, `NameTaken` (with the OpenShift AI option: a hardware profile with the reservation's name, which the controller did not make, exists in the project; once, and the reservation keeps its GPU), `ClaimInUse`, `AllocationLost`, `ClaimDeleted` (Normal when the controller deletes a claim without a GPU because its pool is being removed, or because a pool with a `GPUPoolClass` closed: the request waits), `MarkingTooLarge`, `GPUIdle` (no GPU use seen for the idle threshold; once per idle period, and the reservation stays), `PodsStopSoon` (once, half the stop delay before the pods of a released or expired reservation are stopped), `PodStopFailed`, `ForcedStop` (also on the pod: stopped with the stop grace period, shorter than its own), `BillingHoldNotRecorded`, `CardUnhealthy`, `Reclaimed`. About pools: `PoolEnabled`, `PoolDisabled` and `OldWholeCardKey`, and the Warning `MaintenanceWebhookFailed` on a `GPUPool` whose maintenance warning the webhook did not take, `ReservationWebhookFailed` on one whose reservation notice failed or was refused (a name the webhook does not send, for example). About the webhook test: Normal `NotificationTestSucceeded` and Warning `NotificationTestFailed` on the policy parameters' ConfigMap. On a billing record (`GPUUsageRecord`): the Warning `BillingRecordOrphaned`, when the keeper closes a record whose reservation went without its release.

When the portal refuses a write, it can record the authenticated administrator as `user`. Before authentication it records only the number of supplied user headers (`claimedUserCount`) and, when available, the first eight hexadecimal characters of the access token's SHA-256 digest (`tokenHash`). It omits unverified names and upstream authentication error details. Use a dedicated username header. The portal rejects `Authorization`, `Proxy-Authorization` and `Cookie` as `--user-header`, regardless of case.

## Security model

- **Identity.** The proxy handles the OpenShift login with its own scope-restricted `OAuthClient` and holds no cluster rights. It forwards the user's access token to the portal over TLS, and a NetworkPolicy admits only the proxy pods to the portal. The portal turns the token into the user with a TokenReview, accepts only tokens minted for its OAuth client, requires exactly the proxy's scopes on a scoped token (`user:info`, `user:check-access` and the role scope of `opengpuaas-namespace-labeler`), and trusts no header: the user header, when present, must equal the reviewed user. That role scope lets the token, within its user's own rights only, get and patch namespaces (limited by `namespace-label-fence` to the team, organisation and level labels and the trail), get and patch nodes (limited by the same policy to the label `opengpuaas.io/managed`), list pods, and get and patch the `OpenGPUaaS` named `cluster` (limited by `opengpuaas-write-protection` to `spec.mig` or `spec.notifications.events`, and the trail, of a trusted spec, an update only).
- **The right to create, change and delete pools.** On an installation with the operator the token can also carry the role scope of `opengpuaas-pool-editor`. With it the portal creates a `GPUPoolClass`, changes its nodes and deletes it with the token of a cluster administrator, never with its own account. A session without this scope cannot: sign out and sign in again. To open, close or price a pool, and to set its mode, limits and maintenance, is a change of its `GPUPool`: every portal administrator can do it, and the portal's account writes it. Never bind that role to anybody: it limits the portal's tokens and is not a right to give (see the install guide).
- **Sign out.** Sign out clears the portal's cookies, ends the proxy's session and sends the browser to the OpenShift login, which asks for the password again. The portal refuses the signed-out access token until it expires (8 hours at most), from a list in memory: each replica keeps its own and a restart empties it.
- **Users.** The portal lists the namespaces with a team where the user may create pods. Every write re-checks without the cache: create pods in the namespace plus the exact right on the object (`create` on `gpureservations` to request, `patch` to extend, renew or request Lifetime, `delete` to release). A write names the reservation version the page showed, and carries a CSRF token bound to the identity.
- **The portal's rights** (ClusterRole `opengpuaas-portal`): read ResourceSlices, DeviceClasses and namespaces; list nodes; get a `GPUPoolClass`, a usage or pool history and the admission policies it checks, by name; read and update `GPUPool`; read, create and update `GPUTeam`; everything but status and finalizers on `GPUReservation`; list and create events; create TokenReviews and SubjectAccessReviews; get OAuthAccessTokens. Nothing on claims, pods, quotas or secrets, and no write on namespaces, nodes, a `GPUPoolClass` or the `OpenGPUaaS`: the portal sends these changes with the administrator's own token.
- **Administrators.** The portal acts with its own ServiceAccount for a user whose fresh review says `administer` on `gpureservations/admin`: renew or delete any reservation, decide Lifetime requests, change the settings of pools and teams, and read every reservation, event, pool, team and card. The portal's ServiceAccount holds no right on its own configuration (the `OpenGPUaaS` object) and creates no DeviceClass. The two writes to the `OpenGPUaaS`, the MIG switch and the choice of the reservation notices, are sent with the administrator's own token after two fresh reviews of his rights (`patch` on the `OpenGPUaaS` named `cluster`, `escalate` on ClusterRoles). They write only `spec.mig` or `spec.notifications.events`, and the trail.
- **Accepted residual of the MIG switch.** A user can obtain a token of the portal's OAuth client himself, outside the portal, and it carries the same role scope. A holder of a cluster-wide `edit` or `admin` binding (which OLM's aggregated roles extend to the `OpenGPUaaS`, and who is already equivalent to a cluster administrator, see architecture.md, section 9) could therefore switch the MIG mode with such a token without the portal, a change his own `oc` cannot make: the write protection refuses his `oc patch` because he may not escalate ClusterRoles, but admits the portal token's change of `spec.mig`. It admits nothing more: only `spec.mig` and the trail of a trusted spec, and only if the token itself may patch the object. The worst effect is that new reservations on the pools whose driver publishes the other mode wait; nothing running stops, and switching back undoes it in seconds. This is accepted until the owner decides otherwise (see architecture.md, section 9, for the option that narrows it). The record of a switch is the event `AdminMIGModeChanged` and the API server's audit log; the trail annotation on the `OpenGPUaaS` is a convenience that whoever may write the object can also change.
- **Admission policies** (ValidatingAdmissionPolicy, installed with the application) reject GPU `ResourceClaim` and `ResourceClaimTemplate` writes for the pools and allocation pod writes from anyone but the controller, reject pods that request a pool as an extended resource, guard the policy parameters, and validate `GPUReservation` objects: team and level of the namespace, offered pool and size, duration within the level's maximum, requester, approval and finalizer.
- **Controller restrictions.** The policies `controller-restrictions-assignments`, `controller-restrictions-claims`, `controller-restrictions-pods` and `controller-restrictions-quotas` limit the controller's own writes: reservations deleted only when expired with a stored date, claims only in the allowed shapes, allocation pods only in namespaces with a team, pod deletes only of allocation pods (the label and the reference to their reservation, both) and of pods that use a reservation's claim, never with a shorter grace period than their own unless at least 60 seconds (the lowest `stopGracePeriod`), and ResourceQuotas only `opengpuaas-reservations`, counting only reservations, with no scope, finalizer or owner reference (its RBAC reads, changes and deletes no other quota).
- **What users can never do:** create or edit GPU claims, templates or allocation pods; request a GPU as an extended resource; write `GPUReservation` status or remove the controller's finalizer; set their namespace's team or level; use a pool not open to their team; go over their team's quota or their level's maximum; see the Administration pages.
- **Metrics.** `/metrics` of both components over TLS, readable only with a token allowed to get `/metrics`, and reachable only from the platform Prometheus pods; see [Scraping and access](#scraping-and-access).
- **Pod security.** Restricted SCC for every pod, read-only root filesystem, no added capabilities, TLS inside the cluster, default-deny ingress, no secret in the repository.
- Full details, including the threat decisions behind them: [architecture.md](architecture.md), section 9.

### Protecting the controller's token

The controller's ServiceAccount token is the one credential that can free a device under a running pod: the controller removes the `reservedFor` entries of pods that are gone, and an admission policy cannot see pods, so a stolen token could remove a live pod's entry and then release the claim (the product's claims only; an accepted residual risk, architecture.md, section 9). Guard it where it lives:

- **Who can obtain the token.** Only cluster administrators and platform components may, in the application namespace: exec into, attach to, port-forward to or add ephemeral containers to its pods; request a token for its ServiceAccounts (`serviceaccounts/token`) or impersonate them; create pods (a pod naming the controller's ServiceAccount mounts its token) or change them (`patch`, `update`: a new image in the controller's pod reads its token); create, read or watch Secrets; change its Deployments or ReplicaSets (the controller Deployment's ReplicaSet names the controller's ServiceAccount: a new image in its template and one more replica run a pod as the controller); `bind` roles or cluster roles, or `escalate` roles (with `create` on RoleBindings or Roles, these grant any of the rights above). Exec, attach and port-forward count by `get` as well as `create`: a WebSocket exec is authorised as `get`. Nobody else may impersonate users or groups cluster-wide (`users`, `groups` and OpenShift's `systemusers` and `systemgroups`, which give `system:admin` and `system:masters`, in the core group and in `user.openshift.io`), or hold `nodes/proxy`, the kubelet's exec on every node, and no RoleBinding there grants `admin` or `edit`. `scripts/preflight.sh` asks the API server who holds each of these rights and warns otherwise; it checks these rights only, not every role a site may define. It does not count two expected holders of `create` on pods, and of their other rights only the deployer's creation of workloads (below): the controller's own ServiceAccount (`opengpuaas-controller`), which creates the allocation pods and already has its token, and OpenShift's `deployer` ServiceAccount of the namespace, which the platform binds to `system:deployer` in every namespace. The deployer's token is as good as the controller's, since a pod it creates may run as the controller: protect it the same way. Excluding it hides no path the check covered, because any way to the deployer's token also gives the controller's directly; but a right limited by name to either ServiceAccount (`resourceNames`, such as a token request for `deployer` only) is not seen by the check. Creating workload resources that make pods in the namespace (Jobs, CronJobs, Deployments, DaemonSets, StatefulSets, ReplicaSets, ReplicationControllers, DeploymentConfigs) gives the token as well, since their pods may run as the controller: the check asks about these too. It does not count the deployer's (it already creates pods), but counts the controller's own, since a workload's pods would escape the fence on the controller's pods. Not asked: other kinds that run a pod under a ServiceAccount their creator names, such as Tekton TaskRuns and PipelineRuns, OpenShift Builds and BuildConfigs, and Knative Services; where these are installed, keep their creation in the application namespace with cluster administrators too.
- **No long-lived token.** The controller and portal pods mount the projected ServiceAccount token (`automountServiceAccountToken: true`, no token Secret). The kubelet refreshes it, but the API server may extend the life of such tokens to about a year (`--service-account-extend-token-expiration`), and a copy stays valid until its pod object is deleted, since it is bound to the pod: after a suspected theft, delete the controller pod (and the portal pod), which revokes the copies. No Secret of type `kubernetes.io/service-account-token` may exist for `opengpuaas-controller` or `opengpuaas-portal`; preflight warns about one, and it should be deleted.
- **Detect misuse in the audit log.** A thief writes to the API server directly, so nothing in the controller sees it: the API server's audit log is the detection. Alert on every `patch` or `update` of `resourceclaims/status` by `system:serviceaccount:<namespace>:opengpuaas-controller` that removes a `pods` entry from `status.reservedFor` and has no matching `StaleConsumerPruned` event (same claim and pod, within a minute), on every `create` of a `resourceclaims` by that identity whose controller owner reference names a `GPUReservation` UID that does not exist (`oc get gpureservations -A -o jsonpath='{.items[*].metadata.uid}'`: such a claim pins a device outside any reservation), and on any request by that identity whose `sourceIPs` is not the controller pod's IP (`oc -n <namespace> get pods -l app.kubernetes.io/component=controller -o wide`) or whose user agent is not the controller's. The IP changes when the pod is replaced: keep the rule's address current. Matching the whole pod network instead would miss a token used from another pod, the likely route. The first two rules read the request body (the removed entry, the owner reference), so they need the request bodies of the controller's writes: OpenShift's `Default` audit profile logs metadata only, which shows a `patch` of `resourceclaims/status` or a `create` of `resourceclaims` by the controller, as every legitimate prune and claim does, but not which entry it removed or which owner it named, and they never fire under it; a thief who execs into the controller pod defeats the address rule. Set `spec.audit.profile: WriteRequestBodies` on `apiservers.config.openshift.io/cluster`, or add a `spec.audit.customRules` entry for the group `system:serviceaccounts:<namespace>` with the profile `WriteRequestBodies` (the first entry whose group holds the controller's ServiceAccount decides, so place it before any broader one); preflight warns when the controller's writes are logged without bodies.
- **The controller's own prunes.** Each prune the controller makes is a Normal event `StaleConsumerPruned` on the reservation, naming the pods and the claim, and counts in `opengpuaas_claim_stale_consumers_pruned_total{pool}`. These record legitimate prunes of pods that are gone: every reservation prunes at least its allocation pod's entry once, and each finished user pod adds one. They are the trail the audit-log rule above compares with; they cannot show a stolen token's writes.

## Operations

When the controller is updated or its node is drained, its old pod sometimes ends with exit code 137: that is a known fault of a library, harmless for running GPUs and bills, and new requests then wait up to half a minute longer.

Break-glass: a cluster administrator holding `update` on `gpureservations/finalizers` can remove the release finalizer of a stuck reservation. Doing so leaves a claim reserved by nothing; delete the claim and clear its allocation by hand afterwards. The removal works while the parameter ConfigMap (`opengpuaas-policy-params`) is missing too (decision 79): the rule that guards it is in `gpureservation-static-policy`, which reads no parameters, and `gpureservation-policy` lets updates through without them (its binding `gpureservation-policy-updates`, `parameterNotFoundAction: Allow`). Creates stay refused meanwhile (its binding `gpureservation-policy`, `Deny`), so still never delete the application namespace by hand: `scripts/uninstall.sh` removes the bindings first. If it was deleted and a reservation must be created before the application is back, re-create the namespace and the ConfigMap first, or delete the `gpureservation-policy` binding. See [The policy parameters](#the-policy-parameters).

Rolling the operator back to a version before decision 79: the older operator neither renders nor may delete `gpureservation-static-policy`, its binding, or the binding `gpureservation-policy-updates`; it puts back its full `gpureservation-policy`. The three objects left behind are harmless (the same rules, refused with the same messages; the updates binding lets updates through only without the parameters), but that operator's uninstall leaves them: delete them by hand, or run `scripts/uninstall.sh`, which deletes by label.

Uninstalling the OpenShift AI option removes its access rule, the ClusterRole `opengpuaas-openshift-ai`, completely: an account that somebody added to its role binding by hand loses that access too.

Each binary prints its flags and their meanings with `--help`.

NVIDIA's driver and GPU Operator have open issues that touch static MIG; each has a link, what happens and what to do in [known-issues.md](known-issues.md).

**Recommended NVIDIA setup for static MIG:** the classic route, the GPU Operator's ClusterPolicy install (MIG Manager by node label, classic DCGM exporter and validator, device plugin off, DRA driver from its Helm chart), tested on the lab A100 80GB (phase H 7 Dec 2026 and the final campaign 11 Dec 2026). On the GPUCluster route of GPU Operator 26.7 the DCGM exporter and validator stay `Pending` in MIG mode, there is no MIG Manager, and the GPUCluster reports not ready while MIG is on; reservations work on both routes, but GPUCluster gives no usage figures and no idle flag. On GCP the first switch to MIG mode reboots the node once. Restart the driver's kubelet plugin pod after every layout change and every reboot (an empty ResourceSlice otherwise, see "After any MIG change"). GPUCluster will be re-tested in a later version. Why and how: [known-issues.md](known-issues.md#the-tested-and-recommended-setup-for-static-mig).

## Back up and restore the billing records

Each `GPUUsageRecord` object in the application namespace holds the times, the size, the team and the price of one reservation. These records alone give the same bills again. The files of **Usage and billing** are for your billing system: they cannot be restored. A backup of the cluster's etcd holds the records too, but restoring it takes the whole cluster back to that moment.

The commands need `oc` and bash. They use the application namespace `opengpuaas`. Run all commands of a part in the same folder.

### Save the records every day

What is not saved is lost: a daily backup loses at most a day of bills.

1. Make a new folder that only you can read. The files name teams, namespaces, reservations and nodes. They hold no password.

   ```sh
   umask 077 && mkdir billing-backup && cd billing-backup
   ```

2. As a portal administrator (`opengpuaas-admin`) or a cluster administrator, save the time, by the cluster's clock, then the records, the pools with the prices they charge, and the teams. Go on only when it says "SAVED", with the number of records you expect.

   ```sh
   oc auth whoami -o jsonpath='{.metadata.creationTimestamp}' > backup-time.txt && grep -q 'Z$' backup-time.txt &&
   oc get gpuusagerecords.opengpuaas.io -n opengpuaas -o yaml > billing-records.yaml &&
   oc get gpupools.opengpuaas.io -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.uid}{"\t"}{.spec}{"\t"}{.status}{"\n"}{end}' > pools.txt &&
   oc get gputeams.opengpuaas.io -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.uid}{"\t"}{.spec}{"\t"}{.status}{"\n"}{end}' > teams.txt &&
   sha256sum backup-time.txt billing-records.yaml pools.txt teams.txt > checksums.txt &&
   echo "SAVED: $(grep -c '^  kind: GPUUsageRecord$' billing-records.yaml) records"
   ```

3. As a cluster administrator, and again after each change of a setting or a namespace label:

   ```sh
   oc get configmap opengpuaas-policy-params -n opengpuaas -o yaml > settings.yaml &&
   oc get namespaces --show-labels > namespaces.txt &&
   sha256sum settings.yaml namespaces.txt > checksums-settings.txt && echo "SAVED"
   ```

   Keep your overlay or your `OpenGPUaaS` object too: the installation needs it.
4. Copy the folder off the cluster, and keep the two checksum files in another place too. Whoever changes a file changes the bills.
5. Each month, export the month that ended from **Usage and billing** and keep the file: it proves a restore. When **Usage and billing** shows a warning for the current month, export that month with the backup too: some hours that are set aside are charged again after a restore (step 11 below).

### Restore them

Only a cluster administrator can. These steps only add records that are missing. They never change, close or delete a record that is in the cluster, also not one that they added, so you can repeat them. When a step does not say what is written here, stop and find out why. One message is no fault: "no objects passed to create" means that the backup has no record that had ended. Go on with the next step.

1. On a new cluster, install the same version, in the same namespace, with the saved settings. **Do not set the team labels of the namespaces yet:** without them nobody can reserve a GPU while you restore.
2. Compare the two checksum files with the copies you keep in the other place. Then, in the folder of the backup, check that this is the right cluster, that the files are the saved ones and that the records file holds billing records only. It must say "FILE OK", with the number of records of the backup.

   ```sh
   oc whoami --show-server
   sha256sum -c checksums*.txt &&
   oc create --dry-run=client -f billing-records.yaml -o jsonpath='{.kind} {.metadata.namespace}{"\n"}' > kinds.txt && [ "$(sort -u kinds.txt)" = "GPUUsageRecord opengpuaas" ] && echo "FILE OK: $(grep -c . kinds.txt) records"
   ```

3. Compare the retention with the oldest month in the backup. No number before "months" means 13. The controller deletes a record that ended before the retention, counted from today: 10 minutes after it starts, then every day. If you still need older months, set a longer retention first.

   ```sh
   oc get configmap opengpuaas-policy-params -n opengpuaas -o jsonpath='{.data.billingRetentionMonths}{" months\n"}'
   oc create --dry-run=client -f billing-records.yaml -o jsonpath='{.metadata.labels.billing\.opengpuaas\.io/end-month}{"\n"}' | sort | head -n 1
   ```

4. Only when pools or teams are lost too, and then before anything else: the controller has made a lost pool again, open and without its price and quota. The script closes such a pool, puts its settings and the missing teams back, checks them, and opens the pool last. While a pool is closed its running reservations go on, and new requests are refused or wait. A pool or team that was not lost, or that somebody has changed since, is kept; "DIFFERENT" says that it is not as in the backup. A price counts again from the moment the script puts it back, while the pool is still closed; step 10 lists the hours without one. The discount of a lost team, too, counts again only from when the team is back: the script lists the periods without it.

   The prices come back in their own currency, whatever currency is set now, and also while the controller does not run. The script writes them where the controller keeps the prices it has applied (`status.appliedPricing`), which only a cluster administrator and the controller may do, and then the settings. It opens a pool only when it charges the same numbers, with the same factors of the service levels, in the same currency as at the backup.

   ```sh
   cat > restore-pools.sh <<'EOF'
   set -euo pipefail
   export LC_ALL=C
   P=gpupools.opengpuaas.io END=$(cat backup-time.txt) GIVEN=" $* "
   clock() { NOW=$(oc auth whoami -o jsonpath='{.metadata.creationTimestamp}' < /dev/null); }
   clock
   if [[ ! "$END" =~ ^20[0-9-]{8}T[0-9:]{8}Z$ || "$END" > "$NOW" ]]; then echo "STOPPED: the time of the backup, '$END', is wrong or later than now, '$NOW'"; exit 1; fi
   for arg in "$@"; do
     if [[ ! "$arg" =~ ^[a-z0-9.-]+=([A-Z]{3}|none)(:full)?$ ]]; then echo "STOPPED: '$arg' is not a pool with the currency of its prices, as gpu=EUR, or gpu=none for cost units"; exit 1; fi
   done
   # change <pool> <version read> <mark> <settings>: refused when the pool changed since it was read.
   change() { oc patch $P "$1" --type=merge -p "{\"metadata\":{\"resourceVersion\":\"$2\",\"annotations\":{\"opengpuaas.io/restore\":$3}},\"spec\":$4}" < /dev/null > /dev/null; }
   # saved <pool> <settings> <status> <output> [kind]: reads a pool or a team of the backup as oc reads one of the cluster.
   saved() { printf '{"apiVersion":"opengpuaas.io/v1alpha1","kind":"%s","metadata":{"name":"%s"},"spec":%s,"status":%s}\n' "${5:-GPUPool}" "$1" "$2" "$3" | oc create --dry-run=client -f - -o "$4"; }
   # The prices of a pool: P in its settings, A as the controller applied them, with their currency, S the same by the other clock.
   # A price has its two costs and the factors of the levels, as gold=1.5,free=0, or - for none.
   COSTS='{{or .costPerGBHour "none"}} {{or .costPerCardHour "none"}} {{range .levelFactors}}{{.level}}={{.factor}},{{else}}-{{end}}'
   SEEN='{{.effectiveFrom}} {{.from}} '"$COSTS"' {{if .currencyUnread}}?{{else}}{{or .currency "units"}}{{end}}{{"\n"}}'
   PRICES="go-template={{range .spec.pricing}}P {{.from}} $COSTS{{\"\\n\"}}{{end}}{{with .status}}{{range .appliedPricing}}A $SEEN{{end}}{{range \$k, \$v := .}}{{if eq \$k \"pricingByServerClock\"}}S{{\"\\n\"}}{{range \$v.applied}}S $SEEN{{end}}{{end}}{{end}}{{end}}"
   # plan <prices> <A or S> <currency>: what holds from now on, as the controller does it: "0 date numbers currency" for a price
   # that is over, 1 for the one in force, 2 for one to come. An applied price stays, unless it is still to come and the settings
   # say another number; one that is only in the settings counts from now at the earliest. The currency is for those that have none.
   # As the product: a price without a currency costs an hour only where that is less than by the price before. The one in force then
   # has "?;" and these prices in place of its currency, the one before first, unless ":full" follows the currency. Last, for each of
   # them too, is since when: "~" is from now.
   plan() {
     awk -v list="$2" -v cur="$3" -v now="$NOW" '
       function sorted(f, a, n, i, j, x) { n = split(f, a, ",") - 1; if (n < 1) return f
         for (i = 2; i <= n; i++) for (j = i; j > 1 && a[j] < a[j - 1]; j--) { x = a[j]; a[j] = a[j - 1]; a[j - 1] = x }
         f = ""; for (i = 1; i <= n; i++) f = f a[i] ","; return f }
       function before(top, i, k) { k = 0; for (i = 1; i <= n; i++) if (from[i] <= now && (!top || at[i] < at[top] || at[i] == at[top] && i < top) && (!k || at[i] >= at[k])) k = i; return k }
       function price(i, s) { s = cost[i]; gsub(" ", "/", s); return s }
       BEGIN { full = sub(/:full$/, "", cur) }
       $1 == "P" { p[$2] = $3 " " $4 " " sorted($5) }
       $1 == list && NF == 7 { n++; key[n] = $2; from[n] = $3; cost[n] = $4 " " $5 " " sorted($6); waits[n] = $7 == "?"; unit[n] = waits[n] ? cur : $7; seen[$3] = $3 <= now || p[$3] == cost[n] }
       END {
         for (f in p) if (!seen[f] && p[f] != "") { n++; key[n] = "~"; from[n] = f; cost[n] = p[f]; unit[n] = cur; add[n] = waits[n] = 1 }
         for (i = 1; i <= n; i++) at[i] = key[i] " " from[i]
         last = i = before(0)
         if (!full) while (i && waits[i]) { if (i != last) less = ";" price(i) "/" key[i] less; i = before(i) }
         if (i && waits[last] && !full) unit[last] = "?;" price(i) "/" unit[i] "/" key[i] less
         for (i = 1; i <= n; i++) {
           if (from[i] > now) { if (add[i] || p[from[i]] == cost[i]) print 2, from[i], cost[i], unit[i] }
           else if (i == last) print 1, from[i], cost[i], unit[i], key[i]
           else if ((from[i] in p) && from[i] != from[last] && !done[from[i]]++) print 0, from[i], cost[i], unit[i]
         } }' <<< "$1" | sort
   }
   # order <plan> <plan of the other clock>: " two" when the prices in force are in two currencies, and " two first" with a mark for
   # each two of them when the older one by the other clock is charged. As the product: no price is the least, then the lower amount,
   # and 0 is lower than any other in any currency. Only two amounts above 0 in two currencies are not compared: the older price is
   # charged, and that of the first list when they are as old. By the GB and by the card each has its own answer. A factor of 0 is no matter here: the
   # holdings of the other levels need the age.
   order() {
     awk '
       function above(x) { return x != "none" && x + 0 > 0 }
       function add(gb, card, since) { m[n]++; g[n, m[n]] = gb; c[n, m[n]] = card == "none" ? gb : card; t[n, m[n]] = since }
       $1 == 1 { n++; unit[n] = $6; many = split($6, e, ";")
         for (i = 2; i <= many; i++) { split(e[i], p, "/"); if (i == 2) unit[n] = p[4]; add(p[1], p[2], i == 2 ? p[5] : p[4]) }
         add($3, $4, $7) }
       END { if (n != 2 || unit[1] == unit[2]) exit
         if (unit[1] == "?" || unit[2] == "?") { print " two"; exit } # nothing was charged by that one
         for (i = 1; i <= m[1]; i++) for (j = 1; j <= m[2]; j++)
           marks = marks (t[2, j] < t[1, i] && (above(g[1, i]) && above(g[2, j]) || above(c[1, i]) && above(c[2, j])) ? 1 : 0)
         print " two" (marks ~ 1 ? " first" marks : "") }' <<< "$1"$'\n'"$2"
   }
   # bare <plan>: without since when.
   bare() { sed -E 's#/(20[0-9-]+T[0-9:]+Z|~)##g; s# (20[0-9-]+T[0-9:]+Z|~)$##' <<< "$1"; }
   # prices <prices> <currency>: the plan, and that of the other clock when it does not charge the same: after "clock" and their
   # order. Since when is there only for two currencies.
   prices() {
     local a s mark=''
     a=$(plan "$1" A "$2") || return 1
     if grep -q '^S' <<< "$1"; then s=$(plan "$1" S "$2") || return 1; mark=$(order "$a" "$s"); if [ -z "$mark" ]; then s=$(bare "$s"); fi; fi
     if [ -z "$mark" ]; then a=$(bare "$a"); fi
     if grep -q '^S' <<< "$1" && [ "$(sed '/^0/d' <<< "$s")" != "$(sed '/^0/d' <<< "$a")" ]; then a+=$'\nclock'$mark$'\n'$s; fi
     printf '%s' "$a"
   }
   show() {
     awk -v what="$1" '
       function by_level(f, a, i, n, t, x) { n = split(f, a, ",") - 1; for (i = 1; i <= n; i++) { split(a[i], x, "="); t = t ", x " x[2] " for level " x[1] }; return t }
       function price(gb, card) { return gb " a GB-hour, " card " a card-hour" }
       function name(unit) { return ", in " (unit == "?" ? "a currency that is not known" : unit == "units" ? "cost units" : unit) }
       function since(key) { return key ~ /^20/ ? " since " key : "" }
       !NF || $1 == 0 { next } $1 == "clock" { if (!n) print "             " what ": no price"; n = 0; what = what ", by the other clock"; next }
       { n++; text = price($3, $4) name($6) since($7) by_level($5); less = " where that costs less"; many = split($6, c, ";")
         if (many > 1) { split(c[2], p, "/"); text = price(p[1], p[2]) name(p[4]) since(p[5]) by_level(p[3]); for (i = 3; i <= many; i++) { split(c[i], p, "/"); text = text ", or " price(p[1], p[2]) since(p[4]) by_level(p[3]) less }; text = text ", or " price($3, $4) since($7) by_level($5) less }
         print "             " what ": " ($1 == 1 ? "in force" : "from " $2) ": " text }
       END { if (!n) print "             " what ": no price" }' <<< "$2"
   }
   # choice <pool> <plan>: what the product charged where the older one of two currencies counted, and which answer keeps that. A
   # level is named where one of the two factors is 0: it can pay by the other list then.
   choice() {
     awk -v pool="$1" '
       function pick(a, b) { return a == "none" || b == "none" ? 0 : a + 0 > 0 && b + 0 > 0 ? (since[2] < since[1] ? 2 : 1) : b + 0 < a + 0 ? 2 : 1 }
       function charged(a, b, i, k) { k = pick(a, b); for (i = 1; i <= 2; i++) if (k != i && (k ? a + 0 > 0 || b + 0 > 0 : (i == 1 ? a : b) != "none")) other[i] = 1; return k }
       function times(price, i, level) { return price == "none" ? price : price * ((i, level) in factor ? factor[i, level] : 1) }
       function text(i, level, amount) { return i ? amount ((i, level) in factor ? " x " factor[i, level] : "") " in " (unit[i] == "units" ? "cost units" : unit[i]) : "no price" }
       function sizes(level, i, j) {
         i = charged(times(g[1], 1, level), times(g[2], 2, level)); j = charged(times(c[1] == "none" ? g[1] : c[1], 1, level), times(c[2] == "none" ? g[2] : c[2], 2, level))
         return "for a slice " text(i, level, g[i] " a GB-hour") ", and for a whole card " text(j, level, c[j] == "none" ? g[j] " a GB-hour" : c[j] " a card-hour") }
       function run(i) { return "bash restore-pools.sh " pool "=" (unit[i] == "units" ? "none" : unit[i]) }
       $1 == 1 { n++; g[n] = $3; c[n] = $4; unit[n] = $6; since[n] = $7
         many = split($5, f, ",") - 1; for (i = 1; i <= many; i++) { split(f[i], x, "="); factor[n, x[1]] = x[2]; if (x[2] + 0 == 0 && !(x[1] in free)) { free[x[1]]; level[++levels] = x[1] } } }
       END { said = sizes(""); for (l = 1; l <= levels; l++) said = said "; of level " level[l] " " sizes(level[l])
         print "The product charged " said ". Put back together, both prices would count from now, and the older one would not be charged any more. " \
           (other[1] && other[2] ? "Neither currency alone charges all of that: choose one, correct the bills of the rest by hand, and run it again with it: " run(1) " or " run(2) : "The prices of one clock alone do: run it again with their currency: " run(other[1] ? 2 : 1)) }' <<< "$2"
   }
   # charged <prices> <currency> <time>: what these prices charge at that time, by the other clock too when that differs, and after
   # "#" their order.
   charged() {
     local NOW=$3 a s mark=''
     a=$(plan "$1" A "$2" | sed -n '/^1/p')
     if grep -q '^S' <<< "$1"; then s=$(plan "$1" S "$2" | sed -n '/^1/p'); mark=$(order "$a" "$s"); if [ -z "$mark" ]; then a=$(bare "$a") s=$(bare "$s"); fi
       a=$(show '' "$a") s=$(show '' "$s"); if [ "$s" != "$a" ]; then a+=", or $s by the other clock"; fi
     else a=$(show '' "$(bare "$a")"); fi
     sed 's/  *: in force: / /g; s/  *: no price/ no price/g; s/^ //' <<< "$a#$mark"
   }
   # currency <pool>: that of its prices as the command line says it, in UNIT, and in FULL ":full" when it says that too.
   currency() { UNIT='?' FULL=; if [[ "$GIVEN" =~ " $1="([A-Za-z]+)(:full)?" " ]]; then UNIT=${BASH_REMATCH[1]} FULL=${BASH_REMATCH[2]}; if [ "$UNIT" = none ]; then UNIT=units; fi; fi; }
   # billed <pool> <saved prices> <its prices>: when it was billed at another price than the saved one of that time, each period
   # since its first price, with both. A price counts from when the controller applied it, not from its own date. One without a
   # currency and with none before it was not billed. One that only the settings have was not billed either. The
   # prices that the command line chose, as a fourth, are right too.
   billed() {
     local from='' to was is all='' wrong= when='s/ since 20[0-9TZ:-]*//g'
     while read -r to; do
       if [ -n "$from" ]; then
         is=$(past "$3" "$from") was=$(past "$2" "$from")
         if [ "$(sed "$when" <<< "$is")" = "$(sed "$when" <<< "$was")" ] || { [ -n "${4-}" ] && [ "$(sed "$when" <<< "$is")" = "$(charged "$4" "$UNIT$FULL" "$from" | sed "$when")" ]; }; then was="the same"; else wrong=1; fi
         all+="             $from to $to: billed ${is%#*}; at the backup ${was%#*}"$'\n'
       fi
       from=$to
     done < <({ sed 's/^/is /' <<< "$3"; sed 's/^/was /' <<< "$2"; } | awk -v now="$NOW" '
       $1 == "is" && NF == 8 && ($3 < now || $4 < now) { at[$3]; if (first == "" || $3 < first) first = $3; if ($3 > now) ahead = 1 }
       $1 == "was" && NF == 8 && $3 < now { at[$3] }
       END { if (first == "") exit; for (t in at) if (t >= first) print t; print ahead ? "the restore" : now }' | sort)
     if [ -n "$wrong" ]; then echo "CHECK      pool $1 was billed at other prices than those of the backup. All it was billed at until now:"; printf '%s' "$all"; fi
   }
   # past <prices> <time>: what the product charged by the applied prices at that time.
   past() {
     charged "$(awk -v t="$2" 'NF == 1 || NF == 7 && $2 <= t' <<< "$1")" '?' "$2" | sed -E 's/[^ ]+ a GB-hour, [^ ]+ a card-hour, in a currency that is not known( since 20[0-9TZ:-]*)?(, x [^ ,]+ for level [^ ,]+)*/no price/g'
   }
   # wanted <pool> <saved prices>: what the pool needs, in WANT, the same with since when in SAID, and of the saved prices those
   # that it comes from, in KEPT.
   # Both lists would count from the same time, so the older price would not be the older one any more: where that one was charged,
   # only the list of the named currency. Everywhere else both lists charge what they did.
   wanted() {
     local keep=''
     currency "$1"
     KEPT=$2 WANT=$(prices "$2" "$UNIT$FULL")
     if [[ "$WANT" == *' first'* ]]; then keep=$(awk -v unit="$UNIT" '$1 == "clock" { other = 1 } $1 == 1 && $6 == unit { print other ? "/^A/d; s/^S/A/" : "/^S/d" }' <<< "$WANT"); fi
     if [ -n "$keep" ]; then KEPT=$(sed "$keep" <<< "$2") WANT=$(prices "$KEPT" "$UNIT$FULL"); fi
     SAID=$WANT WANT=$(bare "$WANT")
   }
   # look <pool> <saved settings> <saved status>: the prices that the pool needs (WANT), those it has in its settings (ITS) and
   # applied (APPLIED), and what these charge with the saved settings (IS).
   look() {
     local now
     BACK=$(saved "$1" "$2" "$3" "$PRICES")
     wanted "$1" "$BACK"
     VERSION=$(oc get $P "$1" -o jsonpath='{.metadata.resourceVersion}' < /dev/null)
     SPEC=$(oc get $P "$1" -o jsonpath='{.spec}' < /dev/null)
     now=$(oc get $P "$1" -o "$PRICES" < /dev/null)
     ITS=$(sed '/^[AS]/d' <<< "$now") APPLIED=$(sed '/^P/d' <<< "$now")
     IS=$(bare "$(prices "$(sed '/^[AS]/d' <<< "$BACK")"$'\n'"$APPLIED" '?')")
     CLOSED=${2/\"enabled\":true/\"enabled\":false}
   }
   # as_status <plan>: the plan as a status holds it. What has begun counts from now; the last of them is in force.
   as_status() {
     awk -v now="$NOW" 'function levels(f, a, i, n, t, x) { n = split(f, a, ",") - 1; if (n < 1) return ""
         for (i = 1; i <= n; i++) { split(a[i], x, "="); t = t (i > 1 ? "," : "") "{\"level\":\"" x[1] "\",\"factor\":\"" x[2] "\"}" }; return ",\"levelFactors\":[" t "]" }
       /^[012] / { printf "%s{\"from\":\"%s\",\"effectiveFrom\":\"%s\"%s%s%s%s}", (n++ ? "," : ""), $2, ($1 == 2 ? $2 : now), ($3 == "none" ? "" : ",\"costPerGBHour\":\"" $3 "\""),
       ($4 == "none" ? "" : ",\"costPerCardHour\":\"" $4 "\""), levels($5), ($6 == "?" ? ",\"currencyUnread\":true" : $6 == "units" ? "" : ",\"currency\":\"" $6 "\"") }' <<< "$1"
   }
   # restored: WANT as the status of the pool.
   restored() {
     local other=null
     if [[ "$WANT" == *clock* ]]; then other="{\"applied\":[$(as_status "${WANT#*clock}")]}"; fi
     echo "{\"appliedPricing\":[$(as_status "${WANT%clock*}")],\"pricingByServerClock\":$other}"
   }
   # put_prices <pool>: writes WANT where the controller keeps the prices it has applied. It never changes the currency of one that is there.
   put_prices() { oc patch $P "$1" --subresource=status --type=merge -p "{\"metadata\":{\"resourceVersion\":\"$VERSION\"},\"status\":$(restored)}" < /dev/null > /dev/null; }
   # question <pool>: what the administrator has to say before the pool can charge what it did, nothing when it can.
   question() {
     local other=
     if [[ "$WANT" == *' two'* ]]; then other=". It had prices in two currencies too, by two clocks that differed: where the older one of them was charged, your answer brings back only the prices of the clock with that currency in force"; fi
     if [[ "$WANT" == *';'* ]]; then echo "the currency of its price in force was not known, so an hour was charged by it only where that costs less than by the price before. Put back with a currency it counts in full from now on, also where it costs more. If that is right, run it again with the currency and :full, for example: bash restore-pools.sh $1=EUR:full, or $1=none:full for cost units. If not, take that price out of its settings and its applied prices in pools.txt, and in your Git tool, and run it again$other"; return; fi
     if [[ "$WANT" == *' first'* ]]; then echo "it had prices in two currencies, by two clocks that differed. $(choice "$1" "$SAID")"; return; fi
     if grep -q '^[12].*?$' <<< "$WANT"; then echo "the backup does not say the currency of its prices. Run it again with that currency, for example: bash restore-pools.sh $1=EUR, or $1=none for cost units$other"; return; fi
     other=$(awk '$1 == 0 { over[$2] } $1 == 1 { for (d in over) if (d > $2) print " " d; split("", over) }' <<< "$WANT" | sort -u | tr -d '\n')
     if [ -n "$other" ]; then echo "take the prices of these dates out of its settings in pools.txt, and in your Git tool, because an older one had replaced them, and run it again:$other"; fi
   }
   # The discounts of a team, in the form of the prices of a pool, so that plan reads them: the percent, and % for the second cost.
   OFF='go-template={{range .spec.discounts}}P {{.from}} {{.percent}} % -{{"\n"}}{{end}}{{with .status}}{{range .appliedDiscounts}}A {{.effectiveFrom}} {{.from}} {{.percent}} % - units{{"\n"}}{{end}}{{range $k, $v := .}}{{if eq $k "discountsByServerClock"}}S{{"\n"}}{{range $v.applied}}S {{.effectiveFrom}} {{.from}} {{.percent}} % - units{{"\n"}}{{end}}{{end}}{{end}}{{end}}'
   # had <discounts> <time> [all]: what a team has off at that time, the larger by the two clocks; with "all" what is to come too.
   had() {
     local NOW=$2
     { plan "$1" A units; if grep -q '^S' <<< "$1"; then plan "$1" S units; fi; } | awk -v all="${3-}" '
       $1 == 1 && $3 + 0 > most { most = $3 + 0 } all && $1 == 2 && !seen[$2]++ { later = later ", " $3 + 0 " % off from " $2 }
       END { print (most ? most " % off" : "nothing off") later }'
   }
   # discounted <team> <saved discounts> <its discounts>: when it had something else off than at the backup, each period since then.
   discounted() {
     local from=$END to was is all='' wrong=
     while read -r to; do
       if [ "$to" = on ]; then is=$(had "$3" "$NOW" all) was=$(had "$2" "$NOW" all) from="from now"
       else is=$(had "$(awk -v t="$from" 'NF == 1 || NF == 7 && $2 <= t' <<< "$3")" "$from") was=$(had "$2" "$from") from+=" to"; fi
       if [ "$is" = "$was" ]; then was="the same"; else wrong=1; fi
       all+="             $from $to: $is; at the backup $was"$'\n'
       from=$to
     done < <(awk -v end="$END" -v now="$NOW" 'NF > 1 && $2 > end && $2 < now { print $2 } END { print now; print "on" }' <<< "$2"$'\n'"$3" | sort -u)
     if [ -n "$wrong" ]; then echo "CHECK      team $1 did not have the discounts of the backup. All it had off since the backup:"; printf '%s' "$all"; fi
   }
   stay() { echo "STOPPED    pool $1 stays closed: $2"; echo "$1" >> stay-closed.txt; }
   : > lost-pools.txt; : > ready-pools.txt; : > stay-closed.txt
   while IFS=$'\t' read -r name uid saved status; do
     row=$(oc get $P "$name" -o go-template='{{.metadata.uid}} {{.metadata.generation}} {{.metadata.resourceVersion}} {{with .metadata.annotations}}{{index . "opengpuaas.io/restore"}}{{end}}' < /dev/null)
     read -r now generation version mark <<< "$row"
     spec=$(oc get $P "$name" -o jsonpath='{.spec}' < /dev/null)
     if [ -z "$status" ]; then status='{}'; fi
     if [ "$now" != "$uid" ] && { [ "$generation" = 1 ] || [ "$mark" = closed ]; }; then
       change "$name" "$version" '"closed"' '{"enabled":false}'
       printf '%s\t%s\t%s\n' "$name" "$saved" "$status" >> lost-pools.txt; echo "closed     pool $name"
       continue
     fi
     if [ "$spec" = "$saved" ]; then echo "same       pool $name"; else echo "DIFFERENT  pool $name: kept"; fi
     if [ "$now" != "$uid" ]; then
       back=$(saved "$name" "$saved" "$status" "$PRICES") pool=$(oc get $P "$name" -o "$PRICES" < /dev/null)
       had=$(prices "$back" '?') is=$(prices "$pool" '?')
       wanted "$name" "$back"
       if [ "$(bare "$is" | sed '/^0/d')" != "$(bare "$had" | sed '/^0/d')" ] && [ "$(bare "$is" | sed '/^0/d')" != "$(sed '/^0/d' <<< "$WANT")" ]; then echo "CHECK      pool $name, made again since the backup, does not charge the same"; show "at the backup" "$had"; show "now" "$is"; fi
       billed "$name" "$back" "$pool" "$KEPT"
     fi
   done < pools.txt
   while IFS=$'\t' read -r name saved status; do
     clock # once: a price that is written again counts from the same time
     look "$name" "$saved" "$status"
     other=$(awk '$1 == "P" && $2 !~ /^20[0-9-]+T[0-9:]+Z$/ { printf " %s", $2 }' <<< "$BACK")
     if [ -n "$other" ]; then stay "$name" "write these dates of pools.txt in UTC, as 2026-12-31T00:00:00Z, and run it again:$other"; continue; fi
     other=$(question "$name")
     if [ -n "$other" ]; then stay "$name" "$other"; show "at the backup" "$SAID"; continue; fi
     billed "$name" "$BACK" "$APPLIED"
     # First closed and no price in the settings, then the applied prices, then the settings: the controller must not see a price there
     # that is not applied, it would give it the currency of today. A price to come stays applied only with the settings, so the
     # applied prices are looked at again after them.
     put=
     for i in {1..10}; do
       if [ "$SPEC" != "$CLOSED" ] && { [ -n "$ITS" ] || [[ "$SPEC" == *'"enabled":true'* ]]; }; then change "$name" "$VERSION" '"closed"' '{"enabled":false,"pricing":null}' || sleep 1
       elif [ "$(sed '/^2/d' <<< "$IS")" != "$(sed '/^2/d' <<< "$WANT")" ]; then put_prices "$name" || sleep 1
       elif [ "$SPEC" != "$CLOSED" ]; then change "$name" "$VERSION" '"closed"' "$CLOSED" || sleep 1
       elif [ "$IS" != "$WANT" ]; then put_prices "$name" || sleep 1
       else put=1; break; fi
       look "$name" "$saved" "$status"
     done
     if [ -z "$put" ]; then stay "$name" "its settings or its prices do not stay as they were saved. Stop the tool that changes them, or correct the error shown, and run it again"; show "needed" "$WANT"; show "now" "$IS"; continue; fi
     printf '%s\t%s\t%s\n' "$name" "$saved" "$status" >> ready-pools.txt; echo "put back   pool $name"
   done < lost-pools.txt
   TEAMS=gputeams.opengpuaas.io stopped=
   while IFS=$'\t' read -r name uid saved status; do
     if [ -z "$status" ]; then status='{}'; fi
     clock
     back=$(saved "$name" "$saved" "$status" "$OFF" GPUTeam)
     spec=$(oc get $TEAMS "$name" --ignore-not-found -o jsonpath='{.spec}' < /dev/null)
     if [ "$spec" = "$saved" ]; then echo "same       team $name"
     elif [ -n "$spec" ]; then echo "DIFFERENT  team $name: kept"
     else
       other=$(awk '$1 == "P" && $2 !~ /^20[0-9-]+T[0-9:]+Z$/ { printf " %s", $2 }' <<< "$back")
       if [ -n "$other" ]; then stopped=1; echo "STOPPED    team $name is not added: write these dates of teams.txt in UTC, as 2026-12-31T00:00:00Z, and run it again:$other"; continue; fi
       was=$(had "$back" "$NOW" all) is=$(had "$(sed '/^[AS]/d' <<< "$back")" "$NOW" all)
       if [ "$is" != "$was" ]; then stopped=1; echo "STOPPED    team $name is not added: with its settings in teams.txt it would not have what it had off. Correct its discounts there, and in your Git tool, and run it again"
         echo "             at the backup: $was"; echo "             with its settings: $is"; continue; fi
       echo "{\"apiVersion\":\"opengpuaas.io/v1alpha1\",\"kind\":\"GPUTeam\",\"metadata\":{\"name\":\"$name\"},\"spec\":$saved}" | oc create --validate=strict -f - > /dev/null; echo "added      team $name"
     fi
     if [ "$(oc get $TEAMS "$name" -o jsonpath='{.metadata.uid}' < /dev/null)" = "$uid" ]; then continue; fi
     # Another object than at the backup: its discounts count from when the controller takes them over.
     for i in {1..30}; do
       its=$(oc get $TEAMS "$name" -o "$OFF" < /dev/null)
       if [[ "$its" != P* || "$its" == *$'\n'[AS]* ]]; then break; fi
       sleep 1
     done
     if [[ "$its" == P* && "$its" != *$'\n'[AS]* ]]; then stopped=1; echo "STOPPED    team $name: the controller does not take over its discounts. Find out why, and run it again"; continue; fi
     clock
     discounted "$name" "$back" "$its"
   done < teams.txt
   if [ -n "$stopped" ]; then echo "STOPPED: the pools it closed stay closed until these teams are right"; exit 1; fi
   oc get gpureservations.opengpuaas.io -A -o go-template='{{range .items}}{{.spec.pool}} {{.metadata.creationTimestamp}} {{.metadata.namespace}}/{{.metadata.name}}{{range .status.conditions}}{{if and (eq .type "Reserved") (eq .status "True")}} holds a GPU since {{.lastTransitionTime}}{{end}}{{end}}{{"\n"}}{{end}}' > reservations.txt
   while read -r pool created what; do
     if [[ "$created" > "$END" ]] && cut -f1 lost-pools.txt | grep -qxF "$pool"; then echo "CAME IN    pool $pool, $created, $what" | tee -a came-in.txt; fi
   done < reservations.txt
   while IFS=$'\t' read -r name saved status; do
     on=true; [[ "$saved" == *'"enabled":true'* ]] || on=false
     clock
     look "$name" "$saved" "$status"
     if [ "$SPEC" != "$CLOSED" ] || [ "$IS" != "$WANT" ] || ! change "$name" "$VERSION" null "{\"enabled\":$on}"; then stay "$name" "it was changed while this script ran. Run it again"; continue; fi
     echo "enabled=$on  pool $name"
   done < ready-pools.txt
   if [ -s stay-closed.txt ]; then echo "STOPPED: these pools stay closed: $(paste -sd ' ' stay-closed.txt)"; exit 1; fi
   echo "DONE"
   EOF
   ```

   ```sh
   bash restore-pools.sh
   ```

   It must end with "DONE". If it stops before, the pools it closed stay closed: nobody gets a new GPU there, and what runs goes on. Correct the error it shows and run it again; do not change these pools meanwhile, and stop a Git tool that applies them. "CAME IN" lines, also in `came-in.txt`, are reservations made in a lost pool since the backup. Some may have come in without a quota or a right check while the pool was open: look at each one.

   "STOPPED    team ..." keeps every closed pool closed, since its hours would cost something else than before. A team "is not added" when its settings do not say what it had off, for example because an edit of a discount already in force was ignored, or because an older date was added later. Correct its line in your copy of `teams.txt`, so that "with its settings" becomes what is shown "at the backup": change the percent of the date that was in force, put that entry back when it is missing, or take out a later one. `appliedDiscounts` in the same line has its date and percent. Do not give an entry another date, or add one with a new date: the script would take it for a discount of the backup. Keep the original file.

   "STOPPED ... stays closed" says what to do. Four cases need an answer from you:

   - **"the backup does not say the currency of its prices"**: the controller had not seen a price yet, or could not read the currency. Find the currency in the last export of **Usage and billing**, and check the prices shown "at the backup". Then name it for each such pool, for example `bash restore-pools.sh gpu-a=EUR gpu-b=none`; `none` is for cost units. The currency setting stays as it is.
   - **"the currency of its price in force was not known"**: until the controller can read the currency, such a price costs an hour only where that is less than by the price before it. "at the backup" shows both. A price that is put back with a currency counts in full, so a rise would cost more from the restore on. Choose one: when the new price is right from now on, run it again with the currency and `:full`, for example `bash restore-pools.sh gpu-a=EUR:full`. Or keep the price before: take the entry with the date of the new price out of the line of the pool in your copy of `pools.txt`, everywhere it is in that line, and out of your Git tool.
   - **"it had prices in two currencies"**: the currency was changed while two clocks differed. The line says what the product charged for a slice and for a whole card, and for a service level where a factor of 0 makes it free, and "at the backup" shows both prices, each with the time since when it counted. When one of the two lists has no price for a size, the product charges nothing for it. Otherwise it charges the lower price, and 0 is lower than any other amount, in any currency. It does not compare two amounts above 0 in two currencies: there it charged the older price. After a restore both would count from the same moment, so the script does not put such a pair back together; it puts both lists back without a question wherever the bill stays the same. The line names the currency that keeps the bill, or says that none does. Only the prices of the clock with that currency come back, for slices and for whole cards, those to come too; a price to come whose currency the backup does not say gets the one you name.
   - **"take the prices of these dates out of its settings"**: a price with an older date had replaced them. Take exactly these entries out of the line of the pool in your copy of `pools.txt`; keep the original file.

   "CHECK" says that running reservations are, or were, billed at other prices than those of the backup. Keep what the script shows, also when you run it again: a later run does not repeat the periods of a pool it has put back. When you gave an answer for a pool, give the same one each time: without it, a later run shows the hours since the restore as billed at other prices, and these are right at the prices you chose.

   - "was billed at other prices than those of the backup": something gave the new pool prices before the restore, for example a Git tool, and they had the currency of that day. Below it is each period, with the price that was billed and the one "at the backup" for that same period. In your billing system, correct the hours of each period to the price "at the backup" of that period, and leave those with "the same" as they are. An hour of a service level that is named costs the price times the number after "x", also where the prices of two clocks are compared; when only that number differs, correct only the hours of that level. Step 10 does not list these hours, because they have a price; but a period "billed no price" is in step 10, so correct it only there. "at the backup no price" says that the product charged nothing then: take these hours out of the bill, unless the price was in the settings only (step 10 names it as "NOT USED"): then decide which is right. "or ... where that costs less" is a price whose currency was not known: it was charged only where it is lower, for the size of that reservation, than the price before it. A price "in a currency that is not known" was not charged. Where "by the other clock" is shown too, there were two lists of prices. Find the price of each list for the size of that reservation: whole cards pay the card price when there is one, all else the GB price. When one list has no price for it, nothing was charged. Otherwise the lower one was charged, and 0 is lower than any other amount, in any currency. Only of two amounts above 0 in two currencies the older one was charged, that with the earlier time after "since", and the first one shown when both have the same time. "to the restore" is a period whose start the clock of the controller put later than now: look for its hours in the export. A lost pool has its saved prices again from the time where the last period ends.
   - "made again since the backup, does not charge the same": somebody has changed the new pool, so it is kept as it is, in service. Its running reservations are billed at the prices shown "now"; read two prices by two clocks as above. If these are wrong, add a new price from now on, and correct the hours before it in your billing system: those of the periods as above, and those since the script ran.
   - "team ... did not have the discounts of the backup": the team was lost for a while, or somebody made it again with other discounts. The hours of its reservations have a price, so step 10 does not list them. Below it is each period since the backup, with what the team had off and what it has off "at the backup" for that same period; when two clocks differed, the larger discount counts. In your billing system, correct the hours of each period to the discount "at the backup", and leave those with "the same" as they are. The first period begins at the backup, and the team was lost later: in the export for administrators, the hours that already show the discount of the backup in `discount_percent` are right. When the line "from now on" differs, the team is kept as somebody made it: add the right discount to it from now on, and correct the hours until then.
5. Add the records that had ended. It must say "DONE". Records that are in the cluster are kept as they are. `--validate=strict` stops the restore when this version does not know a field of the backup.

   ```sh
   oc create --validate=strict -f billing-records.yaml -l 'billing.opengpuaas.io/end-month!=open' > created.txt 2> refused.txt
   added=$(grep -c created created.txt) kept=$(grep -c AlreadyExists refused.txt) all=$(grep -vc '/end-month: open$' <(grep '/end-month: ' billing-records.yaml))
   grep -v AlreadyExists refused.txt
   if [ $((added + kept)) = "$all" ]; then echo "DONE: $added added, $kept kept"; else echo "STOPPED: $added added, $kept kept, of $all"; fi
   ```

6. Add the records that had not ended. First write this file, once:

   ```sh
   cat > restore-open.sh <<'EOF'
   set -euo pipefail
   R=gpuusagerecords.opengpuaas.io END=$(cat backup-time.txt) NOW=$(oc auth whoami -o jsonpath='{.metadata.creationTimestamp}')
   if [[ ! "$END" =~ ^20[0-9-]{8}T[0-9:]{8}Z$ || "$END" > "$NOW" ]]; then echo "STOPPED: the time of the backup, '$END', is wrong or later than now, $NOW"; exit 1; fi
   # All that decides an amount. An end is final: an interval without one can have ended since.
   INTERVALS='size {{.spec.memory}} {{or .spec.cards 0}}{{"\n"}}{{range .spec.intervals}}{{.start}} {{.team}} {{.organisation}} {{.level}} {{.kind}} {{.costPerGBHour}} {{.costPerCardHour}} {{.currency}} {{.levelFactor}} {{.discountPercent}} {{or .pausedCards 0}}{{"\n"}}{{if .end}}end {{.start}} {{.end}} {{.claimCreated}} {{.undated}} {{.wrongEnd}}{{"\n"}}{{end}}{{if .undated}}undated {{.start}}{{"\n"}}{{end}}{{end}}{{range .spec.overruns}}over {{.start}}{{"\n"}}{{end}}'
   by_hand() {
     echo "BY HAND  $rns/$rname: $1"
     oc create --dry-run=client -f one.json -o go-template='{{$r := .spec}}{{.spec.reservation.namespace}}/{{.spec.reservation.name}}: memory {{.spec.memory}}{{with .spec.cards}}, {{.}} whole cards{{end}}{{"\n"}}{{range .spec.intervals}}  {{.start}} to {{if .end}}{{.end}}{{else}}the backup{{end}}, team {{.team}}, price {{or .costPerGBHour "none"}} a GB-hour, {{or .costPerCardHour "none"}} a card-hour{{if or .costPerGBHour .costPerCardHour}}, in {{or .currency "cost units"}}{{end}}{{if .levelFactor}}, x {{.levelFactor}} for level {{.level}}{{end}}{{with .discountPercent}}, {{.}} % off{{end}}{{if .undated}}, NOT CHARGED: undated{{end}}{{if .wrongEnd}}, NOT CHARGED: wrong end{{end}}{{if and .pausedCards $r.cards}} PAUSED {{$r.memory}} {{$r.cards}} {{.pausedCards}}{{end}}{{"\n"}}{{end}}{{range .spec.overruns}}  NOT CHARGED after {{.possibleEnd}}: the hours that start {{.start}}{{"\n"}}{{end}}' |
       awk '# Cards whose billing was paused: the size without them.
         match($0, / PAUSED .*$/) { split(substr($0, RSTART + 1), p, " "); n = p[4] + 0 < p[3] + 0 ? p[3] - p[4] : 0; unit = p[2]; sub(/^[0-9.]+/, "", unit)
           $0 = substr($0, 1, RSTART - 1) ", ONLY FOR memory " p[2] / p[3] * n unit ", " n " whole cards" }
         { print }' >> by-hand.txt
   }
   : > by-hand.txt
   if ! grep -q '/end-month: open$' billing-records.yaml; then echo "DONE: the backup has no record that had not ended"; exit 0; fi
   oc create --dry-run=client -f billing-records.yaml -l billing.opengpuaas.io/end-month=open -o jsonpath='{@}{"\n"}' > open.txt
   while read -r record; do
     printf '%s\n' "$record" > one.json
     row=$(oc create --dry-run=client -f one.json -o go-template='{{.metadata.name}} {{.spec.reservation.namespace}} {{.spec.reservation.name}} {{len .spec.intervals}}{{range .spec.intervals}} {{.start}} {{if .end}}{{.end}}{{else}}open{{end}}{{end}}')
     read -r name rns rname n rest <<< "$row"
     start=$(echo "$rest" | awk '{print $(NF-1)}') last=$(echo "$rest" | awk '{print $NF}')
     # A record of this reservation is in the cluster: it is never touched.
     oc get $R "$name" -n opengpuaas --ignore-not-found -o go-template="$INTERVALS" < /dev/null > now.txt
     if [ -s now.txt ]; then
       oc create --dry-run=client -f one.json -o go-template="$INTERVALS" > saved.txt
       if grep -vxFf now.txt saved.txt > /dev/null; then by_hand "its record was written again and lacks hours of the backup, or has them with another price or size"; else echo "kept     $rns/$rname"; fi
       continue
     fi
     row=$(oc get gpureservations.opengpuaas.io "$rname" -n "$rns" --ignore-not-found -o go-template='{{.metadata.uid}}{{range .status.conditions}}{{if eq .type "Reserved"}} {{.status}} {{.lastTransitionTime}}{{end}}{{end}}' < /dev/null)
     read -r uid held since <<< "$row" || true
     if [ "$uid" != "$name" ]; then
       # The reservation is gone: the record is added already closed, at the time of the backup.
       i=$((n - 1)) close="" end=$last
       if [ "$last" = open ]; then
         end=$END; if [[ "$end" < "$start" ]]; then end=$start; fi
         close="{\"op\":\"add\",\"path\":\"/spec/intervals/$i/end\",\"value\":\"$end\"},{\"op\":\"add\",\"path\":\"/spec/intervals/$i/closeReason\",\"value\":\"Orphaned\"},"
       fi
       # The end month is that of the latest end: with a wrong clock it need not be the last one.
       latest=$( { printf '%s\n' $rest | awk 'NR % 2 == 0 && $0 != "open"'; echo "$end"; } | sort | tail -n 1)
       oc patch --local -f one.json --type=json -o json -p "[$close{\"op\":\"add\",\"path\":\"/spec/endReason\",\"value\":\"Orphaned\"},{\"op\":\"replace\",\"path\":\"/metadata/labels/billing.opengpuaas.io~1end-month\",\"value\":\"${latest:0:7}\"}]" > closed.json
       oc create --validate=strict -f closed.json > /dev/null
       echo "closed   $rns/$rname at $end, record $name"
     elif [ "$last" = open ] && { [ "$held" != True ] || [[ "$since" > "$END" ]]; }; then
       by_hand "it lost its GPU after the backup"
     else
       oc create --validate=strict -f one.json > /dev/null
       echo "added    $rns/$rname, record $name"
     fi
   done < open.txt
   echo "DONE"
   EOF
   ```

   Then run it. It must end with "DONE". If it stops before, correct the error it shows and run it again: what is done is kept.

   ```sh
   bash restore-open.sh
   ```

   Keep what it shows: the records it "added" or "closed". If you find later that the backup was the wrong one, leave these records as they are: they can hold new hours by then. Compare them with the right backup in the export of **Usage and billing**, and correct the amounts in your billing system.
7. Lines with "BY HAND" are reservations whose hours the cluster cannot get back without risk. `by-hand.txt` has their size and their hours up to the backup, with team, price and currency. Cost units are not money. Do not bill the hours it calls "NOT CHARGED": the product had set them aside. Where it shows two prices, whole cards pay the card price and all else the GB price, never both. An hour costs that price times the number after "x", less the "% off", when there are any. Bill the hours of a line with "ONLY FOR" for the size it shows, not for the whole reservation: the billing of the other cards was paused. In your billing system, take the hours **before** the time in `backup-time.txt` from `by-hand.txt`, and the hours **after** it from the export of **Usage and billing**. Never add both for the same hours: the export can show the whole hold again, at today's team and price. In the export, cut a row that began before that time.
8. Restart the controller, so that the metrics count the records:

   ```sh
   oc rollout restart deployment/opengpuaas-controller -n opengpuaas
   ```

9. Check the result. The first commands compare every ended record of the backup with the cluster and must say "ALL THERE". The last one must show only "kept" and "BY HAND" lines, then "DONE".

   ```sh
   FIELDS='{.metadata.name}{"\t"}{.metadata.labels}{"\t"}{.spec}{"\n"}'
   oc create --dry-run=client -f billing-records.yaml -l 'billing.opengpuaas.io/end-month!=open' -o jsonpath="$FIELDS" > saved-ended.txt &&
   oc get gpuusagerecords.opengpuaas.io -n opengpuaas -o jsonpath="{range .items[*]}$FIELDS{end}" > cluster.txt &&
   sort saved-ended.txt > a.txt && sort cluster.txt > b.txt && [ -z "$(comm -23 a.txt b.txt)" ] && echo "ALL THERE"
   bash restore-open.sh
   ```

10. Only when pools were lost: list the hours that have no price, because their pool had none for a while. It uses the prices the pool charged at the backup, each in its own currency. First write this file, once:

   ```sh
   cat > unpriced.sh <<'EOF'
   set -euo pipefail
   END=$(cat backup-time.txt) NOW=$(oc auth whoami -o jsonpath='{.metadata.creationTimestamp}')
   if [[ ! "$END" =~ ^20[0-9-]{8}T[0-9:]{8}Z$ || "$END" > "$NOW" ]]; then echo "STOPPED: the time of the backup, '$END', is wrong or later than now, '$NOW'"; exit 1; fi
   oc get gpupools.opengpuaas.io -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.uid}{"\n"}{end}' > pools-now.txt
   # Each pool that was lost (L: it is another object now) with its saved prices. A is a price as the
   # controller applied it, with its currency, S one by the other clock when the pool had two lists (N); P one of the settings: it
   # never charged anything by itself. U is a P that a list does not have.
   while IFS=$'\t' read -r name uid saved status; do
     if grep -qxF "$name"$'\t'"$uid" pools-now.txt; then continue; fi
     if [ -z "$status" ]; then status='{}'; fi
     echo "L $name"
     printf '{"apiVersion":"opengpuaas.io/v1alpha1","kind":"GPUPool","metadata":{"name":"%s"},"spec":%s,"status":%s}\n' "$name" "$saved" "$status" |
       oc create --dry-run=client -f - -o go-template='{{$n := .metadata.name}}{{with .status}}{{range .appliedPricing}}A {{$n}} {{.effectiveFrom}} {{.from}} {{or .costPerGBHour "none"}} {{or .costPerCardHour "none"}} {{if .currencyUnread}}?{{else}}{{or .currency "units"}}{{end}}{{range .levelFactors}} {{.level}}={{.factor}}{{end}}{{"\n"}}{{end}}{{range $k, $v := .}}{{if eq $k "pricingByServerClock"}}N {{$n}}{{"\n"}}{{range $v.applied}}S {{$n}} {{.effectiveFrom}} {{.from}} {{or .costPerGBHour "none"}} {{or .costPerCardHour "none"}} {{if .currencyUnread}}?{{else}}{{or .currency "units"}}{{end}}{{range .levelFactors}} {{.level}}={{.factor}}{{end}}{{"\n"}}{{end}}{{end}}{{end}}{{end}}{{range .spec.pricing}}P {{$n}} {{.from}} {{.from}} {{or .costPerGBHour "none"}} {{or .costPerCardHour "none"}} ?{{range .levelFactors}} {{.level}}={{.factor}}{{end}}{{"\n"}}{{end}}'
   done < pools.txt > applied.txt
   other=$(awk '$1 == "P" && $3 !~ /^20[0-9-]+T[0-9:]+Z$/ { printf " %s %s", $2, $3 }' applied.txt)
   if [ -n "$other" ]; then echo "STOPPED: write these dates of pools.txt in UTC, as 2026-12-31T00:00:00Z, and run it again:$other"; exit 1; fi
   awk '$1 != "P" { seen[$1, $2, $4]; if ($1 == "N") two[$2]; print; next }
     !(("A", $2, $4) in seen) || ($2 in two) && !(("S", $2, $4) in seen) { print "U", $2, $4, ($2 in two) && ((("A", $2, $4) in seen) || (("S", $2, $4) in seen)) }' applied.txt | LC_ALL=C sort -s -k 1,4 > prices.txt
   # The intervals without a price, but not those that are set aside.
   oc get gpuusagerecords.opengpuaas.io -n opengpuaas -o go-template='{{range .items}}{{$r := .spec}}{{range .spec.intervals}}{{$start := .start}}{{$no := or .costPerGBHour .costPerCardHour .undated .wrongEnd}}{{range $r.overruns}}{{if eq .start $start}}{{$no = true}}{{end}}{{end}}{{if not $no}}I {{$r.pool}} {{.start}} {{or .end "open"}} {{$r.reservation.namespace}}/{{$r.reservation.name}} {{.team}} {{$r.memory}} {{or $r.cards 0}} {{or .level "-"}} {{or .discountPercent "-"}} {{or .pausedCards 0}}{{"\n"}}{{end}}{{end}}{{end}}' > intervals.txt
   cat prices.txt intervals.txt | awk -v backup="$END" -v now="$NOW" '
     function sec(t, a, y, m) { split(t, a, /[-T:Z]/); y = a[1]; m = a[2] - 3; if (m < 0) { m += 12; y-- }
       return (365 * y + int(y / 4) - int(y / 100) + int(y / 400) + int((153 * m + 2) / 5) + a[3]) * 86400 + a[4] * 3600 + a[5] * 60 + a[6] }
     function gi(q, f) { f = q; sub(/^[0-9.]+/, "", f)
       return q * (f == "Ki" ? 2 ^ -20 : f == "Mi" ? 2 ^ -10 : f == "Gi" ? 1 : f == "Ti" ? 2 ^ 10 : f == "Pi" ? 2 ^ 20 : (f == "k" ? 1e3 : f == "M" ? 1e6 : f == "G" ? 1e9 : f == "T" ? 1e12 : f == "P" ? 1e15 : 1) / 2 ^ 30) }
     # As the product: a price whose currency was not known costs an hour only where that is less than by the price before, in the
     # currency of that one; with no price before, nothing. No price at all is the least.
     function settle(l, i, k, cost, least) {
       unread[l] = "~"
       for (i = 1; i <= n[l, $2]; i++) {
         cost = $8 > 0 && card[l, $2, i] != "none" ? $8 * card[l, $2, i] : gb[l, $2, i] != "none" ? gi($7) * gb[l, $2, i] : "none"
         if (cost != "none" && (l, $2, i, $9) in factor) cost *= factor[l, $2, i, $9]
         if (waits[l, $2, i]) {
           if (!k) { if (unread[l] == "~") unread[l] = from[l, $2, i]; continue }
           if (least == "none" || cost != "none" && cost + 0 >= least + 0) continue }
         least = cost; k++; at[l, k] = i; pay[l, k] = cost; since[l, k] = from[l, $2, i]; in_[l, k] = waits[l, $2, i] ? in_[l, k - 1] : unit[l, $2, i] }
       since[l, k + 1] = "~" }
     # As the product, of two lists: nothing where one of them has no price, else the lower amount, and 0 is lower than any other in
     # any currency; of two amounts above 0 in two currencies the older price.
     function lower(x, y, p, q) { p = pay["A", x]; q = pay["S", y]
       if (!x || !y || p == "none" || q == "none") return ""
       if (in_["A", x] != in_["S", y] && p + 0 > 0 && q + 0 > 0) return since["S", y] < since["A", x] ? "S" : "A"
       return q + 0 < p + 0 ? "S" : "A" }
     # why: what the list l has until e, x its price in force.
     function why(l, x, e) { return x ? (pay[l, x] == "none" ? "no price for this size" : "") : unread[l] < e ? "a price whose currency was not read, and none before it" : "no price" }
     $1 == "L" { lost[$2]; next }
     $1 == "N" { two[$2]; next }
     $1 == "U" { if ($3 < now) unused = unused "NOT USED  pool " $2 ": the price from " $3 ", because the controller had not applied it at the backup" ($4 ? " by one of its two clocks" : "") "\n"; next }
     $1 != "I" { i = ++n[$1, $2]; from[$1, $2, i] = $3; gb[$1, $2, i] = $5; card[$1, $2, i] = $6; waits[$1, $2, i] = $7 == "?"; unit[$1, $2, i] = $7 == "units" ? "cost units" : $7
       for (j = 8; j <= NF; j++) { split($j, f, "="); factor[$1, $2, i, f[1]] = f[2] }; next }
     !($2 in lost) { next }
     $8 > 0 && $11 > 0 { # cards whose billing was paused: the size without them
         if ($11 >= $8) next
         size = $7; sub(/^[0-9.]+/, "", size); $7 = $7 / $8 * ($8 - $11) size; $8 -= $11 }
     { a = $3 < backup ? backup : $3; b = $4 == "open" ? now : $4
       # The steps: from start[j] on, the price which[j] of the list by[j], "" for nothing, and why.
       settle("A"); since["S", 1] = "~"; if ($2 in two) settle("S")
       m = 1; start[1] = by[1] = ""; which[1] = x = y = 0; xs[1] = ys[1] = 0
       while ((d = since["A", x + 1] < since["S", y + 1] ? since["A", x + 1] : since["S", y + 1]) != "~") {
         while (since["A", x + 1] == d) x++
         while (since["S", y + 1] == d) y++
         l = $2 in two ? lower(x, y) : pay["A", x] == "none" ? "" : "A"; k = l == "A" ? x : l == "S" ? y : 0
         if (l == "" || by[m] != l || which[m] != k) { start[++m] = d; by[m] = l; which[m] = k; xs[m] = x; ys[m] = y } }
       for (j = 1; j <= m; j++) {
         l = by[j]; i = at[l, which[j]]; s = start[j] > a ? start[j] : a; e = j < m && start[j + 1] < b ? start[j + 1] : b
         if (s >= e) continue
         hours = sprintf("%s, team %s: %s to %s, %.4f hours", $5, $6, s, e, (sec(e) - sec(s)) / 3600)
         if (l == "") { what = why("A", xs[j], e); if ($2 in two) { if (what == "") what = why("S", ys[j], e); what = what ", by one of the two clocks at least" }
           print "NOT CHARGED  " hours ": the pool had " what; continue }
         if ($4 == "open" && e == now) { print "NOT YET  " $5 ": still without a price, pool " $2; wait = 1; continue }
         # As the product: whole cards pay the card price when there is one, all else the GB price; never both.
         if ($8 > 0 && card[l, $2, i] != "none") what = $8 " whole cards, saved price " card[l, $2, i] " a card-hour"
         else what = "memory " $7 ", saved price " gb[l, $2, i] " a GB-hour"
         if ((l, $2, i, $9) in factor) what = what ", x " factor[l, $2, i, $9] " for level " $9
         if ($10 != "-") what = what ", " $10 " % off"
         print "BY HAND  " hours ", " what ", in " in_[l, which[j]]
       } }
     END { printf "%s", unused; print wait ? "STOPPED: give these pools their price, or wait a minute, and run it again" : "DONE"; exit wait }' | tee unpriced.txt
   EOF
   ```

   ```sh
   bash unpriced.sh
   ```

   When it says "DONE", bill exactly these hours by hand, at the saved price and in the currency shown, and no others: from the end of each line on, the product bills the hold itself. A price whose currency was not known is listed only where it costs less than the price before it, in the currency of that one, as the product charges it. Do not bill the hours of a "NOT CHARGED" line: the product charged nothing for them, and the line says why. A price that nobody could read, with none before it, and a price that only the settings have do not prove what was owed; "NOT USED" names the second kind. The amount of a line is its hours times its whole cards, or its memory in Gi (one GB of the bill is 1 Gi), times the price, times the number after "x", less the "% off", when there are any. Cards whose billing was paused are already left out of it. A line shows the last discount in the record of the reservation. When step 4 named a period of that team, bill the hours of that period with the discount "at the backup", whatever the line shows. When step 4 named nothing and an `effectiveFrom` in `status.appliedDiscounts` of the `GPUTeam` lies inside the line, bill the hours before it with the discount in force before it. "NOT YET" can stay for a reservation with the warning `SplitsExhausted`: its record is full and takes no price any more, so bill its hours without a price by hand once it has ended. The export has the same hours as rows without a price. When the prices of a pool were stored by two clocks that differed, its lines are what the product charges by both: nothing where one of the two lists has no price for that size, else the lower price for that size and level, and 0 is lower than any other amount, in any currency; of two amounts above 0 in two currencies the one that counts since longer. Leave a line out when its row in the export says `impossible_hours` or `wrong_dates`.
11. Export the last closed month from **Usage and billing** and compare it with the file you kept. They differ only by reservations that were still held at the backup, and by the column `flag`: it says `not_checked` for a restored record, because the time its bill was closed is not kept. Its hours are charged as recorded. **A row that said `impossible_hours` in the file you kept can be charged now: leave it out in your billing system.** What the record itself says (undated, a wrong end, a finding kept in it) stays not charged.

   One hold can have several parts with a gap of time between them, when the clocks of two controllers differed. The hours of the gap belong to nobody. The restore keeps the parts as they are; do not join them or fill the gap in your billing system either.
12. On a new cluster, set the team, level and organisation labels of the namespaces now. Users can reserve again.

A large file takes time: about 1,000 ended records in 13 seconds on our test machine, and a few seconds for each record that had not ended.

**Not restored:**

- the hours after the last backup of a reservation that is gone: its record is closed at the time of the backup, and the report marks this end as estimated;
- a reservation that was made and ended after the last backup, when its record was lost: nothing shows it;
- the hours from the backup until a reservation lost its GPU, when it still exists and its record was lost: they are neither in `by-hand.txt` nor in the export;
- the moment of a change of team, organisation or service level between the backup and the restore, when the record was lost and added again: the new one counts from the restore, the hours before go to the old one. A new price counts from its own time;
- the reservations (users reserve again), the usage charts, and the change history of pools and teams.

### The policy parameters

`gpureservation-policy` reads the ConfigMap `opengpuaas-policy-params` in the application namespace and refuses every `GPUReservation` create in the cluster while it is missing, a cluster administrator's included (decision 67). Updates then pass it (decision 79): `gpureservation-static-policy`, with no parameters, still judges who removes a finalizer, decides a Lifetime request, sets Reclaim now or changes the requester, and the controller, with the last settings it read, holds any renewal it cannot bound. So the policy `policy-params-protection` refuses its deletion to everyone; only the namespace controller passes, when the whole namespace is deleted. Creating and changing it stays with whoever may update `gpureservation-policy`: the cluster administrator who runs `scripts/install.sh`, and the operator.

- **Watching it.** The controller serves `opengpuaas_policy_params_present` (1 present, 0 missing) and logs an error once when the ConfigMap goes missing. The optional alerts component (`deploy/components/alerts`) fires `OpenGPUaaSPolicyParamsMissing` (critical) on 0 for 5 minutes, and `OpenGPUaaSPolicyParamsUnknown` (warning) when no controller has served the series for 15 minutes, in which case the first alert cannot fire. Preflight check 24 (`scripts/preflight.sh --check policy-params`, no overlay needed, so it serves the operator's install too) fails when, once `gpureservation-policy` is bound, the ConfigMap or the binding of `policy-params-protection` or of `gpureservation-static-policy` is missing, or when the two bindings of `gpureservation-policy` do not read the same ConfigMap, creates with `Deny` and updates with `Allow`, and warns while the break-glass label below is set.
- **If it is missing.** With the operator, it re-creates the ConfigMap within seconds of its deletion. With the Kustomize route, nothing re-creates it: run `scripts/install.sh <overlay>` again, which re-creates it (its preflight only warns about the missing ConfigMap in that run). The controller deliberately does not re-create it: that would need the right to create any ConfigMap in the namespace, and a stolen controller token could then write the parameters, the identities the policies trust included.
- **Removing it on purpose (break-glass).** Whoever may change the parameters labels the ConfigMap, then deletes it: `oc -n <namespace> label configmap opengpuaas-policy-params opengpuaas.io/allow-delete=true`, then `oc -n <namespace> delete configmap opengpuaas-policy-params`. The bindings stay, so creates stay refused meanwhile and updates judged by `gpureservation-static-policy`. Remove the label if you change your mind (`opengpuaas.io/allow-delete-`); check 24 warns while it is set. With the operator, stop it first or delete the `OpenGPUaaS` (which uninstalls the application): otherwise it re-creates the ConfigMap at once. The operator has no pause switch, and OLM restores its Deployment as the ClusterServiceVersion describes it, so stopping it means removing its Subscription and ClusterServiceVersion. A re-created ConfigMap holds only the keys the operator owns: keys patched by hand (`reservationsPerNamespace`, `refusedReservationTTL`, `stopGracePeriod`, `waitingPerTeam`) are lost and must be set again.

### Reservation notifications

With an operator install, a cluster administrator who may patch the trusted install object sees in Settings the reservation notification choices, the expiry warning time and whether a webhook is set. Other administrators see a read-only card without these values. New reservation notices are off by default. Choose notices for expiry warnings, stop times, requests served or idle reservations. The maintenance warnings remain separate; they use the same webhook.

- `expiry_soon`: the reservation ends within the expiry warning time. A reservation shorter than that time gets it at once. A renewed or shortened reservation gets one for its new end, but at most one warning an hour, counted from its first try, also when it could not be delivered. A restart of the controller, or a change of its leader, can allow one more within the hour. An end that comes within that hour, or that already had its notice, gets no new one; the portal always shows the right end.
- `stop_time`: the pods still using the GPU of an ended reservation were stopped. Nothing is sent when no pod uses the GPU then, nor when the stop delay is as long as the grace period: the pods then stop when the reservation is deleted.
- `request_served`: a request that waited received its GPU.
- `idle_warning`: a reservation was found idle. Sent once, until the GPU is used again; not after the reservation's end. Switching it on later sends nothing for an idle time whose users were already warned.

Only that cluster administrator can review and make changes. Review changes opens a confirmation page for turning notices on or off. Webhook delivery requires a signing key. The portal shows only whether the webhook is set and never displays its URL.

With a Kustomize install, the portal shows read-only instructions. Known limit of 0.3: Settings then does not show which events are on, the expiry warning time or the result of the last test notice. Read the first two in the `opengpuaas-policy-params` ConfigMap, and the result in the events of that ConfigMap (`NotificationTestSucceeded` or `NotificationTestFailed`; Kubernetes keeps events for a limited time). Set the following keys in the `data` of that ConfigMap in your overlay's patch, then apply the overlay:

```yaml
notificationEvents: "expiry_soon,stop_time,request_served,idle_warning"
expiryNoticeHours: "24"
```

Choose only the events you want, comma-separated without spaces or duplicates. An empty string switches all off. The expiry warning can be set from 1 to 168 hours before expiry (24 by default). With the operator, the corresponding keys in the trusted install configuration are `spec.notifications.events` (a list of those event names) and `spec.notifications.expiryNoticeHours` (an integer). The controller reads the settings live.

Use the webhook Secret and install configuration described in [Maintenance warnings by webhook](#maintenance-warnings-by-webhook). Reservation and test notices require a signing key. Use a random key, for example from `openssl rand -hex 32`: a key someone can guess can be found from what the controller stores to recognise a tested configuration. Keep it private and configure receivers to verify `X-OpenGPUaaS-Signature` as described there before acting on a message.

Reservation notices are JSON (`Content-Type: application/json`). The fields are `version` (`v1`), `id` (opaque delivery identifier), `event` (one of the four names above), `team` and `pool` (exact routing names), `when` (RFC 3339 UTC), `count` (1) and `text` (a plain sentence). The timestamp means expiry, stop time, the time a waiting request received its GPU, or the start of the idle period, respectively. Route by the exact `team` value and display `text` as plain text, with link previews switched off: a pool or team name can look like a host name. No namespace, reservation name, user, price, card or node is included in reservation notices. Test notices contain only `version`, `id`, `event` (`test`) and `text`. The maintenance payload keeps its separate format. `X-OpenGPUaaS-Delivery` repeats `id`; keep ids 15 minutes and drop repeats. The portal remains the source of truth.

Pool and team names are sent as they are. They may hold letters, digits, spaces and `. - ( ) + _ / , & ' : # [ ]` with the long dashes; a notice with any other character, a link (`://`) or link markup is refused, counted, and told in a Warning event `ReservationWebhookFailed` on the GPUPool, which says whether the pool or the team name is the cause. A test notice names no pool, so "Test delivered" does not check the names. A pool without a display name or a single card model is sent as `unnamed pool`.

Before every try the controller reads the settings and the reservation again. A notice whose event was switched off, whose date has passed or whose reservation is gone, was renewed or shortened is not sent and counts as `withdrawn`; so does one replaced by a newer notice of the same reservation and event. When either cannot be read, the notice counts as `dropped`. At most 192 reservation notices wait, 64 of one team, the expiry warnings that wait for their hour included. The teams are served in turn, and a full queue takes a place from the team with the most waiting notices, so one team cannot make another lose its own. A notice that is not sent is not sent later; it stays in the portal.

The last recorded test notice is historical and does not verify the current configuration. A changed configuration can trigger a test notice. The controller records the current configuration before sending, so a restart or leader change does not repeat the attempt for the same configuration. A crash can lose the notice. Turning off all events is silent and clears the marker when observed. Enabling events again after that observation can trigger a new test notice. Changes between polls may be missed.

### After any MIG change

1. Reboot the node first when a card on it, or any card of a multi-card node, was switched in or out of MIG mode (one GPU that needs a reset can keep the driver from starting, so the node announces no GPU), then cut the layout and restart the driver's GPU plugin (install guide, "Cut a static MIG layout").
2. Check that every node publishes devices; a DEVICES column showing `<none>` (on a slice with no shared counters) is a node whose plugin pod needs a restart (preflight check 22 warns about it too; while the controller runs, such a GPU node gets a Warning event `NoDevicesPublished` and counts in `opengpuaas_nodes_without_devices`, also after a reboot where MIG Manager restored the layout):

   ```sh
   oc get resourceslices.resource.k8s.io -o custom-columns=NODE:.spec.nodeName,DRIVER:.spec.driver,POOL:.spec.pool.name,DEVICES:.spec.devices[*].name,COUNTERS:.spec.sharedCounters[*].name
   ```

3. Delete the pods that still hold a claim on a whole GPU that is gone (their owner recreates them):

   ```sh
   oc get events -A -o custom-columns=NAMESPACE:.metadata.namespace,POD:.involvedObject.name,MESSAGE:.message --no-headers | grep 'allocatable not found for device'
   oc -n <namespace> delete pod <pod>
   ```

### MIG layout lost after a reboot or preemption

On static MIG the slices are cut by an administrator on the node, and a MIG layout does not survive a node reboot or a preemption of the virtual machine. A GPU reset is not possible inside some cloud virtual machines, so enabling MIG on such a node needs a reboot too, and the layout must be cut again after it.

What the platform does when every slice of a card disappears, and the card returns with other devices or other device names:

- Each reservation on that card is flagged `DevicePublished=False` (message "the slice ... is no longer published by the driver"; Warning event `DeviceNotPublished`) and is shown as such on the Reservations and Pools pages. The reservation is not deleted, its claim is kept, nothing is placed again, and it keeps being counted.
- While the driver publishes no slice of the pool at all, or only part of its newest generation (a driver restarting), nothing is judged and a flag stays as it was; the flag appears when the driver publishes again without the device.
- It cannot be renewed: an extension of its duration is not applied, and the expiry it had stays.
- The pool's sizes and capacity follow what the driver publishes: while the card is gone it offers nothing, and the slices it returns with take new reservations.
- A reservation stays flagged when the card comes back with names, or memory behind a name, other than the one it holds. It turns `True` again only when the driver publishes its device again with the same memory.

What you do:

1. Cut the MIG layout again on the node (`nvidia-smi mig`), and let the driver republish. Reservations whose device is published again clear by themselves.
2. For a reservation whose device is not coming back, ask its team to reserve again, or delete it yourself from **Reservations** (Actions, **Delete...**; see "Delete or renew any reservation"). Until then it stays flagged and counted.
3. Cut the same layout as before when you can: the devices then keep their names and memory, and their reservations are not flagged.

### Controller flags (`cmd/controller`)

| Flag | Default | Meaning |
|---|---|---|
| `--metrics-bind-address` | `:8443` | Metrics endpoint; `0` turns it off. |
| `--metrics-secure` | `true` | HTTPS and a bearer token allowed to get `/metrics`; `false` serves plain HTTP, only on a loopback address. |
| `--metrics-cert-dir` | empty (base: `/etc/metrics/tls`) | Directory with `tls.crt` and `tls.key`, reloaded on change. Empty: a self-signed certificate (local runs only). |
| `--health-probe-bind-address` | `:8081` | `/healthz` and `/readyz`. |
| `--leader-elect` | `false` (the base sets `true`) | Leader election, so one replica is active. |
| `--leader-election-namespace` | empty (in-cluster namespace) | Namespace of the lease. |
| `--pools` | none | DeviceClass names a reservation may name. Empty: a warning at the start, no pool is offered, and what is held is still released. |
| `--product-attribute` | `productName` | Product-name device attribute. |
| `--card-attribute` | `parentUUID` | Parent-card device attribute. |
| `--type-attribute` | `type` | Device type attribute: `gpu` (whole card) or `mig` (slice). |
| `--parent-attribute` | `parentUUID` | Attribute naming the card of a MIG device. |
| `--driver-version-attribute`, `--cuda-version-attribute` | `driverVersion`, `cudaDriverVersion` | Attributes holding the driver and CUDA versions, shown per pool (informational). |
| `--allocation-pod-image` | none, required | Image of the short-lived allocation pod; the manifests pass the controller's own image. |
| `--allocation-pod-tolerations` | empty | Taint keys the allocation pod tolerates, for tainted GPU nodes; `controller-restrictions-pods` lists the same keys. |
| `--policy-params` | `opengpuaas/opengpuaas-policy-params` | Parameter ConfigMap (`namespace/name`): label keys, levels and their durations, idle settings, MIG mode. |
| `--packing` | `least-remaining` | `least-remaining` or `none`. |
| `--serialize-per-pool` | `true` | One placement at a time per pool. |
| `--serialize-timeout` | `5m` | Longest a request holds its pool. |
| `--position-attribute` | empty | Position-on-card attribute. |
| `--position-preference` | on if the attribute is set | Prefer the position that keeps larger shapes. |
| `--expiry-grace` | `72h` | Time from a reservation's end date to its deletion, `0` to `720h`. |
| `--expiry-stop-delay` | `24h` | Time from a reservation's end date to the stop of the pods that still use its claim, `0` to `720h`, at the latest the deletion. |
| `--release-stop-delay` | `15m` | Time from a release to the stop of the pods that still use the claim, `0` to `720h`. Set the same value on the portal. |
| `--activity-source` | `none` | Where GPU usage is read: `none`, `prometheus` or `simulated`. |
| `--activity-url` | `https://thanos-querier.openshift-monitoring.svc:9092` | The Prometheus querier of `--activity-source=prometheus`. |
| `--activity-namespace` | `nvidia-gpu-operator` | Namespace of the DCGM exporter. |
| `--activity-ca-file` | empty (the service CA) | CA of the querier's certificate. |
| `--activity-interval` | `1m` | Time between two reads of the activity source, 10s to 10m. |
| `--activity-uuid-attributes` | `parentUUID,uuid` | Device attributes giving a card's UUID as the monitoring names it. |
| `--activity-instance-attribute` | empty | Device attribute giving a slice's GPU instance id. Empty, or absent on a device (NVIDIA's driver publishes none): a MIG slice is matched by its profile when that profile is the only one of its kind on its card. |
| `--usage-history-step` | `5m` | Fine step of the usage histories (24 hours of 288 slots), 30s to 5m dividing an hour; shorter only on development clusters. |
| `--maintenance-webhook-dir` | empty (off) | Where the maintenance webhook Secret is mounted ("Maintenance warnings by webhook"). |

### Portal flags (`cmd/portal`)

| Flag | Default | Meaning |
|---|---|---|
| `--listen` | `127.0.0.1:8080` (base: `:8443` with TLS) | User listener, for the proxy only; loopback unless `--allow-non-loopback` and TLS are set. |
| `--allow-non-loopback` | `false` | Allow a non-loopback listener (needs the TLS files). |
| `--tls-cert-file`, `--tls-key-file` | empty | TLS 1.2+ certificate pair, reloaded on change. |
| `--health-probe-bind-address` | `:8081` | `/healthz` and `/readyz` only. |
| `--metrics-bind-address` | `127.0.0.1:8082` (base: `:8444` with TLS) | `/metrics` only; loopback unless the metrics TLS files are set. |
| `--metrics-tls-cert-file`, `--metrics-tls-key-file` | empty (base: `/etc/metrics/tls/tls.crt`, `tls.key`) | TLS pair of the metrics listener; with them every request needs a bearer token allowed to get `/metrics`. |
| `--token-header` | `X-Forwarded-Access-Token` | Header with the user's access token. |
| `--required-token-scopes` | the proxy's scopes | Scopes a scoped token must carry, exactly. |
| `--accept-bearer` | `false` | Accept `Authorization: Bearer` (tests only). |
| `--oauth-client` | `opengpuaas` | Only tokens of this client are accepted. |
| `--user-header` | `X-Forwarded-User` | Must match the token's user when present. |
| `--identity-cache-ttl` | `60s` (max 5m) | How long a token's identity is reused. |
| `--admin-cluster-role` | `opengpuaas-admin` | Role name reported at start; the check is on the marker permission. |
| `--sar-cache-ttl` | `30s` (max 5m) | How long access answers and namespace lists are reused. |
| `--namespace-concurrency` | `8` | Access reviews run at once. |
| `--request-timeout` | `15s` | Limit of the API calls of one request. |
| `--pools` | none | Same as the controller. |
| `--expiry-grace`, `--release-stop-delay` | `72h`, `15m` | Same as the controller; the Release page gives the stop date from `--release-stop-delay`, and the page of a cost says from `--expiry-grace` how long the GPU counts after the end date. |
| `--product-attribute`, `--card-attribute`, `--type-attribute`, `--parent-attribute`, `--driver-version-attribute`, `--cuda-version-attribute` | as the controller | Same as the controller. |
| `--policy-params` | `opengpuaas/opengpuaas-policy-params` | Read (never written) for the new-pools default and each level's Timed default and maximum. |
| `--public-url` | empty (base: from the ConfigMap `opengpuaas-portal-config`) | The portal's external URL, `https://host[:port]`. Writes are accepted only from this origin; without it writes are refused and reads keep working. |
| `--docs-url` | empty | https URL where the same user guide is published, linked from the Help page. Empty: no link; Help shows the guide embedded in the portal. |
