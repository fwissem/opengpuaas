# Backup and restore

<!-- part 602 -->
## Back up and restore the billing records

Each `GPUUsageRecord` object in the application namespace holds the times, the size, the team and the price of one reservation. These records alone give the same bills again. The files of **Usage and billing** are for your billing system: they cannot be restored. A backup of the cluster's etcd holds the records too, but restoring it takes the whole cluster back to that moment.

The commands need `oc` and bash. They use the application namespace `opengpuaas`. Run all commands of a part in the same folder.

### Save the records every day

What is not saved is lost: a daily backup loses at most a day of bills.

1. Make a new folder that only you can read. The files name teams, namespaces and reservations. They hold no password.

   ```sh
   umask 077 && mkdir billing-backup && cd billing-backup
   ```

2. As a portal administrator (`opengpuaas-admin`) or a cluster administrator, save the time, by the cluster's clock, then the records, the pools and the teams. Go on only when it says "SAVED", with the number of records you expect.

   ```sh
   oc auth whoami -o jsonpath='{.metadata.creationTimestamp}' > backup-time.txt && grep -q 'Z$' backup-time.txt &&
   oc get gpuusagerecords.opengpuaas.io -n opengpuaas -o yaml > billing-records.yaml &&
   oc get gpupools.opengpuaas.io -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.uid}{"\t"}{.spec}{"\n"}{end}' > pools.txt &&
   oc get gputeams.opengpuaas.io -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.spec}{"\n"}{end}' > teams.txt &&
   sha256sum backup-time.txt billing-records.yaml pools.txt teams.txt > checksums.txt &&
   echo "SAVED: $(grep -c '^  kind: GPUUsageRecord$' billing-records.yaml) records"
   ```

3. As a cluster administrator, and again after each change of a setting or a namespace label:

   ```sh
   oc get configmap opengpuaas-policy-params -n opengpuaas -o yaml > settings.yaml &&
   oc get namespaces --show-labels > namespaces.txt &&
   sha256sum settings.yaml namespaces.txt > checksums-settings.txt && echo "SAVED"
   ```

   Keep your overlay or your `OpenGPUaaS` object too: the installation needs it.
4. Copy the folder off the cluster, and keep the two checksum files in another place too. Whoever changes a file changes the bills.
5. Each month, export the month that ended from **Usage and billing** and keep the file: it proves a restore. When **Usage and billing** shows a warning for the current month, export that month with the backup too: some hours that are set aside are charged again after a restore (step 11 below).

### Restore them

Only a cluster administrator can. These steps only add records that are missing. They never change, close or delete a record that is in the cluster, also not one that they added, so you can repeat them. When a step does not say what is written here, stop and find out why. One message is no fault: "no objects passed to create" means that the backup has no record that had ended. Go on with the next step.

1. On a new cluster, install the same version, in the same namespace, with the saved settings. **Do not set the team labels of the namespaces yet:** without them nobody can reserve a GPU while you restore.
2. Compare the two checksum files with the copies you keep in the other place. Then, in the folder of the backup, check that this is the right cluster, that the files are the saved ones and that the records file holds billing records only. It must say "FILE OK", with the number of records of the backup.

   ```sh
   oc whoami --show-server
   sha256sum -c checksums*.txt &&
   oc create --dry-run=client -f billing-records.yaml -o jsonpath='{.kind} {.metadata.namespace}{"\n"}' > kinds.txt && [ "$(sort -u kinds.txt)" = "GPUUsageRecord opengpuaas" ] && echo "FILE OK: $(grep -c . kinds.txt) records"
   ```

3. Compare the retention with the oldest month in the backup. No number before "months" means 13. The controller deletes a record that ended before the retention, counted from today: 10 minutes after it starts, then every day. If you still need older months, set a longer retention first.

   ```sh
   oc get configmap opengpuaas-policy-params -n opengpuaas -o jsonpath='{.data.billingRetentionMonths}{" months\n"}'
   oc create --dry-run=client -f billing-records.yaml -o jsonpath='{.metadata.labels.billing\.opengpuaas\.io/end-month}{"\n"}' | sort | head -n 1
   ```

