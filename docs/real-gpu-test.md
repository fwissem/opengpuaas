# Real-GPU install and test guide

OpenGPUaaS has been verified end to end on the simulated DRA driver in `hack/sim-driver`; on real cards only the classic route is covered, tested on the lab A100 80GB (phase H 7 Dec 2026 and the final campaign 11 Dec 2026). This guide is for one whole test of the release on real cards, in Static MIG mode, on a single-node cluster. It is written for an administrator who has never seen the product: follow the steps in order, record what each step asks, and fill in the "what the test found" report at the end. The last section, "Re-check on real GPUs", is the single list of everything the documentation says is unproven on real hardware.

Words used here are the product's own: a *pool* is one card model, a *card* is one physical GPU, a *slice* is one MIG instance of a card, *Timed* and *Lifetime* are the two kinds of reservation, a *team* is the value of the team label on a namespace, a *level* is the service level, the value of the level label on a namespace. A *DeviceClass* is the driver's named selector of devices; a pool is a DeviceClass the product offers. See [the user guide](user-guide.md) and [the admin guide](admin-guide.md).

## 1. The target environment

One node with two MIG-capable cards (one card is enough for most steps; the second card shows packing and the whole-card steps).

| Item | Value |
|---|---|
| Nodes | one, with one or two MIG-capable cards |
| OpenShift | 4.22 (exact build: to be filled in when the server exists) |
| NVIDIA GPU Operator | 26.7 or later, with the DRA driver enabled (exact version: to be filled in when the server exists) |
| NVIDIA DRA driver | the version the operator installs (to be filled in when the server exists) |
| Card model and memory | to be filled in when the server exists |
| MIG profiles available | from `nvidia-smi mig -lgip` (to be filled in when the server exists) |
| DCGM exporter | present in the GPU Operator's default install, or "none" (to be filled in when the server exists) |
| OpenGPUaaS image | the digest under test (to be filled in) |

Record: the table above, filled in, and the output of `oc version` and `oc get nodes -o wide`.

## 2. Prerequisites

