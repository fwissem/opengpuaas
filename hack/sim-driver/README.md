# Simulated DRA driver (development only)

This directory packages the upstream simulated Dynamic Resource Allocation driver,
[`kubernetes-sigs/dra-example-driver`](https://github.com/kubernetes-sigs/dra-example-driver)
at tag `v0.5.0`, so that a cluster without GPUs can still publish a fake GPU
inventory that can be sliced. It is test tooling for development clusters. A
real GPU cluster uses the NVIDIA DRA driver instead; do not run both.

The image is rebuilt from the upstream source tarball (SHA-256 verified) with
the UBI Go toolset and runs on Red Hat Hardened Images (hi/static); both base images are pinned by digest
in the `Containerfile`. Only the kubelet plugin is built. Two small local
patches (see "Patches") make the card model and memory configurable.

## Three pools

A pool is a DeviceClass that selects one product name (the `model` attribute) of
one driver. One image serves three DaemonSets, each with its own driver name:

| | Pool A | Pool B | Pool C |
|---|---|---|---|
| DeviceClass | `gpu-a.example.com` | `gpu-b.example.com` | `gpu-c.example.com` |
| Driver name (= attribute domain) | `gpu-a.example.com` | `gpu-b.example.com` | `gpu-c.example.com` |
| Model | `SIM-A-80GB` | `SIM-B-80GB` | `SIM-C-80GB` |
| DaemonSet / ConfigMap | `dra-sim-driver-a` / `sim-driver-a-config` | `dra-sim-driver-b` / `sim-driver-b-config` | `dra-sim-driver-c` / `sim-driver-c-config` |
| Cards per node | 2 | 1 | 2 |
| Partitions per card | 4 x 20Gi | 2 x 40Gi | 2 x 40Gi |
| Devices per node | `gpu-0-partition-0..3`, `gpu-0-full`, `gpu-1-partition-0..3`, `gpu-1-full` | `gpu-0-partition-0..1`, `gpu-0-full` | `gpu-0-partition-0..1`, `gpu-0-full`, `gpu-1-partition-0..1`, `gpu-1-full` |
| Full device | 80Gi (compute 100) | 80Gi (compute 100) | 80Gi (compute 100) |
| Class selects | every device of the model | every device of the model | the full 80Gi devices only |

The table above is dynamic MIG (`deploy/overlays/dynamic`); the base publishes
the static layouts of "Static MIG" below.

Partitions are 20Gi / compute 25 (A) and 40Gi / compute 50 (B, C). Each card is a
CounterSet (`gpu-<i>-counters`, 80Gi memory, 100 compute): consumed by its
partitions, or by one full device that takes the whole card.

Pool C is the whole-card pool: its class matches the full devices only, so the
pool is two whole cards on the node and its partitions belong to no pool.

The earlier single `gpu.example.com` class and `dra-example-driver-kubeletplugin`
DaemonSet are gone. On a cluster that ran the earlier layout delete them, plus
`sim-driver-config` and `dra-example-driver-kubeletplugin-metrics`. Each instance
now has its own ServiceAccount, ClusterRole (claim status writes limited to its
own driver name) and bindings; after applying, delete the shared ones the earlier
layout created: ServiceAccount `dra-example-driver`, ClusterRole
`dra-example-driver-role`, ClusterRoleBindings `dra-example-driver-role-binding`
and `dra-example-driver-scc-privileged`, Role `dra-example-driver-pods-role` and
RoleBinding `dra-example-driver-pods-role-binding`.

The instances coexist on a node because everything the plugin writes is
keyed by the driver name: the kubelet plugin directory
`/var/lib/kubelet/plugins/<driver>` (sockets and `checkpoint.json`), the
registration socket `<driver>-reg.sock`, and the CDI spec kind `k8s.<driver>/gpu`.
Health and metrics ports are pod ports (no hostNetwork), so they do not collide.

No instance runs on a node labelled `opengpuaas.io/gpu-stack=whole`, as
`docs/install.md` asks of NVIDIA's plugin, and only B runs on one labelled
`dra-sim-driver/only-b`, which the GPU stack switch scenario of `test/e2e` sets.

## Patches

`patches/` holds unified diffs applied to the upstream tree by the
`Containerfile` (`patch -p1 --fuzz=0`, in file-name order; `patch` is part of
the go-toolset image):

- `0001-configurable-gpu-model.patch`: `--gpu-model` / `GPU_MODEL`, default
  `LATEST-GPU-MODEL`.
- `0002-configurable-gpu-memory.patch`: `--gpu-memory` / `GPU_MEMORY`, default
  `80Gi` (a resource quantity; partitions get an equal share).
- `0003-static-mig-layout.patch`: `--mig-layout` / `MIG_LAYOUT`, default empty
  (see "Static MIG").
- `0004-device-health.patch`: `--unhealthy-cards` / `UNHEALTHY_CARDS`, default
  empty (see "Device health").
- `0005-driver-versions.patch`: see "Driver and CUDA versions".
- `0006-several-models-per-driver.patch`: `--gpu-models` / `GPU_MODELS`,
  default empty (see "Two models under one driver").

With no env set the image behaves exactly like upstream, but for the versions
of patch 0005 (see "Driver and CUDA versions"). The patches are
written against `v0.5.0`; for another version rebase them (the build fails
rather than guessing). After a patch change, rebuild the image and re-apply the
DaemonSets before the e2e suite: `make sim-mode` applies only the ConfigMaps and
DeviceClasses, and the image tag does not change, so a stale image goes
unnoticed (patch 0005: the pools then show driver 1.0.0 and no CUDA version).

After the patches the build raises `golang.org/x/net`, `go.opentelemetry.io/otel`, `go.opentelemetry.io/otel/trace` and `go.etcd.io/etcd/client/pkg/v3` to the smallest versions that fix the advisories the registry scan reported against upstream's module graph.

## Static MIG

The base publishes static MIG, the default (decision 26): `MIG_LAYOUT` (patch
0003, read from each pool's ConfigMap) publishes a fixed layout, as the NVIDIA
driver does with static MIG. `deploy/overlays/dynamic` empties it for dynamic
MIG (Technology Preview): counters, equal partitions and a full device per
card, pool B one card, pool C's class the full 80Gi devices.
`make sim-mode MODE=static|dynamic` switches a running cluster (the driver's
ConfigMaps and classes, the application's `migMode`, a restart, a wait for
the GPUPools). The layout syntax:

- cards are separated by `;` and the last group repeats for the remaining
  cards; a group is `none` or a comma list of slice memories whose sum is at
  most `GPU_MEMORY` (otherwise the plugin panics at start);
- a card cut into slices publishes `gpu-<i>-partition-<j>`, one per slice, with
  `type: mig`, `parentUUID` and `uuid` (both the card's), `partition: j`, a fake
  `profile` and the slice's `memory`; no counter set, no full device;
- a `none` card publishes one device `gpu-<i>` with `type: gpu` and
  `memory = GPU_MEMORY`.

`GPU_PARTITIONS` is then ignored. The layout is read once at start: change the
ConfigMap, then `oc -n dra-sim-driver rollout restart ds/dra-sim-driver-<x>`,
like a re-cut on real hardware followed by a restart of the driver's plugin.

## Device health

`UNHEALTHY_CARDS` (patch 0004, in each pool's ConfigMap, empty by default)
reports cards unhealthy, for the card health tests: a comma list of
`<card index>=<reason>`.

- `memoryErrors` or `offBus`: every device of the card carries the taint
  `<driver>/unhealthy=<reason>:NoSchedule` (`Device.Taints` in the
  ResourceSlice), as a driver reports a faulty GPU. The API server keeps the
  taint only with the `DRADeviceTaints` feature gate on; without it the taint
  is dropped and the card looks healthy.
- `gone`: none of the card's devices is published, as a card that dropped off
  the bus.

An unknown reason or index panics at start. Like `MIG_LAYOUT`, it is read once
at start: change the ConfigMap, then restart the DaemonSet.

The base (and `deploy/overlays/static`, which adds nothing) sets the
development layouts:

| Pool | `NUM_DEVICES` | `MIG_LAYOUT` | Sizes | Class |
|---|---|---|---|---|
| A | 2 | `20Gi,20Gi,20Gi,20Gi` | 20Gi | every device of the model |
| B | 2 | `40Gi,40Gi;80Gi` | 40Gi, 80Gi (card 2 is one 80Gi slice, not a whole card) | every device of the model |
| C | 2 | `none` | 80Gi (two whole GPUs) | `type == "gpu"` |

## Driver and CUDA versions

`0005-driver-versions.patch` adds `--driver-version` / `DRIVER_VERSION`
(default `580.65.06`) and `--cuda-version` / `CUDA_VERSION` (default `13.0`).
Every device publishes `driverVersion` and `cudaDriverVersion` as version
attributes, normalised to semantic versions as the NVIDIA DRA driver publishes
them: `580.65.06` becomes `580.65.6`, `13.0` becomes `13.0.0`. Empty
`DRIVER_VERSION` keeps upstream's `1.0.0`; empty `CUDA_VERSION` publishes no
`cudaDriverVersion`. A value that is not one to three dot-separated numbers
panics at start. Each pool's ConfigMap sets them: pools A and B `580.65.06` /
`13.0`, pool C `570.172.08` / `12.8`, so the pages show that pools differ.
Read once at start, like `MIG_LAYOUT`.

## Two models under one driver

`0006-several-models-per-driver.patch` adds `--gpu-models` / `GPU_MODELS`:
one model per card, separated by `;`, the last one repeating for the
remaining cards (as `MIG_LAYOUT`'s groups). Empty keeps `GPU_MODEL` for every
card. A card's slices and partitions carry its model. An empty model in the
list panics at start. Read once at start.

It proves decision 48 on the development cluster: one pool per card model
under one driver, next to a broad class over the whole driver, as the GPU
Operator's `gpu.nvidia.com` is over the NVIDIA driver.
`deploy/components/models-d`, which `deploy/overlays/static` and
`deploy/overlays/dynamic` include, runs a fourth instance:

| Driver | `NUM_DEVICES` | `GPU_MODELS` | `MIG_LAYOUT` | Classes |
|---|---|---|---|---|
| `gpu-d.example.com` | 2 | `SIM-D1-80GB;SIM-D2-80GB` | `none` (both modes) | `sim-d1-80gb.gpu-d.example.com` and `sim-d2-80gb.gpu-d.example.com` (one model each), `vendor.gpu-d.example.com` (the whole driver) |

`deploy/components/protected-c`, which the same two overlays include, adds
`vendor.gpu-c.example.com`, selecting every device of pool C's driver: the
real NVIDIA shape, a broad class over a pool's driver.

The development install does not make the two per-model classes pools, so
nothing that counts pools changes; it lists `vendor.gpu-d.example.com` and
`vendor.gpu-c.example.com` in `protectedDeviceClasses` (the parameter
ConfigMap and the three user-side policies), which
`test/e2e/protected_test.go` requires. Without `vendor.gpu-c.example.com`
there, preflight check 14 fails and the operator holds the install (the OLM
scenario takes the list from `E2E_OLM_PROTECTED`). `make sim-mode`
applies only ConfigMaps and DeviceClasses and restarts pools A to C: apply
the overlay itself once to create driver D, with an image built with patch
0006 (without it both cards publish `GPU_MODEL`).

## Add another pool

Pool C was added this way (copy its entries, replace `-c`, `pool: c` and
`gpu-c.example.com`):

1. Copy `deploy/base/daemonset-c.yaml` to a new `daemonset-<x>.yaml`.
2. Add `sim-driver-<x>-config` to `configmap.yaml` and a metrics Service to
   `service.yaml`.
3. Add a DeviceClass to `deviceclass.yaml` selecting the new driver and model.
4. Add a ServiceAccount, a ClusterRole whose `resourceclaims/driver` rule names
   only the new driver, its ClusterRoleBinding, its RoleBinding in
   `rolebinding.yaml` and its binding in `scc-privileged-binding.yaml`.
5. List `daemonset-<x>.yaml` in `deploy/base/kustomization.yaml`.
6. List the new driver name in every place the application lists its pools
   (`grep gpu-c.example.com` finds them):
   - `--pools` of the controller (`deploy/base/controller/deployment.yaml`) and
     of the portal (`deploy/base/portal/deployment.yaml`);
   - `pools` in `deploy/base/policies/params.yaml`;
   - the `pools` literal of the five policies that list them:
     `controller-restrictions-claims`, `gpu-claim-write-protection`,
     `gpu-claim-template-write-protection`, `gpu-extended-resource-protection`
     and `gpupool-write-protection`;
   - the comments of `deploy/overlays/example/kustomization.yaml`;
   - the operator's defaults, one list: `DefaultPools` in
     `internal/operator/settings.go`.

   Then run `make operator-manifests` (re-renders the operator's embedded
   `internal/operator/manifests/base.yaml`) and `make bundle` (regenerates the
   ClusterServiceVersion's sample). `make generate-check` covers only the API
   code and the CRDs; the unit tests of `make verify` fail while either of the
   two files is stale. In the envtest suite, add the pool to `testPools`
   (`internal/controller/suite_test.go`) too.

## Why it runs privileged

The plugin registers with the kubelet through hostPath directories
(`/var/lib/kubelet/plugins_registry`, `/var/lib/kubelet/plugins`) and writes CDI
specs to `/var/run/cdi`. That needs hostPath and a privileged container, so the
ServiceAccount of each instance (`dra-sim-driver-a`, `-b`, `-c`) is bound to
the `privileged` SCC (`scc-privileged-binding.yaml`)
and the namespace is labelled for privileged Pod Security. The NVIDIA driver on
a real cluster has the same need. The upstream `system-node-critical` priority
class is dropped because it is not usable outside `openshift-*` and `kube-system`.

## Build

```sh
hack/sim-driver/build.sh <image-ref> [driver-version]
hack/sim-driver/build.sh --no-push <image-ref>
```

It runs `podman build` then `podman push --digestfile` and prints the pushed
digest. For a version other than `v0.5.0`, set `DRIVER_SHA256` in the
environment to the SHA-256 of that tag's archive (and rebase the patches).

## Deploy

The base uses the placeholder image `quay.io/example/dra-example-driver:v0.5.0`
for all DaemonSets, so one `images:` override covers them.
Copy `deploy/overlays/example` (to a sibling directory under `deploy/overlays/`, since it references `../../base`), set `images:` to your registry and apply it:

```sh
oc apply -k <your-overlay>
```

## Check

```sh
oc -n dra-sim-driver get ds,pods
oc get deviceclass gpu-a.example.com gpu-b.example.com gpu-c.example.com
oc get resourceslices
```

Each pool publishes its own ResourceSlices (driver `gpu-a.example.com`,
`gpu-b.example.com` or `gpu-c.example.com`); see "Three pools" for the device
names and sizes.

`example-claim.yaml` (namespace `my-namespace`) requests one pool A partition and
runs a Pod that prints its environment. Expect CDI-injected variables such as
`GPU_DEVICE_*`. Allocation details also appear in `oc get resourceclaim -o yaml`
under `status.devices` (uuid, model, driverVersion).

## Change the inventory

Edit `deploy/base/configmap.yaml` (`NUM_DEVICES`, `GPU_PARTITIONS`, `GPU_MODEL`,
`GPU_MEMORY` per pool), apply, then
`oc -n dra-sim-driver rollout restart ds/dra-sim-driver-a` (or `-b`, `-c`).
`GPU_PARTITIONS: "0"` publishes whole cards only.

## Remove

```sh
oc delete -k <your-overlay>
```

## Known limits

- Dynamic partitions are equal-sized only (a static layout may mix sizes).
- Within a pool all cards share one model and memory size.
- Needs the `privileged` SCC.
- CRI-O must read CDI specs from `/var/run/cdi`; this is expected on OpenShift but
  must be confirmed at deploy time (check that the consuming Pod sees `GPU_DEVICE_*`).
- Nothing is actually isolated or accelerated: the devices are fake.
