# Workflow catalogue for the scripted browser suite

This file lists every user journey the browser suite in `test/workflows` walks. It is the source for the suite: each journey gives the page, the controls by their visible label, and the result to expect. Labels are copied from `internal/portal/ui/templates/*.html` and `internal/portal/*.go`. When a label here and the page differ, the page wins and this file is wrong: fix it.

A line that starts with **GAP** marks a difference between the guides (`docs/user-guide.md`, `docs/admin-guide.md`) and the portal. The suite does not test a GAP behaviour as if it existed.

## 1. Personas and fixtures

| Persona | E2E user | What it needs | Sees |
|---|---|---|---|
| Team user | `alice` | A namespace with a team label and the level `default`, and an `edit` binding for alice in it (e2e helpers `newTestNamespace`, `labelTeam`, `grantEdit`). | Free GPUs, My reservations, Reserve a GPU, Billing, Help. `/admin/*` answers 404. |
| Team admin | none | Does not exist. See GAP-1. | - |
| Administrator | `gpu-admin` | The binding `opengpuaas-admin` (`scripts/grant-admin.sh`, e2e helper `bindPortalAdmin`). This is a portal administrator, not a cluster administrator. | The menu group **Administration**: Home, Reservations, Teams and namespaces, Pools and cards, Observe, Usage and billing, Settings; plus Approvals (by the bell or Home). |
| Administrator who may switch the MIG mode | `gpu-admin` plus a cluster role | Rights to patch the `OpenGPUaaS` named `cluster` and to escalate ClusterRoles (the e2e test `TestPortalSwitchesMIGMode` binds them for its duration). Without them the MIG card is read only. | The button **Switch to Dynamic…** or **Switch to Static…** on Settings. |

Both users log in through the OAuth login form of the cluster (the suite reuses the login helper idea of `test/e2e/portal_test.go`). The password comes from the environment, never from this file.

Simulated pools (`hack/sim-driver`, static MIG layout, the default):

| Pool (raw name) | Model | Cards | Slices the pool offers |
|---|---|---|---|
| `gpu-a.example.com` | SIM-A-80GB | 2 | 20 GB slices, 4 per card, 8 in all |
| `gpu-b.example.com` | SIM-B-80GB | 2 | card 1: two 40 GB slices; card 2: one 80 GB slice |
| `gpu-c.example.com` | SIM-C-80GB | 2 | whole cards only (one node), 1 or 2 cards |

The pages show the readable pool title; the raw name sits under **Raw name**. The suite reads titles from the page and never hard-codes them.

Fixture names used below:

