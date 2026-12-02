# Changelog

All notable changes to OpenGPUaaS. Versions follow the OLM bundle version in `hack/bundlegen/release.yaml`.

## Unreleased

### Added

- `GPUPool` (short name `gpup`, cluster-scoped, named after its DeviceClass): the controller creates one per listed pool and mirrors the driver in its status (sizes, cards, model, card memory, conditions `DeviceClassFound`, `SlicesSeen`, `Listed`); administrators edit `spec.displayName` and `spec.enabled`. A pool switched off (`enabled: false`) refuses new reservations and renewals at admission and in the controller (pending reason `PoolDisabled`, condition `PoolEnabled`), stops nothing that runs, and shows as off in Assign.
- `GPUTeam` (short name `gput`) and the team settings, the first step of teams: `spec.team` holds the exact value of the team label, `status` lists the namespaces of the team (with the true count, the organisations when an organisation key is set, and the conditions `NamespacesFound`, `Unique`, `NamespacesTruncated` and `OrganisationsTruncated`). The controller writes the status of the `GPUTeam` objects an administrator creates and creates none. `OpenGPUaaS` gains `spec.teamLabel` and `spec.organisationLabel`, the policy parameters gain `teamLabel` and `organisationLabel`, read live by the controller. Step 5c reads the team label for access (below).
- Step 6a, types for quota and default pools (nothing enforces them yet): `GPUPool` gains `spec.default` and `spec.teamQuota`; `GPUTeam` gains `spec.pools` (per pool `access` On or Off, `quota`, `namespaceCaps`) and `status.usage` and `overQuota`; `GPUReservation` gains the conditions `PoolAccess` and `WithinQuota` and the reasons `PoolNotOpen`, `OverQuota` and `NamespaceResourceQuota`; `OpenGPUaaS` gains `spec.newPoolsDefault`, written into the new key `newPoolsDefault` of the policy parameters and read live by the controller, which creates a missing `GPUPool` with that `default`. `gpupool-write-protection` admits either `default` and refuses a `teamQuota` on the controller's create.
- Step 6b, team quota and pool access enforced by the controller: under the pool's lock, always taken (with `--serialize-per-pool` off too), a pool not open to the team waits (`PoolNotOpen`) and a request over the team's quota or its namespace's cap is refused for good (Failed `OverQuota` or `OverNamespaceCap`, the usage per namespace in the message); holdings are the reservations of the pool whose claim exists, counted against the current team of their namespace. `PoolAccess` and `WithinQuota` on every admitted reservation hold its renewal and stop nothing. `GPUTeam.status.usage` and `overQuota` are written. `gpureservation-team-policy` refuses a new reservation or a renewal on a pool switched off for the team. New gauges `opengpuaas_team_quota_limit_bytes`, `opengpuaas_team_quota_used_bytes` and `opengpuaas_team_pool_open` (`team`, `pool`), `opengpuaas_namespace_quota_used_bytes` and `opengpuaas_namespace_cap_bytes` (`namespace`, `pool`); `opengpuaas_requests_rejected_total` counts `OverQuota`, `OverNamespaceCap`, `PoolNotOpen` and `NamespaceResourceQuota`. The example dashboard's quota panels use them.
- Preflight check 16, who can change namespaces: fails when a subject other than a cluster administrator can create, update or patch namespaces (platform ServiceAccounts ignored by rule, trusted identities acknowledged in `PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS`) and when the project request template sets the team or organisation label from a parameter. `scripts/preflight.sh --check namespace-writers` runs it alone.
- `gpupool-write-protection`: only the controller and cluster administrators write the status of a `GPUPool`, and the controller creates one only for a listed pool with the defaults.
- Readable names: pools show as the display name, else the model and card memory ("SIM-A-80GB 80 GB"), and devices as "SIM-A-80GB #1, 20 GB slice" on Inventory, My namespaces, Admin, fragmentation and Assign, with the raw names in a details element on each row. `/api/v1/inventory` keeps `name` and adds `readableName` and a `number` per card; `GPUPool.status.readableName` follows; `GPUReservation.status.readableDevice` feeds the new `GPU` column of `oc get gpur` (`Device` moves to `-o wide`); the new gauge `opengpuaas_pool_info{pool,name,model}` carries the readable name for dashboards.
- `gpureservation-team-policy` (`paramKind: GPUTeam`, every `GPUTeam` selected, allows when there is none): a team switched off (`GPUTeam` `spec.enabled: false`) takes no new reservation and no renewal at admission. `GPUReservation` gains `status.team` (the team at admission, never changed; printer column `Team`) and the condition `TeamAccess` (reasons `TeamMember`, `NoTeamLabel`, `TeamChanged`, `TeamDisabled`, `SettingsUnreadable`, `TeamUnreadable`).

