# Delivery through the Operator Lifecycle Manager

**Status: design only. Nothing in this document is implemented.** It proposes how the controller and the portal are delivered as an operator through the Operator Lifecycle Manager (OLM), as the decisions log records ("Install through OLM", 27 Nov 2026), and lists the questions the owner must settle first. Today the project installs from the Kustomize base with `scripts/install.sh`; that path stays for development and for sites that prefer plain manifests, and both paths come from the same base.

## Goals

- Install, upgrade and remove the application from OperatorHub or a `Subscription`, the standard way on OpenShift.
- Work on disconnected sites: the operator, its catalog and the application images are mirrored with `oc-mirror`.
- One source of truth: the bundle is generated from `deploy/base`; nothing is maintained twice.
- Keep the security model of architecture section 9, including its install and uninstall order.

## Components

| Component | What it is |
|---|---|
| Operator image | A small controller that reconciles one cluster-scoped custom resource, `DRAGPUPortal`, into the application's objects. It could be the existing image with a third entry point (`cmd/operator`). |
| Application image | The existing image with `cmd/controller` and `cmd/portal` (`quay.io/fer_wissem/dra-gpu-portal`). Referenced by digest. |
| Bundle | The operator's CSV, the CRDs, and the manifests the operator renders. |
| File-based catalog | A catalog image that lists the bundle versions and upgrade edges. |

An alternative without a separate operator is to let OLM apply the rendered manifests directly (a bundle that carries everything in its CSV and manifests, with configuration fixed at build time). It is simpler but cannot express the per-site values in the private overlay (pools, attributes, images), so this design uses an operator. See the open questions.

## Bundle layout

```
bundle/
  manifests/
    dra-gpu-portal.clusterserviceversion.yaml   # operator Deployment, its RBAC, related images
    gaas.dra-gpu-portal.io_gpuassignments.yaml  # CRD of the user-facing resource
    gaas.dra-gpu-portal.io_dragpuportals.yaml   # CRD of the operator's configuration
    clusterroles.yaml                           # gaas-admin and the aggregated roles
  metadata/
    annotations.yaml
  tests/scorecard/
```

- The CSV declares install mode `AllNamespaces` (the application is cluster-scoped in effect) and `relatedImages`: the operator, the application image, the oauth-proxy image and the allocation pod image. `oc-mirror` mirrors exactly what is listed there, so a missing entry breaks a disconnected install.
- Generated from `deploy/base` by a make target (for example `make bundle`), the way `make manifests` regenerates the CRD today. The generated tree is not hand-edited.
- Supported kinds in a bundle are limited. The classic OLM path accepts RBAC, ServiceAccounts, Services, ConfigMaps, NetworkPolicies and a few others as bundle manifests, but is not expected to accept `ValidatingAdmissionPolicy`, `ValidatingAdmissionPolicyBinding`, `OAuthClient` or `Route` as manifests. The operator therefore creates those, which is the main reason it exists. This must be confirmed against the OLM version in use.

## What the operator reconciles

For the single `DRAGPUPortal` object it creates and keeps in step, in the namespace it names (default `dra-gpu-portal`):

1. The namespace with the restricted Pod Security labels (or verifies it exists).
2. ServiceAccounts, the ClusterRole and ClusterRoleBinding of the controller and the portal, the Roles on the policy parameter ConfigMap, and the aggregated and `gaas-admin` ClusterRoles (as in `deploy/base/controller`, `deploy/base/portal`, `deploy/base/rbac`).
3. The Deployments `dra-gpu-portal-controller`, `dra-gpu-portal-portal` and `dra-gpu-portal-proxy`, with arguments rendered from the configuration, plus the Services and the service-CA annotations that issue the two serving certificates.
4. The Route, and the `OAuthClient` named `dra-gpu-portal` with its redirect URI and client secret (see "What stays outside OLM").
5. The NetworkPolicies (default-deny, router to proxy, proxy to portal).
6. The ConfigMap `dra-gpu-portal-policy-params` with `pools`, `optInLabel`, `maxDuration`, `controllerServiceAccount`, `portalServiceAccount`. It never writes `sizes.*` (the application controller does) and never writes `fullCardOnly.*`, `moveUnusedReservations` or `moveInterval` (administrators do); it creates the ConfigMap with server-side apply and a field manager that leaves those keys alone, as `oc apply` does today.
7. All ValidatingAdmissionPolicies and bindings, among them `portal-quota-protection`, with their literal variables (controller identity, portal identity, pools, opt-in label, allocation pod image, extended resource names) rendered from the same configuration, so the arguments, the ConfigMap and the policy literals cannot drift apart. This replaces the index-addressed overlay patches.

