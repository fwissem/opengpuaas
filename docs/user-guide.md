# User guide

This guide is for people who run workloads in an OpenShift namespace, want a GPU for them, and have never used OpenGPUaaS. Each task is a list of steps with the page to open. The portal shows this same text on its Help page. Pool names, sizes and limits below are examples: the Free GPUs page shows what your cluster offers.

## How to get GPU access

1. **Namespace.** A cluster administrator gives your namespace a team (its team label) and a GPU service level (its level label); a namespace without both gets no GPU. You also need the right to create pods in it. A namespace of yours that has no team yet is listed on [My reservations](/namespaces) with the chip **No team yet** and nothing else (a namespace that lost its team keeps its reservations listed there, with **Release...** only): ask a cluster administrator to give it a team, and it gets its quota table and its **Reserve a GPU** button.
2. **Pools and quota.** Your team may use the default pools, the pools its level opens and those granted to it, up to the quota set for the team; [My reservations](/namespaces) shows what is left. A pool switched off for your team is listed but cannot be chosen.
3. **Request.** On [Reserve a GPU](/assign), choose the namespace, the pool, a slice size (or a number of whole cards) and a duration. See what is free on [Free GPUs](/inventory).
4. **Use.** When the reservation is Reserved, name its claim in your pod (the page shows a snippet with your values):
   ```yaml
   spec:
     resourceClaims:
       - name: gpu
         resourceClaimName: gpur-<reservation name>
     containers:
       - name: main
         resources:
           claims:
             - name: gpu
   ```
5. **Extend or release.** On [My reservations](/namespaces), extend by whole days, up to your namespace's service level maximum, or release the GPU when you are done. An expired reservation's pods keep running until the date shown as "Pods stopped on" (a day after the end date unless your administrator set another delay); the reservation itself stays, and can be extended, until its deletion date, shown on the page too, when the GPU goes back to the pool. Until then its slice counts in your team's quota.
6. **Who to ask.** For a namespace's team or level, ask your cluster administrator; for a pool or a quota, ask your portal administrator.

The sections below explain each step in full.

## Find your way in the console

- **Dark by default.** The portal opens in a dark theme. Press **Switch to light theme** in the top bar to switch to light, and **Switch to dark theme** to go back. The choice is kept in this browser only, never on the server. Without JavaScript the pages stay dark.
- **The menu.** The side menu holds Free GPUs, My reservations, Reserve a GPU, Billing and Help, each with its icon. On a wide screen, the menu button at the top left folds the menu to its icons, and this browser remembers it. On a screen narrower than 1,200 pixels, the menu button opens the menu over the page.
- **Pages update by themselves.** Free GPUs and My reservations follow the cluster: when a slice is taken or freed, or one of your reservations changes, the page reloads on its own within about 10 seconds and keeps your place on it, so you never need to press Reload to see the latest figures. While you are typing in a field or have changed a form on the page, nothing reloads under your hands: a small bar at the top says **New figures: reload**, and the link reloads when you are ready. A tab in the background does not refresh until you come back to it, and a page left alone for 30 minutes stops asking until you reload it. While one of your reservations is being placed, released or waiting, My reservations says so and offers a **Pause updates** button (and **Resume updates**); after a reload it announces, for screen readers, that the reservations were updated. Without JavaScript the pages stay as they are until you reload them, as before, and My reservations shows a **Refresh** link and says that it does not refresh by itself.
- **Sizes and times.** Sizes read in GB (a GB is 2^30 bytes); `oc` and the API keep their own form, such as `20Gi`. Dates and times are in your browser's time zone, except on the charts, which say UTC.

## What you get

- **A slice or whole cards.** A GPU card is cut into slices of fixed sizes, for example 10 GB or 20 GB of GPU memory. You reserve one slice or, in a pool of whole cards, one or more whole cards on one node. The sizes come from the cards themselves: you choose one of them, never a size of your own.
- **From the pools of your namespace's level.** A pool holds every card of one model. Your namespace's service level (for example `default`, `gold` or `premium`) decides which pools it may use: every level opens the default pools, and a level also opens its own pools and those of every lower level. An administrator may also grant a pool to your team.
- **Inside your team's quota.** All the namespaces with the same team label form a team. The team has a quota per pool, in GB of GPU memory, shared by all its namespaces: what one namespace holds, the others cannot use.
- **For your namespace, not for you.** A reservation belongs to the namespace. Every pod in the namespace can use it.