### Changed

- The team label replaces the opt-in label: a namespace gets GPUs only when its team label (policy parameter `teamLabel`, default `opengpuaas.io/team`) is set and not empty. Admission refuses a reservation without a team and a renewal after the namespace moved to another team; the controller refuses one without a team (Failed, `NoTeamLabel`), makes one of a team switched off wait (`TeamDisabled`), holds renewals without team access and stops nothing; the portal lists the namespaces with a team, says why a write is refused, shows "GPU access withdrawn" and, on the Admin page, a `Team access` column with the `oc label` command. Every namespace labelled `opengpuaas/enabled=true` must be given a team label (no migration). The literal `teamLabel` takes the place of the opt-in literal in `controller-restrictions-pods` and `-claims` (variable 1); in the controller and portal Deployments, `--metrics-cert-dir` (controller, index 5) and `--max-duration` (portal, index 6) take the freed slot, so the example overlay's index patches keep their places except `--allocation-pod-tolerations`, now index 15.
- Admission and the Assign form read the sizes a pool offers from `GPUPool.status.sizes`. A new policy, `gpureservation-pool-policy`, refuses a size the pool does not offer (same message) and any request on a pool switched off; `gpureservation-policy` no longer checks sizes.
- The allocation pod runs the application image with its own `hold` process instead of `ubi9/ubi-micro`'s `sleep`; `images.allocationPod` and `RELATED_IMAGE_ALLOCATION_POD` are gone, the overlay's single image entry drives every pod the product starts.
- New interface shell: the vendored PatternFly 6.7.0 masthead and navigation, the product name OpenGPUaaS, no Admin entry for users who are not administrators, the signed-out and sign-in-again pages without a menu, and a toast after a successful write (with a message on the page when script does not run). The Content-Security-Policy now allows own scripts and styles (`script-src 'self'`, `style-src 'self'`); nothing is loaded from outside the binary.
- The simulated-driver image build raises `golang.org/x/net`, `go.opentelemetry.io/otel`, `go.opentelemetry.io/otel/trace` and `go.etcd.io/etcd/client/pkg/v3` to the smallest versions that fix the advisories reported against upstream's module graph.
- The final stage of the application and simulated-driver images moves from UBI micro to Red Hat Hardened Images (hi/static), pinned by index digest, and the Go toolset build stages move to the newest digests.
- Renamed to OpenGPUaaS: Go module `github.com/fwissem/opengpuaas`, API group `opengpuaas.io`, kinds `GPUReservation` (was `GPUAssignment`) and `OpenGPUaaS` (was `DRAGPUPortal`), namespace, roles, labels, metrics prefix `opengpuaas_` and image names. No migration: 0.1.0 was never installed outside the development cluster.

### Removed

- The controller's per-namespace quota of 0.1: it no longer reads or watches ResourceQuotas (its ClusterRole loses `list` and `watch` on `resourcequotas`), a namespace without a quota for a pool is no longer refused (`NoPoolAccess`) and a used-up quota no longer holds a request (`QuotaExceeded`); a ResourceQuota the site sets on a pool's devices still binds through the API server (`NamespaceResourceQuota`). The gauges `opengpuaas_quota_hard_devices` and `opengpuaas_quota_used_devices` are gone. The portal's quota page stays until step 6c.
- The opt-in label: the `--opt-in-label` argument of the controller and the portal, the policy parameter `optInLabel`, the opt-in literal of the controller policies, `OpenGPUaaS` `spec.optInLabel` and `status.policySettings.optInLabel`, and the `GPUReservation` condition `NamespaceEnabled` with its reasons and events `NamespaceEnabled` and `NamespaceDisabled` (replaced by `TeamAccess`).
- The portal's namespace writes: Enable namespace, Disable namespace and the maximum duration on the Admin page "Namespaces and quotas" (the page shows the `oc label namespace` command for a cluster administrator instead), the portal's `patch` right on namespaces, the admission policy `portal-namespace-protection` and the namespace half of the portal's start-up self-check. An upgrade deletes the obsolete policy and its binding (`scripts/install.sh`, and the operator when the policy carries its managed-by label). The tests of the removed right went with it.
- The `sizes.<pool>` keys of the policy parameter ConfigMap: the controller no longer writes them, `policy-params-protection` no longer lets it, and its Role `opengpuaas-controller-policy-params` keeps `get`, `list` and `watch` (no `patch`). Keys left on an installed cluster are not read; remove them by hand.
- Moving unused reservations: the `--move-unused-reservations` and `--move-interval` controller arguments, the `moveUnusedReservations` and `moveInterval` settings (policy parameter keys and `DRAGPUPortal` `spec.placement`), the `Moving` condition and its reasons, and the metric `gpuportal_reservation_moves_total`. Position preference stays, off by default and experimental.

