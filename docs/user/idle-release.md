# Idle reservations

<!-- part 221 -->
## Idle reservations

A reservation whose GPU shows no activity for a while (4 hours unless your administrator changed it) is marked **Idle**, for you and for the administrators.

1. The page says since when no GPU use was seen, and an event says it once.
2. If you no longer need the GPU, release the reservation, so that others can use it.
3. If you still need it, do nothing. The mark goes away when the GPU is used.

An idle reservation is never released for it: it keeps its normal end date. While the activity cannot be measured, nothing is flagged.

## Read your usage charts

Each reservation that holds a GPU has a **Usage** block on [My reservations](/namespaces). The portal draws the charts itself, from the history the platform keeps for each reservation. They need no JavaScript.

1. **GPU memory used**, in GB, against the reserved size, drawn as a line "Reserved 20 GB".
2. **GPU use**, in percent. The line "Below 1 % counts as no activity" marks what the platform calls idle: time under it counts toward the idle flag.
3. **GPU power draw**, in watts, only for whole cards and only where the cluster's monitoring gives it.
4. The marks on the time axis: **Flagged idle** when the reservation was flagged idle; **Ends** at the end date, and **Deleted** at the deletion date of an expired reservation.
5. Beside the charts: the peak memory, the peak and average GPU use, and the last activity.
6. **Last 24 hours** and **Last 14 days** switch every chart of the page. The 24 hours are in 5-minute steps by default, the 14 days by the hour. Each reservation's row also has a small line of its GPU use over the last 24 hours.
7. **Show as table** opens the same figures as a table, for a screen reader or to copy them.

A new reservation reads "No measurements yet. The first is expected at" and a time; once that time has passed without a reading, "Nothing measured yet." A reservation that no pod uses yet reads "No pod uses this reservation yet, so there is nothing to measure." "Usage is not measured on this cluster." means the cluster has no activity source: nothing is flagged idle there. A gap in a line is a time without a reading. The charts show your own namespaces' reservations only.
