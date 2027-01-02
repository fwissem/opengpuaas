# Pools and sizes

<!-- part 5 -->
## How the platform works

### Pools, cards and slices

- A **card** is one GPU in a node of the cluster.
- A **pool** groups every card of one model, whatever node it is on. Users choose a pool, never a node or a card.
- A **slice** is a part of a card with its own memory, cut by the card's MIG feature (for example 10 GB or 20 GB). Users reserve a slice of a size the pool offers, or, in a pool of cards without MIG, one or more whole cards on one node.
- The sizes come only from what the GPU driver publishes for the cards. The platform never computes a size or a fit from free memory.

### Static MIG and Dynamic MIG

- **Static MIG** is the default. Each card is cut into a fixed layout of slices outside the product (the administrator's MIG tooling, then a restart of the driver's plugin). A pool offers exactly the sizes that are cut. A slice is free when no reservation holds it. When no slice of the size asked for is free, the user reads "Pool X is full, contact the administrator." with the place on the waiting list
- **Dynamic MIG**, where the driver cuts slices on demand, is a Technology Preview, not for production.
- One mode applies to the whole cluster. A cluster administrator switches it from the **Settings** page and changes the driver to match; see [Change the MIG mode](../admin-guide.md#change-the-mig-mode).
- The Pools page shows each pool's detected mode and each card's fixed layout, slice by slice. When the cards publish another mode than the one set, the pool shows a mode mismatch and new reservations there wait; nothing running is touched.

<!-- part 241 tight -->
## Pools and sizes

A pool groups cards of one model, on every node or on the nodes you choose. For Kubernetes it is a `DeviceClass` that selects one product name. Cards with the same model but different memory are different pools.

There are two kinds. A **managed pool** has a `GPUPoolClass`: a cluster administrator creates it in the portal or from Git, and the operator makes its `DeviceClass` and its protection. It needs an installation with the operator. A **pool made by hand** has a `DeviceClass` that a cluster administrator applied; both kinds of installation can have one.

- The pools are listed in `--pools` of the controller and of the portal (the same comma-separated DeviceClass names) and in the allowlists of the write-protection policies. The operator writes these lists itself. A `GPUReservation` naming another pool is refused with "pool X is not offered" and the list of pools.
- The controller creates the `GPUPool` object, the settings, of each pool. The portal changes them on the Pools page.
- **Adding a pool, with the operator.** See "Create, change and delete a pool in the portal" below.
- **Adding a pool, with Kustomize.** The Pools page lists, under "Card models without a pool", the card models the driver publishes that no pool selects, with the manifests to apply. A cluster administrator applies the DeviceClass, the `--pools` of the controller and the portal and the allowlists of the write-protection policies together, so that the new pool is protected from its first second (see the install guide).
- **Removing a pool made by hand.** First disable the pool on the **Pools** page: it then takes no new reservation and no renewal. Release its reservations, or let them end. Check that no reservation of the pool and no `ResourceClaim` of its DeviceClass is left in any namespace. Then delete its DeviceClass or, if the GPU driver's installation makes it, switch it off there. Check that `oc get deviceclass <name>` no longer finds it. A class that must stay becomes a protected class in the same change (see "Protected classes"). Only then take the pool out of the lists above. Last, run the preflight. The claims that the controller made for a removed pool stay protected, but the pool is no longer on the pages.
- Every DeviceClass of the GPU driver must be a pool, a protected class (see "Protected classes"), or be disabled in the driver's installation: the write protection covers only the pools and the protected classes. The controller logs a warning at start for a class that selects a pool driver's devices without being either.
- Device attributes: `--product-attribute` (default `productName`, recorded in `status.model`), `--card-attribute` (default `parentUUID`, recorded in `status.card`), and for static MIG `--type-attribute` (default `type`: `gpu` for a whole card, `mig` for a slice) and `--parent-attribute` (default `parentUUID`, the card of a slice). The controller and the portal take the same values.
- **Driver and CUDA versions come from the driver.** Each device's `--driver-version-attribute` (default `driverVersion`) and `--cuda-version-attribute` (default `cudaDriverVersion`), the NVIDIA DRA driver's names, give one value per pool, or "mixed" with the list, in `status.driverVersion` and `status.cudaVersion` of its `GPUPool` and on Free GPUs and Pools; never typed by hand, never used for placement. The controller and the portal take the same values; on an operator install set them in `OpenGPUaaS.spec.attributes.driverVersion` and `.cudaVersion`.
- **Sizes are never configured.** The controller reads each pool's devices from the driver's `ResourceSlice` objects and writes the sizes the pool offers, smallest first, into the status of its `GPUPool`. It refreshes them when the slices change (at most every 2 seconds) and at least every 10 minutes. Admission refuses a size the pool does not offer, naming the sizes and the nearest larger one.

## Create, change and delete a pool in the portal

This needs an installation with the operator. Creating a pool, changing its nodes and deleting it need a cluster administrator: the portal writes with that person's own rights. Every portal administrator can set prices, open and close: the portal writes these settings with its own account. If the page says "Sign out and sign in again to create a pool, change its nodes or delete it", do that once: your session does not carry the right for pools.

### Create a pool

1. On **Pools and cards**, choose **Create a pool** and pick the card model. **Advanced** holds the nodes (every node with the card, or only those you tick) and the technical name. The technical name is fixed. Once the operator has accepted the pool, no other pool can ever have this name, also after the pool is deleted.
2. Press **Check**. The next page says what will happen. It also shows the pool as a file for Git: use the file or the button, not both.
3. Press **Create pool**. The preparation takes about five minutes. New requests and changes in every pool wait a moment meanwhile; what runs is not touched.
4. The pool starts closed: nobody can reserve. The exception is a pool whose name has settings already, from Git or from an earlier try: it can open by itself as soon as it is ready. The page before **Create pool** says so. The page of the pool lists what is missing: a price (0 for free use), a team with access, and the switch. You can stop here and go on another day.

### Set the first price

A pool that never had a price can take its first one **From now**: it starts when you save it, never before, and it stays. Or choose a later day: it then starts at 00:00 UTC of that day, as each later price does. A pool with slices needs a cost per GB-hour; a cost per card-hour alone prices nothing there, and is refused. If the pool is switched on and nothing else is missing, the first price opens it, and the portal does not ask first.

A pool of whole cards takes a cost per card-hour alone, unless slices reserved before still run in it: they would have no price, and an hour without a price is never billed later. Enter a cost per GB-hour too. Whole cards still pay by the card.

### Add a price where service levels pay their own

A price of the pool can give a service level its own price, for example half (`levelFactors`, set with `oc`). A price that you add on the page is the same for every level. If the price before it gives a level its own, the portal asks first: from the new day on that level can pay more. The page names the levels and the price before and after. To keep their prices, add the entry with `oc` and its `levelFactors`.

### Remove a planned price

**Remove** beside a price that has not started asks first. The page says the day, the amount, what an hour costs from that day on without it, and whether the pool closes or stays closed by it. The page also says whether the price can be planned again. A price that has started stays: add a later one instead.

While slices run in the pool, the portal looks at their hours too:

- If a planned price without a cost per GB-hour would go on after the removal, it is refused. Remove that price first, then this one.
- If such a price is in force already, or no price is left, the portal asks, and says from which day the hours of slices have no price. This way a typing error in the price that corrects it can be removed. Plan the right price the same day: hours without a price are never billed later.

### Open a pool

Tick **Pool enabled** on Pools and cards and press **Save**. When the pool was off, the portal asks first. It asks too when the pool is switched on but closed, and access for every team, the level or the mode in the same form takes away a reason why it is closed. The page says what users will see, the teams with access and their limits, the price now and each planned one, whether the pool opens at once, and each day on which a planned price closes it again. If something is missing, it says "The pool stays closed for now" and names it; the pool then opens by itself as soon as nothing is missing any more. The price is the one the bill charges, before a team's discount. While two clocks differ, or the currency of a price is not known yet, the page says so and shows the prices it can be. Press **Open the pool**, or **Cancel**. When a team gets access on its own page, a pool that lacks only that opens too; that page does not say so.

The field for the display name of a pool without one is filled in with the card model in short. Only a save stores it.

### Change the nodes

Use **Change the nodes** on the page of the pool. The page shows the nodes wanted and those in force: until the operator accepts the change, the old nodes stay in force. A reservation on a node that you take out keeps its GPU until it ends. It gets no more time while the node is out of the pool.

### Close or delete a pool

- **Close the pool** stops new reservations and renewals. What runs goes on, and the pool can be opened again.
- **Delete the pool** cannot be undone. While a reservation holds the pool, nothing is deleted: the page names each reservation and what to do. After the deletion was asked, the pool stays until nothing holds it any more. "Remove a pool that has a GPUPoolClass" below says what happens meanwhile.

### What closes a pool without a switch

A managed pool is open only while it has a price in force, is accepted by the operator, and at least one team has access. So another change can close it: a team that loses its access or is switched off, another service level, or another mode (slices or whole cards) without a price for it. The page that asks before such a change says "Pool X closes" with the reason, or "Pool X stays closed" when something else keeps it closed already. What runs goes on.

The page looks at the planned prices too. A pool of whole cards with a cost per card-hour planned for tomorrow, changed to slices today, "closes on" that day: from then on there is no new reservation and no renewal, slices that run go on, and their hours are not billed. To avoid it, remove that price first and plan it again with a cost per GB-hour too (0 for free use).

### Change the mode of a pool

The mode (**Sliced** or **Whole cards**) decides what a new request must ask for. Press **Save**: the portal always asks before it changes the mode, for every pool. What runs keeps its devices. A request that waits for the other kind fails; it is tried again only if you change the mode back.

- A managed pool: the page also says whether the pool opens or closes by it, now and on the day of each planned price (above).
- A pool made by hand does not close. The page says from which day slices have no price: their hours are not billed.
- While slices run and a price, in force or planned, has no cost per GB-hour, the change is refused and the page names that price. Correct it first, so that these slices keep a price.

### Change not confirmed

"Change not confirmed" means that the answer of the cluster was lost, and that the portal could not find the change. It may have been made. Open the page of the pool after a minute and look before you try again.

### The portal and Git on one pool

Change a pool in one place. When both changed it:

| What happened | What you see | What to do |
|---|---|---|
| The file says the same as the portal | Nothing changes | Nothing |
| The file says every node and the portal has a list, or the other way round | The file does not apply: "either allNodes: true, or nodes". The portal's choice stays | Correct the file; force does not help |
| Two different lists, plain apply | The list of the file is back | Correct the file |
| Two different lists, server-side apply | A conflict. The portal's list stays | Correct the file, or use force: the whole list of the file then counts |
| The same nodes in another order, server-side apply | A conflict | Copy **YAML of the pool** from its page: it has the stored order |
| Git deletes what is no longer in its files, and the pool's file is gone | The pool is being deleted, as with **Delete the pool** | Before you take a file out, tell Git to keep the object |

## Remove a pool that has a GPUPoolClass

This section is for a pool that the operator manages, one with a `GPUPoolClass`. For a pool whose `DeviceClass` was made by hand, see "Removing a pool made by hand" above.

1. If Git keeps the pool, take its file out of Git first. Otherwise Git makes the `GPUPoolClass` again, and a pool that was accepted before is then refused, because its name is used up.
2. Delete it: **Delete the pool** on its page in the portal, or `oc delete gpupoolclass <name>`. **This cannot be cancelled.** The technical name of a pool that was accepted can never be used again, not even for the same cards. The name shown to users can be the same. The portal refuses the deletion while a reservation holds the pool. `oc` does not: the deletion is asked at once and waits for the reservations.
3. Wait. The page of the pool, or `oc get gpupoolclass <name> -o yaml` in the condition `Accepted`, says what the pool still has: running reservations, those being released, waiting requests and claims outside a reservation. The object goes by itself once nothing is left, usually within 5 minutes.

What happens meanwhile:

- **Nothing is stopped.** Running work keeps its GPU to the end of its reservation. Nobody can make a new reservation there, a longer one, or one without an end date.
- A reservation **without an end date** (Lifetime) holds the pool until its user or an administrator deletes it. A waiting request does too: it can never get a GPU there.
- A claim outside a reservation holds the pool as well. The preflight lists it (check 20); how to delete it is under "Removing a stuck claim" below.
- Prices, bills, history and the pool's settings (`GPUPool`) stay. Team grants remain recorded but no longer give access to this pool.
- An operator that restarts again and again, always within about 3 minutes, never ends a removal: it counts the time from its start. Look at the operator first when an empty pool stays.

**OpenGPUaaS cannot be uninstalled while such a pool exists.** The condition `Deleting` of the `OpenGPUaaS` says `PoolsExist` and how many are left. Delete the pools first.

**The remaining risk.** Before the last count the operator waits until every control server of the cluster should know that the pool is closed: two minutes, and a little more than one minute for requests already accepted. Kubernetes gives no way to check this. If one of the control servers still follows an old rule after two minutes, or finishes an already accepted request later than the time we wait, a GPU could be used without a reservation, a quota or a bill until an administrator steps in. To check, run the preflight after a removal: check 20 lists such a claim. Then delete the pod that uses it and the claim.

**Rules to keep:**

- `oc replace` with a file that lacks the finalizer `opengpuaas.io/pool` is refused. Use `oc apply` or `oc edit`.
- Never delete the policy `gpupoolclass-write-protection`. It and its binding hold the names of all pools there ever were. If both are deleted and no `GPUPoolClass` is left, nor a `DeviceClass` of such a pool, the list starts empty without a message, and an old name could be used again.
- Once a pool with a `GPUPoolClass` has existed, never put back an operator older than 0.3, also after the last `GPUPoolClass` is gone: the retired names stay protected only by an operator that knows them.
- A name that is wrongly in a list of closed or managed names is taken out by hand, by a cluster administrator, in the variable `closedNames` or `managedNames` of the policy. The operator never takes a name out; it puts one back only when the name belongs there.
- Before the first install, take `metadata.finalizers` out of every `GPUPoolClass` file that comes from a backup or an export. With the finalizer the operator takes the list of used names for lost, and accepts no pool until you confirm a new list.

**A pool says that the list of used names has its name for two pools, or with two card models** (reason `NameUsedBefore`). The list is the annotation `opengpuaas.io/used-pool-names`, on the policy and on its binding. The operator joins the two each time it looks, so an entry that is corrected on one of them only comes back.

1. Read both: `oc get validatingadmissionpolicy,validatingadmissionpolicybinding gpupoolclass-write-protection -o yaml`.
2. Find the wrong entry. The right one has the `metadata.uid` of the `GPUPoolClass` and the card model that its reservations really have (`status.model` of a reservation). Do not change `spec.model` to match the list.
3. Write the whole list without that entry, all other entries unchanged, on both in one command:

   ```bash
   oc annotate --overwrite validatingadmissionpolicy/gpupoolclass-write-protection \
     validatingadmissionpolicybinding/gpupoolclass-write-protection \
     opengpuaas.io/used-pool-names='<the whole corrected list>'
   ```

4. Read both again. When the entry is back, the operator looked in between: repeat step 3.

**The operator is gone and a pool does not go away (break-glass).** A cluster administrator does this, in this order:

1. Make sure that no reservation and no claim of the pool is left: `oc get gpureservations.opengpuaas.io -A` and `oc get resourceclaims -A`.
2. Delete the **binding**, never the policy: `oc delete validatingadmissionpolicybinding gpupoolclass-write-protection`.
3. Take the finalizer `opengpuaas.io/pool` off the `GPUPoolClass`: `oc edit gpupoolclass <name>`.
4. Install the operator again. It puts the binding back and removes what is left of the pool. Until then nothing protects the pool classes.

## The DeviceClass of a pool that has a GPUPoolClass

The operator alone may make or delete the `DeviceClass` of such a pool. The policy `managed-deviceclass-protection` refuses everybody else, cluster administrators and Git tools too. It judges only the names of these pools, past ones included; every other `DeviceClass` is as free as before.

A new pool is ready about five minutes after its `GPUPoolClass` was made. The condition `Accepted` of the class says what it waits for (`oc describe gpupoolclass <name>`). When something must be done by a person, it says so: a claim that already names the pool, or another `DeviceClass` that gives its cards without a reservation. If the `DeviceClass` is changed or deleted all the same, the pool takes no new request until the operator has made it again; what runs goes on.

- **Never put this `DeviceClass` in Git.** Keep the `GPUPoolClass` there, and nothing else is needed. If a Git tool reports "This DeviceClass belongs to a pool that OpenGPUaaS manages", take the file of the `DeviceClass` out of Git.
- To remove the pool, delete its `GPUPoolClass` (see above), never the `DeviceClass`.
- A `DeviceClass` made by hand that has the name of such a pool, now or in the past, can be deleted by whoever may delete a `DeviceClass`: `oc delete deviceclass <name>`.

**To change one by hand all the same (break-glass).** A cluster administrator deletes the **binding**, never the policy, and does the work at once:

```bash
oc delete validatingadmissionpolicybinding managed-deviceclass-protection
```

- This opens the names of **all** these pools together, not of one.
- The operator puts the binding back by itself, maybe before the work is done. Then delete it again.
- For a little more than 3 minutes after the binding is back, the operator makes no `DeviceClass` again.
- **After an uninstall nobody puts it back.** The policy and its binding stay on purpose; to take them away for good, see "Remove the operator" in the installation guide.

**The remaining risk.** Whoever steals the access of the OpenGPUaaS operator can switch off this protection and delete card classes, also those of other products. The same access can already change every protection of OpenGPUaaS. Let only cluster administrators into its namespace. A separate owner for the protections is planned for a later version.

## Protected classes

Some DeviceClasses belong to the driver or its operator and come back when deleted: the GPU Operator's `gpu.nvidia.com`, `mig.nvidia.com` and `vfio.gpu.nvidia.com`. Each selects every device of one type, all card models together, so none can be a pool (a pool selects one product name). List them as **protected**:

- `OpenGPUaaS.spec.protectedDeviceClasses` with the operator; with Kustomize, the parameter ConfigMap's `protectedDeviceClasses` key and the `protectedDeviceClasses` literal of `gpu-claim-write-protection`, `gpu-claim-template-write-protection` and `gpu-extended-resource-protection` (`deploy/overlays/nvidia-example`). The preflight compares the four (check 15).
- No user can claim through a protected class: a claim, a claim template or a pod asking it as an extended resource is refused as for a pool. The controller cannot claim through it either, and no page offers it: the Pools page proposes the per-model class instead. A class cannot be both a pool and protected.
- One exception: a claim or template whose every request asks admin access (`adminAccess: true`), with no device configuration and no constraint, passes for a protected class, so that the GPU Operator's DCGM exporter and validator keep their claims. A pool never has this exception. The GPU Operator re-applies its templates `nvidia-dcgm-exporter-admin` and `nvidia-dra-validator-gpu` (admin access on `gpu.nvidia.com`) at every reconcile: their shape was confirmed on a real cluster, their admission with the class protected is shown by the tests, and the lab re-check with the class protected is pending (real-gpu-test.md, "The GPU Operator's templates after the install").
- **`gpu.nvidia.com` must be protected, never a pool.** As a pool, every re-apply of those templates is refused and the GPU Operator's `GPUCluster` stops reconciling (`ReconcileFailed`). Listing `mig.nvidia.com` as a pool with `gpu.nvidia.com` and `vfio.gpu.nvidia.com` protected works as an interim shape; one pool per card model is the target (below).
- Admin-access claims take no device: the DCGM exporter's claim on every GPU does not make a pool look full.
- **What admin access gives.** Kubernetes allows it only in namespaces labelled `resource.kubernetes.io/admin-access`. There, whoever may create claims, claim templates or pods can claim admin access to every device of a protected class, the GPUs other teams hold included, with no reservation: run work on them, fill their memory so that the holder's job runs out of it, and see the other team's processes, memory and utilisation. Keep the label to the GPU Operator's namespace, and the right to create pods and claims there to cluster administrators. The preflight lists the labelled namespaces (check 21), fails on a project request template that sets the label (check 16), and an identity you acknowledge as a namespace writer (`PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS`) is thereby trusted with admin access too.
- **Pods from old claim templates now wait.** A pod that takes a GPU of a pool or protected class through a ResourceClaimTemplate, without a reservation, no longer starts, also when the template is older than the install or the pool. It stays pending and its events say that GPU claims are managed by the GPU portal controller. Tell its owner to delete it and to ask for a GPU with a reservation. Pods that already run keep their GPU, and every other template works as before.
- What it does not cover: a claim made before the install, or before its class was listed. It holds or gets a GPU without a reservation. The preflight lists every template and claim of a pool or protected class that is not OpenGPUaaS's (check 20): run it again after you add a pool, and delete those no platform component needs. With the operator, the condition `PoolClaimsReserved` of the `OpenGPUaaS` also names such claims for the pools you made by hand (`oc get opengpuaas cluster -o yaml`). While a change of the pools is held or rolls out, the pools still in use count too. It is refreshed about every 10 minutes and changes nothing by itself. While the `OpenGPUaaS` is being removed it is not refreshed: it can still name claims that are gone, and can still be true when the policies are already gone. When it is false and names no claim, the operator cannot tell: it could not read everything (`Unreadable`), does not know all pools (`PoolsUnknown`), or the policies for these pools have not been in force for about three minutes yet (`NotProtectedYet`), as after a change of the pools or a restart of the operator, and for as long as a change of the pools is held (see `PoolsAvailable`). When the operator does not run, the last answer stays and can be older than it says. A claim in this list has no confirmed reservation, which does not prove that it belongs to nobody: when another pod has the name of a reservation's allocation pod, the reservation fails with a name conflict and its own claim is named here. A user can cause that on purpose, with a pod of that name for his own reservation. So look at each claim before you delete it. If its owner is a `GPUReservation` that still exists and the claim is called `gpur-<reservation>` (a long name is shortened), it can be that reservation's own claim and in use, also when it has lost the label `app.kubernetes.io/part-of=opengpuaas` or is being deleted: look at that reservation first. Its condition `Reserved` says whether the pod or the claim is the conflict. Before you delete a claim that is nobody's, stop the pods in its `status.reservedFor`. A class the driver adds in a later version is reported (preflight, the operator's `PoolsAvailable` condition, the controller's start-up warning) but not covered until you list it.
- **After a time without protection.** When `PoolClaimsReserved` is true (`NoOutsideClaimFound`), the last look found no claim without a reservation for the pools you made by hand, by the label, owner, name and pool of each claim. This is no proof. A claim that somebody made with false marks while the policies or their bindings were missing or did not refuse is not found by it, and not by preflight check 20. So after such a time a cluster administrator compares the claims with their reservations. `oc get resourceclaims.resource.k8s.io -A --sort-by=.metadata.creationTimestamp` shows which claims were made in that time; look at all of them when you do not know when it began. An older claim can have been changed in that time. `--show-managed-fields` can show when, but whoever changed the claim can also have changed that: when in doubt, look at all claims of these pools. `oc -n <namespace> get resourceclaim <name> -o yaml` shows one. It may ask only for what its reservation asks: one slice of that size, or that number of whole cards, in that pool (`allocationMode: All` is never right). A slice claim can list two or three alternatives (`position`, `preferred`, `any`, see "Packing"), each for one slice of that size in that pool: that is right, it gets only one of them. More than one request, another class or another count is not, and admin access, a device configuration, constraints or tolerations are never right. If it asks for something else, tell its users, then delete the reservation: the controller stops the pods that use the claim at the pod stop date of the release, and deletes the claim. For a claim with no reservation, do as above.
- **Removing a stuck claim, template or allocation pod (break-glass).** A claim that the controller made, also of a removed pool, a claim or template of a pool or protected class, and the controller's allocation pod, are refused to everyone but the controller, cluster administrators included. Whoever may `update` the policy that guards it (`gpu-claim-write-protection` for claims, `gpu-claim-template-write-protection` for templates, `allocation-pod-write-protection` for allocation pods; for example `oc auth can-i update validatingadmissionpolicies.admissionregistration.k8s.io/gpu-claim-write-protection`), which the `cluster-admin` role may (a restricted administrator role may not), can delete a claim or template and remove its finalizers, and delete an allocation pod (`oc -n <namespace> delete pod <name> --force` for one stuck on a dead node). Prefer `oc -n <namespace> delete resourceclaim <name>` (or `resourceclaimtemplate`): the resource-claim controller removes the claim's finalizer once no pod uses it. Remove a stuck finalizer by hand (`oc -n <namespace> patch resourceclaim <name> --type merge -p '{"metadata":{"finalizers":null}}'`) only when the claim's `status.reservedFor` is empty; otherwise delete the pods that use it first. The patch also removes Kubernetes' delete protection: on a claim a running pod still uses, the claim disappears while the pod holds the device, the scheduler sees the device free and may give it to another team. Creating a claim, a template or an allocation pod stays refused, and so does any other change to a claim or template (a label, an annotation or an owner reference, by `oc label`, `oc apply` or a GitOps sync): without its owner reference or project label the controller could no longer release it. A claim that has already lost them (a sync made before this rule, or while a binding was off) is not repaired in place: delete it, delete the pods it lists in `status.reservedFor`, then remove its finalizer as above (only the reservation's own entry is left then, which nobody else removes); or, as the holder of the break-glass, relax the policy for the time of the repair. That right, `update` on these admission policies, is now the break-glass: keep it with cluster administrators, as preflight check 16 assumes (it does not report who holds it; whoever does could disable the policies anyway).
- **Removing a protected class.** Delete or disable its DeviceClass first. While it exists and could select a pool driver's devices, the operator keeps it in the policies and holds the change (`PoolsAvailable` false, "the protected classes X are being removed"); a class pinned to another driver leaves the policies once the change completes. A newly listed class is applied at once, even while the install is held for another reason.

**From the NVIDIA classes as pools to per-model pools.** An install that made the GPU Operator's classes its pools (one pool `mig.nvidia.com` mixes the slices of every model) moves to one pool per model:

1. Release the reservations on the old pools (`mig.nvidia.com`), or let them end.
2. Create one DeviceClass per card model: Admin > Pools hands out the manifest under "Card models without a pool".
3. In one apply, set the pools to the per-model classes and the protected classes to `gpu.nvidia.com,mig.nvidia.com,vfio.gpu.nvidia.com` (operator: `spec.pools` and `spec.protectedDeviceClasses`; Kustomize: every place of both lists), then run the preflight.

The old `GPUPool` objects stay, with `Listed` false; billing records keep the old pool name.

## Whole-card marking

An administrator can reserve cards of a Sliced pool for whole-card use: on the Admin Pools page, tick the cards under "Cards reserved for whole-card use" and save. The page writes the pool's `GPUPool`; with `oc` it is the same field:

```yaml
spec:
  wholeCardOnlyCards: [GPU-B-1, GPU-B-2]   # values of the card attribute, at most 64
```

A marked card offers only its full-card size. It is excluded from the inventory's free counts for smaller sizes, is never a candidate for them, and the `any` alternative of a claim excludes it explicitly so that the scheduler cannot fall back onto it. A request of the full-card size prefers marked cards. Values that match no card are ignored (the page shows them as "not found in the pool" so that they can be unticked). The page asks before it marks a card, since smaller requests then have the other cards only; it does not ask when a mark is taken off.

- Portal administrators and cluster administrators write the field; the change is in the pool's trail. The controller and the portal read it. The controller reads it at once (the `GPUPool` change requeues the pool's reservations); no rollout is needed. A pool in whole-card mode holds none. The old `fullCardOnly.<pool>` keys of the policy parameters are no longer read: a controller that finds one logs an error and records the event `OldWholeCardKey` on the pool's `GPUPool`.
- A claim that is already allocated is never recreated because the marking changed. A claim still waiting for the scheduler that could now land on a newly marked card is deleted and made again with the current exclusion (event `ClaimRecreated`).
- A marking that names too many cards for one claim selector is refused: reason `MarkingTooLarge`, event `MarkingTooLarge`, retried every 60 seconds. Shorten the list.
- The metric `opengpuaas_full_card_only_cards` shows how many marked cards each pool has.

## Packing and position preference

The position preference is **experimental**: off in the base, and its effect on placement cannot be observed on the simulated driver (only the ordering and the fallback are; see the caveat below). Packing itself is on by default and verified end to end.

Settings (controller arguments; defaults in the flag table):

| Setting | Default | Effect |
|---|---|---|
| `--packing` | `least-remaining` | Among the cards that can take a request, the claim prefers the one with the least remaining capacity, then any card. `none` leaves the card to the scheduler. |
| `--position-attribute` | empty (the base sets `partition`) | The device attribute giving a device's position on its card. Empty: no position preference. |
| `--position-preference` | on when `--position-attribute` is set, otherwise off (the base sets `false`) | A packed claim first prefers, on its preferred card, the free device that leaves the most larger shapes available, then the lowest position. |

Packing is expressed in the claim as an ordered list of alternatives (`position`, `preferred`, `any`). An allocation result names the one used, such as `gpu/preferred`; a result on another card than preferred records the Normal event `PlacementFallback`, and a miss of the position records `PositionFallback`.

Caveat for real GPUs: the position rule is proven on a synthetic overlapping model in unit tests and verified on the simulated driver, whose partitions do not overlap, so only the ordering and the fallback are observable there. Keep `--position-preference` off on real GPUs until the NVIDIA driver's position attribute and the rule have been verified on overlapping MIG placements (see [Re-check on real GPUs](../real-gpu-test.md#7-re-check-on-real-gpus)).

In Static MIG nothing is packed: a slice is a fixed device, and the claim asks for exactly one free slice of the size.

## One placement at a time per pool

`--serialize-per-pool` (default true): a reservation whose claim exists but is not yet reserved holds its pool; later requests of the same pool wait with reason `Queued` (and event `Queued`, with their position; the message names the reservation ahead only when it is in the reader's own namespace; one in another namespace of the same team is "a reservation of namespace <ns> of your team", any other "a reservation of another team", so a team never reads another team's namespace or reservation names; you see the reservation ahead with `oc get gpureservations -A` or on the Admin Reservations page, and the controller log names one that holds the pool too long) in creation order, so each placement sees the previous one. Different pools are independent. A reservation stops holding the pool when its allocation pod is unschedulable or refused, or after `--serialize-timeout` (default 5m), so a pool is never blocked for good. With the setting off, requests are placed at once.