## 0.1.0 - 2026-12-01

The first release: milestone 1 (the proof of concept) and milestone 2. OpenShift 4.21 or later, or 5.x. Verified on a development cluster with the simulated DRA driver only, and the OLM packaging is experimental and has not been installed on any cluster; see the README for what to re-check on real GPUs.

### Milestone 1

- The `GPUAssignment` resource and its controller: a named, reserved `ResourceClaim` per assignment, held without a holder pod, with duration, expiry and renewal.
- GPU pools: one DeviceClass per card model, sizes read from the driver's ResourceSlices, pool access through the per-pool quota, card packing, one placement at a time per pool, cards reserved for whole-card use, position preference, and moving unused reservations (off by default).
- Admission policies that keep GPU claims, templates and allocation pods under the controller's control, and bound the controller's own writes.
- The portal behind the OpenShift login: Inventory, My namespaces, Assign, renew and release, and the Admin view (assignments, history, quotas, fragmentation, card models without a pool).
- `scripts/preflight.sh`, `scripts/install.sh` and `scripts/uninstall.sh`.

### Added in milestone 2

- Sign out on every page. A browser session the portal cannot use is sent to a fresh login, once within two minutes; after that a page explains it.
- A page for every refused browser request, saying why and what to do. `/api/` keeps plain answers.
- A Help page, linked to the full user guide when the portal's `--docs-url` is set.
- My namespaces and Assign say what must happen when the user has no enabled namespace.
- Portal administrators named at install (`scripts/install.sh --admin-user`, `--admin-group`) and managed with `scripts/grant-admin.sh`, in the ClusterRoleBinding `dra-gpu-portal-admins`. The install and the preflight warn when nobody holds `gaas-admin`.
- Enable namespace, Disable namespace and the maximum duration on the Admin page "Namespaces and quotas", written by the portal within the admission policy `portal-namespace-protection`, which the portal checks with dry runs at start and every 10 minutes.
- Metrics served over TLS on their own port, readable only with a token allowed to get `/metrics` (role `dra-gpu-portal-metrics-reader`), and scraped by the platform Prometheus through ServiceMonitors in `deploy/base/monitoring`. The namespace is labelled `openshift.io/cluster-monitoring=true` and must be dedicated to the project.
- Metrics of assignments by phase, pool, size and namespace, assignments expiring within 3 days and expired, quota hard and used per namespace and pool, time to reserved, and the expiry actions.
- An example Grafana dashboard built on these metrics only, in `deploy/monitoring/grafana` (not installed).
- The preflight checks that the cluster itself can pull every configured image, with a short-lived Pod per image (`--skip-pull-check`, `--pull-timeout`).
- Deletion after expiry: an expired assignment is deleted at its deletion date, the expiry plus `--expiry-grace` (72h by default, 0 to 720h); the controller first stops, gracefully, the pods that still use its claim. A released assignment whose pods keep using the claim is handled the same way at its stop date.
- The OLM operator (`cmd/operator`), configured by a cluster-scoped `DRAGPUPortal` named `cluster`, with its bundle and file-based catalog. **Experimental**: it is tested with unit tests, envtest and dry runs, but it has never been installed through OLM on a cluster, and no bundle or catalog image has been built or pushed for this release (the operator binary is part of the application image); the Kustomize install is the verified path.

### Changed in milestone 2

- The portal checks the origin of every write against the configured public URL (`--public-url`, or the `publicURL` key written by the install), not the request's host.
- The Admin page's assignment table shows at most 200 rows, so that it renders quickly; filter to see the others.

### Not built

- "Reclaim now" and the list of disabled namespaces that still hold GPUs.
- The notebook example.
- A move-candidate hint on the fragmentation page, and creating a DeviceClass from the portal.
- Support for OKD and plain Kubernetes (planned in `docs/architecture.md`, section 12).
