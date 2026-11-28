# Install guide

This guide takes a cluster administrator from an empty cluster to a working DRA GPU Portal: prerequisites, the private overlay, preflight checks, install, granting the administrator role, opting namespaces in, creating GPU quotas, verifying, upgrading and uninstalling. It is written for a reader who knows OpenShift but not this project. Only `oc` is needed on the install machine.

## Prerequisites

- OpenShift 4.21 or later, or 5.x. DRA is generally available from 4.21; older releases are not supported. `scripts/preflight.sh` checks the version and that `resource.k8s.io` serves `resourceslices` and `deviceclasses`.
- A DRA GPU driver that publishes `ResourceSlice` objects, with one `DeviceClass` per card model. Each such class is a pool. On a cluster without GPUs, the simulated driver in `hack/sim-driver` stands in; it is for development only and must not run next to the NVIDIA driver.
- Every DeviceClass that selects the driver's devices must be a pool or be disabled in the driver's installation. The NVIDIA driver ships broad default classes (such as `gpu.nvidia.com` and `mig.nvidia.com`). A class outside the pool list would let a user claim a GPU outside the rules. The controller warns at start about any such class.
- `oc`, logged in as a cluster administrator. The install creates cluster-scoped objects (CRD, ClusterRoles and bindings, admission policies and bindings, an OAuthClient) and a namespace.
- The container images, reachable from the cluster: the project image (built from this repository; the project's repository is `quay.io/fer_wissem/dra-gpu-portal`, or build your own), the Red Hat `oauth-proxy` image, and the allocation pod image (UBI micro). On a disconnected site, point all three at your mirror.
- Optional: user workload monitoring, to scrape the controller's metrics (see "Known limitations").

## The private overlay

Copy the example overlay to a location outside the repository and edit the copy. Keep real registry hosts, digests, pool names and the route host out of the public repository.

```sh
cp -r deploy/overlays/example ../my-overlay
```

Edit `kustomization.yaml` in the copy. The `resources` entry must point at the base (`../../base` in the example; change the relative path to wherever the copy lives, or use an absolute path). The `images` entries and the patches are yours to fill in. The values:

| Value | Where | Notes |
|---|---|---|
| Project image | `images`, name `example.invalid/dra-gpu-portal` | `newName` is your registry path, `digest` the digest of the built image. The controller and the portal use the same image. |
| oauth-proxy image | `images`, name `example.invalid/oauth-proxy` | Default `registry.redhat.io/openshift4/ose-oauth-proxy-rhel9`. Pin the digest with `oc image info <image>:<tag>`. |
| Allocation pod image | controller arg `--allocation-pod-image`, and variable 2 of policy `controller-restrictions-pods` | A UBI micro image by digest. Change both together, or the policy refuses the controller's pods. |
| Pools | controller arg `--pools` (index 3), portal arg `--pools` (index 10), ConfigMap key `pools`, and the pool lists of the policies `gpu-claim-write-protection`, `gpu-claim-template-write-protection`, `gpu-extended-resource-protection` and `controller-restrictions-claims` | DeviceClass names, comma-separated, in the same order everywhere. |
| Extended resource names | policy `gpu-extended-resource-protection`, variable 1 | The `spec.extendedResourceName` values of the pool classes, if they set one. |
| Product and card attributes | controller and portal args `--product-attribute`, `--card-attribute` | `deploy/base` sets `model` and `uuid` (the simulated driver). For the NVIDIA driver use `productName` and `parentUUID`; these are the binaries' defaults, so the arguments may be dropped. |
| Position attribute | controller arg `--position-attribute` | `deploy/base` sets `partition` (simulated driver). Keep `--position-preference=false` on real GPUs until verified. |
| Opt-in label key | controller and portal `--opt-in-label`, ConfigMap key `optInLabel`, variable 1 of `controller-restrictions-pods` and `controller-restrictions-claims` | Default `gaas/enabled`. |
| Maximum duration | controller and portal `--max-duration`, ConfigMap key `maxDuration` | Default 168h. |
| Controller identity | ConfigMap key `controllerServiceAccount`, variable 0 of every policy that has one | Changes only if you rename the namespace or ServiceAccount (`system:serviceaccount:dra-gpu-portal:dra-gpu-portal-controller`). |
| Portal identity | ConfigMap key `portalServiceAccount`, and variable 0 of policy `portal-quota-protection` | `system:serviceaccount:dra-gpu-portal:dra-gpu-portal-portal`. If the policy names another identity, the portal's quota-fence check fails and the Admin view's quota writes stay disabled (admin guide). |
| Portal namespace | portal arg `--namespace` | Default: the namespace the pod runs in (read from its ServiceAccount mount). The base does not set it; set it only if the mount is unavailable. |
| Route host | a patch adding `/spec/host` to the Route `dra-gpu-portal` | Optional. Without it OpenShift generates a host under the ingress domain. |
| Packing, serialisation, moves | controller args 10 to 16 | See the admin guide. |

The commented patches in the example overlay show each entry. Argument patches address the `args` list by index, so apply them against the `deploy/base/*/deployment.yaml` of the same version. The controller's arguments, the ConfigMap and the policy literals must agree: if they do not, the policies refuse the controller's allocation pods or claims, or the users' requests. The test suite checks the base for this; check your overlay by rendering it:

```sh
oc kustomize ../my-overlay | less
```

The example overlay holds placeholder digests (all zeros) and the placeholder registry `example.invalid`; preflight refuses both.

## Preflight

```sh
scripts/preflight.sh <overlay dir>
```

Read-only. It prints one `PASS`, `WARN` or `FAIL` line per check and exits non-zero if any check fails. It runs only `oc get`, `oc api-resources`, `oc auth can-i`, `oc whoami` and `oc kustomize`. The checks: `oc` present and logged in; OpenShift 4.21 or later; the DRA API served; a DRA driver present (a DeviceClass and a ResourceSlice; a warning only); the overlay builds; every image is a digest reference, not under `example.invalid` and not the all-zero placeholder; the installer's permissions; the namespace holds no conflicting install; user workload monitoring (a warning only). It does not test whether the cluster can pull the images.

## Install

```sh
scripts/install.sh [--print] <overlay dir> [route host]
```

Run it as a cluster administrator. It is idempotent: running it again repairs what is missing and never resets a secret. `--print` prints the plain `oc` commands of each step and changes nothing (the overlay is still rendered locally). The optional `route host` is used for the OAuth redirect instead of waiting for the Route's host.

The steps, which you can also run by hand:

1. `oc apply -k <overlay>`: the namespace `dra-gpu-portal` (restricted Pod Security), the CRD, RBAC, admission policies and bindings (among them `portal-quota-protection`, which fences the portal's quota writes), network policies, the controller, the portal and the proxy. Nothing else is created by hand: the Admin view needs no further object, flag or role.
2. Create the two Secrets in the namespace, if missing. Neither is in any repository:
   - `dra-gpu-portal-portal-session`, key `session_secret`: 24 random bytes, base64. It is the proxy's cookie key.
   - `dra-gpu-portal-portal-oauth-client`, key `client_secret`: 32 random bytes, base64 with `/+=` removed.
3. Patch the cluster-scoped `OAuthClient` named `dra-gpu-portal` with the same client secret and the redirect URI `https://<route host>/oauth/callback`. The client is restricted to the scopes `user:info` and `user:check-access`, and its tokens live 8 hours at most. The base ships it without secret and redirect URI so that re-applying never resets them.
4. Tell the portal its public URL: write `https://<route host>` into the ConfigMap `dra-gpu-portal-portal-config` (key `publicURL`) and restart the portal. The portal accepts a write only from this origin; without it every write is refused with a banner saying so. **Whenever the Route host changes, run the install again or repeat this step**: the portal keeps trusting the old host until then, and a freed host name could be claimed by another route.
5. Wait for the service CA to issue the two serving certificate Secrets (`dra-gpu-portal-proxy-tls`, `dra-gpu-portal-portal-tls`).
6. Wait for the Deployments `dra-gpu-portal-controller`, `dra-gpu-portal-portal` and `dra-gpu-portal-proxy` (180 seconds each). On failure it prints the pods and the last log lines, hiding lines that mention a secret or a token.
7. Print the portal URL and the next steps.

Secrets pass through pipes or a private file (mode 0600, removed on exit); they never appear on a command line or in output. Run `scripts/install.sh --print <overlay>` to see the exact commands.

## After install

Grant the administrator role (`gaas-admin`) to people or groups. None is bound by default:

```sh
oc adm policy add-cluster-role-to-user gaas-admin <user>
oc adm policy add-cluster-role-to-group gaas-admin <group>
```

`gaas-admin` gives write access to `GPUAssignment` objects in every namespace and the marker permission (verb `administer` on `gpuassignments/admin`) that the portal checks, on every request, to show the Admin pages (`/admin`, `/admin/quotas`, `/admin/fragmentation`, `/admin/pools`; anyone else gets "not found"). Holders need not be cluster administrators. The role grants no right on quotas or events: the portal writes those with its own ServiceAccount, on the strength of the marker, within the fence described in the admin guide.

Opt a namespace in. Only labelled namespaces are considered:

```sh
oc label namespace <namespace> gaas/enabled=true
```

Anyone who can create pods in an opted-in namespace can request a GPU for it: the shipped aggregated roles add `GPUAssignment` rights to `edit` and `admin`, and read rights to `view`.

Give the namespace a GPU quota for each pool it may use. Pool access is the quota: no quota for a pool means the namespace cannot use it (reason `NoPoolAccess`). The quota resource name is `<pool>.deviceclass.resource.k8s.io/devices`, and it counts devices of that pool whatever their size:

```yaml
apiVersion: v1
kind: ResourceQuota
metadata:
  name: gpu-gpu-a-example-com
  namespace: my-namespace
spec:
  hard:
    gpu-a.example.com.deviceclass.resource.k8s.io/devices: "2"
```

The quota must have no scopes. The object name is free. You can also manage quotas on the Admin page `/admin/quotas`: it creates, edits and deletes quotas named `gpu-<pool as a DNS label>` that carry the label `app.kubernetes.io/managed-by: dra-gpu-portal`, only in opted-in namespaces for creation, and shows any other quota read-only. The quota is charged when a claim is created, so a namespace whose quota is used up waits with reason `QuotaExceeded`.

Optionally set a per-namespace duration limit with an annotation (the Admin view shows it read-only; the portal does not write namespaces):

```sh
oc annotate namespace my-namespace gaas.dra-gpu-portal.io/max-duration=48h
```

## Verify

1. `oc -n dra-gpu-portal get pods` shows the controller, portal and proxy pods ready.
2. Open the portal URL (`oc -n dra-gpu-portal get route dra-gpu-portal -o jsonpath='{.spec.host}'`) and log in with an OpenShift account. The Inventory page lists the pools and cards.
3. After logging in, open `/api/v1/me` on the same host. It returns your user name, your groups and `admin` as true or false. As a `gaas-admin` holder, open `/admin/quotas`: it must not show the red "Quota writes are disabled" banner. If it does, the quota-fence check failed; the banner and the portal log (`oc -n dra-gpu-portal logs deployment/dra-gpu-portal-portal`) give the reason, usually a missing `portal-quota-protection` policy or a portal identity that does not match its first variable.
4. Create an assignment from the portal or with `oc` (see the user guide). `oc get gpuassignments.gaas.dra-gpu-portal.io -A` (short name `gpua`) shows the phase; `Reserved` means a device is allocated.
5. `oc -n dra-gpu-portal logs deployment/dra-gpu-portal-controller` shows one JSON line per placement decision.

## Upgrade

Build or obtain the new image, put its digest in your private overlay, then run `scripts/preflight.sh` and `scripts/install.sh` again with the same overlay. The Secrets and the OAuthClient settings are kept. If the arguments of the Deployments or the policy variables changed between versions, re-base your index-addressed patches onto the new base first. The CRD is applied with the rest; assignments are untouched.

Serving certificate pitfalls (from the install script): the service CA writes each certificate Secret from an annotation on its Service. If a Secret of that name already exists and belongs to another Service, the service CA records `service.beta.openshift.io/serving-cert-generation-error` on the Service and gives up after a few attempts. The script never deletes a certificate Secret. When a Secret is missing after 30 seconds it clears the error annotations so that the service CA tries again, and you can do the same by hand:

```sh
oc -n dra-gpu-portal annotate service <name> \
  service.beta.openshift.io/serving-cert-generation-error- \
  service.beta.openshift.io/serving-cert-generation-error-num-
```

The two Services are `dra-gpu-portal` (Secret `dra-gpu-portal-proxy-tls`) and `dra-gpu-portal-portal` (Secret `dra-gpu-portal-portal-tls`). The portal reloads its certificate file when it changes.

## Uninstall

```sh
scripts/uninstall.sh [--yes] [--force] <overlay dir>
```

It removes only the objects named in the rendered overlay. It stops while any `GPUAssignment` exists, because deleting the CRD would delete them before the controller releases their claims. List them with `oc get gpuassignments.gaas.dra-gpu-portal.io -A`, delete them and let the controller release them, or pass `--force` to continue anyway. Without `--yes` it asks you to type the namespace name.

The order matters for the controller's identity. The policy bindings and ClusterRoleBindings go first, then the namespace (with everything in it, the two Secrets included), then the remaining cluster-scoped objects (policies, OAuthClient, ClusterRoles, CRD). Nobody can then recreate the namespace and ServiceAccount and inherit the controller's rights and exemptions. Claims left behind are deleted by an administrator, since users cannot delete them while the policies exist.

## Known limitations

- Verified on the simulated driver only; see the README for what to re-check on real GPUs.
- The base sets `--position-attribute=partition` and `--position-preference=false`. The NVIDIA driver's placement attribute is unconfirmed.
- Nothing is deleted at expiry in this release; see the user guide.
- No `ServiceMonitor` is shipped. The namespace has a default-deny ingress policy, so the controller's metrics port (8080) is reachable only once you add a policy that admits your monitoring. The portal's metrics listener binds to loopback and cannot be scraped as shipped.
- The Admin view's quota writes stay disabled until the portal's fence check passes (at start, then every 10 minutes); it needs the policy `portal-quota-protection` and the portal's own namespace.
- The Admin view does not set per-namespace duration limits, create DeviceClasses or list disabled namespaces that still hold GPUs.
- The portal keeps no state outside its memory and runs one replica; its write rate limiter (10 writes per identity per minute) is per process.
- Sign-out ends the OpenShift OAuth server's login session only when the portal's Route is same-site with the OAuth server's route, as it is by default (both under the cluster's application domain): the browser posts to the OAuth server's logout endpoint from the portal's page, and accepts the cookie the answer clears only then. With a Route host under another domain, sign-out still ends the portal's and the proxy's sessions, but OpenShift may sign the user back in without a password for a few minutes (the OAuth server's `sessionMaxAgeSeconds`). The portal finds the logout endpoint from the API server's OAuth metadata, retrying every 5 minutes until it does; `--oauth-logout-url` sets it instead.
- The portal refuses a signed-out token until the token expires, from a list kept in memory: each replica holds its own, and a restart empties it.
- Renaming the namespace or ServiceAccounts means patching every policy variable and ConfigMap key that carries them.
- The OLM bundle is a design only; see [olm-packaging.md](olm-packaging.md).