4. Only when pools or teams are lost too, and then before anything else: the controller has made a lost pool again, open and without its price and quota. The script closes such a pool, puts its settings and the missing teams back, checks them, and opens the pool last. While a pool is closed its running reservations go on, and new requests are refused or wait. A pool or team that was not lost, or that somebody has changed since, is kept; "DIFFERENT" says that it is not as in the backup. A price counts again from the moment the controller sees it, while the pool is still closed; step 10 lists the hours without one. The discount of a lost team, too, counts again only from the moment the team is back: the hours in between cost the full price, and **no list shows them**. Look them up in the export, and take off what `discounts` in `teams.txt` says for that team.

   ```sh
   cat > restore-pools.sh <<'EOF'
   set -euo pipefail
   P=gpupools.opengpuaas.io END=$(cat backup-time.txt)
   # change <pool> <version read> <mark> <settings>: refused when the pool changed since it was read.
   change() { oc patch $P "$1" --type=merge -p "{\"metadata\":{\"resourceVersion\":\"$2\",\"annotations\":{\"opengpuaas.io/restore\":$3}},\"spec\":$4}" < /dev/null > /dev/null; }
   version() { oc get $P "$1" -o jsonpath='{.metadata.resourceVersion}' < /dev/null; }
   : > lost-pools.txt
   while IFS=$'\t' read -r name uid saved; do
     row=$(oc get $P "$name" -o go-template='{{.metadata.uid}} {{.metadata.generation}} {{.metadata.resourceVersion}} {{with .metadata.annotations}}{{index . "opengpuaas.io/restore"}}{{end}}' < /dev/null)
     read -r now generation version mark <<< "$row"
     spec=$(oc get $P "$name" -o jsonpath='{.spec}' < /dev/null)
     if [ "$now" != "$uid" ] && { [ "$generation" = 1 ] || [ "$mark" = closed ]; }; then
       change "$name" "$version" '"closed"' '{"enabled":false}'
       printf '%s\t%s\n' "$name" "$saved" >> lost-pools.txt; echo "closed     pool $name"
     elif [ "$spec" = "$saved" ]; then echo "same       pool $name"; else echo "DIFFERENT  pool $name: kept"; fi
   done < pools.txt
   while IFS=$'\t' read -r name saved; do
     closed=${saved/\"enabled\":true/\"enabled\":false} v=$(version "$name")
     change "$name" "$v" '"closed"' "$closed"
     spec=$(oc get $P "$name" -o jsonpath='{.spec}' < /dev/null)
     [ "$spec" = "$closed" ] || { echo "STOPPED: pool $name does not have its saved settings"; exit 1; }
     echo "put back   pool $name"
   done < lost-pools.txt
   while IFS=$'\t' read -r name saved; do
     spec=$(oc get gputeams.opengpuaas.io "$name" --ignore-not-found -o jsonpath='{.spec}' < /dev/null)
     if [ "$spec" = "$saved" ]; then echo "same       team $name"
     elif [ -n "$spec" ]; then echo "DIFFERENT  team $name: kept"
     else echo "{\"apiVersion\":\"opengpuaas.io/v1alpha1\",\"kind\":\"GPUTeam\",\"metadata\":{\"name\":\"$name\"},\"spec\":$saved}" | oc create --validate=strict -f - > /dev/null; echo "added      team $name"; fi
   done < teams.txt
   oc get gpureservations.opengpuaas.io -A -o go-template='{{range .items}}{{.spec.pool}} {{.metadata.creationTimestamp}} {{.metadata.namespace}}/{{.metadata.name}}{{range .status.conditions}}{{if and (eq .type "Reserved") (eq .status "True")}} holds a GPU since {{.lastTransitionTime}}{{end}}{{end}}{{"\n"}}{{end}}' > reservations.txt
   while read -r pool created what; do
     if [[ "$created" > "$END" ]] && cut -f1 lost-pools.txt | grep -qxF "$pool"; then echo "CAME IN    pool $pool, $created, $what" | tee -a came-in.txt; fi
   done < reservations.txt
   while IFS=$'\t' read -r name saved; do
     on=true; [[ "$saved" == *'"enabled":true'* ]] || on=false
     v=$(version "$name"); change "$name" "$v" null "{\"enabled\":$on}"; echo "enabled=$on  pool $name"
   done < lost-pools.txt
   echo "DONE"
   EOF
   ```

   ```sh
   bash restore-pools.sh
   ```

   It must end with "DONE". If it stops before, the pools it closed stay closed: nobody gets a new GPU there, and what runs goes on. Correct the error it shows and run it again; do not change these pools meanwhile. "CAME IN" lines, also in `came-in.txt`, are reservations made in a lost pool since the backup. Some may have come in without a quota or a right check while the pool was open: look at each one.
