# FAQ and troubleshooting

<!-- part 216 -->
## Card chips on your reservations

- **Card unhealthy**: the driver reports the card of your reservation faulty, or no longer publishes it. The reservation keeps its GPU and end date; it cannot be extended or renewed while the card is unhealthy. An unhealthy card is normally not billed until it is healthy again (the 0.3 default); the message on your reservation then says so. Reserve again for a healthy card and release the old reservation.
- **Maintenance <date>**: an administrator put the card of your reservation in maintenance from that date. The reservation keeps running, but its end date cannot go past the date. Release it before then or reserve again on another card. **In maintenance** means the date has passed and the reservation still runs.

<!-- part 245 -->
## What the messages mean

Each message names the namespace, the team or the pool it is about.

- **"has no team"**: the namespace has no team label, so it gets no GPU. Ask your cluster administrator to set it; you cannot set it yourself.
- **"has no GPU service level"**: the namespace has a team but no level, or a level the cluster does not know. Ask your cluster administrator to set the level label.
- **"Pool X is full, contact the administrator."**: no slice of that size, or not that many whole cards on one node, is free now. The reservation waits on the waiting list, and the message ends with its place (see "When the pool is full"). Wait, choose another size or pool, release one of your own reservations, or ask your portal administrator.
- **"is over its GPU quota"**: your team already holds its quota in that pool. The message gives what the team holds, its limit, the breakdown per namespace and what your request would bring it to. Nothing is queued for quota: release a reservation of the team, or ask your portal administrator to raise the quota, then request again.
- **"is held by reservations whose device is no longer published"**: your team is over its quota only because of reservations whose GPU is gone (their node was replaced, or the card was re-cut or failed); they still count until they are deleted or expire. The request form still refuses a request over quota while they count. A request that reaches the platform in this state waits, and may go ahead by itself once they no longer hold the quota; no order among waiting requests is promised. Delete your own reservations the message names (on My reservations they show that their device is no longer published) to free it now; those of other namespaces of the team are only counted, and their owners can delete them.
- **"does not offer"**: the size is not one the pool offers. The message lists the sizes and the nearest larger one; choose one of them.
- **"opens at level"**: the pool needs a higher level than your namespace has. See "Who to ask for a higher level".
- **"is not open to team"**: the pool is switched off for your team, or not granted to it. Ask your portal administrator.
- **"reservation X has ended; create a new reservation"**: the pod names the claim of a reservation that was released or has expired. See "After a release or an expiry: no new pods".

## Who to ask for a higher level

Your namespace's level, like its team, is a label on the namespace that only a cluster administrator can set.

1. Find your namespace's level on [My reservations](/namespaces).
2. Find the pool you need on [Free GPUs](/inventory).
3. Ask your cluster administrator to raise the level of the namespace, naming the namespace and the pool. For a pool or a quota of your team, ask your portal administrator.

## Use `oc` instead of the portal

A reservation is a `GPUReservation` object (short name `gpur`) in your namespace. With the `edit` or `admin` role there you can create, change and delete it, which suits GitOps. In a pool of whole cards, set `cards` instead of `memory`.

```yaml
apiVersion: opengpuaas.io/v1alpha1
kind: GPUReservation
metadata:
  name: my-gpu
  namespace: my-namespace
spec:
  pool: gpu-a.example.com
  memory: 20Gi
  duration: 72h
```

```sh
oc apply -f reservation.yaml
oc -n my-namespace get gpur
oc -n my-namespace get gpur my-gpu -o yaml
oc -n my-namespace delete gpur my-gpu
```

To request Lifetime, add `kind: Lifetime` and `requester: <your user name>` (what `oc whoami` prints) under `spec` when you create the reservation. No administrator can decide on a reservation that names no requester, and the name cannot be added later.

The reservation's status conditions and the namespace's events carry the same messages as the portal. Look at the reason first: `oc -n my-namespace get gpur my-gpu -o jsonpath='{.status.conditions}'`. Besides the messages above, you may see:

| Reason | Meaning and what to do |
|---|---|
| `Queued` | Another request for the same pool is being placed. Requests of a pool are placed one at a time, in creation order; yours waits its turn. The message and the event give your position and name the request ahead only when it is in your own namespace; one in another namespace of your team is called "a reservation of namespace <name> of your team", and one of another team "a reservation of another team", for example "waiting for the placement of a reservation of another team in pool gpu-a.example.com to finish (position 2)". Another team's namespace and reservation names are never shown. |
| `WaitingForAllocation` | The claim exists and the scheduler has not given it a GPU yet. Normally brief. |
| `Unschedulable` | No GPU matches, or the short-lived pod that makes the scheduler place the claim could not be scheduled. Tell an administrator if it lasts. |
| `PodRejected` | The cluster refused that short-lived pod, often because the namespace's CPU or memory quota leaves no room for a pod of a few MB. Leave room for it, or ask an administrator. |
| `NameConflict` | An object with the claim's name exists and does not belong to the reservation. Rename the reservation or remove the other object. |
| `ClaimInUse` | The reservation is being released but pods still use its claim. Stop them; the message gives the date when they are stopped for you. |
| `StopSoon` | Condition `PodsStopWarning`: the pods still using the claim are stopped on the date the message gives (event `PodsStopSoon`, given once). Stop them first, or extend an expired reservation, to keep control. |
| `StoppingPods` | The reservation's stop date has passed and its pods are being stopped, each within its own termination grace period, at most the administrator's limit (10 minutes unless changed). Nothing to do. |

## What the statuses mean

- **Pending** or **Queued**: the request is waiting for a GPU.
- **Waiting** (on the waiting list): the reservation is on the waiting list, at the place shown, because the pool has no free GPU of the size, or the free one goes to an older request first (an older reservation that fits, or, in a pool that serves its list in strict order, an older whole-card request, even one that does not fit yet). The status line says which.
- **Reserved**: a GPU is held for the reservation; your pods can use it.
- **Expired**: the end date has passed. Its pods keep running until the "Pods stopped on" date, and the reservation stays, counted in your team's quota, until its deletion date; both are shown on the page. Extend it before the deletion date to keep it.
- **Releasing**: the reservation was released or deleted, and the GPU goes back to the pool once no pod uses it.
- **Failed**: the request was refused; the status line says why. Release it and make a new request.
