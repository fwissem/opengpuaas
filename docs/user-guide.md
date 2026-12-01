# User guide

This guide is for people who deploy workloads in an OpenShift namespace and want a GPU slice for it. It explains how to log in, request a slice in the portal or with `oc`, use it from a pod, renew and release it, what happens at expiry, and what each status reason means. Pool names, sizes and limits below are examples; the Inventory page shows what your cluster offers.

## Before you start

- Your namespace must be opted in by a portal administrator or a cluster administrator (it carries the label `gaas/enabled=true`), and it needs a GPU quota for the pool you want. Without a quota the pool is not available to the namespace (reason `NoPoolAccess`).
- You need the right to create pods in the namespace. Anyone with the `edit` or `admin` role there can request a GPU; the `view` role can see assignments but not change them.
- A slice belongs to the namespace, not to you. Every pod in the namespace can use it, and two pods that reference the same claim share the same slice.

## If you have no namespace

My namespaces and Assign then say that no namespace you can deploy to is enabled for GPU assignments. A portal administrator or cluster administrator must enable the namespace and give it a GPU quota for at least one pool (portal administrators do both from the Admin view). Meanwhile the Inventory shows what the cluster offers, and the Help page ("How to get GPU access") summarises the steps.

## Log in

Open the portal address your administrator gave you. The browser sends you to the OpenShift login and back. The session lasts up to 8 hours. If the portal cannot use your OpenShift session (it expired, was revoked, or belongs to an earlier installation), the browser is sent through sign-out to a fresh login; if that happens twice within two minutes, a page explains it with a "Sign in again" link. Programs calling `/api/` get a plain 401 instead.

To sign out, press **Sign out** next to your name in the page header. The portal clears its own cookies and stops accepting your session's access token, the login proxy ends its session, and you land on the OpenShift login page, which asks for your password before you can sign in again. On a shared computer, close the browser when you are done. Signing out of the portal does not sign you out of the OpenShift console or of `oc`. The access token itself stays valid on the cluster until it expires (8 hours at most); the portal refuses it, but each portal replica keeps its own list of signed-out tokens, in memory, so a restarted replica, or another one, would accept it again until then.

## The pages

- **Inventory** (`/inventory`): the pools, card models, slice sizes and how many are free, for every logged-in user. It never shows namespace or assignment names. The figures refresh every few seconds at most.
- **My namespaces** (`/namespaces`): the opted-in namespaces where you can at least list pods. For each, the longest duration allowed, your GPU quota per pool (used and allowed), and the assignments with their status. A namespace where you may only list pods is read-only; a namespace where you may do neither is not shown.
- **Assign** (`/assign`): the request form.
- **Help** (`/help`): a one-screen summary of how GPU access works: who enables a namespace, quotas per pool, requesting, using the claim, renewing and releasing, and whom to ask. When the administrator sets `--docs-url` it links to the full guide; otherwise the guide ships with the release as `docs/user-guide.md`.
- **Admin** (`/admin` and the pages under it): only for holders of the `gaas-admin` role. Everyone else gets "not found". See the admin guide.

## When the portal refuses

A page or form the portal refuses shows a page with a short title, one sentence that says why and what to do, and a link back. For example: you may not do this in the namespace; the namespace is not enabled for GPU assignments; the page was open too long or your session changed (reload and try again); too many changes in a short time (wait a minute); the cluster did not answer (try again in a moment). "There is nothing here, or you may not see it" is the same page whether the object does not exist or is hidden from you. Programs calling `/api/` get the same status code with a short plain body.

## Request a slice

On Assign, choose:

1. **Namespace**: one of your writable namespaces.
2. **Pool**: one card model. A pool is disabled, with the reason, when the namespace has no quota for it.
3. **Size**: one of the sizes the pool offers, with the number free now. A size that is not free is still accepted; the assignment waits for a release (reason `NoCapacity`).
4. **Duration**: for example `24h` or `72h`. The form proposes a default and shows the longest the namespace allows (the cluster maximum, or the namespace's own shorter limit).
5. **Name**: optional. If empty, the portal generates `gpu-` and eight characters.

When you submit, the portal re-checks your rights without any cache: you must be able to create pods in the namespace and create `GPUAssignment` objects there, and the namespace must still be opted in. It then creates a `GPUAssignment` in the namespace, with your user name as requester, and shows My namespaces. It never touches claims or pods. A request is limited to 10 writes per minute per user (all writes together, including renew and release).

## What the statuses mean

Each assignment shows a **phase** and, in the status line, the **reason** of its `Reserved` condition.

| Phase | Meaning |
|---|---|
| `Pending` | The claim exists, or the request is waiting. No device is reserved yet. |
| `Reserved` | A device is allocated and reserved for the assignment. The page shows the claim name, device, card and expiry. |
| `Expired` | The duration has elapsed. The assignment is flagged and keeps running until its deletion date, three days later by default (see "Expiry"). |
| `Releasing` | The assignment is deleted and its claim is being released. |
| `Failed` | The controller refused the request (reasons `Rejected`, `UnknownPool`, `UnknownSize`, `NoPoolAccess`, `NameConflict`). |

Reasons you may see, and what to do (details in "Troubleshooting"): `Allocated`, `Reserved`, `WaitingForAllocation`, `Queued`, `NoCapacity`, `QuotaExceeded`, `NoPoolAccess`, `UnknownPool`, `UnknownSize`, `Unschedulable`, `Rejected`, `NamespaceDisabled`, `MarkingTooLarge`, `DeviceClassNotFound`, `NameConflict`, `PodRejected`, `ClaimInUse`, `StoppingPods`, `WaitingForClaimDeletion`, and the moving outcomes `ReservationMoving`, `ReservationMoved`, `MoveAbandoned`, `MoveFailed`.

The status also records `status.consumers` (pods using the claim), `status.deleteAfter` (the deletion date of an expired assignment, or the stop date of a released one whose pods still use its claim) and the conditions `Reserved`, `Expired`, `Released`, `NamespaceEnabled` and `Moving`.

## Use the slice from a pod

Reference the claim by name. The page shows this snippet under "Use it in a pod", with your namespace and claim filled in:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: gpu-workload
  namespace: my-namespace
spec:
  resourceClaims:
    - name: gpu
      resourceClaimName: gpua-my-assignment
  containers:
    - name: main
      image: <your image>
      resources:
        claims:
          - name: gpu
```

The claim is named `gpua-<assignment name>` (shortened with a hash when long). It stays allocated for the whole assignment, so your pods can come and go without losing the slice. You cannot create GPU `ResourceClaim` or `ResourceClaimTemplate` objects yourself, and you cannot request a GPU as an extended resource: admission refuses them. Always go through a `GPUAssignment`.

The claim must be allocated before the pod can run: wait for phase `Reserved`.

## Renew and release

On My namespaces each assignment you may change has a Renew box and a Release button. The portal checks the exact right on every write, without a cache, so it never lets you do what `oc` would refuse you:

| Action | Rights checked | Also |
|---|---|---|
| Request | create pods in the namespace, and create `GPUAssignment` there | namespace opted in |
| Renew | create pods in the namespace, and patch that assignment | namespace opted in |
| Release | create pods in the namespace, and delete that assignment | works after an opt-out |

- **Renew**: enter a new duration (counted from the assignment's creation, not from now) and press Renew. It is limited by the same maximum as a new request. It is refused for an assignment that is being released, one that `Failed` (release it and request a new one), and one in a namespace that is no longer opted in. Renewing an expired assignment clears the expired flag. Renewal is also changing `spec.duration` with `oc`.
- **Release**: deletes the assignment; the controller removes its reservation and the claim, and the driver frees the slice. If pods use the assignment (the Pods count is above zero) the button leads to a confirmation page that lists the pods; press "Release it" to go on, or "Keep it". A pod that starts using the slice while you decide also leads to the confirmation. The claim is kept, with reason `ClaimInUse`, while pods still use it; stop the pods to let the release finish. If they still run at the stop date, the controller stops them (see "Expiry"). The stop date is set when the release starts waiting for your pods and does not change afterwards: an expired assignment keeps its deletion date; any other gets the later of its expiry plus the grace and the release plus the grace (with the default grace, three days after the expiry). My namespaces shows it as "Pods stopped on", and the `ClaimInUse` message names it.
- **A page that is out of date does nothing.** The forms carry hidden fields naming the assignment you saw: its identity (UID) and, for a renewal, its generation. If the assignment was changed, or released and requested again under the same name, the portal answers "Changed since you looked" and writes nothing. Open My namespaces again and retry.
- A renewal or release done through the portal leaves a Normal event on the assignment: `PortalRenewed` ("Renewed by <you> through the portal: duration ...") or `PortalReleased`. Administrators who act for you leave `AdminRenewed` or `AdminDeleted` with their name. Everyone who can read events in the namespace sees them (`oc get events`). Deleting or editing with `oc` records no such event; the audit record is the portal's log and the cluster's API audit log.

## Expiry

The expiry date is `creation time + spec.duration`, bounded by the cluster maximum and the namespace's maximum, and recomputed on every change. The deletion date is the expiry plus a grace the administrator sets (`--expiry-grace` of the controller, three days by default, at most 30 days; zero deletes at expiry), and never less than that grace after the date was first shown. Once shown, the date only moves later: a shorter duration, a lower namespace or cluster maximum, or a lower grace never brings it closer. A higher grace moves it later.

- **At the expiry date** the controller sets the phase to `Expired`, the `Expired` condition to true (reason `DurationElapsed`, with the deletion date in its message), `status.deleteAfter` to the deletion date (the controller acts on it only after it has been stored and shown), and records an `Expired` event that says when the assignment will be deleted. The portal shows an "expired" badge, the line "Will be deleted on" and a banner ("Unless it is renewed, it will be deleted on ...: the controller then stops the pods that still use its claim and releases the GPU"). An assignment shows "expiring" in its last hour.
- **Between the expiry and the deletion date nothing is deleted.** The claim, the reservation and your pods stay as they are, and the assignment can still be renewed (where you may change it and the namespace is still opted in), which returns it to `Reserved` (the `Expired` condition turns false with reason `Renewed`, `status.deleteAfter` is cleared) with the claim untouched.
- **At the deletion date** the controller deletes the assignment (event `DeletedAfterExpiry`). It then stops the pods that use the claim: every pod the claim lists as a consumer (`status.reservedFor`, the pods that hold the device) is deleted once, with its own `terminationGracePeriodSeconds` (never forced), and gets a Normal event `PodStopped`; the assignment gets one `PodStopped` event per pod, naming it. When the claim carries the scheduler's delete-protection finalizer (`resource.kubernetes.io/delete-protection`, which the scheduler adds when it allocates a claim), the claim is marked for deletion first, so no new pod can start with it; it stays allocated until the stopped pods are gone. Without that finalizer the claim is not deleted before its pods are gone (a claim deleted under running pods would free a device still in use), so a new pod can still be given it: a replacement made by the owner of a stopped pod may take the claim, and is stopped in turn, until no pod uses the claim and it is released. The controller logs a warning in that case. While the pods terminate the assignment is `Releasing` with reason `StoppingPods`. Once no pod uses the claim, the controller removes its reservation, the claim goes, the driver frees the slice and the assignment disappears.
- **Pods made by a controller** (a Deployment's ReplicaSet, a Job, a StatefulSet) are stopped the same way and their owner is left alone: it makes a replacement pod, which stays `Pending` because the claim is being deleted and then gone (see above for a claim without the delete-protection finalizer). The `PodStopped` event names the owner. Scale the workload down, or point it at a new assignment's claim.
- Pods that do not use the claim, and pods that only reference it but never started with it, are not touched.

Do not rely on an expired assignment lasting; renew it or release it before its deletion date.

If the namespace is opted out while you hold assignments, they keep running until they expire and cannot be renewed (condition `NamespaceEnabled` false, reason `NamespaceDisabled`); you can still release them. They are deleted at their deletion date like any other, and their pods stopped.

## Use `oc` instead of the portal

The `GPUAssignment` resource is `gpuassignments.gaas.dra-gpu-portal.io`, short name `gpua`. With `edit` or `admin` in the namespace you can create, change and delete it; with `view` you can read it. This suits GitOps.

```yaml
apiVersion: gaas.dra-gpu-portal.io/v1alpha1
kind: GPUAssignment
metadata:
  name: my-assignment
  namespace: my-namespace
spec:
  pool: gpu-a.example.com   # required, immutable: a DeviceClass name offered as a pool
  memory: 20Gi              # required, immutable: a size the pool offers
  duration: 72h             # required, positive; change it to renew or shorten
  requester: alice          # optional; must be your own user name, or empty
```

| Field | Rules |
|---|---|
| `spec.pool` | Required. Immutable. Must be a pool the cluster offers. |
| `spec.memory` | Required. Immutable. A size the pool publishes, compared as a quantity (`20Gi`). |
| `spec.duration` | Required. Positive. At most the namespace's maximum. May be edited to renew. |
| `spec.requester` | Optional. Your own user name or empty; the portal sets it for portal requests. It cannot be changed afterwards. |

You cannot write `status` (it belongs to the controller) or remove the controller's finalizer `gaas.dra-gpu-portal.io/release`.

```sh
oc apply -f assignment.yaml
oc -n my-namespace get gpua                       # phase, pool, memory, device, expiry
oc -n my-namespace get gpua my-assignment -o yaml # conditions and reasons
oc -n my-namespace get events --field-selector involvedObject.name=my-assignment
oc -n my-namespace patch gpua my-assignment --type=merge -p '{"spec":{"duration":"120h"}}'   # renew
oc -n my-namespace delete gpua my-assignment      # release
```

Admission gives a plain message when it refuses a request: the namespace is not enabled, the duration is invalid or too long, the pool is not offered, or the size is not one the pool offers (the message names the sizes and the nearest larger one).

## Troubleshooting

Look at the reason first: `oc get gpua <name> -o jsonpath='{.status.conditions}'`, or the status line in the portal. Events (`Rejected`, `QuotaExceeded`, `NoCapacity`, `Unschedulable`, and so on) carry the same text.

| Reason | Meaning and what to do |
|---|---|
| `UnknownPool` | `spec.pool` is not one of the pools. The message lists the pools. Create a new assignment with a listed pool (the field is immutable). |
| `UnknownSize` | No device of the pool has that size. The message lists the sizes and the nearest larger one. Create a new assignment with an offered size. |
| `NoCapacity` | The size exists but none is free now. The assignment waits and retries (every 30 seconds, and when slices or claims change). Wait, ask for a smaller size, or release another assignment. |
| `NoPoolAccess` | The namespace has no GPU quota for the pool. Ask an administrator to create a `ResourceQuota` for it. |
| `QuotaExceeded` | The namespace's quota for the pool is used up. The assignment waits until a device is released. Release one, or ask for a larger quota. The message can also say the quota is still being computed. |
| `Queued` | Another request for the same pool is being placed. Requests of a pool are placed one at a time, in creation order, and yours waits its turn. A request that holds the pool longer than the timeout (five minutes by default) stops holding it. |
| `WaitingForAllocation` | The claim exists and the scheduler has not allocated a device yet. Normally brief. |
| `Unschedulable` | No device matches, or the short-lived allocation pod could not be scheduled for about two minutes. Check that the pool has free capacity and that nodes are healthy; tell an administrator if it persists. |
| `PodRejected` | The API server refused the allocation pod, often because the namespace's CPU or memory quota or LimitRange refuses a small pod. Leave room for a pod of a few MB, or ask an administrator. |
| `Rejected` | The controller refused the request: the namespace is not opted in, or the duration is above the cluster maximum. The message says which. |
| `NamespaceDisabled` | The namespace lost its opt-in label. Existing assignments run to expiry and cannot be renewed; new ones are refused. Ask an administrator to re-enable it. |
| `MarkingTooLarge` | The cards reserved for whole-card use are too many to exclude in one claim, so no claim is created. An administrator must shorten the list. |
| `DeviceClassNotFound` | The pool's DeviceClass does not exist. An administrator must fix the pool. |
| `NameConflict` | An object with the claim or allocation pod name exists and is not controlled by the assignment (for example a claim you made earlier). Rename the assignment or remove the other object. |
| `ClaimInUse` | The assignment is deleted but pods still use its claim. Stop those pods. The message gives the stop date (`status.deleteAfter`, "Pods stopped on" in the portal): if they still run then, the controller stops them itself. |
| `StoppingPods` | The assignment's deletion or stop date has passed and the controller is stopping the pods that use its claim (each within its own termination grace period). The message lists them. Nothing to do; the release finishes once they are gone. |
| `ReservationMoving` | The controller is moving a reservation that no pod uses to a fuller card, to free whole cards. The claim is deleted and made again under the same name; the phase stays `Reserved`. Do not start pods that use it meanwhile. |
| `ReservationMoved` | The last move ended with the reservation on the new card. Nothing to do. |
| `MoveAbandoned` | The move was given up before the claim was released, for example because a pod started to use it. The reservation is untouched. |
| `MoveFailed` | The claim was released for a move but the new claim could not be reserved. The assignment follows the normal path and its `Reserved` condition says why it waits. A warning event is recorded. |

A moving reservation has no consumers by definition: the controller moves a reservation only when no pod uses it, and checks again just before the move. A pod that starts to use the claim makes the move fail safely and leaves the claim alone.
