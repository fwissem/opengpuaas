# Reserve a GPU

<!-- part 41 -->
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
