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

## Two pools

A pool is a DeviceClass that selects one product name (the `model` attribute) of
one driver. One image serves two DaemonSets, each with its own driver name:

| | Pool A | Pool B |
|---|---|---|
| DeviceClass | `gpu-a.example.com` | `gpu-b.example.com` |
| Driver name (= attribute domain) | `gpu-a.example.com` | `gpu-b.example.com` |
| Model | `SIM-A-80GB` | `SIM-B-80GB` |
| DaemonSet / ConfigMap | `dra-sim-driver-a` / `sim-driver-a-config` | `dra-sim-driver-b` / `sim-driver-b-config` |
| Cards per node | 2 | 1 |
| Partitions per card | 4 x 20Gi | 2 x 40Gi |
| Devices per node | `gpu-0-partition-0..3`, `gpu-0-full`, `gpu-1-partition-0..3`, `gpu-1-full` | `gpu-0-partition-0..1`, `gpu-0-full` |
| Full device | 80Gi (compute 100) | 80Gi (compute 100) |

Partitions are 20Gi / compute 25 (A) and 40Gi / compute 50 (B). Each card is a
CounterSet (`gpu-<i>-counters`, 80Gi memory, 100 compute): consumed by its
partitions, or by one full device that takes the whole card.

The earlier single `gpu.example.com` class and `dra-example-driver-kubeletplugin`
DaemonSet are gone. On a cluster that ran the earlier layout delete them, plus
`sim-driver-config` and `dra-example-driver-kubeletplugin-metrics`. Each instance
now has its own ServiceAccount, ClusterRole (claim status writes limited to its
own driver name) and bindings; after applying, delete the shared ones the earlier
layout created: ServiceAccount `dra-example-driver`, ClusterRole
`dra-example-driver-role`, ClusterRoleBindings `dra-example-driver-role-binding`
and `dra-example-driver-scc-privileged`, Role `dra-example-driver-pods-role` and
RoleBinding `dra-example-driver-pods-role-binding`.

The two instances coexist on a node because everything the plugin writes is
keyed by the driver name: the kubelet plugin directory
`/var/lib/kubelet/plugins/<driver>` (sockets and `checkpoint.json`), the
registration socket `<driver>-reg.sock`, and the CDI spec kind `k8s.<driver>/gpu`.
Health and metrics ports are pod ports (no hostNetwork), so they do not collide.

## Patches

`patches/` holds unified diffs applied to the upstream tree by the
`Containerfile` (`patch -p1 --fuzz=0`, in file-name order; `patch` is part of
the go-toolset image):

- `0001-configurable-gpu-model.patch`: `--gpu-model` / `GPU_MODEL`, default
  `LATEST-GPU-MODEL`.
- `0002-configurable-gpu-memory.patch`: `--gpu-memory` / `GPU_MEMORY`, default
  `80Gi` (a resource quantity; partitions get an equal share).

With no env set the image behaves exactly like upstream. The patches are
written against `v0.5.0`; for another version rebase them (the build fails
rather than guessing).

After the patches the build raises `golang.org/x/net`, `go.opentelemetry.io/otel`, `go.opentelemetry.io/otel/trace` and `go.etcd.io/etcd/client/pkg/v3` to the smallest versions that fix the advisories the registry scan reported against upstream's module graph.

## Add a third pool

1. Copy `deploy/base/daemonset-b.yaml` to `daemonset-c.yaml` and replace the
   pool name (`-b`, `pool: b`, `gpu-b.example.com`) with the new one.
2. Add `sim-driver-c-config` to `configmap.yaml` and a metrics Service to
   `service.yaml` (copy the B entries).
3. Add a DeviceClass to `deviceclass.yaml` selecting the new driver and model.
4. Add the new driver name to `resourceNames` of the `resourceclaims/driver`
   rule in `clusterrole.yaml`.
5. List `daemonset-c.yaml` in `deploy/base/kustomization.yaml`.

## Why it runs privileged

The plugin registers with the kubelet through hostPath directories
(`/var/lib/kubelet/plugins_registry`, `/var/lib/kubelet/plugins`) and writes CDI
specs to `/var/run/cdi`. That needs hostPath and a privileged container, so the
ServiceAccount of each instance (`dra-sim-driver-a`, `dra-sim-driver-b`) is bound to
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
for both DaemonSets, so one `images:` override covers them.
Copy `deploy/overlays/example` (to a sibling directory under `deploy/overlays/`, since it references `../../base`), set `images:` to your registry and apply it:

```sh
oc apply -k <your-overlay>
```

## Check

```sh
oc -n dra-sim-driver get ds,pods
oc get deviceclass gpu-a.example.com gpu-b.example.com
oc get resourceslices
```

Each pool publishes its own ResourceSlices (driver `gpu-a.example.com` or
`gpu-b.example.com`); see "Two pools" for the device names and sizes.

`example-claim.yaml` (namespace `my-namespace`) requests one pool A partition and
runs a Pod that prints its environment. Expect CDI-injected variables such as
`GPU_DEVICE_*`. Allocation details also appear in `oc get resourceclaim -o yaml`
under `status.devices` (uuid, model, driverVersion).

## Change the inventory

Edit `deploy/base/configmap.yaml` (`NUM_DEVICES`, `GPU_PARTITIONS`, `GPU_MODEL`,
`GPU_MEMORY` per pool), apply, then
`oc -n dra-sim-driver rollout restart ds/dra-sim-driver-a` (or `-b`).
`GPU_PARTITIONS: "0"` publishes whole cards only.

## Remove

```sh
oc delete -k <your-overlay>
```

## Known limits

- Partitions are equal-sized only.
- Within a pool all cards share one model and memory size.
- Needs the `privileged` SCC.
- CRI-O must read CDI specs from `/var/run/cdi`; this is expected on OpenShift but
  must be confirmed at deploy time (check that the consuming Pod sees `GPU_DEVICE_*`).
- Nothing is actually isolated or accelerated: the devices are fake.