It also reports status on the `DRAGPUPortal` object: conditions for each part ready, the observed pools, and any DeviceClass of a pool driver that is not in the pool list (the controller's start-up warning, surfaced).

The portal's ClusterRole now includes cluster-wide `list` and `create` on events and `create`, `patch` and `delete` on ResourceQuotas (fenced by `portal-quota-protection`) and `patch` on namespaces (fenced by `portal-namespace-protection`), so the operator must hold these rights to grant them, and both fences must be rendered together with the portal's identity and opt-in label: the portal checks at run time that the policies deny it a foreign quota, a foreign namespace label and a system namespace, and keeps the Admin view's quota or namespace writes off until they do. The pools page of the Admin view hands an administrator overlay patches for a new pool; with the operator that becomes a change of `spec.pools` in the `DRAGPUPortal` object, and the page's patch text does not apply.

The operator needs broad rights because it creates the application's ClusterRoles (RBAC escalation prevention requires it to hold what it grants) and admission policies. Its own ClusterRole is therefore among the most sensitive objects of the design; it is reviewed with the same care as the controller's.

## Configuration: the `DRAGPUPortal` resource

A cluster-scoped custom resource, one instance named `default` (the operator refuses a second). The values of the private overlay map one to one:

```yaml
apiVersion: gaas.dra-gpu-portal.io/v1alpha1
kind: DRAGPUPortal
metadata:
  name: default
spec:
  namespace: dra-gpu-portal            # namespace of the application
  images:
    application: registry.example.com/dra-gpu-portal@sha256:...
    oauthProxy: registry.example.com/ose-oauth-proxy-rhel9@sha256:...
    allocationPod: registry.example.com/ubi9/ubi-micro@sha256:...
  route:
    host: gpu-portal.apps.example.com  # optional
  pools:                               # DeviceClass names, in order
    - gpu-a.example.com
    - gpu-b.example.com
  extendedResourceNames: []            # optional, for the extended-resource policy
  attributes:
    product: productName
    card: parentUUID
    position: ""                       # empty: no position preference
  optInLabel: gaas/enabled
  maxDuration: 168h
  defaultDuration: 24h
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
  resources: {}                        # optional requests and limits per component
  nodePlacement: {}                    # optional nodeSelector and tolerations
```

Rules: the spec is validated by the CRD and by the operator before anything is applied (pools are DNS subdomains, no duplicates, images are digests). A change of `pools`, `optInLabel` or the allocation pod image is applied to the arguments, the ConfigMap and the policies in one reconcile, in an order that never leaves a policy refusing the controller (policies loosened first, tightened last). `placement.moveUnusedReservations` and `moveInterval` set the controller's arguments; the ConfigMap keys of the same name stay the administrator's override.

A ConfigMap would be simpler to write by hand but has no schema, no status and no validation, which this many linked values need. The CRD is proposed; see the open questions.

## What stays outside OLM

- **The two Secrets** (`session_secret`, `client_secret`). No secret ships in any bundle or catalog. The administrator creates them once, with the commands of `scripts/install.sh --print`, in the application namespace, and the CR names them. The operator does not generate them, so it never holds a secret it did not need to.
- **The `OAuthClient` secret and redirect URI.** The `OAuthClient` is cluster-scoped and holds the client secret in clear text. The operator reads `secrets.oauthClient` and writes it into the `OAuthClient` together with the redirect URI `https://<route host>/oauth/callback`, never logging it. If this is judged too sensitive for the operator's rights, the alternative is that the administrator patches the `OAuthClient` as `install.sh` does today, and the operator only creates it without secret.
- **The grants to people:** `gaas-admin` bindings, the opt-in label on namespaces, the per-pool `ResourceQuota` objects.
- **The DRA driver and its DeviceClasses** (the NVIDIA GPU Operator or the simulated driver). The operator only verifies them.
- **Per-site parameters in the ConfigMap** that the application owns or administrators set (`sizes.*`, `fullCardOnly.*`, move keys).

## Catalog and mirroring

- The bundle is added to a file-based catalog (a directory of `olm.package`, `olm.channel` and `olm.bundle` documents rendered with `opm`), published as a catalog image next to the operator image. Channels: `stable`, and `fast` while the project is young. Each bundle names its predecessor (`replaces`) or a `skipRange`.
- A site installs by creating a `CatalogSource` that points at the catalog image and a `Subscription`, or by choosing the operator in OperatorHub. Everything is pinned by digest.
- Disconnected: an `ImageSetConfiguration` for `oc-mirror` lists the catalog and the operator package, and `oc-mirror` mirrors the catalog, the bundle and every `relatedImage`, and writes the `ImageDigestMirrorSet` and `CatalogSource` resources to apply. The application, oauth-proxy and allocation images must all be in `relatedImages`, because the operator renders Deployments that pull them.
- Which OLM to target (classic `Subscription` or `ClusterExtension`, both on OpenShift 5.0) decides the bundle format details; see the open questions.

## Upgrade and uninstall order

Upgrade: OLM replaces the operator Deployment, then the operator reconciles the application to the new version. The CRD of `GPUAssignment` is updated first; existing assignments are untouched. The operator rolls the controller and the portal one at a time, and applies a change to policy literals only after the Deployments carry the matching arguments.

Uninstall follows architecture section 9, so that nobody can recreate the namespace and ServiceAccount and inherit the controller's rights and exemptions:

1. Refuse to remove while any `GPUAssignment` exists (the operator sets a finalizer on `DRAGPUPortal` and reports the count), as `scripts/uninstall.sh` does.
2. Delete the policy bindings and the ClusterRoleBindings.
3. Delete the namespace and everything in it, Secrets included.
4. Delete the remaining cluster-scoped objects: the policies, the `OAuthClient`, the ClusterRoles and the CRD.

Removing the operator's own `Subscription` and CSV does not remove the application; deleting the `DRAGPUPortal` object does, through the finalizer and in this order. This keeps an accidental removal of the operator from stripping GPU protection from running assignments. OLM does not remove CRDs on operator removal unless asked, which matches step 4 and the safety rule that deleting the CRD would delete users' assignments.

## Open questions for the owner

1. **Operator or plain bundle?** An operator with a configuration resource (this design), or a bundle of fixed manifests configured at build time. The first costs an extra component to build, secure and test; the second cannot express per-site values.
2. **Classic OLM or `ClusterExtension`?** The newer path has narrower support for some bundle contents and install modes; the bundle format and the handling of cluster-scoped objects differ. Which one is the target for OpenShift 4.21 and 5.x?
3. **Who owns the admission policies?** If OLM cannot ship `ValidatingAdmissionPolicy` as bundle manifests, the operator creates them, and its ClusterRole needs the right to do so. Is that acceptable?
4. **Operator rights.** The operator must hold every right it grants (the controller's and the portal's ClusterRoles). Accept this, or generate the roles in the bundle as manifests and let OLM own them?
5. **The OAuthClient secret.** May the operator read the Secret and write the `OAuthClient`, or must the administrator patch it by hand as today?
6. **CRD or ConfigMap for configuration?** This design proposes `DRAGPUPortal`; confirm the group and name, and whether one cluster-wide instance is the right model.
7. **Where does the operator live?** In `openshift-operators`, or in a namespace of its own, separate from the application namespace?
8. **Catalog publishing.** Which registry and repository host the catalog and operator images, who signs them, and which channels exist.
9. **Support matrix.** Which OpenShift versions the first bundle declares (`olm.maxOpenShiftVersion`), given that the project is verified on the simulated driver only.
10. **Disconnected build.** Whether the operator and the catalog are built in the cluster or outside and pushed to the site's mirror, as for the application image.
