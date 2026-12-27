# Quotas and costs

<!-- part 208 -->
## Past reservations

Each namespace on [My reservations](/namespaces) whose reservations you may see ends with **Past reservations**, collapsed: the reservations of that namespace that ended this month or last month while it belonged to its team now, newest first, at most 20 (as in Billing, a namespace's reservations from another team are not shown). Each row gives the name, the pool and slice, when it started and ended, and how it ended: **Released** (by you, a teammate or an administrator), **Expired**, **Idle** (released for inactivity), **Reclaimed** (by an administrator, "Reclaim now") or **Deleted** (removed without the platform's release). Only a reservation that held a GPU is listed. Older reservations are in the exports of [Billing](/billing), as far back as your administrator keeps the billing records (13 months unless changed).

## What your team is billed

Open [Billing](/billing). Choose the month: the page shows what your team reserved, by namespace, pool, card model or kind, in GB-hours (also card-hours for reservations in a whole-card pool; a slice the size of a card counts in GB-hours only) and what it costs: in the currency of the prices, for example EUR, or in cost units, which are not money, where a price has no currency. What is reserved is billed, whether the GPU is used or not; the GPU activity is shown beside it, never billed. Hours without a price weight are shown as unpriced, not as zero. The exports (CSV or JSON) list every billable interval of the month; they hold only the namespaces whose reservations you may list. A month still running grows until it closes. The figures have 6 decimals, rounded half to even; the exports give times in UTC (RFC 3339) and the price weight of each row; a file holds at most 50 000 rows.

Your administrator can choose not to bill a card while it is unhealthy. The message on your reservation then says so. Of a reservation of several whole cards only the unhealthy ones are not billed, and the export shows the number of cards that were billed. A card that was already unhealthy when you got it is billed until it has recovered once. If the message says that Kubernetes evicts your pods, release the reservation and reserve again: its healthy cards are still billed.
