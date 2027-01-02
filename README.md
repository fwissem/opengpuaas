<h1><picture><source media="(prefers-color-scheme: dark)" srcset="internal/portal/ui/static/brand/opengpuaas-logo-on-dark.svg"><img src="internal/portal/ui/static/brand/opengpuaas-logo.svg" alt="OpenGPUaaS" height="48"></picture></h1>

OpenGPUaaS is a self-service GPU platform for OpenShift, built on Kubernetes Dynamic Resource Allocation (DRA). Teams reserve a slice of a GPU card, or whole cards, for one of their namespaces, in a web portal behind the OpenShift login or with a `GPUReservation` manifest. A controller turns the reservation into a reserved `ResourceClaim`. This page describes version 0.3, which is in preparation and not released yet, its status and where to read next. The latest pre-release is 0.2.1.

## What it does

OpenGPUaaS has a dark web console, in the look of the OpenShift console, with a light theme a click away and team colours on the slice bars. Users see charts of their own GPU memory and GPU use over 24 hours or 14 days; administrators get an Overview of capacity, idle memory, GB-hours and demand over 30 days, and charts per card. The charts read bounded usage histories that the controller keeps, with no monitoring system behind the portal. A cluster administrator can switch the MIG mode from the Settings page. Every finding of the security scan of 4 December 2026 is fixed ([docs/architecture.md](docs/architecture.md), section 9). How to use it: the [user guide](docs/user-guide.md) and the [administrator guide](docs/admin-guide.md).

- **Pools, cards and slices.** A pool is every card of one model. Slice sizes come only from what the driver publishes in its `ResourceSlice` objects; the application never computes a size or a fit. **Static MIG** (cards cut into a fixed layout outside the product) is the default. **Dynamic MIG** is a Technology Preview, not for production. A pool of cards without MIG is reserved by whole cards on one node.
- **Teams, levels and quota.** A team is every namespace with the same team label, set by cluster administrators, never by users. A second label gives each namespace a service level that opens pools and sets the longest duration. Each team has a quota per pool in GB of GPU memory.
- **Timed and Lifetime reservations.** A Timed reservation runs to its end date and can be extended up to its level's maximum. A Lifetime reservation never expires and needs an administrator's approval; until then it runs as Timed. Expired reservations keep running until their deletion date, three days later by default, when the controller stops their pods gracefully and releases the GPU.
- **Idle reservations.** With an activity source (none by default), a reservation whose GPU shows no activity is flagged Idle and its users are warned. It is never released for it: it keeps its normal end date.
- **Billing.** What is reserved is recorded per reservation (GB-hours, card-hours, costs in your currency or in cost units), reported per team and organisation in the portal, with CSV and JSON exports and an example Grafana dashboard.
- **Card health and maintenance.** A card the driver reports unhealthy takes no new reservation. An administrator can put a card in maintenance from a date: nothing that would run past it is placed there, renewals are bounded, the teams to warn are listed. Nothing running is stopped by either.
- **Capacity planning.** Demand figures per pool (refusals, waiting, peak use, time full), the driver and CUDA version per pool, and a waiting list when a pool is full (oldest request first, the place shown on the pages and in the API).
- **Administrator actions.** The Administration menu has Home (what needs action), Reservations (with the Past view), Teams and namespaces, Pools and cards, Usage and billing and Settings; Approvals is opened from Home and the bell. An administrator can renew or delete any reservation, and **Reclaim now** stops a reservation's pods at once after a confirmation. Users see their own namespaces' past reservations.
- **Guides in the portal.** The Help page is the user manual and the administrator manual is the Administrator guide page, which administrators open from the Help page.
- **Security.** OpenShift authenticates users and decides what they may do. Admission policies keep GPU claims under the controller, so users cannot hold GPUs outside the rules. Metrics are served over TLS with a token check.

The design is in [docs/architecture.md](docs/architecture.md).

## Status

Version 0.3 is in preparation; what it changes is in [CHANGELOG.md](CHANGELOG.md). It is for fresh install only: uninstall an earlier version first. The uninstall deletes the billing records, so read "Upgrade" in [docs/install.md](docs/install.md) before. It runs on OpenShift only. Version 0.2 is verified end to end with the simulated DRA driver in `hack/sim-driver`, and on real GPUs for the classic route only, with static MIG on one A100 80GB (see [docs/known-issues.md](docs/known-issues.md) for what that lab could not test); the list to check on other hardware is in [docs/real-gpu-test.md](docs/real-gpu-test.md), which is also the step-by-step install and test guide for real cards. Dynamic MIG is a Technology Preview. **The OLM operator, bundle and catalog are experimental**: tested with unit tests, envtest and dry runs, never installed through OLM on a cluster, and no bundle or catalog image is built or pushed ([docs/olm-packaging.md](docs/olm-packaging.md)). The Kustomize install is the verified path. The known limits and the decisions still open are in [CHANGELOG.md](CHANGELOG.md) and [docs/follow-ups.md](docs/follow-ups.md).

Not built: the "Run notebook" button (the user guide has ready-to-use notebook, vLLM and Triton manifests instead), creating a DeviceClass from the portal (the page hands you the manifest), mail for maintenance warnings, and support for OKD and plain Kubernetes (planned in [docs/architecture.md](docs/architecture.md), section 12).

## Quick start

You need OpenShift 4.22 or 5 (the tested versions) serving `resource.k8s.io/v1`, a DRA GPU driver with one DeviceClass per card model, and `oc` logged in as a cluster administrator.