5. Add the records that had ended. It must say "DONE". Records that are in the cluster are kept as they are. `--validate=strict` stops the restore when this version does not know a field of the backup.

   ```sh
   oc create --validate=strict -f billing-records.yaml -l 'billing.opengpuaas.io/end-month!=open' > created.txt 2> refused.txt
   added=$(grep -c created created.txt) kept=$(grep -c AlreadyExists refused.txt) all=$(grep -vc '/end-month: open$' <(grep '/end-month: ' billing-records.yaml))
   grep -v AlreadyExists refused.txt
   if [ $((added + kept)) = "$all" ]; then echo "DONE: $added added, $kept kept"; else echo "STOPPED: $added added, $kept kept, of $all"; fi
   ```

6. Add the records that had not ended. First write this file, once:

   ```sh
   cat > restore-open.sh <<'EOF'
   set -euo pipefail
   R=gpuusagerecords.opengpuaas.io END=$(cat backup-time.txt) NOW=$(oc auth whoami -o jsonpath='{.metadata.creationTimestamp}')
   if [[ ! "$END" =~ ^20[0-9-]{8}T[0-9:]{8}Z$ || "$END" > "$NOW" ]]; then echo "STOPPED: the time of the backup, '$END', is wrong or later than now, $NOW"; exit 1; fi
   INTERVALS='{{range .spec.intervals}}{{.start}} {{.team}} {{.organisation}} {{.level}} {{.kind}} {{.costPerGBHour}} {{.costPerCardHour}} {{.currency}} {{.levelFactor}} {{.discountPercent}} {{or .pausedCards 0}}{{"\n"}}{{end}}'
   by_hand() {
     echo "BY HAND  $rns/$rname: $1"
     oc create --dry-run=client -f one.json -o go-template='{{$r := .spec}}{{.spec.reservation.namespace}}/{{.spec.reservation.name}}: memory {{.spec.memory}}{{with .spec.cards}}, {{.}} whole cards{{end}}{{"\n"}}{{range .spec.intervals}}  {{.start}} to {{if .end}}{{.end}}{{else}}the backup{{end}}, team {{.team}}, price {{or .costPerGBHour "none"}} a GB-hour, {{or .costPerCardHour "none"}} a card-hour{{with .currency}}, in {{.}}{{end}}{{if .levelFactor}}, x {{.levelFactor}} for level {{.level}}{{end}}{{with .discountPercent}}, {{.}} % off{{end}}{{if .undated}}, NOT CHARGED: undated{{end}}{{if .wrongEnd}}, NOT CHARGED: wrong end{{end}}{{if and .pausedCards $r.cards}} PAUSED {{$r.memory}} {{$r.cards}} {{.pausedCards}}{{end}}{{"\n"}}{{end}}{{range .spec.overruns}}  NOT CHARGED after {{.possibleEnd}}: the hours that start {{.start}}{{"\n"}}{{end}}' |
       awk '# Cards whose billing was paused: the size without them.
         match($0, / PAUSED .*$/) { split(substr($0, RSTART + 1), p, " "); n = p[4] + 0 < p[3] + 0 ? p[3] - p[4] : 0; unit = p[2]; sub(/^[0-9.]+/, "", unit)
           $0 = substr($0, 1, RSTART - 1) ", ONLY FOR memory " p[2] / p[3] * n unit ", " n " whole cards" }
         { print }' >> by-hand.txt
   }
   : > by-hand.txt
   if ! grep -q '/end-month: open$' billing-records.yaml; then echo "DONE: the backup has no record that had not ended"; exit 0; fi
   oc create --dry-run=client -f billing-records.yaml -l billing.opengpuaas.io/end-month=open -o jsonpath='{@}{"\n"}' > open.txt
   while read -r record; do
     printf '%s\n' "$record" > one.json
     row=$(oc create --dry-run=client -f one.json -o go-template='{{.metadata.name}} {{.spec.reservation.namespace}} {{.spec.reservation.name}} {{len .spec.intervals}}{{range .spec.intervals}} {{.start}} {{if .end}}{{.end}}{{else}}open{{end}}{{end}}')
     read -r name rns rname n rest <<< "$row"
     start=$(echo "$rest" | awk '{print $(NF-1)}') last=$(echo "$rest" | awk '{print $NF}')
     # A record of this reservation is in the cluster: it is never touched.
     oc get $R "$name" -n opengpuaas --ignore-not-found -o go-template="$INTERVALS" < /dev/null > now.txt
     if [ -s now.txt ]; then
       oc create --dry-run=client -f one.json -o go-template="$INTERVALS" > saved.txt
       if grep -vxFf now.txt saved.txt > /dev/null; then by_hand "its record was written again and lacks hours of the backup"; else echo "kept     $rns/$rname"; fi
       continue
     fi
     row=$(oc get gpureservations.opengpuaas.io "$rname" -n "$rns" --ignore-not-found -o go-template='{{.metadata.uid}}{{range .status.conditions}}{{if eq .type "Reserved"}} {{.status}} {{.lastTransitionTime}}{{end}}{{end}}' < /dev/null)
     read -r uid held since <<< "$row" || true
     if [ "$uid" != "$name" ]; then
       # The reservation is gone: the record is added already closed, at the time of the backup.
       i=$((n - 1)) close="" end=$last
       if [ "$last" = open ]; then
         end=$END; if [[ "$end" < "$start" ]]; then end=$start; fi
         close="{\"op\":\"add\",\"path\":\"/spec/intervals/$i/end\",\"value\":\"$end\"},{\"op\":\"add\",\"path\":\"/spec/intervals/$i/closeReason\",\"value\":\"Orphaned\"},"
       fi
       # The end month is that of the latest end: with a wrong clock it need not be the last one.
       latest=$( { printf '%s\n' $rest | awk 'NR % 2 == 0 && $0 != "open"'; echo "$end"; } | sort | tail -n 1)
       oc patch --local -f one.json --type=json -o json -p "[$close{\"op\":\"add\",\"path\":\"/spec/endReason\",\"value\":\"Orphaned\"},{\"op\":\"replace\",\"path\":\"/metadata/labels/billing.opengpuaas.io~1end-month\",\"value\":\"${latest:0:7}\"}]" > closed.json
       oc create --validate=strict -f closed.json > /dev/null
       echo "closed   $rns/$rname at $end, record $name"
     elif [ "$last" = open ] && { [ "$held" != True ] || [[ "$since" > "$END" ]]; }; then
       by_hand "it lost its GPU after the backup"
     else
       oc create --validate=strict -f one.json > /dev/null
       echo "added    $rns/$rname, record $name"
     fi
   done < open.txt
   echo "DONE"
   EOF
   ```

   Then run it. It must end with "DONE". If it stops before, correct the error it shows and run it again: what is done is kept.

   ```sh
   bash restore-open.sh
   ```

   Keep what it shows: the records it "added" or "closed". If you find later that the backup was the wrong one, leave these records as they are: they can hold new hours by then. Compare them with the right backup in the export of **Usage and billing**, and correct the amounts in your billing system.