- **NS-ok**: namespace with team label, level `default`, alice may edit, no reservation, team quota large enough (for example 80 GB on pool A).
- **NS-noteam**: namespace alice may edit, no team label.
- **NS-nolevel**: namespace with a team label and no level label.
- **NS-other**: namespace of another team that alice may not use.
- **Q20**: team quota of 20 GB on pool A (the pool's `teamQuota`, or a `GPUTeam` object), so one 20 GB slice fills it.
- **FULL-A**: every slice of pool A held by reservations of other teams.
- **R-reserved**: one Timed reservation of alice in NS-ok, status Reserved.
- **R-expired**: a Timed reservation past its end date, before its deletion date.
- **R-lifetime-req**: a Lifetime request of alice, waiting.
- **R-consumer**: R-reserved with a pod that names its claim (shows under **Pods using it**).
- **R-idle**: a Timed reservation flagged Idle (needs the sim activity component).
- **No standing reservation** of any owner in the pools (the e2e suite needs empty pools; check before a run).

Time-dependent states are made by the fixtures through the API where that is possible (a maintenance date in the future, a Lifetime request, a team limit). Three are made by waiting: R-expired (a reservation of a few seconds, which the fixture lets run out; the controller's `--expiry-grace` must be at least 45 s, and the test fails naming the flag otherwise), the amber time-left chip (a reservation of six minutes: `U-ending-amber` waits for the amber chip, then for "time is over", and the test then waits for the deletion after the grace and reserves the same name again; the grace must be at most 2 minutes) and R-idle (`U-idle-warning`, below). No journey is skipped.

**Short settings, lab test install only.** The product defaults (minimum duration 10 min, the stop delays and the grace 15 min and 24 h, idle threshold and release delay of a day or more) are never changed in code or manifests. The suite sets and restores these values:

| Setting | Value in the run | Set by | Restored |
|---|---|---|---|
| `minimumDuration` (policy parameters) | 1 s | `TestMain` (`setSuiteMinimumDuration`), for the whole run | at the end of the run |
| `idleThreshold`, `idleReleaseDelay`, `idleRelease` | 1 min, 6 min (so the warning comes 3 min before the release), On | the fixture of `U-idle-warning` (`setParam`) | when that subtest ends |
| `--expiry-grace`, `--release-stop-delay`, `--expiry-stop-delay` | 1 min, 1 min, 20 s | the controller arguments of the lab gate overlay, not the suite; the fixtures read them and fail naming the flag when they are too long | not changed by the suite |
| the simulated activity source (`opengpuaas-sim-activity`) and `--usage-history-step=30s` | a device at 0 % (`U-idle-warning`) or 35 % and 9 GiB (`U-usage-range`, and `A-observe` with Xid 79) | the fixtures (`setSimDevice`), the `sim-activity` component of the overlay | the ConfigMap is restored when the last test that drives a device ends |

The two usage journeys run as follows. `U-idle-warning` (U20, about 5 minutes): the fixture reserves, makes the device idle and waits until the controller has scheduled the release; the journey then reads the warning on My reservations, checks its wording and that the date it names is the scheduled one, and that the reservation is still Ready to use. `U-usage-range` (U21, about 2 minutes): the fixture has the controller write real 30-second slots of the simulated usage and, as the cluster administrator, seeds three hourly figures (the controller rolls up an hour only when it is complete, which a run cannot wait for); the journey clicks **Last 14 days** and **Last 24 hours** and checks the address, the current-window mark and the chart captions each time.

## 2. Journeys

Page paths are on the portal host. "Click X" means the link or button with that visible name. "Expect" lists what the suite asserts. **Confirm** says whether the action goes through a confirmation page.

### 2.1 Team user (alice)

| ID | Start page | Steps | Expect | Confirm | Fixture |
|---|---|---|---|---|---|
| U1 | `/` | Open the portal root. | Lands on `/inventory`; heading **Free GPUs**; menu entry **Free GPUs** has `aria-current="page"`. | no | NS-ok |
| U2 | `/inventory` | Read the four tiles; open **Driver and CUDA versions** on a pool; click **Refresh** next to "Updated ...". | Tiles **Cards**, **Free slices**, **In use**, **My team's limit**; one card per pool with a chip such as "N slices free"; **Refresh** goes to `/inventory?refresh=1` and keeps the heading. Alice sees no node name, raw name or MIG mode (admin only). | no | NS-ok |
| U3 | `/inventory` | Look at a pool with no free slice. | Chip **Full**. No raw names of other teams: other teams' slices read "in use". | no | FULL-A |
| U4 | `/assign` | Reserve a slice (pool A). Choose the namespace in **Namespace** (a text line when alice has one namespace; with several, **Use this namespace**). In the one list **Size** pick pool A's line "... - 20 GB slice - N of M free", keep the duration, click **Reserve**. | 303 to `/assign?namespace=...&reserved=NAME`. Alert "Reservation NAME requested." with the link **See it on My reservations**. Following the link shows NAME on `/namespaces` with status Waiting, then Ready. | no (creates) | NS-ok, pool A free |
| U5 | `/assign` | Same as U4 with a **Name (optional)** under **More options** (`my-gpu`). | The alert and My reservations use the name `my-gpu`. | no | NS-ok |
| U6 | `/assign` | Reserve a whole card (pool C): in **Size** pick pool C's line "... - 1 whole card - ...", **Reserve**. | The alert never gives the card's memory; on My reservations line 2 of the card reads "1 whole card". The page says whole cards sit on one node. | no | NS-ok, pool C free |
| U7 | `/namespaces` | On R-reserved open the details **Use it in a pod**. | The snippet (`pre.snippet`, id `pod-...`) holds `resourceClaimName: gpur-<name>` and `resources: claims:`. With script a **Copy** button shows. Link **More examples** goes to `/help#examples-that-use-your-reservation`. Before Reserved, the page says "Use it in a pod: shown once the reservation is Ready to use." | no | R-reserved |
| U8 | `/help` | Click **More examples** or scroll to "Examples that use your reservation". | The notebook pod (image `<your-registry>/<jupyter-notebook-image>:<tag>`, port 8888) and the vLLM and Triton pods are on the page. The portal shows no notebook action of its own. See GAP-2. | no | none |
| U9 | `/namespaces` | On R-reserved fill **Days to add** with `1`, click **Add days**. | 303 to `/namespaces`; toast "Days added."; the end date on the card's dates line moves by one day. | no (adds time) | R-reserved, level maximum above the current end |
| U10 | `/namespaces` | Same with more days than the bound shown next to the field. | The field has `max`; the browser blocks it. With the attribute removed in the page, the portal must answer with a message page and leave the reservation unchanged. | no | R-reserved |
| U11 | `/namespaces` | Extend an expired reservation: **Days to add**, **Add days**. | Toast "Days added."; status returns to Ready after a few seconds; the alert "Your reservation has ended. ..." goes. | no | R-expired |
| U12 | `/namespaces` | On R-reserved click **Release…**. | GET `/namespaces/NS/assignments/NAME/release?uid=...`. Heading "Release NS/NAME?"; facts **Reservation**, **Namespace**, **Pool and slice**; alert "The GPU is freed at once; this cannot be undone." (with pods: lists them under **Pods using it** and says the GPU goes back when they stop). Buttons **Release** and link **Cancel**. | yes, page "Release NS/NAME?" | R-reserved |
| U13 | release page of U12 | Click **Cancel**. | Back on `/namespaces`; the reservation is unchanged. | - | R-reserved |
| U14 | release page of U12 | Click **Release**. | 303 to `/namespaces`; toast "Reservation released."; status Releasing, then the row goes and the slice shows free on `/inventory`. | yes | R-reserved |
| U15 | release page with pods | Same with R-consumer. | The page lists the pod; alert warns the pods keep the GPU until they stop; the row shows "Pods stopped on" a date. | yes | R-consumer |
| U16 | `/assign` | Reserve a size with no free slice (FULL-A): pick pool A's line of the size. | The line reads "... - 20 GB slice - full - nobody waiting" (or "N waiting") and a muted line says "Your reservation will wait for a free slice." with the waiting-time rule of the cluster's setting. **Reserve** still works. Alert "Reservation NAME requested." plus "The pool is full, so it waits in line." My reservations shows the status "Waiting, place N". | no | FULL-A |
| U17 | `/namespaces` | Request Lifetime on a Timed reservation: open **History**, click **Request Lifetime**. | Toast "Lifetime requested. It keeps its end date until an administrator approves."; the History fold shows the request; the button is gone. | no | R-reserved |
| U18 | `/assign` | Tick **Request Lifetime** under **More options**, **Reserve**. | The alert shows the new reservation; My reservations shows the Lifetime request waiting. | no | NS-ok |
| U19 | `/namespaces` | Look at a reservation with under 3 days left. | The card's dates line shows the time left ("in ..."), amber under a quarter of the span; the alert "Ending: ..." appears once expired. Warning banner (`.alert-warning`) names the release or stop date. | no | reservation ending soon |
| U20 | `/namespaces` | Idle warning: open R-idle. | The row shows the Idle chip and a banner with the release date (alert-warning). Charts block "Usage" is present. | no | R-idle |
| U21 | `/namespaces` | In **Usage** click **Last 14 days**, then **Last 24 hours**. | URL `/namespaces?range=14d#anchor`, then `range=24h`; the link of the active range has `aria-current="page"`; charts redraw. | no | R-reserved with history |
| U22 | `/namespaces` | Open **Past reservations** on a namespace. | The details open; a table with columns Name, GPU, From, To, Ended; or "None ended this month or last month." | no | NS-ok |
| U23 | `/billing` | Pick **Month**, **Group by**, click **Show report**. | URL carries `month` and `group`; heading "Usage and cost, team X"; a table with Reserved GB-hours and Cost units, or the empty state "Nothing reserved this month." | no | NS-ok with usage |
| U24 | `/billing` | Click **Export CSV**, **Export JSON**. | A file downloads (`download` attribute); status 200. | no | NS-ok |
| U25 | `/namespaces` | On a namespace with a team (its card's chip "Team X") read **Team limit**. | Table columns Pool, Team used, Limit, Left, Lifetime used, Lifetime limit; at the limit the text "Limit reached. Release a reservation to reserve more." | no | Q20 filled |
| U26 | `/namespaces` | Open NS-noteam. | Card with chip **No team yet**, the text "This namespace has no team yet. Ask a cluster administrator to add it to one." and no quota table and no reserve button. | no | NS-noteam |
| U27 | any page | Click **Switch to light theme**, reload, then **Switch to dark theme**. | `html` class changes between `pf-v6-theme-dark` and the light theme; the choice survives reload; the button label flips. | no | none |
| U28 | any page | Click **Sign out**. | Page "Sign out" with **Sign out of the portal** and the link **Stay signed in**; **Stay signed in** goes to `/inventory`; **Sign out of the portal** shows "Signed out" and **Continue**. | yes (page "Sign out") | none |
| U30 | `/assign` | With every card of the second pool offline (the fixture sets the simulated driver's `UNHEALTHY_CARDS` to `0=gone,1=gone`; serial), read the list **Size**. | The pool is one greyed line "<pool> - offline - no card online", disabled, with no value, and no line that can be chosen follows it; the pool offers no size. | no | pool B offline |
| U29 | `/help` | Read the page. | Heading from the user guide; link **Administrator guide** is absent for alice. | no | none |

Renewal by the user: see GAP-3.

### 2.2 Team admin

GAP-1: neither guide nor portal has a team admin. A team has no role of its own: Lifetime approval, team quota and namespace labels are for the portal administrator only. The journeys below run as `gpu-admin` and act for a team. T4 shows that a team user is refused.

| ID | Start page | Steps | Expect | Confirm | Fixture |
|---|---|---|---|---|---|
| T1 | bell in the top bar | Click the bell (name "N Lifetime request(s) waiting") or open `/admin/approvals`. Find the row `NS/NAME`, click **Approve**. | 303 to Approvals; toast "Lifetime approved."; the row is gone; the user's My reservations shows Lifetime. | no (grants) | R-lifetime-req, team lifetime limit at least the size |
| T2 | `/admin/approvals` | Row with limit 0: **Approve** is disabled; click **Set a lifetime limit**. | Opens the team's form on that pool with **Lifetime limit override (GB of GPU memory)** prefilled; **Save** returns to Approvals. | no | R-lifetime-req, limit 0 |
| T3 | `/admin/approvals` | Fill **Reason, the requester reads it; the refusal is final** with `no capacity`, click **Refuse**. | Toast "Lifetime refused." (info); the reservation keeps running as Timed; alice's My reservations shows the reason in a grey note ("Kept as a normal ... reservation"), never a red alert. Empty reason: browser blocks (`required`). | the reason is the confirmation (no page) | R-lifetime-req |
| T4 | `/admin/approvals` as alice | Open `/admin/approvals`, `/admin`, `/admin/teams-namespaces`. | Each answers 404, heading "Not found", link "Back to Free GPUs". No admin menu. | no | alice |
| T5 | `/admin/teams-namespaces` | Click the team link, or **Team settings**. Set **Quota override (GB of GPU memory)** to a higher value on a pool, click **Save <pool title>**. | URL `/admin/teams/TEAM`; toast "Team saved."; the quota bar of the team on the list moves. | no (raises) | team with a GPUTeam |
| T6 | `/admin/teams/TEAM` | Lower the **Quota override** below what the team holds, click **Save <pool>**. | A page "Change pool X for team T?" with the effects and "It can be undone: set the values back. Nothing running is stopped by this change."; button **Save**, link **Cancel**. **Save** writes; toast "Team saved." | yes | team holding more than the new value |
| T7 | `/admin/teams/TEAM` | Untick **GPU for team TEAM**, click **Save**. | Page "Switch team TEAM off?", button **Switch off**; after it, chip **GPU off**. Tick again and **Save** goes through at once (no page). | yes (off) | team with GPUTeam |
| T8 | `/admin/teams/TEAM` | Click **Switch every pool off**; later **Switch every pool on**. | Off: page "Switch every pool off for team TEAM?", button **Switch every pool off**. On: no page, toast. | yes (off only) | team with pools |
| T9 | `/admin/teams/TEAM` | Click **Use the pool defaults** on a pool with an override. | Page "Use the pool defaults of POOL for team TEAM?", button **Use the pool defaults** when the values go down; otherwise it goes through. | yes when it lowers | override present |
| T10 | `/admin/teams-namespaces` | In the row of a namespace set **Team of NS** to a known team and **Level of NS**, click **Save**. | Toast "Namespace updated."; the row shows the team and level. | no (raises) | NS without a level, label rights |
| T11 | `/admin/teams-namespaces` | Change **Team of NS** to another team on a namespace that holds reservations, click **Save**. | Page "Move namespace NS to team T?" with the held reservations; tick **I have read this and want to move the reservations**, click **Save**; link **Cancel** returns. | yes | namespace with a reservation |
| T12 | `/admin/teams-namespaces` | Lower **Level of NS** (for example `gold` to `default`), **Save**. | Page "Lower the level of namespace NS?", button **Lower the level**. | yes | NS at `gold` |

### 2.3 Administrator (gpu-admin)

| ID | Start page | Steps | Expect | Confirm | Fixture |
|---|---|---|---|---|---|
| A1 | `/admin/home` | Open **Home**. | Heading **Administration**; cards "Needs your action" (rows with a count and a button such as **Review requests**, **Open pools**) and "Now"; link "Lifetime requests (Approvals)". Menu **Home** is current. | no | any |
| A2 | `/admin` | Open **Reservations**; choose **Namespace** and **Phase** in the filters, click **Filter**. | URL `/admin?namespace=...&phase=...`; "Showing N of M"; rows filtered; "No reservation matches the filters." when none. | no | R-reserved |
| A3 | `/admin` | Click a row's name link; open the row menu **Actions**. | The detail row (id `detail-...`) shows Device and card, Pods, Duration; the menu lists **Delete…**, **Make Lifetime…**, **Reclaim now…** as the state allows. Renew field **New total duration**. | no | R-reserved |
| A4 | `/admin` | **Actions**, **New total duration** longer, click **Renew**. | Toast "Reservation renewed."; end date moves. | no | R-reserved |
| A5 | `/admin` | Same with a shorter duration. | Page "Shorten reservation NS/NAME?", button **Shorten**, text that it can be undone by renewing. | yes | R-reserved |
| A6 | `/admin` | **Actions**, **Delete…**. | GET `/admin/assignments/NS/NAME/delete?uid=...`; heading "Delete NS/NAME?"; same facts and warning as the user's release page; **Delete** and **Cancel**. **Delete** gives the reservation up; toast shows. | yes | R-reserved |
| A7 | `/admin` | **Actions**, **Reclaim now…** on R-consumer. | GET `.../reclaim?uid=...`; red alert "The pods listed are stopped now... this cannot be undone."; field **Reason** required; button **Reclaim now**. After it: toast "Reservation reclaimed: its pods are being stopped."; the user sees "Reclaimed now: <reason>". Past table later shows **Reclaimed**. | yes | R-consumer |
| A8 | `/admin` | **Actions**, **Make Lifetime…** on a Timed reservation. | Page "Make NS/NAME Lifetime?" with the facts, **Make Lifetime**, **Keep it Timed**. Toast "Made Lifetime." The button is disabled when the team limit is 0 (a **Set a lifetime limit** link shows). | page shown (a grant) | R-reserved with requester |
| A9 | `/admin/past` | Pick **Month**, type **Namespace**, pick **Team** and **Pool**, click **Filter**. | URL carries the filters; table Namespace / name, Team, Pool and slice, From, To, Ended, Duration. | no | ended reservations |
| A10 | `/admin/teams-namespaces` | Read the teams and namespaces table. | Columns Team or namespace, Team and status, Level, Reservations held, Pools for the team, Quota used of limit, Change. Chips: **Over quota**, **Switched off**, **No team**, **No level**. Team links lead to `/admin/teams/TEAM`. | no | several teams |
| A11 | `/admin/pools` | Open **Pools and cards**. | Table of pools with a link per pool (`#pool-...`); per pool the cards with slices and the holder's team; "Demand" line with link **How this works**; section "Card models without a pool". | no | pools A-C |
| A12 | `/admin/pools` | In a pool form change **Display name** and **Quota per team (GB of GPU memory)** upward, click **Save <pool>**. | Toast "Pool saved."; the new name shows. | no | pools |
| A13 | `/admin/pools` | Untick **Pool enabled**, or lower **Quota per team**, click **Save <pool>**. | Page "Change pool P?", button **Save**, link **Cancel**. | yes | pools |
| A14 | `/admin/pools` | Open **Advanced settings: price entries of P**; set **Starts at 00:00 UTC on**, **Cost per GB-hour**, with the currency of the installation (or cost units) in brackets, click **Add price entry**; later **Remove**, then **Remove the price** on the page that asks. | Toasts "Price entry added." and "Entry removed. ..."; the first click on **Remove** writes nothing. | yes, for **Remove**: "Remove the price from DATE of pool P?", with the price from then on; for **Add price entry** only when the price before it gives service levels their own | pools |
| A15 | `/admin/pools` | Open **Advanced settings: maintenance of P**; choose **Card or node**, set **In maintenance from (UTC; ...)** in the future, click **Put in maintenance**, then the same button on the page that asks. | The first click writes nothing; then toast "Card put in maintenance."; the card shows the label **Maintenance from ...** on Free GPUs; a user's reservation on the card shows "Maintenance DATE". | yes: "Put CARD in maintenance?", with the cards and the date, and a line for each card that had another date | pool, future date |
| A16 | `/admin/pools` | Click **Clear** on the card's maintenance row. | Page "Clear the maintenance of CARD?", button **Clear**; toast "Maintenance cleared." | yes | A15 done |
| A17 | `/admin/usage` | Open **Usage and billing**; pick **Month**, **Group by**, click **Show report**. | The same report as `/billing`, for all teams (heading "Consumption and cost, all teams"); the cards "GB-hours this month" and "Reservations started and ended" with SVG charts and, under each, a table. Charts say UTC. Exports **Export CSV** and **Export JSON**. | no | usage records |
| A18 | `/admin/billing` | Open the old address. | 303 to `/admin/usage`. | no | none |
| A19 | `/admin/settings` | Open **Settings**. | Cards "Keys in force", "Service levels", "New pools", "Idle reservations", "New reservations", "MIG mode", "Billing" (read only, with commands to copy); "Preview other keys" form. | no | none |
| A20 | `/admin/settings` | With no extra rights: read the card **MIG mode**. | Read only; no **Switch to ...** button; the command for a cluster administrator is shown. Direct `GET /admin/settings/mig?mode=Dynamic` is refused (403 for gpu-admin). | no | gpu-admin only |
| A21 | `/admin/settings` | With the MIG rights: click **Switch to Dynamic…**. | Page "Switch the MIG mode to Dynamic?" with the pools table and "What the switch does"; **Switch to Dynamic** needs the tick **I understand Dynamic MIG is a Technology Preview, not for production**; link **Keep Static** changes nothing. After the switch: toast "MIG mode set to Dynamic. ..." with link **How to change it**. Switch back to Static at the end of the run. | yes, page "Switch the MIG mode to Dynamic?" | MIG rights; a quiet cluster |
| A22 | `/admin/guide` | Open the link **Administrator guide** on `/help`. | Heading from the admin guide; anchors such as `#how-deleting-and-expiry-work` work. | no | none |
| A23 | any admin page | Create a Lifetime request as alice, wait. | The bell with the count and the text " Lifetime request(s) waiting" shows on every page within about 10 seconds; it goes at zero. | no | R-lifetime-req |
| A24 | `/inventory` | Read as admin. | Card lines add "on node N"; pool empty state links **Set up pools** when there are none. | no | pools |
| A25 | `/admin/fragmentation` | Open the old address, then **Observe** in the menu. | 303 to `/admin/observe/cards`; heading **Fleet overview**; a node outside OpenGPUaaS, when there is one, has its line in "Nodes outside OpenGPUaaS". | no | none |
| A26 | `/admin/observe/problems` | Open the tab **Problems**; read the row of a card with Xid 79; choose its node, click **Filter**; click **Download CSV**. | The row says what to do; the URL and the address of the file carry `node`; a file downloads. | no | a card that reports Xid 79 |
| A27 | `/admin/observe/problems` | Click the card of the problem. | Heading "Card N, ..."; the text "last error: 79". | no | as A26 |
| A28 | `/admin/overview` | Open the old address, then the tab **Over time** of Observe; click **Download CSV** of the days. | 303 to `/admin/observe/time`; heading **Over time**; each pool has "Found idle" and "Hours recorded", or "no data" with the reason, then "Demand" and "Top consumers"; a file downloads. | no | none |
| A29 | `/admin/pools` | Under **Nodes**, on a node without a reservation, click the switch **Managed by OpenGPUaaS**; **Cancel**; click it again, **Take out of OpenGPUaaS**. Then the same to bring it back: **Bring back to OpenGPUaaS**. | Page "Take node N out of OpenGPUaaS?" says "No reservation runs on it now." and that it can be undone; after Cancel the switch is still on; toast "Node taken out of OpenGPUaaS. ..."; the switch is off and the row says "Not managed". Back: page "Bring node N back to OpenGPUaaS?"; toast "Node brought back to OpenGPUaaS. ..."; the switch is on. | yes, both ways | CI only; the right to change nodes |
| A30 | `/admin/pools` | The same switch on a node with a reservation, **Take out of OpenGPUaaS**. | The page says that the reservation runs to its end, and lists it with **Delete now**; after it the row says "Leaving OpenGPUaaS - 1 reservation left, last ends DATE"; the reservation is still there. | yes | CI only; a node with a reservation |
| A31 | `/admin/pools` | The switch of a node outside OpenGPUaaS while a pod uses its GPUs. | The page says "Not possible yet", names the pod and has no button to bring the node back; **Back to the nodes** returns; nothing is written. | nothing to confirm | CI only; a node outside with a GPU pod |

**Break-glass.** The guide describes removing a stuck claim, allocation pod or finalizer with `oc` only. The portal has no page for it, so the suite has no journey. See GAP-6.

### 2.4 Bad paths

For every row the suite also applies the shared checks of section 3, except that the listed status code is expected (not an error).

| ID | Persona | Start | Steps | Expect | Fixture |
|---|---|---|---|---|---|
| B1 | alice | `/assign` | Over quota: with Q20 and one 20 GB slice held, reserve another 20 GB. | The pool's lines are greyed "over your team's limit" and a line under the list says "Your team: X of Y used in <pool>. ..."; if posted: 4xx page with that sentence, and that the request would go over the team's limit. Nothing is queued. Row is not created. | Q20, R-reserved |
| B2 | alice | `/assign` | No GPU free and team within quota: see U16. A pool alice may not use: one greyed line "<pool> - <reason>" at the end of the list, and a muted line says why. | Joins the waiting list; the greyed line cannot be chosen. | FULL-A; a pool of a higher level |
| B3 | alice | `/assign` | Tamper the form fields before **Reserve**: change the line `pick` to `<pool A>/13Gi` (not offered); `days` to `0`, `-1`, `99999`, `abc`; `name` to `Bad_Name`; `pick` to a raw pool name not in the list. | A page or inline error, no reservation: size "Pool X offers only: ..." with the offered sizes (message page or `.field-error`, 4xx); name error "Use lowercase letters, digits or hyphens. ..." (422, inline); duration refused with the bound; unknown pool refused. Status codes 400, 403 or 422 are expected here. Nothing is created. | NS-ok |
| B4 | alice | `/assign` | Tamper `namespace` to a namespace of NS-other. | 403 page titled "Not allowed", text "You are not allowed to do this in namespace X." No reservation. | NS-other |
| B5 | alice | `/assign` | Tamper `namespace` to NS-noteam. | 422 page "Namespace without a team", text "This namespace has no team yet. Ask a cluster administrator to add it to one." | NS-noteam |
| B6 | alice | `/assign` | Tamper `namespace` to NS-nolevel. | 403 page "No access level yet". | NS-nolevel |
| B7 | alice | `/namespaces` | Tamper the release link: change `NS` to a namespace of NS-other, or `uid` to a wrong value. | Other namespace: 403 "Not allowed" or 404 "Not found". Wrong `uid`: 409 page "Changed since you looked" or 404 "Already released". Nothing is released. | NS-other, R-reserved |
| B8 | alice | `/namespaces` | Tamper hidden `uid` or `generation` in the **Add days** form, then submit. | 409 page "Changed since you looked": "The reservation changed since you opened the page. Nothing was done. Look at it again." | R-reserved |
| B9 | alice | `/assign` | Double click on **Reserve** (two clicks, no wait). | Expect at most one new reservation per click, and no 5xx. The portal has no client script that disables the button (GAP-4): the suite records the count of new reservations; with a fixed `name`, the second POST gives 409 "You already have a reservation named X in NS; choose another name." | NS-ok |
| B10 | alice | `/namespaces` | Double click on **Release** on the confirmation page. | The first call releases. The second gives 404 "Already released" or lands on `/namespaces`; never 5xx; no second delete. | R-reserved |
| B11 | alice | two tabs | Open `/namespaces` in tabs 1 and 2. In tab 1 release the reservation (U14). In tab 2 click **Add days**. | Tab 2: 404 page "Already released" ("This reservation was already released, or it never existed.") with link "Back to My reservations". | R-reserved |
| B12 | alice | two tabs | Tab 1: **Add days**. Tab 2 (stale form): **Add days**. | Tab 2 either extends again or answers 409 "Changed since you looked". Never 5xx. The suite records which. | R-reserved |
| B13 | alice | `/namespaces` | After U9 or U14 (a POST that redirected), press Back, then Reload. | The browser shows `/namespaces` by GET (303 after POST); no "resubmit" dialog; no second change; the toast does not show again after reload (the flash cookie lasts one view). | after U9 |
| B14 | alice | `/assign` | After U4 reload the page with `reserved=NAME` in the URL. | The alert shows again (read only); no second reservation. | after U4 |
| B15 | alice | any | Delete the proxy's session cookie (the one the OAuth proxy sets on the portal host) and reload. | The proxy sends the browser to the OAuth login form. Log in: back to the page. A write with a stale session: 403 "Reload the page" or 401 "Sign in again" (title), never a stack trace. A form sent with no session at all stays on its page with the alert "Your session has ended" (Chromium's console error for the blocked form is the one allowed); its Sign in again link leads to the login. | none |
| B16 | alice | form page | Open `/assign` for a long time (CSRF token stale) or remove the hidden CSRF field, then **Reserve**. | 403 page "Reload the page": "This page was open too long, or your session changed." | none |
| B17 | alice | any | Open `/nope` and `/static/../etc/passwd`. | 404 page "Not found"; link "Back to Free GPUs". | none |
| B18 | alice | `/namespaces` | Make many changes quickly (about 30 **Add days** posts). | 429 page "Too many changes" with "Wait a minute and try again." (only if the limit is reached; record). | R-reserved |
| B19 | alice | `/admin/...` | POST to an admin route (for example `/admin/approvals/NS/NAME/approve`). | 404, no change. | R-lifetime-req |
| B20 | gpu-admin | `/admin/approvals` | Approve or refuse a request that gpu-admin made himself. | **Refuse** is disabled (`aria-describedby`); the portal refuses a decision by the named requester. | request by gpu-admin |
| B21 | gpu-admin | `/admin/approvals` | Tamper `uid` or `resourceVersion`, then **Approve**. | Page "Changed since you looked" (409) or "Already released" (404). | R-lifetime-req |
| B22 | gpu-admin | `/admin/teams/TEAM` | Type `abc`, `-5`, `99999999999` in **Quota override (GB of GPU memory)**, **Save**. | Inline error naming the rule ("Whole GB, at most 1048576"); status 4xx expected; nothing is written. | team |
| B23 | gpu-admin | `/admin/assignments/NS/NAME/reclaim?uid=...` | Submit with an empty **Reason**. | The browser blocks (`required`). With the check removed: 422, text "Give the reason ...". Nothing is stopped. | R-consumer |

### 2.5 Managed pools (gpu-admin, CI only)

No journey of this section runs on a cluster: a created pool uses up its technical name, and a deletion cannot be undone. `internal/portal/journeys_pools_test.go` gives the reason of each one and checks the stored objects afterwards. The operator does not run in CI, so the pages show a change as asked, not as done.

| ID | Start page | Steps | Expect | Confirm | Fixture |
|---|---|---|---|---|---|
| P1 | `/admin/pools` | **Create a pool**, choose the **Card model**, **Check**; **Cancel**; the same again, **Create pool**. | Page "Create pool MODEL?" with the file for Git; toast "Pool created. It is being prepared."; the page of the pool says "Being checked". | yes | a card model without a pool |
| P2 | `/admin/new-pool` | Double click on **Create pool**. | One pool, and its page. No error page. | yes | as P1 |
| P3 | `/admin/new-pool` | Delete the session cookie on the confirmation page, then **Create pool**. | The page says "Your session has ended". No pool. | yes | as P1 |
| P4 | `/admin/pools/POOL` | **Change the nodes**, **Only these**, tick another choice, **Check**, **Change the nodes**. | Page "Change the nodes of pool P?"; toast; the page shows the nodes wanted and those in force. | yes | a pool on two nodes, a reservation on one |
| P5 | two tabs | Tab 2 opens the page that asks for the deletion; tab 1 changes the nodes; tab 2 confirms. | Tab 2 is asked again: "This changed since you looked. Nothing was written. Read it again." | yes | a pool that nothing holds |
| P6 | `/admin/pools/POOL` | **Delete the pool** while a reservation holds it. | 409, "cannot be deleted yet"; the reservation with a link to the reservations of its namespace. Nothing is asked. | nothing to confirm | a pool with a reservation |
| P7 | `/admin/pools/POOL` | **Delete the pool**, **Cancel**; again, **Delete the pool**. | Page "Delete pool P?" says that it cannot be undone; toast; the state is "Deletion asked". | yes | a pool that nothing holds |
| P8 | `/admin/pools` | Open **Advanced settings: price entries of P**, choose **From now**, set **Cost per GB-hour**, **Add price entry**. | No start is chosen beforehand; toast "Price entry added."; no second start at once is offered, and no **Remove**. | no | a pool that never had a price |
| P9 | `/admin/pools` | Tick **Pool enabled**, **Save**; **Cancel**; the same again, **Open the pool**. | Page "Open pool P?" says what users will see, the teams with access, the price and "It opens at once."; after Cancel the pool is still closed; toast; the list says Open. | yes | a pool that lacks only the switch |

## 3. Shared checks

The suite applies these on every page it opens and after every action. They are implemented once in the suite's base helpers.

1. **A visible effect after every click.** After a click, key press or submit the suite compares the page before and after. It accepts at least one of: a URL change (path, query or hash); a change of the main region's text; a change of focus (`document.activeElement`); a new or changed message (`[role=status]`, `[role=alert]`, `[data-toast]`, `.field-error`); a changed `aria-expanded`, `aria-current`, `open` or `aria-pressed`; a download. If none changes, the click is reported as a **dead action** and the journey fails. Controls that are `disabled` are not clicked; the suite asserts they are `disabled` and that a reason is linked by `aria-describedby`.
2. **No console error.** `console.error`, uncaught exceptions and failed requests of the page's own origin fail the journey. Warnings are logged only. A listed expected failure (such as the 4xx of a bad path) is allowed by status code, not by silence: the suite names the code per step.
3. **No unexpected 4xx or 5xx.** Every response of the portal origin, for the page, its static files, its fetches and its form posts, must be 2xx or 3xx. A bad path names the code it expects (section 2.4); any other 4xx or any 5xx fails. `/favicon.ico` and `/static/*` must be 200.
4. **Axe: 0 violations.** After each page loads, and after each state change that alters the page (opening a menu or details, a confirmation page, a message page), the suite runs axe-core (`test/a11y/axe.min.js`, in both themes). The rule is zero violations of every impact, tighter than the unit check, which refuses only critical and serious. The suite records the page, theme, rule and target for each.
5. **Every destructive action goes through its confirmation page.** The suite keeps a list of the actions in section 2 marked "yes". For each, a click on the first control must not change the cluster: it lands on a confirmation page (heading names the object, text says what happens and whether it can be undone, a button with the verb, and **Cancel** or "Keep ..."), and only the button on that page writes. The suite checks by reading the object before and after the first click. The rule is held in code by `internal/portal/confirm_rule_test.go`; this check does it in the browser.
6. **Page frame.** Each page has one `<h1>`, a `<title>` ending " - OpenGPUaaS", a working **Skip to content** link, and exactly one menu entry with `aria-current="page"` (an admin confirmation page belongs to Reservations).
7. **Security headers.** The Content-Security-Policy of the response allows no inline script. The suite fails on a CSP violation report in the console.
8. **Live reload.** Pages that reload by themselves (Free GPUs, My reservations, Reservations, Pools and cards, Usage and billing, Approvals) must not reload while a field has focus or holds input; the bar **New figures: reload** shows instead. The suite types into a field of My reservations, adds a day to the reservation in a second tab so that a reload is due, and requires the bar and the typed value.

## 4. How to run

The suite lives in `test/workflows`: Node (ESM), Playwright and a Chromium-based browser, as `test/a11y` (axe-core is the file `test/a11y/axe.min.js`). The repository pins Playwright in `test/workflows/package-lock.json`. The package is installed only for tests. The lab runner also accepts a separate `node_modules` directory.

**In CI.** For ready pull requests that change the portal, a package it is built from (`go list -deps ./cmd/portal`), its dependencies, the end-to-end tests or the check itself, the verify job runs browser journeys after `make fast`; for the others its log and summary say `journeys: NOT RUN`. Each journey uses the portal handlers over local HTTPS with a fresh in-memory API and a test login. No cluster or real credentials are needed. The inventory in `internal/portal/journeys_list_test.go` accounts for every journey: each is in the CI list or has a reason to run on the lab only, and each is in the lab table or has a reason to run in CI only. A journey in none of them fails `make fast`. The lab runs 68, including the 11 that need live services or controller behaviour. It does not run `A-nodes`, which would take real nodes out of the pools that other scenarios use.

To run the CI suite locally with a Chromium-based browser already installed, start at the repository root and set `JOURNEYS_BROWSER` to the browser executable.

```sh
(cd test/workflows && PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1 npm ci --ignore-scripts --no-audit --no-fund)
JOURNEYS_BROWSER=/usr/bin/google-chrome make journeys
```

The target prints the report directory. A missing report, a skipped journey or a failed check fails the run. On failure, GitHub keeps reports and screenshots for seven days in the `journey-failures` artifact. Use the journey ID and failing step to reproduce the problem locally.

**Journeys written** (78; one module per group in `test/workflows/journeys`; a journey is `{ id, persona, needs, run }`, `needs` names the fixtures it reads; `skip` (unused now) would end a journey as skipped with its reason; `isolated` gives it a browser context of its own). The IDs of section 2 they cover:

| Module | Journeys (catalogue IDs) |
|---|---|
| `user.mjs` | `U-inventory` (U1, U2), `U-reserve-slice` (U4, U5), `U-reserve-cost` (CI only: the cost before confirming, the OpenShift AI box), `U-reserve-whole-card` (U6), `U-add-days` (U9), `U-release` (U12-U14) |
| `user2.mjs` | `U-full-pool` (U3, U16), `U-use-in-pod` (U7), `U-help-search` (F9), `U-help` (U8, U29), `U-add-days-bound` (U10), `U-extend-expired` (U11), `U-release-with-pods` (U15), `U-lifetime-request` (U17, U18), `U-ending-soon` and `U-ending-amber` (U19), `U-past-reservations` (U22), `U-billing` (U23, U24), `U-limit-table` (U25), `U-no-team` (U26), `U-theme` (U27), `U-sign-out` (U28), `U-no-reload-while-typing` (check 8), `U-idle-warning` (U20), `U-usage-range` (U21), `U-show-sizes` (F3), `U-offline-pool` (U30) |
| `admin.mjs` | `A-home` (A1), `A-reservations` (A2, A3), `A-pools-and-cards` (A11), `A-teams-namespaces` (A10) |
| `admin2.mjs` | `A-renew` (A4, A5), `A-delete` (A6), `A-reclaim` (A7), `A-make-lifetime` (A8), `A-past` (A9), `A-pool-settings` (A12, A13), `A-price` (A14), `A-maintenance` (A15, A16), `A-usage` (A17, A18), `A-observe` (A25-A28), `A-settings` (A19-A21), `A-guide` (A22), `A-inventory` (A24) |
| `nodes.mjs` (CI only) | `A-nodes` (A29-A31) |
| `team.mjs` | `T-approve-lifetime` (T1, A23), `T-approve-needs-limit` (T2), `T-refuse-lifetime` (T3), `T-team-quota` (T5, T6, T9), `T-team-switches` (T7, T8), `T-namespace-labels` (T10-T12), `B-own-request` (B20), `B-approve-stale` (B21), `B-team-quota-invalid` (B22) |
| `bad.mjs` | `B-other-team-namespace` (B4, B7), `B-invalid-values` (B3), `B-double-click` (B9), `B-back-reload` (B13, B14) |
| `bad2.mjs` | `B-over-quota` (B1), `B-no-access` (B2), `B-no-team-no-level` (B5, B6), `B-stale-forms` (B8), `B-release-twice` (B10), `B-two-tabs` (B11, B12), `B-session-expiry` (B15), `B-csrf` (B16), `B-not-found` (B17), `B-rate-limit` (B18), `B-admin-routes` (T4, B19), `B-reclaim-no-reason` (B23) |
| `pools.mjs` (CI only) | `P-create` (P1), `P-double-click` (P2), `P-session-ended` (P3), `P-nodes` (P4), `P-two-tabs` (P5), `P-delete-blocked` (P6), `P-delete` (P7), `P-first-price` (P8), `P-open` (P9) |

**Not automated.** The break-glass path (GAP-6) has no page. Parts of journeys that wait on a decision of the cluster are covered where the page shows it (the status `Ready to use`); the stale-session write of B15 (403 or 401 with a stale session) and the reservation that shows "Maintenance DATE" on a user's page (A15) are not walked.

**Deviations from the catalogue.** A12 changes the display name only: a quota entered on a pool without a limit lowers it, and the page then asks first (A13 walks that page and leaves). A21 opens the MIG switch and presses **Keep ...** only when the administrator already has the right to switch; otherwise the journey is A20 (read only card, 403 on the address). A MIG switch is never confirmed. A journey that edits a pool (A12-A16) restores the pool object when it ends. B7 walks the foreign namespace only; B18 records the statuses and fails on a 5xx, because the limit may not be reached. The "Switch every pool on" of T8 is the button **Switch the pools back**.

**Through the e2e suite** (the way to run it: it makes and removes the fixtures, and checks the cluster afterwards):

```sh
export E2E_USER_PASSWORD=...            # as for every e2e scenario; never on a command line
export E2E_WORKFLOWS_NODE_MODULES=/path/to/node_modules   # default: test/a11y/node_modules
export A11Y_BROWSER=/path/to/chromium-based-browser       # default: Edge at its Windows path
go test -count=1 -v -tags 'e2e' -run 'TestWorkflows' -timeout 60m ./test/e2e/            # all journeys but the CI-only ones, one by one, about 47 minutes
E2E_WORKFLOWS_WORKERS=4 go test -count=1 -v -tags 'e2e' -parallel 4 -run 'TestWorkflows' -timeout 90m ./test/e2e/   # 4 at a time
go test -count=1 -v -tags 'e2e' -run 'TestWorkflows/U-release' -timeout 30m ./test/e2e/  # one; a group by regular expression: -run 'TestWorkflows/(U-release|A-renew)$'
```

The test fails, naming the variable to set, when node, Playwright or the browser is missing; it never skips. It needs what the other portal scenarios need (the portal route, the two users, empty pools); it makes each worker's administrator a portal administrator with `scripts/grant-admin.sh` for the run and removes only the subjects it added.

**In parallel.** `E2E_WORKFLOWS_WORKERS` (1 to 4, default 1) is how many journeys run at once. Worker 1 is `alice` and `gpu-admin`; worker k is `alice-k` and `gpu-admin-k`, which must exist with the same password (`E2E_USER_PASSWORD`): the portal keeps sessions, the admin grant and the write rate limit per user, so two journeys never share one. A user's next journey opens the portal only once the portal's per-user cache (`--sar-cache-ttl`, read from the portal Deployment) of the last one has expired; otherwise it reads the last journey's deleted namespaces. Every journey makes its own namespaces, teams and reservations for its worker's users. The journeys marked `serial` in `workflowJourneys()` (test/e2e/workflows_test.go, each with its reason) run first, alone, as worker 1: they change cluster settings or a pool, fill a pool, end a session on purpose, walk into the rate limit or read a cluster-wide count. Give `go test` a `-parallel` at least as high as the workers. Before the parallel journeys the test checks that the first pool has 2 free slices per worker and the third pool 2 free cards, and names what holds them otherwise. `E2E_WORKFLOWS_OUT` names the folder for the reports and screenshots (default: a temp folder, logged); `E2E_IDENTITY_PROVIDER` names the identity provider when the login offers a list. Journeys that need empty pools (`U-full-pool` fills the first pool with another team's reservations) fail the run for the others when a standing reservation exists. The build tag is `e2e` without `dynamic`: the journeys assume the static MIG layout of section 1.

**By hand**, against a portal whose fixtures exist (a fixtures file names them):

```sh
export WF_USER_TEAM=... WF_USER_ADMIN=... WF_PASSWORD=...   # exported, never typed inline (shell history)
node test/workflows/run.mjs --base https://<portal host> --browser <browser> \
  --node-modules <dir> --journey U-inventory,A-home --fixtures fixtures.json --out out
```

| Flag or variable | Meaning |
|---|---|
| `--base` | Portal URL, `https://host`. |
| `--browser` | Chromium-based browser executable. |
| `--node-modules` | Folder that holds `playwright` (else `NODE_PATH`). |
| `--journey ID[,ID]` | Journeys to run (default all). |
| `--fixtures file` | JSON of the names the journeys need: `namespace`, `otherNamespace`, `team`, `poolSlice`, `poolWhole`, `reservation`. A journey whose `needs` are missing fails. |
| `--out dir` | Report and screenshots. |
| `--host-rules` | Chromium host-resolver rule for a test machine that cannot resolve the cluster domain, for example `MAP *.apps.example.com 10.0.0.1`. |
| `--axe-fail` | Impacts that fail a journey (default `critical,serious`; every impact is in the report). |
| `WF_USER_TEAM`, `WF_USER_ADMIN` | User names of the team user and the administrator. |
| `WF_PASSWORD` | The shared password. Read from the environment only; the report and the console are scrubbed of it and of both names. |
| `WF_IDP` | Identity provider to pick when the OAuth server shows a list (default `htpasswd`). |

The certificate of the portal is not checked (`ignoreHTTPSErrors`; the lab router's is self-signed): use the runner on test clusters only.

**Findings the suite reports.** A check that carries a defect ID (`F1`..`F22` of the exploratory pass, `N1` found by the suite) shows it in the failure line and in the report's `finding` field. Each assertion states what the fix for that finding does, so it is red on a tree without the fix and green with it; none is weakened. Where the fix is:

| ID | Journey | Asserted |
|---|---|---|
| F1 | `B-over-quota` | A refusal is an error alert, shows no Failed row and no raw pool name. |
| F2 | `U-reserve-slice`, `U-reserve-whole-card` | The alert after Assign GPU carries no status, or one that is not Waiting on a free pool. |
| F3 | `U-show-sizes` | No Show sizes button is left (F9 PR 3): the one list offers the rows of the whole-card and the sliced pools at once. |
| F4 | `U-inventory`, `U-reserve-slice` | Every time names its zone. |
| F5 | `U-sign-out` | The header Sign out leads to the confirmation page. |
| F6 | `A-reclaim` | Past reservations says the reclaim reason is not kept and where to ask. |
| F7 | `U-inventory` | The quota tile names every team of the user. |
| F8 | `B-rate-limit` | Refused posts do not use up the write budget (no 429 over 45 refusals). |
| F9 | `A-pools-and-cards` | A pool shows its cards once. |
| F10 | `U-reserve-whole-card` | Billing says "none" for card-hours a pool does not bill, never a 0 beside GB-hours. |
| F11 | `B-invalid-values` | A refused duration names the bounds ("from 1 to N"); the days hint does not mention 24h. |
| F12, F13, F14 | `U-full-pool`, `U-reserve-whole-card`, `U-lifetime-request` | One sentence for the waiting list; "1 whole card"; one line per GPU type in the Lifetime hint. |
| F17 | `B-stale-forms` | A release link without uid opens the confirmation of the current version. |
| F18 | `A-teams-namespaces` | A disabled form gives its reason by `aria-describedby`. |
| F20 | `A-reservations` | History shows plain words, not controller names. |
| F22 | `A-renew` | A bare number is refused, the form shows again with the typed value and a hint about the unit. |
| N1 | `B-approve-stale` | Approve and Refuse with a wrong uid answer 409 "Changed since you looked". |

**Decided by design, asserted the other way.** F16: the time left on the card's dates line turns amber under a quarter of the span and there is no separate expiry warning (decision 37): `U-ending-soon` asserts it is not amber with most of the span left, `U-ending-amber` that it is amber under a quarter.

**Not asserted, by decision.** F19: every portal form shows its error at the address it was posted to, so a reload resubmits; a portal-wide change is left to the owner, so `B-team-quota-invalid` asserts the refusal, the message and that nothing is written, not the address. F15 and F21 have no script (a switched-off team's limit text, chart axes).

The race behind one early flake is not a defect the suite tags: an Approve sent within seconds of a new request can answer 409 because the controller writes to the reservation meanwhile; the fixtures wait for the reservation to settle.

**Report.** `<out>/workflows-report.json` has, per journey: `id`, `persona`, `status` (`pass` or `fail`), `failingStep`, `error`, `failures` (`check`, `step`, `message`), `axe` (every violation of every impact: step, URL, theme, rule, impact, target), `notes` (page-frame observations that do not fail: not one `h1`, a title that does not end " - OpenGPUaaS", two current menu entries) and `screenshots`. A screenshot is written at the end of each journey and at each failure (at most five). A skipped journey has `status` `skipped` and its reason in `error`. Exit code: 0 all journeys pass (skipped ones do not count), 1 one fails, 2 the tooling failed (Playwright, the browser, a login, an unknown journey).

**The shared checks of section 3 as implemented** (`test/workflows/lib/checks.mjs`; every journey step goes through them):

- Check 1 (a visible effect after a click): `dead-action`. The URL, the main text, the focus (not the clicked control itself), a message (`[role=status]`, `[role=alert]`, `[data-toast]`, `.field-error`), an `aria-expanded`, `aria-current`, `aria-pressed` or `open` state, or a download must change within 3 seconds. Browser Back and Reload are exempt.
- Check 2 (console): `console`. Console errors of the portal origin, uncaught exceptions and any browser dialog (the portal confirms on a page, never in a dialog); a CSP violation is a console error, so check 7 is covered. A failed resource is reported once, as `http`. One exception, by exact text and once: the `console` option of `act` names the one error a step causes on purpose (B15's form sent without a session, which `form-action 'self'` blocks); it holds until the next `goto`, `reload` or `act` starts, since the browser logs it only when the proxy's answer arrives.
- Check 3 (status): `http`. Every response of the portal origin must be below 400 unless the step names the code (`expect`). A request that fails at the network is a failure.
- Check 4 (axe): `axe`, in both themes, once per page of a journey (and again where a journey forces it, for an opened menu or a confirmation page). Only the impacts of `--axe-fail` fail; the catalogue's target of zero violations of every impact is read from the report.
- Check 5 (confirmation): `confirmation`. `destructive()` opens a confirmation page, checks the heading, what it says, the verb's button and **Cancel**, and that the first click wrote nothing; only `confirm()` writes. Any POST to a release, delete or reclaim route that answers with a redirect without `confirm=yes` fails. The routes that ask only when a change reduces something (renew, team and pool saves, namespace moves) are for the journeys of part 2.
- Check 6 (page frame): notes only. It stays so until a run against the lab shows that no note is a false alarm (the confirmation pages and message pages may legitimately have no current menu entry).
- Checks 7 and 8: check 7 as above; check 8 (live reload while typing) is the journey `U-no-reload-while-typing`.

**Differences found while writing the journeys** (page wins, see section 5): after Reserved the status label reads **Ready to use**, not "Reserved"; the portal's Extend route is `/extend` and the button **Add days**.

## 5. Differences between the guides and the portal

GAP lines. Each is a behaviour the guides name that the portal does not offer, or the reverse.

- **GAP-1** Team admin: the task and the guides' phrase "team" suggest a team role. The portal has none: Approvals, team quota and namespace labels need `opengpuaas-admin` (journeys T1-T12 run as the administrator).
- **GAP-2** Notebook: the user guide says "a notebook pod among them" and gives YAML. The portal shows a pod snippet and a link to examples; it has no notebook button, no launch and no URL of a notebook.
- **GAP-3** User renewal: the portal has a user route `POST /namespaces/{namespace}/assignments/{name}/renew` but My reservations offers only **Add days** (extend). The user guide says "extend ... press **Extend**" and, in the card chips, "cannot be extended or renewed". A user cannot shorten a reservation in the page (only an administrator: A5). The label in the guide (**Extend**) is **Add days** on the page.
- **GAP-4** Double submit: the portal has no script that disables **Assign GPU** after a click. B9 records what happens.
- **GAP-5** Reserve result: the user guide says "Press **Assign GPU**. My reservations opens with the new reservation." The portal redirects to `/assign?...&reserved=NAME`, shows the alert "Reservation requested: ..." with a link **See it on My reservations**; My reservations opens only after that link.
- **GAP-6** Break-glass, finalizer removal and the `oc annotate` path of Reclaim are guide text for `oc`; no portal page exists. No journey.
- **GAP-7** Admin guide names the menu **Teams**, **Namespaces**, **Pools**, **Overview**, **Billing**; the portal menu has **Teams and namespaces**, **Pools and cards**, **Usage and billing** (the guide says the old addresses lead to the new pages; `/admin/billing` does, A18). The guide step "Open **Namespaces**" and "Open **Pools**" therefore use other words on the page.
- **GAP-8** The guides call the object a "pool" in most steps; the user pages label it **GPU type** (form legend, quota table, messages). Messages differ too: the guide quotes "Quota reached: no new reservation in this pool until the team frees some" for My reservations, the page says "Limit reached: no new reservation of this GPU type until the team frees some" (the admin pages use the guide's words); the guide says "GPU quota of team", the page says "GPU limit of team".
- **GAP-9** Resolved in 0.3. The admin guide and renewal field both say **New total duration**.
- **GAP-10** The Free GPUs page hides node names from users (user guide, correct); the admin's Free GPUs adds "on node N" (A24), which the admin guide does not mention.

Not checked: the exact label of the confirm button for every reducing change on Pools (it is "Save" in code), the visible text of the Home rows beyond the three seen, and whether the `Duration` field is days or free text for alice (the page picks by pool; the suite finds the field by its label, **Duration in days** or **Duration**).