1. Copy `deploy/overlays/example` to a private location, fill in the image digests, pools and attributes, and run `scripts/preflight.sh <overlay>`.
2. Run `scripts/install.sh --admin-user <name> <overlay>`, open the URL it prints, and follow [docs/install.md](docs/install.md) to give namespaces a team and a level and the teams a quota.

## Documentation

| Document | For |
|---|---|
| [docs/install.md](docs/install.md) | Cluster administrators: prerequisites, install, upgrade, uninstall |
| [docs/real-gpu-test.md](docs/real-gpu-test.md) | The install and test guide for real cards, and the list to re-check on them |
| [docs/user-guide.md](docs/user-guide.md) | Namespace users: reserving, using, extending and releasing a GPU |
| [docs/admin-guide.md](docs/admin-guide.md) | Administrators: how the platform works, the Admin view, metrics, flags, security |
| [docs/olm-packaging.md](docs/olm-packaging.md) | Delivery through OLM: the operator, its rights, the bundle and catalog (experimental) |
| [docs/architecture.md](docs/architecture.md) | Design source of truth and decisions log; section 9 is the security model and the security scan of 0.2 |
| [deploy/monitoring/grafana/README.md](deploy/monitoring/grafana/README.md) | The example Grafana dashboards and how to import them |
| [CHANGELOG.md](CHANGELOG.md) | What each release changed, and the known limits |
| [docs/follow-ups.md](docs/follow-ups.md) | Known gaps recorded for after the release, and the decisions still open |
| `hack/sim-driver/README.md` | The simulated driver for clusters without GPUs |

## Development

Prerequisites: Go 1.27, GNU make, and for end-to-end tests a cluster that serves `resource.k8s.io/v1`. Dependencies are vendored, so building needs no network access. `go.mod` names `toolchain go1.27.5`, which CI and `govulncheck` use; an offline workstation without go1.27.5 in its module cache builds with `GOTOOLCHAIN=local` on Go 1.27.4.

```sh
make tools     # install pinned developer tools into ./bin
make generate  # regenerate deepcopy code from the API types
make manifests # regenerate the CRD in deploy/base/crd
make guides    # copy the user and administrator guides into the portal
make fast      # the quick checks first: gofmt, generated files, vet, scripts, consistency tests, lint
make verify    # make fast, then govulncheck, unit tests, envtest (all three run even if one fails; prints each check's duration)
make build     # build bin/controller and bin/portal
make build-operator # build bin/operator
make e2e       # end-to-end tests against the cluster in KUBECONFIG, on static MIG (E2E_TAGS=e2e)
               # E2E_PARALLEL=4 (default) runs that many t.Parallel() scenarios at once, after the serial ones
               # E2E_NOTIFICATIONS=1 adds the webhook scenario (needs deploy/components/maintenance-webhook; image: E2E_RECEIVER_IMAGE)
make e2e-dynamic # the whole suite on dynamic MIG (switches the cluster with make sim-mode, then back to static)
make e2e-managedpool # the pools the operator manages, on a cluster it installed (needs E2E_MANAGED_MODELS); fails unless every expected test passed
               # E2E_RESULT_FILE=<new file> keeps the pass for make release-check
make release-check # gate before a tag (see below); SKIP_CI=1 offline
```

While the suite runs, no assignment from outside it (a demo assignment, a leftover) may sit on the simulated second pool `gpu-b.example.com`: it has one card, and the scenarios that need it free fail at once, naming the claim that holds it.

`make release-check` is the gate before a tag. It fails, one line per reason, while an item of [docs/follow-ups.md](docs/follow-ups.md) rated above Low is open, while an entry of [docs/known-issues.md](docs/known-issues.md) or of the CHANGELOG "Known limits" rated above Low does not say it is accepted by the owner, when no completed `verify` run exists for the tree of the `dev` head (that workflow does not run on pushes to `dev`, so the run is found by tree, and a docs-only head needs a `workflow_dispatch` run), or, with `TAG_COMMIT=<sha> GATED_TREE=<tree id>`, when the commit to tag has another tree than the one the gates ran on, or when the test of the managed pools did not pass for it. `SKIP_CI=1` skips the CI check for an offline run. The checks need `git`, and the CI one needs `gh`; the item format that keeps `docs/follow-ups.md` parseable is written at the top of that file, and a unit test fails when the file stops following it.

A tag needs `make e2e-managedpool` on two clusters, on the image to be released. Run it on each with `E2E_RESULT_FILE=<new file outside the repository>`: only a whole pass writes the file, and only when the worktree has no changes and the operator, the controller and the portal run one image that was built from the same tree. The file is written only once the cluster was seen as the test must leave it, for which it waits up to 15 minutes: the minimum duration of the `OpenGPUaaS` (`1s`) in force again, the policy binding back, and the pool classes, DeviceClasses and namespaces of the test gone. It only looks, deletes nothing, and never replaces a file. The file does not say that the lab was recovered, stopped and released afterwards: that is checked by the person who runs it, and a result of a lab where it failed does not count. Then give both files and the digest of the image to the check: `MANAGEDPOOL_RESULTS=<file>,<file> RELEASE_IMAGE=sha256:<digest>`, beside `TAG_COMMIT` and `GATED_TREE`. It refuses a missing or incomplete result, another number of tests than the script lists, a cluster not named by its UID, the same cluster twice, another tree or image, and a result older than 14 days. Without `TAG_COMMIT` it says that the managed pools were not checked.

`make help` lists all targets. The image repository used by the project is `quay.io/fer_wissem/opengpuaas`.

## Licence

Apache License 2.0, see [LICENSE](LICENSE).
