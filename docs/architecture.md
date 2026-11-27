# GaaS PoC — Architecture

Status: draft for review, 27 Nov 2026. No code exists yet.

## 1. Goal

A small web application that lets an OpenShift user assign a GPU slice to one of their own namespaces, using Kubernetes Dynamic Resource Allocation (DRA). The application decides nothing about access itself: OpenShift authenticates the user and OpenShift RBAC says which namespaces they may act on.

Out of scope for the PoC: consumers from other clusters, billing, production hardening of dynamic MIG (alpha in the NVIDIA driver).

## 2. Two target environments

| | Development cluster (single node, no GPU) | GPU cluster (OpenShift 4.21 or later) |
|---|---|---|
| Purpose | Build and test the application end to end | Prove real slicing |
| DRA driver | Simulated GPU driver, no hardware | NVIDIA DRA driver, dynamic MIG enabled |
| GPU Operator | none | GPUCluster mode (replaces ClusterPolicy) |
| Constraint | Small node, no GPU | DRA mode is a cluster-wide switch |

The application is identical in both. It reads devices and capacities from ResourceSlices and hardcodes no vendor profile.

## 3. Components

```mermaid
flowchart LR
  U[User browser] --> R[Route, TLS re-encrypt]
  R --> P[oauth-proxy sidecar]
  P --> A[gaas-app, Go]
  P -. login .-> O[OpenShift OAuth]
  A -- SubjectAccessReview --> K[Kubernetes API]
  A -- ResourceClaim, read ResourceSlices --> K
  K --> S[Scheduler]
  S --> D[DRA driver on node]
  A -- /metrics --> M[Cluster monitoring]
```

1. **gaas-app** — one Go binary: HTTP server, server-rendered HTML, embedded static assets. Stateless, two replicas possible.
2. **oauth-proxy sidecar** — handles the OpenShift login and passes the verified username and groups to the app on localhost only.
3. **DRA layer** — DeviceClass, ResourceClaim, ResourceSlice, scheduler, driver. Nothing custom.
4. **Platform configuration** — namespace opt-in label, per-namespace quota, RBAC. Owned by the platform admin, not by the app.

No database. Every piece of state is a Kubernetes object with labels and annotations (requester, creation time, expiry).

## 4. Authentication and authorisation

**Recommended model: verify the user, act with a narrow service account.**

- The proxy uses the app's ServiceAccount as OAuth client and requests only the minimal scopes (identity and access checks). The user's token can do nothing else if it leaks.
- "Which namespaces does this user have?" The app lists namespaces carrying the opt-in label `gaas/enabled=true`, then asks the API one SubjectAccessReview per namespace: *may this user create pods here?* Anyone who can deploy in a namespace can request a GPU for it. Only the namespaces answered "yes" appear in the UI.
- Users never write GPU claims themselves. Only the app's ServiceAccount may create, change or delete them (see section 9). Users can read them and reference them in their pods.
- The same check runs again on every write. The list shown in the page is never trusted.
- The app's ServiceAccount holds:
  - cluster-wide, read-only: ResourceSlices, DeviceClasses, namespaces;
  - permission to create SubjectAccessReviews;
  - write on ResourceClaims, holder Deployments, GPU ResourceQuotas, the notebook example's pod and Route, and deletion of pods that use an expired claim, only inside opted-in namespaces, through a RoleBinding the admin adds when enabling the namespace.

Trade-off: the API audit log shows the ServiceAccount as author. The app compensates with its own audit line per action and a `requested-by` annotation on each object.

Alternative, not recommended for the PoC: a dedicated OAuthClient with full user scope so the app acts as the user. Audit is cleaner, but the app then holds tokens as powerful as the user.

## 5. What "Assign GPU to my namespace" does

1. The user picks a namespace (from the filtered list), a slice size (from what ResourceSlices advertise) and a duration.
2. The app re-checks access, then checks the namespace quota.
3. It creates a named **ResourceClaim** in that namespace, labelled as managed by GaaS, with requester and expiry.
4. Pods in the namespace use the slice by referencing the claim by name. The page shows the snippet to copy.
5. Release, or expiry, deletes the claim. With dynamic MIG the driver destroys the slice and the capacity returns.

**User story (decided 27 Nov).** The client claims a slice, for example 10 GB, from the UI, then adds the claim name to their own pod manifests. The app never deploys the client's workloads, with one exception: the notebook example below.

