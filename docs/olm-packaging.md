# Delivery through the Operator Lifecycle Manager

**Status: implemented, not yet installed through OLM on a cluster.** The operator (`cmd/operator`, `internal/operator`), its configuration resource `DRAGPUPortal`, the generated bundle (`bundle/`, `make bundle`) and a hand-written file-based catalog (`catalog/`) are in the repository. They are verified by unit tests, by an envtest suite in which the operator runs with exactly the rights of its ClusterServiceVersion, and by server-side dry runs on the development cluster (the two CRDs, the operator's ClusterRole, and server-side apply of the rendered policies, Route and OAuthClient). No bundle or catalog image has been built and nothing has been installed through a `Subscription` yet; `test/e2e/olm_test.go` (run with `E2E_OLM=1`) does that on a fresh cluster. The owner's decisions on the former open questions are recorded at the end and in the decisions log of [architecture.md](architecture.md) (29 Nov 2026).

The Kustomize install with `scripts/install.sh` stays, for development and for sites that prefer plain manifests. Both paths come from the same `deploy/base`.

## Goals

- Install, upgrade and remove the application from OperatorHub or a `Subscription`, the standard way on OpenShift.
- Work on disconnected sites: the operator, its catalog and the application images are mirrored with `oc-mirror`.
- One source of truth: the operator renders `deploy/base` itself, and the bundle is generated; nothing is maintained twice.
- Keep the security model of architecture section 9, including its install and uninstall order.

## Components

| Component | What it is |
|---|---|
| Operator | `cmd/operator`, the third entry point of the application image (`/usr/local/bin/operator`). It reconciles the one cluster-scoped `DRAGPUPortal`, named `cluster`, into the application's objects. |
| Application image | The existing image with `cmd/controller`, `cmd/portal` and now `cmd/operator` (`quay.io/fer_wissem/dra-gpu-portal`), referenced by digest. |
| Bundle | `bundle/`: the ClusterServiceVersion with the operator Deployment, its rights and `relatedImages`; the CRDs of `DRAGPUPortal` and `GPUAssignment`; `metadata/annotations.yaml`; `bundle.Dockerfile`. Image `quay.io/fer_wissem/dra-gpu-portal-bundle`. |
| File-based catalog | `catalog/dra-gpu-portal/catalog.yaml` and `catalog/Containerfile`. Image `quay.io/fer_wissem/dra-gpu-portal-catalog`. |

## Bundle layout

```
bundle/
  bundle.Dockerfile
  manifests/
    dra-gpu-portal.clusterserviceversion.yaml   # operator Deployment, its ClusterRole, related images
    gaas.dra-gpu-portal.io_dragpuportals.yaml   # CRD of the operator's configuration
    gaas.dra-gpu-portal.io_gpuassignments.yaml  # CRD of the user-facing resource
  metadata/
    annotations.yaml
```

- `make bundle` writes the tree from `hack/bundlegen/release.yaml` (version, channels, previous CSV, image digests) and from the CRDs that `make manifests` generates into `deploy/base/crd`. The tree is checked in and not edited by hand; `TestBundleIsCurrent` fails when it differs from what the generator writes. `make bundle-final` refuses the placeholder digests and is what `make bundle-image` runs.
- The CSV declares install mode `AllNamespaces` only, `minKubeVersion` 1.34.0 (OpenShift 4.21), the bundle annotation `com.redhat.openshift.versions: v4.21` (4.21 and later) and no `olm.maxOpenShiftVersion`, so it never blocks a cluster upgrade to 5.x. Its `relatedImages` are the operator, the application, the oauth-proxy and the allocation pod images, the same values the operator Deployment receives as `RELATED_IMAGE_*` and uses as defaults; `TestClusterServiceVersion` checks that they agree. `oc-mirror` mirrors exactly what is listed there.
- The design's `clusterroles.yaml` is not in the bundle: the operator renders `gaas-admin` and the aggregated roles with the rest of the base, so they have one owner. Two owners (OLM and the operator) would fight over them.
- No scorecard configuration (`tests/scorecard/`): `operator-sdk` is not part of the toolchain. It can be added when it is.
- `ValidatingAdmissionPolicy`, `ValidatingAdmissionPolicyBinding`, `Route` and `OAuthClient` are not bundle manifests; the operator creates them (decision 3).

## How the operator renders the application

`internal/operator/manifests/base.yaml` is `deploy/base` rendered by kustomize (`make operator-manifests`, which runs `kubectl kustomize deploy/base`; `oc kustomize` gives the same bytes). It is embedded in the binary with `go:embed`. A checked-in render was chosen over rendering at run time because no kustomize library is vendored (the build is offline and adds no module), and over rendering only at image build time because the tests must see the same bytes as the binary. `TestEmbeddedBaseIsCurrent` runs `kubectl kustomize deploy/base` (or `oc`) and fails when the embedded copy is stale; it is skipped where neither tool is on `PATH`.

From that render the operator sets the values of the `DRAGPUPortal`, by name and never by list index: the namespace of every namespaced object, the subjects of the bindings, the controller and portal arguments, the images, the parameter ConfigMap's five keys, the literal variables of every policy (`controllerServiceAccount`, `portalServiceAccount`, `optInLabel`, `pools`, `allocationPodImage`, `extendedResourceNames`), the namespace match of `policy-params-protection`, the `paramRef` of the `gpuassignment-policy` binding, the ServiceMonitors' `serverName`, the proxy's upstream and Secrets, the Route host and the OAuthClient redirect URI. It removes the namespace kustomize writes on the cluster-scoped policies and OAuthClient. A kind of the base it does not know, an argument or key it expects and does not find, fails the render, so a change of the base needs a decision in the operator. `TestRenderBaseSettingsReproducesBase` checks that the defaults reproduce the base object for object; `TestRenderAppliesSettings` changes every value and checks that the arguments, the ConfigMap and the policy literals agree and that nothing names the base namespace any more. The `GPUAssignment` CRD is skipped: OLM installs and upgrades it from the bundle.

## What the operator reconciles

For the `DRAGPUPortal` named `cluster`, after validating its spec (pools are DNS subdomains without duplicates, at most 32; images are pinned by digest and not the all-zero placeholder; the namespace is not a system namespace nor the operator's own; durations, label key, attribute names, Secret names and route host well formed), in this order:

1. The namespace, with the restricted Pod Security labels and `openshift.io/cluster-monitoring=true` (it may exist already: the administrator creates it for the Secrets).
2. ServiceAccounts, Roles, ClusterRoles (the controller's, the portal's, `gaas-admin`, the aggregated edit and view roles, the metrics reader) and their bindings.
3. All twelve ValidatingAdmissionPolicies and bindings, before any Deployment, so the controller never runs unfenced.
4. The ConfigMap `dra-gpu-portal-policy-params`.
5. Services (with the service-CA annotations), NetworkPolicies, ServiceMonitors.
6. The Route; the operator waits for its host (the spec's, or the one the router assigns).
7. The ConfigMap `dra-gpu-portal-portal-config` with `publicURL` `https://<host>`, as `install.sh` writes it. The portal Deployment's pod template carries the URL as an annotation, so a change of host rolls the portal, which reads the URL at start.
8. The `OAuthClient` `dra-gpu-portal` with its redirect URI and the client secret copied from the Secret the spec names (decision 5).
9. The Deployments `dra-gpu-portal-controller`, `dra-gpu-portal-portal` and `dra-gpu-portal-proxy`.

Everything is written with server-side apply, field manager `dra-gpu-portal-operator`, forcing ownership of the fields it sets. On the parameter ConfigMap it applies only `pools`, `optInLabel`, `maxDuration`, `controllerServiceAccount` and `portalServiceAccount`; the controller's `sizes.*` keys and the administrators' `fullCardOnly.*`, `moveUnusedReservations` and `moveInterval` keys are never in what it applies, so they stay with their managers (`TestConfigMapsCarryOnlyOperatorKeys`, and the envtest suite on a real API server). The ConfigMap is guarded by `policy-params-protection`, which the operator passes because it may update the policies.

**Changes of pools, opt-in label or allocation pod image** follow "policies loosened first, tightened last". The operator records in `status.policySettings` what the policies carry. While the Deployments move to new settings the policies and the parameter ConfigMap carry the transitional settings: every pool of the old and the new list (the controller may use both, and users' claims of both stay protected), with the opt-in label and allocation image they carried. Once the controller, portal and proxy Deployments are rolled out (observed generation, updated, available), the policies and the ConfigMap take the new settings. A pool change therefore never leaves a policy refusing the controller. A single literal cannot hold two values, so for a change of the opt-in label or the allocation pod image there is a window of one rollout in which the controller's writes with the new value are refused and retried (the assignments report it), and in which the portal's namespace-fence check may fail and disable the Admin view's namespace writes until its next check (ten minutes).

The operator watches only the `DRAGPUPortal`. It reads the objects it manages straight from the API server, never through a cache (a cache would need `list` and `watch` on every kind, Secrets included), and repairs drift on a resync every ten minutes, or sooner while it waits (Route host, rollout, Secret).

**Status.** One condition per part (`NamespaceReady`, `RBACReady`, `PoliciesReady`, `ConfigurationReady`, `NetworkReady`, `MonitoringReady`, `RouteReady`, `OAuthClientReady`, `DeploymentsReady`), plus `SpecValid`, `PoolsAvailable` (a pool without a DeviceClass; informational), `Ready` and, during removal, `Deleting`. Also `status.namespace`, `routeHost`, `policySettings`, `observedPools`, `missingPools`, `remainingAssignments`. The client secret never appears in the status, a condition or a log line; an apply error of the OAuthClient reports only its reason.

The design also proposed surfacing every DeviceClass of a pool driver that is not in the pool list (the controller's start-up warning). That needs the class selectors to be compared with the drivers and is not implemented; the controller's warning stays the place to look.

The pools page of the Admin view hands an administrator overlay patches for a new pool; with the operator that becomes a change of `spec.pools` in the `DRAGPUPortal`, and the page's patch text does not apply.

## Configuration: the `DRAGPUPortal` resource

Cluster-scoped, one instance named `cluster`: the CRD refuses any other name (`self.metadata.name == 'cluster'`). `spec.namespace` cannot change after creation (CRD rule `self == oldSelf`, and the operator refuses a namespace other than the one it installed into).

```yaml
apiVersion: gaas.dra-gpu-portal.io/v1alpha1
kind: DRAGPUPortal
metadata:
  name: cluster
spec:
  namespace: dra-gpu-portal            # default; immutable
  images:                              # optional: the operator's relatedImages otherwise
    application: registry.example.com/dra-gpu-portal@sha256:...
    oauthProxy: registry.example.com/ose-oauth-proxy-rhel9@sha256:...
    allocationPod: registry.example.com/ubi9/ubi-micro@sha256:...
  route:
    host: gpu-portal.apps.example.com  # optional
  pools:                               # DeviceClass names, in order (required)
    - gpu-a.example.com
    - gpu-b.example.com
  extendedResourceNames: []            # optional, for gpu-extended-resource-protection
  attributes:
    product: model                     # default (simulated driver); productName on NVIDIA
    card: uuid                         # default; parentUUID on NVIDIA
    position: partition                # default when unset; "" for no position attribute
  optInLabel: gaas/enabled
  maxDuration: 168h
  defaultDuration: 24h
  expiryGrace: 72h                     # optional; the controller's default when unset
  placement:
    packing: least-remaining           # or none
    serializePerPool: true
    serializeTimeout: 5m
    positionPreference: false
    moveUnusedReservations: false
    moveInterval: 5m
  secrets:
    session: dra-gpu-portal-portal-session
    oauthClient: dra-gpu-portal-portal-oauth-client
  resources: {}                        # optional requests and limits: controller, portal, proxy
  nodePlacement: {}                    # optional nodeSelector and tolerations
```

`placement.moveUnusedReservations` and `moveInterval` set the controller's arguments; the ConfigMap keys of the same name stay the administrator's override.

## The operator's rights

Kubernetes lets a subject create or update a ClusterRole or Role only if it holds every right in it, and bind one only if it holds its rights, unless it has the `escalate` or `bind` verb (RBAC escalation prevention). The operator has neither verb: it holds the union of what the application's roles grant (decision 4). Its ClusterRole is `operator.OperatorRules`, written into the CSV as it is (`TestClusterServiceVersion`), and in envtest the operator runs with exactly these rules, so the API server's own escalation check proves them sufficient. `TestOperatorHoldsEveryGrantedRight` walks every rendered ClusterRole and Role and checks each right is covered; `TestOperatorRulesAreNarrow` pins what must not appear.

What it holds, in short:

- Its configuration: `list`, `watch` on `dragpuportals`; `get`, `update`, `patch` on `cluster` and its status; `update` on its finalizers.
- **Held because it grants them:** the verb `*` on `gpuassignments` (because `gaas-admin` grants `*`; the only wildcard), `get`, `list`, `watch`, `patch` on their status, `update` on their finalizers, the custom verb `administer` on `gpuassignments/admin`; `get`, `list`, `watch`, `create`, `delete` on ResourceClaims and pods in every namespace, `patch` on claim status and binding; reads of DeviceClasses, ResourceSlices, Services, Endpoints, EndpointSlices and namespaces; `patch` on namespaces; `create`, `patch`, `delete` on ResourceQuotas; events; TokenReviews and SubjectAccessReviews; `get` on `oauthaccesstokens`; leases; `get` on `/metrics`.
- **To create the application:** `create` on each kind it writes (RBAC cannot narrow `create` by name), and `get`, `patch` (and `delete` for the cluster-scoped ones) only on the fixed names of the base; `update` on every ValidatingAdmissionPolicy, because `policy-params-protection` admits a write of the parameters only from whoever may update every policy and that check names no policy; `get` on every ConfigMap, because the API server lets only a subject that may get every object of a policy's `paramKind` write `gpuassignment-policy` (found by the envtest run); `get` on the one Secret `dra-gpu-portal-portal-oauth-client`; `delete` on the one namespace `dra-gpu-portal`; `create` and `update` on `routes/custom-host` (setting a Route host).
- Never: `escalate`, `bind`, `impersonate`, `deletecollection`, any right on CRDs, `list` or `watch` on Secrets, the session Secret.

With install mode `AllNamespaces` every right is cluster-wide. A site that sets another `spec.namespace` or another `secrets.oauthClient` must grant the operator, by hand, `delete` on that namespace and `get` on that Secret; until then the operator reports the forbidden step in its conditions.

The operator's ClusterRole is therefore among the most sensitive objects of the design: whoever controls the operator's ServiceAccount can create pods in any namespace (with any ServiceAccount there), rewrite or delete the admission policies, write the OAuthClient and read every ConfigMap. The operator's namespace must be as closed as the application's: only cluster administrators may hold rights in it.

## What stays outside OLM

- **The two Secrets** (`session_secret`, `client_secret`). No secret ships in any bundle or catalog. The administrator creates them once in the application namespace, with the commands of `scripts/install.sh --print` or of [install.md](install.md), "Install through OLM", before creating the `DRAGPUPortal`. The operator does not generate them, and it can read only the OAuth client Secret, by name.
- **The grants to people:** `gaas-admin` bindings (`scripts/grant-admin.sh`), the opt-in label on namespaces, the per-pool `ResourceQuota` objects. On removal the operator deletes the binding `dra-gpu-portal-admins` if it binds `gaas-admin`, as `uninstall.sh` does.
- **The DRA driver and its DeviceClasses.** The operator only reports pools without a DeviceClass.
- **Per-site parameters in the ConfigMap** that the application owns or administrators set (`sizes.*`, `fullCardOnly.*`, move keys).

## Catalog and mirroring

- `catalog/dra-gpu-portal/catalog.yaml` holds the `olm.package` (default channel `stable`), the channels `stable` and `fast`, and an `olm.bundle` stub written by hand in the FBC schema. `opm` is not part of the toolchain here: before building the catalog image, on a machine with `opm`, replace the stub with `opm render <bundle image by digest>` and run `opm validate catalog`. `TestCatalogNamesTheBundle` checks the package, the channels and the bundle name against the release file. Each later bundle names its predecessor (`replaces` in `release.yaml`) or a `skipRange`.
- A site installs by creating a `CatalogSource` for the catalog image and a `Subscription`, or from OperatorHub. Everything is pinned by digest.
- Disconnected: an `ImageSetConfiguration` for `oc-mirror` lists the catalog and the package; `oc-mirror` mirrors the catalog, the bundle and every `relatedImage`, and writes the `ImageDigestMirrorSet` and `CatalogSource` to apply ([install.md](install.md)).
- Images are built outside the cluster, on the release machine, and pushed (`make image push`, `make bundle-image`, `make catalog-image`), as for the application image.

## Upgrade and uninstall order

Upgrade: OLM updates the CRDs from the new bundle and replaces the operator Deployment; the operator then applies the new embedded base. Existing assignments are untouched. The policies carry their settings until the Deployments are rolled out (above).

Uninstall follows architecture section 9, so that nobody can recreate the namespace and ServiceAccount and inherit the controller's rights and exemptions. Deleting the `DRAGPUPortal` starts it, through the finalizer `gaas.dra-gpu-portal.io/uninstall`:

1. Refuse while any `GPUAssignment` exists: the condition `Deleting` (reason `AssignmentsExist`) and `status.remainingAssignments` give the count, as `scripts/uninstall.sh` does. Once removal has started it is not interrupted by a new assignment, so the cluster is never left half-protected.
2. Delete the policy bindings and the ClusterRoleBindings (and `dra-gpu-portal-admins` when it binds `gaas-admin`).
3. Delete the namespace and everything in it, Secrets included, and wait until it is gone.
4. Delete the policies, the `OAuthClient` and the ClusterRoles; then remove the finalizer.

The CRDs stay: OLM owns them and does not remove them on operator removal unless asked, which matches the safety rule that deleting the `GPUAssignment` CRD would delete users' assignments. The rendered objects carry no owner reference to the `DRAGPUPortal`, so even a forced removal of its finalizer leaves the application and its protections in place. Removing the operator's own `Subscription` and CSV does not remove the application either.

## Decisions (29 Nov 2026)

1. **Operator or plain bundle: an operator** with the cluster-scoped `DRAGPUPortal` (group `gaas.dra-gpu-portal.io`, v1alpha1), one instance named `cluster`, enforced by CRD validation. Reason: a bundle of fixed manifests cannot carry the per-site values of the private overlay, and a resource gives a schema, defaults, validation and a status that a ConfigMap does not.
2. **Classic OLM** (CSV, `Subscription`), install mode `AllNamespaces`; `ClusterExtension` later. Reason: the classic path is the one OperatorHub and `oc-mirror` serve on 4.21 and 5.x alike and accepts the cluster-scoped rights the operator needs; the bundle format stays `registry+v1`, which the newer path also reads.
3. **The operator creates the admission policies and bindings, the Route and the OAuthClient.** Reason: they are not bundle manifest kinds, and rendering them with the arguments keeps the literals and the arguments from drifting apart.
4. **The operator holds the rights it grants,** listed exactly in the CSV, no wildcard but the verb `*` on `gpuassignments`, which it must hold because `gaas-admin` grants it. Reason: `escalate` and `bind` would let it grant any right, which is worse than holding a known list.
5. **The operator copies the OAuth client secret** from the Secret the `DRAGPUPortal` names into the OAuthClient, never logging it. Reason: it removes the hand-made patch of the install, and the operator reads one Secret by name, without list or watch.
6. **The operator runs in its own namespace `dra-gpu-portal-operator`** (with its OperatorGroup), separate from the application namespace. Reason: the application namespace is deleted on removal and is labelled for the platform monitoring; the operator's is neither.
7. **Images default to the project repository by digest** (`quay.io/fer_wissem/dra-gpu-portal`); the catalog image is `quay.io/fer_wissem/dra-gpu-portal-catalog`, the bundle image `quay.io/fer_wissem/dra-gpu-portal-bundle`. Reason: one public repository, pinned digests for mirroring.
8. **Support: OpenShift 4.21 to 5.x,** no `olm.maxOpenShiftVersion`; images built outside the cluster and pushed. Reason: a maximum version would block cluster upgrades; DRA and the policies are stable APIs on every version in that range.

Still open: who signs the images, and the oauth-proxy digest of the first release (the release file carries a placeholder; `make bundle-final` refuses it).