## See what is free and what your team holds

1. Open [Free GPUs](/inventory). Four tiles open the page: **Cards** (with those unhealthy or in maintenance), **Free slices** (by size), **In use** (the share of card memory held) and **My team's limit** (one line for each of your teams, linked to its card on My reservations, with what it holds of its limit in each pool it may use). Without a team, the last tile is the **Largest free slice**.
2. Each pool card starts with the pool's name, then a grey line such as "2 cards, open at every access level" (the cards and who may use the pool: every access level, a level and above, or granted teams only), and a chip: "4 slices free" in green, "1 slice free" in amber, "Full" when every device is in use, or "No device detected" when the pool publishes none (for example while its card is in MIG mode). One chip per size follows, for example "20 GB slice: 2 of 4 free". The page says when it was updated and how old its figures may be.
3. Under it, each card has one line, for example "Card 1: 60 of 80 GB in use, 1 slice free", over a bar of blocks, one per slice, as wide as its size. A free slice is a dashed block, "20 GB free". A slice of your own team is in your team's colour with its name, "20 GB, team-a", and amber with "idle 2 d" while its GPU shows no activity. A slice of any other team is a grey block, "20 GB, in use": you never see another team's name or idleness. An unhealthy card or one in maintenance says so in words. The legend above the pools names the colours.
4. Open [My reservations](/namespaces). Each namespace shows its team, whether you can deploy there, and its longest duration ("Up to 30 days").
5. Under "Team limit", read for each pool what the team uses, its limit and what is left. The bar beside "Team used" is drawn against the limit: plain below 80 %, amber from 80 %, red at 100 % with the words "Limit reached. Release a reservation to reserve more."; a pool without a limit has no bar. "Lifetime used" and "Lifetime limit" are the part of the limit that reservations with no end date may hold.
6. Under the team, read the team's other namespaces and the GPU they hold, to see who uses the quota.

## Reserve a GPU

1. Open [Reserve a GPU](/assign).
2. Choose the namespace (when you have several, press **Use this namespace**).
3. Choose a line of the list, for example "A100 - 20 GB slice - 3 of 7 free - Pool: Training": every size of every pool open to your namespace, with how many are free. When the administrator set the pool to whole-card mode, choose the number of cards instead: it offers one line per number ("2 whole cards"): the cards of one request are on one node. A pool your namespace may not use, or with no card online, is a greyed line at the end that cannot be chosen, and the page says why.
4. Keep the duration in days the form proposes (3 days unless your administrator set another default), or enter another, up to the maximum the form shows and at least the minimum (10 minutes unless your administrator set another one). This makes a **Timed** reservation: it ends at its end date.
5. Leave **Request Lifetime** unticked, unless the work must run with no end date (see "Request Lifetime").
6. Optionally give it a name (lower-case letters, digits and `-`); otherwise one is made for you.
7. To use the GPU from OpenShift AI, open **More options** and tick **Use with OpenShift AI** (see below). The box is there only when your administrator opened a pool that you can take now.
8. Press **Reserve**. Where the pool has a price in a currency, a page first says what the reservation costs (see "What it will cost"); press **Reserve** there to go on. The page then says "Reservation <name> requested." with a link to it on My reservations, where it shows Waiting, then Ready once a GPU is held for it, usually within seconds. A request the cluster denies shows **Refused**, with the reason; **Failed** means something went wrong, for example a claim of the same name already exists.

If the request is refused, the page says why; see "What the messages mean".

### What it will cost

In a pool with a price in a currency, nothing is reserved until you have seen the cost, for example "About 25.92 EUR for 3 days, at today's price." It is what your team pays, and an estimate:

- The cost counts the hours you hold the GPU: release it earlier and it costs less. After the end date it still counts until you release it or it is deleted; the page says for how long that normally is. Where waiting for the GPU counts towards your days, the hours you wait cost nothing.
- A change of price that is already planned is counted, and the page names its date, in UTC. Time without a price yet is said apart and is not counted; amounts in two currencies are not added up.
- For a Lifetime you see the cost of one day, since it has no end date, and the day of the next planned change of price, or that a later price may apply. While no price is in force yet, you see the cost of the time you asked for.
- "The cost cannot be shown now" means that the price or your team's terms cannot be read, or that a price starts later and may apply by the time you hold the GPU. You can still reserve.

