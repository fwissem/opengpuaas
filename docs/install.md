# Install guide

This guide takes a cluster administrator from an empty cluster to a working DRA GPU Portal: prerequisites, the private overlay, preflight checks, install, granting the portal administrator role, opting namespaces in, creating GPU quotas, verifying, upgrading and uninstalling. It is written for a reader who knows OpenShift but not this project. Only `oc` is needed on the install machine.

## Prerequisites

- OpenShift 4.21 or later, or 5.x. DRA is generally available from 4.21; older releases are not supported. `scripts/preflight.sh` checks the version and that `resource.k8s.io` serves `resourceslices` and `deviceclasses`.
- A DRA GPU driver that publishes `ResourceSlice` objects, with one `DeviceClass` per card model. Each such class is a pool. On a cluster without GPUs, the simulated driver in `hack/sim-driver` stands in; it is for development only and must not run next to the NVIDIA driver.
- Every DeviceClass that selects the driver's devices must be a pool or be disabled in the driver's installation. The NVIDIA driver ships broad default classes (such as `gpu.nvidia.com` and `mig.nvidia.com`). A class outside the pool list would let a user claim a GPU outside the rules. The controller warns at start about any such class.
- `oc`, logged in as a cluster administrator. The install creates cluster-scoped objects (CRD, ClusterRoles and bindings, admission policies and bindings, an OAuthClient) and a namespace.
- The container images, reachable from the cluster: the project image (built from this repository; the project's repository is `quay.io/fer_wissem/dra-gpu-portal`, or build your own), the Red Hat `oauth-proxy` image, and the allocation pod image (UBI micro). On a disconnected site, point all three at your mirror.
- The OpenShift platform monitoring stack (`openshift-monitoring`, present on every OpenShift cluster), which scrapes the metrics of the controller and the portal. User workload monitoring is not needed. See "Monitoring" below.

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
| Opt-in label key | controller and portal `--opt-in-label`, ConfigMap key `optInLabel`, variable 1 of `controller-restrictions-pods`, `controller-restrictions-claims` and `portal-namespace-protection` | Default `gaas/enabled`. If `portal-namespace-protection` names another key, the portal's namespace-fence check fails and the Admin view's namespace writes stay disabled. |
| Maximum duration | controller and portal `--max-duration`, ConfigMap key `maxDuration` | Default 168h. |
| Controller identity | ConfigMap key `controllerServiceAccount`, variable 0 of every policy that has one | Changes only if you rename the namespace or ServiceAccount (`system:serviceaccount:dra-gpu-portal:dra-gpu-portal-controller`). |
| Portal identity | ConfigMap key `portalServiceAccount`, and variable 0 of the policies `portal-quota-protection` and `portal-namespace-protection` | `system:serviceaccount:dra-gpu-portal:dra-gpu-portal-portal`. If a policy names another identity, the portal's fence check for it fails and the Admin view's quota or namespace writes stay disabled (admin guide). |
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
scripts/preflight.sh [--print] [--skip-pull-check] [--pull-timeout SECONDS] <overlay dir>
```

It prints one `PASS`, `WARN` or `FAIL` line per check and exits non-zero if any check fails. Apart from the image pull check it is read-only: it runs only `oc get`, `oc api-resources`, `oc auth can-i`, `oc whoami` and `oc kustomize`. The checks: `oc` present and logged in; OpenShift 4.21 or later; the DRA API served; a DRA driver present (a DeviceClass and a ResourceSlice; a warning only); the overlay builds; every image is a digest reference, not under `example.invalid` and not the all-zero placeholder; every image can be pulled by the cluster (see below); the installer's permissions; the namespace holds no conflicting install; a portal administrator (a ClusterRoleBinding to `gaas-admin` with a subject; a warning only, and always on a first install, since the role does not exist yet); the platform monitoring stack: the ServiceMonitor API served and the Prometheus `openshift-monitoring/k8s` present (a warning only); if the namespace exists, no RoleBinding in it grants the ClusterRole `admin` or `edit` to anyone (a warning only, see "Monitoring").

**The image pull check.** A pull from your own machine would not prove the cluster can pull, because the cluster may use a mirror (ImageContentSourcePolicy or ImageDigestMirrorSet), a pull secret or a proxy that your machine does not. So preflight creates one short-lived Pod per image, with `imagePullPolicy: Always`, a restricted security context, no service account token and a command that does not exist, then watches the container state: running, terminated or any waiting reason other than a pull error counts as pulled (it never runs the image), while `ErrImagePull` or `ImagePullBackOff` is a `FAIL` with the registry's message. A disconnected cluster pulling through its mirrors is exercised exactly as at run time. The Pods go in the overlay's namespace if it exists (using the pull secrets the overlay names), otherwise in a temporary namespace labelled `app.kubernetes.io/part-of=dra-gpu-portal` and `dra-gpu-portal/preflight=true`; Pods carry the second label too, and everything is deleted when the script exits. The person running it needs `create` and `delete` on `pods` in that namespace, or `create` and `delete` on `namespaces` when it does not exist yet (cluster administrators have both). Options: `--pull-timeout SECONDS` (default 120, per image), `--skip-pull-check` (a `WARN` line; use it when those rights are missing), and `--print`, which shows what the check would do and creates nothing.

## Install

```sh
scripts/install.sh [--print] [--admin-user NAME]... [--admin-group NAME]... <overlay dir> [route host]
```

Run it as a cluster administrator. It is idempotent: running it again repairs what is missing and never resets a secret. `--print` prints the plain `oc` commands of each step and changes nothing (the overlay is still rendered locally). The optional `route host` is used for the OAuth redirect instead of waiting for the Route's host.

**Give at least one portal administrator.** The overlay ships the `gaas-admin` role but binds it to nobody, so a fresh install has no administrator and nobody can use the Admin view. `--admin-user NAME` and `--admin-group NAME` (each repeatable) make those OpenShift users, or the members of those groups, portal administrators:

```sh
scripts/install.sh --admin-user jane --admin-group gpu-operators ../my-overlay
```

Without either flag the install still completes, and at the end, if no ClusterRoleBinding grants `gaas-admin` to anyone, it prints:

```text
WARNING  No portal administrator: nobody can use the Admin view.
WARNING  Run scripts/grant-admin.sh --user <name> (or --group <name>).
```

Names are checked before anything changes; see "Portal administrators" below for what is refused.

The steps, which you can also run by hand:

1. `oc apply -k <overlay>`: the namespace `dra-gpu-portal` (restricted Pod Security, label `openshift.io/cluster-monitoring=true`), the CRD, RBAC, admission policies and bindings (among them `portal-quota-protection` and `portal-namespace-protection`, which fence the portal's quota and namespace writes), network policies, the controller, the portal and the proxy, and the monitoring objects (see "Monitoring"). Then `oc label namespace <namespace> openshift.io/cluster-monitoring=true --overwrite` on whatever namespace the overlay names, idempotent, for a namespace that existed before. The namespace must be dedicated to the portal (see "Monitoring"). Nothing else is created by hand: the Admin view needs no further object or flag, only an administrator (step 2).
2. Run `scripts/grant-admin.sh` with the users and groups of `--admin-user` and `--admin-group`, if any: they become subjects of the ClusterRoleBinding `dra-gpu-portal-admins` to `gaas-admin` (see "Portal administrators"). Without them this step grants nothing.
3. Create the two Secrets in the namespace, if missing. Neither is in any repository:
   - `dra-gpu-portal-portal-session`, key `session_secret`: 24 random bytes, base64. It is the proxy's cookie key.
   - `dra-gpu-portal-portal-oauth-client`, key `client_secret`: 32 random bytes, base64 with `/+=` removed.
4. Patch the cluster-scoped `OAuthClient` named `dra-gpu-portal` with the same client secret and the redirect URI `https://<route host>/oauth/callback`. The client is restricted to the scopes `user:info` and `user:check-access`, and its tokens live 8 hours at most. The base ships it without secret and redirect URI so that re-applying never resets them.
5. Tell the portal its public URL: write `https://<route host>` into the ConfigMap `dra-gpu-portal-portal-config` (key `publicURL`) and restart the portal. The portal accepts a write only from this origin; without it every write is refused with a banner saying so. **Whenever the Route host changes, run the install again or repeat this step**: the portal keeps trusting the old host until then, and a freed host name could be claimed by another route.
6. Wait for the service CA to issue the four serving certificate Secrets (`dra-gpu-portal-proxy-tls`, `dra-gpu-portal-portal-tls`, and for the metrics endpoints `dra-gpu-portal-controller-metrics-tls`, `dra-gpu-portal-portal-metrics-tls`).
7. Wait for the Deployments `dra-gpu-portal-controller`, `dra-gpu-portal-portal` and `dra-gpu-portal-proxy` (180 seconds each). On failure it prints the pods and the last log lines, hiding lines that mention a secret or a token.
8. Print the portal URL, the next steps and the ClusterRoleBindings that grant `gaas-admin`, or the WARNING above when none has a subject.

Secrets pass through pipes or a private file (mode 0600, removed on exit); they never appear on a command line or in output. Run `scripts/install.sh --print <overlay>` to see the exact commands.

## Monitoring

The platform Prometheus (`prometheus-k8s` in `openshift-monitoring`) scrapes the controller and the portal. Everything it needs is in the overlay, including the Role that lets it find its targets in the namespace (it must not rely on cluster-wide reads that some clusters grant it and others do not), plus the namespace label; the install step applies both. The label puts a condition on who may write in the namespace (below). The objects:

- the namespace label `openshift.io/cluster-monitoring=true`: the platform Prometheus reads ServiceMonitors only in namespaces that carry it. The install step labels whatever namespace the overlay names (the `Namespace` object of the rendered overlay), whether it creates the namespace or it existed before;
- the ServiceMonitors `dra-gpu-portal-controller` and `dra-gpu-portal-portal` in the namespace, which scrape the Services `dra-gpu-portal-controller-metrics` (port 8443) and `dra-gpu-portal-portal-metrics` (port 8444) over HTTPS, verifying their service-serving certificates against the service CA, with Prometheus' own ServiceAccount token;
- the Role `prometheus-k8s` in the namespace (`get`, `list` and `watch` on `services`, `endpoints`, `pods` and `endpointslices.discovery.k8s.io`, nothing else) and the RoleBinding of the same name to `openshift-monitoring/prometheus-k8s`: the platform Prometheus needs these reads to find the targets of the ServiceMonitors. This is Red Hat's documented pattern for a namespace labelled `openshift.io/cluster-monitoring=true`; some clusters already grant `prometheus-k8s` these reads cluster-wide, others do not;
- the ClusterRole `dra-gpu-portal-metrics-reader` (`get` on the non-resource URL `/metrics`, nothing else) and the ClusterRoleBinding of the same name to `openshift-monitoring/prometheus-k8s`: each endpoint checks every scrape's token with a TokenReview and a SubjectAccessReview for that right;
- the NetworkPolicies `dra-gpu-portal-controller-metrics` and `dra-gpu-portal-portal-metrics`, which admit the metrics ports only from the `prometheus-k8s` pods of `openshift-monitoring` (labels `app.kubernetes.io/name=prometheus` and `app.kubernetes.io/instance=k8s`).

The objects specific to the platform stack are in `deploy/base/monitoring`.

**The namespace must be dedicated to DRA GPU Portal, and only cluster administrators may hold `admin` or `edit` in it.** With the label, the platform Prometheus loads every ServiceMonitor, PodMonitor and PrometheusRule in the namespace, not only the shipped ones. Anyone who can create those there (the standard `admin` and `edit` roles may) can point a ServiceMonitor at a target they control and make the platform Prometheus send its own ServiceAccount token to it, a token with broad read rights across the cluster. Do not install into a namespace shared with other workloads, and do not grant `admin` or `edit` in it to project users; the preflight warns about RoleBindings that grant either. Note also that `oc port-forward` (the `pods/portforward` right, which `admin` and `edit` hold) reaches a pod without passing the NetworkPolicies, so for such a user the token check is the only barrier in front of the metrics ports.

If the namespace is renamed, patch the `serverName` of both ServiceMonitors (`<service>.<namespace>.svc`; the example overlay shows how). To scrape with user workload monitoring or another Prometheus instead, remove `openshift.io/cluster-monitoring` from the namespace and replace `deploy/base/monitoring` in your overlay: a ServiceMonitor that authenticates with a token from a Secret (user workload monitoring refuses `bearerTokenFile`), a ClusterRoleBinding of `dra-gpu-portal-metrics-reader` to that scraper's identity, and NetworkPolicies that admit its pods. The endpoints themselves do not change.

Check the scrape within a few minutes of the install, in the console (Observe, Targets, filter on the namespace) or with the query `up{namespace="dra-gpu-portal"}`; both targets must be `1`.

## Portal administrators

Portal administrators are the holders of the ClusterRole `gaas-admin`. The install binds it only to the users and groups given with `--admin-user` and `--admin-group`. Add or remove administrators at any time, as a cluster administrator, with:

```sh
scripts/grant-admin.sh [--print] [--remove] [--user NAME]... [--group NAME]...
```

```sh
scripts/grant-admin.sh --user jane --group gpu-operators   # add
scripts/grant-admin.sh --remove --user jane                # remove
scripts/grant-admin.sh --print --user jane                 # show the commands, change nothing
```

The script keeps all administrators in one ClusterRoleBinding, `dra-gpu-portal-admins`, labelled `app.kubernetes.io/part-of: dra-gpu-portal`. It adds the given subjects and keeps those already there; adding a subject twice or removing one that is absent changes nothing. It uses `oc adm policy add-cluster-role-to-user` (or `-to-group`, `remove-cluster-role-from-user`, `remove-cluster-role-from-group`) with `--rolebinding-name=dra-gpu-portal-admins`, which reads the binding and writes it back conditioned on its version, so a concurrent change makes the script fail instead of losing a subject; when the last subject is removed, `oc` deletes the binding (a binding left without subjects would grant nothing either). It refuses a binding of that name to another role. It prints what it did, the subjects left, and any other ClusterRoleBinding to `gaas-admin` (made by hand, for example with `oc adm policy add-cluster-role-to-user gaas-admin <user>`, which creates one named `gaas-admin`); it never changes those, so removing a user here does not withdraw a grant made elsewhere. It takes `oc` from `$OC` or `PATH` and exits non-zero on any failure.

It refuses any user or group name starting with `system:`, and names `system:authenticated`, `system:authenticated:oauth` and `system:serviceaccounts` explicitly in its message: those would grant the role to service accounts or to every logged-in user, not to people. It also refuses names holding spaces, control characters, `/` or `%`, or starting with `-`.

To see who is an administrator: `oc get clusterrolebindings -o wide | grep gaas-admin`. A user given the role sees `admin` true in `/api/v1/me` (see "Verify").

`gaas-admin` gives write access to `GPUAssignment` objects in every namespace and the marker permission (verb `administer` on `gpuassignments/admin`) that the portal checks, on every request, to show the Admin pages (`/admin`, `/admin/quotas`, `/admin/fragmentation`, `/admin/pools`; anyone else gets "not found"). Holders need not be cluster administrators. The role grants no right on quotas or events: the portal writes those with its own ServiceAccount, on the strength of the marker, within the fence described in the admin guide.

## After install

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

Optionally set a per-namespace duration limit with an annotation (a portal administrator can also set it, and enable the namespace, on the Admin view's namespaces and quotas page):

```sh
oc annotate namespace my-namespace gaas.dra-gpu-portal.io/max-duration=48h
```

## Verify

1. `oc -n dra-gpu-portal get pods` shows the controller, portal and proxy pods ready.
2. Open the portal URL (`oc -n dra-gpu-portal get route dra-gpu-portal -o jsonpath='{.spec.host}'`) and log in with an OpenShift account. The Inventory page lists the pools and cards.
3. After logging in, open `/api/v1/me` on the same host. It returns your user name, your groups and `admin` as true or false; log in as a user given with `--admin-user` (or a member of an `--admin-group`) and it must say `admin` true. As a `gaas-admin` holder, open `/admin/quotas`: it must show neither the red "Quota writes are disabled" banner nor "Namespace writes are disabled". If it does, a fence check failed; the banner and the portal log (`oc -n dra-gpu-portal logs deployment/dra-gpu-portal-portal`) give the reason, usually a missing `portal-quota-protection` or `portal-namespace-protection` policy, a portal identity that does not match its first variable, or an opt-in label that does not match the second variable of `portal-namespace-protection`.
4. Create an assignment from the portal or with `oc` (see the user guide). `oc get gpuassignments.gaas.dra-gpu-portal.io -A` (short name `gpua`) shows the phase; `Reserved` means a device is allocated.
5. `oc -n dra-gpu-portal logs deployment/dra-gpu-portal-controller` shows one JSON line per placement decision.
6. In the console, Observe, Targets shows the two targets of the namespace up (or query `up{namespace="dra-gpu-portal"}`).

## Upgrade

Build or obtain the new image, put its digest in your private overlay, then run `scripts/preflight.sh` and `scripts/install.sh` again with the same overlay. The Secrets and the OAuthClient settings are kept. If the arguments of the Deployments or the policy variables changed between versions, re-base your index-addressed patches onto the new base first. The CRD is applied with the rest; assignments are untouched.

Serving certificate pitfalls (from the install script): the service CA writes each certificate Secret from an annotation on its Service. If a Secret of that name already exists and belongs to another Service, the service CA records `service.beta.openshift.io/serving-cert-generation-error` on the Service and gives up after a few attempts. The script never deletes a certificate Secret. When a Secret is missing after 30 seconds it clears the error annotations so that the service CA tries again, and you can do the same by hand:

```sh
oc -n dra-gpu-portal annotate service <name> \
  service.beta.openshift.io/serving-cert-generation-error- \
  service.beta.openshift.io/serving-cert-generation-error-num-
```

The four Services are `dra-gpu-portal` (Secret `dra-gpu-portal-proxy-tls`), `dra-gpu-portal-portal` (Secret `dra-gpu-portal-portal-tls`), `dra-gpu-portal-controller-metrics` (Secret `dra-gpu-portal-controller-metrics-tls`) and `dra-gpu-portal-portal-metrics` (Secret `dra-gpu-portal-portal-metrics-tls`). The controller and the portal reload their certificate files when they change.

## Uninstall

```sh
scripts/uninstall.sh [--yes] [--force] <overlay dir>
```

It removes only the objects named in the rendered overlay, and the ClusterRoleBinding `dra-gpu-portal-admins` that the install and `scripts/grant-admin.sh` manage (it is not in the overlay). It lists any other ClusterRoleBinding to `gaas-admin` and leaves it: a later install would recreate the role and so grant it again to their subjects, so delete those by hand if that is not wanted. It stops while any `GPUAssignment` exists, because deleting the CRD would delete them before the controller releases their claims. List them with `oc get gpuassignments.gaas.dra-gpu-portal.io -A`, delete them and let the controller release them, or pass `--force` to continue anyway. Without `--yes` it asks you to type the namespace name.

The order matters for the controller's identity. The policy bindings and ClusterRoleBindings (`dra-gpu-portal-admins` included) go first, then the namespace (with everything in it, the two Secrets included), then the remaining cluster-scoped objects (policies, OAuthClient, ClusterRoles, CRD). Nobody can then recreate the namespace and ServiceAccount and inherit the controller's rights and exemptions. Claims left behind are deleted by an administrator, since users cannot delete them while the policies exist.

## Known limitations

- Verified on the simulated driver only; see the README for what to re-check on real GPUs.
- The base sets `--position-attribute=partition` and `--position-preference=false`. The NVIDIA driver's placement attribute is unconfirmed.
- An expired assignment is deleted at its deletion date, the expiry plus `--expiry-grace` (72h unless set), and the pods still using its claim are stopped then; see the user guide and the admin guide, "Deletion after expiry".
- The metrics are scraped by the platform monitoring stack only as shipped; another stack needs the overlay changes described in "Monitoring".
- The Admin view's quota writes stay disabled until the portal's quota fence check passes (at start, then every 10 minutes), and its namespace writes until the namespace fence check passes; they need the policies `portal-quota-protection` and `portal-namespace-protection` and the portal's own namespace.
- The Admin view does not create DeviceClasses or list disabled namespaces that still hold GPUs.
- The portal keeps no state outside its memory and runs one replica; its write rate limiter (10 writes per identity per minute) is per process.
- The portal refuses a signed-out token until the token expires, from a list kept in memory: each replica holds its own, and a restart empties it.
- Renaming the namespace or ServiceAccounts means patching every policy variable and ConfigMap key that carries them.
- The OLM bundle is a design only; see [olm-packaging.md](olm-packaging.md).
