# Release

<!-- part 189 -->
## Release a reservation

1. Open [My reservations](/namespaces) and find the reservation.
2. Press **Release...**. It opens a page that names the reservation, its namespace, its pool and size, lists the pods that use it, and says what happens: the GPU is freed, the pods using the claim lose it, and this cannot be undone. Press **Release** there, or **Cancel** to go back to the row.

The GPU goes back to the pool as soon as no pod uses it. While pods still use it, the reservation waits until the date shown as "Pods stopped on", 15 minutes after the release unless your administrator set another delay (the Release page gives the date), and the slice stays counted in your team's quota until then. Shortly before that date the reservation gets the warning event `PodsStopSoon`. On that date the platform stops them, each within its own termination grace period but never longer than the limit your administrator sets (10 minutes unless changed), counted from when the pod began to stop. Stop your pods first to release at once.

## After a release or an expiry: no new pods

Once a reservation is released or has expired, no new pod can use its claim. The pods already running keep the GPU until the "Pods stopped on" date. A new pod that names the claim is refused with "reservation <name> has ended; create a new reservation".

A Deployment, StatefulSet or Job that needs a new pod (a crash, a restart, a scale-up) does not make one. Its events show `FailedCreate` with that message; for a Deployment they are on its ReplicaSet (`oc get events --field-selector reason=FailedCreate`). Nothing restarts in a loop. A pod you delete, or that a node drain moves, before the stop date is not made again either.

What to do:

- Create a new reservation, then point the workload at its claim: change `resourceClaimName` in the pod template.
- Or, for an expired reservation, extend it before its deletion date. New pods start again once it shows Reserved, a few seconds later. A workload refused in between tries again by itself.
- Otherwise scale the workload down.