When the cost or what you asked for changes before you confirm, or you confirm more than an hour later, the page is shown again. **Cancel** leads back to the form with your choices. Adding days shows the cost of the days added in the same way. A pool without a price, or with cost units only, has no such page.

### Use it with OpenShift AI

With **Use with OpenShift AI** ticked, OpenShift AI offers your reservation as a hardware profile once it has its GPU. Open **History** under the reservation on My reservations: the line **OpenShift AI** names the hardware profile to choose for your workbench or model server, or says why it is not offered. The box names the pools it works with; in another pool the request is refused, so choose a size of one of them or clear the box. A reservation you already have can be marked with `oc -n my-namespace patch gpur my-gpu --type=merge -p '{"spec":{"openshiftAI":true}}'`, and unmarked with `false`.

**When the pool is full.** If no slice of the size you choose is free (or not that many whole cards on one node), the line of the size says "full" and how many reservations already wait for it, and you can still press **Reserve**: your reservation joins the waiting list of that pool and size. On My reservations it shows **Waiting** and its place, for example "Waiting, place 2". Among the reservations waiting for the same size, they are placed in the order they were made: yours gets the next free slice of its size once those ahead of it have theirs. In a pool of whole cards, a smaller request can go first when the cards free are too few for an older, larger one, unless the administrator set the pool to strict first come, first served: then your request waits behind an older, larger one even while a card is free, and says "Pool X serves its waiting list in strict order: an older request for N whole cards goes first". The place is best effort: it can move when a reservation made earlier comes back to the list. Whether your reservation's time runs while you wait depends on a setting of your cluster, and the page says which: "Waiting counts towards your reserved time." (its end date counts from when you made it, so a long wait uses part of its duration) or "Your reserved time starts when it gets a GPU." (its days count from its first GPU, the 0.3 default). Even with this setting, a request that has not held a GPU expires if it is still waiting after its requested duration. A reservation that held a GPU and waits again keeps the end it got then, and its time runs while it waits. The waiting list is never for quota: a request over your team's quota is refused, not queued, and the form refuses to join a list once your team's reservations and its requests already waiting for that size use its quota.

## Use it in a pod

The reservation holds a claim, a Kubernetes `ResourceClaim` named `gpur-` and the reservation's name. Your pod gets the GPU by naming that claim.

1. Open [My reservations](/namespaces) and wait until the reservation shows Reserved.
2. Under "Use it in a pod", press **Copy**. The snippet holds your claim name.
3. Add the lines to your pod, or to the pod template of your Deployment or Job: the claim under `spec.resourceClaims`, and its name under the container's `resources.claims`.
4. Create the pod in the same namespace. It starts on the node of the GPU. `oc -n my-namespace get gpur` shows that node in its **Node** column; the portal's API gives it as `node` in `/api/v1/namespaces/<namespace>/assignments`, with each pod that uses the reservation. A user sees the node of his own reservations and, in `/api/v1/inventory`, of the cards of the pools open to his team; the Free GPUs page does not show nodes.

