# Settings

<!-- part 47 -->

### Billing and reservation durations

A fresh 0.3 installation defaults to billing pause on and duration from the first GPU hold (`Reserved`). A cluster administrator can choose other settings with `spec.billing.pauseWhileCardUnhealthy: false` or `spec.reservations.durationFrom: Creation`. For a manifest installation, the equivalent policy parameters are `billingPauseWhileCardUnhealthy: "false"` and `reservationDurationFrom: Creation`. If a policy parameter map omits these keys, the fallback is billing pause off and duration from creation.

For a Timed request that has never held a GPU, the deadline while waiting is creation time plus duration. Under Reserved, the first hold starts the duration and level maximum, subject to maintenance limits. A reservation that already held a GPU keeps its end date when the setting changes. Settings shows the parameter values and commands when available; invalid values are flagged and the displayed fallback may differ from the controller's last valid value.

With the billing pause on, a card that becomes unhealthy during a reservation is not billed until it is healthy again. Of a reservation of several whole cards only the unhealthy ones are not billed. Turning the setting off affects reservations whose billing has not paused yet. Turning it on during a fault pauses the card from its fault, or from a later billing split. [Billing while a card is unhealthy](../admin-guide.md#billing-while-a-card-is-unhealthy) has the details and the exceptions.

### Idle release of Timed reservations

- A reservation whose GPU shows no activity for the idle threshold (4 hours by default) is flagged **Idle**, for its team and for the administrators.
- With idle release on (the default), an idle Timed reservation is released after the release delay (48 hours by default). Its users are warned before (the shorter of a day and half the delay). Using the GPU withdraws the release.
- Lifetime reservations are never released for being idle. While the activity cannot be measured, nothing is flagged or released.

**Without DCGM.** The activity comes from the NVIDIA DCGM exporter. Where it is not running (for example a card in static MIG, where the exporter finds no whole GPU to claim), pools, reservations, quotas, teams, placement, expiry, billing of reserved time and the Administration pages work as usual. What depends on the activity source is everything that measures use:

- the usage figures of a reservation (peak and average use, peak memory, last activity) and the size hint;
- the Idle condition and the Idle chip;
- idle release;
- the usage histories of reservations and cards, and the idle part of the capacity chart of each pool (Observe, Over time) and its idle share.

Without a source none of these is shown, and a release already scheduled is withdrawn with an event. If the source runs but stops answering, the usage is shown as **Unknown** (Idle condition Unknown, reason SourceUnavailable). In the charts of a pool, the memory held meanwhile is **no data**: it has its own band, "Held, no data", and there is no idle share when over half of what was held has none. An empty chart, "no data" or "–" never means that nothing was idle. **0 % is a measurement**: in the hours counted, no memory was found idle, which takes the idle threshold without activity. Hours recorded by an older version do not say what was measured, and the page says so. Without a source, and while it does not answer, an idle release never fires: nothing is released for inactivity while the usage is unknown, however long that lasts and however long the reservation has been idle before.

**DCGM on MIG cards.** The platform reads the series of dcgm-exporter 4.9 (GPU Operator 26.7.3: `DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO`, `DCGM_FI_DEV_FB_USED_BYTES`) and those of older exporters. NVIDIA's DRA driver does not say which GPU instance a MIG slice is, so the platform finds it by the slice's profile: a reservation on a slice whose profile is the only one of its kind on its card (on an all-balanced A100: the `3g.40gb` and the `2g.20gb`) is measured; one on a slice whose profile repeats on the card (the two `1g.10gb`) shows usage **Unknown** and is never released as idle. Prefer layouts with each profile once per card where idle release matters. The controller logs once, at info, every reservation whose usage turns unknown and why, and `opengpuaas_activity_devices_unmatched` counts their devices ([known-issues.md](../known-issues.md#the-exporters-49-series-and-mig-slices-without-a-gpu-instance-id)).

<!-- part 150 -->
### Turn idle release on or off and set its delay

1. Open **Settings** in the Administration menu, card **Idle reservations**. It shows the idle threshold, whether idle release is on, and its delay.
2. The portal never changes these settings. Copy the command shown under the value to change and have a cluster administrator run it.
3. The controller reads the new value at once. Turning idle release off withdraws every release already scheduled.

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

<!-- part 231 -->
### Where the settings live and who applies them

- **Pools and teams** (quotas, levels of pools, access, price weights) live in the `GPUPool` and `GPUTeam` objects. Administrators change them from the **Pools** and **Teams** pages; each change is recorded in the trail.
- **Namespace labels** (team, level, organisation) live on the namespaces. Cluster administrators set them, from the **Namespaces** page with their own rights or with `oc`.
- **Cluster settings** (label keys, service levels and their durations, idle threshold and release, MIG mode) live in the `OpenGPUaaS` object named `cluster`. The **Settings** page shows them and previews a change of label keys; a cluster administrator applies the command it shows. The portal never writes its own configuration, except the MIG mode, which a cluster administrator may also switch from **Settings** with his own rights ([Change the MIG mode](../admin-guide.md#change-the-mig-mode)).
- **The stop grace period** (`stopGracePeriod`) lives only in the policy parameter ConfigMap; see "Deletion after expiry".

<!-- part 607 -->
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
- `idle_warning`: a reservation was found idle.

Only that cluster administrator can review and make changes. Review changes opens a confirmation page for turning notices on or off. Webhook delivery requires a signing key. The portal shows only whether the webhook is set and never displays its URL.

With a Kustomize install, the portal shows read-only instructions. Known limit of 0.3: Settings then does not show which events are on, the expiry warning time or the result of the last test notice. Read the first two in the `opengpuaas-policy-params` ConfigMap, and the result in the events of that ConfigMap (`NotificationTestSucceeded` or `NotificationTestFailed`; Kubernetes keeps events for a limited time). Set the following keys in the `data` of that ConfigMap in your overlay's patch, then apply the overlay:

```yaml
notificationEvents: "expiry_soon,stop_time,request_served,idle_warning"
expiryNoticeHours: "24"
```

Choose only the events you want, comma-separated without spaces or duplicates. An empty string switches all off. The expiry warning can be set from 1 to 168 hours before expiry (24 by default). With the operator, the corresponding keys in the trusted install configuration are `spec.notifications.events` (a list of those event names) and `spec.notifications.expiryNoticeHours` (an integer). The controller reads the settings live.

Use the webhook Secret and install configuration described in [Maintenance warnings by webhook](../admin-guide.md#maintenance-warnings-by-webhook). Reservation and test notices require a signing key. Use a random key, for example from `openssl rand -hex 32`: a key someone can guess can be found from what the controller stores to recognise a tested configuration. Keep it private and configure receivers to verify `X-OpenGPUaaS-Signature` as described there before acting on a message.

Reservation notices are JSON (`Content-Type: application/json`). The fields are `version` (`v1`), `id` (opaque delivery identifier), `event` (one of the four names above), `team` and `pool` (exact routing names), `when` (RFC 3339 UTC), `count` (1) and `text` (a plain sentence). The timestamp means expiry, stop time, the time a waiting request received its GPU, or the start of the idle period, respectively. Route by the exact `team` value and display `text` as plain text, with link previews switched off: a pool or team name can look like a host name. No namespace, reservation name, user, price, card or node is included in reservation notices. Test notices contain only `version`, `id`, `event` (`test`) and `text`. The maintenance payload keeps its separate format. `X-OpenGPUaaS-Delivery` repeats `id`; keep ids 15 minutes and drop repeats. The portal remains the source of truth.

Pool and team names are sent as they are. They may hold letters, digits, spaces and `. - ( ) + _ / , & ' : # [ ]` with the long dashes; a notice with any other character, a link (`://`) or link markup is refused, counted, and told in a Warning event `ReservationWebhookFailed` on the GPUPool, which says whether the pool or the team name is the cause. A test notice names no pool, so "Test delivered" does not check the names. A pool without a display name or a single card model is sent as `unnamed pool`.

Before every try the controller reads the settings and the reservation again. A notice whose event was switched off, whose date has passed or whose reservation is gone, was renewed or shortened is not sent and counts as `withdrawn`; so does one replaced by a newer notice of the same reservation and event. When either cannot be read, the notice counts as `dropped`. At most 192 reservation notices wait, 64 of one team, the expiry warnings that wait for their hour included. The teams are served in turn, and a full queue takes a place from the team with the most waiting notices, so one team cannot make another lose its own. A notice that is not sent is not sent later; it stays in the portal.

The last recorded test notice is historical and does not verify the current configuration. A changed configuration can trigger a test notice. The controller records the current configuration before sending, so a restart or leader change does not repeat the attempt for the same configuration. A crash can lose the notice. Turning off all events is silent and clears the marker when observed. Enabling events again after that observation can trigger a new test notice. Changes between polls may be missed.
