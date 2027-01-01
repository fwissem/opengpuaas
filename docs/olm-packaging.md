# Delivery through the Operator Lifecycle Manager

**Status: experimental. Implemented and tested with unit tests, envtest and dry runs, but never installed through OLM on a cluster. No bundle or catalog image has been built or pushed for release 0.1.0; the operator binary is part of the application image.** Use the Kustomize install ([install.md](install.md)) until a release says otherwise. The operator (`cmd/operator`, `internal/operator`), its configuration resource `OpenGPUaaS`, the generated bundle (`bundle/`, `make bundle`) and a hand-written file-based catalog (`catalog/`) are in the repository. They are verified by unit tests, by an envtest suite in which the operator runs with the rights of its ClusterServiceVersion and the local adoption grant, and by server-side dry runs on the development cluster (the two CRDs, the operator's ClusterRole, and server-side apply of the rendered policies, Route and OAuthClient). Nothing has been installed through a `Subscription` yet; `test/e2e/olm_test.go` (run with `E2E_OLM=1`) does that on a fresh cluster. The owner's decisions on the former open questions are recorded at the end and in the decisions log of [architecture.md](architecture.md) (29 Nov 2026).

The Kustomize install with `scripts/install.sh` stays, for development and for sites that prefer plain manifests. Both paths come from the same `deploy/base`.

## Goals

- Install, upgrade and remove the application from OperatorHub or a `Subscription`, the standard way on OpenShift.
- Work on disconnected sites: the operator, its catalog and the application images are mirrored with `oc-mirror`.
- One source of truth: the operator renders `deploy/base` itself, and the bundle is generated; nothing is maintained twice.
- Keep the security model of architecture section 9, including its install and uninstall order.

## Components

| Component | What it is |
|---|---|
| Operator | `cmd/operator`, the third entry point of the application image (`/usr/local/bin/operator`). It reconciles the one cluster-scoped `OpenGPUaaS`, named `cluster`, into the application's objects. |
| Application image | The existing image with `cmd/controller`, `cmd/portal` and now `cmd/operator` (`quay.io/fer_wissem/opengpuaas`), referenced by digest. |
| Bundle | `bundle/`: the ClusterServiceVersion with the operator Deployment, its rights and `relatedImages`; the CRDs of `OpenGPUaaS` and `GPUReservation`; `metadata/annotations.yaml`; `bundle.Dockerfile`. Image `quay.io/fer_wissem/opengpuaas-bundle`. |
| File-based catalog | `catalog/opengpuaas/catalog.yaml` and `catalog/Containerfile`. Image `quay.io/fer_wissem/opengpuaas-catalog`. |

## Bundle layout

```
bundle/
  bundle.Dockerfile
  manifests/
    opengpuaas.clusterserviceversion.yaml   # operator Deployment, its ClusterRole, related images
    opengpuaas.io_opengpuaas.yaml   # CRD of the operator's configuration
    opengpuaas.io_gpureservations.yaml  # CRD of the user-facing resource
  metadata/
    annotations.yaml
```

- `make bundle` writes the tree from `hack/bundlegen/release.yaml` (version, channels, previous CSV, image digests) and from the CRDs that `make manifests` generates into `deploy/base/crd`. The tree is checked in and not edited by hand; `TestBundleIsCurrent` fails when it differs from what the generator writes. `make bundle-final` refuses the placeholder digests and is what `make bundle-image` runs.
- The CSV declares install mode `AllNamespaces` only, `minKubeVersion` 1.34.0 (OpenShift 4.21), the bundle annotation `com.redhat.openshift.versions: v4.21` (4.21 and later) and no `olm.maxOpenShiftVersion`, so it never blocks a cluster upgrade to 5.x. Its `relatedImages` are the operator, the application, and the oauth-proxy images (the allocation pod runs the application image), the same values the operator Deployment receives as `RELATED_IMAGE_*` and uses as defaults; `TestClusterServiceVersion` checks that they agree. `oc-mirror` mirrors exactly what is listed there.
- The design's `clusterroles.yaml` is not in the bundle: the operator renders `opengpuaas-admin` and the aggregated roles with the rest of the base, so they have one owner. Two owners (OLM and the operator) would fight over them.
- No scorecard configuration (`tests/scorecard/`): `operator-sdk` is not part of the toolchain. It can be added when it is.
- `ValidatingAdmissionPolicy`, `ValidatingAdmissionPolicyBinding`, `Route` and `OAuthClient` are not bundle manifests; the operator creates them (decision 3).

## How the operator renders the application

`internal/operator/manifests/base.yaml` is `deploy/base` rendered by kustomize (`make operator-manifests`, which runs `kubectl kustomize deploy/base`; `oc kustomize` gives the same bytes). It is embedded in the binary with `go:embed`. A checked-in render was chosen over rendering at run time because no kustomize library is vendored (the build is offline and adds no module), and over rendering only at image build time because the tests must see the same bytes as the binary. `TestEmbeddedBaseIsCurrent` runs `kubectl kustomize deploy/base` (or `oc`) and fails when the embedded copy is stale; it is skipped where neither tool is on `PATH`.

From that render the operator sets the values of the `OpenGPUaaS`, by name and never by list index: the namespace of every namespaced object, the subjects of the bindings, the controller and portal arguments, the images, the parameter ConfigMap's six keys, the literal variables of every policy (`controllerServiceAccount`, `portalServiceAccount`, `teamLabel`, `pools`, `allocationPodImage`, `extendedResourceNames`, `allocationPodTolerationKeys`), the namespace match of `policy-params-protection`, the `paramRef` of the `gpureservation-policy` binding, the ServiceMonitors' `serverName`, the proxy's upstream and Secrets, the Route host and the OAuthClient redirect URI. It removes the namespace kustomize writes on the cluster-scoped policies and OAuthClient. A kind of the base it does not know, an argument or key it expects and does not find, fails the render, so a change of the base needs a decision in the operator. `TestRenderBaseSettingsReproducesBase` checks that the defaults reproduce the base object for object; `TestRenderAppliesSettings` changes every value and checks that the arguments, the ConfigMap and the policy literals agree and that nothing names the base namespace any more. The `GPUReservation` CRD is skipped: OLM installs and upgrades it from the bundle.

## What the operator reconciles

Before anything else, at start and on every reconcile, the operator makes sure the `OpenGPUaaS` is guarded by its write protection (below, "Who may write the `OpenGPUaaS`"); while it is not, the operator reconciles nothing and reports `WriteProtectionReady` false.

For the `OpenGPUaaS` named `cluster`, after validating its spec (pools are DNS subdomains without duplicates, at most 32; images are pinned by digest and not the all-zero placeholder; the namespace is not a system namespace nor the operator's own; durations, label key, attribute names and Secret names well formed; the route host, when set, under the cluster ingress domain read from `ingresses.config.openshift.io/cluster`, since it becomes the OAuth redirect URI), and two checks that write nothing:

- **Preflight.** SelfSubjectAccessReviews ask whether the operator may delete the namespace and get the OAuth client Secret the spec names, which uninstall and the OAuthClient need. Missing rights give `PermissionsReady` false, reason `Forbidden`, naming them.
- **The pools' DeviceClasses.** The operator lists the DeviceClasses and applies the rule the controller warns with (`internal/pools`, see `docs/architecture.md`, section 5). A pool class without a `device.driver == "<driver>"` selector stops the install (`PoolsAvailable` false, reason `PoolDriverUnknown`). So does a class outside the pools that no selector pins to another driver and that `spec.acknowledgedDeviceClasses` does not list (reason `UnprotectedDeviceClasses`, naming the classes); a class pinned to a pool driver cannot be acknowledged, and the message names both the acknowledged classes and the ignored acknowledgements. A pool without a DeviceClass leaves its drivers unknown: while any other DeviceClass that is not acknowledged exists, the install is held too (reason `DeviceClassMissingUnprotected`, the check being incomplete); without one the missing pool is only reported (reason `DeviceClassMissing`, `status.missingPools`). `Ready` is then false; on a first install nothing is applied, on an installed system the namespace, the policies and the parameter ConfigMap (with the settings the live policies carry), the roles and the public URL ConfigMap are (drift repair), never the Deployments or the OAuthClient. It is checked again on every reconcile (every 30 seconds while it holds). An unreadable DeviceClass list is returned as an error (`PoolsAvailable` false, reason `ListFailed`) after the same drift repair, and changes `Ready` only on a first install.
- **Removing a pool.** Only the pools of the spec count. A removed pool whose DeviceClass still exists is judged as a class outside the pools before anything is loosened: on a driver that serves every pool (the NVIDIA driver) the class is pinned to a pool driver, so the change is held (`PoolsAvailable` false, the message says to delete or disable that DeviceClass first, or to list it as a pool), and it cannot be acknowledged. While it is held the policies, the parameters and the Deployments keep the old pools (`PoliciesReady` reason `Held`). Delete or disable the class, then the change goes on. A class of another driver does not hold the removal unless a new pool of the change has no DeviceClass yet.
- **The namespace.** One that does not exist is created by the operator. One that exists must carry `opengpuaas.io/application-namespace=true` (set by a cluster administrator; the operator sets it on the namespace it creates) and hold no RoleBinding but the administrator-created adoption binding described below, those the operator renders (same role and subjects) and OpenShift's defaults (`system:deployers`, `system:image-builders`, `system:image-pullers`, unchanged). Nor may it hold a ServiceAccount with one of the application's names that lacks the operator's label, or, until its install marker matches the current resource UID, any ServiceAccount with such a name, Pod or workload controller. The namespace write carries the checked UID and resourceVersion. This protects against namespace replacement but cannot detect a concurrent child creation. Legacy token Secrets are not looked for, which would need `list` on every Secret; the install guide requires that none exist. Anything else gives `NamespaceReady` false (`NamespaceNotAccepted`, `UnexpectedRoleBindings`, `UnexpectedServiceAccounts`) and `status.unexpectedRoleBindings` or `status.unexpectedServiceAccountUse`. Without this, the forced server-side apply would take over a namespace, overwrite its labels and Roles, and create the controller's ServiceAccount where the namespace's administrators can mint its tokens.

it applies, in this order:

1. The namespace, with the restricted Pod Security labels and `openshift.io/cluster-monitoring=true`, and the three ServiceAccounts.
2. All the ValidatingAdmissionPolicies (those of `deploy/base/policies`; the operator adds its own) and their bindings, before any role, binding or Deployment, so that no identity of the application holds a right unfenced. The bindings, and everything after them, wait until the API server has type-checked the current generation of every policy (`status.typeChecking`): a warning sets `PoliciesTypeChecked` false with reason `ExpressionError`, the policy and its first warning, and the operator checks again on every reconcile (`TypeCheckPending` while the result has not arrived).
3. Roles, ClusterRoles (the controller's, the portal's, `opengpuaas-admin`, the aggregated edit and view roles, the metrics reader) and their bindings.
4. The ConfigMap `opengpuaas-policy-params`.
5. Services (with the service-CA annotations), NetworkPolicies, ServiceMonitors.
6. The Route; the operator waits for its host (the spec's, or the one the router assigns), then until a router has admitted the Route for that host: an entry of `status.ingress` for `spec.host` with `Admitted=True`, and none with `Admitted=False`. Until then `RouteAdmitted` is false with the router's reason (`HostAlreadyClaimed` when another Route claimed the host first; the oldest claim wins and receives the traffic), nothing below is applied, and a redirect URI the OAuthClient already holds is removed (`OAuthClientReady` false, `RedirectWithdrawn`).
7. The ConfigMap `opengpuaas-portal-config` with `publicURL` `https://<host>`, as `install.sh` writes it. The portal Deployment's pod template carries the URL as an annotation, so a change of host rolls the portal, which reads the URL at start.
8. The `OAuthClient` `opengpuaas` with its redirect URI and the client secret copied from the Secret the spec names (decision 5).
9. The Deployments `opengpuaas-controller`, `opengpuaas-portal` and `opengpuaas-proxy`. The proxy asks for the scope of the ClusterRole `opengpuaas-pool-editor` only under the conditions of decision 123 (`askPoolScope`).

Every object it renders carries `app.kubernetes.io/managed-by=opengpuaas-operator`. The envtest suite makes the policy apply fail and checks that no Role, ClusterRole or binding of the controller or the portal exists.

Everything is written with server-side apply, field manager `opengpuaas-operator`, forcing ownership of the fields it sets. On the parameter ConfigMap it applies only `pools`, `teamLabel`, `organisationLabel`, `newPoolsDefault`, `maxDuration`, `controllerServiceAccount` and `portalServiceAccount`; any other key, such as the controller's `sizes.*` keys, is never in what it applies, so it stays with its manager (`TestConfigMapsCarryOnlyOperatorKeys`, and the envtest suite on a real API server). The ConfigMap is guarded by `policy-params-protection`, which admits whoever may update `gpureservation-policy`, the policy that reads it: the check names that policy, so the operator holds `update` on it by name only.

**Changes of pools, application image (which the allocation pod runs) or allocation pod toleration keys** follow "policies loosened first, tightened last". The operator reads what the policies carry from the live policies' literal variables (every pool of every policy; the team label and allocation image of the first that carries a valid one), never from its status, which records them (`status.policySettings`) for people to read and for an uninstall that has to put a policy back. The managed pools go the same way, in the same lists (`docs/architecture.md`, section 5). While the Deployments move to new settings the policies and the parameter ConfigMap carry the transitional settings: every pool of the old and the new list (the controller may use both, and users' claims of both stay protected), every allocation pod toleration key of both lists, with the allocation image they carried and the new team label (no Deployment carries the team label, so it changes at once). Once the controller, portal and proxy Deployments are rolled out (observed generation, updated, available), the policies and the ConfigMap take the new settings: a change takes at least two reconciles, the first that loosens and rolls out, and the one after the rollout that tightens. A pool change therefore never leaves a policy refusing the controller. A single literal cannot hold two values, so for a change of the application image there is a window of one rollout in which the controller's writes with the new value are refused and retried (the assignments report it), and in which the portal's namespace-fence check may fail and disable the Admin view's namespace writes until its next check (ten minutes).

The operator watches only the `OpenGPUaaS`. It reads the objects it manages straight from the API server, never through a cache (a cache would need `list` and `watch` on every kind, Secrets included), and repairs drift on a resync every ten minutes, or sooner while it waits (Route host, rollout, Secret). That holds while the spec is refused too: a spec that fails validation (`InvalidSpec`) or names another namespace than `status.namespace` (`NamespaceChanged`) is not applied, and every resync applies the last valid spec, recorded in `status.appliedSpec`, with `Ready` false and the reason. Before any spec has been valid nothing is applied.

**Status.** One condition per part (`NamespaceReady`, `PoliciesReady`, `RBACReady`, `ConfigurationReady`, `NetworkReady`, `MonitoringReady`, `RouteReady`, `OAuthClientReady`, `DeploymentsReady`), plus `WriteProtectionReady`, `SpecUntrusted`, `SpecValid`, `PermissionsReady`, `PoliciesTypeChecked`, `RouteAdmitted`, `PoolLoginReady` (whether the login asks for the right to change pools), `PoolRoleUnbound` (whether nobody is bound to the role of that right; `Ready` depends on neither), `PoolClaimsReserved` (whether the last look found no claim without a reservation for the pools made by hand, by the marks of each claim, which is no proof; it names those with no confirmed one, is also false while the operator cannot tell, and `Ready` does not depend on it), `PoolsAvailable` (`DeviceClassMissing` for a pool without a DeviceClass, informational; or `UnprotectedDeviceClasses`, `PoolDriverUnknown` and `DeviceClassMissingUnprotected`, which stop the apply), `Ready` and, during removal, `Deleting`. Also `status.namespace`, `routeHost`, `policySettings`, `observedPools`, `missingPools`, `remainingAssignments`, `appliedSpec`, `unexpectedRoleBindings`, `unexpectedServiceAccountUse`, `untrustedGeneration`. Only cluster administrators and the operator may write the status (write protection); even so the operator does not take uninstall progress or the transitional settings from it. The client secret never appears in the status, a condition or a log line; an apply error of the OAuthClient reports only its reason.

The pools page of the Admin view hands an administrator overlay patches for a new pool; with the operator that becomes a change of `spec.pools` in the `OpenGPUaaS`, and the page's patch text does not apply.

## Configuration: the `OpenGPUaaS` resource

Cluster-scoped, one instance named `cluster`: the CRD refuses any other name (`self.metadata.name == 'cluster'`). `spec.namespace` cannot change after creation (CRD rule `self == oldSelf`, and the operator refuses a namespace other than the one it installed into).

### Who may write the `OpenGPUaaS`

Writing it is equivalent to cluster administration: it chooses the images run with the controller's cluster-wide rights, the allocation pod image the policies admit, tolerations and node selector, and the route host that becomes the OAuth redirect URI; deleting it removes the fences. Classic OLM generates, for every CRD a CSV owns, the ClusterRoles `<plural>.<group>-<version>-admin` (verb `*`), `-edit` (create, update, patch, delete) and `-view` (get, list, watch), labelled `rbac.authorization.k8s.io/aggregate-to-admin`, `-edit` and `-view`, so the cluster's `admin`, `edit` and `view` roles take them in (seen on the development cluster, OpenShift 5.0, for the roles OLM generates for `packagemanifests`). For the cluster-scoped `OpenGPUaaS` that lets every holder of a cluster-wide `admin` or `edit` binding write it; RBAC cannot subtract a right. So the operator applies, with server-side apply at start and before any reconcile, then checks on every reconcile:

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: opengpuaas-write-protection
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: ["opengpuaas.io"]
        apiVersions: ["*"]
        operations: ["CREATE", "UPDATE", "DELETE"]
        resources: ["opengpuaas", "opengpuaas/*"]
  variables:
    - name: operatorServiceAccount
      expression: '"system:serviceaccount:<operator namespace>:opengpuaas-operator"'
    - name: operatorServiceAccountUID
      expression: '"<UID of that ServiceAccount, read at start>"'
    - name: isOperator
      expression: >-
        request.userInfo.username == variables.operatorServiceAccount &&
        request.userInfo.uid == variables.operatorServiceAccountUID
    - name: isClusterAdmin
      expression: authorizer.group("rbac.authorization.k8s.io").resource("clusterroles").check("escalate").allowed()
    - name: subResource
      expression: 'has(request.subResource) ? request.subResource : ""'
  validations:
    - expression: >-
        variables.isClusterAdmin || (variables.isOperator && (variables.subResource == "status" ||
        (variables.subResource == "" && request.operation == "UPDATE" && object.spec == oldObject.spec)))
      reason: Forbidden
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: opengpuaas-write-protection
spec:
  policyName: opengpuaas-write-protection
  validationActions: ["Deny"]
```

A cluster administrator is recognised as whoever may `escalate` ClusterRoles, a right that already grants every other. The operator's ServiceAccount may write the status and update the main resource with the spec unchanged (its finalizer), never the spec, never create or delete. The operator is recognised by user name and UID: the API server sets `request.userInfo.uid` to the ServiceAccount's UID for each of its tokens, so a ServiceAccount created again under the same name (the operator namespace deleted and created by someone else) is not admitted. A holder of a cluster-wide `edit` or `admin` binding is already equivalent to a cluster administrator: both roles grant `impersonate` on ServiceAccounts and the creation of pods that run as any ServiceAccount, the operator's included, in every namespace. The write protection is defence in depth against everyone else, not a boundary against them; grant `edit` and `admin` cluster-wide only to people you would make cluster administrators. The live policy and binding must hold every field the operator sets, and nothing that could narrow them may be added: no match conditions, `paramKind` or `paramRef`, no `excludeResourceRules`, no `matchLabels` or `matchExpressions` in either selector of the policy, no `resourceNames` in its resource rules; the binding's `validationActions` must be exactly `[Deny]` and its `matchResources` hold nothing but the defaults the API server fills in; when they are missing or differ the operator applies them again, and while they still differ (a field another manager owns, which server-side apply leaves) it reconciles nothing. The operator holds `get` and `patch` on these two names and never deletes them: they stay when the application or the operator is removed, and a cluster administrator deletes them after the CRDs. **A spec written without the protection.** When the operator creates or repairs the policy, the `OpenGPUaaS` that exists may have been written by anyone OLM's roles let write it. The operator records its `metadata.generation` as untrusted, on the policy (annotations `opengpuaas.io/untrusted-generation`, `repaired-at`, `settled`), not in the status, which whoever wrote the spec could have rewritten too; for 30 seconds after the repair (the API server enforces a new policy a moment after it is written) it adds every generation it reads from the API server, then settles the record. While `metadata.generation` is not greater it installs, changes and removes nothing (`SpecUntrusted` true, `status.untrustedGeneration`), until a cluster administrator reviews and changes the spec (`spec.reviewed` exists for this; an annotation does not increase the generation). `TestWriteProtectionPolicy` and `TestCheckWriteProtection` cover the rendering and the comparison, `TestProtectSettles` the record; the envtest suite checks that a cluster-wide holder of OLM's generated admin role can neither update, delete nor rewrite the status, that the operator can write the status and its finalizer but not the spec, that a match condition added by another manager stops the operator, that a spec an editor wrote while the policy was deleted is applied only after a cluster administrator's change, and that the operator's name with another UID is refused.

**`GPUReservation` and OLM's generated roles.** The bundle must own this CRD as well: OLM creates and upgrades only the CRDs a CSV owns, operator-registry refuses a CRD in the bundle that the CSV does not list, and a `required` API makes OLM resolve another operator that provides it, which does not exist. So OLM generates and aggregates `gpureservations.opengpuaas.io-v1alpha1-admin|edit|view` too. Against the project's narrower aggregated roles (`opengpuaas-gpureservations-edit` grants get, list, watch, create, update, patch and delete to `edit` and `admin`; `-view` grants get, list and watch to `view`) this adds nothing to `edit` or `view`, and adds to `admin`, wherever it is bound, the verb `deletecollection` and any custom verb on the main resource. `deletecollection` deletes each object through the same admission as a delete (`gpureservation-policy` runs per object, and the controller's release finalizer still holds every assignment until its claim is released); no shipped check asks for a custom verb on `gpureservations`. Nothing is added on `gpureservations/status`, `gpureservations/finalizers` or the admin marker `gpureservations/admin`, because an RBAC rule on a resource does not cover its subresources; `opengpuaas-admin` is unchanged.

```yaml
apiVersion: opengpuaas.io/v1alpha1
kind: OpenGPUaaS
metadata:
  name: cluster
spec:
  namespace: opengpuaas            # default; immutable
  images:                              # optional: the operator's relatedImages otherwise
    application: registry.example.com/opengpuaas@sha256:...
    oauthProxy: registry.example.com/ose-oauth-proxy-rhel9@sha256:...
  route:
    host: gpu-portal.apps.example.com  # optional
  pools:                               # DeviceClass names, in order (required)
    - gpu-a.example.com
    - gpu-b.example.com
  extendedResourceNames: []            # optional, for gpu-extended-resource-protection
  # devicePluginResourceNames: []      # optional; absent: nvidia.com/gpu, nvidia.com/gpu.shared and
  #                                    # nvidia.com/mig-*, refused in namespaces with a team (decision 55); [] turns it off
  attributes:
    product: model                     # default (simulated driver); productName on NVIDIA
    card: uuid                         # default; parentUUID on NVIDIA
    position: partition                # default when unset; "" for no position attribute
    driverVersion: driverVersion       # default (NVIDIA's name); shown per pool
    cudaVersion: cudaDriverVersion     # default (NVIDIA's name); shown per pool
  teamLabel: opengpuaas.io/team
  maxDuration: 168h
  defaultDuration: 24h
  expiryGrace: 72h                     # optional; the controller's default when unset
  placement:
    packing: least-remaining           # or none
    serializePerPool: true
    serializeTimeout: 5m
    positionPreference: false
  secrets:
    session: opengpuaas-portal-session
    oauthClient: opengpuaas-portal-oauth-client
  resources: {}                        # optional requests and limits: controller, portal, proxy
  acknowledgedDeviceClasses: []        # optional DeviceClasses outside the pools known to be harmless
  nodePlacement: {}                    # optional nodeSelector and tolerations
  allocationPod:
    tolerationKeys: []                 # optional taint keys of the GPU nodes, e.g. nvidia.com/gpu
```

`acknowledgedDeviceClasses` (at most 32 names) lists DeviceClasses outside the pools that the DeviceClass check skips; list only classes pinned to no driver that cannot select a pool driver's devices (a class pinned to a pool driver is refused anyway). `allocationPod.tolerationKeys` (at most 16 taint keys, none under `node.kubernetes.io/` or `node-role.kubernetes.io/`) sets the controller's `--allocation-pod-tolerations` and the literal `allocationPodTolerationKeys` of `controller-restrictions-pods` together; on tainted GPU nodes no claim is allocated without it. A change follows "policies loosened first, tightened last": while the Deployments roll out, the policy admits the keys of the old and the new list (`status.policySettings.allocationPodTolerationKeys`), and the `PoliciesReady` condition (reason `Transitional`) names them.

## The operator's rights

Kubernetes lets a subject create or update a ClusterRole or Role only if it holds every right in it, and bind one only if it holds its rights, unless it has the `escalate` or `bind` verb (RBAC escalation prevention). The operator has neither verb: it holds the union of what the application's roles grant (decision 4). Its ClusterRole is `operator.OperatorRules`, written into the CSV as it is (`TestClusterServiceVersion`), and in envtest the operator runs with exactly these rules, so the API server's own escalation check proves them sufficient. `TestOperatorHoldsEveryGrantedRight` walks every rendered ClusterRole and Role and checks each right is covered; `TestOperatorRulesAreNarrow` pins what must not appear.

What it holds, in short:

`internal/operator/rbac.go` writes them in two lists: `GrantedRules`, the rights a rendered role grants (`TestGrantedRulesAreGranted` proves each one is granted by some rendered role), and `OwnRules`, the operator's own needs, each with a comment saying why.

- Its configuration: `list`, `watch` on `opengpuaas`; `get` and `update` on `cluster` (direct reads, its finalizer); `update` on `cluster/status`. No `patch`, nothing on `opengpuaas/finalizers` (it sets no owner reference).
- **Held because it grants them:** the verb `*` on `gpureservations` (because `opengpuaas-admin` grants `*`; the only wildcard), `get`, `list`, `watch`, `patch` on their status, `update` on their finalizers, the custom verb `administer` on `gpureservations/admin`; `get`, `list`, `watch`, `create`, `delete` on ResourceClaims and pods in every namespace, `patch` on claim status and binding; reads of DeviceClasses, ResourceSlices, Services, Endpoints, EndpointSlices and namespaces; `patch` on namespaces; `create` on ResourceQuotas and `get`, `list`, `watch`, `update`, `delete` on the controller's reservation quota `opengpuaas-reservations` only (decision 70); events; TokenReviews and SubjectAccessReviews; `get` on `oauthaccesstokens`; leases; `get` on `/metrics`.
- **To create the application:** `create` on each kind it writes (RBAC cannot narrow `create` by name), and `patch` only on the fixed names of the base, with `get` where it reads the object (Deployments, Route, the cluster-scoped kinds uninstall checks for its label) and `delete` for the cluster-scoped ones; `update` on the one policy `gpureservation-policy`, because `policy-params-protection` admits a write of the parameters from whoever may update that policy; `get` on every ConfigMap, because the API server lets only a subject that may get every object of a policy's `paramKind` write `gpureservation-policy` (found by the envtest run): the operator reads every ConfigMap of the cluster; `get` on the one Secret `opengpuaas-portal-oauth-client`; `delete` on the one namespace `opengpuaas`; `create` and `update` on `routes/custom-host` (setting a Route host).
- **For its own checks:** `list` on RoleBindings (the namespace check; RBAC cannot narrow it to a namespace in a ClusterRole), `get` on the application's five ServiceAccounts by name (the namespace check), `create` on SelfSubjectAccessReviews (the preflight), `get` on `ingresses.config.openshift.io` `cluster` (the route host), `get` and `patch` on the policies and bindings `opengpuaas-write-protection` and `gpupoolclass-write-protection`, `patch` on `operator-restrictions-secrets`.
- **To judge the managed pools (decision 115):** `get`, `list` and `watch` on `gpupoolclasses` (the roles of the controller and the portal grant them too), `patch` on `gpupoolclasses/status` and on `gpupoolclasses` (RBAC cannot narrow them by name; the policy `gpupoolclass-write-protection` admits only the operator's part of the status and, on the pool itself, only its finalizer `opengpuaas.io/pool`, alone in the write, decision 119). No `create`, `update` or `delete` on the kind.
- **For the DeviceClasses of the managed pools (decision 121):** `create` and `delete` on `deviceclasses` in the whole cluster (RBAC cannot narrow them by name, as the administrators choose the names), never `update` or `patch`; `get` and `patch` on the policy and binding `managed-deviceclass-protection`, which admits from the operator only the DeviceClass of a pool it manages, exactly as the pool says. The operator applies that policy with the first managed pool; it uses the two rights for nothing else.
- **For the login (decision 123):** `get` on the ClusterRole `opengpuaas-pool-editor`, which the bundle brings and OLM creates, as the operator could create it only by holding its rights; `list` on every ClusterRoleBinding (RBAC cannot narrow it), to see, before the login first asks and then at each pass, that nobody is bound to that role; `get` and `patch` on the policy and binding `pool-editor-binding-guard`. It changes no binding of a cluster role that is not its own.
- **In its own namespace** (`permissions` of the CSV, a Role): `get` on its own ServiceAccount `opengpuaas-operator`, whose UID the write protection admits.
- `TestOwnRulesGolden` pins the own rights as a written-out list: adding or widening one fails the test until the list is changed on purpose.
- Never: `escalate`, `bind`, `impersonate`, `deletecollection`, any right on CRDs, `list` or `watch` on Secrets, the session Secret.

With install mode `AllNamespaces` the CSV cluster permissions apply cluster-wide, and a name in a rule applies in every namespace: the operator may get any Secret named `opengpuaas-portal-oauth-client`, in any namespace, and patch any Deployment named `opengpuaas-controller`. A site that sets another `spec.namespace` or another `secrets.oauthClient` must grant the operator, by hand, `delete` on that namespace and `get` on that Secret; until then the preflight reports the missing right in `PermissionsReady` and nothing is installed.

The operator's ClusterRole is therefore among the most sensitive objects of the design: whoever controls the operator's ServiceAccount can create pods in any namespace (with any ServiceAccount there), rewrite or delete the admission policies, write the OAuthClient and read every ConfigMap. The operator's namespace must be as closed as the application's: only cluster administrators may hold rights in it.

## What stays outside OLM

- **Namespace adoption.** Follow [installation step 3](install.md#3-the-namespace-and-the-two-secrets-first) before creating the application. The administrator grants only the operator ServiceAccount `list` on Deployments, ReplicaSets, StatefulSets, DaemonSets, Jobs and CronJobs through the local Role and RoleBinding `opengpuaas-operator-adoption`. The CSV grants none of these lists. The operator still checks Pods, ReplicationControllers and DeploymentConfigs (where served). Missing local access gives `AdoptionAccessRequired` and a 30-second retry. The grant remains until namespace removal. Confirm revocation before releasing the operator identity.

- **The two Secrets** (`session_secret`, `client_secret`). No secret ships in any bundle or catalog. The administrator creates them once in the application namespace, with the commands of `scripts/install.sh --print` or of [install.md](install.md), "Install through OLM", before creating the `OpenGPUaaS`. The operator does not generate them, and it can read only the OAuth client Secret, by name.
- **The grants to people:** `opengpuaas-admin` bindings (`scripts/grant-admin.sh`), the team label on namespaces, the per-pool `ResourceQuota` objects. On removal the operator deletes the binding `opengpuaas-admins` if it binds `opengpuaas-admin`, as `uninstall.sh` does.
- **The DRA driver and its DeviceClasses.** The operator only reports pools without a DeviceClass.
- **Per-site parameters in the ConfigMap** that the application owns or administrators set (`sizes.*`). The cards reserved for whole-card use are the `GPUPool` field `spec.wholeCardOnlyCards`, not a key.

## Catalog and mirroring

- `catalog/opengpuaas/catalog.yaml` holds the `olm.package` (default channel `stable`), the channels `stable` and `fast`, and an `olm.bundle` stub written by hand in the FBC schema. `opm` is not part of the toolchain here: before building the catalog image, on a machine with `opm`, replace the stub with `opm render <bundle image by digest>` and run `opm validate catalog`. `TestCatalogNamesTheBundle` checks the package, the channels and the bundle name against the release file. Each later bundle names its predecessor (`replaces` in `release.yaml`) or a `skipRange`.
- A site installs by creating a `CatalogSource` for the catalog image and a `Subscription`, or from OperatorHub. Everything is pinned by digest.
- Disconnected: an `ImageSetConfiguration` for `oc-mirror` lists the catalog and the package; `oc-mirror` mirrors the catalog, the bundle and every `relatedImage`, and writes the `ImageDigestMirrorSet` and `CatalogSource` to apply ([install.md](install.md)).
- Images are built outside the cluster, on the release machine, and pushed (`make image push`, `make bundle-image`, `make catalog-image`), as for the application image. The image targets refuse a modified or untracked tree (`tree-clean`): commit the release files first (the filled `release.yaml`, the regenerated bundle, the `opm render` catalog); `ALLOW_DIRTY=1` is for local experiments only. `make catalog-image` runs `make catalog-final` first, which refuses the catalog while its base image carries the placeholder digest or a bundle is named by tag.

## Upgrade and uninstall order

Upgrade: OLM updates the CRDs from the new bundle and replaces the operator Deployment; the operator then applies the new embedded base. Existing assignments are untouched. The policies carry their settings until the Deployments are rolled out (above).

The controller's right to read the GPU plugin's DaemonSet (decision 90, (7)) is a Role and a RoleBinding in NVIDIA's namespace, given and taken away by an administrator with `scripts/grant-rights.sh`. The operator does not know of it: it may not write in that namespace, so it cannot give it, and it does not check it. Remove it before the `OpenGPUaaS`: a RoleBinding left there would serve whoever makes that namespace and ServiceAccount again.

Uninstall follows architecture section 9, so that nobody can recreate the namespace and ServiceAccount and inherit the controller's rights and exemptions. Deleting the `OpenGPUaaS` starts it, through the finalizer `opengpuaas.io/uninstall`:

1. Refuse while a managed pool exists (condition `Deleting`, reason `PoolsExist`): a `GPUPoolClass` with the operator's finalizer or with accepted nodes, or a DeviceClass the operator made. This comes first, on every pass, also when `status.namespace` is empty. When it cannot be told, the uninstall waits (`CountFailed`). No pool is accepted meanwhile. Then refuse while any `GPUReservation` exists: the condition `Deleting` (reason `AssignmentsExist`) and `status.remainingAssignments` give the count, as `scripts/uninstall.sh` does. The count is taken again on every pass until the deletion of the application namespace has started, seen on the cluster (the namespace has a `deletionTimestamp` or is gone), whatever is left of the bindings: an earlier pass or someone else may have removed them. The condition only reports progress. A namespace the operator leaves in place (one without its label) never starts its deletion, so the count holds on every pass there.
2. Delete the policy bindings and the ClusterRoleBindings (and `opengpuaas-admins` when it binds `opengpuaas-admin`: `scripts/grant-admin.sh` creates it without the operator's label).
3. Delete the namespace and everything in it, Secrets included, and wait until it is gone.
4. Delete the policies, the `OAuthClient` and the ClusterRoles; then remove the finalizer.

Uninstall acts only on `status.namespace`, never on `spec.namespace`: when it is empty nothing was installed and only the finalizer is removed. It deletes only objects that carry `app.kubernetes.io/managed-by=opengpuaas-operator`, each with a precondition on the UID it read; a namespace without the label is left in place.

The reservation quotas the controller wrote are not among those objects: `opengpuaas-reservations` in every namespace that had a team carries `app.kubernetes.io/part-of=opengpuaas`, not the operator's `managed-by` label, so it stays after the uninstall (`scripts/uninstall.sh` deletes it). Once the uninstall has finished, an administrator deletes them: `oc delete resourcequota -A -l app.kubernetes.io/part-of=opengpuaas --field-selector metadata.name=opengpuaas-reservations`.

The CRDs stay: OLM owns them and does not remove them on operator removal unless asked, which matches the safety rule that deleting the `GPUReservation` CRD would delete users' assignments. The rendered objects carry no owner reference to the `OpenGPUaaS`, so even a forced removal of its finalizer leaves the application and its protections in place. Removing the operator's own `Subscription` and CSV does not remove the application either.

## Decisions (29 Nov 2026)

1. **Operator or plain bundle: an operator** with the cluster-scoped `OpenGPUaaS` (group `opengpuaas.io`, v1alpha1), one instance named `cluster`, enforced by CRD validation. Reason: a bundle of fixed manifests cannot carry the per-site values of the private overlay, and a resource gives a schema, defaults, validation and a status that a ConfigMap does not.
2. **Classic OLM** (CSV, `Subscription`), install mode `AllNamespaces`; `ClusterExtension` later. Reason: the classic path is the one OperatorHub and `oc-mirror` serve on 4.21 and 5.x alike and accepts the cluster-scoped rights the operator needs; the bundle format stays `registry+v1`, which the newer path also reads.
3. **The operator creates the admission policies and bindings, the Route and the OAuthClient.** Reason: they are not bundle manifest kinds, and rendering them with the arguments keeps the literals and the arguments from drifting apart.
4. **The operator holds the rights it grants,** listed exactly in the CSV, no wildcard but the verb `*` on `gpureservations`, which it must hold because `opengpuaas-admin` grants it. Reason: `escalate` and `bind` would let it grant any right, which is worse than holding a known list.
5. **The operator copies the OAuth client secret** from the Secret the `OpenGPUaaS` names into the OAuthClient, never logging it. Reason: it removes the hand-made patch of the install, and the operator reads one Secret by name, without list or watch.
6. **The operator runs in its own namespace `opengpuaas-operator`** (with its OperatorGroup), separate from the application namespace. Reason: the application namespace is deleted on removal and is labelled for the platform monitoring; the operator's is neither.
7. **Images default to the project repository by digest** (`quay.io/fer_wissem/opengpuaas`); the catalog image is `quay.io/fer_wissem/opengpuaas-catalog`, the bundle image `quay.io/fer_wissem/opengpuaas-bundle`. Reason: one public repository, pinned digests for mirroring.
8. **Support: OpenShift 4.21 to 5.x,** no `olm.maxOpenShiftVersion`; images built outside the cluster and pushed. Reason: a maximum version would block cluster upgrades; DRA and the policies are stable APIs on every version in that range.

Still open: who signs the images, and the oauth-proxy digest of the first release (the release file carries a placeholder; `make bundle-final` refuses it).

## Follow-ups

- The catalog's base image digest: `catalog/Containerfile` names `ose-operator-registry-rhel9:v4.21` with a placeholder digest (the development machine is not logged in to registry.redhat.io, so `oc image info` cannot read it). `make catalog-final`, which `make catalog-image` runs, refuses the placeholder and any `olm.bundle` of the catalog that names its bundle image by tag; at release, write the digest and replace the stub with `opm render <bundle image>@sha256:<digest>`.
- **Removing a pool while assignments use it** (review of 29 Nov 2026, fixed in 0.3). The claims of a removed pool stay protected on both install routes: `gpu-claim-write-protection` also covers every stored claim with the project label.
- **The operator's own namespace** (review of 29 Nov 2026, deferred). The operator's token is effectively cluster-admin, so `opengpuaas-operator` must be closed to everyone but cluster administrators. Nothing enforces this yet; the operator could report in its status any RoleBinding there that grants someone other than OLM.
- **A shadow type check in the operator** (review of 29 Nov 2026, deferred). The install script prevents a broken upgrade: it type-checks unbound shadow copies (`<name>-typecheck`) before it touches the real policies; the operator applies the real policies and only detects and reports a broken generation (`PoliciesTypeChecked`, "already bound" in the message) once their bindings exist. A shadow check in the operator needs the shadow names in the named rules of its RBAC (`internal/operator/rbac.go`).
- **An operator upgrade with a broken embedded expression** (review of 29 Nov 2026, known gap of the experimental OLM path). On an upgrade the operator writes a changed policy over its live binding before the type check (the install script does not: it checks a shadow copy first), so a new operator version whose embedded policy fails the type check is detected and reported (`PoliciesTypeChecked` false, "roll the operator back"), not prevented.
