# Extend or renew

<!-- part 173 -->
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