Complete examples, a notebook pod among them, are in [Examples that use your reservation](#examples-that-use-your-reservation).

Pods may come and go: the GPU stays held for the whole reservation. Two pods that name the same claim share the same GPU. You cannot get a GPU any other way: a GPU `ResourceClaim` of your own, or a GPU asked for as a pod resource, is refused.

## Examples that use your reservation

Three ready-to-use pods for a reservation named `my-gpu` in `my-namespace`: a Jupyter notebook, a vLLM inference server and a Triton inference server. Each names the reservation's claim as the snippet does: under `spec.resourceClaims`, and by that entry's name under the container's `resources.claims`. Replace `my-gpu`, `my-namespace` and every value in `<...>`.

The images are not given: `<your-registry>` is the registry your cluster pulls from, which your administrator names. On a disconnected site an internet registry is not reachable, so the image must be mirrored there first. Pick an image built for a CUDA version no higher than the pool's: [Free GPUs](/inventory) shows it under each pool, as "Driver 580.65.6, CUDA 13.0.0". An image built for a newer CUDA may fail to run on the pool's driver.

The vLLM and Triton examples read their models from a `PersistentVolumeClaim` of your namespace, `my-models`, mounted at `/models`: on a disconnected site nothing is downloaded. Fill it once before: for example, run a pod without a GPU that mounts the claim and copy the model files into it with `oc cp`.

Each server listens inside the cluster only. To reach it from your machine, forward its port, for example `oc -n my-namespace port-forward pod/notebook 8888:8888`, then open `http://localhost:8888`. The notebook asks for a token: `oc -n my-namespace logs notebook` prints it.

A Jupyter notebook on port 8888. Reach it with `oc -n my-namespace port-forward pod/notebook 8888:8888`, as above:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: notebook
  namespace: my-namespace
spec:
  resourceClaims:
    - name: gpu
      resourceClaimName: gpur-my-gpu
  containers:
    - name: notebook
      image: <your-registry>/<jupyter-notebook-image>:<tag>
      ports:
        - containerPort: 8888
      resources:
        claims:
          - name: gpu
```

A vLLM server with its OpenAI-compatible API on port 8000. Reach it with `oc -n my-namespace port-forward pod/vllm 8000:8000`; `http://localhost:8000/v1/models` lists the model it serves:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: vllm
  namespace: my-namespace
spec:
  resourceClaims:
    - name: gpu
      resourceClaimName: gpur-my-gpu
  containers:
    - name: vllm
      image: <your-registry>/<vllm-openai-image>:<tag>
      args: ["--model", "/models/<model-directory>", "--port", "8000"]
      ports:
        - containerPort: 8000
      resources:
        claims:
          - name: gpu
      volumeMounts:
        - name: models
          mountPath: /models
  volumes:
    - name: models
      persistentVolumeClaim:
        claimName: my-models
```

A Triton server with HTTP on port 8000, gRPC on 8001 and metrics on 8002, serving the model repository in `/models`. Reach it with `oc -n my-namespace port-forward pod/triton 8000:8000`; `http://localhost:8000/v2/health/ready` answers 200 once the models are loaded:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: triton
  namespace: my-namespace
spec:
  resourceClaims:
    - name: gpu
      resourceClaimName: gpur-my-gpu
  containers:
    - name: triton
      image: <your-registry>/<tritonserver-image>:<tag>
      command: ["tritonserver", "--model-repository=/models"]
      ports:
        - containerPort: 8000
        - containerPort: 8001
        - containerPort: 8002
      resources:
        claims:
          - name: gpu
      volumeMounts:
        - name: models
          mountPath: /models
  volumes:
    - name: models
      persistentVolumeClaim:
        claimName: my-models
```

A slice holds part of a card's memory: pick a model that fits in the reserved size.

## Extend a reservation

1. Open [My reservations](/namespaces) and find the reservation.
2. Enter the number of days under **Days to add** and press **Add days**. Where the pool has a price in a currency, a page first says what the added days cost; press **Add days** there to go on.

The end date can move up to the maximum of your namespace's level. The maximum counts from your first GPU hold if the reservation started its duration there (the 0.3 default), otherwise from when the reservation was made. The "Ends in" chip appears when less than 3 days are left. An expired reservation can still be extended until its deletion date, also after its pods were stopped; you then start them again.

## Request Lifetime

A **Lifetime** reservation never expires. An administrator must approve it.

1. Ask for it when you reserve (tick **Request Lifetime** on Reserve a GPU), or later on My reservations (open **History** under a Timed reservation and press **Request Lifetime**).
2. The reservation shows **Lifetime requested, waiting for an administrator**: the request is awaiting approval. Until an administrator decides, it runs as a Timed reservation to its end date: nothing is lost by waiting.
3. Once approved, it stops expiring as soon as it fits your team's lifetime limit in the pool. While the limit is full, it keeps running as Timed. Active, it shows the **Lifetime** chip, no duration, and "Expires: never".
4. If it is refused, it keeps running as Timed to its end date, and the page shows the administrator's reason.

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

## Past reservations

Each namespace on [My reservations](/namespaces) whose reservations you may see ends with **Past reservations**, collapsed: the reservations of that namespace that ended this month or last month while it belonged to its team now, newest first, at most 20 (as in Billing, a namespace's reservations from another team are not shown). Each row gives the name, the pool and slice, when it started and ended, and how it ended: **Released** (by you, a teammate or an administrator), **Expired**, **Idle** (released for inactivity), **Reclaimed** (by an administrator, "Reclaim now") or **Deleted** (removed without the platform's release). Only a reservation that held a GPU is listed. Older reservations are in the exports of [Billing](/billing), as far back as your administrator keeps the billing records (13 months unless changed).

## What your team is billed

Open [Billing](/billing). Choose the month: the page shows what your team reserved, by namespace, pool, card model or kind, in GB-hours (also card-hours for reservations in a whole-card pool; a slice the size of a card counts in GB-hours only) and what it costs: in the currency of the prices, for example EUR, or in cost units, which are not money, where a price has no currency. Time holding a GPU is billed whether it is used or idle. GPU activity is shown beside the billed figures and is never billed. Hours without a price weight are shown as unpriced, not as zero. The exports (CSV or JSON) list every billable interval of the month; they hold only the namespaces whose reservations you may list. A month still running grows until it closes. The figures have 6 decimals, rounded half to even; the exports give times in UTC (RFC 3339) and the price weight of each row; a file holds at most 50 000 rows.

A card that becomes unhealthy during your reservation is normally not billed until it is healthy again (the 0.3 default). The message on your reservation then says so, and your end date does not change. Of a reservation of several whole cards only the unhealthy ones are not billed, and the export shows the number of cards that were billed. A card that was already unhealthy when you got it is billed until it has recovered once. An administrator can switch this pause off; a reservation whose billing has paused once still pauses at later faults. If the message says that Kubernetes evicts your pods, release the reservation and reserve again: its healthy cards are still billed.

## Card chips on your reservations

- **Card unhealthy**: the driver reports the card of your reservation faulty, or no longer publishes it. The reservation keeps its GPU and end date; it cannot be extended or renewed while the card is unhealthy. An unhealthy card is normally not billed until it is healthy again (the 0.3 default); the message on your reservation then says so. Reserve again for a healthy card and release the old reservation.
- **Maintenance <date>**: an administrator put the card of your reservation in maintenance from that date. The reservation keeps running, but its end date cannot go past the date. Release it before then or reserve again on another card. **In maintenance** means the date has passed and the reservation still runs.

## Idle release

A Timed reservation whose GPU shows no activity for a while (4 hours unless your administrator changed it) is marked **Idle**, for you and for the administrators.

1. If it stays idle, the page shows the date it will be released, some time before that date (a day, or less when the delay is short). This is the warning.
2. Use the GPU again, or release the reservation yourself. Using the GPU withdraws the release.
3. Otherwise, on that date, the reservation is released: its pods are stopped and the GPU goes back to the pool.

A Lifetime reservation is never released for being idle. While the activity cannot be measured, nothing is flagged or released.

## Read your usage charts

Each reservation that holds a GPU has a **Usage** block on [My reservations](/namespaces). The portal draws the charts itself, from the history the platform keeps for each reservation. They need no JavaScript.

1. **GPU memory used**, in GB, against the reserved size, drawn as a line "Reserved 20 GB".
2. **GPU use**, in percent. The line "Below 1 % counts as no activity" marks what the platform calls idle: time under it counts toward the idle flag.
3. **GPU power draw**, in watts, only for whole cards and only where the cluster's monitoring gives it.
4. The marks on the time axis: **Flagged idle** when the reservation was flagged idle; **Release** when a release for inactivity is scheduled; otherwise **Ends** at the end date, and **Deleted** at the deletion date of an expired reservation.
5. Beside the charts: the peak memory, the peak and average GPU use, and the last activity.
6. **Last 24 hours** and **Last 14 days** switch every chart of the page. The 24 hours are in 5-minute steps by default, the 14 days by the hour. Each reservation's row also has a small line of its GPU use over the last 24 hours.
7. **Show as table** opens the same figures as a table, for a screen reader or to copy them.

A new reservation reads "No measurements yet. The first is expected at" and a time; once that time has passed without a reading, "Nothing measured yet. Nothing is released meanwhile." A reservation that no pod uses yet reads "No pod uses this reservation yet, so there is nothing to measure." "Usage is not measured on this cluster." means the cluster has no activity source: nothing is flagged idle there. A gap in a line is a time without a reading. The charts show your own namespaces' reservations only.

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

## Sign in and sign out

- Open the portal address your administrator gave you. The browser goes through the OpenShift login and back. A session lasts up to 8 hours.
- To sign out, press **Sign out** next to your name and confirm on the page that opens. The next sign-in asks for your password again. Signing out of the portal does not sign you out of the OpenShift console or of `oc`.
- On a shared computer, close the browser when you are done.

The links in this guide lead to the portal's pages when you read it in the portal.

### Notices on My reservations

My reservations shows recent notices for namespaces where you can list reservations. A notice may warn that a reservation will expire soon or tell you that a waiting request became reserved. Notices are off until an administrator turns them on. They appear in the portal even without a webhook. The ten newest are shown. The Notices list is not a full history.