**Reservation (decided: holder pod).** In DRA a claim is allocated when the first pod that uses it is scheduled, not when it is created, and it is released again when no pod uses it any more. To make "claimed" mean "held", the app starts a minimal holder pod that references the claim.

- The holder runs a sleep process on a UBI micro image. It uses a few MB of RAM and no GPU memory.
- A claim can be shared by several pods, so the client's pod and the holder use the same slice side by side.
- Decided: the holder stays for the whole life of the assignment. Otherwise the slice would return to the pool whenever the client's last pod stops, and another namespace could take it.
- The holder is a one-replica Deployment owned by the claim: it comes back after a node restart and is removed with the assignment.
- Users cannot delete or modify the holder, and cannot create GPU claims outside the portal (section 9). A claim made outside the portal would have no expiry.
- Consequence to know: two client pods referencing the same claim share the same slice.

**Notebook example ("Run notebook").** Each assignment has a button that starts a Jupyter notebook pod wired to the claim, plus a Route to open it, as a working example of the manifest snippet. The image is a Red Hat workbench image. One notebook per assignment, deleted on release. On a development cluster without a GPU the notebook starts but sees no device, so it is tested there only for the flow.

**Fair sharing (decided: quota).** Each opted-in namespace gets a ResourceQuota on the GPU device class, managed by the admin from the portal. The app shows remaining quota and refuses a request that exceeds it before the API does.

**Duration, expiry and renewal (decided).**

- The user chooses a duration when requesting, up to the maximum the admin sets for the namespace. The expiry date is stored on the claim.
- On the expiry date the assignment is flagged "expired": a banner and a badge in the portal say it will be deleted in 3 days unless renewed, and an event is recorded on the claim. The workload keeps running during these 3 days.
- The user can renew their own assignment, before expiry or during the 3 days, within the admin's limits. Renewing clears the flag.
- 3 days after expiry the portal deletes the assignment. Kubernetes does not free a claim that a pod still uses, so the portal first stops the pods using it, then removes the holder and the claim.
- Each assignment's expiry is exposed as a metric, so existing alerting can notify by email or chat. The portal itself sends no email.
- The 3-day period is a setting.

**Administration (decided).**

- Admins are the users who hold the `gaas-admin` ClusterRole, granted by a cluster admin to people or groups. They need not be cluster admins. The portal checks it with a SubjectAccessReview.
- An admin can renew or delete any assignment in any namespace. Deleting one that is in use stops the pods using it, after a confirmation.
- An admin creates, edits and deletes the GPU quota of each namespace from the portal, and sets its maximum and default duration.
- A user sees the quota and usage of their namespaces, read-only.
- Every request, renewal, release and deletion is recorded with who did it, and shown to the admin.

**Opt-in (decided: label).** Only namespaces labelled `gaas/enabled=true` by an admin are ever considered.

## 6. Web UI

Pages: Inventory (cards, slices, free capacity), My namespaces (assignments, status, quota and usage, expiry and "expiring" or "expired" badges, renew, manifest snippet, Run notebook, release), Assign (the form behind the "Assign GPU to my namespace" button), Admin view (all assignments with renew and delete, quotas and duration limits per namespace, history; shown only to holders of the admin role).

- Screens are drawn first in Claude Design, then implemented as Go `html/template` files.
- Visual language: PatternFly, so it looks native next to the OpenShift console.
- All CSS, JS and fonts are embedded in the binary. No CDN, no call outside the cluster.

## 7. Application structure (Go)

```
cmd/gaas-app/          entrypoint, flags, wiring
internal/auth/         identity from proxy headers, SubjectAccessReview checks
internal/inventory/    ResourceSlice reading, capacity model
internal/assign/       claim create / release / expiry, quota check
internal/web/          handlers, templates, embedded assets
deploy/base/           Kustomize base: Deployment, Service, Route, RBAC
deploy/overlays/       dev, gpu (examples)
docs/                  this file, decisions, runbook
```

Practices applied: `client-go` informers for reads; context and timeouts on every API call; structured JSON logs (`log/slog`); `/healthz`, `/readyz`, `/metrics`; CSRF token on every form; unit tests against the fake client and API tests with envtest; `go vet`, `staticcheck`, `govulncheck` in the build.

## 8. Disconnected-ready supply chain

