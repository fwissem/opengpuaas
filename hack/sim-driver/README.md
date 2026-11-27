# Simulated DRA driver (development only)

This directory packages the upstream simulated Dynamic Resource Allocation driver,
[`kubernetes-sigs/dra-example-driver`](https://github.com/kubernetes-sigs/dra-example-driver)
at tag `v0.5.0`, so that a cluster without GPUs can still publish a fake GPU
inventory that can be sliced. It is test tooling for development clusters. A
real GPU cluster uses the NVIDIA DRA driver instead; do not run both.

The image is rebuilt from the upstream source tarball (SHA-256 verified) with
the UBI Go toolset and runs on UBI micro; both base images are pinned by digest
in the `Containerfile`. Only the kubelet plugin is built.

## Why it runs privileged

The plugin registers with the kubelet through hostPath directories
(`/var/lib/kubelet/plugins_registry`, `/var/lib/kubelet/plugins`) and writes CDI
specs to `/var/run/cdi`. That needs hostPath and a privileged container, so the
ServiceAccount is bound to the `privileged` SCC (`scc-privileged-binding.yaml`)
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
environment to the SHA-256 of that tag's archive.

## Deploy

The base uses the placeholder image `quay.io/example/dra-example-driver:v0.5.0`.
Copy `deploy/overlays/example` (to a sibling directory under `deploy/overlays/`, since it references `../../base`), set `images:` to your registry and apply it:

```sh
oc apply -k <your-overlay>
```

## Check

```sh
oc -n dra-sim-driver get ds,pods
oc get deviceclass gpu.example.com
oc get resourceslices
```

With the default ConfigMap (2 cards, 4 partitions) each node publishes two
ResourceSlices. Devices are named `gpu-0-partition-0` .. `gpu-0-partition-3`,
`gpu-0-full`, and the same for `gpu-1`. Each card is a CounterSet
(`gpu-<i>-counters`, 80Gi memory and 100 compute): four partitions of 20Gi, or
one full device that consumes the whole card.

`example-claim.yaml` (namespace `my-namespace`) requests one partition and runs a
Pod that prints its environment. Expect CDI-injected variables such as
`GPU_DEVICE_*`. Allocation details also appear in `oc get resourceclaim -o yaml`
under `status.devices` (uuid, model, driverVersion).

## Change the inventory

Edit `deploy/base/configmap.yaml` (`NUM_DEVICES`, `GPU_PARTITIONS`), apply, then
`oc -n dra-sim-driver rollout restart ds/dra-example-driver-kubeletplugin`.
`GPU_PARTITIONS: "0"` publishes whole cards only.

## Remove

```sh
oc delete -k <your-overlay>
```

## Known limits

- Partitions are equal-sized only.
- Every card has a fixed 80Gi and the model name `LATEST-GPU-MODEL`.
- Needs the `privileged` SCC.
- CRI-O must read CDI specs from `/var/run/cdi`; this is expected on OpenShift but
  must be confirmed at deploy time (check that the consuming Pod sees `GPU_DEVICE_*`).
- Nothing is actually isolated or accelerated: the devices are fake.
