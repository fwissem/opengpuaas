# Known issues of NVIDIA's DRA stack

OpenGPUaaS offers the devices NVIDIA's DRA driver publishes, on a cluster that usually runs the NVIDIA GPU Operator. Some open issues of those projects change what you see on a static MIG cluster. This page lists them, with the link to each, what happens, and what to do on the OpenGPUaaS side. It is a snapshot: the upstream state was checked on 7 December 2026 and moves on. Open the link before you act.

Repositories: the DRA driver is `kubernetes-sigs/dra-driver-nvidia-gpu` ("the driver" below), the operator is `NVIDIA/gpu-operator`, the metrics exporter is `NVIDIA/dcgm-exporter`.

"The classic route" is the GPU Operator's ClusterPolicy install: MIG Manager cuts the layout from a node label, with the classic DCGM exporter and validator, and the DRA driver installed beside it. "GPUCluster" is the operator's newer DRA install. The two never run together.

**State on 7 December 2026.** Open: driver 1580, 1652, 1575, 1562, 1641, 1594, 1595, 1593, 1456; dcgm-exporter 780; cloud-native-docs 526. Closed upstream: driver 1454 (fixed by a merged change that picks the compute instance with the most multiprocessors, closed 6 October 2026), driver 883 (closed 7 May 2026), driver 1008 (closed; the same symptom is open again as 1575), dcgm-exporter 714 (closed 3 December 2026, "fixed in 4.9.0"). No state changed between 6 and 7 December.

## The tested and recommended setup for static MIG

Use the classic route: the GPU Operator's ClusterPolicy install, with MIG Manager cutting the layout from the node label `nvidia.com/mig.config`, the classic DCGM exporter and validator, the device plugin off, and the DRA driver installed from its own Helm chart. It was tested on the lab A100 80GB (phase H 7 Dec 2026 and the final campaign 11 Dec 2026), with OpenShift 4.22, GPU Operator 26.7.3 and DRA driver 0.5.1.

Why, on the GPUCluster route of GPU Operator 26.7:

- The DCGM exporter and the validator stay `Pending` in MIG mode (driver [#1580](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/1580), below).
- There is no MIG Manager: the layout is cut by hand and is lost at each reboot or preemption.
- The GPUCluster reports not ready for as long as MIG is on.

Both routes work for reservations: slices are offered, reserved, released and expired the same way. What you lose on GPUCluster is the activity source. Without a working DCGM exporter there are no usage figures, so the activity columns show "usage unknown" and idle release never fires. A standalone `dcgm-exporter` without claims brings the figures back (see the first item below), but the GPUCluster stays not ready.

Three points on the classic route:

- **One reboot on GCP.** A cloud VM that cannot reset a GPU needs `WITH_REBOOT=true` for MIG Manager; the first switch to MIG mode reboots the node once.
- **Restart the DRA plugin.** After every layout change and after every node reboot, restart the driver's kubelet plugin pod of the node. It starts before MIG Manager has cut the layout, publishes an empty ResourceSlice and does not republish (13 minutes observed). See [Empty ResourceSlice on a new node](#empty-resourceslice-on-a-new-node).
- **Labels arrive late.** The `nvidia.com/mig.capable` label comes from NFD a few minutes after the node joins; MIG Manager is scheduled only then.

GPUCluster will be re-tested in a later version; this page changes if the upstream state does.

## Static MIG: known upstream issues and what to do

Static MIG is the supported mode. A cluster administrator cuts each card's layout outside OpenGPUaaS (install guide, [Cut a static MIG layout](install.md#cut-a-static-mig-layout)), and the driver publishes it. The items below are in the order a cluster meets them.

### DCGM exporter and validator stay Pending on a MIG card

- Upstream: driver [#1580](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/1580) (open); the GPU Operator 26.7 release notes list it as a known issue; documentation change [cloud-native-docs#526](https://github.com/NVIDIA/cloud-native-docs/issues/526) (open).
- What happens: with GPUCluster, the DCGM exporter and the DRA validator hold admin-access claims on `gpu.nvidia.com` (the whole GPU). A card in MIG mode publishes no whole GPU, so both stay Pending, and admin access on MIG devices is refused when the driver prepares them. There are no GPU metrics.
- What to do: use the classic route (test it on your cluster first, see [The layout is cut by hand](#the-layout-is-cut-by-hand-and-is-lost-after-a-reboot-or-preemption)), or run a standalone `dcgm-exporter` without claims. Upstream proposes a tainted whole-GPU device for admin claims; follow #1580. OpenGPUaaS runs without metrics: usage, the activity columns and idle release are unavailable until the exporter works (admin guide, [Turn idle release on or off](admin-guide.md#turn-idle-release-on-or-off-and-set-its-delay): with usage unknown, nothing is released as idle). How to point the platform at the exporter is in the install guide, "Monitoring".
- Seen on the lab (7 December 2026, A100, GPU Operator 26.7.3, DRA driver 0.5.1): both ways work. On the classic route the exporter and validator run in static MIG and serve a series per GPU instance; with GPUCluster, a standalone `dcgm-exporter` (no claim, privileged) serves the same series, but its namespace also needs a Role that lets the platform Prometheus scrape it, and the GPUCluster stays not ready. What the platform then reads is in the next item.

### The exporter's 4.9 series and MIG slices without a GPU instance id

- Upstream: dcgm-exporter 4.9 (shipped with GPU Operator 26.7.3) renamed two series; the DRA driver publishes no GPU instance id on a MIG device (only `uuid`, `parentUUID` and `profile`). No issue filed yet.
- What happens: the exporter serves `DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO` (was `DCGM_FI_PROF_GR_ENGINE_ACTIVE`) and `DCGM_FI_DEV_FB_USED_BYTES` (bytes; was `DCGM_FI_DEV_FB_USED`, MiB). Each GPU instance is named by its card (`UUID`), its id (`GPU_I_ID`) and its profile (`GPU_I_PROFILE`); no label carries the MIG device's own UUID. The id follows the order the instances were created: the same all-balanced layout got ids 2, 3, 9 and 10 when cut by hand and 1, 5, 13 and 14 when MIG Manager cut it, so it cannot be computed from the device name.
- What OpenGPUaaS does: it reads both names (the 4.9 one first, never a device twice) and converts the bytes. It matches a MIG slice to its GPU instance by profile when that profile is the only one of its kind on the card and the card shows the same profiles in the slices and in the exporter's series; a reservation on such a slice gets usage figures and idle release. Two slices of one profile on a card (the two `1g.10gb` of an all-balanced A100) cannot be told apart: their reservations stay "usage unknown" and are never released as idle. The controller logs once, at info, each reservation whose usage turns unknown and why, and `opengpuaas_activity_devices_unmatched` counts their devices.
- What to do: nothing for the names. For idle release on every slice, prefer layouts where each profile appears once per card, or wait for a GPU instance attribute from the driver; if a later driver publishes one, set `--activity-instance-attribute` to its name. A recording-rule bridge that renames the series and maps instances to MIG UUIDs (with `nvidia-smi mig -lgi` on the node) worked on the lab but must be re-run after every re-cut: not a supported setup.

### A card cut all `1g.10gb` has no usage figures and no idle release

- Upstream: the DRA driver 0.5.1 (the same missing GPU instance id as in the previous item). No issue filed yet.
- What you see: the reservations of a card cut into slices of one profile only (seven `1g.10gb` on an A100 80GB) show "usage unknown" and are never released as idle. The final campaign (11 December 2026) saw it on the lab.
- Why: the driver publishes no GPU instance id, and the profile is not unique on that card, so the controller cannot tell which slice is which. The classic DCGM exporter does publish a series per slice.
- What to do: nothing in 0.2, there is no fix. Use idle release only on layouts where each profile appears once per card, or release such reservations by hand.

### After a node reboot the DRA plugin publishes no slice until it is restarted

- Upstream: driver [#1575](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/1575) (the same symptom as "Empty ResourceSlice on a new node" below). The question to NVIDIA is open: should the plugin enumerate again when MIG Manager restores the layout?
- What you see, on the classic route: after the node reboots, the DRA kubelet plugin starts before MIG Manager has cut the layout again. It publishes 0 slices and does not enumerate again. Reservations on that node stay `Reserved` with `DevicePublished` False, the node gets the event `NoDevicesPublished`, and `opengpuaas_nodes_without_devices` is above 0. In the final campaign the node published nothing for about 12 minutes after the reboot.
- What to do, once `nvidia.com/mig.config.state` is `success` on the node again, restart the plugin of that node (the names are those of the lab install; check yours with the first command):

  ```sh
  oc -n nvidia-dra-driver-gpu get pods -o wide --field-selector spec.nodeName=<node> | grep kubelet-plugin
  oc -n nvidia-dra-driver-gpu delete pod <the kubelet-plugin pod of the node>
  ```

  To restart the plugin on every node instead: `oc -n nvidia-dra-driver-gpu rollout restart daemonset/dra-driver-nvidia-gpu-kubelet-plugin`. Where the GPU Operator installs the driver itself, the namespace is `nvidia-gpu-operator` and the DaemonSet `nvidia-dra-driver-kubelet-plugin`. The reservations turn `DevicePublished` True when the slices are back. No fix in 0.2.

### Pods keep a claim on a device that is gone

- Upstream: the same root as the item above (#1580).
- What happens: pods created before a MIG cut keep a claim on the whole GPU that vanished (`gpu-0`). They fail with "allocatable not found for device gpu-0", and nothing recreates them.
- What to do: after any MIG change, delete the pods that still hold such a claim, so that their owner recreates them with a fresh claim. Find them from the events:

  ```sh
  oc get events -A -o custom-columns=NAMESPACE:.metadata.namespace,POD:.involvedObject.name,MESSAGE:.message --no-headers | grep 'allocatable not found for device'
  oc -n <namespace> delete pod <pod>
  ```

  A pod with no owner (created by hand) is not recreated: create it again. This step is also in the admin guide, "Operations".

### The layout is cut by hand, and is lost after a reboot or preemption

- Upstream: NVIDIA's installation documentation. GPUCluster or ClusterPolicy, never both; MIG Manager is managed only by ClusterPolicy; the DRA page does not say how a static layout is configured. "ClusterPolicy and a separate DRA driver" is the older standalone setup, and its support on OpenShift with GPU Operator 26.7 is not confirmed.
- What happens: with GPUCluster there is no MIG Manager, so the layout is cut by hand and does not survive a reboot or a preemption of the node.
- What to do: cut the layout again after every reboot (admin guide, "MIG layout lost after a reboot or preemption"). OpenGPUaaS keeps the reservations of a vanished slice, flags them `DevicePublished=False` and counts them until their owner or an administrator deletes them. The classic route, where MIG Manager re-applies the layout from the node label, is the fix; test it on your cluster before you rely on it.
- Seen on the lab (7 December 2026, OpenShift 4.22, GPU Operator 26.7.3, DRA driver 0.5.1): the classic route with the DRA driver installed beside it works. MIG Manager cuts the layout from `nvidia.com/mig.config=<layout>` (`nvidia.com/mig.config.state=success`), and after a reboot it re-applies the layout by itself, with the same GPU instance ids. On cloud VMs that cannot reset a GPU, MIG Manager needs `WITH_REBOOT=true` (the first switch to MIG mode reboots the node once). After every cut, restart the DRA kubelet plugin pod of the node so that it publishes the new layout; after a reboot it is needed too, see [Empty ResourceSlice on a new node](#empty-resourceslice-on-a-new-node).

### The GPU Operator's templates are refused by the platform's claim policy

- Upstream: the GPU Operator on GPUCluster re-applies its ResourceClaimTemplates at every reconcile.
- What happens: if `gpu.nvidia.com` is a pool, the platform's template policy refuses them and GPUCluster goes `ReconcileFailed`; a cluster administrator's delete is refused too. This was a defect of the platform's configuration, not of NVIDIA's.
- What to do: list `gpu.nvidia.com`, `mig.nvidia.com` and `vfio.gpu.nvidia.com` as protected classes, never as pools. The policy then lets the operator's admin-access templates through, and a cluster administrator can always delete a stuck claim or template. See the admin guide, [Protected classes](admin-guide.md#protected-classes), and the install guide, "Prerequisites".

### The operator recreates its three DeviceClasses

- Upstream: the GPU Operator recreates `gpu.nvidia.com`, `mig.nvidia.com` and `vfio.gpu.nvidia.com`, with no switch to stop it.
- What happens: they cannot be deleted. With several card models `mig.nvidia.com` mixes them, so it cannot be a pool of one model.
- What to do: the same protected classes. Pools are one DeviceClass per card model, pinned to the driver (admin guide, [Protected classes](admin-guide.md#protected-classes)). A protected class is never offered by any page.

### MIG profile `1g.67gb` on a B300

- Upstream: driver [#1454](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/1454), closed on 6 October 2026 after a merged change to the compute-instance choice.
- What happens: on a B300 with OpenShift 4.22, the profile `1g.67gb` gave the container 18 multiprocessors while the ResourceSlice announced 30.
- What to do: the fix is in a newer driver than the one that showed it; upgrade the driver first. Not seen by this project (no B300 was available). If a B300 stays on a driver without the fix, OpenGPUaaS has no per-profile switch: sizes come only from the ResourceSlices the driver publishes, never from a list the portal keeps. Keep `1g.67gb` from being offered in one of two ways that work today:
  - Cut the card's layout without `1g.67gb` (install guide, [Cut a static MIG layout](install.md#cut-a-static-mig-layout)). The driver then publishes no such slice, and no page or request offers that size. Reservations already on a `1g.67gb` slice keep it until they end.
  - Or mark the card for whole-card use (admin guide, [Whole-card marking](admin-guide.md#whole-card-marking): the Pools page, "Cards reserved for whole-card use"). A marked card offers only its full-card size, so none of its slices is offered. No rollout is needed.

  Either way, compare the multiprocessor count a pod sees with the slice's before you offer `1g.67gb` again.

### One GPU that needs a reset stops the node's driver

- Upstream: driver [#1652](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/1652) (open).
- What happens: if one GPU of a node needs a reset, the kubelet plugin does not start and the node announces no GPU at all, the healthy ones included.
- What to do: on a node with several cards, switch MIG mode on a card, then reboot the node before you restart the kubelet plugin. Afterwards check what every node publishes:

  ```sh
  oc get resourceslices.resource.k8s.io -o custom-columns=NODE:.spec.nodeName,DRIVER:.spec.driver,POOL:.spec.pool.name,DEVICES:.spec.devices[*].name,COUNTERS:.spec.sharedCounters[*].name
  ```

  A node with a GPU but no row, or a row whose DEVICES column shows `<none>` (and that carries no shared counters), is not published. Reservations on it wait or are flagged `DevicePublished=False`.

### Empty ResourceSlice on a new node

- Upstream: driver [#1575](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/1575) (open; the same symptom was #1008, closed).
- What happens: a new node (seen on cloud autoscaling) can publish a ResourceSlice with no device until the driver's kubelet plugin pod on that node is restarted. Its pool offers nothing there, and requests that need it wait ("no device published"). The same after a reboot on the classic route (seen on the lab, 7 December 2026): the plugin starts before MIG Manager has cut the layout again, publishes an empty slice and does not republish once the layout is back (13 minutes observed), until it is restarted.
- What OpenGPUaaS does: preflight check 22 warns about every slice with no device at install time. While it runs, the controller counts every node the GPU Operator labels as holding GPUs (`nvidia.com/gpu.present=true` or `nvidia.com/mig.config.state=success`) whose slices of a pool's driver publish no device in `opengpuaas_nodes_without_devices{driver}`, and records a Warning event `NoDevicesPublished` on the node when it turns so (`oc get events -n default --field-selector reason=NoDevicesPublished`). It does not restart the plugin itself. A node where the driver publishes no slice at all is not counted.
- What to do: alert on `opengpuaas_nodes_without_devices > 0` for 10 minutes. To see the slices yourself, use the command of the previous item. Restart the plugin pod of that node:

  ```sh
  oc -n <driver namespace> get pods -o wide --field-selector spec.nodeName=<node>
  oc -n <driver namespace> delete pod <the kubelet plugin pod>
  ```

  Wait until the device column fills. Do this after a driver is ready on a new node, after a reboot once `nvidia.com/mig.config.state` is `success` again, and before you cut its layout.

### A faulty GPU is announced healthy after a plugin restart

- Upstream: driver [#1562](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/1562) (open; a request to keep the taints).
- What happens: the driver keeps no health state across a restart of the kubelet plugin. A GPU that was faulty is announced healthy again until the next XID error.
- What to do: the platform's "Card unhealthy" handling reads the driver's taints (admin guide, [Card health](admin-guide.md#card-health)), so it forgets a fault when the taint is lost. Do not rely on it alone: watch the nodes' XID errors and DCGM health with your own monitoring, and after a plugin restart check the cards that were unhealthy before it. Not testable without a real fault.

### Driver upgrade without reboot can block MIG reconfiguration

- Upstream: the GPU Operator 26.7.1 release notes (known issue).
- What happens: on an H100, upgrading the driver from 595.91.07 to 615.71.09 without a reboot or GPU reset can block MIG reconfiguration (Xid 119).
- What to do: reboot the node after any driver upgrade, before any MIG change.

### Metrics duplicated by pods that hold admin-access claims

- Upstream: dcgm-exporter [#780](https://github.com/NVIDIA/dcgm-exporter/issues/780) (open).
- What happens: with admin-access claims (the exporter's own, for example), the exporter attributes metrics to those pods too, so a series appears twice for one device, with other `pod` and `namespace` labels.
- What OpenGPUaaS does: nothing changes. It reads usage with queries that aggregate by the device's UUID, GPU instance and MIG profile only (`max by (UUID, GPU_I_ID, GPU_I_PROFILE)`), so the extra series never becomes a second device or a second user, and when two series reach it for one device it keeps the higher value. A test pins it (`TestPrometheusAdminAccessDuplicates`). It joins activity to a reservation through the device, never through the pod. Not measured on a real exporter yet: when the exporter runs on your cluster, compare one device's reading in the portal with the exporter's own value.

### Passthrough support advertises MIG GPUs as vfio devices

- Upstream: driver [#1641](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/1641) (open).
- What happens: with the driver's `PassthroughSupport` gate on, GPUs with static MIG devices are also advertised as vfio devices.
- What to do: keep `PassthroughSupport` off. `vfio.gpu.nvidia.com` stays a protected class, never a pool, so no user can claim through it (admin guide, [Protected classes](admin-guide.md#protected-classes)).

### A non-pod entry in `reservedFor` makes Kubernetes abandon the claim

- Upstream: the Kubernetes 1.35 resource-claim controller. A non-pod entry in a claim's `status.reservedFor` makes it abandon the whole claim ("unsupported ReservedFor entry"). No upstream issue is filed yet.
- What happens: the platform's claims were affected.
- What to do: nothing; it is handled. The controller keeps only pod entries in the `reservedFor` of its claims and prunes entries of pods that no longer exist (decision 46 of [architecture.md](architecture.md)).

## The OpenGPUaaS image is built with Go 1.27.4

- What you see: an image scan of the application image lists six advisories of the Go standard library, all fixed in Go 1.27.5: GO-2026-7037 (media-type parsing, Medium: a portal client can reach it, and the work per request is bounded) and five Low ones, GO-2026-7038, GO-2026-7039, GO-2026-7049, GO-2026-7051 and GO-2026-7052. The base image and every other module are clean.
- Why: Red Hat has not shipped a `ubi10/go-toolset` with Go 1.27.5 (checked 11 December 2026: the newest is 1.27.4-1796900342). CI and the tests already run on Go 1.27.5.
- What to do: nothing; no fix in 0.2. The image is rebuilt when the toolset ships. Accepted by the owner for the v0.2.0 tag (13 Dec 2026) and carried into v0.2.1 (the `Containerfile` digest is unchanged); the build image digest is bumped as soon as Red Hat ships a go-toolset with Go 1.27.5 (checked 13 Dec 2026: newest is still 1.27.4).

## Dynamic MIG (Technology Preview): known upstream issues

Notes only. Nothing here is worked around until dynamic MIG is released as supported. It needs OpenShift 5.0 or Kubernetes 1.36 and the driver's alpha `DynamicMIG` gate (admin guide, [Change the MIG mode](admin-guide.md#change-the-mig-mode)).

| Issue | What happens | Note |
|---|---|---|
| Driver [#883](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/883) (closed 7 May 2026) | The start-up cleanup of DynamicMIG leaves the GPU "requires reset" on cloud VMs that cannot reset a GPU, and a reboot repeats the cycle. | Closed upstream, but a VM that cannot reset a GPU stays a problem: plan bare metal, or a card and provider that can reset. Re-check the release notes. |
| Driver [#1580](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/1580) (open) | On Ampere cards (A100, A30) with DynamicMIG only MIG candidates are published; the validator and DCGM stay Pending. | The same as the static item above; needs NVIDIA's fix or a standalone exporter. |
| Driver [#1594](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/1594), [#1595](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/1595) (open) | DynamicMIG is alpha. At plugin start it destroys the MIG partitions it did not create. The beta tracker is open. | Never enable the gate on a cluster with static slices. OpenGPUaaS forbids mixing the two modes. |
| Driver [#1593](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/1593) (open) | Dynamic MIG device enumeration fails when only the GPU instance exists. | Re-check before testing. |
| dcgm-exporter [#714](https://github.com/NVIDIA/dcgm-exporter/issues/714) (closed 3 December 2026), driver [#1456](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/1456) (open) | Metrics cannot be attributed to pods on dynamic MIG devices: the concrete MIG UUID exists only after the driver prepares the device. The exporter side is reported fixed in 4.9.0; the driver side is open. | Usage and idle release on dynamic MIG depend on both. Re-check when you test. |
| NVIDIA documentation | `DynamicMIG` conflicts with `PassthroughSupport`, `NVMLDeviceHealthCheck` and `MPSSupport`. | With dynamic MIG there are no health checks through NVML, so "Card unhealthy" may never fire. |
| OpenGPUaaS decision 26 | Dynamic MIG needs OpenShift 5.0 or Kubernetes 1.36 and the driver's alpha gate. | Test it on an OpenShift 5 cluster. |

## Low findings not fixed in 0.2

Each one is rare, or has a workaround. Nothing here changes the install.

- **Made-up tokens can cause 429s (R6 L1).** A flood of made-up tokens can make writes by a user whose cached identity has expired get 429 meanwhile. Wait for the flood to stop, then retry.
- **`/namespaces` read limit (R6 L4).** The read limit of 60 a minute counts each read, and one page load costs many of them. On a large cluster, reload the page less often.
- **Cluster-wide policy-parameter ConfigMaps (R6 L5).** The operator caches every ConfigMap named `opengpuaas-policy-params` in the cluster, so a copy elsewhere costs memory. Do not create other ConfigMaps with that name.
- **Token can switch MIG (R6 L9).** A portal-scoped token of a subject allowed to patch `opengpuaas/cluster` can switch MIG, not only a cluster administrator. Grant that patch only to people who may switch MIG.
- **Namespaces labelled for admin access (R6 L10).** They may claim any pool device with admin access. Preflight check 21 lists them; review the list.
- **Stolen controller token (R6 L11).** A stolen controller token can stop GPU pods. This is an accepted design; protect the token.
- **Operator may create ResourceQuotas anywhere.** The operator's ServiceAccount may create ResourceQuotas in any namespace, and the fence judges only the controller's. Review the operator's rights if that matters to you.
- **Refused reservations fill the bound.** With a long `refusedReservationTTL`, refused reservations can fill a namespace's `reservationsPerNamespace` bound. Delete them, or raise the setting.
- **OLM removal leaves quotas.** On the OLM route, removing the operator leaves the `opengpuaas-reservations` quotas. The command to delete them is in [olm-packaging.md](olm-packaging.md).
- **Waiting requests have no order.** Requests waiting for quota held by flagged reservations have no first-come order. The portal form still refuses such a request; with `oc` it waits.
- **Signed out page redirects in 1 second.** After signing out, the Signed out page hands over to the login page after 1 second (a meta refresh, which an accessibility checker flags). It has a Continue link; My reservations no longer refreshes itself.
- **Release record reads Deleted.** A user release record has endReason `Deleted` with interval `Released`. Read the interval.
- **Benign finalizer error.** After a deletion race the reconciler logs "remove finalizer ... not found". It is harmless; ignore it.
- **Preflight MIG-mode check may WARN, then PASS.** It can do so right after a plugin restart. Run the check again after a minute.
- **"No free 9.5 GB slice" wording.** The wording is known to be unclear; the refusal is right. Free a slice or ask the administrator, as for any full pool.
- **Idle release skips the stop delay.** Idle release stops pods without the release stop delay.
- **NoDevicesPublished only with a running plugin.** It fires only once the plugin runs, not while the node is down.
- **`install.sh` resets idle settings.** It restarts the portal on every run and resets the idle settings of the policy parameters to the defaults. Set them again after each run.
- **Release offered on Expired.** Release is still offered on an Expired reservation. It frees the quota before the deletion date, by design.
- **Customised ClusterRole.** A customised ClusterRole without list and watch on `opengpuaas-reservations` stops the team status from being written. The shipped roles are fine.
- **Access-review error reloads an admin page.** A transient access-review error can reload an admin page once.
- **Double click on a confirmation's Save.** A double click on Save (or "Put in maintenance") on a confirmation page shows "Changed since you looked" although the first click worked. Reload the page and look: the change is stored.
- **Quick clicks on Assign GPU.** Three quick clicks on Assign GPU can store two reservations (a double click, or Enter twice, stores one). Look at the list after assigning and release the extra one.
- **Refused claim deletion has no pointer to break-glass.** When the admission policy or RBAC refuses the deletion of a claim the portal holds, the message does not say that a cluster administrator can use the break-glass procedure. It is in the admin guide, under "Protected classes" (removing a stuck claim, template or allocation pod).

## What the lab could not test

The real-GPU check of the v0.2.0 full test (14 December 2026, summarised in the 0.2.1 release notes) ran on one A100 on one node (static MIG, the classic route). Two things need more hardware and stay proven on the simulated driver and in the envtest suite only:

- **Strict order.** Telling strict first-come order from "the oldest request that fits" needs two whole cards on one node. On one card the setting is accepted and has no visible effect.
- **Billing resume after a card recovers.** The billing pause at the loss of a card was seen on the real card; its resume needs the same card back healthy, and the lost node did not return.

Re-check both on a cluster with two cards per node (see [real-gpu-test.md](real-gpu-test.md), section 7, "Re-check on real GPUs").

The dynamic MIG smoke was not run on the lab (deferred by the owner). Dynamic MIG stays a Technology Preview.