- Build image: Red Hat UBI Go toolset. Runtime image: UBI micro. Proxy: Red Hat's oauth-proxy image.
- Go dependencies vendored in the repository, so a build needs no internet.
- Every image reference goes through one registry prefix variable and is pinned by digest, so pointing at the internal mirror is a one-line change.
- Builds run in-cluster (binary build from the local folder), so no Docker is needed on the workstation.
- Known exception: the simulated driver used on the development cluster is an upstream Kubernetes project, not a Red Hat image. It is rebuilt from source on UBI and is for development only. On a GPU cluster the NVIDIA driver comes through the certified operator.

## 9. Security baseline

Runs under the default restricted SCC: non-root, read-only root filesystem, no added capabilities. TLS inside the cluster with service-serving certificates. NetworkPolicy allowing ingress from the router only. Resource requests and limits set. No secret in the repository.

**Write protection for GPU claims and holders.** A ValidatingAdmissionPolicy, built into Kubernetes and installed with the application, rejects any create, update or delete of a GPU ResourceClaim or a holder Deployment or pod in an opted-in namespace unless it comes from the app's ServiceAccount (system controllers are exempt). RBAC alone cannot do this: it has no deny rule, and the default `edit` and `admin` roles may already grant these writes. Together with the per-namespace quota, this is what prevents a user from keeping GPUs outside the portal's rules.

## 10. Delivery with agents

Fable 5.2 orchestrates: it owns this document, splits the work, reviews every result and runs the integration.

| Work | Model |
|---|---|
| Scaffolding, Kustomize manifests, Makefile, docs, running checks and collecting output | Haiku |
| Handlers, templates from the designs, inventory model, tests | Sonnet |
| Auth and access-check logic, assignment and expiry logic, security review | Opus |
| Architecture, task breakdown, final review, cluster integration | Fable 5.2 |

Phases: 0 verify assumptions on the cluster → 1 UI design → 2 skeleton and deployment → 3 auth and namespace filtering → 4 inventory → 5 assign and release → 6 hardening and runbook → 7 run on a GPU cluster with the NVIDIA driver.

## 11. To verify in phase 0

1. `resource.k8s.io` is served on the development cluster, and at which API version. **Verified: `resource.k8s.io/v1`.**
2. The integrated OAuth server and service-account OAuth clients behave on 5.0 as on 4.x, including the scopes available.
3. ResourceQuota per device class works for claims.
4. Whether the default `edit`/`admin` roles already include ResourceClaims (the admission policy covers it either way).
5. The simulated driver's kubelet plugin runs under OpenShift's security constraints.
6. The internal image registry is usable on the single node (it may have no storage configured). **Verified: removed on the development cluster, so images come from an external registry.**
7. Free memory on the node once settled.
8. A claim shared by the holder and a client pod behaves as expected, and the slice is released when the last consumer goes.
9. Which Red Hat workbench image to use for the notebook, and whether it fits on a small development node.
10. A ValidatingAdmissionPolicy can restrict claim and holder writes to the app's ServiceAccount without blocking the scheduler, the DRA driver or garbage collection.
11. The holder can reference the claim without the device being attached to its container.

## 12. Fit for enterprise environments

| Situation | How the design handles it |
|---|---|
| OpenShift older than 4.21 | Not supported: DRA is generally available from 4.21. |
| Cluster already uses the GPU Operator's device-plugin mode with static MIG | DRA mode replaces it for the whole cluster. Existing GPU workloads must move from device-plugin requests to claims. Plan it as a migration. |
| Disconnected cluster with a mirror registry | Red Hat images, vendored modules, one registry prefix setting. If in-cluster builds are not allowed, build outside and push to the mirror. |
| Zones or nodes that must not run workloads | Placement rules are a Kustomize patch in the overlay. |
| GitOps | Kustomize base plus overlays, usable from Argo CD as is. |
| Namespaces carry ownership labels | The admin page can group assignments by label keys given in configuration. |
| Card models with different slice sizes | Sizes come from ResourceSlices only. Nothing is hardcoded. |
| Application metrics | Exposed on `/metrics` with a ServiceMonitor. Requires user workload monitoring. |

The opt-in label key defaults to `gaas/enabled` and is configurable.

No external policy engine is required: the write protection in section 9 uses the built-in ValidatingAdmissionPolicy.

## 13. Public repository rules

This repository is public and must be usable by anyone.

