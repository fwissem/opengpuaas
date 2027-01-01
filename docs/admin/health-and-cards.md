# Health and cards

<!-- part 119 -->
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
- **On**: once the last reservation has ended, OpenGPUaaS turns MIG off and offers the whole GPUs of the node. On some clouds this needs one reboot of the node. Wait until the node says, for example, "Not managed - 4 whole GPUs for other applications". Before you turn the setting on, prepare the cluster as the [install guide](../install.md) says under "Nodes outside OpenGPUaaS: the GPU stack switch". **Turning it on also changes the nodes that are already outside. The reboot stops every pod on the node, also those without a GPU.**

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

Without the portal it is a label of the node: see [The same from the portal, the API and Git](../admin-guide.md#the-same-from-the-portal-the-api-and-git), also for the checks that you then make yourself.

<!-- part 220 -->
### What each alert means and what to do

- **Mode mismatch** (Pools): the cards of the pool publish another MIG mode than the one set. New reservations in the pool wait. Align the setting with the cards, or the cards with the setting: see [Change the MIG mode](../admin-guide.md#change-the-mig-mode).
- **Waiting** (Reservations, the user's My reservations; the chip "Waiting" and the place, for example "position 3", best effort): a reservation found no free device of its size and is on the waiting list of its pool and size. The oldest reservation of the list that fits is placed first; nothing is evicted and nothing has a priority. With the 0.3 default (`reservationDurationFrom: Reserved`), the duration of a reservation counts from its first GPU, but a request still waiting expires at its creation plus its duration. With `Creation`, the time it waits counts too. A reservation that held a GPU before keeps the end date it had. The metrics `opengpuaas_waiting_list_length` and `opengpuaas_waiting_list_oldest_seconds` show the lists. A list that does not move needs capacity (see Pool full).
- **Pool full** (users read "Pool X is full, contact the administrator."): no slice of a size is free. See **Pools and cards** (each pool's cards, free slices and holders) for what holds the cards; free or add capacity, or ask users to release what they do not use.
- **Over quota** (Teams): the team holds more than its quota in a pool, usually after the quota was lowered. Nothing running is stopped; new requests and extensions of the team are refused until its use is under the limit. Raise the quota or let reservations end.
- **No level** (Namespaces, and the user's My reservations): the namespace has a team but no configured level, so it gets no GPU. Set its level.
- **Card unhealthy** (Reservations, the user's My reservations; "Unhealthy: <reason>" on the card in Free GPUs and Pools and cards): the driver reports the card faulty (memory errors, off the bus, another fault), or publishes no device of the card at all any more. The card takes no new reservation; the reservations on it keep running (unless the driver's taint has effect `NoExecute`: Kubernetes then evicts their pods), are counted until deleted, and cannot be renewed. The unhealthy card is normally not billed (see [Billing while a card is unhealthy](../admin-guide.md#billing-while-a-card-is-unhealthy)). Ask the team to reserve again for a healthy card and delete the old reservation; have the card repaired. When the driver reports it healthy again the alert clears by itself (see "Card health" below). A slice that disappears while its card stays published (a re-cut) is not this alert: its reservation says only that the slice is no longer published.
- **Maintenance scheduled / In maintenance** (Reservations, the user's My reservations; "Maintenance from <date>" on the card in Free GPUs and Pools and cards): the reservation holds a card you put in maintenance and runs past the date. It keeps running; ask the team to release it before the date or reserve again on another card (the Pools page's text to copy). "In maintenance" means the date has passed and it still runs: the metric `opengpuaas_reservations_on_maintenance_cards{state="started"}` counts these (not those being deleted). A reservation that ended exactly at the date is Expired and still holds its card during the expiry grace: it shows "In maintenance" and counts as started until it is deleted, which is why the date is best set one grace before the work.
- **Sharing not safe** (Pools): slices of the pool could be shared between teams on a card that is not cut by MIG. Only MIG slices may be shared; fix the cards or the pool, see the install guide's preflight checks.

<!-- part 355 -->
## Card health

The DRA driver reports a faulty card with a taint of effect `NoSchedule` or `NoExecute` on a device in its ResourceSlice; the platform only reads it and never taints, drains or deletes anything. One tainted device makes the whole card unhealthy, with the reason from the taint (`memoryErrors`: "memory errors", `offBus`: "off the bus", anything else: "a fault the driver reports"). The taint is kept by the API server only with the `DRADeviceTaints` feature gate on; without it a faulty card is seen only when the driver stops publishing it.

- **The card leaves its pool.** No new reservation lands on any of its slices, whole-card reservations included: the claims rule the card out when its devices carry the card attribute. A request that only that card could take waits with "Pool X is full, contact the administrator.", followed by the figures, for example `(1 of 4 in use, 2 on unhealthy cards)`, and that it waits for a release or a repair. The Free GPUs and Pools and cards pages show "Unhealthy: <reason>" on the card. `GPUPool.status.unhealthyCards` counts such cards and the condition `CardsHealthy` names up to five.
- **The alert "Card unhealthy".** A reservation holding a slice of the card is told: My reservations and the Reservations page show the chip "Card unhealthy" and the message (condition `CardHealthy=False`, reason `MemoryErrors`, `OffBus`, `Other`, with the Warning event `CardUnhealthy`; or `Gone` when the driver publishes no device of the card any more, as for a card off the bus, without a second event). It keeps running and is counted until it is deleted, and it cannot be renewed or extended while the card is unhealthy. With the billing pause on (the 0.3 default) the unhealthy card is normally not billed until it is healthy again: see [Billing while a card is unhealthy](../admin-guide.md#billing-while-a-card-is-unhealthy). For a reservation of several whole cards the message names each unhealthy card and says how many are billed, with one event each time their number changes. Tell the team to reserve again for a healthy card and delete the old reservation: while the pause lasts the unhealthy card is not billed, even if its pods still run. When the driver drops the taint and the reservation's slice is published, the condition turns `True` (`Recovered`, Normal event `CardRecovered`) and renewals are allowed again.
- **`NoExecute`.** With that effect Kubernetes itself evicts the pods that use the card; the platform cannot prevent it, says so in the reservation's message, and keeps the reservation with its condition until deleted.
- **A slice no longer published while its card stays** ("a re-cut or a card fault"): `DevicePublished=False` alone, as after a re-cut, never "Card unhealthy".
- **Not a guard on its own.** The driver keeps no health state across a restart of its kubelet plugin: a faulty GPU is announced healthy again until its next XID error, so a restart clears "Card unhealthy" too early. Back it with your own monitoring of XID errors, and recheck the cards after any plugin restart ([known-issues.md](../known-issues.md#a-faulty-gpu-is-announced-healthy-after-a-plugin-restart)).

<!-- part 615 -->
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
