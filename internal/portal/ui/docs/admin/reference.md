# Reference

<!-- part 70 -->
### What the platform never does

- It changes no node by itself. Two things that an administrator starts do change one: the switch **Managed by OpenGPUaaS** writes a label on the node, with the rights of who presses it; and with the setting `spec.unmanagedNodes.switchGPUStack` on (it is off by default) the controller turns MIG off on a node that was taken out, and back on when it returns, which can reboot the node. See [Nodes outside OpenGPUaaS](../admin-guide.md#nodes-outside-opengpuaas). It cuts no card of a pool in this release: that slice layout is changed outside the product.
- It never stops a running reservation because a rule changed. A lowered quota, level or maximum, a team switched off or a namespace that lost its team applies to new requests and extensions; what runs keeps running to its end date. The one exception is your own confirmed **Reclaim now** (below), never a rule.
- It never deploys the users' workloads, and never sets the team or level labels by itself.

<!-- part 238 -->
## Reference

The sections below give the details behind the tasks above.
<!-- part 407 -->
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

The platform Prometheus (`prometheus-k8s` in `openshift-monitoring`) scrapes both components every 30 seconds; the metrics are in the console under Observe, Metrics. How it is wired is in [Scraping and access](../admin-guide.md#scraping-and-access) below. Every metric carries its meaning in its `# HELP` line on `/metrics`. The alerts named below (among them label fence missing, history writes failed, sign-out list full, oldest waiting reservation, card unhealthy, and [the controller, the portal or the login stopped](../admin-guide.md#when-the-controller-the-portal-or-the-login-stops)) ship as two `PrometheusRule`s, the optional component `deploy/components/alerts`: include it from your overlay, and patch a threshold there (its `kustomization.yaml` shows how). The operator does not install it.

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
| `opengpuaas_policy_params_present` | 1 while the parameter ConfigMap `opengpuaas-policy-params` exists, 0 while it is missing (every reservation create is then refused); served by the leader only, once it has read it. The alerts component fires `OpenGPUaaSPolicyParamsMissing` on 0 for 5 minutes and `OpenGPUaaSPolicyParamsUnknown` when no series is served for 15 minutes; see [The policy parameters](../admin-guide.md#the-policy-parameters). |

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
- **What scrapes.** The ServiceMonitors `opengpuaas-controller` and `opengpuaas-portal` (in the application namespace) tell the platform Prometheus to scrape the two Services over HTTPS, verifying the certificate against the service CA (ConfigMap `openshift-service-ca.crt`) for the Service's DNS name, with its own ServiceAccount token. The platform Prometheus reads them because the namespace carries `openshift.io/cluster-monitoring=true` (the install step labels whatever namespace the overlay names), and finds their targets through the Role `prometheus-k8s` in the namespace (`get`, `list`, `watch` on `services`, `endpoints`, `pods` and `endpointslices.discovery.k8s.io`) bound to `openshift-monitoring/prometheus-k8s`, Red Hat's documented pattern for such a namespace; the install does not rely on cluster-wide reads that some clusters grant `prometheus-k8s`. The objects specific to the platform stack are in `deploy/base/monitoring`; an overlay that scrapes with another stack replaces them (see [install.md](../install.md#monitoring)). With the install option `user-workload-monitoring` (operator: `spec.monitoring.mode: UserWorkload`, decision 84) the user-workload Prometheus scrapes instead: the namespace carries no platform label, and the ServiceMonitors send the token of the Secret `opengpuaas-metrics-scraper-token`, of the ServiceAccount `opengpuaas-metrics-scraper`, whose only right is `get` on `/metrics` (of any endpoint that authorizes it with a SubjectAccessReview, the API server's included). The token does not expire; rotate it by deleting the Secret and running the install again (the operator re-creates it). With the operator, `MonitoringReady` is False with reason `UserWorkloadMonitoringDisabled` while user workload monitoring is not enabled.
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

No pod: check the Deployment's replicas and events. A pod that restarts: the second command shows why it stopped. A pod of the controller or the portal that is ready: monitoring cannot read it; see Observe, Targets in the console and [Scraping and access](../admin-guide.md#scraping-and-access).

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
- **If `SpecUntrusted` is true, or the condition `Deleting` is there,** change nothing to repair the login. Follow the [install guide](../install.md), "Check an existing `OpenGPUaaS`".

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
- **Metrics.** `/metrics` of both components over TLS, readable only with a token allowed to get `/metrics`, and reachable only from the platform Prometheus pods; see [Scraping and access](../admin-guide.md#scraping-and-access).
- **Pod security.** Restricted SCC for every pod, read-only root filesystem, no added capabilities, TLS inside the cluster, default-deny ingress, no secret in the repository.
- Full details, including the threat decisions behind them: [architecture.md](../architecture.md), section 9.

### Protecting the controller's token

The controller's ServiceAccount token is the one credential that can free a device under a running pod: the controller removes the `reservedFor` entries of pods that are gone, and an admission policy cannot see pods, so a stolen token could remove a live pod's entry and then release the claim (the product's claims only; an accepted residual risk, architecture.md, section 9). Guard it where it lives:

- **Who can obtain the token.** Only cluster administrators and platform components may, in the application namespace: exec into, attach to, port-forward to or add ephemeral containers to its pods; request a token for its ServiceAccounts (`serviceaccounts/token`) or impersonate them; create pods (a pod naming the controller's ServiceAccount mounts its token) or change them (`patch`, `update`: a new image in the controller's pod reads its token); create, read or watch Secrets; change its Deployments or ReplicaSets (the controller Deployment's ReplicaSet names the controller's ServiceAccount: a new image in its template and one more replica run a pod as the controller); `bind` roles or cluster roles, or `escalate` roles (with `create` on RoleBindings or Roles, these grant any of the rights above). Exec, attach and port-forward count by `get` as well as `create`: a WebSocket exec is authorised as `get`. Nobody else may impersonate users or groups cluster-wide (`users`, `groups` and OpenShift's `systemusers` and `systemgroups`, which give `system:admin` and `system:masters`, in the core group and in `user.openshift.io`), or hold `nodes/proxy`, the kubelet's exec on every node, and no RoleBinding there grants `admin` or `edit`. `scripts/preflight.sh` asks the API server who holds each of these rights and warns otherwise; it checks these rights only, not every role a site may define. It does not count two expected holders of `create` on pods, and of their other rights only the deployer's creation of workloads (below): the controller's own ServiceAccount (`opengpuaas-controller`), which creates the allocation pods and already has its token, and OpenShift's `deployer` ServiceAccount of the namespace, which the platform binds to `system:deployer` in every namespace. The deployer's token is as good as the controller's, since a pod it creates may run as the controller: protect it the same way. Excluding it hides no path the check covered, because any way to the deployer's token also gives the controller's directly; but a right limited by name to either ServiceAccount (`resourceNames`, such as a token request for `deployer` only) is not seen by the check. Creating workload resources that make pods in the namespace (Jobs, CronJobs, Deployments, DaemonSets, StatefulSets, ReplicaSets, ReplicationControllers, DeploymentConfigs) gives the token as well, since their pods may run as the controller: the check asks about these too. It does not count the deployer's (it already creates pods), but counts the controller's own, since a workload's pods would escape the fence on the controller's pods. Not asked: other kinds that run a pod under a ServiceAccount their creator names, such as Tekton TaskRuns and PipelineRuns, OpenShift Builds and BuildConfigs, and Knative Services; where these are installed, keep their creation in the application namespace with cluster administrators too.
- **No long-lived token.** The controller and portal pods mount the projected ServiceAccount token (`automountServiceAccountToken: true`, no token Secret). The kubelet refreshes it, but the API server may extend the life of such tokens to about a year (`--service-account-extend-token-expiration`), and a copy stays valid until its pod object is deleted, since it is bound to the pod: after a suspected theft, delete the controller pod (and the portal pod), which revokes the copies. No Secret of type `kubernetes.io/service-account-token` may exist for `opengpuaas-controller` or `opengpuaas-portal`; preflight warns about one, and it should be deleted.
- **Detect misuse in the audit log.** A thief writes to the API server directly, so nothing in the controller sees it: the API server's audit log is the detection. Alert on every `patch` or `update` of `resourceclaims/status` by `system:serviceaccount:<namespace>:opengpuaas-controller` that removes a `pods` entry from `status.reservedFor` and has no matching `StaleConsumerPruned` event (same claim and pod, within a minute), on every `create` of a `resourceclaims` by that identity whose controller owner reference names a `GPUReservation` UID that does not exist (`oc get gpureservations -A -o jsonpath='{.items[*].metadata.uid}'`: such a claim pins a device outside any reservation), and on any request by that identity whose `sourceIPs` is not the controller pod's IP (`oc -n <namespace> get pods -l app.kubernetes.io/component=controller -o wide`) or whose user agent is not the controller's. The IP changes when the pod is replaced: keep the rule's address current. Matching the whole pod network instead would miss a token used from another pod, the likely route. The first two rules read the request body (the removed entry, the owner reference), so they need the request bodies of the controller's writes: OpenShift's `Default` audit profile logs metadata only, which shows a `patch` of `resourceclaims/status` or a `create` of `resourceclaims` by the controller, as every legitimate prune and claim does, but not which entry it removed or which owner it named, and they never fire under it; a thief who execs into the controller pod defeats the address rule. Set `spec.audit.profile: WriteRequestBodies` on `apiservers.config.openshift.io/cluster`, or add a `spec.audit.customRules` entry for the group `system:serviceaccounts:<namespace>` with the profile `WriteRequestBodies` (the first entry whose group holds the controller's ServiceAccount decides, so place it before any broader one); preflight warns when the controller's writes are logged without bodies.
- **The controller's own prunes.** Each prune the controller makes is a Normal event `StaleConsumerPruned` on the reservation, naming the pods and the claim, and counts in `opengpuaas_claim_stale_consumers_pruned_total{pool}`. These record legitimate prunes of pods that are gone: every reservation prunes at least its allocation pod's entry once, and each finished user pod adds one. They are the trail the audit-log rule above compares with; they cannot show a stolen token's writes.

<!-- part 649 -->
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