7. Lines with "BY HAND" are reservations whose hours the cluster cannot get back without risk. `by-hand.txt` has their size and their hours up to the backup, with team and price. Do not bill the hours it calls "NOT CHARGED": the product had set them aside. Where it shows two prices, whole cards pay the card price and all else the GB price, never both. An hour costs that price times the number after "x", less the "% off", when there are any, in the currency shown; without a currency it is in cost units. Bill the hours of a line with "ONLY FOR" for the size it shows, not for the whole reservation: the billing of the other cards was paused. In your billing system, take the hours **before** the time in `backup-time.txt` from `by-hand.txt`, and the hours **after** it from the export of **Usage and billing**. Never add both for the same hours: the export can show the whole hold again, at today's team and price. In the export, cut a row that began before that time.
8. Restart the controller, so that the metrics count the records:

   ```sh
   oc rollout restart deployment/opengpuaas-controller -n opengpuaas
   ```

9. Check the result. The first commands compare every ended record of the backup with the cluster and must say "ALL THERE". The last one must show only "kept" and "BY HAND" lines, then "DONE".

   ```sh
   FIELDS='{.metadata.name}{"\t"}{.metadata.labels}{"\t"}{.spec}{"\n"}'
   oc create --dry-run=client -f billing-records.yaml -l 'billing.opengpuaas.io/end-month!=open' -o jsonpath="$FIELDS" > saved-ended.txt &&
   oc get gpuusagerecords.opengpuaas.io -n opengpuaas -o jsonpath="{range .items[*]}$FIELDS{end}" > cluster.txt &&
   sort saved-ended.txt > a.txt && sort cluster.txt > b.txt && [ -z "$(comm -23 a.txt b.txt)" ] && echo "ALL THERE"
   bash restore-open.sh
   ```

