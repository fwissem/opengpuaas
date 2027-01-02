# Install guide

This guide takes a cluster administrator from an empty cluster to a working OpenGPUaaS: prerequisites, the private overlay, preflight checks, install, granting the portal administrator role, giving namespaces a team, creating GPU quotas, verifying, upgrading and uninstalling. It is written for a reader who knows OpenShift but not this project. The install machine needs `oc`, bash with coreutils, awk and sed (and `curl` for preflight check 19), and a copy of the release you install: clone the repository at its tag, or unpack the source archive of the tag, and run every `scripts/` and `deploy/` path below from its root. On Windows use Git Bash and `/c/...` style paths: `realpath --relative-to` prints an absolute `C:/...` path there, which Kustomize refuses.

## Prerequisites

- OpenShift 4.22 or 5: the versions OpenGPUaaS is tested on. `scripts/preflight.sh` refuses a release older than 4.21, the first with DRA generally available; it lets 4.21 pass, but the product has not been tested there. It also checks that `resource.k8s.io` serves `resourceslices` and `deviceclasses`.
- A DRA GPU driver that publishes `ResourceSlice` objects, with one `DeviceClass` per card model. Each such class is a pool. On a cluster without GPUs, the simulated driver in `hack/sim-driver` stands in; it is for development only and must not run next to the NVIDIA driver. Its patches add the static MIG layouts (`MIG_LAYOUT`, patch 0003), unhealthy cards (`UNHEALTHY_CARDS`, patch 0004), driver and CUDA versions (`DRIVER_VERSION`, patch 0005) and several card models under one driver (`GPU_MODELS`, patch 0006); see `hack/sim-driver/README.md`. The guide was written and exercised on the simulated driver; on real cards the classic route (below) was tested on the lab A100 80GB (phase H 7 Dec 2026 and the final campaign 11 Dec 2026), and [real-gpu-test.md](real-gpu-test.md) lists what is left to re-check. Both application and simulated-driver images end on Red Hat Hardened Images (hi/static), pinned by digest, and the application is one image with several entry points.
- Every pool DeviceClass carries a selector `device.driver == "<driver>"`, alone or joined to the rest by a top-level `&&`, with no `||` or `?` at the top level (`device.driver == "<driver>" && (a || b)` is fine) (the simulated driver's classes do), so that its driver is known.
- **The NVIDIA classes** (GPU Operator 26.7). The classic route is the recommended one (see "Recommended NVIDIA setup" under "Cut a static MIG layout" below) and its classes are listed as protected the same way; the rest of this bullet was written for the GPUCluster route. The GPU Operator creates `gpu.nvidia.com`, `mig.nvidia.com` and `vfio.gpu.nvidia.com` and recreates them if deleted. Leave them, and list them as protected classes: `spec.protectedDeviceClasses` with the operator; with Kustomize, the parameter ConfigMap's `protectedDeviceClasses` key and the `protectedDeviceClasses` literal of `gpu-claim-write-protection`, `gpu-claim-template-write-protection` and `gpu-extended-resource-protection` (`deploy/overlays/nvidia-example` carries the patches). Users and the controller can then claim nothing through them, and they are never offered. `scripts/preflight.sh` (check 14) and the operator (`PoolsAvailable` false, reason `UnprotectedDeviceClasses`) refuse the install until they are listed; the controller warns at start. A protected class cannot also be a pool. **`gpu.nvidia.com` must be protected, never a pool:** the GPU Operator re-applies its DCGM exporter and validator templates on it at every reconcile; as a pool every re-apply is refused and its `GPUCluster` stops reconciling. (`mig.nvidia.com` as a pool with the two others protected works as an interim shape.)
- **The GPU Operator's device plugin off on the pool nodes** (decision 55). On the classic route it is on by default and hands a card to any pod that asks for `nvidia.com/gpu` or `nvidia.com/mig-*`, outside OpenGPUaaS. Turn it off with a setting that cannot drift back: `devicePlugin.enabled: false` in the ClusterPolicy when no GPU outside the pools needs it, else the label `nvidia.com/gpu.deploy.device-plugin=false` in the node template of the pool nodes' MachineSet as well as on the nodes (a label set on a node alone is missing on a node added or replaced later). Preflight check 23 fails while a pool node advertises such a resource (`scripts/preflight.sh --check device-plugin [overlay dir]` runs only that check; with no GPU node up it only warns that no node publishes a ResourceSlice, so run it again once the node is up); `gpu-extended-resource-protection` refuses those names in namespaces with a team only, so in other namespaces the device plugin kept off is the only protection, and nothing re-checks it after the install. If the GPU Operator's sandbox workloads run on pool nodes, add their device plugins' names (such as `nvidia.com/GA100_A100_PCIE_40GB`) to `devicePluginResourceNames`; `nvidia.com/*` would also refuse other operators' resources under that domain.
- **One DeviceClass per card model**, pinned to the driver and selecting one product name, for example `device.driver == "gpu.nvidia.com" && device.attributes["gpu.nvidia.com"].productName == "NVIDIA A100-SXM4-80GB"`. List these classes as the pools. Admin > Pools hands out this manifest for any model of a pool's driver without a pool, and `deploy/overlays/nvidia-example` carries one (`a100-80gb.yaml`, one file per model). Create them before the preflight: `oc apply -f <your copy of nvidia-example>/a100-80gb.yaml`. The overlay lists the file as a resource too, so the install then finds the class unchanged. The product name is read from a ResourceSlice (`oc get resourceslices -o yaml`, attribute `productName`), so it is known only once a GPU node has published; the file holds the one of the A100 80GB, so change it for another model.
- **What the protection does not cover.** A ResourceClaim of a pool or protected class that was made before the install, or before the pool was listed: it keeps its GPU, or gets one, without a reservation. And the GPU Operator's own DCGM exporter and validator templates (admin access, in `nvidia-gpu-operator`). A pod that uses an older ResourceClaimTemplate of a pool or protected class gets no GPU: its claim is refused, so it **stays pending**, with the refusal in its events, until its owner deletes it and asks for a GPU with a reservation. Other templates, of any driver, work as before. Preflight check 20 lists every template and claim of a pool or protected class that is not OpenGPUaaS's (a warning; those that ask only admin access to a protected class, like the GPU Operator's two and the claims made from them, are named as not counted: check 21 covers their namespaces): check that no other namespace holds one, and let only cluster administrators create pods in `nvidia-gpu-operator`. A claim or template whose every request asks admin access, with no device configuration or constraint, is let through for a protected class (never for a pool), which Kubernetes allows only in namespaces labelled `resource.kubernetes.io/admin-access`; the GPU Operator's two templates are of that shape (confirmed on a real cluster; their admission with the class protected is shown by the tests, the lab re-check is pending: [real-gpu-test.md](real-gpu-test.md), "The GPU Operator's templates after the install"). A cluster administrator (the `cluster-admin` role) can always delete a stuck claim, template or allocation pod (the admin guide's "Protected classes", break-glass). In such a namespace whoever may create claims or pods can use, fill and observe every device of a protected class, the GPUs other teams hold included: preflight check 21 lists the labelled namespaces, keep the label to `nvidia-gpu-operator`. See also preflight check 16 (it fails on a project request template that sets the label) and the GPU Operator's ServiceAccount (`PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS`, "Preflight" below): an acknowledged namespace writer is thereby trusted with admin access too.
- Every other DeviceClass must be a pool, a protected class, be disabled in the driver's installation, or be pinned by a selector `device.driver == "<driver>"` to a driver that is not a pool driver. A class outside these lists could let a user claim a GPU outside the rules, and the preflight and the operator refuse it as above. A class pinned to no driver that you know to be harmless (another vendor's, say) can be acknowledged: `PREFLIGHT_ACKNOWLEDGED_CLASSES=a,b scripts/preflight.sh ...`, and `spec.acknowledgedDeviceClasses` with the operator; a class pinned to a pool driver cannot.
- Create the pools' DeviceClasses before installing. While a pool has no DeviceClass its drivers are unknown, so no other class can be proved safe: the preflight fails and the operator holds the install (`PoolsAvailable` false, reason `DeviceClassMissingUnprotected`) as long as any other DeviceClass that is not acknowledged exists.
- `oc`, logged in as a cluster administrator. The install creates cluster-scoped objects (CRD, ClusterRoles and bindings, admission policies and bindings, an OAuthClient) and a namespace.
- The container images, reachable from the cluster: the project image (built from this repository; the project's repository is `quay.io/fer_wissem/opengpuaas`, or build your own), and the Red Hat `oauth-proxy` image. The allocation pod runs the project image too (its `/usr/local/bin/hold`). On a disconnected site, point both at your mirror. The allocation pod pulls the project image from each tenant namespace with that namespace's default ServiceAccount, so a private registry needs a cluster-wide pull secret (the global pull secret on OpenShift) or a mirror configured for the whole cluster; a pull secret in one namespace is not enough.
- The OpenShift platform monitoring stack (`openshift-monitoring`, present on every OpenShift cluster), which scrapes the metrics of the controller and the portal by default; or, with the install option `user-workload-monitoring`, user workload monitoring, which a cluster administrator enables once. See "Monitoring" below.

## The private overlay

Copy the example overlay to a location outside the repository and edit the copy. Keep real registry hosts, digests, pool names and the route host out of the public repository.

```sh
cp -r deploy/overlays/example ../my-overlay
```

Edit `kustomization.yaml` in the copy. The `resources` entry must point at the base (`../../base` in the example) by a relative path: Kustomize refuses an absolute one ("cannot be absolute"). Change it to the path from the copy to `deploy/base` of the release you install, for example `realpath --relative-to=../my-overlay deploy/base`. (A remote base, `https://github.com/fwissem/opengpuaas//deploy/base?ref=<commit>`, pinned by commit since a tag can be moved, also works where the machine reaches GitHub, which a disconnected site does not.) The `images` entries and the patches are yours to fill in.

For the NVIDIA DRA driver, `deploy/overlays/nvidia-example` sets the device attributes confirmed on a real driver (`productName`, `parentUUID`, `type`, `driverVersion`, `cudaDriverVersion`; no position attribute; confirmed on MIG devices, whole GPUs still to verify) on top of the example overlay: copy both directories side by side, the copy of `example` keeping that name (or change `../example` in the copy of `nvidia-example`), set the base path in the copy of `example`, and apply the copy of `nvidia-example`:

```sh
cp -r deploy/overlays/example ../example
cp -r deploy/overlays/nvidia-example ../nvidia-example
# edit ../example/kustomization.yaml: the base path and the image digests; then
scripts/install.sh ../nvidia-example
```

The digests live only in the copy of `example`; the directory you give to the scripts is the copy of `nvidia-example`.

The image digests: pin each image by the digest of its manifest list when it is multi-arch (the project image and the Red Hat oauth-proxy are), so every node architecture can pull it. `oc image info` refuses a multi-arch image without `--filter-by-os`; with it, `oc image info --filter-by-os=linux/amd64 -o json <image>:<tag>` prints both `listDigest`, the manifest list's digest to use, and `digest`, that of one platform only (a single-arch image has `digest` alone). The values:

| Value | Where | Notes |
|---|---|---|
| Project image | `images`, name `example.invalid/opengpuaas` | `newName` is your registry path, `digest` the digest of the built image. The controller and the portal use the same image. |
| oauth-proxy image | `images`, name `example.invalid/oauth-proxy` | Default `registry.redhat.io/openshift4/ose-oauth-proxy-rhel9`. Pin the digest with `oc image info <image>:<tag>`. |
| Allocation pod image | controller arg `--allocation-pod-image`, and variable 2 of policy `controller-restrictions-pods` | Nothing to set: the example overlay's `replacements` copy the project image above into both, so a site changes the one `images` entry. |
| GPU node taints | controller arg `--allocation-pod-tolerations` (index 15), and variable 3 (`allocationPodTolerationKeys`) of policy `controller-restrictions-pods` | Needed when the GPU nodes are tainted (the NVIDIA GPU Operator's practice is `nvidia.com/gpu=present:NoSchedule`): the claim's device is on one node, so the allocation pod must be able to land there, or every assignment ends `Unschedulable`. Comma-separated taint keys in the argument, a CEL list of the same keys in the policy (`["nvidia.com/gpu"]`); each becomes an `Exists` toleration of every effect of the key, and the policy admits no other. Empty in `deploy/base`. Change both together, or the policy refuses the controller's pods. |
| Namespace in the parameter bindings | `spec.paramRef.namespace` of the two `ValidatingAdmissionPolicyBinding`s of `gpureservation-policy`, `gpureservation-policy` (creates) and `gpureservation-policy-updates` (updates) (`/spec/paramRef/namespace`; one patch whose target name is `gpureservation-policy(-updates)?`) | Mandatory when the namespace is renamed. Kustomize does not rewrite it; every GPUReservation create is then refused (`parameterNotFoundAction: Deny`) and no update judged by the policy (`Allow`). `scripts/install.sh` refuses an overlay where either binding reads another ConfigMap, or where an identity literal (`controllerServiceAccount`, `portalServiceAccount`, those of `gpureservation-static-policy` included) or the same keys of the parameter ConfigMap name another namespace than the controller's (decision 79). |
| Namespace in the parameter guard | match condition 0 (`is-the-policy-parameters`) of `policy-params-protection` (`/spec/matchConditions/0/expression`): `request.namespace == "opengpuaas" && request.name == "opengpuaas-policy-params"` | Mandatory when the namespace is renamed. Kustomize does not rewrite it; the parameter ConfigMap in the new namespace is then unguarded. |
| Namespace in the alerts | `replacements`, the entry `- path: alerts-namespace.yaml` (the file is in the example overlay) | Needed when the namespace is renamed and the overlay includes the alerts component. Kustomize does not rewrite it; the alerts on a stopped controller and portal then fire although all is well, and the one on the login proxy never fires. |
| Pools | controller arg `--pools` (index 3), portal arg `--pools` (index 10), ConfigMap key `pools`, and the pool lists of the policies `gpu-claim-write-protection`, `gpu-claim-template-write-protection`, `gpu-extended-resource-protection`, `controller-restrictions-claims` and `gpupool-write-protection` | DeviceClass names, comma-separated, in the same order everywhere. |
| Extended resource names | policy `gpu-extended-resource-protection`, variable 1 | The `spec.extendedResourceName` values of the pool classes, if they set one. |
| Device-plugin resource names | policy `gpu-extended-resource-protection`, variable 3 (`devicePluginResourceNames`); the operator: `spec.devicePluginResourceNames` | Refused in pods of namespaces with a team (decision 55). Default `["nvidia.com/gpu", "nvidia.com/gpu.shared", "nvidia.com/mig-*"]`; a name ending in `*` is a prefix; `[]` turns the rule off. With another name the GPU stack switch is refused (decision 126, below). |
| Product and card attributes | controller and portal args `--product-attribute`, `--card-attribute` | `deploy/base` sets `model` and `uuid` (the simulated driver). For the NVIDIA driver use `productName` and `parentUUID`; these are the binaries' defaults, so the arguments may be dropped. |
| Position attribute | controller arg `--position-attribute` | `deploy/base` sets `partition` (simulated driver). The NVIDIA driver publishes no placement attribute: set it empty (`--position-attribute=`, as `deploy/overlays/nvidia-example` does), which keeps the position preference off. |
| Team label key | ConfigMap key `teamLabel` of `opengpuaas-policy-params` (the example overlay's replacements copy it into the variable `teamLabel` of `controller-restrictions-pods`, `controller-restrictions-claims`, `gpureservation-team-policy` and `gpu-extended-resource-protection`) | Default `opengpuaas.io/team`. A namespace without it, or with an empty value, gets no GPU. |
| Controller identity | ConfigMap key `controllerServiceAccount`, variable 0 of every policy that has one | Changes only if you rename the namespace or ServiceAccount (`system:serviceaccount:opengpuaas:opengpuaas-controller`). |
| Portal identity | ConfigMap key `portalServiceAccount` | `system:serviceaccount:opengpuaas:opengpuaas-portal`. |
| Route host | a patch adding `/spec/host` to the Route `opengpuaas` | Optional. Without it OpenShift generates a host under the ingress domain. Choose a host nobody has claimed (below). |
| Packing, serialisation, position preference | controller args 10 to 14 | See the admin guide. |

The commented patches in the example overlay show each entry. Argument patches address the `args` list by index, so apply them against the `deploy/base/*/deployment.yaml` of the same version. The controller's arguments, the ConfigMap and the policy literals must agree: if they do not, the policies refuse the controller's allocation pods or claims, or the users' requests. The test suite checks the base for this; check your overlay by rendering it:

```sh
oc kustomize ../my-overlay | less
```

The example overlay holds placeholder digests (all zeros) and the placeholder registry `example.invalid`; preflight refuses both, and an image that is not a digest reference. A search of the rendered output for `example.com` of your own also finds the CRDs' descriptions, which keep their examples: look at the images, the arguments and the policy literals only.

**A policy literal of the wrong type fails closed for everything the policy matches.** Several policies match every pod write in the cluster (`gpu-extended-resource-protection`, `controller-restrictions-pods`, `allocation-pod-write-protection`, `pod-access-protection`), with `failurePolicy: Fail`. The API server refuses an expression that does not parse, such as a missing quote, when the policy is applied. But it checks the expressions against the schema of the objects they match only afterwards, and only records the result in the policy's `status.typeChecking.expressionWarnings`: a literal of the wrong type for the field it is compared with (a list where a string is expected, or the reverse) or a patch on the wrong variable index is stored, and once the policy is bound every request it matches is denied, system pods included, until a cluster administrator deletes the binding. After such a recovery, correct the literal and run `scripts/install.sh` again, which applies the binding back: on this route nothing reports a policy binding that is missing or no longer set to `Deny` (the operator re-applies its own), and while the binding of a claim policy is gone any namespace editor can hold a GPU outside the portal. `oc kustomize` and `oc apply` both succeed. `scripts/install.sh` therefore type-checks shadow copies first ("Install", step 1): each policy of the overlay renamed `<name>-typecheck` and labelled `opengpuaas.io/typecheck-shadow=true`, nothing else changed. A policy of your own named `*-typecheck` is refused, and so is an overlay the script cannot read consistently (it counts the policy and binding documents in the rendered text, quoted kinds included, and compares the count with what it read; write policies and bindings in block style with plain `kind:` values). No binding names a shadow, so it denies nothing, and the real policies are not touched until every shadow is clean; the script deletes the shadows again in every case. A shadow left behind by an interrupted run is harmless and the next run deletes it. The CRD is applied before the shadows, because the type checker skips a kind whose schema it cannot resolve (the policies that match `GPUReservation` would pass unchecked). To read the type check by hand:

```sh
oc get validatingadmissionpolicy <name> -o jsonpath='{.metadata.generation} {.status.observedGeneration} {.status.typeChecking}{"\n"}'
```

The result is for the current policy when the two numbers agree; `{}` means no warning, and each warning names the field (`spec.variables[2].expression`) and the error.

**Choose a route host nobody has claimed.** The host becomes the OAuth redirect URI. On OpenShift the oldest Route that claims a host keeps it (namespace ownership is strict by default): if any other Route, in any namespace, claimed the host first, the router refuses the portal's Route (`Admitted=False`, reason `HostAlreadyClaimed`) and sends the host's traffic, OAuth redirects and their codes included, to that other Route. Check before you choose (`oc get routes -A -o jsonpath='{range .items[*]}{.spec.host}{"\n"}{end}' | grep -x <host>` prints nothing for a free host), and prefer a name users cannot predict and claim in advance. OpenShift's generated host (`opengpuaas-opengpuaas.apps.<domain>`) is predictable, so give the Route a host with a random part, for example `opengpuaas-<12 random characters>.apps.<domain>`: set it with the Route host patch of the overlay and pass the same host as the `route host` of `scripts/install.sh`. `scripts/install.sh` writes the redirect URI and the public URL only once a router has admitted the portal's Route for its host, waiting up to 60 seconds, and stops without writing them when a router refuses it; the operator does the same (condition `RouteAdmitted`).

**Serve the portal through routers with strict namespace ownership.** An IngressController with `spec.routeAdmission.namespaceOwnership: InterNamespaceAllowed` lets a Route in any other namespace claim the portal's host with a longer path, `/oauth/callback` for one, and receive the OAuth redirects and their codes. `scripts/install.sh` and the operator read the IngressController (namespace `openshift-ingress-operator`) of every router that admitted the portal's Route, and write no redirect URI and no public URL unless each leaves `namespaceOwnership` unset or `Strict` (reason `InterNamespaceAllowed`, or `RouterUnverified` when it cannot be read); when they refuse they clear any redirect URI written earlier. The preflight warns about IngressControllers that allow it.

## Cut a static MIG layout

Static MIG is the default and supported MIG mode (`OpenGPUaaS.spec.mig.mode: Static`, policy parameter `migMode: Static`). Each card's layout is cut by a cluster administrator outside OpenGPUaaS, with NVIDIA's own tools; the driver publishes every slice as it finds it when it starts, and OpenGPUaaS offers exactly those slices. OpenGPUaaS never cuts, re-cuts or deletes a slice of a card in a pool and generates no command or configuration for it (the one exception is a node taken out of the pools, with the [GPU stack switch](#nodes-outside-opengpuaas-the-gpu-stack-switch-optional-classic-route) on, which is off by default): the commands below are NVIDIA's, shown as examples you adapt and type yourself. The Pools page of the Admin view shows each card's layout read-only.

NVIDIA's driver and the GPU Operator have open issues that touch static MIG (the operator's DCGM exporter on a MIG card, pods left on a vanished device, an empty ResourceSlice on a new node, and more): read [known-issues.md](known-issues.md) before you cut a layout.

**Recommended NVIDIA setup.** The recommended setup for static MIG is the classic route, the GPU Operator's ClusterPolicy install, tested on the lab A100 80GB (phase H 7 Dec 2026 and the final campaign 11 Dec 2026): MIG Manager cuts the layout from the node label, the classic DCGM exporter and validator run, the device plugin is off, and the DRA driver comes from its Helm chart. On this route the GPU Operator's ServiceAccount updates namespaces, so preflight check 16 fails unless it is acknowledged: set `PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS=serviceaccount:nvidia-gpu-operator/gpu-operator` for every preflight and install run ("Preflight" and "Install" below; confirmed on the lab cluster). On the GPUCluster route of GPU Operator 26.7 the DCGM exporter and validator stay `Pending` in MIG mode, there is no MIG Manager, and the GPUCluster reports not ready while MIG is on. Both routes serve reservations; GPUCluster has no usage figures and no idle flag. On GCP the first switch to MIG mode reboots the node once, and the driver's kubelet plugin is restarted after every layout change and every reboot. Details: [known-issues.md](known-issues.md#the-tested-and-recommended-setup-for-static-mig). GPUCluster will be re-tested in a later version.

Dynamic MIG, where the driver cuts slices on demand, is a Technology Preview: "Dynamic MIG: Technology Preview, not for production; needs OpenShift 5.0 or Kubernetes 1.36 or later and the driver's alpha DynamicMIG gate". It is set with `spec.mig.mode: Dynamic` and `spec.mig.technologyPreviewAcknowledged: true`; the preflight refuses it below OpenShift 5.0 or Kubernetes 1.36. The two modes cannot be mixed on one cluster: with the driver's `DynamicMIG` gate on, the driver deletes the partitions it did not create.

To switch later, see the administrator guide, [Change the MIG mode](admin-guide.md#change-the-mig-mode).

**Points to know on an A100** (to re-check on each card model):

- *MIG mode is on before the driver starts.* Switching a GPU into MIG mode resets it, so no process may use the GPU, and on some systems it takes a node reboot. A card not in MIG mode is published as one whole GPU (type `gpu`) and belongs in a whole-card pool; a card in MIG mode offers only its slices, never the card whole, even when it is cut as one slice.
- *Restart the driver's GPU plugin after every change.* The driver reads the layout when it starts and publishes it once. Until the plugin restarts, the published slices are the old ones.
- *Which profiles fit together.* An A100 80GB has seven compute slices and eight memory slices; each profile takes a fixed share at fixed positions. Examples that fit on one card: seven `1g.10gb`; three `2g.20gb` and one `1g.10gb`; one `4g.40gb` and one `3g.40gb`; two `3g.40gb`; one `7g.80gb`. `nvidia-smi mig -lgip` lists the profiles and how many fit, `nvidia-smi mig -lgipp` the positions each may take. Cut the larger instances first.
- *A slice in use.* Changing a card's layout removes the slices a running workload uses. A reservation whose slice is no longer published after the restart is flagged (`DevicePublished=False`): it is kept and counted until its owner or an administrator deletes it, and it cannot be renewed. Tell the users of that card first, or wait until its reservations end.

**With the GPU Operator's MIG Manager.** Label the node with the layout to apply; MIG Manager switches MIG mode, resets the GPUs and cuts the slices (the layouts are those of its `mig-parted` configuration, for example `all-1g.10gb`, `all-3g.40gb` or `all-balanced`):

```sh
oc label node <gpu-node> nvidia.com/mig.config=all-3g.40gb --overwrite
oc get node <gpu-node> -o jsonpath='{.metadata.labels.nvidia\.com/mig\.config\.state}{"\n"}'   # success when done
```

The layouts MIG Manager offers, and how it runs beside the DRA driver, depend on the GPU Operator's version: check its documentation. This flow was run on the lab A100 80GB (see "Recommended NVIDIA setup"); what is still to re-check on each card model and GPU Operator version is listed in [real-gpu-test.md](real-gpu-test.md), sections 5 and 7.

**By hand with `nvidia-smi`**, on the node (for example from a debug pod of the GPU Operator's driver container), for GPU 0:

```sh
nvidia-smi -i 0 -mig 1                          # MIG mode on (resets the GPU)
nvidia-smi mig -i 0 -lgip                       # the profiles and how many fit
nvidia-smi mig -i 0 -dci && nvidia-smi mig -i 0 -dgi   # remove the current instances (none may be in use)
nvidia-smi mig -i 0 -cgi 3g.40gb,3g.40gb -C     # two 3g.40gb GPU instances, each with its compute instance
nvidia-smi mig -i 0 -lgi                        # check the layout
```

Then restart the driver's GPU plugin, so that it publishes the new layout:

```sh
oc -n <driver namespace> rollout restart daemonset/<the driver's kubelet plugin DaemonSet>
oc -n <driver namespace> rollout status daemonset/<the driver's kubelet plugin DaemonSet>
```

On the classic route of the tested install (the driver's own Helm chart) the namespace is `nvidia-dra-driver-gpu` and the DaemonSet `dra-driver-nvidia-gpu-kubelet-plugin`; where the GPU Operator installs the driver itself they are `nvidia-gpu-operator` and `nvidia-dra-driver-kubelet-plugin`. Check yours with `oc get daemonsets -A | grep kubelet-plugin`.

**Check what OpenGPUaaS sees.** Each pool publishes the detected mode and the sizes that are cut; the Pools page shows each card's slices:

```sh
oc get gpupools -o custom-columns=POOL:.metadata.name,MODE:.status.migMode,SIZES:.status.sizes
```

A pool whose driver publishes dynamic MIG on a cluster set to Static (or the reverse) carries the condition `MIGModeMismatch` and takes no new reservation until the setting or the driver is aligned; nothing running is stopped.

### Nodes outside OpenGPUaaS: the GPU stack switch (optional, classic route)

A node labelled `opengpuaas.io/managed=false` leaves every pool. With the GPU stack switch on, the controller also turns its cards into whole GPUs for other applications once no reservation is left on it, and back when the label goes (decision 90): DRA kubelet plugin off, MIG off, device plugin on, and the reverse. The switch is off by default; off, nothing is written on any node. Turn it on only on the classic route, after these four steps:

1. **The DRA plugin leaves a switched node.** Install (or upgrade) the NVIDIA DRA driver's kubelet plugin DaemonSet with this node affinity, added to every `nodeSelectorTerms` entry it already has (the terms are ORed, the expressions of one term ANDed). With the driver's Helm chart this is the value `kubeletPlugin.affinity`, whose default has five terms (one per way of detecting an NVIDIA GPU: three NFD PCI labels, the Tegra CPU vendor, `nvidia.com/gpu.present`): copy them into your values and add the expression to each. One term looks like this:

   ```yaml
   affinity:
     nodeAffinity:
       requiredDuringSchedulingIgnoredDuringExecution:
         nodeSelectorTerms:
           - matchExpressions:
               - key: opengpuaas.io/gpu-stack
                 operator: NotIn
                 values: [whole]
               # ... the expressions the chart already sets, in the same term
   ```

   Check it: `oc -n <driver namespace> get daemonset <the driver's kubelet plugin DaemonSet> -o jsonpath='{.spec.template.spec.affinity}'`. The switch reads the rule before each step that could take a GPU from a pod (step 4) and writes nothing when a term lacks it: the node's `gpuStackMessage` then names the DaemonSet. Only `NotIn` with `whole`, or `DoesNotExist`, on that key counts. Do not update or reinstall the driver during a switch. The switch waits until the plugin has been away for one minute, so it does not see a pod that comes back later; then it turns the device plugin off again and says that both served the node.
2. **The device plugin follows its node label.** The GPU Operator's device plugin must run where `nvidia.com/gpu.deploy.device-plugin=true` (the ClusterPolicy's `devicePlugin.enabled: true`), with that label set to `false` on the pool nodes and in their MachineSets' node template (decision 55, above): the switch sets it to `true` on a switched node only.
3. **The mixed MIG strategy.** The ClusterPolicy must set `mig.strategy: mixed`. The switch tells whole cards from MIG devices by the device plugin's names: whole GPUs are `nvidia.com/gpu`, MIG devices `nvidia.com/mig-<profile>`. With the `single` strategy the device plugin advertises MIG devices as `nvidia.com/gpu` too, so a MIG layout still in place would look like whole cards; the switch then reads GPU Feature Discovery's `nvidia.com/gpu.product` (a `-MIG-` product means MIG devices) and waits, but only the `mixed` strategy shows it from the device plugin itself. Check it: `oc get clusterpolicy -o jsonpath='{.items[0].spec.mig.strategy}'`.
4. **The controller may read the plugin's DaemonSet.** Without this right the switch takes no node out and says so; everything else works, and a node can always come back. `scripts/install.sh` gives it during the installation (step 8), for that one DaemonSet, which it finds by itself. After an installation with the operator, or when the driver came later, a cluster administrator runs:

   ```sh
   scripts/grant-rights.sh --print opengpuaas   # shows what it finds and would create; creates nothing
   scripts/grant-rights.sh opengpuaas
   ```

   It takes a DaemonSet for NVIDIA's only when all of this holds, and refuses when the API gives no clear answer:

   - an admission policy on ResourceSlices, bound with `Deny`, is for exactly the account its pod runs as; NVIDIA's chart (`resourceslices-policy-...`) and its operator both create one, and only who may write in the whole cluster can;
   - a pod of this same DaemonSet (by UID) is running, and its container with NVIDIA's program is privileged and mounts a host path;
   - that account may create ResourceSlices;
   - neither every login (through OpenShift too), nor every ServiceAccount, nor every ServiceAccount of that namespace may create or change pods or DaemonSets there.

   Whoever may create workloads in NVIDIA's namespace by a right of their own, or act as the driver's account, is not seen by this, and controls the driver already. When no DaemonSet is proven, or more than one, the script creates nothing, says why and prints the command that names one: `scripts/grant-rights.sh --daemonset <namespace>/<name>@<UID> opengpuaas`. Look at it before you run that: it must be NVIDIA's, in a namespace where only cluster administrators can write.

   The script shows the Role and the RoleBinding it creates, both named `opengpuaas-plugin-reader`: `get` on that DaemonSet, by its name, for the controller's ServiceAccount, nothing else. It creates them only once OpenGPUaaS is installed with its policies in force (and, with the operator, `Ready`), and takes back what it made when a step fails, or says what is left and how to remove it. The operator does not give this right.

   The right is for one DaemonSet name. When the driver is installed again under another name or in another namespace, take the right away and give it again: `scripts/grant-rights.sh --remove opengpuaas`, then `scripts/grant-rights.sh opengpuaas`. `--remove` deletes the RoleBinding, checks that the API refuses the controller the DaemonSet, then deletes the Role. If something else still gives that right, it keeps the Role, names what it finds and fails: look at each object it names, delete what is not needed and run it again.

Then turn it on: `spec.unmanagedNodes.switchGPUStack: true` with the operator, or the key `switchGPUStack: "true"` of the parameter ConfigMap `opengpuaas-policy-params` with Kustomize (the example overlay shows the patch). The controller reads it at once; no restart. Follow a node in its pools' status, `oc get gpupools -o jsonpath='{range .items[*].status.unmanagedNodes[*]}{.node} {.phase} {.gpuStack} {.gpuStackMessage}{"\n"}{end}'`, and in its events (`GPUStackSwitch`, `GPUStackStuck`). `gpuStackMessage` also says when a node the switch touched only shows its step: the setting is off (nothing is written until it is on again), pods still use a device-plugin GPU (`nvidia.com/gpu`, `nvidia.com/gpu.shared` or `nvidia.com/mig-*`) on a node coming back, or a pool still lists the node `Draining`. On a cloud VM that cannot reset a GPU, MIG Manager reboots the node once each way. The switch takes MIG Manager's `success` only after it saw the state leave `success` following its own write (after a restart of the controller, on the way back, only once `success` has lasted 2 minutes); if MIG Manager does not answer within 2 minutes the entry says so and the switch waits (check the MIG Manager pod of the node). The node is `WholeCards` only once it advertises `nvidia.com/gpu` and no `nvidia.com/mig-*`, and the way back ends only once the DRA plugin publishes devices of the saved layout (whole GPUs for `all-disabled`, MIG devices for another layout); until then the saved layout stays in the annotation `opengpuaas.io/saved-mig-config`. After the way back the DRA plugin may publish no device until its pod is restarted ([known-issues.md](known-issues.md#empty-resourceslice-on-a-new-node)): the node's entry then says so after 15 minutes.

**What the switch checks before it takes a GPU away.** On the way out it must first see the pod of the DRA driver's kubelet plugin on the node: a DaemonSet's pod with a hostPath, whose container runs `gpu-kubelet-plugin`. Do not let tenant namespaces mount a hostPath: a pod that does could be taken for the plugin. After the label is written it waits until, for one minute and at every look, no such pod, no slice and no allocated ResourceClaim is on the node. Before each step it reads the node, its pods, its slices and all the claims again. It writes nothing while one of them cannot be read or while the node is not `Ready`. A claim whose allocation does not say on which node it is holds every node. MIG also stays on while a pod on the node still uses a device-plugin GPU (`nvidia.com/gpu`, `nvidia.com/gpu.shared` or `nvidia.com/mig-*`); the message gives their number. If the DRA plugin comes back beside the device plugin, the device plugin goes off at once, whatever else the switch waits for; a pod that already has a GPU keeps it until it ends.

**GPU resource names.** The switch, the portal's page that brings a node back and the state `Returning` count only pods that ask for `nvidia.com/gpu`, `nvidia.com/gpu.shared` or `nvidia.com/mig-*`. A pod with any other GPU resource name is not seen, and its GPU could be given to a team while it is in use (inferred from the code, not observed). Do not turn the switch on when the device plugin renames its resources. The operator and the preflight refuse the switch when `devicePluginResourceNames` has another name (decision 126). They cannot see:

- a name that is not in this list (also when the list is `[]`, or when the name is only in `extendedResourceNames`);
- a key or a policy changed by hand in the cluster;
- a pod that still uses an old name after a rename.

With Kustomize, an install writes the policies first and the key `switchGPUStack` last. So the order matters when the switch is on in the cluster and you want to add another name: set the switch off and install, wait until the key `switchGPUStack` of the ConfigMap `opengpuaas-policy-params` is `"false"` and one minute more, then add the name and install again. The preflight looks at that key when the overlay has such a name, and `install.sh` stops when the key is not off, cannot be read, or its ConfigMap is missing while the controller is there. `--no-preflight` and a plain `oc apply -k` skip this check: follow the order yourself then, also before you set the key by hand.

With the operator, one change of the spec is enough: it writes the switch off first. When that write is refused, the policy keeps its earlier names and has the three names above, `PoliciesReady` is False and says so, and pods of teams can still ask for the new name until the write is accepted.

With the switch off, the portal does not see such pods either: before you bring a node back, check its pods yourself. To use the switch after a rename, make the device plugin publish only the names above, end every pod that still holds a GPU under another name, and only then correct `devicePluginResourceNames`. While the switch is off, a node in the middle of a switch stays as it is, and a node that both plugins serve is not corrected.

**Before an upgrade** of a site that has the switch on with another name: first look at every node with the label `opengpuaas.io/gpu-stack=whole`. When the pod of the DRA plugin and the device plugin both run there, set `nvidia.com/gpu.deploy.device-plugin=false`, also when the switch is already off. This only stops new pods: a pod that has a GPU keeps it, so keep the node out of OpenGPUaaS (`opengpuaas.io/managed=false`) until such pods have ended. This step was not tried on a node. Then set `switchGPUStack: false`, wait until the key `switchGPUStack` of the ConfigMap `opengpuaas-policy-params` is `"false"` and one minute more, and bring no node back meanwhile. If you do not: with the operator, the new version turns the switch off itself as soon as it may write, and `Ready` is False until the spec is changed; with Kustomize, nothing turns it off: the preflight fails and `install.sh` stops, and the switch stays on until you set the key (`oc -n opengpuaas patch configmap opengpuaas-policy-params --type merge -p '{"data":{"switchGPUStack":"false"}}'`; use your own namespace). An upgrade does not repair a node that already came back under a running pod: check those nodes. Going back to an earlier version can turn the switch on again: set `switchGPUStack: false` in the spec first.

What to know when you use it:

- **Restart of the controller.** If it restarts during a switch to whole cards, or if someone set `opengpuaas.io/gpu-stack` by hand, the node is held and the message says so. Bring the node back to OpenGPUaaS, then take it out again. A node already at whole cards stays as it is.
- **A claim that appears during the switch.** The pool then lists the node `Draining` and the switch waits. If the pod of that claim does not start or does not end, bring the node back: as long as MIG was not changed, the DRA plugin returns and the pod can end.
- **A pool without its DeviceClass.** The switch waits while a pool that lists the node has none; after that it starts its checks again, and may ask you to end the claims on the way back. A pool that does not list the node is not looked at: if a node has two DRA drivers, check that both pools have their DeviceClass before you switch it.
- **Claims on the way back.** If a ResourceClaim is allocated on the node and MIG was changed, or may have been, MIG and the DRA plugin stay as they are until the claim is released. End the reservations or delete the pods.
- **A pod that stays `Terminating` during that hold.** The kubelet needs the DRA plugin to release the pod's GPU, and the plugin is away. There is no proven way on today. Do not force the deletion: the switch would then go on while the GPU may still be in use. Collect the claims (`oc get resourceclaims -A -o yaml`), the pods on the node, the layout on the card (`nvidia-smi mig -lgi`) and the annotation `opengpuaas.io/saved-mig-config`, then ask for help.
- **During a switch,** do not change `nvidia.com/mig.config` by hand and do not force-delete pods on the node: OpenGPUaaS cannot always see it.
- **A pod that arrives at the same moment.** If Kubernetes assigns a GPU to a pod at the very moment the node is being switched, OpenGPUaaS can miss it. If a pod stays without starting after a switch, delete it so that it asks for a GPU again.
- **MIG device names.** A name such as `gpu-0-mig-3g40gb-9-4` gives the GPU number, the size and the place on the card. The same name after a switch means the same size at the same place of the GPU with that number, not that it is the same physical card or that nobody used it in between.

**Who may write the label.** Only an administrator may write `opengpuaas.io/managed`: the policy `managed-label-protection` refuses it to the node itself and to every ServiceAccount, through `nodes` and `nodes/status` (an overlay may list one in its `allowedServiceAccounts`), and `managed-node-delete-protection` refuses a node the deletion of a Node that carries the label (it would register again without it). Write it as a person or with a user token: a GitOps pipeline or a MachineSet's node labels applied by a ServiceAccount are refused unless that ServiceAccount is listed there.

## Preflight

```sh
scripts/preflight.sh [--print] [--skip-pull-check] [--pull-timeout SECONDS] <overlay dir>
```

It prints one `PASS`, `WARN` or `FAIL` line per check and exits non-zero if any check fails. Apart from the image pull check it is read-only: it runs only `oc get`, `oc api-resources`, `oc auth can-i`, `oc whoami`, `oc kustomize`, `oc adm policy who-can` and `oc create` of a `ResourceAccessReview` (reviews store nothing). `scripts/install.sh` runs it first, without the pull check. The checks: `oc` present and logged in; the OpenShift version (4.21 or later passes; tested on 4.22 and 5); the DRA API served; a DRA driver present (a DeviceClass and a ResourceSlice; a warning only); the overlay builds; every image is a digest reference, not under `example.invalid` and not the all-zero placeholder; every image can be pulled by the cluster (see below); the installer's permissions; the namespace holds no conflicting install; a portal administrator (a ClusterRoleBinding to `opengpuaas-admin` with a subject; a warning only, and always on a first install, since the role does not exist yet); the platform monitoring stack: the ServiceMonitor API served and the Prometheus `openshift-monitoring/k8s` present (a warning only), or, with the user workload monitoring option, the checks of "Monitoring"; if the namespace exists, no RoleBinding in it grants the ClusterRole `admin` or `edit` to anyone (a warning only, see "Monitoring"); the API server's audit profile logs request bodies for the application's ServiceAccounts, which the audit rule that detects a stolen controller token needs (check 12c, a warning only; see the admin guide, "Protecting the controller's token"); every IngressController keeps a host to one namespace (a warning only); every pool DeviceClass has a driver pin and every other DeviceClass is pinned to another driver (a `FAIL` naming the others, unless listed in `PREFLIGHT_ACKNOWLEDGED_CLASSES`; a warning for a pool that has no DeviceClass yet); the pools agree everywhere (the controller's and the portal's `--pools`, every policy's `pools` literal and the parameter ConfigMap's `pools` key), and the policy literal `allocationPodTolerationKeys` is a list of quoted strings equal to the controller's `--allocation-pod-tolerations` (`[]` for none); no pool DeviceClass carries a device configuration and no device of a pool driver allows several allocations, so slices shared between teams are MIG slices only (check 17, a `FAIL` otherwise); the overlay's MIG mode (`Static` or `Dynamic`) matches what each pool driver publishes, and Dynamic has its acknowledgement and a version that supports it (check 18, a `FAIL` otherwise; a warning while a driver's pools are still being published); when the overlay sets `--activity-source=prometheus`, the arguments are valid, the DCGM exporter's namespace exists, the controller may read its metrics and the Thanos querier holds framebuffer series (check 19; the series are a warning only), and the `simulated` activity source is a `FAIL` unless `PREFLIGHT_ALLOW_SIMULATED=1` is set, which only a development cluster should do; no ResourceSlice publishes zero devices (check 22, a warning only: [known-issues.md](known-issues.md#empty-resourceslice-on-a-new-node)); NVIDIA's GPU plugin, whose DaemonSet `scripts/install.sh` will let the controller read (check 26, a warning when none it finds is proven to be NVIDIA's, when the installed product is not as the script requires, or when it cannot look); once `gpureservation-policy` is bound, its parameter ConfigMap and the binding of `policy-params-protection` exist (check 24, decision 67: a `FAIL` otherwise, since every reservation is refused without the ConfigMap; only a warning when `scripts/install.sh` runs the preflight, `PREFLIGHT_INSTALLING=1`, since that install re-creates both; a warning while the break-glass label `opengpuaas.io/allow-delete=true` is on the ConfigMap; `--check policy-params` runs it alone, without an overlay: the admin guide, "The policy parameters"). The DeviceClass check reads the pools from the overlay's `--pools` and applies the operator's rule (see `docs/architecture.md`, section 5).

**The image pull check.** A pull from your own machine would not prove the cluster can pull, because the cluster may use a mirror (ImageContentSourcePolicy or ImageDigestMirrorSet), a pull secret or a proxy that your machine does not. So preflight creates one short-lived Pod per image, with `imagePullPolicy: Always`, a restricted security context, no service account token and a command that does not exist, then watches the container state: running, terminated or any waiting reason other than a pull error counts as pulled (it never runs the image), while `ErrImagePull` or `ImagePullBackOff` is a `FAIL` with the registry's message. A disconnected cluster pulling through its mirrors is exercised exactly as at run time. The Pods go in the overlay's namespace if it exists (using the pull secrets the overlay names), otherwise in a temporary namespace labelled `app.kubernetes.io/part-of=opengpuaas` and `opengpuaas/preflight=true`; Pods carry the second label too, and everything is deleted when the script exits. The person running it needs `create` and `delete` on `pods` in that namespace, or `create` and `delete` on `namespaces` when it does not exist yet (cluster administrators have both). Options: `--pull-timeout SECONDS` (default 120, per image), `--skip-pull-check` (a `WARN` line; use it when those rights are missing), and `--print`, which shows what the check would do and creates nothing.

**Who may change namespaces (`PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS`).** The team label decides which team a namespace belongs to, so the check fails while anyone but cluster administrators and platform components (ServiceAccounts of `default`, `openshift`, `openshift-*` but `openshift-operators`, and `kube-*`, and other `system:` identities) can create, update or patch namespaces, or update them through their `status` or `finalize` subresource (which keep the labels a write sets). A trusted provisioning identity is acknowledged by listing it, comma-separated, as `user:<name>`, `group:<name>` or `serviceaccount:<namespace>/<name>`; the `FAIL` line prints the exact setting that acknowledges what it found. Platform operators installed outside the system namespaces are not acknowledged by default, so each site decides: the NVIDIA GPU Operator's ServiceAccount, for one, updates namespaces cluster-wide, and on a cluster that runs it:

```sh
PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS=serviceaccount:nvidia-gpu-operator/gpu-operator scripts/preflight.sh ../my-overlay
```

`system:authenticated`, `system:unauthenticated`, `system:anonymous` and `system:serviceaccounts` can never be acknowledged.

**The controller's token.** When the namespace exists, preflight warns if anyone but cluster administrators and platform components holds a right that gives the controller's token in it (exec, attach, port-forward or ephemeral containers into its pods, by `create` or by `get`, which a WebSocket exec uses; a token request; impersonation of its ServiceAccounts; creating or changing pods; creating Jobs, CronJobs, Deployments, DaemonSets, StatefulSets, ReplicaSets, ReplicationControllers or DeploymentConfigs, whose pods may run as the controller; creating, reading or watching Secrets; changing its Deployments; `bind` on roles or cluster roles, or `escalate` on roles, with which whoever may create RoleBindings or Roles there grants itself any of these; and cluster-wide, impersonation of users and groups (`systemusers` and `systemgroups` included, in the core group and in `user.openshift.io`), and `nodes/proxy`, the kubelet's exec on every node), and if a long-lived token Secret (type `kubernetes.io/service-account-token`) exists for `opengpuaas-controller` or `opengpuaas-portal`; see the admin guide, "Protecting the controller's token". On a first install the namespace does not exist yet: run the preflight again after the install for this check. On the classic route that run warns about the GPU Operator's and the DRA driver's own ServiceAccounts (`nvidia-gpu-operator/gpu-operator` and `nvidia-dra-driver-gpu/compute-domain-daemon-service-account`, right `patch:pods`): they are platform components of that route and expected; the preflight has no setting to acknowledge them. The same run also warns that the namespace already has workloads and that the CRD already exists: expected once the application is installed, and again on every rerun.

**The MIG mode right after a driver restart.** For up to a minute after the DRA driver's kubelet plugin restarts (a new MIG layout), its resource pools are still being published and their MIG mode is not known. The MIG mode check reads the ResourceSlices again every 10 seconds, up to `PREFLIGHT_MIG_SETTLE_SECONDS` (default 60; 0 for no wait), before it warns; if it still warns, wait a minute and run the preflight again.

## Install

```sh
scripts/install.sh [--print] [--no-preflight] [--admin-user NAME]... [--admin-group NAME]... [--plugin-daemonset NAMESPACE/NAME[@UID]] <overlay dir> [route host]
```

Run it as a cluster administrator. It is idempotent: running it again repairs what is missing and never resets a secret. It first runs `scripts/preflight.sh --skip-pull-check` on the overlay (the `PREFLIGHT_*` variables apply) and stops, before it writes anything, if any check fails; `--no-preflight` skips that (run the pull check by hand, it creates pods). `--print` prints the plain `oc` commands of each step and changes nothing (the overlay is still rendered locally). The optional `route host` must be the host the Route carries; the script stops if it differs.

**On the classic route, set the namespace-writer acknowledgement for the install too.** `install.sh` runs the preflight with its own environment, so the variable of "Preflight" below applies to it: without it check 16 fails on the GPU Operator's ServiceAccount and the install stops before it writes anything.

```sh
PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS=serviceaccount:nvidia-gpu-operator/gpu-operator scripts/install.sh ../my-overlay
```

**A rerun restarts the portal and resets the idle settings.** Each run restarts the portal and sets the idle settings of the policy parameters back to their defaults ([known-issues.md](known-issues.md)): write down what the Admin view's Settings page holds before a rerun and set it again afterwards. Whether other settings are also reset has not been checked.

**On a cluster whose GPU worker is at zero** (an autoscaled or not yet provisioned cluster), the install itself needs no GPU node and goes through. See "Verify" for what the cluster shows until a node is up.

**Give at least one portal administrator.** The overlay ships the `opengpuaas-admin` role but binds it to nobody, so a fresh install has no administrator and nobody can use the Admin view. `--admin-user NAME` and `--admin-group NAME` (each repeatable) make those OpenShift users, or the members of those groups, portal administrators:

```sh
scripts/install.sh --admin-user jane --admin-group gpu-operators ../my-overlay
```

Without either flag the install still completes, and at the end, if no ClusterRoleBinding grants `opengpuaas-admin` to anyone, it prints:

```text
WARNING  No portal administrator: nobody can use the Admin view.
WARNING  Run scripts/grant-admin.sh --user <name> (or --group <name>).
```

Names are checked before anything changes; see "Portal administrators" below for what is refused.

The steps, which you can also run by hand:

1. Pass 1: apply the overlay's CustomResourceDefinition and wait until it is Established; delete any shadow policy left by an earlier run, then apply shadow copies of the overlay's ValidatingAdmissionPolicies (`<name>-typecheck`, bound by nothing; see "The private overlay") and wait up to 60 seconds until the API server has type-checked each (`status.observedGeneration` equal to `metadata.generation`, `status.typeChecking` present). The shadows are deleted again in every case. If any has an expression warning, the script prints the real policy's name, the field and the warning, and stops; it stops too when the result does not arrive within 60 seconds. The real policies are then not touched, so nothing changes for an existing install either. Fix the variable in the overlay ("The private overlay" above) and run again. Pass 2: the real policies and their bindings first, `gpureservation-policy` and its creates binding last, each in its own apply, so that on an upgrade `gpureservation-static-policy` and `gpureservation-policy-updates` are in force before the old full policy is trimmed (decision 79), then the whole rendered overlay (`oc kustomize <overlay> | oc apply -f -`, rendered once): the namespace `opengpuaas` (restricted Pod Security, label `openshift.io/cluster-monitoring=true`), the CRD, RBAC, admission policies and bindings (the 28 policies of `deploy/base/policies`, among them `gpureservation-policy`, `gpureservation-static-policy` and the write protections of the `GPUPool`, `GPUTeam` and `GPUUsageRecord` kinds), network policies, the controller, the portal and the proxy, and the monitoring objects (see "Monitoring"). The bindings go first because Kustomize renders the Deployments before the policies: a failure midway must not leave the controller running unfenced. Then it deletes the two policies of 0.1 and their bindings, `portal-namespace-protection` and `portal-quota-protection`, if present (oc apply does not prune; idempotent; a fresh install finds none), and runs `oc label namespace <namespace> openshift.io/cluster-monitoring=true --overwrite` on whatever namespace the overlay names, idempotent, for a namespace that existed before (with the user workload monitoring option it removes that label instead, and waits for the scraper's token: "Monitoring"). The namespace must be dedicated to the portal (see "Monitoring"). Nothing else is created by hand: the Admin view needs no further object or flag, only an administrator (step 2).
2. Run `scripts/grant-admin.sh` with the users and groups of `--admin-user` and `--admin-group`, if any: they become subjects of the ClusterRoleBinding `opengpuaas-admins` to `opengpuaas-admin` (see "Portal administrators"). Without them this step grants nothing.
3. Create the two Secrets in the namespace, if missing. Neither is in any repository:
   - `opengpuaas-portal-session`, key `session_secret`: 24 random bytes, base64. It is the proxy's cookie key.
   - `opengpuaas-portal-oauth-client`, key `client_secret`: 32 random bytes, base64 with `/+=` removed.
4. Wait, up to 60 seconds, until a router has admitted the Route for its host (`status.ingress` has an entry for that host with `Admitted=True`); stop when a router refuses it (`HostAlreadyClaimed`: another Route claimed the host first; choose a host nobody has claimed, "The private overlay" above), when none admits it in time, or when a router that admitted it has an IngressController whose `routeAdmission.namespaceOwnership` is not `Strict`; in each case the OAuthClient's redirect URIs are cleared and nothing else is written. Then patch the cluster-scoped `OAuthClient` named `opengpuaas` with the same client secret and the redirect URI `https://<route host>/oauth/callback`. The client is restricted to the scopes `user:info` and `user:check-access`, and its tokens live 8 hours at most. The base ships it without secret and redirect URI so that re-applying never resets them.
5. Tell the portal its public URL: write `https://<route host>` into the ConfigMap `opengpuaas-portal-config` (key `publicURL`) and restart the portal. The portal accepts a write only from this origin; without it every write is refused with a banner saying so. **Whenever the Route host changes, run the install again or repeat this step**: the portal keeps trusting the old host until then, and a freed host name could be claimed by another route.
6. Wait for the service CA to issue the four serving certificate Secrets (`opengpuaas-proxy-tls`, `opengpuaas-portal-tls`, and for the metrics endpoints `opengpuaas-controller-metrics-tls`, `opengpuaas-portal-metrics-tls`).
7. Wait for the Deployments `opengpuaas-controller`, `opengpuaas-portal` and `opengpuaas-proxy` (180 seconds each). On failure it prints the pods and the last log lines, hiding lines that mention a secret or a token.
8. Find the DaemonSet of NVIDIA's GPU plugin, show it and give the controller the right to read that one, with `scripts/grant-rights.sh` ("Nodes outside OpenGPUaaS", above). When none is found or proven, or this fails, a `WARNING` says so with the command for later, and the installation is complete without it. `--plugin-daemonset NAMESPACE/NAME[@UID]` names the DaemonSet when the script cannot tell; it is then checked before step 1 too.
9. Print the portal URL, the next steps and the ClusterRoleBindings that grant `opengpuaas-admin`, or the WARNING above when none has a subject.

Secrets pass through pipes or a private file (mode 0600, removed on exit); they never appear on a command line or in output. Run `scripts/install.sh --print <overlay>` to see the exact commands.

## Monitoring

The platform Prometheus (`prometheus-k8s` in `openshift-monitoring`) scrapes the controller and the portal. Everything it needs is in the overlay, including the Role that lets it find its targets in the namespace (it must not rely on cluster-wide reads that some clusters grant it and others do not), plus the namespace label; the install step applies both. The label puts a condition on who may write in the namespace (below). The objects:

- the namespace label `openshift.io/cluster-monitoring=true`: the platform Prometheus reads ServiceMonitors only in namespaces that carry it. The install step labels whatever namespace the overlay names (the `Namespace` object of the rendered overlay), whether it creates the namespace or it existed before;
- the ServiceMonitors `opengpuaas-controller` and `opengpuaas-portal` in the namespace, which scrape the Services `opengpuaas-controller-metrics` (port 8443) and `opengpuaas-portal-metrics` (port 8444) over HTTPS, verifying their service-serving certificates against the service CA, with Prometheus' own ServiceAccount token;
- the Role `prometheus-k8s` in the namespace (`get`, `list` and `watch` on `services`, `endpoints`, `pods` and `endpointslices.discovery.k8s.io`, nothing else) and the RoleBinding of the same name to `openshift-monitoring/prometheus-k8s`: the platform Prometheus needs these reads to find the targets of the ServiceMonitors. This is Red Hat's documented pattern for a namespace labelled `openshift.io/cluster-monitoring=true`; some clusters already grant `prometheus-k8s` these reads cluster-wide, others do not;
- the ClusterRole `opengpuaas-metrics-reader` (`get` on the non-resource URL `/metrics`, nothing else) and the ClusterRoleBinding of the same name to `openshift-monitoring/prometheus-k8s`: each endpoint checks every scrape's token with a TokenReview and a SubjectAccessReview for that right;
- the NetworkPolicies `opengpuaas-controller-metrics` and `opengpuaas-portal-metrics`, which admit the metrics ports only from the `prometheus-k8s` pods of `openshift-monitoring` (labels `app.kubernetes.io/name=prometheus` and `app.kubernetes.io/instance=k8s`).

The objects specific to the platform stack are in `deploy/base/monitoring`.

**The namespace must be dedicated to OpenGPUaaS, and only cluster administrators may hold `admin` or `edit` in it.** With the label, the platform Prometheus loads every ServiceMonitor, PodMonitor and PrometheusRule in the namespace, not only the shipped ones. Anyone who can create those there (the standard `admin` and `edit` roles may) can point a ServiceMonitor at a target they control and make the platform Prometheus send its own ServiceAccount token to it, a token with broad read rights across the cluster. Do not install into a namespace shared with other workloads, and do not grant `admin` or `edit` in it to project users; the preflight warns about RoleBindings that grant either. Note also that `oc port-forward` (the `pods/portforward` right, which `admin` and `edit` hold) reaches a pod without passing the NetworkPolicies, so for such a user the token check is the only barrier in front of the metrics ports.

If the namespace is renamed, patch the `serverName` of both ServiceMonitors (`<service>.<namespace>.svc`; the example overlay shows how). To scrape with another Prometheus, replace `deploy/base/monitoring` in your overlay the way the component below does. The endpoints themselves do not change.

**The namespace label is reserved for platform namespaces.** `openshift.io/cluster-monitoring=true` is reserved by Red Hat for platform namespaces, so a cluster's support position on a labelled application namespace is a risk you accept with the default. The install option below avoids it (decision 84).

### User workload monitoring (install option)

Add the component after `deploy/base`, and after the alerts component if you use it:

```yaml
components:
  - ../../components/alerts                     # the paths from your overlay
  - ../../components/user-workload-monitoring
```

With the operator, set `spec.monitoring.mode: UserWorkload` (default `Platform`). Before the install, a cluster administrator enables user workload monitoring once: `oc -n openshift-monitoring edit configmap cluster-monitoring-config`, with `enableUserWorkload: true` in `data.config.yaml` (create the ConfigMap if it does not exist). The install never does it. What changes:

- the namespace does not carry `openshift.io/cluster-monitoring` and carries the annotation `opengpuaas.io/monitoring: user-workload`. `scripts/install.sh` removes the label from a namespace that had it (`oc apply` does not), and so does the operator;
- the ServiceMonitors authenticate with the token Secret `opengpuaas-metrics-scraper-token` of the ServiceAccount `opengpuaas-metrics-scraper` instead of `bearerTokenFile`, which user workload monitoring refuses. The token controller fills the Secret; `scripts/install.sh` waits for it and reads its length only, the operator creates the Secret when it is missing and never reads it;
- `opengpuaas-metrics-reader` (`get` on `/metrics`, nothing else) is bound to that ServiceAccount only; the Role and RoleBinding `prometheus-k8s` are not installed (`scripts/install.sh` and the operator delete them on a switch, and on a switch back to Platform both delete the scraper's ServiceAccount and token Secret);
- the NetworkPolicies admit the user-workload Prometheus pods (`openshift-user-workload-monitoring`, labels `app.kubernetes.io/name=prometheus` and `app.kubernetes.io/instance=user-workload`) instead of the platform ones;
- the alerts' PrometheusRule `opengpuaas` carries `openshift.io/prometheus-rule-evaluation-scope: leaf-prometheus`: the user-workload Prometheus evaluates it (every rule reads series of the product's own scrape). `opengpuaas-login`, the alert on the login proxy, does not carry it: it reads the platform's kube-state-metrics, so the Thanos Ruler evaluates it. Their alerts go to the platform Alertmanager unless the cluster routes user alerts to a user-workload Alertmanager.

The token does not expire (user workload monitoring takes no projected token). Its one right, `get` on the non-resource URL `/metrics`, reads the metrics of every endpoint that authorizes `/metrics` with a SubjectAccessReview, the API server's included (still far narrower than the platform Prometheus' token it replaces); whoever may read Secrets in the namespace may read it, which is why only cluster administrators may hold `admin` or `edit` there in either mode. To rotate it, delete the Secret and run the install again (the operator re-creates it on its next pass). A Secret of that name that already exists is kept as it is, unchecked (neither `oc apply` of a Secret without data nor the operator, which cannot read it, would notice a planted one): before the first install into an existing namespace, delete any Secret named `opengpuaas-metrics-scraper-token`; only cluster administrators may create one there. The operator's right to create Secrets, which RBAC cannot narrow by name, is fenced by its own policy `operator-restrictions-secrets`: from the operator's user it admits only this Secret, of this type, for this ServiceAccount, in the namespace marked for the application, and it judges no other user. The GPU activity source does not change: the controller reads the DCGM exporter's series through the Thanos querier, which fronts both stacks. The preflight adds, with this option: user workload monitoring enabled and its Prometheus present, the namespace neither labelled for the platform nor opted out (`openshift.io/user-monitoring=false`), and the token Secret filled (a `FAIL` each; the platform label only warns under `scripts/install.sh`, which removes it, and a Secret not created yet warns).

The default stays the platform monitoring (the `openshift.io/cluster-monitoring` label) in 0.2; it switches to user workload monitoring in 0.3, after one green lab gate in this mode (owner, 13 Dec 2026).

Check the scrape within a few minutes of the install, in the console (Observe, Targets, filter on the namespace) or with the query `up{namespace="opengpuaas"}`; both targets must be `1`.

An example Grafana dashboard built on the project's metrics is in `deploy/monitoring/grafana`. The install does not apply it; its README says how to import it into a Grafana of your own.

## OpenShift AI (install option)

Off by default. With it, a workbench or a model server of OpenShift AI that names a reservation's hardware profile gets the GPU of that reservation. It needs OpenShift AI 3.5 or later with workbenches or model servers, and namespaces with a team; it was written and tested for 3.6. An `LLMInferenceService` is not served. The profile appears by itself in OpenShift AI for each reservation that is marked (`spec.openshiftAI: true`), in a pool that is open to OpenShift AI, and holds a GPU, as "GPU reservation <name>", and leaves its lists when the reservation ends; the condition `OpenShiftAIReady` of the reservation says whether it is there, or why not. A project that Kueue manages (label `kueue.openshift.io/managed=true`) gets no profile: OpenShift AI lists only the profiles of queues there (`KueueProject`). Change CPU and memory in the workbench or the model server, not in the profile, which the controller puts right again. How it works is in [architecture.md](architecture.md), section 9.

**Turn it on.**

- *With Kustomize:* add `../../components/openshift-ai` to `components:` of your overlay, before `user-workload-monitoring` if you have it. With another namespace or another team label key, also add the replacements that `deploy/overlays/example/kustomization.yaml` comments under "the OpenShift AI option". Check the overlay and the cluster, then install:

  ```sh
  scripts/preflight.sh --check openshift-ai <overlay dir>
  scripts/install.sh <overlay dir>
  ```

  `install.sh` applies the webhook once the helper runs, and the policy bindings once OpenShift's service CA has written the webhook's certificate (up to 60 seconds), and last the controller's right to write hardware profiles. If the helper does not start or the certificate does not come (`oc get clusteroperator service-ca`), it ends with an error, the rest of the application is installed, and a first install refuses no workload: fix the cause and run it again. An overlay with only a part of the option is refused, and so is an install over objects that have the option's names and are not its own.
- *With the operator:* set `spec.openshiftAI.enabled: true` in the `OpenGPUaaS` (`oc patch opengpuaas cluster --type=merge -p '{"spec":{"openshiftAI":{"enabled":true}}}'`). The condition `OpenShiftAIReady` says what it waits for, or why it is not installed: OpenShift AI not found, too old, or changed in a way this version does not fit. It also waits while a role binding or a policy binding of the option was left by an earlier install and changed since, and the role or the policy it binds is missing: the install would give it its effect back; and while a role binding of the option binds another role, which Kubernetes lets nobody change: delete that one. The condition names the binding (reason `ObjectsLeft`): correct or delete it. `Ready` does not depend on it.

**Check it.** `oc -n opengpuaas rollout status deployment/opengpuaas-openshift-ai`, and with the operator `oc get opengpuaas cluster -o jsonpath='{.status.conditions[?(@.type=="OpenShiftAIReady")].message}'`.

**Choose the pools.** No pool is open to OpenShift AI until a cluster administrator says so, one by one: `oc patch gpupool <pool> --type=merge -p '{"spec":{"openshiftAI":true}}'`. In every other pool a mark is refused ("pool X is not open to OpenShift AI"), on every way it can be written. The field may be set before the option is on; the pools that say `true` are then open at once. A user then finds the box "Use with OpenShift AI" on Reserve a GPU, off until ticked, when a pool the team can take is open; the portal has no switch for the option or for the pools.

- *It is an offer, not a lock.* It decides what OpenShift AI offers. A claim written by hand into a workbench, a model server or any other pod still works, in every pool.
- *Taking a pool out* (`false`): OpenShift AI no longer offers its reservations and refuses new work with their profiles. Running work keeps its GPU until its reservation ends and can be stopped and started; when an edit in OpenShift AI's dashboard is refused, choose another hardware profile, which frees the GPU. The reservations keep their mark and can be renewed; open the pool again and they are offered again.
- *With Git:* a pool that Git holds with `openshiftAI: true` is open again at the next sync after it was taken out elsewhere, so change it in Git too. A reservation that Git still marks, after it was unmarked elsewhere, is refused once its pool is not open, and with it whatever is applied in the same step. A pool and a marked reservation applied together may be refused for a moment: apply again.

**After an upgrade of OpenShift AI,** turn the option off and on again: the API server checks the policies against OpenShift AI's kinds only when it receives them.

**Turn it off.** Set the field to `false`, or remove the component from the overlay and run `install.sh` again. The reservations' hardware profiles are taken out of OpenShift AI first, by the controller; the webhook goes once the last one is out and the API server refuses new ones (`DisablingProfiles` until then; `install.sh` waits two minutes, then stops with nothing removed), then the bindings, then the rest. When it stays there, the message says why: most often the controller is not running or cannot write the profiles (see its log and the condition `OpenShiftAIReady` of the reservations). When OpenShift AI or the API server refuses the question whether a profile can still be offered, the message carries its answer, for example a webhook of OpenShift AI that does not run: repair that first. When the controller's right on the profiles (`ClusterRoleBinding/opengpuaas-controller-openshift-ai`) was deleted by hand, the message says so: with the operator turn the option on and off again, with the scripts disable the profiles it names as below. A profile that it names as belonging to no reservation is yours to disable: `oc -n <project> annotate hardwareprofile.infrastructure.opendatahub.io <name> opendatahub.io/disabled=true --overwrite`. The profiles stay as disabled objects until their reservations end, so a stopped workload can still be edited. Nothing that runs is stopped: a workbench or a model server that has a GPU **keeps it until its reservation ends**, also after a change of its hardware profile, because nothing is left to take the claim out. To free the GPU earlier, release the reservation, or remove the entry `opengpuaas` from the workload's `resourceClaims` and from its containers.

With the option off nothing of it is on the cluster, but for this: the fields `openshiftAI` of the product's own kinds, a pool that still says `true` included, which is open again when the option comes back; the rule that refuses a mark in a pool that is not open; the disabled profiles of reservations that have not ended; the condition `OpenShiftAIReady` (`OptionOff`) of reservations that are still marked; and, with the operator, its policy `operator-restrictions-webhook`, which limits the operator alone, and the operator's own rights for the option.

## Usage and the idle flag (activity source)

The default activity source is `none`: the usage figures show "usage unknown" and no reservation is flagged idle ([known-issues.md](known-issues.md)). To read the usage of real cards, add the component `deploy/components/activity-prometheus` to your overlay after `deploy/base` (the path from your overlay, like the monitoring components above). It sets the controller argument `--activity-source=prometheus` and grants the controller's ServiceAccount the right to read pod metrics in `nvidia-gpu-operator` (a Role and RoleBinding there; the controller reads the DCGM exporter's series through the Thanos querier). Without that Role every read fails (403) and the usage stays unknown. For an exporter in another namespace, or another querier, see the header of the component's `kustomization.yaml`. With the operator, set `spec.activity.source: prometheus` and apply `activity-prometheus.yaml` by hand, as that header says. Preflight check 19 runs when the overlay sets the source: it checks the exporter's namespace, the controller's right to read and that framebuffer series exist (the last only a warning). [real-gpu-test.md](real-gpu-test.md), sections 5.7 and 7.5, give the test on real cards.

## Portal administrators

Portal administrators are the holders of the ClusterRole `opengpuaas-admin`. The install binds it only to the users and groups given with `--admin-user` and `--admin-group`. Add or remove administrators at any time, as a cluster administrator, with:

```sh
scripts/grant-admin.sh [--print] [--remove] [--user NAME]... [--group NAME]...
```

```sh
scripts/grant-admin.sh --user jane --group gpu-operators   # add
scripts/grant-admin.sh --remove --user jane                # remove
scripts/grant-admin.sh --print --user jane                 # show the commands, change nothing
```

The script keeps all administrators in one ClusterRoleBinding, `opengpuaas-admins`, labelled `app.kubernetes.io/part-of: opengpuaas`. It adds the given subjects and keeps those already there; adding a subject twice or removing one that is absent changes nothing. It uses `oc adm policy add-cluster-role-to-user` (or `-to-group`, `remove-cluster-role-from-user`, `remove-cluster-role-from-group`) with `--rolebinding-name=opengpuaas-admins`, which reads the binding and writes it back conditioned on its version, so a concurrent change makes the script fail instead of losing a subject; when the last subject is removed, `oc` deletes the binding (a binding left without subjects would grant nothing either). It refuses a binding of that name to another role. It prints what it did, the subjects left, and any other ClusterRoleBinding to `opengpuaas-admin` (made by hand, for example with `oc adm policy add-cluster-role-to-user opengpuaas-admin <user>`, which creates one named `opengpuaas-admin`); it never changes those, so removing a user here does not withdraw a grant made elsewhere. It takes `oc` from `$OC` or `PATH` and exits non-zero on any failure.

It refuses any user or group name starting with `system:`, and names `system:authenticated`, `system:authenticated:oauth` and `system:serviceaccounts` explicitly in its message: those would grant the role to service accounts or to every logged-in user, not to people. It also refuses names holding spaces, control characters, `/` or `%`, or starting with `-`.

To see who is an administrator: `oc get clusterrolebindings -o wide | grep opengpuaas-admin`. A user given the role sees `admin` true in `/api/v1/me` (see "Verify").

`opengpuaas-admin` gives write access to `GPUReservation` objects in every namespace and the marker permission (verb `administer` on `gpureservations/admin`) that the portal checks, on every request, to show the Admin pages (`/admin/home`, `/admin/teams`, `/admin/namespaces`, `/admin/pools`, `/admin/settings`, `/admin/usage`, `/admin/approvals` and the others of the Administration menu; anyone else gets "not found"). Holders need not be cluster administrators. The role grants no right on quotas or events: the portal writes those with its own ServiceAccount, on the strength of the marker, within the fence described in the admin guide.

## After install

Opt a namespace in. Only labelled namespaces are considered:

```sh
oc label namespace <namespace> opengpuaas.io/team=<team>
```

Anyone who can create pods in a namespace with a team can request a GPU for it: the shipped aggregated roles add `GPUReservation` rights to `edit` and `admin`, and read rights to `view`.

Give the namespace a service level with the level label (by default `opengpuaas.io/level`), then give the team a quota for each pool it may use. In 0.2 the quota belongs to the team, not to a namespace: a `GPUTeam` object holds, per pool, whether the team may use it (`access` On or Off), its quota in GB of GPU memory and, optionally, a cap per namespace. A pool that is not open to the team makes a request wait with reason `PoolNotOpen`; a request over the team's quota is refused with `OverQuota`. An administrator sets the team and level labels of a namespace on the Admin view's **Namespaces** tab (that tab sets only those two labels and enables nothing else) and edits the team's pools, quota and levels on the **Teams** and **Pools** tabs; see the administrator guide. The application creates no ResourceQuota on GPUs; once a namespace has a team, the controller adds one ResourceQuota, `opengpuaas-reservations`, that bounds only the number of `GPUReservation` objects the namespace stores (administrator guide, "Reservations a namespace may hold"). Leave it alone: the controller writes it back.

The valid levels are the entries of the key `levels` of the policy parameter ConfigMap (`default,gold,premium` in the shipped base, lowest first). A namespace with a team but no level cannot reserve: the request is refused (`NoLevel`). Label both keys in one command:

```sh
oc label namespace my-namespace opengpuaas.io/team=<team> opengpuaas.io/level=default
```

`scripts/install.sh` prints only the team label in its "Next steps"; the level label is needed too.

A team can be set up with `oc` as well. The smallest `GPUTeam` that worked on a real cluster (cluster-scoped; `quota` is the team's GPU memory in that pool):

```yaml
apiVersion: opengpuaas.io/v1alpha1
kind: GPUTeam
metadata:
  name: my-team
spec:
  team: my-team
  enabled: true
  pools:
    - pool: nvidia-a100-sxm4-80gb.gpu.nvidia.com
      quota: 60Gi
```

Shortly after, the controller adds the namespace's `opengpuaas-reservations` quota and the team's status shows the limit. Without `quota` on the entry the pool's own `teamQuota` applies, and where that is absent too there is no limit per team. In the portal: Admin > Pools, "Quota per team", and Admin > Teams.

## Verify

1. `oc -n opengpuaas get pods` shows the controller, portal and proxy pods ready.
2. Open the portal URL (`oc -n opengpuaas get route opengpuaas -o jsonpath='{.spec.host}'`) and log in with an OpenShift account. The Free GPUs page lists the pools and cards.
3. After logging in, open `/api/v1/me` on the same host. It returns your user name, your groups and `admin` as true or false; log in as a user given with `--admin-user` (or a member of an `--admin-group`) and it must say `admin` true. As an `opengpuaas-admin` holder, open `/admin/home`, then Teams, Pools and Settings in the Administration menu: each page opens, and a user without the role gets "not found" on `/admin/home`. If an Admin page fails, read the portal log (`oc -n opengpuaas logs deployment/opengpuaas-portal`).
4. Create an assignment from the portal or with `oc` (see the user guide). `oc get gpureservations.opengpuaas.io -A` (short name `gpur`) shows the phase; `Reserved` means a device is allocated.
5. `oc -n opengpuaas logs deployment/opengpuaas-controller` shows one JSON line per placement decision.
6. In the console, Observe, Targets shows the two targets of the namespace up (or query `up{namespace="opengpuaas"}`).

**With no GPU node yet** (the worker at zero, the normal first state of an autoscaled cluster), steps 1, 3, 5 and 6 hold, and steps 2 and 4 wait for a node: Free GPUs is empty, `oc get gpupools` shows the pool with MODE and SIZES empty (condition `SlicesSeen` False, reason `NoDevices`), and nothing can be reserved. A preflight run then ends with warnings and no failure: check 4 (no GPU driver detected, no ResourceSlice), 10 (no administrator, on a first install), 12b (namespace missing, before the install), 12c (audit profile), 21 (the admin-access namespace `nvidia-gpu-operator`) and 23 (no node publishes a ResourceSlice); checks 17, 18 and 22 pass without data. The decisions that depend on the node (the product name of the pool class, the taints for `--allocation-pod-tolerations`) wait for it too. When the node is up, run the preflight again, then steps 2 and 4.

## Upgrade

**0.3 is for fresh install only: uninstall an earlier version first, then install 0.3 as described above.** Use the uninstall script and the overlay of the version that is installed. **0.2 is a fresh install only** as well.

**The uninstall deletes the billing records, for good.** Save them first ([Back up and restore the billing records](admin/backup-and-restore.md)); a report that you export cannot be restored. The restore described there is for the same version, so finish the bills of the old version before you uninstall it.

A move from one release of 0.3 to a later one has not been tested, and this guide gives no steps for it.

Serving certificate pitfalls (from the install script): the service CA writes each certificate Secret from an annotation on its Service. If a Secret of that name already exists and belongs to another Service, the service CA records `service.beta.openshift.io/serving-cert-generation-error` on the Service and gives up after a few attempts. The script never deletes a certificate Secret. When a Secret is missing after 30 seconds it clears the error annotations so that the service CA tries again, and you can do the same by hand:

```sh
oc -n opengpuaas annotate service <name> \
  service.beta.openshift.io/serving-cert-generation-error- \
  service.beta.openshift.io/serving-cert-generation-error-num-
```

The four Services are `opengpuaas` (Secret `opengpuaas-proxy-tls`), `opengpuaas-portal` (Secret `opengpuaas-portal-tls`), `opengpuaas-controller-metrics` (Secret `opengpuaas-controller-metrics-tls`) and `opengpuaas-portal-metrics` (Secret `opengpuaas-portal-metrics-tls`). The controller and the portal reload their certificate files when they change.

## Uninstall

```sh
scripts/uninstall.sh [--yes] [--force] [--discard-billing-records] <overlay dir>
```

Use the overlay the install was made from, at the same version: it removes only the objects named in the rendered overlay, so an overlay of another version leaves behind what the installed version created and the overlay does not name (delete those by hand). It removes the objects named in the rendered overlay, and the ClusterRoleBinding `opengpuaas-admins` that the install and `scripts/grant-admin.sh` manage (it is not in the overlay). It lists any other ClusterRoleBinding to `opengpuaas-admin` and leaves it: a later install would recreate the role and so grant it again to their subjects, so delete those by hand if that is not wanted. It stops while any `GPUReservation` exists, because deleting the CRD would delete them before the controller releases their claims. List them with `oc get gpureservations.opengpuaas.io -A`, delete them and let the controller release them, or pass `--force` to continue anyway. It also stops when it cannot look them up (an API error or a missing right is not "none left"), unless `--force`. It also stops while billing records (`GPUUsageRecord`) exist and asks for `--discard-billing-records`: the namespace takes the records with it, for good, so export them first (the admin guide, "Read the usage and the billing report, and export it") and save them ([Back up and restore the billing records](admin/backup-and-restore.md)): an export cannot be restored. Without `--yes` it asks you to type the namespace name.

The controller's right to read the GPU plugin's DaemonSet, if it has one, goes before everything else, with `scripts/grant-rights.sh --remove`: the uninstall does not touch NVIDIA's namespace otherwise. If the right cannot be proven gone, the script stops with nothing of OpenGPUaaS removed, and names what still gives it: a RoleBinding that a user made for the controller's account in a namespace of their own stops it too. Delete it, or use `--force`: it then passes over such a RoleBinding, names it and leaves it, but only when OpenGPUaaS' own right is proven gone and only in a namespace that is neither the application's nor holds the GPU plugin. What is left gives rights in that user's namespace only, and gives them again to whoever creates the namespace and the ServiceAccount `opengpuaas-controller` again.

What an install of the OpenShift AI option in this namespace left is removed next, also when the overlay no longer includes it; an object of the same name that is not the product's is named and left. If one of them cannot be deleted, or serves this namespace without the product's labels, the script stops before anything else is removed: fix what it names, then run it again. The operator does the same when the option goes off or the `OpenGPUaaS` is deleted: it removes nothing of the option and says why (reason `ObjectsLeft` of the condition `OpenShiftAIReady`, or `Deleting`) while one of its objects is not its own alone. Both stop when a webhook configuration or a role binding with the option's name serves this namespace without the labels; whatever the labels, when one serves this namespace and something else, or when it cannot be told, as with a webhook that has a URL or a binding for a group; when a binding without the labels would lose the role or the policy it binds; and when the policy `controller-restrictions-profiles` or its binding lacks the labels while the controller has its right on the hardware profiles, since the removal has to close that policy first. The scripts also stop when that policy is missing. Check who made or changed the object they name, then delete or correct it. If the application's namespace is already going or gone, the operator does not wait: it names such an object in its log and leaves it, and removes the rest. A role binding left like that grants nothing, since its role goes, and a policy binding protects nothing, since its policy goes. Delete them by hand before the option is installed again, which would bring the role and the policies back under the same names. The option of another install, with the labels and all for another namespace, is left whole by the scripts, and the uninstall goes on; the operator, which has one install in a cluster, stops on such an object. Neither looks for webhook configurations of other names, nor for a ClusterRoleBinding of another name that somebody made to a role of the option: it grants nothing while the option is off, and the next install brings the role back, with `opengpuaas-openshift-ai` the right to list every team's reservations, with `opengpuaas-controller-openshift-ai` the right to write hardware profiles. Delete it by hand if that is not wanted (`oc get clusterrolebindings -o wide | grep openshift-ai`).

The order matters for the controller's identity. The policy bindings and ClusterRoleBindings (`opengpuaas-admins` included) go first, then the namespace (with everything in it, the two Secrets included), then the remaining cluster-scoped objects (policies, OAuthClient, ClusterRoles, CRD). Nobody can then recreate the namespace and ServiceAccount and inherit the controller's rights and exemptions. Claims left behind are deleted by an administrator, since users cannot delete them while the policies exist.

## Install through OLM

**Status: experimental.** The operator, its bundle and catalog are in the repository and tested (unit tests, an envtest suite, server-side dry runs), but no catalog has ever been installed through a `Subscription` on a cluster. No bundle or catalog image has been built or pushed for 0.2; the operator binary is part of the application image. A site that builds its own bundle and catalog images ([olm-packaging.md](olm-packaging.md)) can follow the steps below against its own registry; this path has not been exercised on a cluster. The Kustomize install above is the verified path. The design and the operator's rights are in [olm-packaging.md](olm-packaging.md).

With OLM, the operator renders the same `deploy/base` with the values of one cluster-scoped `OpenGPUaaS` named `cluster`, instead of a private overlay. It creates what `oc apply -k` and `install.sh` create (RBAC, admission policies, Deployments, Route, the OAuthClient with its client secret, the public URL ConfigMap), in the same order, and removes them in the order of the uninstall script when the `OpenGPUaaS` is deleted. You still create (and label) the namespace and the two Secrets, and grant the portal administrators.

**Images.** The catalog `quay.io/fer_wissem/opengpuaas-catalog`, the bundle `quay.io/fer_wissem/opengpuaas-bundle`, the operator and application image `quay.io/fer_wissem/opengpuaas` (one image, three entry points), and the Red Hat oauth-proxy (the allocation pod runs the application image). The application image's final stage is Red Hat Hardened Images (hi/static), pinned by digest. Each is pinned by digest once a release fills the placeholders: the bundle lists them in `relatedImages`, and until then the committed bundle carries all-zero placeholder digests (`make bundle-final` and `make catalog-final` refuse them).

### 1. Mirror (disconnected sites)

`oc-mirror` (v2) mirrors the catalog, the bundle and every related image. An `ImageSetConfiguration`, with the catalog by the digest of the release you install:

```yaml
apiVersion: mirror.openshift.io/v2alpha1
kind: ImageSetConfiguration
mirror:
  operators:
    - catalog: quay.io/fer_wissem/opengpuaas-catalog@sha256:<digest>
      packages:
        - name: opengpuaas
          channels:
            - name: stable
```

On a machine with access to the registries, then on the disconnected side:

```sh
oc mirror -c imageset-config.yaml file://<archive dir> --v2
oc mirror -c imageset-config.yaml --from file://<archive dir> docker://<mirror registry> --v2
```

Apply the `ImageDigestMirrorSet` and `CatalogSource` that `oc-mirror` writes under `<archive dir>/working-dir/cluster-resources/`. Use that `CatalogSource` in step 2 instead of the one shown, and point the `Subscription`'s `source` and `sourceNamespace` at it.

### 2. The operator

As a cluster administrator. The operator has a namespace of its own, separate from the application's; only cluster administrators may hold rights in it, since its ServiceAccount holds the operator's broad rights.

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: opengpuaas-operator
---
apiVersion: operators.coreos.com/v1alpha1
kind: CatalogSource
metadata:
  name: opengpuaas-catalog
  namespace: opengpuaas-operator
spec:
  sourceType: grpc
  image: quay.io/fer_wissem/opengpuaas-catalog@sha256:<digest>
  displayName: OpenGPUaaS
  grpcPodConfig:
    securityContextConfig: restricted
---
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: opengpuaas-operator
  namespace: opengpuaas-operator
spec: {}                     # all namespaces: the only install mode
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: opengpuaas
  namespace: opengpuaas-operator
spec:
  name: opengpuaas
  channel: stable            # or fast
  source: opengpuaas-catalog
  sourceNamespace: opengpuaas-operator
  installPlanApproval: Manual
```

With `Manual` approval, read the install plan, then approve it:

```sh
oc -n opengpuaas-operator get installplan
oc -n opengpuaas-operator patch installplan <name> --type merge -p '{"spec":{"approved":true}}'
oc -n opengpuaas-operator get csv -w     # PHASE Succeeded
```

Installing the operator installs nothing of the application yet. On start the operator reads the UID of its own ServiceAccount (the CSV grants `get` on it, by name, in the operator's namespace), applies the ValidatingAdmissionPolicy and binding `opengpuaas-write-protection`, and does nothing while they are missing or changed (condition `WriteProtectionReady`). Create the `OpenGPUaaS` once the CSV reports `Succeeded` and the operator has run for a minute: one written before the operator applied the policy, or within 30 seconds after, is untrusted until a cluster administrator changes it, and one created within 60 seconds after is untrusted until it is created again (step 4, "Check an existing `OpenGPUaaS`").

**Who may write the `OpenGPUaaS`.** Writing it is equivalent to cluster administration: it chooses the images that run with the controller's cluster-wide rights, the allocation pod image the policies admit, the node placement, and the route host that becomes the OAuth redirect URI, and deleting it removes the admission policies. Classic OLM generates, for every CRD a bundle owns, the ClusterRoles `<plural>.<group>-<version>-admin`, `-edit` and `-view` and aggregates them into the cluster's `admin`, `edit` and `view` roles (labels `rbac.authorization.k8s.io/aggregate-to-admin` and so on; the same on 4.21 and 5.x). For the `OpenGPUaaS`, which is cluster-scoped, that gives every verb to whoever holds `admin` through a ClusterRoleBinding, and create, update, patch and delete to whoever holds `edit` cluster-wide; RBAC cannot take that back. `opengpuaas-write-protection` therefore admits a create, update or delete of the `OpenGPUaaS`, status included, only from a cluster administrator (someone who may `escalate` ClusterRoles) and from the operator's ServiceAccount, recognised by its user name and its UID, which may write the status and its finalizer but not the spec. Holders of a namespace-scoped `admin` or `edit` binding were never concerned: the resource is cluster-scoped. A holder of a cluster-wide `edit` or `admin` binding is already equivalent to a cluster administrator: both roles grant `impersonate` on ServiceAccounts and the creation of pods that run as any ServiceAccount, the operator's included, in every namespace. The write protection is defence in depth against everyone else, not a boundary against them; grant `edit` and `admin` cluster-wide only to people you would make cluster administrators. Removing the operator leaves the policy in place, protecting the resource for as long as it exists. When you remove the operator, a cluster administrator deletes the policy and its binding (after the CRDs), or keeps the operator's namespace. The policy admits the operator by the UID of its ServiceAccount, so a ServiceAccount created again under the same name, in a namespace deleted and created again, gains no write access either way.

**What OLM's roles add for `GPUReservation`.** The bundle must own the `GPUReservation` CRD too: OLM installs and upgrades only CRDs its CSV owns, and declaring it `required` would make OLM look for another operator that provides it, which does not exist, so the install would never resolve. OLM therefore also aggregates `gpureservations.opengpuaas.io-v1alpha1-admin` (verb `*` on `gpureservations`), `-edit` (create, update, patch, delete) and `-view` (get, list, watch) into `admin`, `edit` and `view`. Compared with the project's own aggregated roles (`opengpuaas-gpureservations-edit`: get, list, watch, create, update, patch, delete for `edit` and `admin`; `-view` for `view`), `edit` and `view` gain nothing; `admin`, in each namespace where it is bound, gains `deletecollection` and any custom verb on the main resource. `deletecollection` deletes each assignment through the same admission as a single delete (`gpureservation-policy` runs per object, and the controller's release finalizer still holds each one), and no shipped check asks for a custom verb on `gpureservations` itself. No role gains anything on `gpureservations/status`, `gpureservations/finalizers` or the admin marker `gpureservations/admin`: RBAC rules on `gpureservations` do not cover its subresources. The portal administrator role `opengpuaas-admin` is unaffected.

### 3. The namespace and the two Secrets, first

The operator copies the OAuth client secret from a Secret and never generates one. Create the application namespace and both Secrets before the `OpenGPUaaS` (bash; no secret on a command line). The operator takes a namespace that exists already only when it carries the label `opengpuaas.io/application-namespace=true`, which only a cluster administrator can set, and only while it holds no RoleBinding but the adoption binding below, the operator's own and OpenShift's defaults (`system:deployers`, `system:image-builders`, `system:image-pullers`, unchanged); any other is listed in `status.unexpectedRoleBindings` and the operator installs nothing until it is removed. Nor does it install while a ServiceAccount named like one of the application's (`opengpuaas-controller`, `opengpuaas-portal`, `opengpuaas-proxy`, and `opengpuaas-metrics-scraper` with user workload monitoring) exists without the operator's label, or, until the namespace carries the operator's install marker, while any of these four or `opengpuaas-openshift-ai` exists at all, or any Pod, ReplicationController, Deployment, ReplicaSet, StatefulSet, DaemonSet, Job, CronJob or DeploymentConfig (when served), whatever its name and labels: all are listed in `status.unexpectedServiceAccountUse` (`ServiceAccount/<name>`, `Pod/<name>`, `Deployment/<name>` and so on). A Pod that names one of those ServiceAccounts is refused until the operator creates it and then receives its tokens, and a controller keeps creating such Pods from its template. A Deployment that carries the operator's label and the name of one of its Deployments is no exception: the operator's server-side apply takes over only the fields it sets, and would keep, say, extra init containers and volumes. Before the first install keep the namespace empty except for platform defaults, the adoption grant and the two Secrets. The install marker is the annotation `opengpuaas.io/installed-by` on the Namespace object, holding the UID of the `OpenGPUaaS`: the operator writes it once it has accepted the namespace (or creates the namespace with it) and before it applies anything else, and from then on its own ReplicaSets and Pods do not stop it. Namespace administrators cannot write the Namespace object on OpenShift. A marker with another UID, left by an earlier `OpenGPUaaS`, does not count: a `OpenGPUaaS` created again finds that namespace as if never installed, and the workloads and ServiceAccounts of the earlier install must be deleted first (or the namespace with them). The operator does not look for Secrets of type `kubernetes.io/service-account-token` (that would need `list` on every Secret of the cluster): make sure none exists in the namespace for those names (check with `oc -n "$APP_NS" get secrets --field-selector type=kubernetes.io/service-account-token` after verifying the target below). Use `oc create namespace`, not `oc new-project`, which binds `admin` to the requester: whoever administers the namespace could mint tokens of the controller's ServiceAccount.

Before running any command, set `OP_NS` in your Bash shell to the actual operator namespace from the succeeded CSV. Check the operator Deployment and its ServiceAccount against that CSV. Set `APP_NS` to the distinct namespace you intend to use in `spec.namespace`. Keep both under exclusive administrator control. Stop after any error. Run each step separately. If the application namespace already exists, verify its ownership and label instead of creating it again.

```sh
verify_targets() {
  [[ ${APP_NS:-} =~ ^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$ &&
     ${OP_NS:-} =~ ^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$ &&
     $APP_NS != "$OP_NS" ]] || return 1
  oc -n "$OP_NS" get serviceaccount opengpuaas-operator -o name
}
verify_targets && oc create namespace "$APP_NS" &&
  oc label namespace "$APP_NS" opengpuaas.io/application-namespace=true
```

Before granting access, run the token check above and inspect all bindings and workloads. Require an empty workload list, including scaled-to-zero and suspended controllers. On OpenShift check DeploymentConfigs when the API is served. If discovery fails, stop.

```sh
verify_targets && oc -n "$APP_NS" get pods,replicationcontrollers,deployments.apps,replicasets.apps,statefulsets.apps,daemonsets.apps,jobs.batch,cronjobs.batch
verify_targets && oc -n "$APP_NS" get deploymentconfigs.apps.openshift.io  # when served
verify_targets && oc -n "$APP_NS" get serviceaccounts  # none named opengpuaas-*
```

Stop if another writer or a controller outside the namespace can create workloads there. The grant allows the operator to list full workload specifications after installation even though it requests only metadata.

**Inspect first.** Review all RoleBindings in the application namespace, including other names and labels, and inspect the Role. Check the administrator provenance of any existing objects. Stop on any uncertainty, termination, foreign object or mismatch. Never overwrite an existing object.

```sh
verify_targets && oc -n "$APP_NS" get rolebindings -o yaml &&
  oc -n "$APP_NS" get role opengpuaas-operator-adoption --ignore-not-found -o yaml
```

The only permitted reference to this local Role is the live RoleBinding named `opengpuaas-operator-adoption`, with roleRef group `rbac.authorization.k8s.io`, kind `Role`, the same name and exactly one subject, ServiceAccount `opengpuaas-operator` in the verified operator namespace. If that binding already exists, verify it before creating the Role. Creating a missing Role activates every reference immediately.

**Only if the Role is absent** and the inspection passed, run this command.

```sh
verify_targets && oc -n "$APP_NS" create role opengpuaas-operator-adoption --verb=list --resource=deployments.apps,replicasets.apps,statefulsets.apps,daemonsets.apps,jobs.batch,cronjobs.batch
```

**Stop and verify the Role**, including when only the binding is missing.

```sh
verify_targets && oc -n "$APP_NS" get role opengpuaas-operator-adoption -o yaml
```

Require exactly two rules, each with only `list`. The `apps` rule covers deployments, replicasets, statefulsets and daemonsets. The `batch` rule covers jobs and cronjobs. Stop on any difference. Recheck all RoleBindings. **Only if the binding is missing** and the Role passed verification, run this command.

```sh
verify_targets && oc -n "$APP_NS" create rolebinding opengpuaas-operator-adoption --role=opengpuaas-operator-adoption --serviceaccount="$OP_NS:opengpuaas-operator"
```

Verify the resulting binding against the exact reference and subject above.

```sh
verify_targets && oc -n "$APP_NS" get rolebindings -o yaml
```

Verify effective access as the operator account with all its standard groups. Set `OTHER_NS` to an existing unrelated namespace. Verify the three namespaces are distinct. Run the following in the same shell. The first call for each resource must print `yes`. Each of the remaining three must print `no` (exit 1 for denial). An error or missing answer proves nothing. Stop on any unexpected result or broader access.

```sh
check_adoption_access() {
  verify_targets || return 1
  [[ ${OTHER_NS:-} =~ ^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$ &&
     $OTHER_NS != "$APP_NS" && $OTHER_NS != "$OP_NS" ]] || return 1
  oc get namespace "$OTHER_NS" -o name || return 1
  local identity=(--as="system:serviceaccount:$OP_NS:opengpuaas-operator"
    --as-group=system:serviceaccounts --as-group="system:serviceaccounts:$OP_NS"
    --as-group=system:authenticated)
  local kind
  for kind in deployments.apps replicasets.apps statefulsets.apps daemonsets.apps jobs.batch cronjobs.batch; do
    echo "$kind"
    oc auth can-i list "$kind" -n "$APP_NS" "${identity[@]}"
    oc auth can-i list "$kind" -A "${identity[@]}"
    oc auth can-i list "$kind" -n "$OP_NS" "${identity[@]}"
    oc auth can-i list "$kind" -n "$OTHER_NS" "${identity[@]}"
  done
}
check_adoption_access
```

Missing list access reports `AdoptionAccessRequired` and retries after 30 seconds.


Create both Secrets before submitting the application resource.

```sh
verify_targets && head -c 24 /dev/urandom | base64 | tr -d '\n' | oc -n "$APP_NS" \
  create secret generic opengpuaas-portal-session --from-file=session_secret=/dev/stdin
verify_targets && head -c 32 /dev/urandom | base64 | tr -d '/+=\n' | oc -n "$APP_NS" \
  create secret generic opengpuaas-portal-oauth-client --from-file=client_secret=/dev/stdin
```

#### Another namespace or Secret name

The operator's rights name this namespace and the OAuth client Secret. With install mode AllNamespaces a name in a rule applies in every namespace: the operator may read a Secret named `opengpuaas-portal-oauth-client` in any namespace, and delete a namespace named `opengpuaas`. If you choose other names (`spec.namespace`, `spec.secrets.oauthClient`), also grant its ServiceAccount (`system:serviceaccount:opengpuaas-operator:opengpuaas-operator`) `get` on that Secret and `delete` on that namespace. Before writing anything the operator asks the API server (SelfSubjectAccessReview) whether it holds both rights; until it does, the condition `PermissionsReady` is false with reason `Forbidden`, names the missing right, and nothing is installed.

#### The cluster checks the operator does not make

The operator checks the pools, the DeviceClasses, the namespace's RoleBindings and ServiceAccounts, but not who may change namespaces, existing claims and templates, admin-access namespaces or who may obtain the controller's token (preflight checks 16, 20, 21 and 12b of the Kustomize route). Before step 4, run check 16, which needs no overlay, and look at the other three by hand. Run check 16 again after the install: it also fails on any ClusterRoleBinding of `opengpuaas-pool-editor` or `opengpuaas-namespace-labeler`, and one can be made between the operator's install and its first pass.

```sh
scripts/preflight.sh --check namespace-writers            # check 16; PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS as in "Preflight"
oc get namespaces -l resource.kubernetes.io/admin-access=true   # check 21: only the GPU Operator's namespace
oc get resourceclaimtemplates,resourceclaims -A           # check 20: none for a pool or protected class but the GPU Operator's admin-access ones
scripts/preflight.sh --check policy-params                # check 24, after step 4: the parameter ConfigMap and its guard
```

**The time limit of the API server.** Pools that the operator manages (those with a `GPUPoolClass`) need a Kubernetes API server whose `--request-timeout` is 60 seconds or less. A longer limit is not supported with them. Before the operator makes the `DeviceClass` of such a pool, or replaces one that was changed, and before the last count of a pool being removed, it allows 60 seconds for a request that the API server had already let in. With a longer limit such a request could be stored after the last check. OpenGPUaaS does not check the limit.

Before you make the first `GPUPoolClass`, have positive proof that every API server that serves the cluster runs now with a limit from 1 to 60 seconds. A setting that you do not find, the value of one server only, or a configuration that may be old is no proof. This guide has no tested command for it yet: ask whoever runs the control plane. **If the limit is unknown, or the servers differ, make no `GPUPoolClass`.** Pools made by hand do not use this wait.

For check 12b, after step 4, keep the rights the admin guide lists under "Protecting the controller's token" with cluster administrators, in the application namespace and in `opengpuaas-operator`.

### 4. The `OpenGPUaaS`

Replace the namespace placeholder with the exact verified value of `APP_NS`. Check the saved file before submitting it. YAML does not expand shell variables.

```yaml
apiVersion: opengpuaas.io/v1alpha1
kind: OpenGPUaaS
metadata:
  name: cluster              # the only name accepted
spec:
  namespace: <verified-application-namespace>
  pools:                     # your DeviceClass names, in order; [] when the operator manages every pool
    - gpu-a.example.com
    - gpu-b.example.com
  attributes:                # NVIDIA driver; the defaults suit the simulated driver
    product: productName
    card: parentUUID
  route:
    host: gpu-portal.apps.example.com    # optional; under the cluster ingress domain
```

Every value of the private overlay table above has its field; see [olm-packaging.md](olm-packaging.md), "Configuration". `spec.mig` is the one field a cluster administrator may also change from the portal (Admin > Settings, MIG mode): see the administrator guide, [Change the MIG mode](admin-guide.md#change-the-mig-mode). Images default to the bundle's `relatedImages`; `spec.images` overrides them, by digest. `route.host`, which becomes the OAuth redirect URI, must be under the cluster ingress domain (`oc get ingresses.config.openshift.io cluster -o jsonpath='{.spec.domain}'`); leave it empty to let the router choose. The operator validates the spec before applying anything and reports problems in the condition `SpecValid`. A spec that is refused later, after an install, is not applied: the operator keeps the application in step with the last valid spec (`status.appliedSpec`) on every resync and reports `Ready` false with reason `InvalidSpec`. Then:

```sh
oc get opengpuaas cluster -w     # READY True
oc get opengpuaas cluster -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
```

Each part has its condition (`NamespaceReady`, `PoliciesReady`, `RBACReady`, `ConfigurationReady`, `NetworkReady`, `MonitoringReady`, `RouteReady`, `OAuthClientReady`, `DeploymentsReady`), besides `WriteProtectionReady`, `SpecUntrusted`, `SpecValid`, `PermissionsReady`, `RouteAdmitted`, `PoolLoginReady` and `PoolRoleUnbound` (both below), and `PoolClaimsReserved` (true when the last look found no claim without a reservation for the pools made by hand, by the marks of each claim, which is no proof: see "After a time without protection" in the [admin guide](admin-guide.md); false when a claim for such a pool has no confirmed reservation; it names the claims, which are not proven to be foreign, and `Ready` does not depend on it. When it is false and names no claim, the operator cannot tell, for example in the first minutes after a change of the pools, and for as long as such a change is held (`PoolsAvailable`). During a removal it is not refreshed); `PoolsAvailable` is false when a pool has no DeviceClass (reason `DeviceClassMissing`; the install goes on), false with reason `PoolDriverUnknown` while a pool's DeviceClass has no `device.driver == "<driver>"` selector, and false with reason `UnprotectedDeviceClasses` while a DeviceClass outside the pools is not pinned to another driver: the message names the classes, `Ready` is false with the same reason, and only the namespace, policies, roles, parameter ConfigMap and public URL are repaired (with the settings the live policies carry) until the classes are listed in `spec.pools`, disabled in the driver's installation, pinned to another driver, or (if pinned to no driver) listed in `spec.acknowledgedDeviceClasses`. A missing pool class holds the install the same way (reason `DeviceClassMissingUnprotected`) while any other DeviceClass that is not acknowledged exists. The operator checks this on every reconcile, so the install resumes within 30 seconds once they are. The portal URL is `https://` followed by `status.routeHost`.

**Never bind the ClusterRole `opengpuaas-pool-editor`.** It comes with the operator's package and only limits the portal's tokens: with it, a cluster administrator will change managed pools from the portal. Somebody it is bound to could do that with a portal token too. The policy `pool-editor-binding-guard` refuses such a ClusterRoleBinding and no other; one from before the policy stays until you delete it. The portal's login asks for the right only while the role is there and, the first time, only when nobody is bound to it. The condition `PoolLoginReady` is true once the login asks for it. While it is false, its reason says what is missing (`RoleMissing`, `ClientNotReady`, `PortalNotReady`, `GuardNotInForce`, `GuardSettling`, `RoleBound`, `ClientSettling`, `ProxyRollingOut`, `Unreadable`) and the login is set to ask for what it asked before; `RollingOut` means that the proxy is changing. After an install, a start of the operator or a failure of the `OAuthClient`, `ClientSettling` for about 10 minutes is normal: the operator first sees that the client stays right; a login that asks for the right already keeps it when the operator starts again. The condition `PoolRoleUnbound` is false with the names of the bindings when somebody is bound to the role, whenever that was made; when there are too many to name, it says how many are left out and how to list them all (`Unreadable`: the operator cannot tell). Delete each binding yourself; the operator never does. `Ready` waits for neither. To take the right out of the login, delete the role: `oc delete clusterrole opengpuaas-pool-editor`. The operator changes the login back at its next pass, usually within 10 minutes. That revokes no token given before. If the role comes back, so does the right, 10 to 20 minutes later.

The operator writes the OAuth redirect URI and the public URL only once a router has admitted the portal's Route for its host (`status.ingress` holds an entry for `spec.host` with `Admitted=True`, and none refuses it) and every router that admitted it keeps a host to one namespace (its IngressController leaves `spec.routeAdmission.namespaceOwnership` unset or `Strict`). Until then `RouteAdmitted` is false with the router's reason (`HostAlreadyClaimed` when another Route claimed the host first, `InterNamespaceAllowed`, or `RouterUnverified` when the operator cannot read the IngressController), the Deployments are not rolled out, and a redirect URI and a public URL written earlier are removed (the ConfigMap `opengpuaas-portal-config` keeps an empty `publicURL`; a portal restarted then accepts no write). The same holds while the Route has no host. Choose a host nobody has claimed ("The private overlay", above). The operator does not watch IngressControllers: it reads them on every reconcile, so a router switched to `InterNamespaceAllowed` after the install is noticed at the next resync, within 10 minutes, and the redirect URI and the public URL stay in place until then. Change `spec.reviewed` to make it reconcile at once.

#### Check an existing `OpenGPUaaS`

Whoever could write the `OpenGPUaaS` while `opengpuaas-write-protection` was missing could have chosen what the operator runs: the window before the operator first applies the policy, or the time between someone deleting or loosening the policy and the operator's next repair. So whenever the operator creates or repairs the policy, it records the current `metadata.generation` of the `OpenGPUaaS` as untrusted (on the policy itself, annotation `opengpuaas.io/untrusted-generation`, which only cluster administrators and the operator may write; `status.untrustedGeneration` repeats it), adds every generation it sees in the 30 seconds after (the API server enforces a new policy a moment after it is written), and installs, changes and removes nothing, deletion included, while `metadata.generation` is not greater: the condition `SpecUntrusted` is true and `Ready` false with reason `SpecUntrusted`. With no `OpenGPUaaS` at the first start there is nothing to record.

A cluster administrator then reviews the whole resource, the spec and the status (`oc get opengpuaas cluster -o yaml`: images, `nodePlacement`, `route.host`, `secrets`, `namespace`, `status.namespace`), corrects what they did not choose, and changes the spec, which increases `metadata.generation`; `spec.reviewed` exists for that and has no other effect:

```sh
oc patch opengpuaas cluster --type=merge -p '{"spec":{"reviewed":"2026-11-29 reviewed by <name>"}}'
oc get opengpuaas cluster -o jsonpath='{.metadata.generation} {.status.untrustedGeneration}{"\n"}'
```

An annotation or label change does not increase the generation and does not count; `oc edit` of any spec field does. A change made in the 30 seconds after the repair is untrusted too: change it again after them.

The record also names the `OpenGPUaaS` by its UID (annotation `opengpuaas.io/untrusted-uid`): one created after the record settled, with another UID, could only have been created by a cluster administrator and is trusted whatever its generation, provided its `creationTimestamp` is more than 60 seconds after the repair (the 30 seconds plus a margin of 30 more, against a policy enforced late or a skew between the operator's clock and the API server's). One created earlier is untrusted (`SpecUntrusted` true, reason `CreatedDuringRepair`): review it, delete it and create it again. The 30 seconds are load-bearing: the operator assumes every API server enforces the policy within them and that the clocks differ by less; keep the cluster's clocks synchronized. And it holds the UID and `metadata.generation` of the policy and of its binding as the operator applied them (annotations `opengpuaas.io/applied-policy` and `-binding`): a policy or binding created again, or changed even if changed back before the operator looked, counts as a repair, and the `OpenGPUaaS` is untrusted again.

**Deleting an untrusted `OpenGPUaaS`.** The deletion increases `metadata.generation` too, but it is not a review: the status, whose `status.namespace` says which namespace uninstall deletes, may have been rewritten while the protection was missing. So when the `OpenGPUaaS` the record names is deleted after the record settled without a review first, the operator removes nothing (`SpecUntrusted` true, reason `DeletedUnreviewed`). Whether it was deleted after is told by the read that settled the record, which notes whether the `OpenGPUaaS` already carried a `deletionTimestamp` (annotation `opengpuaas.io/untrusted-deleted`), not by comparing clocks. Review the status, correct it if needed, and change `spec.reviewed`, as above; the removal then proceeds. Reviewing before you delete saves that step.

### 5. Administrators, namespaces, quotas

As with the Kustomize install: `scripts/grant-admin.sh` for the portal administrators, the team label on namespaces and the per-pool quotas ("Portal administrators" and "After install" above). The operator grants nothing to people.

For the GPU stack switch, once the `OpenGPUaaS` is `Ready`, run `scripts/grant-rights.sh <application namespace>`: it finds NVIDIA's DaemonSet and gives the controller the right to read it ("Nodes outside OpenGPUaaS", step 4).

### Changes, upgrade, removal

- **Change a setting** by editing the `OpenGPUaaS` (`oc edit opengpuaas cluster`; a cluster administrator). A change of pools takes at least two reconciles: the first loosens the policies and the parameter ConfigMap to every pool of both lists and gives the Deployments the new arguments, the one after the rollout tightens them to the new list. The pools page of the Admin view shows overlay patches; with the operator, change `spec.pools` instead. `spec.namespace` cannot change.
- **Upgrade** through the `Subscription`: not tested, and this guide gives no steps for it. What the operator does by design: when a new release renders `opengpuaas-write-protection` differently (or records more on it), the new operator finds the live policy differing, applies its own and treats the `OpenGPUaaS` as untrusted, as after any repair: after the upgrade, check `SpecUntrusted` and, if it is true, review the resource and change `spec.reviewed` ("Check an existing `OpenGPUaaS`").
- **Remove the application**: first take away the controller's right on the GPU plugin's DaemonSet, if you gave it (`scripts/grant-rights.sh --remove <application namespace>`; the operator cannot see it), then delete the `OpenGPUaaS`. It is refused while a pool with a `GPUPoolClass` exists (delete those first: `oc delete gpupoolclass <name>`), then while any `GPUReservation` exists, and the condition `Deleting` gives the count (`oc get gpureservations.opengpuaas.io -A` lists the reservations); the counts are taken again on every pass until the deletion of the application namespace has started (the namespace is terminating or gone), whatever is left of the bindings. The condition only reports progress; the operator reads it from the cluster. The operator then deletes the policy bindings and ClusterRoleBindings, the namespace with the Secrets, then the policies, the OAuthClient and the ClusterRoles, each only if it carries the label `app.kubernetes.io/managed-by=opengpuaas-operator`, the namespace only if it also carries the install marker of this `OpenGPUaaS` (which goes with it; a marker with another UID leaves the namespace in place), and only in the namespace recorded in `status.namespace` (when it is empty, nothing was installed and nothing is deleted). The CRDs, `opengpuaas-write-protection` and `gpupoolclass-write-protection` stay, and `managed-deviceclass-protection` when there ever was a managed pool.
- **Check the adoption grant before releasing the operator identity.** Normally the application namespace disappears with its Role and RoleBinding. If it survives, retain exclusive administrator control. Compare both live objects against the trusted records from step 3, including their UIDs, current revisions, rules, subject and reference. Stop on any mismatch or concurrent writer. The following commands cannot enforce UID preconditions. Run the first only after this check.

  ```sh
  verify_targets && oc -n "$APP_NS" delete rolebinding opengpuaas-operator-adoption
  ```

  Confirm the binding is gone. Check all remaining bindings for references to the Role. Verify the Role again before removing it.

  ```sh
  verify_targets && oc -n "$APP_NS" delete role opengpuaas-operator-adoption
  ```

  Confirm both objects are absent and repeat the access checks in step 3. Every answer must now be `no`. Stop removal on any uncertainty.
- **Remove the operator** afterwards. Even when keeping the application, revoke and verify the adoption grant as above before releasing the operator ServiceAccount or its namespace. Recreating that account name would otherwise restore its access. Then delete the `Subscription`, the CSV (`oc -n opengpuaas-operator delete csv <name>`), the OperatorGroup, the CatalogSource and the namespace `opengpuaas-operator`. Removing the operator first leaves the application and its protections running, unmanaged. Delete the CRDs last, by hand, and only when no assignment is left; then the ValidatingAdmissionPolicyBindings and ValidatingAdmissionPolicies `opengpuaas-write-protection`, `gpupoolclass-write-protection`, `managed-deviceclass-protection` (when there ever was a managed pool), `pool-editor-binding-guard`, `operator-restrictions-secrets` and `operator-restrictions-webhook` (or keep the namespace `opengpuaas-operator`; see step 2). A reinstalled operator applies the policy again for its own ServiceAccount and treats a `OpenGPUaaS` that exists then as untrusted.

## Real GPUs

The step-by-step install and test guide for real cards (Static MIG, one node, one or two cards), with the list of what to re-check there, is [real-gpu-test.md](real-gpu-test.md).

**Platform note: the GPU Operator's DCGM exporter in static MIG.** On the GPU Operator's DRA route (`GPUCluster`), the DCGM exporter and the validator each ask for a whole GPU. With the card cut into static MIG slices there is none, so both stay `Pending`, and pods created before the cut stay bound to a GPU device that no longer exists until they are deleted. The fix is on the NVIDIA side: give the exporter a claim on the MIG devices, or admin access to the devices, as the GPU Operator's documentation describes for its version. Without the exporter OpenGPUaaS works, reservations included, but it has no activity source: usage shows as unknown and nothing is flagged idle (see the admin guide).

## Known limitations

- Verified on the simulated driver; on real cards only the classic route was tested, on the lab A100 80GB (phase H 7 Dec 2026 and the final campaign 11 Dec 2026). See [Re-check on real GPUs](real-gpu-test.md#7-re-check-on-real-gpus).
- Tainted GPU nodes need `--allocation-pod-tolerations` and the matching `allocationPodTolerationKeys` of `controller-restrictions-pods` (overlay table), or `spec.allocationPod.tolerationKeys` with the operator; without them no claim is ever allocated on those nodes and every assignment ends `Unschedulable`. The allocation pod tolerates every effect of a listed key, including `NoExecute`, and nothing else; it sets no node selector or affinity, since the claim's device decides the node.
- The base sets `--position-attribute=partition` and `--position-preference=false`. The NVIDIA driver publishes no placement attribute, so on NVIDIA the argument is set empty (`deploy/overlays/nvidia-example`) and the position preference stays off.
- An expired assignment is deleted at its deletion date, the expiry plus `--expiry-grace` (72h unless set). The pods still using its claim are stopped earlier, at the expiry plus `--expiry-stop-delay` (24h unless set, at the latest the deletion date), and the pods of a released assignment at the release plus `--release-stop-delay` (15m unless set). The operator gives `--expiry-grace` and `--release-stop-delay` the same values on the controller and the portal; neither base Deployment sets `--release-stop-delay` and both binaries default to the same value, so an install by Kustomize needs nothing unless you change it; then set it on both Deployments, because the Release page computes the stop date from the portal's copy. See the user guide and the admin guide, "Deletion after expiry".
- The metrics are scraped by the platform monitoring stack by default, or by user workload monitoring with the install option (see "Monitoring"); another stack needs the overlay changes described there.
- The Admin view does not create DeviceClasses or list disabled namespaces that still hold GPUs.
- The portal keeps no state outside its memory and runs one replica; its write rate limiter (10 writes per identity per minute) is per process.
- The portal refuses a signed-out token until the token expires, from a list kept in memory: each replica holds its own, and a restart empties it.
- Renaming the namespace or ServiceAccounts means patching every policy variable and ConfigMap key that carries them. Two patches are mandatory in a plain overlay: `spec.paramRef.namespace` of the `gpureservation-policy` binding and the namespace in the first match condition of `policy-params-protection` (table above, example overlay). Without the first, every GPUReservation write is refused; without the second, the parameter ConfigMap is unguarded.
- The OLM install is experimental: implemented and tested, but never run through a `Subscription` on a cluster, and no bundle or catalog image is built or pushed for 0.2; see "Install through OLM" and [olm-packaging.md](olm-packaging.md).
