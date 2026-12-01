# Phase 0: verify the DRA design assumptions

Phase 0 of the project checks, on a real cluster, the assumptions the GPU
portal design rests on before any controller code is written. Each script
covers one check from the list in section 11 of `docs/architecture.md`; the
script number is the check number.

## Prerequisites

- A cluster-admin kubeconfig in `KUBECONFIG` (the scripts take no flag).
- The simulated DRA driver is installed: DeviceClass and driver
  `gpu.example.com`, kubelet plugin DaemonSet
  `dra-example-driver-kubeletplugin` in namespace `dra-sim-driver`.
- `oc` 4.21 or later (it needs `oc patch --subresource`), bash and the usual
  coreutils, `awk`, `sed` and `grep`. `jq` is not needed.

Environment variables:

| Variable | Default | Meaning |
|---|---|---|
| `OC` | `oc` | oc binary |
| `DEVICE_CLASS` | `gpu.example.com` | DeviceClass used by every claim |
| `DRIVER_NAME` | `$DEVICE_CLASS` | driver name and attribute domain |
| `SIM_DRIVER_NS` | `dra-sim-driver` | namespace of the driver (script 05) |
| `PHASE0_LOG_DIR` | `/tmp` | where log files go |
| `MIN_HEADROOM` | `256Mi` | memory headroom threshold (script 07) |
| `NOTEBOOK_IMAGE` | RHOAI minimal Jupyter image pinned by digest | image for script 09 |
| `SKIP_NOTEBOOK` | unset | `1` skips script 09 |

## Running

```sh
export KUBECONFIG=/path/to/admin.kubeconfig
hack/phase0/08-shared-claim-and-release.sh   # one check
hack/phase0/run-all.sh                       # all checks, then a summary table
```

`run-all.sh` runs every `NN-*.sh` in numeric order, keeps going when one
fails, and ends with a table of PASS/FAIL/INFO/SKIP counts and log paths.
Its exit code is 0 only if every script exited 0.

Each script creates its own namespace `phase0-<name>`, labelled
`opengpuaas/test=true`. An EXIT trap deletes everything the script
created, including the cluster-scoped policy and binding of script 10. A
script first removes leftovers from an aborted run, so you can simply run it
again.

## Output and verdicts

One line per check on stdout, for example `PASS [8] client pod sees GPU_DEVICE env`.
The last line is `log: <path>`, a log file with every command, manifest and
object dump.

| Verdict | Meaning |
|---|---|
| `PASS` | The assumption holds. |
| `FAIL` | The assumption does not hold, or the experiment could not reach the point where it can be judged. The script exits 1. |
| `INFO` | A measurement or an observation with no pass criterion. It still feeds a design decision. |
| `SKIP` | The check was not run, for example `SKIP_NOTEBOOK=1`. |

## What each script proves

| Script | Check | Proves |
|---|---|---|
| `03-quota-per-deviceclass.sh` | 3 | A `ResourceQuota` on `gpu.example.com.deviceclass.resource.k8s.io/devices` (constant `ResourceClaimsPerClass` in Kubernetes) limits the number of GPU devices that claims in a namespace can request. Two 1-device claims under a limit of 2 are accepted, the third one is rejected with "exceeded quota". The INFO line shows that usage is charged when the claim is created, before any allocation. |
| `05-driver-runs.sh` | 5 | The simulated driver's kubelet plugin runs on OpenShift: its DaemonSet is fully ready, the SCC that admitted it is reported, it publishes ResourceSlices with partition and full devices, and the DeviceClass exists. This script is read-only. |
| `07-node-memory.sh` | 7 | The node has enough memory left for the test pods: it prints allocatable memory, the sum of requests and actual usage, and passes if allocatable minus requests is more than 256Mi. This script is read-only. |
| `08-shared-claim-and-release.sh` | 8, 11 | [8] One claim can be shared by a holder pod and a client pod: both appear in `reservedFor`, the client gets the device as `GPU_DEVICE_*` env. Deleting the client keeps the claim allocated. Deleting the last pod deallocates it. [11] A pod that lists the claim only in `spec.resourceClaims` keeps it reserved but gets no device injected. |
| `09-notebook-image.sh` | 9 | The RHOAI workbench image pulls and starts: pull time, image size, Jupyter ready line in the log, and memory use after 60s. |
| `10-vap-write-protection.sh` | 10 | A ValidatingAdmissionPolicy on `resourceclaims` and `resourceclaimtemplates` (CREATE/UPDATE/DELETE, namespaces labelled `opengpuaas/enabled=true`) denies users, cluster-admin included, and allows the portal controller's ServiceAccount. It does not break the scheduler, which adds a finalizer with a normal UPDATE. It does not break the resourceclaim controller, garbage collection or claim generation from templates. |
| `12-nonpod-reservation.sh` | 12 | A claim can stay allocated with no pod when a non-pod consumer (a `gpureservations.opengpuaas.example.com` reference) is in `status.reservedFor`. Pods can still join and leave. [12-b] shows whether such an entry can be written before the claim is allocated. |

## Conclusions the orchestrator must draw

- **Check 10, templates:** the policy must cover `resourceclaimtemplates` as
  well as `resourceclaims`. Claims generated from a template are created by
  `system:serviceaccount:kube-system:resource-claim-controller`. That identity
  has to be exempt for templates to work at all. As a result, anyone who can
  create or reference a template in a portal namespace would get GPU claims
  without going through the portal. The exemptions the policy needs are the
  portal controller's ServiceAccount, the group
  `system:serviceaccounts:kube-system` (resourceclaim controller, garbage
  collector, namespace controller), `system:kube-*` (the scheduler UPDATEs the
  claim to add the `resource.kubernetes.io/delete-protection` finalizer) and,
  optionally, `system:node:*`. Status writes go to the `status` subresource,
  which a rule on `resourceclaims` does not match.
- **Check 10, impersonation:** a request made with `--as` is authorized as the
  impersonated ServiceAccount, so that account needs RBAC on claims and
  templates. The script grants it a namespaced Role.
- **Check 12, release:** the resourceclaim controller never removes non-pod
  `reservedFor` entries. It deallocates a claim only when it removes the last
  entry itself, which only happens for pods. So when the portal controller
  removes its own entry and no pod is left, the claim stays allocated. The
  portal controller must either clear `status.allocation` in the same status
  update ([12-c] tests that this is accepted) or delete the claim. In addition,
  a claim that still has a non-pod entry keeps its finalizer when it is
  deleted, so the controller must remove its entry before deleting the claim.
  The script asserts this verified behaviour: `PASS [12] after removing our
  entry ... the resourceclaim controller does not deallocate for us`, then
  `PASS [12-c]`. A FAIL there means Kubernetes changed behaviour.
- **Check 12-b:** the API rejects `reservedFor` on a claim that has no
  `status.allocation` ("may not be specified when `allocated` is not set").
  The first allocation must therefore come from a pod (a short-lived
  allocation pod, per the architecture), or from the portal controller
  writing the allocation itself.