10. Only when pools were lost: list the hours that have no price, because their pool had none for a while. First write this file, once:

   ```sh
   cat > unpriced.sh <<'EOF'
   set -euo pipefail
   END=$(cat backup-time.txt) NOW=$(oc auth whoami -o jsonpath='{.metadata.creationTimestamp}')
   if [[ ! "$END" =~ ^20[0-9-]{8}T[0-9:]{8}Z$ || "$END" > "$NOW" ]]; then echo "STOPPED: the time of the backup, '$END', is wrong or later than now, '$NOW'"; exit 1; fi
   oc get gpupools.opengpuaas.io -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.uid}{"\n"}{end}' > pools-now.txt
   # The saved prices of each pool that was lost: it is another object now.
   while IFS=$'\t' read -r name uid saved; do
     if grep -qxF "$name"$'\t'"$uid" pools-now.txt; then continue; fi
     # oc reads the settings; it sends nothing to the cluster. After the two costs come the factors of the levels.
     echo "{\"apiVersion\":\"opengpuaas.io/v1alpha1\",\"kind\":\"GPUPool\",\"metadata\":{\"name\":\"$name\"},\"spec\":$saved}" |
       oc create --dry-run=client -f - -o go-template='{{$pool := .metadata.name}}{{range .spec.pricing}}P {{$pool}} {{.from}} {{or .costPerGBHour "none"}} {{or .costPerCardHour "none"}}{{range .levelFactors}} {{.level}}={{.factor}}{{end}}{{"\n"}}{{end}}'
   done < pools.txt | sort > prices.txt
   other=$(awk '$3 !~ /^20[0-9-]+T[0-9:]+Z$/ { printf " %s %s", $2, $3 }' prices.txt)
   if [ -n "$other" ]; then echo "STOPPED: write these dates of pools.txt in UTC, as 2026-12-31T00:00:00Z, and run it again:$other"; exit 1; fi
   # The intervals without a price, but not those that are set aside.
   oc get gpuusagerecords.opengpuaas.io -n opengpuaas -o go-template='{{range .items}}{{$r := .spec}}{{range .spec.intervals}}{{$start := .start}}{{$no := or .costPerGBHour .costPerCardHour .undated .wrongEnd}}{{range $r.overruns}}{{if eq .start $start}}{{$no = true}}{{end}}{{end}}{{if not $no}}I {{$r.pool}} {{.start}} {{or .end "open"}} {{$r.reservation.namespace}}/{{$r.reservation.name}} {{.team}} {{$r.memory}} {{or $r.cards 0}} {{or .level "-"}} {{or .discountPercent "-"}} {{or .pausedCards 0}}{{"\n"}}{{end}}{{end}}{{end}}' > intervals.txt
   cat prices.txt intervals.txt | awk -v backup="$END" -v now="$NOW" '
     function sec(t, a, y, m) { split(t, a, /[-T:Z]/); y = a[1]; m = a[2] - 3; if (m < 0) { m += 12; y-- }
       return (365 * y + int(y / 4) - int(y / 100) + int(y / 400) + int((153 * m + 2) / 5) + a[3]) * 86400 + a[4] * 3600 + a[5] * 60 + a[6] }
     $1 == "P" { i = ++n[$2]; from[$2, i] = $3; gb[$2, i] = $4; card[$2, i] = $5
       for (j = 6; j <= NF; j++) { split($j, f, "="); factor[$2, i, f[1]] = f[2] }; next }
     $8 > 0 && $11 > 0 { # cards whose billing was paused: the size without them
         if ($11 >= $8) next
         unit = $7; sub(/^[0-9.]+/, "", unit); $7 = $7 / $8 * ($8 - $11) unit; $8 -= $11 }
     { a = $3 < backup ? backup : $3; b = $4 == "open" ? now : $4
       for (i = 1; i <= n[$2]; i++) {
         s = from[$2, i] > a ? from[$2, i] : a; e = i < n[$2] && from[$2, i + 1] < b ? from[$2, i + 1] : b
         if (s >= e) continue
         if ($4 == "open" && e == now) { print "NOT YET  " $5 ": still without a price, pool " $2; wait = 1; continue }
         # As the product: whole cards pay the card price when there is one, all else the GB price; never both.
         if ($8 > 0 && card[$2, i] != "none") what = $8 " whole cards, saved price " card[$2, i] " a card-hour"
         else if (gb[$2, i] != "none") what = "memory " $7 ", saved price " gb[$2, i] " a GB-hour"
         else continue
         if (($2, i, $9) in factor) what = what ", x " factor[$2, i, $9] " for level " $9
         if ($10 != "-") what = what ", " $10 " % off"
         printf "BY HAND  %s, team %s: %s to %s, %.4f hours, %s\n", $5, $6, s, e, (sec(e) - sec(s)) / 3600, what
       } }
     END { print wait ? "STOPPED: give these pools their price, or wait a minute, and run it again" : "DONE"; exit wait }' | tee unpriced.txt
   EOF
   ```

   ```sh
   bash unpriced.sh
   ```

   When it says "DONE", bill exactly these hours by hand, at the saved price shown, and no others: from the end of each line on, the product bills the hold itself. The amount of a line is its hours times its whole cards, or its memory in Gi (one GB of the bill is 1 Gi), times the price, times the number after "x", less the "% off", when there are any. It is in the currency that `settings.yaml` shows as `billingCurrency`, in cost units without one. Cards whose billing was paused are already left out of a line. A line shows the last discount of its hours: when an `effectiveFrom` in `status.appliedDiscounts` of the `GPUTeam` lies inside the line, bill the hours before it with the discount in force before it. "NOT YET" can stay for a reservation with the warning `SplitsExhausted`: its record is full and takes no price any more, so bill its hours without a price by hand once it has ended. The export has the same hours as rows without a price. Leave a line out when its row in the export says `impossible_hours` or `wrong_dates`.
