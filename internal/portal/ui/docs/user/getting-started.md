# Getting started

<!-- part 1 -->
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

<!-- part 312 -->
## Sign in and sign out

- Open the portal address your administrator gave you. The browser goes through the OpenShift login and back. A session lasts up to 8 hours.
- To sign out, press **Sign out** next to your name and confirm on the page that opens. The next sign-in asks for your password again. Signing out of the portal does not sign you out of the OpenShift console or of `oc`.
- On a shared computer, close the browser when you are done.

The links in this guide lead to the portal's pages when you read it in the portal.

### Notices on My reservations

My reservations shows recent notices for namespaces where you can list reservations. A notice may warn that a reservation will expire soon or tell you that a waiting request became reserved. Notices are off until an administrator turns them on. They appear in the portal even without a webhook. The ten newest are shown. The Notices list is not a full history.
