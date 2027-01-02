# Observe

<!-- part 121 -->
### Observe the fleet and solve its problems

Open **Observe** in the Administration menu. Its pages only read: nothing on them changes a card or a reservation. Choose a node, a model, a pool or a team and press **Filter** to narrow any of them.

- **Overview**: how many slices and whole cards are free, reserved, in use and idle, how many cards are unhealthy, then the cards of each model.
- **Cards**: one row per card, 64 a page: who holds it, its compute, memory, temperature and power with their age, its errors and its health. Press the card's name for its slices, its driver and the recent events of its reservations.
- **Problems**: what is wrong now, the worst first, each with its place, since when, and what to do. A team's filter keeps its reservations, the cards it holds something on and their nodes.
- **Over time**: for each pool, the last 30 UTC days with today: the memory held and found idle, the requests refused and the wait, and the teams that reserved the most GB-hours. Four pools a page. A line above them adds up the demand of all pools in the last 24 hours; over 30 days it is per pool only. The filters choose the pools; the figures are always those of the whole pool, and a team's filter shows that team alone among the consumers. A card's last 24 hours and 14 days are on the card's own page.

To solve a problem:

1. Open **Problems** and start with the first row.
2. Read **What to do**. Before a step that stops work on a card, press the card's name and warn the teams that hold it.
3. Load the page again after the repair. A problem read from the state of the cluster leaves the list when that state is good again. One marked "from an event" leaves it when the cluster drops the event, after some hours.

How to read the figures:

- "no data" is never zero: the reason stands beside it. A card whose last reading is older than about 15 minutes shows only when it was last read. A card that fell off the bus still reports its last error: the page then shows the error alone.
- "last error: 79" is the code of the last Xid error the card reported, not a number of errors. The code can stay after the repair, until the card is reset or the node restarts.
- Uncorrected memory errors need the counter `DCGM_FI_DEV_ECC_DBE_AGG_TOTAL` in the metrics of the DCGM exporter. Without it the card's own page says "not collected", and the Cards page leaves them out.
- A cluster with more than 512 cards: only the first 512 get new figures, errors and charts, in the order of the pool list and, in a pool, of the cards' identity. The others show "past the 512 cards that have a usage history", and a line above says how many they are. When cards before them come or go, the choice can move by as many cards. A card that loses its place keeps its history for about 24 hours, and **Problems** still shows the errors read before.
- Nodes outside OpenGPUaaS have their own table. They are not in the figures, unless their line says so.
- Over time, "Found idle" is memory whose reservation showed no GPU activity for the whole idle threshold. The real idle share can be higher, and "Held, not found idle" is no proof of use. 0 % is a measurement; "no data", "–" or a gap in a chart is not.
- "Idle share (estimate)" is a range: the low end was found idle, the rest had no data. There is no share when over half of the memory held had no data. "At least" and "at most" mean that older hours do not say what was measured.
- Use by the hour, over 14 days and sometimes in the last 24 hours, is a mean: it can hide a few minutes of work, and the page says so.
- A line above the table names what could not be read. The list is then not complete.

**Download CSV** above a table gives its rows with the same filters: the cards of the page shown, and at most 2,000 problems. **Over time** has three files for the pools of the page shown: the capacity by the hour, the idle share and demand by the day, and the top consumers; a card's page has its use over the window chosen. An empty cell is no data, never 0, and the last column says why. The last lines of the file say what is missing from it. The portal's log keeps who downloaded which table, with the filters.
