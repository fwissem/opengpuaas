# DRA GPU Portal

DRA GPU Portal lets users of an OpenShift cluster claim GPU slices through Kubernetes Dynamic Resource Allocation (DRA). A namespaced `GPUAssignment` custom resource states the request (pool, slice size, duration). A controller turns it into a reserved `ResourceClaim`, and a web portal behind the OpenShift login offers the same actions in a browser. This page describes the project, its status and where to read next.

## What it does

- A user asks for a slice of a given size from a pool (one pool per card model) for a limited time, either in the portal or with a `GPUAssignment` manifest.
- The controller creates a named `ResourceClaim` in the user's namespace and keeps it reserved for the whole assignment, so the slice stays allocated while pods come and go. User pods reference the claim by name.
- OpenShift decides who may do what: the portal resolves the user's identity from the OpenShift access token (a TokenReview) and asks the API server what the user may do. Administrators hold the `gaas-admin` cluster role.
- Admission policies keep GPU claims under the control of the controller, so users cannot hold GPUs outside the rules (quota per pool, duration limits, opt-in namespaces).
- Cards are filled so that whole cards stay free for large requests (packing), and cards can be reserved for whole-card use.
- Users renew and release their assignments in the portal; the portal checks the same rights `oc` would and asks for a confirmation before it releases a slice that pods use. Every page has Sign out, a refused request gets a page that says why and what to do, and a Help page explains how GPU access works.
- An expired assignment is deleted three days after its expiry by default (`--expiry-grace`); the controller first stops, gracefully, the pods that still use its claim.
- Administrators (role `gaas-admin`, granted at install with `--admin-user` or `--admin-group`, or later with `scripts/grant-admin.sh`) get an Admin view: all assignments with renew and delete and an event history, enabling and disabling namespaces and their maximum duration, the GPU quota of each namespace and pool (the portal's quota and namespace writes are fenced by admission policies), the fragmentation of each card, and the card models that no pool selects, with the manifest and overlay patches to apply for a new pool.
- The controller and the portal serve metrics over TLS with a token check, scraped by the platform Prometheus through ServiceMonitors. An example Grafana dashboard is in `deploy/monitoring/grafana`.

The application reads devices and sizes from `ResourceSlice` objects and hardcodes no vendor profile. The design is in [docs/architecture.md](docs/architecture.md).

## Status

Milestone 2 (see [CHANGELOG.md](CHANGELOG.md)). It runs on OpenShift only. It is verified end to end on a development cluster with the simulated DRA driver in `hack/sim-driver` only. It has not run on real GPUs. Before relying on it with real hardware, re-check the following on the NVIDIA DRA driver (architecture, section 5, "Verified on the simulated driver only"):

- the product-name and parent-card attributes, and that every device of a card carries the card attribute;
- the driver's default DeviceClasses, which must be listed as pools or disabled (the preflight and the operator refuse to install while a class of a pool's driver is not a pool; check that their string match sees the real classes' selectors);
- the GPU nodes' taints, whose keys `--allocation-pod-tolerations` must name or the allocation pod is never scheduled;
- preflight checks 14 and 15 (a driver class that is not a pool; the pools and the allocation pod's toleration keys agree): confirm they pass on the real driver's classes and taints;
- the real MIG shapes and counters, including whether a device lists each counter set once;
- the position attribute, and whether the "leaves the most large shapes" rule holds on overlapping MIG placements, before `--position-preference` is turned on;
- the selector forms with a real scheduler (presence guards, per-type exclusion lists, the three-alternative shape);
- how the driver behaves when a reservation is released and the claim is made again under the same name (moving unused reservations).

Built: the controller, the portal with the Admin view, deletion after expiry, enabling namespaces and setting their duration limit from the portal, the metrics and their secure scraping, the preflight image pull check, and the OLM operator, bundle and catalog. **The OLM packaging is experimental**: the operator is tested with unit tests, envtest and dry runs, but it has never been installed through OLM on a cluster, and no bundle or catalog image has been built or pushed (the operator binary is part of the application image; [olm-packaging.md](docs/olm-packaging.md)). The Kustomize install is the verified path.

Not built: "Reclaim now" and the list of disabled namespaces that still hold GPUs, the notebook example, a move-candidate hint on the fragmentation page, creating a DeviceClass from the portal (the page hands you the manifest instead), and support for OKD and plain Kubernetes (planned in [architecture.md](docs/architecture.md), section 12).

## Quick start

You need an OpenShift cluster (4.21 or later, or 5.x) that serves `resource.k8s.io/v1`, a DRA GPU driver with one DeviceClass per card model, and `oc` logged in as a cluster administrator.

1. Copy `deploy/overlays/example` to a private location and fill in the image digests, pools and attributes.
2. Run `scripts/preflight.sh <overlay>`, then `scripts/install.sh --admin-user <name> <overlay>` to make that user a portal administrator.
3. Open the portal URL the installer prints. As the administrator, enable a namespace and give it a GPU quota for a pool on the Admin page "Namespaces and quotas" (or label it `gaas/enabled=true` and create the quota with `oc`).

The full steps are in [docs/install.md](docs/install.md).

## Documentation

| Document | For |
|---|---|
| [docs/install.md](docs/install.md) | Cluster administrators: prerequisites, install, upgrade, uninstall |
| [docs/user-guide.md](docs/user-guide.md) | Namespace users: requesting, using, renewing and releasing a GPU slice |
| [docs/admin-guide.md](docs/admin-guide.md) | Administrators: pools, sizes, quotas, the Admin view, packing, metrics, flags, security |
| [docs/olm-packaging.md](docs/olm-packaging.md) | Delivery through OLM: the operator, its rights, the bundle and catalog (experimental: never installed through OLM on a cluster) |
| [docs/architecture.md](docs/architecture.md) | Design source of truth and decisions log |
| [deploy/monitoring/grafana/README.md](deploy/monitoring/grafana/README.md) | The example Grafana dashboard and how to import it |
| [CHANGELOG.md](CHANGELOG.md) | What each release changed |
| [docs/follow-ups.md](docs/follow-ups.md) | Known gaps recorded for after 0.1.0, and the decisions still open |
| `hack/sim-driver/README.md` | The simulated driver for clusters without GPUs |

## Development

Prerequisites: Go 1.27, GNU make, and for end-to-end tests a cluster that serves `resource.k8s.io/v1`. Dependencies are vendored, so building needs no network access.

```sh
make tools     # install pinned developer tools into ./bin
make generate  # regenerate deepcopy code from the API types
make manifests # regenerate the CRD in deploy/base/crd
make verify    # gofmt, vet, staticcheck, govulncheck, unit tests, envtest
make build     # build bin/controller and bin/portal
make build-operator # build bin/operator
make e2e       # end-to-end tests against the cluster in KUBECONFIG
```

`make help` lists all targets. The image repository used by the project is `quay.io/fer_wissem/dra-gpu-portal`.

## Licence

Apache License 2.0, see [LICENSE](LICENSE).