- No organisation, team, person, cluster, host, domain, IP address or internal namespace name anywhere: code, manifests, docs, tests, commit messages.
- Examples use `example.com`, `my-namespace` and placeholder registries.
- Everything environment-specific is configuration: registry prefix, label keys, device class name, notebook image, route host.
- Environment overlays that hold real values live outside the repository. The repository ships only `dev` and `gpu` example overlays.
- No secret, kubeconfig or token is ever committed. `.gitignore` and a secret scan in the build enforce it.
- A README explains prerequisites, install, configuration and removal for a reader who knows OpenShift but not this project.
- Licence: Apache 2.0 proposed, to confirm.

## 14. Install on a disconnected site from a plain download

Goal: download the repository on a restricted network, follow the README, and have a working application with no step that needs the internet.

**The repository is self-contained**

- Works from a ZIP download as well as from `git clone`: no submodules, no large-file storage, no symlinks.
- Go dependencies are committed in `vendor/`. The build runs with the module proxy turned off.
- All web assets (CSS, JS, fonts, icons) are in the repository and embedded in the binary.
- Shell scripts are forced to LF line endings by `.gitattributes`, so a file edited on Windows still runs on Linux.

**Only `oc` is needed on the install machine**

No Go, Helm, Make or container tool is required for the default path. Kustomize is the one built into `oc`. Every script is also documented as the plain `oc` commands it runs.

**One settings file**

The installer copies `deploy/overlays/example` to a private overlay and edits one file: full image reference for each image (so any mirror layout works), route host, label key, device class name, notebook image. Nothing else in the repository is edited.

**Two ways to get the application image**

- A. Build in the cluster from the downloaded source, using the Red Hat Go toolset image from the site's mirror. Needs the cluster's internal registry and builds to be enabled.
- B. Use the pre-built image attached to each release as an archive file, and push it to the site's registry with `skopeo` or `podman`. Needs no build and no registry proxying.

The other images (login proxy, holder, notebook) are Red Hat images pulled through the site's mirror.

**Preflight before anything is created**

`scripts/preflight.sh` is read-only and prints one line per check with a clear verdict:

- OpenShift version and the DRA API being served;
- a DRA GPU driver and a DeviceClass present;
- each configured image reachable from the cluster;
- internal registry and builds available (decides path A or B);
- user workload monitoring enabled (optional, for metrics);
- the installer's own permissions.

**Install in two steps, by privilege**

1. Cluster-scoped objects (ClusterRole, bindings), applied once by a cluster admin.
2. Everything else, inside the application's namespace.

A matching uninstall removes exactly what was created.

**Proof before release**

Each release is installed on the development cluster from a fresh ZIP download, with outbound access cut during build and deployment, and the smoke test must pass. Anything outside the repository's control stays a documented prerequisite: OpenShift 4.21 or later, the GPU Operator in DRA mode, mirrored Red Hat images.

## 15. Decisions log

| Date | Decision |
|---|---|
| 27 Nov 2026 | Go application, Claude Design for the screens, OpenShift login and RBAC |
| 27 Nov 2026 | Simulated driver on the development cluster only; GPU clusters use the real NVIDIA driver |
| 27 Nov 2026 | Client claims a slice and references it in their own pod manifests |
| 27 Nov 2026 | Holder pod, namespace opt-in label, per-namespace quota, expiry, metrics, admin page, Kustomize overlays: all in |
| 27 Nov 2026 | "Run notebook" example added |
| 27 Nov 2026 | No policy engine in the PoC |
| 27 Nov 2026 | Opt-in label is `gaas/enabled=true`, key configurable |
| 27 Nov 2026 | Public repository: everything anonymised and configurable |
| 27 Nov 2026 | Must install on a disconnected site from a plain download, with a read-only preflight |
| 27 Nov 2026 | Holder kept for the whole assignment |
| 27 Nov 2026 | Only the portal writes GPU claims and holders, enforced by a ValidatingAdmissionPolicy |
| 27 Nov 2026 | Assignments carry a duration; flagged at expiry, deleted 3 days later (pods using them are stopped); users renew their own |
| 27 Nov 2026 | Admins (`gaas-admin` role) renew or delete any assignment and manage quotas from the portal; users see their quota read-only |
| 27 Nov 2026 | Anyone who can create pods in an opted-in namespace can request a GPU for it |
| 27 Nov 2026 | Images are built and pushed from the developer workstation; CI only builds and tests |
