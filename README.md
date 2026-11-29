# DRA GPU Portal

DRA GPU Portal lets users of an OpenShift cluster claim GPU slices through Kubernetes Dynamic Resource Allocation (DRA). A namespaced `GPUAssignment` custom resource states the request (pool, slice size, duration). A controller turns it into a reserved `ResourceClaim`, and a web portal behind the OpenShift login offers the same actions in a browser. This page describes the project, its status and where to read next.

## What it does

- A user asks for a slice of a given size from a pool (one pool per card model) for a limited time, either in the portal or with a `GPUAssignment` manifest.
- The controller creates a named `ResourceClaim` in the user's namespace and keeps it reserved for the whole assignment, so the slice stays allocated while pods come and go. User pods reference the claim by name.
- OpenShift decides who may do what: the portal resolves the user's identity from the OpenShift access token (a TokenReview) and asks the API server what the user may do. Administrators hold the `gaas-admin` cluster role.
- Admission policies keep GPU claims under the control of the controller, so users cannot hold GPUs outside the rules (quota per pool, duration limits, opt-in namespaces).
- Cards are filled so that whole cards stay free for large requests (packing), and cards can be reserved for whole-card use.
- Users renew and release their assignments in the portal; the portal checks the same rights `oc` would and asks for a confirmation before it releases a slice that pods use.
- Administrators (role `gaas-admin`) get an Admin view: all assignments with renew and delete and an event history, the GPU quota of each namespace and pool (created, edited and deleted by the portal within a fence set by an admission policy), the fragmentation of each card, and the card models that no pool selects, with the manifest and overlay patches to apply for a new pool.

The application reads devices and sizes from `ResourceSlice` objects and hardcodes no vendor profile. The design is in [docs/architecture.md](docs/architecture.md).

## Status

Milestone 1 (proof of concept). It is verified end to end on a development cluster with the simulated DRA driver in `hack/sim-driver` only. It has not run on real GPUs. Before relying on it with real hardware, re-check the following on the NVIDIA DRA driver (architecture, section 5, "Verified on the simulated driver only"):

- the product-name and parent-card attributes, and that every device of a card carries the card attribute;
- the driver's default DeviceClasses, which must be listed as pools or disabled;
- the real MIG shapes and counters, including whether a device lists each counter set once;
- the position attribute, and whether the "leaves the most large shapes" rule holds on overlapping MIG placements, before `--position-preference` is turned on;
- the selector forms with a real scheduler (presence guards, per-type exclusion lists, the three-alternative shape);
- how the driver behaves when a reservation is released and the claim is made again under the same name (moving unused reservations).

The portal, including the Admin view, is built and merged. Not in milestone 1: deleting an assignment three days after expiry and stopping the pods that still use its claim (built since, see `--expiry-grace` in the admin guide; a release before that date still waits for its pods), "Reclaim now" and the list of disabled namespaces that still hold GPUs, the notebook example, an expiry metric, setting a namespace's duration limit from the portal (the Admin view shows it read-only; set it with `oc`), a move-candidate hint on the fragmentation page, creating a DeviceClass from the portal (the page hands you the manifest instead), and packaging through the Operator Lifecycle Manager (built since, not yet installed through OLM on a cluster: [olm-packaging.md](docs/olm-packaging.md)).

## Quick start

You need an OpenShift cluster (4.21 or later, or 5.x) that serves `resource.k8s.io/v1`, a DRA GPU driver with one DeviceClass per card model, and `oc` logged in as a cluster administrator.

1. Copy `deploy/overlays/example` to a private location and fill in the image digests, pools and attributes.
2. Run `scripts/preflight.sh <overlay>`, then `scripts/install.sh <overlay>`.
3. Label a namespace with `gaas/enabled=true`, give it a GPU quota for a pool, and open the portal URL the installer prints.

The full steps are in [docs/install.md](docs/install.md).

## Documentation

| Document | For |
|---|---|
| [docs/install.md](docs/install.md) | Cluster administrators: prerequisites, install, upgrade, uninstall |
| [docs/user-guide.md](docs/user-guide.md) | Namespace users: requesting, using, renewing and releasing a GPU slice |
| [docs/admin-guide.md](docs/admin-guide.md) | Administrators: pools, sizes, quotas, the Admin view, packing, metrics, flags, security |
| [docs/olm-packaging.md](docs/olm-packaging.md) | Delivery through OLM: the operator, its rights, the bundle and catalog (implemented, not yet installed through OLM on a cluster) |
| [docs/architecture.md](docs/architecture.md) | Design source of truth and decisions log |
| `hack/sim-driver/README.md` | The simulated driver for clusters without GPUs |

## Development

Prerequisites: Go 1.27, GNU make, and for end-to-end tests a cluster that serves `resource.k8s.io/v1`. Dependencies are vendored, so building needs no network access.

```sh
make tools     # install pinned developer tools into ./bin
make generate  # regenerate deepcopy code from the API types
make manifests # regenerate the CRD in deploy/base/crd
make verify    # gofmt, vet, staticcheck, govulncheck, unit tests, envtest
make build     # build bin/controller and bin/portal
make e2e       # end-to-end tests against the cluster in KUBECONFIG
```

`make help` lists all targets. The image repository used by the project is `quay.io/fer_wissem/dra-gpu-portal`.

## Licence

Apache License 2.0, see [LICENSE](LICENSE).