11. Export the last closed month from **Usage and billing** and compare it with the file you kept. They differ only by reservations that were still held at the backup, and by the column `flag`: it says `not_checked` for a restored record, because the time its bill was closed is not kept. Its hours are charged as recorded. **A row that said `impossible_hours` in the file you kept can be charged now: leave it out in your billing system.** What the record itself says (undated, a wrong end, a finding kept in it) stays not charged.

   One hold can have several parts with a gap of time between them, when the clocks of two controllers differed. The hours of the gap belong to nobody. The restore keeps the parts as they are; do not join them or fill the gap in your billing system either.
12. On a new cluster, set the team, level and organisation labels of the namespaces now. Users can reserve again.

A large file takes time: about 1,000 ended records in 13 seconds on our test machine, and a few seconds for each record that had not ended.

**Not restored:**

- the hours after the last backup of a reservation that is gone: its record is closed at the time of the backup, and the report marks this end as estimated;
- a reservation that was made and ended after the last backup, when its record was lost: nothing shows it;
- the hours from the backup until a reservation lost its GPU, when it still exists and its record was lost: they are neither in `by-hand.txt` nor in the export;
- the moment of a change of team, organisation or service level between the backup and the restore, when the record was lost and added again: the new one counts from the restore, the hours before go to the old one. A new price counts from its own time;
- the reservations (users reserve again), the usage charts, and the change history of pools and teams.