1. **The cluster.** OpenShift as in the table, `oc` logged in as a cluster administrator, platform monitoring running (see [Prerequisites in the install guide](install.md#prerequisites)).
2. **The GPU Operator and the DRA driver.** Install them as NVIDIA documents, with the DRA driver on and the legacy device plugin off for these cards. Do not run the simulated driver on this cluster.
3. **MIG mode on, before the driver starts.** Switching a card into MIG mode resets it and can need a node reboot. A card not in MIG mode is published as one whole GPU and belongs in a whole-card pool.
4. **A fixed layout per card.** Cut each card with MIG Manager or `nvidia-smi` as in [Cut a static MIG layout](install.md#cut-a-static-mig-layout), then restart the driver's GPU plugin so that it publishes the layout. Choose a layout that gives at least two sizes, for example, on an A100 80GB, card 0: one `4g.40gb` and one `3g.40gb` (or two `3g.40gb`; other combinations are in the install guide, and `nvidia-smi mig -lgip` shows what fits on your card model). Leave card 1 whole (not in MIG mode) if you want the whole-card steps (step 5.4), otherwise cut it as card 0.
5. **The DeviceClasses the driver publishes.** List them: `oc get deviceclasses`. Every class that selects a pool driver's devices must be a pool or be disabled in the driver's installation; the broad defaults (such as `gpu.nvidia.com` and `mig.nvidia.com`) are the usual problem. Create one DeviceClass per card model that selects one product name, as the install guide describes. For the whole-card steps you also need a whole-card pool (skip it, and step 5.4, if no card is left outside MIG mode): a second DeviceClass that selects only whole GPUs (the devices of type `gpu`, not the cards in MIG mode), listed as a pool in step 3.2, whose `GPUPool` gets `spec.mode: WholeCard` (Admin Pools page, or `oc`) once the controller has created it. The two classes must not select the same devices.
6. **Taints.** Note the taints of the GPU node (`oc get node <node> -o jsonpath='{.spec.taints}'`). Their keys go into `--allocation-pod-tolerations`.

Record: `oc get deviceclasses -o yaml`, `oc get resourceslices -o yaml` (one file each), `nvidia-smi -L` and `nvidia-smi mig -lgi` from the node, the node's taints.

## 3. Install

Follow [the install guide](install.md), either the private overlay path (Preflight, Install) or [Install through OLM](install.md#install-through-olm). Do not copy its steps here. What differs from a simulated install:

1. **Images.** Your own digests for the project image and the `oauth-proxy` image, as in the overlay table.
2. **The driver.** Remove the simulated driver, its pool DeviceClasses and `deploy/components/sim-activity` from the overlay. Put the real driver's DeviceClass names in `--pools` of the controller and the portal, in the ConfigMap key `pools` and in the policy variables that carry pools (the install guide lists them).
3. **Attributes.** Set `--product-attribute`, `--card-attribute` (the install guide's overlay table gives `productName` and `parentUUID` for the NVIDIA driver; confirm them) and, for static detection, `--type-attribute` and `--parent-attribute` (on the controller and the portal), to the names the real driver publishes (read them from the ResourceSlices recorded in section 2). Keep `--position-preference=false`.
4. **MIG mode.** `spec.mig.mode: Static` (with the operator) or `migMode: Static` in the policy parameters (with the overlay). Do not set Dynamic.
5. **Tolerations.** `--allocation-pod-tolerations` (overlay) or `spec.allocationPod.tolerationKeys` (operator) name the keys of section 2, step 6.
6. **Detection.** After the install, check what the product saw:

   ```sh
   oc get gpupools -o custom-columns=POOL:.metadata.name,MODE:.status.migMode,SIZES:.status.sizes
   ```

   Expected: `MODE` is `Static`, `SIZES` are the slices you cut. A `MIGModeMismatch` condition means the driver and the setting disagree.
7. **Portal administrator.** On the overlay path install with `scripts/install.sh --admin-user <name>`; on the OLM path run `scripts/grant-admin.sh --user <name>`.
8. **Team, level, quota and pool access.** Label a test namespace with a team and a level (`oc label namespace <ns> opengpuaas.io/team=<team> opengpuaas.io/level=<level>`; the keys are the settings' defaults, and a level the Settings page lists). Without a level the first reservation is refused (`NoLevel`). Then open each pool to the team (a default pool, or granted on the Admin Teams page; otherwise the request waits as `PoolNotOpen` or `NotGranted`) and give the team a quota for each pool there.

Record: the overlay (or the `OpenGPUaaS` object) with every private value removed, the output of the `oc get gpupools` command, `oc -n opengpuaas get pods`.

## 4. Preflight on the real cluster

```sh
scripts/preflight.sh <overlay dir>
```

It is read-only apart from the image pull check. Which checks matter on real hardware:

| Check | What it proves on the real cluster |
|---|---|
| 1, 5 | `oc` logged in; the overlay builds |
| 2, 3, 4 | OpenShift version, the DRA API, a real driver with DeviceClasses and ResourceSlices (4 is a warning only) |
| 6, 7 | Image digests, and that the cluster can pull them (use `--skip-pull-check` only if the rights are missing, and say so in the report) |
| 14 | Every DeviceClass outside the pools selects no pool's devices: this is where the driver's broad default classes show up; with the GPU Operator they pass once listed in `protectedDeviceClasses`, and the PASS line names them |
| 15 | The allocation pod's toleration keys agree with the pools and the nodes' taints; the protected classes agree in the parameter ConfigMap and the three policies, and none is a pool |
| 20 | The ResourceClaimTemplates and ResourceClaims of a pool or protected class that are not the controller's (a warning): with the GPU Operator, its DCGM exporter and validator in `nvidia-gpu-operator` |
| 21 | The namespaces labelled `resource.kubernetes.io/admin-access` (a warning): users there may claim admin access to every device of a protected class; expect `nvidia-gpu-operator` only |
| 17 | The sharing policy: no pool DeviceClass carries a device configuration or lets a device be allocated several times |
| 18 | The MIG mode, read against the driver's real type, parent and card attributes |
| 19 | The activity source, only if the overlay sets `--activity-source=prometheus`: the exporter's namespace exists, the controller may read the metrics, framebuffer series are present (a warning only) |
| 8, 9, 10, 11, 12, 13, 16 | Platform checks that are the same as on any cluster |

Simulation-only: a check that fails on an overlay carrying `--activity-source=simulated` (check 19) must never be bypassed with `PREFLIGHT_ALLOW_SIMULATED=1` on this cluster. Nothing else in preflight is simulation-only.

Preflight could also check:

- that the node's MIG mode is on and the driver's published layout matches `nvidia-smi` (today it reads only the ResourceSlices);
- that the DCGM exporter exposes `DCGM_FI_PROF_GR_ENGINE_ACTIVE` with `GPU_I_ID` labels, not only `DCGM_FI_DEV_GPU_UTIL`;
- that the driver's kubelet-plugin DaemonSet and MIG Manager exist and which names they carry.

Record: the full preflight output, with the exact check numbers that failed or warned and what you did.

## 5. The test plan

Open the page named in each step and compare with the expected result. Where a step says "record", take the output or screenshot named. Name screenshots `step5-<number>-<what>.png`.

### 5.1 Free GPUs shows the real cards

Open the portal Free GPUs page and the Admin Pools page (`/admin/pools`).
Expected: each pool by its readable name (the real product name and memory), each card with its parent identity and its slices as a strip, "Static MIG" as the mode, free capacity matching `nvidia-smi mig -lgi`.
Record: `step5-1-inventory.png`, `step5-1-pools.png`, `oc get gpupools -o yaml`.

### 5.2 A Timed reservation of one slice

On Assign, choose a pool, the smallest size, a short duration (for example 2h). Or with `oc` as in the user guide.
Expected: the phase goes to `Reserved`, the device and card are shown, the free count on Free GPUs for that size drops by one, the slice is the one the driver published.
Record: `oc -n <ns> get gpur <name> -o yaml`, `step5-2-reserved.png`.

### 5.3 A pod uses the slice

Create this pod in the same namespace, with the claim name from the page (`gpur-<name>`) and a CUDA-capable image your cluster can pull:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: gpu-workload
spec:
  resourceClaims:
    - name: gpu
      resourceClaimName: gpur-<name>
  containers:
    - name: main
      image: <an image with nvidia-smi>
      command: ["sleep", "infinity"]
      resources:
        claims:
          - name: gpu
```

Then `oc exec gpu-workload -- nvidia-smi -L`.
Expected: the parent GPU line, then exactly one `MIG` device line, of the size you reserved; the page shows one pod using the assignment.
Record: the `nvidia-smi -L` output, `oc get pod gpu-workload -o yaml`, `step5-3-pod.png`.

### 5.4 A whole-card reservation (only if a whole-card pool exists)

A whole-card pool needs a card not in MIG mode (a pool whose `GPUPool` has `spec.mode: WholeCard`; see the admin guide's [Whole-card marking](admin-guide.md#whole-card-marking)). Reserve 1 card for 2h, start a pod as in 5.3.
Expected: `nvidia-smi -L` shows one whole GPU, the claim has one request for one device on one node; with two cards a request for 2 cards lands both on the node.
Record: the claim YAML (`oc get resourceclaim -n <ns> -o yaml`), `nvidia-smi -L`. If there is no such pool, write "skipped, no whole-card pool".

### 5.5 Extend

On My reservations, use Extend on the Timed reservation to a longer duration (or patch `spec.duration`).
Expected: the expiry moves later, the phase stays `Reserved`, the pod keeps running.
Record: the expiry before and after.

### 5.6 Expiry with a short grace

Note the current grace, then set the controller's `--expiry-grace` (overlay) or `spec.expiryGrace` (operator) to a short value you accept for the test (for example `10m`; the admin guide gives the allowed range, 0 to 720h), restart the controller if you used the flag, then create a Timed reservation of the shortest duration the namespace allows with a pod using it.
Expected: at the expiry date the phase is `Expired` with the deletion date shown; at the deletion date the reservation is deleted, the pod is stopped, and the slice shows free on Free GPUs and in `nvidia-smi` the MIG device is no longer in use.
Record: the events (`oc get events`), times of expiry and deletion, `step5-6-expired.png`. Restore the grace afterwards.

### 5.7 Idle release with the real activity source

Skip this step if the node has no DCGM exporter; write "skipped, no DCGM".

1. Add `deploy/components/activity-prometheus` to the overlay (it sets `--activity-source=prometheus` and the read right), run preflight check 19, roll out the controller (only the activity source needs the roll-out). Record the current `idleThreshold` and `idleReleaseDelay`, then set the threshold to a short value (for example `5m`) and the delay to `2m`, the minimum; the effective delay is the longer of the two, here 5 minutes, and the warning comes a lead before the release, half the delay when that is shorter (`OpenGPUaaS` `spec.idle.threshold` and `spec.idle.releaseDelay`, or the policy parameters of the same names; the portal's Settings page shows them read-only).
2. Reserve a slice, run a pod that uses the GPU (any CUDA load), then stop the load.
3. Watch the reservation on My reservations and on the Reservations tab of the Admin view.

Expected: with the load, usage figures (peak and average activity, peak memory) are shown and `opengpuaas_activity_devices_unmatched` is 0; after the threshold without activity the reservation is flagged `Idle`; the release is then scheduled with a warning event; at the release date the reservation expires with reason `IdleReleased`. A reservation whose device cannot be matched shows usage "unknown" and is never released. Restore the settings afterwards.
Record: `oc get gpur <name> -o jsonpath='{.status.usage}'`, the series `opengpuaas_activity_*` and `opengpuaas_reservations_idle` (the metrics endpoint needs TLS and a token, so read them in the console, Observe, Metrics), `step5-7-idle.png`.

### 5.8 The billing record of the released reservation

After 5.6 or 5.7:

```sh
oc -n opengpuaas get gpuusagerecords.opengpuaas.io -o yaml
```

Expected: one record for the released reservation, with one closed interval (start at `Reserved`, end at the release), the pool, the card model, the size, the team; the used figures (GPU seconds at start and end) only when an activity source ran, so a record from 5.6 alone has none; no open interval left.
Record: the record with names redacted. Save it now: step 5.10 needs the records exported first.

### 5.9 The Admin pages

Open each and compare with what you did above:

1. **Pools** (`/admin/pools`): the mode, each card's layout slice by slice, held slices named.
2. **Observe**, **Cards** (`/admin/observe/cards`): the slice bar per card agrees with `nvidia-smi mig -lgi` while a reservation is held; the temperature and the power agree with `nvidia-smi`. **Problems** names no problem the cards do not have.
3. **Teams** (`/admin/teams`): the team, its quota bar and its pools.
4. **Reservations** (`/admin`): the usage columns of the table (peak, average, idle flag) for the reservation of 5.7 (empty if you skipped 5.7).

Record: one screenshot per page, `step5-9-<page>.png`.

### 5.10 Uninstall

Release every reservation first. Then follow [Uninstall](install.md#uninstall) (and the operator removal if you used OLM). The uninstall refuses while billing records exist: export them first (step 5.8), then let it proceed with `--discard-billing-records` as its message says, rather than forcing it by other means.
Expected: the namespace and cluster-scoped objects of the install are gone, the cards' layout is untouched, and a running pod outside OpenGPUaaS is unaffected. On the overlay path the CRDs are gone too; on the OLM path the CRDs and `opengpuaas-write-protection` stay until you delete them by hand (install guide, "Changes, upgrade, removal").
Record: the uninstall output, `oc get crd | grep opengpuaas`.

## 6. The report: what the test found

For every step above write one line: pass, fail or skipped, the command output or screenshot, and for each failure the exact message. Add the filled table of section 1 and the ticked list below. Anything small goes to a fix on 0.2; the rest feeds 0.3.

## 7. Re-check on real GPUs

This is the one list. Each item was proven only on the simulated driver, or only on paper. Tick it when checked on the real cluster; write the result next to it.

### 7.1 Attributes and classes

- [x] **Product-name and parent attributes.** Every device of a card carries the product name and the parent card attribute (a card can be marked whole-card only if all its devices carry it, and the selectors guard on its presence). Check: `oc get resourceslices -o yaml`, read the attributes of each slice device and the whole GPU; compare with `--product-attribute` and `--card-attribute`. *Result (first real-GPU test, NVIDIA DRA driver, static MIG): `productName` and `parentUUID` on every MIG device; `deploy/overlays/nvidia-example` sets them. No whole GPU was published (the card was cut): whether a whole GPU carries `parentUUID` (believed `uuid`) is still to check before a whole-card pool relies on card exclusions.*
- [x] **Type and parent attributes of static MIG.** Static detection reads the device type (`mig` for a pre-cut slice, `gpu` for a whole card) and the parent. Names: `--type-attribute` and `--parent-attribute`. Check: `oc get gpupools -o yaml` shows `status.migMode: Static` and one card per physical GPU with its slices. *Result: `type` (`mig`) and `parentUUID`, the base's names; the pool showed `migMode: Static`, one card, four slices. MIG devices also carry `profile`, which the product does not read.*
- [x] **Driver and CUDA version attributes.** The driver publishes `driverVersion` and `cudaDriverVersion` (version attributes) on MIG devices as well as on whole GPUs, so a pool of MIG slices shows its versions too. Names: `--driver-version-attribute` and `--cuda-version-attribute` (`OpenGPUaaS.spec.attributes.driverVersion`, `.cudaVersion`). Check: `oc get resourceslices -o yaml` on one MIG device and one whole GPU; `oc get gpupools -o yaml` shows `status.driverVersion` and `status.cudaVersion` per pool, and Free GPUs shows "Driver …, CUDA …" under each pool. *Result: both on the MIG devices, shown on the pool and on Free GPUs (no whole GPU was published, the card being cut).*
- [x] **The driver's default DeviceClasses.** They are listed as pools or disabled, and the product's match on their selectors sees the real classes (`gpu.nvidia.com`, `mig.nvidia.com` and any others). Check: preflight check 14 passes with the classes as installed. *Result: check 14 fails while they are not pools; the GPU Operator owns `gpu.nvidia.com`, `mig.nvidia.com` and `vfio.gpu.nvidia.com` and recreates them when deleted, so with it they are the pools (`deploy/overlays/nvidia-example`).*
- [x] **The GPU Operator's templates: their shape** (decision 48: the admin-access exemption rests on this check). *Result (lab campaign 2, 6 Dec 2026): the shape is that of outcome (a). The GPU Operator re-applies two templates in `nvidia-gpu-operator` at every reconcile: `nvidia-dcgm-exporter-admin` (`admin-gpus`: `gpu.nvidia.com`, `adminAccess: true`, `allocationMode: All`) and `nvidia-dra-validator-gpu` (`validation-gpu`: `gpu.nvidia.com`, `adminAccess: true`, one device), no configuration, no constraint, owned by the `GPUCluster`; its ServiceAccount has create, update and delete on templates, not patch. With `gpu.nvidia.com` a pool (the 0.2 workaround) the template policy refused every re-apply (1,600 refusals in 80 minutes), the `GPUCluster` went `ReconcileFailed`, and a cluster administrator's delete of the template was refused too. Since then `gpu.nvidia.com` must be protected; envtest shows the exemption admits both templates as written (`TestPolicyGPUOperatorTemplates`), and a cluster administrator may delete such an object (break-glass). That run had the class as a pool: the re-check below, with it protected, is still to do.*
- [ ] **The GPU Operator's templates after the install, with `gpu.nvidia.com` protected** (the re-check; repeat it after each GPU Operator upgrade). Also check that the GPU Operator's ServiceAccount does not hold the break-glass (expect `no`): `oc auth can-i update validatingadmissionpolicies.admissionregistration.k8s.io/gpu-claim-write-protection --as=system:serviceaccount:<gpu operator namespace>:<its ServiceAccount>`, and the same for `gpu-claim-template-write-protection` and `allocation-pod-write-protection`. The check, after installing: With `gpu.nvidia.com`, `mig.nvidia.com` and `vfio.gpu.nvidia.com` listed in `protectedDeviceClasses`, the user-side policies refuse every write of a claim or template on them unless every request asks admin access and the object carries no device configuration (`spec.devices.config`) and no constraint (`spec.devices.constraints`). The questions: does the GPU Operator write its templates or claims after OpenGPUaaS is installed, do they all ask admin access, and do they carry a configuration or a constraint? Before the install, record what exists:
  ```sh
  oc get resourceclaimtemplates -A -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,CLASS:.spec.spec.devices.requests[*].exactly.deviceClassName,ADMIN:.spec.spec.devices.requests[*].exactly.adminAccess,CONFIG:.spec.spec.devices.config,CONSTRAINTS:.spec.spec.devices.constraints'
  oc get resourceclaims -A -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,OWNER:.metadata.ownerReferences[*].kind,CLASS:.spec.devices.requests[*].exactly.deviceClassName,ADMIN:.spec.devices.requests[*].exactly.adminAccess,CONFIG:.spec.devices.config,CONSTRAINTS:.spec.devices.constraints'
  oc get namespace nvidia-gpu-operator -o jsonpath='{.metadata.labels}{"\n"}'
  oc get resourceclaimtemplates -n nvidia-gpu-operator -o yaml > before-templates.yaml
  ```
  Install OpenGPUaaS with the protected list, then make the GPU Operator write its objects again: delete its DCGM exporter and validator pods (the names `oc -n nvidia-gpu-operator get pods` shows) and, if the lab allows it, delete one of its templates and watch whether it comes back (`oc -n nvidia-gpu-operator get resourceclaimtemplates -w`). Then record:
  ```sh
  oc -n nvidia-gpu-operator get pods
  oc -n nvidia-gpu-operator get events --field-selector type=Warning | grep -i -e admission -e denied -e resourceclaim
  oc -n nvidia-gpu-operator logs deploy/gpu-operator --since=15m | grep -i -e denied -e forbidden -e resourceclaimtemplate
  oc get resourceclaimtemplates -n nvidia-gpu-operator -o yaml > after-templates.yaml; diff before-templates.yaml after-templates.yaml
  oc get gpucluster -A -o custom-columns='NAME:.metadata.name,STATE:.status.state,CONDITIONS:.status.conditions[*].type'
  scripts/preflight.sh <overlay dir> | grep '^WARN  ResourceClaimTemplates'
  ```
  Expected now: both templates exist, the `GPUCluster` is Ready (not `ReconcileFailed`), the DCGM exporter and validator pods run, and neither the events nor the operator's log show a denial by `gpu-claim-template-write-protection` or `gpu-claim-write-protection`. On Free GPUs the NVIDIA pools are not shown full because of the exporter's claim on every GPU (admin access takes no device).
  What each outcome means. (a) Every write after the install asks admin access on every request, and the DCGM and validator pods run: the exemption is enough and is confirmed; note the namespace label `resource.kubernetes.io/admin-access` it relies on. (b) A write without admin access on a protected class is refused (a Warning event or an operator log line naming `gpu-claim-template-write-protection` or `gpu-claim-write-protection`, pods stuck without their claim): the exemption does not cover the GPU Operator; the owner chooses between exempting its ServiceAccount by name (option iii of decision 48) and leaving it refused and documented (option i). (c) The GPU Operator writes nothing and its pods run on templates that predate the install: the exemption is not needed today, but an upgrade that recreates the templates falls under (a) or (b), so repeat this check after each GPU Operator upgrade. (d) Its claims or templates ask admin access but carry a device configuration or a constraint (the CONFIG or CONSTRAINTS columns are not `<none>`): they are refused today; record exactly what they carry, so that the owner can decide whether the exemption is relaxed for that shape (a configuration the driver applies to the whole device would let a tenant change a GPU another team holds; check whether the NVIDIA driver honours a configuration on an admin-access claim). Also confirm that the NVIDIA device plugin (`nvidia.com/gpu` extended resources) is disabled next to DRA: it is outside the write protection. In every case check 20 lists those templates, and check 21 the namespaces labelled for admin access: keep pod and claim creation in `nvidia-gpu-operator` to cluster administrators. *Result:*
- [ ] **Selector forms with a real scheduler.** Presence guards, per-type exclusion lists and the three-alternative shape of a claim are allocated as intended. Check: steps 5.2 and 5.3 allocate; a `GPUReservation` for size `any` is allocated.

### 7.2 Nodes and scheduling

- [ ] **Taints.** `--allocation-pod-tolerations` names the GPU nodes' taint keys, or the allocation pod is never scheduled. Check: preflight check 15, and a reservation reaches `Reserved`.
- [ ] **MIG shapes and counters.** The real shapes and counters, including whether a device lists each counter set once (the position ranking assumes it). Check: read `sharedCounters` and `consumesCounters` in the ResourceSlices.
- [ ] **Two pods on one static-slice reservation.** Two pods that name the same claim share the one slice. Check: start two pods with the claim of one reservation (step 5.3 twice), run `nvidia-smi -L` in each and compare the MIG device; record what the driver does (both start, the second waits, or it is refused).

### 7.3 Packing and position

- [ ] **The position attribute.** Whether the driver publishes a placement attribute, and its name. Check: the slice devices' attributes; the install overlay sets `--position-attribute=partition` for the simulated driver and it must be corrected or emptied.
- [ ] **The "leaves the most large shapes" rule.** The rule holds on overlapping MIG placements, before `--position-preference` is turned on (it stays off). Check: with `--position-preference=true` on a test card with overlapping placements, reserve slices one by one and compare the chosen devices with the ranking; turn it off again. See [Packing and position preference](admin-guide.md#packing-and-position-preference).

### 7.4 Whole-card pools

- [ ] **A claim for N whole cards on one node.** One request with `ExactCount` N all lands on one node. Check: step 5.4 with 2 cards, the claim's allocation node selector.
- [ ] **Full-card devices.** The devices a whole-card pool's DeviceClass selects are the whole GPUs, and a card in MIG mode is not offered whole. Check: step 5.4, and `oc get deviceclass <class> -o yaml`.
- [ ] **Whole-card marking** does not apply in Static MIG (the portal disables the box for a MIG card, which is never taken whole), so there is nothing to tick here; it stays for a card outside MIG mode in a sliced pool, which this test does not build.

### 7.5 Usage, idle and the activity join

- [ ] **DCGM metric names and units.** `DCGM_FI_PROF_GR_ENGINE_ACTIVE` is a 0 to 1 ratio and present in the GPU Operator's default exporter configuration; `DCGM_FI_DEV_GPU_UTIL` is a percent; `DCGM_FI_DEV_FB_USED` is in MiB. Check: query each in the console, Observe, Metrics.
- [ ] **Per MIG instance.** The figures are reported per MIG instance, with profiling enabled. Check: the series carry `GPU_I_ID` per slice.
- [ ] **Labels.** `UUID` is the card's UUID; `GPU_I_ID` is empty or absent on a whole GPU; the series are stored with `namespace` equal to the exporter's namespace.
- [ ] **The join.** Which driver attribute carries the GPU instance id (`--activity-instance-attribute`, empty until confirmed: until then MIG reservations read as unknown) and that the card's UUID attribute matches (`--activity-uuid-attributes`). Check: `opengpuaas_activity_devices_unmatched` is 0 and the figures move under a load (step 5.7).
- [ ] **The tenancy right.** The right the Thanos querier's tenancy port 9092 checks is the one in `deploy/components/activity-prometheus`. Check: preflight check 19, and polls succeed (`opengpuaas_activity_source_up` is 1).
- [ ] **The scrape interval.** The exporter's interval, against the 30 s widening of the query window. Check: the exporter's configuration.
- [ ] **CA reload.** The activity CA is read once at start; decide whether it must reload without a restart. Check: how the service CA rotates on this cluster.
- [ ] **Idle release end to end** with real figures: flag, warning, release (step 5.7).

### 7.6 Billing

- [ ] **The record on real claims.** The interval opens at `Reserved=True` and closes at release, expiry included, for both a slice and a whole card (step 5.8).

### 7.6a Card health

- [ ] **How the NVIDIA DRA driver reports an unhealthy GPU.** A taint on its devices in the ResourceSlice (which keys, values and effect), a removal from the slice, or nothing. The product reads `Device.Taints` (`memoryErrors` / `offBus` in the value or key give a reason, anything else "a fault the driver reports"). Check: `oc get resourceslices -o yaml` after a fault, and whether `oc get featuregate cluster` lists `DRADeviceTaints` among the enabled gates (without it the API server drops the taints).
- [ ] **A card that is unhealthy is excluded whole.** None of its slices, nor the whole GPU of a whole-card pool, takes a new reservation, and a claim not yet allocated is made again without it. Check: after a fault the driver reports, Free GPUs shows "Unhealthy: <reason>" on the card, a new request lands on the other card or waits `NoCapacity` with "on unhealthy cards", and `oc get resourceclaim -o yaml` of the new claim excludes the card by its attribute.
- [ ] **`NoExecute`.** With that taint effect Kubernetes evicts the pods that use the card; the product only says so in the reservation's message. Check: the message on the reservation, and what the pod does.

### 7.6b Maintenance, Reclaim now and the waiting list

- [ ] **Maintenance withdraws a card for the reservations that would run past the date.** A card put in maintenance from a future date takes no reservation ending after it (whole-card claims rule it out too), takes one ending before it, and nothing running is stopped. Check: on the Admin Pools page put a card in maintenance two hours ahead; reserve for one hour (placed on that card is allowed) and for one day (not placed on it); the claim's selector excludes the card; `status.maintenance` of the `GPUPool` names the teams.
- [ ] **Pod stop timing of Reclaim now.** The controller stops the pods that use the claim at once, each within its own termination grace period but at most `stopGracePeriod` (10 minutes by default, counted from when the pod's termination began), then deletes the claim; the DRA driver must free the device after it. Check: Reclaim now on a reservation with a pod running (step 5.3), time from the click to the pod gone, to the claim gone and to the slice free in `nvidia-smi mig -lgi` and in the ResourceSlices; the billing record ends `Reclaimed` at the time the pods are gone.
- [ ] **The release does not wait for deleted pods (decision 46).** The first real-GPU test (Kubernetes 1.35) found that the resourceclaim controller refuses claims carrying the reservation's `reservedFor` entry and never drops deleted pods from them; the controller now prunes those entries itself. Check: reserve, run a pod on the claim (step 5.3), delete the pod, then `oc get resourceclaim gpur-<name> -o jsonpath='{.status.reservedFor}'` lists only the reservation within a minute, the allocation pod `gpur-<name>-alloc` never stays listed, and My reservations says no pod uses it; delete the reservation with no pod: the reservation and the claim are gone within seconds, the slice is free in `nvidia-smi mig -lgi`, the billing interval closes at the release; Reclaim now on a reservation whose pod is running stops it and the record ends `Reclaimed` (also when pressed while the release is already stopping pods); `opengpuaas_claim_stale_consumers_pruned_total` counts the pruned entries; the kube-controller-manager log may still show "unsupported ReservedFor entry" (the upstream behaviour), harmlessly.
- [ ] **The waiting list on real sizes.** With every slice of one size reserved, two more reservations of that size wait `NoCapacity` at positions 1 and 2; when a slice is released the oldest is placed first and the place of the other moves. In a whole-card pool all waiting requests share one list and the oldest one that fits is placed, so a smaller request may go before an older larger one (the owner has not decided on strict order). Check: the chip "Waiting" and its place on My reservations, `opengpuaas_waiting_list_length` and `opengpuaas_waiting_list_oldest_seconds`.

### 7.7 Questions that version 0.3 depends on

Version 0.3 (re-cutting and own-card slicing) starts only after these are answered. They need a free card you may re-cut and, for the last, a reboot.

- [ ] **A busy slice survives a re-cut of its card.** A pod on a busy slice keeps running while a free slice of the same card is destroyed and re-created. Check: with a pod running on one slice, destroy and re-create only a free slice of the same card with `nvidia-smi mig`, and watch the pod and its `nvidia-smi`.
- [ ] **A slice no longer published.** After a re-cut and a plugin restart, a reservation whose slice is gone is flagged `DevicePublished=False`, kept and counted, and cannot be renewed. Check: `oc get gpur <name> -o yaml` conditions, and the Admin Reservations tab.
- [ ] **A node gone after a preemption (decision 49).** The second real-GPU test found a reservation left `Reserved`, `DevicePublished=True`, `CardHealthy=Recovered` on a spot node that had been deleted and replaced under another name. Check: with a reservation on a spot node, let it be preempted (or delete the node); within a minute of the Node and its ResourceSlices being gone, `oc get gpur <name> -o yaml` shows `DevicePublished=False` with "the node <name> ... no longer exists" and `CardHealthy=False/Gone`, the reservation is kept, an extension is refused, and deleting it releases the claim. Restarting the driver's plugin alone (the Node kept) must not flag anything. Record whether the site's spot nodes come back under the same Node name: with the same name the replacement registers before a recheck lands and decision 49 does not flag (a known residual).
- [ ] **Other cards untouched.** The other cards of the node are unaffected by a re-cut of one. Check: a pod on card 1 during the re-cut of card 0.
- [ ] **The driver plugin restart.** Restarting the driver's GPU plugin leaves running pods alone and the busy slice keeps its device name. Check: restart the plugin with a pod running, compare the device name in the ResourceSlice before and after.
- [ ] **MIG Manager.** Whether MIG Manager is present in the DRA install of the GPU Operator and whether it reverts a layout cut by hand. Check: `oc get pods -n nvidia-gpu-operator`, then cut by hand and watch the layout for some minutes. Also record the names of MIG Manager and of the driver's kubelet-plugin DaemonSet, and whether the A100 profile combinations in the install guide hold.
- [ ] **After a reboot.** What restores the static slices after a node reboot. Check: reboot the node and read `nvidia-smi mig -lgi` and the ResourceSlices when it is back.

If the plugin restart disturbs running pods, 0.3's feature falls back to "cut once, when the card is taken".
